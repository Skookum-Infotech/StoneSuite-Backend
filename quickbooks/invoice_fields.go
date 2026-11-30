package quickbooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"time"
)

// EntityInvoice is the qbo_entity_map / sync log entity type for invoices.
const EntityInvoice = "invoice"

// QuickBooks invoice constants.
const (
	maxQBOInvoiceMemo     = 1000
	maxQBOLineDescription = 4000
	maxQBODocNumber       = 21
	// qboShippingItemID is the id QuickBooks gives the built-in shipping item.
	qboShippingItemID = "SHIPPING_ITEM_ID"
	// Line detail types, and the two sales tax codes a US company takes on a line.
	lineDetailSales    = "SalesItemLineDetail"
	lineDetailDiscount = "DiscountLineDetail"
	lineDetailSubtotal = "SubTotalLineDetail"
	taxCodeTaxable     = "TAX"
	taxCodeNone        = "NON"
	// qboVoidedNote is the memo QuickBooks puts on an invoice it has voided.
	qboVoidedNote = "voided"
	// quantityScale is the precision a line quantity is compared at (StoneSuite keeps three decimals).
	quantityScale = 1000
	// dateLayout is the date format on both sides.
	dateLayout = "2006-01-02"
)

// InvoiceLine is one item line, compared as the customer sees it: the net amount
// (after any line discount) and the quantity.
type InvoiceLine struct {
	Item  string `json:"item"` // QuickBooks item id
	Desc  string `json:"desc"`
	Qty   int64  `json:"qty"`   // thousandths
	Cents int64  `json:"cents"` // net amount
	// Taxable only steers the tax code sent; sales tax is QuickBooks' to calculate,
	// so it is not part of the comparison.
	Taxable bool `json:"-"`
}

// InvoiceFields is the slice of an invoice that is kept in step. A voided invoice is
// compared on that alone: QuickBooks zeroes the rest of it.
type InvoiceFields struct {
	Customer      string        `json:"customer"` // QuickBooks customer id
	Date          string        `json:"date"`
	Due           string        `json:"due"`
	Notes         string        `json:"notes"`
	Lines         []InvoiceLine `json:"lines"`
	ShipCents     int64         `json:"ship"`
	DiscountCents int64         `json:"discount"` // a negative StoneSuite adjustment
	Voided        bool          `json:"voided"`
}

func (f InvoiceFields) normalized() InvoiceFields {
	f.Notes = clipRunes(strings.TrimSpace(f.Notes), maxQBOInvoiceMemo)
	lines := make([]InvoiceLine, len(f.Lines))
	for i, l := range f.Lines {
		l.Desc = clipRunes(strings.TrimSpace(l.Desc), maxQBOLineDescription)
		lines[i] = l
	}
	f.Lines = lines
	if f.Voided {
		return InvoiceFields{Customer: f.Customer, Lines: []InvoiceLine{}, Voided: true}
	}
	return f
}

