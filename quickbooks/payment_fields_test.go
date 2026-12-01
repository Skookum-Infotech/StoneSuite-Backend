package quickbooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func decodePayment(t *testing.T, s string) qboPayment {
	t.Helper()
	var q qboPayment
	if err := json.Unmarshal([]byte(s), &q); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return q
}

func TestPaymentFieldsHash(t *testing.T) {
	base := PaymentFields{Customer: "9", Date: "2026-11-01", Ref: "CHK-1", TotalCents: 10000,
		Apps: []PaymentApp{{Invoice: "1", Cents: 4000}, {Invoice: "2", Cents: 6000}}}

	t.Run("the order the invoices are listed in does not matter", func(t *testing.T) {
		other := base
		other.Apps = []PaymentApp{{Invoice: "2", Cents: 6000}, {Invoice: "1", Cents: 4000}}
		if base.Hash() != other.Hash() {
			t.Fatal("order changed the hash")
		}
	})
	t.Run("two applications to one invoice add up", func(t *testing.T) {
		a := PaymentFields{Customer: "9", TotalCents: 100, Apps: []PaymentApp{{Invoice: "1", Cents: 100}}}
		b := PaymentFields{Customer: "9", TotalCents: 100, Apps: []PaymentApp{{Invoice: "1", Cents: 60}, {Invoice: "1", Cents: 40}}}
		if a.Hash() != b.Hash() {
			t.Fatal("split applications must hash like one")
		}
	})
	t.Run("a changed amount changes the hash", func(t *testing.T) {
		other := base
		other.TotalCents = 10001
		if base.Hash() == other.Hash() {
			t.Fatal("hash ignored the amount")
		}
	})
	t.Run("a reference longer than QuickBooks keeps is compared clipped", func(t *testing.T) {
		long := base
		long.Ref = "CHK-1" + strings.Repeat("x", 40)
		clipped := base
		clipped.Ref = long.Ref[:maxQBOPaymentRef]
		if long.Hash() != clipped.Hash() {
			t.Fatal("QuickBooks keeps 21 characters; the longer value must not read as an edit")
		}
	})
	t.Run("a voided payment is compared on that alone", func(t *testing.T) {
		a := PaymentFields{Customer: "9", Voided: true, TotalCents: 5, Apps: []PaymentApp{{Invoice: "1", Cents: 5}}}
		b := PaymentFields{Customer: "9", Voided: true}
		if a.Hash() != b.Hash() || a.Hash() == base.Hash() {
			t.Fatal("voided payments hash alike and differ from live ones")
		}
	})
}

func TestSameMoney(t *testing.T) {
	a := PaymentFields{TotalCents: 100, Apps: []PaymentApp{{Invoice: "1", Cents: 100}}}
	if !a.sameMoney(PaymentFields{TotalCents: 100, Apps: []PaymentApp{{Invoice: "1", Cents: 100}}, Memo: "different memo"}) {
		t.Error("a memo is not money")
	}
	if a.sameMoney(PaymentFields{TotalCents: 200, Apps: a.Apps}) {
		t.Error("a different total is different money")
	}
	if a.sameMoney(PaymentFields{TotalCents: 100, Apps: []PaymentApp{{Invoice: "2", Cents: 100}}}) {
		t.Error("a different invoice is different money")
	}
	if a.sameMoney(PaymentFields{TotalCents: 100}) {
		t.Error("an unapplied payment is not the same as an applied one")
	}
}

func TestFieldsFromQBOPayment(t *testing.T) {
	q := decodePayment(t, `{
		"Id":"41","SyncToken":"1","CustomerRef":{"value":"9"},"TotalAmt":150.00,"TxnDate":"2026-11-05",
		"PaymentRefNum":"CHK-77","PrivateNote":"deposit slip 4","PaymentMethodRef":{"value":"3"},
		"Line":[
		 {"Amount":100,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"}]},
		 {"Amount":30,"LinkedTxn":[{"TxnId":"8","TxnType":"Invoice"}]}
		]}`)
	f, why := fieldsFromQBOPayment(q)
	if why != "" {
		t.Fatalf("unexpected reason %q", why)
	}
	if f.Customer != "9" || f.Date != "2026-11-05" || f.Ref != "CHK-77" || f.Memo != "deposit slip 4" || f.TotalCents != 15000 {
		t.Errorf("header wrong: %+v", f)
	}
	if len(f.Apps) != 2 || f.Apps[0] != (PaymentApp{Invoice: "7", Cents: 10000}) || f.Apps[1] != (PaymentApp{Invoice: "8", Cents: 3000}) {
		t.Errorf("apps wrong (the 20.00 left over is unapplied): %+v", f.Apps)
	}

	t.Run("a credit memo application is left to credit memos", func(t *testing.T) {
		_, why := fieldsFromQBOPayment(decodePayment(t, `{"CustomerRef":{"value":"9"},"TotalAmt":0,
			"Line":[{"Amount":10,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"},{"TxnId":"2","TxnType":"CreditMemo"}]}]}`))
		if !strings.Contains(why, "credit memo") {
			t.Errorf("got %q", why)
		}
	})
	t.Run("a link to something that is not an invoice is not held", func(t *testing.T) {
		_, why := fieldsFromQBOPayment(decodePayment(t, `{"CustomerRef":{"value":"9"},"TotalAmt":5,
			"Line":[{"Amount":5,"LinkedTxn":[{"TxnId":"2","TxnType":"JournalEntry"}]}]}`))
		if !strings.Contains(why, "JournalEntry") {
			t.Errorf("got %q", why)
		}
	})
	t.Run("a fully unapplied payment has no lines to hold", func(t *testing.T) {
		f, why := fieldsFromQBOPayment(decodePayment(t, `{"CustomerRef":{"value":"9"},"TotalAmt":50,"Line":[]}`))
		if why != "" || len(f.Apps) != 0 || f.TotalCents != 5000 {
			t.Errorf("got %+v %q", f, why)
		}
	})
	t.Run("voided", func(t *testing.T) {
		v := decodePayment(t, `{"CustomerRef":{"value":"9"},"TotalAmt":0,"PrivateNote":"Voided"}`)
		f, why := fieldsFromQBOPayment(v)
		if why != "" || !f.Voided {
			t.Errorf("voided=%v why=%q", f.Voided, why)
		}
		if decodePayment(t, `{"TotalAmt":5,"PrivateNote":"Voided"}`).voided() {
			t.Error("a non-zero total is not a void")
		}
	})
}

