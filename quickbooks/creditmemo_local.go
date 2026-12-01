package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/creditmemo"
)

// StoneSuite credit memo status codes the sync keys on.
const (
	creditStatusApproved = "APPV"
	creditStatusVoid     = "VOID"
	// freeTextCreditLine is the description a free-text imported line gets when
	// QuickBooks gave it none.
	freeTextCreditLine = "Credit"
)

// creditMemoSyncStatuses are the credit memo statuses that go to QuickBooks. A draft
// has not been authorised yet.
var creditMemoSyncStatuses = map[string]bool{"APPV": true, "APPL": true, "VOID": true}

// localCreditMemo is a StoneSuite credit memo as the sync sees it.
type localCreditMemo struct {
	ID           int
	UUID         string
	Number       string
	Status       string
	CustomerUUID string
	Date         string
	Notes        string
	Subtotal     float64
	Discount     float64
	Tax          float64
	Adjustment   float64
	Grand        float64
	UpdatedAt    time.Time
	Lines        []localInvoiceLine
}

// fields reduces the memo to the compared fields, with the customer and items as
// QuickBooks ids. A memo with no lines is one amount; a free-text line sits on the
// credit item too. The string says why it cannot be sent ("" when it can).
func (l localCreditMemo) fields(customers, items *mappingIndex) (InvoiceFields, string) {
	custQBO := customers.byLocal[l.CustomerUUID].QBOID
	if custQBO == "" {
		return InvoiceFields{}, reasonNoCustomer
	}
	if l.Status == creditStatusVoid {
		return InvoiceFields{Customer: custQBO, Voided: true}.normalized(), ""
	}
	f := InvoiceFields{Customer: custQBO, Date: l.Date, Notes: l.Notes, Lines: []InvoiceLine{}}
	if l.Adjustment > 0 {
		return f, reasonPositiveAdj
	}
	f.DiscountCents = toCents(-l.Adjustment)
	if len(l.Lines) == 0 {
		if l.Subtotal <= 0 {
			return f, reasonNoLines
		}
		f.Lines = append(f.Lines, InvoiceLine{Item: creditLineItem, Qty: quantityScale, Cents: toCents(l.Subtotal - l.Discount), Taxable: l.Tax > 0})
		return f.normalized(), ""
	}
	for _, ln := range l.Lines {
		line := InvoiceLine{Item: creditLineItem, Desc: ln.Desc, Qty: toQty(ln.Qty), Cents: toCents(ln.Net), Taxable: ln.Tax > 0}
		if ln.ItemUUID != "" {
			if line.Item = items.byLocal[ln.ItemUUID].QBOID; line.Item == "" {
				return f, "item " + ln.ItemName + " is not in QuickBooks yet (sync items first)"
			}
		} else if strings.TrimSpace(line.Desc) == "" {
			line.Desc = ln.ItemName
		}
		f.Lines = append(f.Lines, line)
	}
	return f.normalized(), ""
}

const localCreditMemoSelect = `
	SELECT cm.credit_memo_id, cm.credit_memo_uuid::text, COALESCE(cm.credit_memo_number, ''), rs.record_status_code,
	       c.customer_uuid::text, to_char(cm.credit_memo_date, 'YYYY-MM-DD'), cm.credit_memo_notes,
	       cm.credit_memo_subtotal, cm.credit_memo_discount_total, cm.credit_memo_tax_total, cm.credit_memo_adjustment, cm.credit_memo_grand_total,
	       cm.credit_memo_updated_at
	FROM credit_memo cm
	JOIN lkp_record_status rs ON rs.record_status_id = cm.credit_memo_status
	JOIN customer c ON c.customer_id = cm.credit_memo_customer_id
	WHERE cm.credit_memo_deleted_at IS NULL`

