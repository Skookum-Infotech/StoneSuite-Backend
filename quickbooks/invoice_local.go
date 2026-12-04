package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
)

// StoneSuite invoice status codes the sync keys on.
const (
	invoiceStatusSent = "SENT"
	invoiceStatusVoid = "VOID"
	// maxLocalReference is the length of invoice_reference_number.
	maxLocalReference = 50
)

// invoiceSyncStatuses are the invoice statuses that go to QuickBooks. A Draft, a
// Pending Approval and an Approved-but-unsent invoice have not been issued yet.
var invoiceSyncStatuses = map[string]bool{"SENT": true, "PART": true, "ODUE": true, "PAID": true, "VOID": true}

// invoiceLocked are the statuses an invoice can no longer be edited in (invoice.UpdateFromSync refuses them).
var invoiceLocked = map[string]bool{"PAID": true, "VOID": true}

// Why a StoneSuite invoice cannot be sent, shown in the activity log.
const (
	reasonNoCustomer   = "its customer is not in QuickBooks yet (sync customers first)"
	reasonNoLines      = "it has no lines"
	reasonPositiveAdj  = "it has a positive adjustment, which QuickBooks has no field for"
	reasonFreeTextLine = "a line has no catalog item (QuickBooks needs an item on every line)"
)

type localInvoiceLine struct {
	ItemUUID string
	ItemName string
	Desc     string
	Qty      float64
	Net      float64
	Tax      float64
}

// localInvoice is a StoneSuite invoice as the sync sees it.
type localInvoice struct {
	ID           int
	UUID         string
	Number       string
	Status       string
	CustomerUUID string
	Date         string
	Due          string
	Notes        string
	Shipping     float64
	Adjustment   float64
	Grand        float64
	UpdatedAt    time.Time
	Lines        []localInvoiceLine
}

// fields reduces the invoice to the compared fields, with the customer and items as
// QuickBooks ids. The string says why it cannot be sent ("" when it can).
func (l localInvoice) fields(customers, items *mappingIndex) (InvoiceFields, string) {
	custQBO := customers.byLocal[l.CustomerUUID].QBOID
	if custQBO == "" {
		return InvoiceFields{}, reasonNoCustomer
	}
	if l.Status == invoiceStatusVoid {
		return InvoiceFields{Customer: custQBO, Voided: true}.normalized(), ""
	}
	f := InvoiceFields{Customer: custQBO, Date: l.Date, Due: l.Due, Notes: l.Notes, ShipCents: toCents(l.Shipping), Lines: []InvoiceLine{}}
	if l.Adjustment > 0 {
		return f, reasonPositiveAdj
	}
	f.DiscountCents = toCents(-l.Adjustment)
	if len(l.Lines) == 0 {
		return f, reasonNoLines
	}
	for _, ln := range l.Lines {
		if ln.ItemUUID == "" {
			return f, reasonFreeTextLine
		}
		itemQBO := items.byLocal[ln.ItemUUID].QBOID
		if itemQBO == "" {
			return f, "item " + ln.ItemName + " is not in QuickBooks yet (sync items first)"
		}
		f.Lines = append(f.Lines, InvoiceLine{Item: itemQBO, Desc: ln.Desc, Qty: toQty(ln.Qty), Cents: toCents(ln.Net), Taxable: ln.Tax > 0})
	}
	return f.normalized(), ""
}

const localInvoiceSelect = `
	SELECT i.invoice_id, i.invoice_uuid::text, COALESCE(i.invoice_number, ''), rs.record_status_code,
	       c.customer_uuid::text, to_char(i.invoice_date, 'YYYY-MM-DD'),
	       COALESCE(to_char(i.invoice_due_date, 'YYYY-MM-DD'), ''), i.invoice_notes,
	       i.invoice_shipping_charge, i.invoice_adjustment, i.invoice_grand_total, i.invoice_updated_at
	FROM invoice i
	JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
	JOIN customer c ON c.customer_id = i.invoice_customer_id
	WHERE i.invoice_deleted_at IS NULL`

