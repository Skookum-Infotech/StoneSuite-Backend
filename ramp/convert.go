package ramp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"stonesuite-backend/vendorbill"
)

const (
	// centsPerUnit converts amounts when Ramp does not send its conversion rate.
	centsPerUnit = 100
	// tolerance is the money difference still counted as equal.
	tolerance = 0.005

	dateLayout      = "2006-01-02"
	maxInvoiceChars = 50 // vendor_bill_vendor_invoice_number
	maxRampMemo     = 1000
	fallbackLine    = "Ramp bill line"
)

// Where a Ramp bill stands, as far as StoneSuite cares.
const (
	stateVoid     = "void"     // rejected, terminated or archived
	statePaid     = "paid"     // the money has gone
	statePaying   = "paying"   // Ramp is moving the money
	statePayError = "payerror" // a payment failed
	stateApproved = "approved" // approved, no payment under way
	statePending  = "pending"  // waiting for approval
)

// inFlight are Ramp's status summaries that mean a payment is under way.
var inFlight = map[string]bool{"PAYMENT_PROCESSING": true, "PAYMENT_SCHEDULED": true, "AWAITING_PAYMENT": true}

func stateOf(b rampBill) string {
	switch {
	case b.ArchivedAt != "" || b.ApprovalStatus == "REJECTED" || b.ApprovalStatus == "TERMINATED":
		return stateVoid
	case b.Status == "PAID":
		return statePaid
	case b.StatusSummary == "PAYMENT_ERROR":
		return statePayError
	case b.Payment != nil && inFlight[b.StatusSummary]:
		return statePaying
	case b.ApprovalStatus == "APPROVED":
		return stateApproved
	default:
		return statePending
	}
}

// value is a Ramp amount in whole currency units.
func (m money) value() float64 {
	per := int64(centsPerUnit)
	if m.PerUnit != nil && *m.PerUnit > 0 {
		per = *m.PerUnit
	}
	return round2(float64(m.Amount) / float64(per))
}

func round2(v float64) float64 { return math.Round(v*centsPerUnit) / centsPerUnit }

func decimal(v float64) string { return strconv.FormatFloat(round2(v), 'f', 2, 64) }

// dateOnly keeps the date of a Ramp date or timestamp, "" when it is neither.
func dateOnly(s string) string {
	if len(s) < len(dateLayout) {
		return ""
	}
	if _, err := time.Parse(dateLayout, s[:len(dateLayout)]); err != nil {
		return ""
	}
	return s[:len(dateLayout)]
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// importedLines turns a Ramp bill's lines into free-text StoneSuite lines. A line
// cannot be negative here, so credits (and any difference from the bill's total) are
// carried in the adjustment: the StoneSuite total always equals Ramp's.
func importedLines(b rampBill) (lines []vendorbill.LineInput, adjustment float64) {
	var sum float64
	for _, l := range append(append([]rampLine{}, b.LineItems...), b.InventoryLines...) {
		v := l.Amount.value()
		if v < 0 {
			continue
		}
		desc := strings.TrimSpace(l.Memo)
		if desc == "" {
			desc = fallbackLine
		}
		sum += v
		lines = append(lines, vendorbill.LineInput{LineNumber: len(lines) + 1, Description: desc, Quantity: 1, UnitPrice: v})
	}
	total := b.Amount.value()
	if len(lines) == 0 {
		return []vendorbill.LineInput{{LineNumber: 1, Description: fallbackLine, Quantity: 1, UnitPrice: math.Max(total, 0)}}, 0
	}
	return lines, round2(total - sum)
}

// contentHash fingerprints a value.
func contentHash(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// rampContentHash fingerprints what StoneSuite copies from a Ramp bill.
func rampContentHash(b rampBill) string {
	lines, adj := importedLines(b)
	return contentHash([]any{b.InvoiceNumber, dateOnly(b.IssuedAt), dateOnly(b.DueAt), b.Memo, lines, adj})
}

// localBill is what StoneSuite sends of a vendor bill.
type localBill struct {
	UUID, Number, VendorUUID, InvoiceNumber, BillDate, DueDate, Memo, Currency string
	Tax, Adjustment, Total                                                     float64
	Lines                                                                      []localLine
}

type localLine struct {
	Name           string
	Quantity, Rate float64
	Net            float64 // after discount, before tax
}

// draftLines turns a bill into Ramp lines: one per item, then tax and adjustment. A
// negative adjustment (or a bill whose parts do not add up) is sent as a single line of
// the total, so what Ramp is asked to pay is always the StoneSuite total.
func draftLines(b localBill) []draftLine {
	var out []draftLine
	var sum float64
	for _, l := range b.Lines {
		out = append(out, draftLine{Amount: decimal(l.Net),
			Memo: clip(fmt.Sprintf("%s (%s x %s)", l.Name, trimNumber(l.Quantity), decimal(l.Rate)), maxRampMemo)})
		sum += round2(l.Net)
	}
	for _, extra := range []struct {
		memo  string
		value float64
	}{{"Tax", b.Tax}, {"Adjustment", b.Adjustment}} {
		if extra.value > tolerance {
			out = append(out, draftLine{Amount: decimal(extra.value), Memo: extra.memo})
			sum += round2(extra.value)
		}
	}
	if len(out) == 0 || b.Adjustment < -tolerance || math.Abs(sum-b.Total) > tolerance {
		return []draftLine{{Amount: decimal(b.Total), Memo: "Vendor bill " + b.Number}}
	}
	return out
}

func trimNumber(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// draftFor is the draft Ramp is sent for a bill.
func draftFor(b localBill, vendorID, entityID, entityCurrency string) draftBill {
	invoice := b.InvoiceNumber
	if strings.TrimSpace(invoice) == "" {
		invoice = b.Number
	}
	currency := b.Currency
	if currency == "" {
		currency = entityCurrency
	}
	memo := "StoneSuite " + b.Number
	if m := strings.TrimSpace(b.Memo); m != "" {
		memo += ": " + m
	}
	return draftBill{VendorID: vendorID, EntityID: entityID, InvoiceNumber: invoice, Currency: currency,
		IssuedAt: b.BillDate, DueAt: b.DueDate, Memo: clip(memo, maxRampMemo), LineItems: draftLines(b)}
}

// methodCode is the StoneSuite payment method standing for a Ramp one.
func methodCode(rampMethod string) string {
	switch {
	case rampMethod == "ACH":
		return "ACH_"
	case rampMethod == "CHECK":
		return "CHK_"
	case strings.Contains(rampMethod, "CARD"):
		return "CC__"
	case strings.Contains(rampMethod, "WIRE") || rampMethod == "INTERNATIONAL" || rampMethod == "SWIFT":
		return "WIRE"
	default:
		return "OTHR"
	}
}

// paymentAmount is what a Ramp payment settles of a bill: the whole balance, unless
// Ramp's bill is for less than StoneSuite's, when only Ramp's remainder was paid.
func paymentAmount(rampTotal, grandTotal, settled, balance float64) float64 {
	if rampTotal > 0 && rampTotal < grandTotal-tolerance {
		return round2(math.Max(math.Min(rampTotal-settled, balance), 0))
	}
	return round2(balance)
}
