package invoice

import (
	"math"
	"strings"
)

// errIssuedMoneyLocked is the refusal for an edit that would change what an
// issued invoice bills.
const errIssuedMoneyLocked = "The amounts, lines, currency and date of an approved or sent invoice can't be changed. Void it and create a new one."

// quantityTolerance absorbs float noise on quantities and unit prices.
const quantityTolerance = 0.00005

// keepStoredTaxPercent holds each line to the tax percent it was issued at when
// it still names the same tax rate, so that a rate re-priced since does not turn
// a memo edit into a refused change of amounts.
func keepStoredTaxPercent(stored []Line, lines []resolvedLine, money []LineMoney) {
	byNumber := linesByNumber(stored)
	for i := range lines {
		old, ok := byNumber[lines[i].in.LineNumber]
		if !ok || old.TaxRateID == nil || lines[i].in.TaxRateID == nil || *old.TaxRateID != *lines[i].in.TaxRateID {
			continue
		}
		lines[i].taxPercent = old.TaxPercent
		money[i] = ComputeLine(LineInput{
			Quantity: lines[i].in.Quantity, UnitPrice: lines[i].in.UnitPrice,
			DiscountPercent: lines[i].in.DiscountPercent, TaxPercent: old.TaxPercent,
		})
		lines[i].money = money[i]
	}
}

// billingChanged reports whether an edit changes what the invoice bills: its
// date, currency, header money, or any line's item, quantity, price or money.
// Text (memo, notes, descriptions, addresses, due date) does not count.
func billingChanged(before *Invoice, date string, currencyID *int, header HeaderMoney, shipping, adjustment float64, lines []resolvedLine) bool {
	if date != before.InvoiceDate || !sameOptionalID(currencyID, before.CurrencyID) {
		return true
	}
	if !sameCents(header.Subtotal, before.Subtotal) || !sameCents(header.DiscountTotal, before.DiscountTotal) ||
		!sameCents(header.TaxTotal, before.TaxTotal) || !sameCents(header.GrandTotal, before.GrandTotal) ||
		!sameCents(shipping, before.ShippingCharge) || !sameCents(adjustment, before.Adjustment) {
		return true
	}
	if len(lines) != len(before.Items) {
		return true
	}
	byNumber := linesByNumber(before.Items)
	for _, l := range lines {
		old, ok := byNumber[l.in.LineNumber]
		if !ok || !sameItem(old.InventoryItemID, l.in.InventoryItemUUID) ||
			math.Abs(old.Quantity-l.in.Quantity) > quantityTolerance ||
			math.Abs(old.UnitPrice-l.in.UnitPrice) > quantityTolerance ||
			!sameCents(old.LineDiscount, l.money.Discount) || !sameCents(old.LineTax, l.money.Tax) ||
			!sameCents(old.LineTotal, l.money.Total) {
			return true
		}
	}
	return false
}

func linesByNumber(lines []Line) map[int]Line {
	out := make(map[int]Line, len(lines))
	for _, l := range lines {
		out[l.LineNumber] = l
	}
	return out
}

func sameCents(a, b float64) bool { return math.Round(a*100) == math.Round(b*100) }

func sameOptionalID(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameItem compares a stored line's catalog item with the one an edit names;
// a free-text line has none on either side.
func sameItem(stored *string, sent string) bool {
	if stored == nil {
		return sent == ""
	}
	return strings.EqualFold(*stored, sent)
}

// ledgerFiguresChanged reports whether an edit changes anything the invoice's
// general ledger entry is built from.
func ledgerFiguresChanged(before *Invoice, date string, header HeaderMoney) bool {
	return date != before.InvoiceDate || !sameCents(header.DiscountTotal, before.DiscountTotal) ||
		!sameCents(header.TaxTotal, before.TaxTotal) || !sameCents(header.GrandTotal, before.GrandTotal)
}