// loadInvoices reads the invoices matching extra (an AND clause, or "") with their lines.
func loadInvoices(ctx context.Context, pool *pgxpool.Pool, extra string, args ...any) ([]localInvoice, error) {
	rows, err := pool.Query(ctx, localInvoiceSelect+extra+` ORDER BY i.invoice_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list invoices: %w", err)
	}
	var out []localInvoice
	byID := map[int]int{}
	var ids []int
	for rows.Next() {
		var l localInvoice
		if err := rows.Scan(&l.ID, &l.UUID, &l.Number, &l.Status, &l.CustomerUUID, &l.Date, &l.Due, &l.Notes,
			&l.Shipping, &l.Adjustment, &l.Grand, &l.UpdatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("quickbooks: scan invoice: %w", err)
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
		SELECT ii.invoice_id, COALESCE(it.inventory_item_uuid::text, ''), ii.item_name, ii.description,
		       ii.quantity, ii.line_subtotal - ii.line_discount, ii.line_tax
		FROM invoice_item ii
		LEFT JOIN inventory_item it ON it.inventory_item_id = ii.inventory_item_id
		WHERE ii.item_deleted_at IS NULL AND ii.invoice_id = ANY($1)
		ORDER BY ii.invoice_id, ii.line_number`, ids)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list invoice lines: %w", err)
	}
	defer lines.Close()
	for lines.Next() {
		var id int
		var ln localInvoiceLine
		if err := lines.Scan(&id, &ln.ItemUUID, &ln.ItemName, &ln.Desc, &ln.Qty, &ln.Net, &ln.Tax); err != nil {
			return nil, fmt.Errorf("quickbooks: scan invoice line: %w", err)
		}
		i := byID[id]
		out[i].Lines = append(out[i].Lines, ln)
	}
	return out, lines.Err()
}

// localInvoices lists every live invoice.
func localInvoices(ctx context.Context, pool *pgxpool.Pool) ([]localInvoice, error) {
	return loadInvoices(ctx, pool, "")
}

// localInvoiceByUUID re-reads one invoice; ok is false when it is gone.
func localInvoiceByUUID(ctx context.Context, pool *pgxpool.Pool, uuid string) (localInvoice, bool, error) {
	got, err := loadInvoices(ctx, pool, ` AND i.invoice_uuid = $1::uuid`, uuid)
	if err != nil || len(got) == 0 {
		return localInvoice{}, false, err
	}
	return got[0], true, nil
}

// unitPrice is the price of one unit that, times qty, gives net (two decimals, as
// StoneSuite keeps it).
func unitPrice(netCents, qtyMilli int64) float64 {
	if qtyMilli == 0 {
		return 0
	}
	return math.Round(fromCents(netCents)/fromQty(qtyMilli)*100) / 100
}

// linesFromFields turns QuickBooks lines into StoneSuite line inputs.
func linesFromFields(f InvoiceFields, items *mappingIndex) []invoice.InvoiceLineInput {
	out := make([]invoice.InvoiceLineInput, 0, len(f.Lines))
	for i, l := range f.Lines {
		out = append(out, invoice.InvoiceLineInput{
			LineNumber: i + 1, InventoryItemUUID: items.byQBO[l.Item].LocalID, Description: l.Desc,
			Quantity: fromQty(l.Qty), UnitPrice: unitPrice(l.Cents, l.Qty),
		})
	}
	return out
}

