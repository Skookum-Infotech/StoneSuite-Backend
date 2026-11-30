package quickbooks

import "strings"

// EntityCreditMemo is the qbo_entity_map / sync log entity type for credit memos.
const EntityCreditMemo = "credit_memo"

const (
	// creditItemName is the QuickBooks item an amount-only StoneSuite credit memo (one
	// figure, no item lines) is booked against: QuickBooks needs an item on every line.
	// It is created once, on demand, and is never synced as a StoneSuite item.
	creditItemName = "StoneSuite Credit"
	// creditLineItem marks a line carried on that item (or a free-text line) in
	// InvoiceFields, whichever QuickBooks item id it turns out to have.
	creditLineItem = ""
)

// fieldsFromQBOCreditMemo reduces a QBO credit memo, which has the shape of an invoice,
// to the compared fields. Lines on the credit item become creditLineItem lines. The
// second value says why it cannot be held ("" when it can).
func fieldsFromQBOCreditMemo(q qboInvoice, creditItemID string) (InvoiceFields, string) {
	f, why := fieldsFromQBOInvoice(q)
	if why != "" {
		return f, why
	}
	if f.ShipCents != 0 {
		return f, "it has a shipping charge, which StoneSuite credit memos cannot hold"
	}
	f.Due = ""
	for i := range f.Lines {
		if creditItemID != "" && f.Lines[i].Item == creditItemID {
			f.Lines[i].Item = creditLineItem
		}
	}
	return f.normalized(), ""
}

// creditMemoBody builds the QBO request body for a credit memo that is not voided: the
// invoice body without a due date, with credit lines put on the credit item.
func creditMemoBody(f InvoiceFields, docNumber, id, syncToken, creditItemID string) map[string]any {
	f.Due = ""
	lines := make([]InvoiceLine, len(f.Lines))
	for i, l := range f.Lines {
		if l.Item == creditLineItem {
			l.Item = creditItemID
		}
		lines[i] = l
	}
	f.Lines = lines
	return invoiceBody(f, docNumber, id, syncToken)
}

// onlyCreditLine reports whether the memo is a single credit line with no description,
// which is how StoneSuite holds an amount-only memo.
func (f InvoiceFields) onlyCreditLine() bool {
	return len(f.Lines) == 1 && f.Lines[0].Item == creditLineItem && strings.TrimSpace(f.Lines[0].Desc) == ""
}

// needsCreditItem reports whether any line has to sit on the credit item.
func (f InvoiceFields) needsCreditItem() bool {
	for _, l := range f.Lines {
		if l.Item == creditLineItem {
			return true
		}
	}
	return false
}