// Hash is a stable fingerprint of the synced fields.
func (f InvoiceFields) Hash() string {
	b, _ := json.Marshal(f.normalized()) // plain struct of strings/numbers/bools: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ignoringWhatLocalLacks drops the values StoneSuite holds no counterpart for: a due
// date QuickBooks worked out from its terms when StoneSuite has none is not an edit.
func (f InvoiceFields) ignoringWhatLocalLacks(local InvoiceFields) InvoiceFields {
	if local.Due == "" {
		f.Due = ""
	}
	return f
}

// sameLines reports whether two invoices have the same lines, shipping and discount.
func (f InvoiceFields) sameLines(o InvoiceFields) bool {
	if len(f.Lines) != len(o.Lines) || f.ShipCents != o.ShipCents || f.DiscountCents != o.DiscountCents {
		return false
	}
	for i := range f.Lines {
		a, b := f.Lines[i], o.Lines[i]
		if a.Item != b.Item || a.Qty != b.Qty || a.Cents != b.Cents || strings.TrimSpace(a.Desc) != strings.TrimSpace(b.Desc) {
			return false
		}
	}
	return true
}

func toQty(v float64) int64 { return int64(math.Round(v * quantityScale)) }

func fromQty(q int64) float64 { return float64(q) / quantityScale }

// qboInvoiceLine is one line of a QBO Invoice.
type qboInvoiceLine struct {
	Description string  `json:"Description"`
	Amount      float64 `json:"Amount"`
	DetailType  string  `json:"DetailType"`
	SalesDetail *struct {
		ItemRef     *qboRef  `json:"ItemRef"`
		Qty         *float64 `json:"Qty"`
		UnitPrice   *float64 `json:"UnitPrice"`
		TaxCodeRef  *qboRef  `json:"TaxCodeRef"`
		ServiceDate string   `json:"ServiceDate"`
	} `json:"SalesItemLineDetail"`
}

// qboInvoice is the part of a QBO Invoice object this sync reads.
type qboInvoice struct {
	ID           string           `json:"Id"`
	SyncToken    string           `json:"SyncToken"`
	DocNumber    string           `json:"DocNumber"`
	TxnDate      string           `json:"TxnDate"`
	DueDate      string           `json:"DueDate"`
	CustomerRef  qboRef           `json:"CustomerRef"`
	CustomerMemo *qboRef          `json:"CustomerMemo"`
	PrivateNote  string           `json:"PrivateNote"`
	TotalAmt     float64          `json:"TotalAmt"`
	Line         []qboInvoiceLine `json:"Line"`
	TxnTaxDetail struct {
		TotalTax float64 `json:"TotalTax"`
	} `json:"TxnTaxDetail"`
	MetaData struct {
		LastUpdatedTime time.Time `json:"LastUpdatedTime"`
	} `json:"MetaData"`
}

// voided reports whether QuickBooks has voided the invoice (it zeroes the total and
// leaves "Voided" as the memo).
func (q qboInvoice) voided() bool {
	return q.TotalAmt == 0 && voidedNote(q.PrivateNote)
}

// voidedNote reports whether a QuickBooks memo marks a voided transaction. QuickBooks
// sets it to "Voided", or keeps an existing memo after a "Voided - " prefix, so an
// exact match would miss every voided transaction that had a memo.
func voidedNote(note string) bool {
	n := strings.ToLower(strings.TrimSpace(note))
	return n == qboVoidedNote || strings.HasPrefix(n, qboVoidedNote+" - ")
}

// taxRatePercent is the sales tax rate QuickBooks charged on the invoice, as a share
// of the lines it taxed, rounded to the two decimals StoneSuite keeps.
func (q qboInvoice) taxRatePercent() float64 {
	var base float64
	for _, l := range q.Line {
		if l.DetailType == lineDetailSales && l.SalesDetail != nil && l.SalesDetail.ItemRef != nil &&
			l.SalesDetail.ItemRef.Value != qboShippingItemID &&
			(l.SalesDetail.TaxCodeRef == nil || l.SalesDetail.TaxCodeRef.Value != taxCodeNone) {
			base += l.Amount
		}
	}
	if base <= 0 || q.TxnTaxDetail.TotalTax <= 0 {
		return 0
	}
	return math.Round(q.TxnTaxDetail.TotalTax/base*10000) / 100
}

// fieldsFromQBOInvoice reduces a QBO invoice to the compared fields. The second value
// says why it cannot be held in StoneSuite ("" when it can): a line that is not an
// item, discount or shipping line.
func fieldsFromQBOInvoice(q qboInvoice) (InvoiceFields, string) {
	f := InvoiceFields{Customer: q.CustomerRef.Value, Date: q.TxnDate, Due: q.DueDate, Voided: q.voided(), Lines: []InvoiceLine{}}
	if q.CustomerMemo != nil {
		f.Notes = q.CustomerMemo.Value
	}
	if f.Voided {
		return f.normalized(), ""
	}
	for _, l := range q.Line {
		switch l.DetailType {
		case lineDetailSubtotal:
			continue
		case lineDetailDiscount:
			f.DiscountCents += toCents(l.Amount)
		case lineDetailSales:
			d := l.SalesDetail
			if d == nil || d.ItemRef == nil || d.ItemRef.Value == "" {
				return f, "it has a line with no item"
			}
			if d.ItemRef.Value == qboShippingItemID {
				f.ShipCents += toCents(l.Amount)
				continue
			}
			qty := 1.0
			if d.Qty != nil {
				qty = *d.Qty
			}
			f.Lines = append(f.Lines, InvoiceLine{
				Item: d.ItemRef.Value, Desc: l.Description, Qty: toQty(qty), Cents: toCents(l.Amount),
				Taxable: d.TaxCodeRef == nil || d.TaxCodeRef.Value != taxCodeNone,
			})
		default:
			return f, "it has a line StoneSuite cannot hold (" + l.DetailType + ")"
		}
	}
	return f.normalized(), ""
}

// invoiceBody builds the QBO request body for an invoice that is not voided. A
// non-empty id makes it a sparse update; QuickBooks takes the whole Line list.
func invoiceBody(f InvoiceFields, docNumber, id, syncToken string) map[string]any {
	f = f.normalized()
	lines := make([]map[string]any, 0, len(f.Lines)+2)
	for _, l := range f.Lines {
		qty := fromQty(l.Qty)
		detail := map[string]any{"ItemRef": qboRef{Value: l.Item}, "Qty": qty, "TaxCodeRef": qboRef{Value: taxCodeFor(l.Taxable)}}
		if qty != 0 {
			detail["UnitPrice"] = fromCents(l.Cents) / qty
		}
		line := map[string]any{"DetailType": lineDetailSales, "Amount": fromCents(l.Cents), "SalesItemLineDetail": detail}
		if l.Desc != "" {
			line["Description"] = l.Desc
		}
		lines = append(lines, line)
	}
	if f.ShipCents != 0 {
		lines = append(lines, map[string]any{
			"DetailType": lineDetailSales, "Amount": fromCents(f.ShipCents),
			"SalesItemLineDetail": map[string]any{"ItemRef": qboRef{Value: qboShippingItemID}},
		})
	}
	if f.DiscountCents != 0 {
		lines = append(lines, map[string]any{
			"DetailType": lineDetailDiscount, "Amount": fromCents(f.DiscountCents),
			"DiscountLineDetail": map[string]any{"PercentBased": false},
		})
	}
	body := map[string]any{"CustomerRef": qboRef{Value: f.Customer}, "TxnDate": f.Date, "Line": lines}
	if f.Due != "" {
		body["DueDate"] = f.Due
	}
	if f.Notes != "" || id != "" { // an update must be able to clear the memo
		body["CustomerMemo"] = qboRef{Value: f.Notes}
	}
	if docNumber != "" {
		body["DocNumber"] = clipRunes(docNumber, maxQBODocNumber)
	}
	if id != "" {
		body["Id"], body["SyncToken"], body["sparse"] = id, syncToken, true
	}
	return body
}

func taxCodeFor(taxable bool) string {
	if taxable {
		return taxCodeTaxable
	}
	return taxCodeNone
}