// updateInputFrom restates an invoice as the update payload that changes nothing, so
// a pull can overwrite just the fields QuickBooks owns.
func updateInputFrom(inv *invoice.Invoice) invoice.UpdateInvoiceInput {
	in := invoice.UpdateInvoiceInput{
		PONumber: inv.PONumber, ReferenceNumber: inv.ReferenceNumber, InvoiceDate: inv.InvoiceDate, DueDate: inv.DueDate,
		PaymentTermsID: inv.PaymentTermsID, PriceLevelID: inv.PriceLevelID, CurrencyID: inv.CurrencyID,
		SalesRepEmployeeID: inv.SalesRepEmployeeID, OwnerEmployeeID: inv.OwnerEmployeeID,
		SalesTaxPercent: inv.SalesTaxPercent, Memo: inv.Memo, Notes: inv.Notes, InternalNotes: inv.InternalNotes,
		TermsConditions: inv.TermsConditions, ShipSameAsBilling: inv.ShipSameAsBilling,
		Billing: inv.Billing, Shipping: inv.Shipping, ShippingCharge: inv.ShippingCharge, Adjustment: inv.Adjustment,
		CustomFields: inv.CustomFields,
	}
	for _, l := range inv.Items {
		line := invoice.InvoiceLineInput{
			LineNumber: l.LineNumber, Description: l.Description, Quantity: l.Quantity, UnitPrice: l.UnitPrice,
			DiscountPercent: l.DiscountPercent, TaxRateID: l.TaxRateID, KitName: l.KitName,
			Length: l.Length, Width: l.Width, Slabs: l.Slabs, DimensionUnit: l.DimensionUnit, Thickness: l.Thickness,
		}
		if l.InventoryItemID != nil {
			line.InventoryItemUUID = *l.InventoryItemID
		}
		if l.KitID != nil {
			line.KitUUID = *l.KitID
		}
		in.Items = append(in.Items, line)
	}
	return in
}

// applyPulledInvoice writes QuickBooks' version onto the linked StoneSuite invoice
// through the sync update path (totals, balance, history and ledger are recomputed). The
// lines, shipping and discount are replaced only when replaceLines is set, so the
// slab sizes and kits on lines QuickBooks did not change are kept.
func applyPulledInvoice(ctx context.Context, pool *pgxpool.Pool, cur localInvoice, f InvoiceFields, replaceLines bool, items *mappingIndex) error {
	inv, err := invoice.Get(ctx, pool, cur.UUID)
	if err != nil {
		return fmt.Errorf("quickbooks: read invoice: %w", err)
	}
	in := updateInputFrom(inv)
	in.InvoiceDate, in.DueDate, in.Notes = f.Date, f.Due, f.Notes
	if replaceLines {
		in.Items = linesFromFields(f, items)
		in.ShippingCharge = fromCents(f.ShipCents)
		in.Adjustment = -fromCents(f.DiscountCents)
	}
	if _, err := invoice.UpdateFromSync(ctx, pool, cur.UUID, in, 0); err != nil {
		return err
	}
	return nil
}

// voidInvoice voids a linked StoneSuite invoice because QuickBooks voided it.
func voidInvoice(ctx context.Context, pool *pgxpool.Pool, uuid string) error {
	_, err := invoice.Transition(ctx, pool, uuid, invoiceStatusVoid, 0)
	return err
}

// createImportedInvoice creates a StoneSuite invoice for a QuickBooks one, through the
// normal create path, then issues it (Sent) as it already is in QuickBooks. When
// approvals are configured it stays a Draft awaiting them; the status it landed in is
// returned. QuickBooks' sales tax is carried as one rate over the invoice.
func createImportedInvoice(ctx context.Context, pool *pgxpool.Pool, q qboInvoice, f InvoiceFields, customerUUID string, items *mappingIndex) (uuid, status string, err error) {
	in := invoice.CreateInvoiceInput{
		CustomerUUID: customerUUID, ReferenceNumber: clipRunes(strings.TrimSpace(q.DocNumber), maxLocalReference),
		InvoiceDate: f.Date, DueDate: f.Due, Notes: f.Notes, SalesTaxPercent: q.taxRatePercent(),
		ShippingCharge: fromCents(f.ShipCents), Adjustment: -fromCents(f.DiscountCents),
		Items: linesFromFields(f, items),
	}
	created, err := invoice.Create(ctx, pool, in, 0)
	if err != nil {
		return "", "", err
	}
	sent, err := invoice.Transition(ctx, pool, created.ID, invoiceStatusSent, 0)
	if err != nil {
		return created.ID, created.StatusCode, nil // it exists as a Draft; the caller notes why
	}
	return created.ID, sent.StatusCode, nil
}

// isClientError reports whether err is a StoneSuite validation refusal and returns its message.
func isClientError(err error) (string, bool) {
	var ce invoice.ClientError
	if errors.As(err, &ce) {
		return ce.Msg, true
	}
	return "", false
}
