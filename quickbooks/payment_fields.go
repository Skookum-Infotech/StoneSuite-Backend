package quickbooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// EntityPayment is the qbo_entity_map / sync log entity type for customer payments.
const EntityPayment = "payment"

// QuickBooks payment limits and link types.
const (
	maxQBOPaymentRef  = 21
	maxQBOPaymentNote = 4000
	linkedInvoice     = "Invoice"
	linkedCreditMemo  = "CreditMemo"
	// reasonPayCreditApp marks a payment that applies a credit memo: the credit memo
	// sync owns those, so the payment sync passes over them without comment.
	reasonPayCreditApp = "it applies a credit memo (those sync with credit memos)"
)

// PaymentApp is the part of a payment that settles one invoice (a QuickBooks invoice id).
type PaymentApp struct {
	Invoice string `json:"invoice"`
	Cents   int64  `json:"cents"`
}

// PaymentFields is the slice of a payment that is kept in step. The total is
// compared too, but StoneSuite never edits a payment's amount, so a changed total
// can only come from QuickBooks (see paymentSync.pull). A voided payment is
// compared on that alone: QuickBooks zeroes the rest of it.
type PaymentFields struct {
	Customer   string       `json:"customer"` // QuickBooks customer id
	Date       string       `json:"date"`
	Ref        string       `json:"ref"`
	Memo       string       `json:"memo"`
	TotalCents int64        `json:"total"`
	Apps       []PaymentApp `json:"apps"`
	Voided     bool         `json:"voided"`
}

func (f PaymentFields) normalized() PaymentFields {
	if f.Voided {
		return PaymentFields{Customer: f.Customer, Apps: []PaymentApp{}, Voided: true}
	}
	f.Ref = clipRunes(strings.TrimSpace(f.Ref), maxQBOPaymentRef)
	f.Memo = clipRunes(strings.TrimSpace(f.Memo), maxQBOPaymentNote)
	sum := map[string]int64{}
	for _, a := range f.Apps {
		sum[a.Invoice] += a.Cents
	}
	apps := make([]PaymentApp, 0, len(sum))
	for inv, c := range sum {
		apps = append(apps, PaymentApp{Invoice: inv, Cents: c})
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Invoice < apps[j].Invoice })
	f.Apps = apps
	return f
}

// Hash is a stable fingerprint of the synced fields.
func (f PaymentFields) Hash() string {
	b, _ := json.Marshal(f.normalized()) // plain struct of strings/numbers/bools: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sameMoney reports whether two payments have the same amount and settle the same invoices.
func (f PaymentFields) sameMoney(o PaymentFields) bool {
	a, b := f.normalized(), o.normalized()
	if a.TotalCents != b.TotalCents || len(a.Apps) != len(b.Apps) {
		return false
	}
	for i := range a.Apps {
		if a.Apps[i] != b.Apps[i] {
			return false
		}
	}
	return true
}

// qboLinkedTxn is a transaction a payment line settles.
type qboLinkedTxn struct {
	TxnID   string `json:"TxnId"`
	TxnType string `json:"TxnType"`
}

// qboPayment is the part of a QBO Payment object this sync reads.
type qboPayment struct {
	ID               string  `json:"Id"`
	SyncToken        string  `json:"SyncToken"`
	CustomerRef      qboRef  `json:"CustomerRef"`
	TotalAmt         float64 `json:"TotalAmt"`
	TxnDate          string  `json:"TxnDate"`
	PaymentRefNum    string  `json:"PaymentRefNum"`
	PrivateNote      string  `json:"PrivateNote"`
	PaymentMethodRef *qboRef `json:"PaymentMethodRef"`
	Line             []struct {
		Amount    float64        `json:"Amount"`
		LinkedTxn []qboLinkedTxn `json:"LinkedTxn"`
	} `json:"Line"`
	MetaData struct {
		LastUpdatedTime time.Time `json:"LastUpdatedTime"`
	} `json:"MetaData"`
}

// voided reports whether QuickBooks has voided the payment (it zeroes the total and
// leaves "Voided" as the memo).
func (q qboPayment) voided() bool {
	return q.TotalAmt == 0 && strings.EqualFold(strings.TrimSpace(q.PrivateNote), qboVoidedNote)
}

// fieldsFromQBOPayment reduces a QBO payment to the compared fields. The second value
// says why it cannot be held in StoneSuite ("" when it can): it applies a credit memo
// (those sync with credit memos) or is linked to something that is not an invoice.
func fieldsFromQBOPayment(q qboPayment) (PaymentFields, string) {
	f := PaymentFields{
		Customer: q.CustomerRef.Value, Date: q.TxnDate, Ref: q.PaymentRefNum, Memo: q.PrivateNote,
		TotalCents: toCents(q.TotalAmt), Apps: []PaymentApp{}, Voided: q.voided(),
	}
	if f.Voided {
		return f.normalized(), ""
	}
	for _, l := range q.Line {
		for _, t := range l.LinkedTxn {
			switch t.TxnType {
			case linkedInvoice:
				if len(l.LinkedTxn) == 1 {
					f.Apps = append(f.Apps, PaymentApp{Invoice: t.TxnID, Cents: toCents(l.Amount)})
				}
			case linkedCreditMemo:
				return f, reasonPayCreditApp
			default:
				return f, "it is linked to a " + t.TxnType + ", which StoneSuite cannot hold"
			}
		}
	}
	return f.normalized(), ""
}

// paymentBody builds the QBO request body for a payment that is not voided. A
// non-empty id makes it a sparse update; the payment method is sent when known.
func paymentBody(f PaymentFields, methodQBO, id, syncToken string) map[string]any {
	f = f.normalized()
	lines := make([]map[string]any, 0, len(f.Apps))
	for _, a := range f.Apps {
		lines = append(lines, map[string]any{
			"Amount":    fromCents(a.Cents),
			"LinkedTxn": []qboLinkedTxn{{TxnID: a.Invoice, TxnType: linkedInvoice}},
		})
	}
	body := map[string]any{
		"CustomerRef": qboRef{Value: f.Customer}, "TotalAmt": fromCents(f.TotalCents), "TxnDate": f.Date, "Line": lines,
	}
	if f.Ref != "" {
		body["PaymentRefNum"] = f.Ref
	}
	if f.Memo != "" || id != "" { // an update must be able to clear the memo
		body["PrivateNote"] = f.Memo
	}
	if methodQBO != "" {
		body["PaymentMethodRef"] = qboRef{Value: methodQBO}
	}
	if id != "" {
		body["Id"], body["SyncToken"], body["sparse"] = id, syncToken, true
	}
	return body
}