// loadCreditMemos reads the credit memos matching extra (an AND clause, or "") with their lines.
func loadCreditMemos(ctx context.Context, pool *pgxpool.Pool, extra string, args ...any) ([]localCreditMemo, error) {
	rows, err := pool.Query(ctx, localCreditMemoSelect+extra+` ORDER BY cm.credit_memo_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list credit memos: %w", err)
	}
	var out []localCreditMemo
	byID := map[int]int{}
	var ids []int
	for rows.Next() {
		var l localCreditMemo
		if err := rows.Scan(&l.ID, &l.UUID, &l.Number, &l.Status, &l.CustomerUUID, &l.Date, &l.Notes,
			&l.Subtotal, &l.Discount, &l.Tax, &l.Adjustment, &l.Grand, &l.UpdatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("quickbooks: scan credit memo: %w", err)
		}
		byID[l.ID] = len(out)
		ids = append(ids, l.ID)
		out = append(out, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	lines, err := pool.Query(ctx, `
		SELECT cmi.credit_memo_id, COALESCE(it.inventory_item_uuid::text, ''), cmi.item_name, cmi.description,
		       cmi.quantity, cmi.line_subtotal - cmi.line_discount, cmi.line_tax
		FROM credit_memo_item cmi
		LEFT JOIN inventory_item it ON it.inventory_item_id = cmi.inventory_item_id
		WHERE cmi.item_deleted_at IS NULL AND cmi.credit_memo_id = ANY($1)
		ORDER BY cmi.credit_memo_id, cmi.line_number`, ids)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list credit memo lines: %w", err)
	}
	defer lines.Close()
	for lines.Next() {
		var id int
		var ln localInvoiceLine
		if err := lines.Scan(&id, &ln.ItemUUID, &ln.ItemName, &ln.Desc, &ln.Qty, &ln.Net, &ln.Tax); err != nil {
			return nil, fmt.Errorf("quickbooks: scan credit memo line: %w", err)
		}
		i := byID[id]
		out[i].Lines = append(out[i].Lines, ln)
	}
	return out, lines.Err()
}

// localCreditMemos lists every live credit memo.
func localCreditMemos(ctx context.Context, pool *pgxpool.Pool) ([]localCreditMemo, error) {
	return loadCreditMemos(ctx, pool, "")
}

// localCreditMemoByUUID re-reads one credit memo; ok is false when it is gone.
func localCreditMemoByUUID(ctx context.Context, pool *pgxpool.Pool, uuid string) (localCreditMemo, bool, error) {
	got, err := loadCreditMemos(ctx, pool, ` AND cm.credit_memo_uuid = $1::uuid`, uuid)
	if err != nil || len(got) == 0 {
		return localCreditMemo{}, false, err
	}
	return got[0], true, nil
}

// applyPulledCreditMemo writes QuickBooks' date and memo onto the linked StoneSuite
// credit memo through the normal update path. Lines and amounts are not touched: they
// cannot change once a credit memo is approved.
func applyPulledCreditMemo(ctx context.Context, pool *pgxpool.Pool, cur localCreditMemo, f InvoiceFields) error {
	cm, err := creditmemo.Get(ctx, pool, cur.UUID)
	if err != nil {
		return fmt.Errorf("quickbooks: read credit memo: %w", err)
	}
	in := creditmemo.UpdateCreditMemoInput{
		ReferenceNumber: cm.ReferenceNumber, CreditMemoDate: f.Date, Reason: cm.Reason,
		PriceLevelID: cm.PriceLevelID, CurrencyID: cm.CurrencyID, OwnerEmployeeID: cm.OwnerEmployeeID, SalesRepID: cm.SalesRepID,
		Memo: cm.Memo, Notes: f.Notes, InternalNotes: cm.InternalNotes, CustomFields: cm.CustomFields,
	}
	_, err = creditmemo.Update(ctx, pool, cur.UUID, in, 0)
	return err
}

// voidCreditMemo voids a linked StoneSuite credit memo because QuickBooks voided it.
func voidCreditMemo(ctx context.Context, pool *pgxpool.Pool, uuid string) error {
	_, err := creditmemo.Transition(ctx, pool, uuid, creditStatusVoid, 0)
	return err
}

// createImportedCreditMemo creates a StoneSuite credit memo for a QuickBooks one, through
// the normal create path, then authorises it (Approved) as it already is in QuickBooks.
// When approvals are configured it stays a Draft; the status it landed in is returned.
// One credit line with no description becomes an amount-only memo; a line on the credit
// item or with no item becomes a free-text line.
func createImportedCreditMemo(ctx context.Context, pool *pgxpool.Pool, q qboInvoice, f InvoiceFields, customerUUID string, items *mappingIndex) (uuid, status string, err error) {
	in := creditmemo.CreateCreditMemoInput{
		CustomerUUID: customerUUID, ReferenceNumber: clipRunes(strings.TrimSpace(q.DocNumber), maxLocalReference),
		CreditMemoDate: f.Date, Notes: f.Notes, SalesTaxPercent: q.taxRatePercent(), Adjustment: -fromCents(f.DiscountCents),
	}
	if f.onlyCreditLine() {
		in.Amount = fromCents(f.Lines[0].Cents)
	} else {
		for i, l := range f.Lines {
			line := creditmemo.CreditMemoLineInput{LineNumber: i + 1, Quantity: fromQty(l.Qty), UnitPrice: unitPrice(l.Cents, l.Qty), Description: l.Desc}
			if l.Item != creditLineItem {
				line.InventoryItemUUID = items.byQBO[l.Item].LocalID
			} else if strings.TrimSpace(line.Description) == "" {
				line.Description = freeTextCreditLine
			}
			in.Lines = append(in.Lines, line)
		}
	}
	created, err := creditmemo.Create(ctx, pool, in, 0)
	if err != nil {
		return "", "", err
	}
	approved, err := creditmemo.Transition(ctx, pool, created.ID, creditStatusApproved, 0)
	if err != nil {
		return created.ID, created.StatusCode, nil // it exists as a Draft; the caller notes why
	}
	return created.ID, approved.StatusCode, nil
}

// isCreditMemoClientError reports whether err is a StoneSuite validation refusal and returns its message.
func isCreditMemoClientError(err error) (string, bool) {
	var ce creditmemo.ClientError
	if errors.As(err, &ce) {
		return ce.Msg, true
	}
	return "", false
}
