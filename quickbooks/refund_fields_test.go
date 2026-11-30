package quickbooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func decodeRefund(t *testing.T, s string) qboRefund {
	t.Helper()
	var q qboRefund
	if err := json.Unmarshal([]byte(s), &q); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return q
}

func TestRefundFieldsHash(t *testing.T) {
	base := RefundFields{Customer: "9", Date: "2026-11-10", Ref: "CHK-9", Reason: "Returned slab", TotalCents: 5000}
	t.Run("blanks around text do not count", func(t *testing.T) {
		other := base
		other.Reason = "  Returned slab "
		if base.Hash() != other.Hash() {
			t.Fatal("whitespace changed the hash")
		}
	})
	t.Run("a changed amount changes the hash", func(t *testing.T) {
		other := base
		other.TotalCents = 5001
		if base.Hash() == other.Hash() {
			t.Fatal("hash ignored the amount")
		}
	})
	t.Run("a reason longer than StoneSuite keeps is compared clipped", func(t *testing.T) {
		long, clipped := base, base
		long.Reason = strings.Repeat("r", maxLocalRefundReason+40)
		clipped.Reason = strings.Repeat("r", maxLocalRefundReason)
		if long.Hash() != clipped.Hash() {
			t.Fatal("the longer reason must not read as an edit")
		}
	})
}

func TestFieldsFromQBORefund(t *testing.T) {
	q := decodeRefund(t, `{"Id":"31","SyncToken":"0","DocNumber":"RFND-000004","TxnDate":"2026-11-10","CustomerRef":{"value":"9"},
		"CustomerMemo":{"value":"Returned slab"},"PrivateNote":"bank ref 12","PaymentRefNum":"CHK-9","TotalAmt":50.00,
		"PaymentMethodRef":{"value":"3"}}`)
	f := fieldsFromQBORefund(q)
	if f.Customer != "9" || f.Date != "2026-11-10" || f.Ref != "CHK-9" || f.Reason != "Returned slab" || f.Memo != "bank ref 12" || f.TotalCents != 5000 {
		t.Errorf("got %+v", f)
	}
	if q.voided() {
		t.Error("a normal receipt is not voided")
	}
	if !decodeRefund(t, `{"TotalAmt":0,"PrivateNote":"Voided"}`).voided() {
		t.Error("a zero total with a Voided memo is a void")
	}
	if decodeRefund(t, `{"TotalAmt":5,"PrivateNote":"Voided"}`).voided() {
		t.Error("a non-zero total is not a void")
	}
}

func TestRefundBody(t *testing.T) {
	f := RefundFields{Customer: "9", Date: "2026-11-10", Ref: "CHK-9", Reason: "Returned slab", Memo: "note", TotalCents: 5000}

	raw, _ := json.Marshal(refundBody(f, "RFND-000004", "3", "77", "35", "", ""))
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["DocNumber"] != "RFND-000004" || got["TxnDate"] != "2026-11-10" || got["PaymentRefNum"] != "CHK-9" {
		t.Errorf("header wrong: %s", raw)
	}
	if got["DepositToAccountRef"].(map[string]any)["value"] != "35" || got["PaymentMethodRef"].(map[string]any)["value"] != "3" {
		t.Errorf("account or method wrong: %s", raw)
	}
	lines := got["Line"].([]any)
	if len(lines) != 1 {
		t.Fatalf("a create is one line for the whole amount, got %d", len(lines))
	}
	line := lines[0].(map[string]any)
	detail := line["SalesItemLineDetail"].(map[string]any)
	if line["Amount"].(float64) != 50 || detail["ItemRef"].(map[string]any)["value"] != "77" ||
		detail["TaxCodeRef"].(map[string]any)["value"] != "NON" {
		t.Errorf("line wrong (on the refund item, untaxed): %s", raw)
	}

	up := refundBody(f, "RFND-000004", "", "77", "35", "31", "2")
	if up["Id"] != "31" || up["SyncToken"] != "2" || up["sparse"] != true {
		t.Errorf("an update is sparse with the id and token: %v", up)
	}
	for _, k := range []string{"Line", "DepositToAccountRef", "DocNumber"} {
		if _, has := up[k]; has {
			t.Errorf("an update must not resend %s: the amount and account never change", k)
		}
	}
	cleared := refundBody(RefundFields{Customer: "9", Date: "2026-11-10"}, "", "", "", "", "31", "2")
	if v, ok := cleared["CustomerMemo"].(qboRef); !ok || v.Value != "" {
		t.Errorf("an update must be able to clear the reason: %v", cleared["CustomerMemo"])
	}
}

func TestLocalRefundFields(t *testing.T) {
	customers := idx("cust-1", "9")
	base := localRefund{CustomerUUID: "cust-1", Date: "2026-11-10", Ref: "CHK-9", Reason: "Returned", Amount: 50, Status: "SENT"}
	f, why := base.fields(customers)
	if why != "" || f.Customer != "9" || f.TotalCents != 5000 || f.Reason != "Returned" {
		t.Errorf("got %+v %q", f, why)
	}
	base.CustomerUUID = "other"
	if _, why := base.fields(customers); why != reasonNoCustomer {
		t.Errorf("got %q", why)
	}
}

func TestOnlySentRefundsGo(t *testing.T) {
	for status, want := range map[string]bool{"PEND": false, "APPV": false, "SENT": true, "VOID": false} {
		if refundSyncStatuses[status] != want {
			t.Errorf("status %s: got %v want %v", status, refundSyncStatuses[status], want)
		}
	}
}

func TestRefundItemIsNotAnItem(t *testing.T) {
	if (qboItem{Name: "StoneSuite Refund", Type: itemTypeService}).syncable() {
		t.Error("the refund item must never be synced as a StoneSuite item")
	}
	if !isPlaceholderItem(" stonesuite credit ") || isPlaceholderItem("Granite") {
		t.Error("placeholder detection wrong")
	}
}