func TestPaymentBody(t *testing.T) {
	f := PaymentFields{Customer: "9", Date: "2026-11-05", Ref: "CHK-77", Memo: "slip", TotalCents: 15000,
		Apps: []PaymentApp{{Invoice: "7", Cents: 10000}}}
	raw, _ := json.Marshal(paymentBody(f, "3", "", ""))
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["TotalAmt"].(float64) != 150 || got["TxnDate"] != "2026-11-05" || got["PaymentRefNum"] != "CHK-77" || got["PrivateNote"] != "slip" {
		t.Errorf("header wrong: %s", raw)
	}
	if got["PaymentMethodRef"].(map[string]any)["value"] != "3" {
		t.Errorf("method wrong: %s", raw)
	}
	if _, has := got["Id"]; has {
		t.Error("a create carries no Id")
	}
	line := got["Line"].([]any)[0].(map[string]any)
	link := line["LinkedTxn"].([]any)[0].(map[string]any)
	if line["Amount"].(float64) != 100 || link["TxnId"] != "7" || link["TxnType"] != "Invoice" {
		t.Errorf("line wrong: %s", raw)
	}

	up := paymentBody(PaymentFields{Customer: "9", Date: "2026-11-05", TotalCents: 100}, "", "41", "2")
	if up["Id"] != "41" || up["SyncToken"] != "2" || up["sparse"] != true {
		t.Errorf("an update is sparse with the id and token: %v", up)
	}
	if note, ok := up["PrivateNote"].(string); !ok || note != "" {
		t.Errorf("an update must be able to clear the memo: %v", up["PrivateNote"])
	}
	if _, has := up["PaymentMethodRef"]; has {
		t.Error("no method known: none sent")
	}
}

func TestLocalPaymentFields(t *testing.T) {
	customers := idx("cust-1", "9")
	invoices := idx("inv-1", "7")
	base := localPayment{CustomerUUID: "cust-1", Date: "2026-11-05", Ref: "R", Status: "APPV", Amount: 150,
		Apps: []localPaymentApp{{InvoiceUUID: "inv-1", InvoiceNumber: "INV-1", Amount: 100}}}

	f, why := base.fields(customers, invoices)
	if why != "" {
		t.Fatalf("unexpected reason %q", why)
	}
	if f.Customer != "9" || f.TotalCents != 15000 || len(f.Apps) != 1 || f.Apps[0] != (PaymentApp{Invoice: "7", Cents: 10000}) {
		t.Errorf("fields wrong: %+v", f)
	}

	t.Run("customer not linked", func(t *testing.T) {
		l := base
		l.CustomerUUID = "other"
		if _, why := l.fields(customers, invoices); why != reasonNoCustomer {
			t.Errorf("got %q", why)
		}
	})
	t.Run("an invoice it pays is not linked, and is named", func(t *testing.T) {
		l := base
		l.Apps = []localPaymentApp{{InvoiceUUID: "inv-9", InvoiceNumber: "INV-9", Amount: 1}}
		if _, why := l.fields(customers, invoices); !strings.Contains(why, "INV-9") {
			t.Errorf("got %q", why)
		}
	})
	t.Run("an unapplied payment can still be sent", func(t *testing.T) {
		l := base
		l.Apps = nil
		if _, why := l.fields(customers, invoices); why != "" {
			t.Errorf("got %q", why)
		}
	})
	t.Run("a voided payment needs only its customer", func(t *testing.T) {
		l := base
		l.Status, l.Apps = "VOID", nil
		f, why := l.fields(customers, invoices)
		if why != "" || !f.Voided {
			t.Errorf("voided=%v why=%q", f.Voided, why)
		}
	})
}
