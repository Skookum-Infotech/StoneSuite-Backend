package quickbooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// EntityRefund is the qbo_entity_map / sync log entity type for customer refunds.
const EntityRefund = "refund"

// Limits of the two sides' text fields. A refund's reason is VARCHAR(150) in StoneSuite.
const (
	maxLocalRefundReason = 150
	maxQBORefundNote     = 4000
)

// RefundFields is the slice of a refund that is kept in step. StoneSuite never edits a
// refund's amount, so a changed total can only come from QuickBooks (see refundSync.pull).
type RefundFields struct {
	Customer   string `json:"customer"` // QuickBooks customer id
	Date       string `json:"date"`
	Ref        string `json:"ref"`
	Reason     string `json:"reason"`
	Memo       string `json:"memo"`
	TotalCents int64  `json:"total"`
}

func (f RefundFields) normalized() RefundFields {
	f.Ref = clipRunes(strings.TrimSpace(f.Ref), maxQBOPaymentRef)
	f.Reason = clipRunes(strings.TrimSpace(f.Reason), maxLocalRefundReason)
	f.Memo = clipRunes(strings.TrimSpace(f.Memo), maxQBORefundNote)
	return f
}

// Hash is a stable fingerprint of the synced fields.
func (f RefundFields) Hash() string {
	b, _ := json.Marshal(f.normalized()) // plain struct of strings/numbers: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// qboRefund is the part of a QBO RefundReceipt object this sync reads.
type qboRefund struct {
	ID               string  `json:"Id"`
	SyncToken        string  `json:"SyncToken"`
	DocNumber        string  `json:"DocNumber"`
	TxnDate          string  `json:"TxnDate"`
	CustomerRef      qboRef  `json:"CustomerRef"`
	CustomerMemo     *qboRef `json:"CustomerMemo"`
	PrivateNote      string  `json:"PrivateNote"`
	PaymentRefNum    string  `json:"PaymentRefNum"`
	PaymentMethodRef *qboRef `json:"PaymentMethodRef"`
	TotalAmt         float64 `json:"TotalAmt"`
	MetaData         struct {
		LastUpdatedTime time.Time `json:"LastUpdatedTime"`
	} `json:"MetaData"`
}

// voided reports whether QuickBooks has voided the receipt (it zeroes the total and
// leaves "Voided" as the memo).
func (q qboRefund) voided() bool {
	return q.TotalAmt == 0 && strings.EqualFold(strings.TrimSpace(q.PrivateNote), qboVoidedNote)
}

// fieldsFromQBORefund reduces a QBO refund receipt to the compared fields.
func fieldsFromQBORefund(q qboRefund) RefundFields {
	f := RefundFields{Customer: q.CustomerRef.Value, Date: q.TxnDate, Ref: q.PaymentRefNum, Memo: q.PrivateNote, TotalCents: toCents(q.TotalAmt)}
	if q.CustomerMemo != nil {
		f.Reason = q.CustomerMemo.Value
	}
	return f.normalized()
}

// refundBody builds the QBO request body. A create is one line for the whole amount on
// the refund item, paid out of the bank account; an update (non-empty id) is sparse and
// carries only the header fields, because the amount never changes here.
func refundBody(f RefundFields, docNumber, methodQBO, itemID, bankID, id, syncToken string) map[string]any {
	f = f.normalized()
	body := map[string]any{"CustomerRef": qboRef{Value: f.Customer}, "TxnDate": f.Date}
	if f.Ref != "" {
		body["PaymentRefNum"] = f.Ref
	}
	if f.Reason != "" || id != "" { // an update must be able to clear these
		body["CustomerMemo"] = qboRef{Value: f.Reason}
	}
	if f.Memo != "" || id != "" {
		body["PrivateNote"] = f.Memo
	}
	if methodQBO != "" {
		body["PaymentMethodRef"] = qboRef{Value: methodQBO}
	}
	if id != "" {
		body["Id"], body["SyncToken"], body["sparse"] = id, syncToken, true
		return body
	}
	amount := fromCents(f.TotalCents)
	body["DepositToAccountRef"] = qboRef{Value: bankID}
	if docNumber != "" {
		body["DocNumber"] = clipRunes(docNumber, maxQBODocNumber)
	}
	body["Line"] = []map[string]any{{
		"DetailType": lineDetailSales, "Amount": amount,
		"SalesItemLineDetail": map[string]any{"ItemRef": qboRef{Value: itemID}, "Qty": 1, "UnitPrice": amount, "TaxCodeRef": qboRef{Value: taxCodeNone}},
	}}
	return body
}
