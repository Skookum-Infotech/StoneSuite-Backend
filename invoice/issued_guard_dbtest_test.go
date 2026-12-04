//go:build dbtest

package invoice_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/dbtestutil"
	"stonesuite-backend/glpost"
	"stonesuite-backend/invoice"
)

// editOf restates a one-line invoice as an update payload, then lets the test change it.
func editOf(t *testing.T, pool *pgxpool.Pool, id string, change func(*invoice.UpdateInvoiceInput)) invoice.UpdateInvoiceInput {
	t.Helper()
	inv, err := invoice.Get(context.Background(), pool, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	l := inv.Items[0]
	in := invoice.UpdateInvoiceInput{
		InvoiceDate: inv.InvoiceDate, DueDate: inv.DueDate, Memo: inv.Memo,
		Items: []invoice.InvoiceLineInput{{
			LineNumber: 1, InventoryItemUUID: *l.InventoryItemID, Description: l.Description,
			Quantity: l.Quantity, UnitPrice: l.UnitPrice,
		}},
	}
	change(&in)
	return in
}

func TestIssuedInvoice_MoneyCannotBeEdited(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	_, id := seedSentInvoice(t, pool, 250)

	changes := map[string]func(*invoice.UpdateInvoiceInput){
		"price":    func(in *invoice.UpdateInvoiceInput) { in.Items[0].UnitPrice = 900 },
		"quantity": func(in *invoice.UpdateInvoiceInput) { in.Items[0].Quantity = 2 },
		"discount": func(in *invoice.UpdateInvoiceInput) { in.Items[0].DiscountPercent = 10 },
		"tax":      func(in *invoice.UpdateInvoiceInput) { in.SalesTaxPercent = 5 },
		"shipping": func(in *invoice.UpdateInvoiceInput) { in.ShippingCharge = 15 },
		"date":     func(in *invoice.UpdateInvoiceInput) { in.InvoiceDate = "2020-01-15" },
		"new line": func(in *invoice.UpdateInvoiceInput) {
			in.Items = append(in.Items, invoice.InvoiceLineInput{LineNumber: 2, Description: "Extra", Quantity: 1, UnitPrice: 0})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			_, err := invoice.Update(ctx, pool, id, editOf(t, pool, id, change), 1)
			var ce invoice.ClientError
			if !errors.As(err, &ce) {
				t.Fatalf("want ClientError, got %v", err)
			}
		})
	}
	got, err := invoice.Get(ctx, pool, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !approxEq(got.GrandTotal, 250) {
		t.Errorf("total = %v, want it still 250", got.GrandTotal)
	}

	// Fields that carry no money stay editable.
	out, err := invoice.Update(ctx, pool, id, editOf(t, pool, id, func(in *invoice.UpdateInvoiceInput) {
		in.Memo, in.DueDate = "call before delivery", "2099-01-01"
	}), 1)
	if err != nil {
		t.Fatalf("memo edit: %v", err)
	}
	if out.Memo != "call before delivery" || out.StatusCode != "SENT" {
		t.Errorf("memo=%q status=%s", out.Memo, out.StatusCode)
	}
}

func TestIssuedInvoice_SyncedEditMovesTheLedger(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	incomeBefore := plIncome(t)
	_, id := seedSentInvoice(t, pool, 250)

	for _, price := range []float64{900, 600} {
		if _, err := invoice.UpdateFromSync(ctx, pool, id, editOf(t, pool, id, func(in *invoice.UpdateInvoiceInput) {
			in.Items[0].UnitPrice = price
		}), 0); err != nil {
			t.Fatalf("synced edit to %v: %v", price, err)
		}
		if got := plIncome(t) - incomeBefore; !approxEq(got, price) {
			t.Errorf("P&L income = %v, want %v", got, price)
		}
	}
	if _, err := invoice.Transition(ctx, pool, id, "VOID", 1); err != nil {
		t.Fatalf("void: %v", err)
	}
	if got := plIncome(t) - incomeBefore; !approxEq(got, 0) {
		t.Errorf("P&L income after void = %v, want 0", got)
	}
}

func TestIssuedInvoice_CannotBeDeletedUntilVoided(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	incomeBefore := plIncome(t)
	_, id := seedSentInvoice(t, pool, 400)

	err := invoice.SoftDelete(ctx, pool, id, 1)
	var ce invoice.ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("deleting a sent invoice: want ClientError, got %v", err)
	}
	if _, err := invoice.Transition(ctx, pool, id, "VOID", 1); err != nil {
		t.Fatalf("void: %v", err)
	}
	if err := invoice.SoftDelete(ctx, pool, id, 1); err != nil {
		t.Fatalf("delete once voided: %v", err)
	}
	if got := plIncome(t) - incomeBefore; !approxEq(got, 0) {
		t.Errorf("P&L income = %v, want 0", got)
	}
	if live, rev := dbtestutil.LedgerEntries(t, pool, glpost.SourceInvoice, id); live != 1 || rev != 1 {
		t.Errorf("entries = %d live, %d reversal; want 1, 1", live, rev)
	}
}

func TestInvoice_PaidCannotBeSetByHand(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	_, id := seedSentInvoice(t, pool, 300)
	for _, to := range []string{"PAID", "PART"} {
		if _, err := invoice.Transition(ctx, pool, id, to, 1); !errors.Is(err, invoice.ErrInvalidTransition) {
			t.Errorf("transition to %s: want ErrInvalidTransition, got %v", to, err)
		}
	}
}

func TestInvoice_SavingAZeroDraftKeepsItADraft(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	cust, item := seedCustomerAndItem(t)
	lines := []invoice.InvoiceLineInput{{LineNumber: 1, InventoryItemUUID: item, Quantity: 1, UnitPrice: 0}}
	inv, err := invoice.Create(ctx, pool, invoice.CreateInvoiceInput{CustomerUUID: cust, Items: lines}, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for i := 0; i < 2; i++ {
		out, err := invoice.Update(ctx, pool, inv.ID, invoice.UpdateInvoiceInput{Items: lines}, 1)
		if err != nil {
			t.Fatalf("save %d: %v", i+1, err)
		}
		if out.StatusCode != "DRFT" {
			t.Fatalf("status after save %d = %s, want DRFT", i+1, out.StatusCode)
		}
	}
}
