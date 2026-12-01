package quickbooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFieldsFromQBOCreditMemo(t *testing.T) {
	q := decodeInvoice(t, `{
		"Id":"5","DocNumber":"CM-1","TxnDate":"2026-11-03","CustomerRef":{"value":"9"},"CustomerMemo":{"value":"sorry"},
		"TotalAmt":50,
		"Line":[
		 {"Amount":30,"DetailType":"SalesItemLineDetail","SalesItemLineDetail":{"ItemRef":{"value":"77"},"Qty":1}},
		 {"Amount":20,"DetailType":"SalesItemLineDetail","Description":"Slab","SalesItemLineDetail":{"ItemRef":{"value":"5"},"Qty":2}}
		]}`)
	f, why := fieldsFromQBOCreditMemo(q, "77")
	if why != "" {
		t.Fatalf("unexpected reason %q", why)
	}
	if f.Customer != "9" || f.Date != "2026-11-03" || f.Notes != "sorry" || f.Due != "" {
		t.Errorf("header wrong: %+v", f)
	}
	if len(f.Lines) != 2 || f.Lines[0].Item != creditLineItem || f.Lines[1].Item != "5" {
		t.Errorf("a line on the credit item becomes a credit line: %+v", f.Lines)
	}
	if !f.needsCreditItem() {
		t.Error("a credit line needs the credit item")
	}

	t.Run("a shipping charge cannot be held", func(t *testing.T) {
		_, why := fieldsFromQBOCreditMemo(decodeInvoice(t, `{"CustomerRef":{"value":"9"},"Line":[
			{"Amount":5,"DetailType":"SalesItemLineDetail","SalesItemLineDetail":{"ItemRef":{"value":"SHIPPING_ITEM_ID"}}}]}`), "77")
		if !strings.Contains(why, "shipping") {
			t.Errorf("got %q", why)
		}
	})
	t.Run("a line that is not an item is not held", func(t *testing.T) {
		_, why := fieldsFromQBOCreditMemo(decodeInvoice(t, `{"CustomerRef":{"value":"9"},"Line":[{"Amount":5,"DetailType":"DescriptionOnly"}]}`), "77")
		if why == "" {
			t.Error("expected a reason")
		}
	})
	t.Run("with no credit item yet, nothing is mistaken for one", func(t *testing.T) {
		f, _ := fieldsFromQBOCreditMemo(q, "")
		if f.Lines[0].Item != "77" {
			t.Errorf("got %q", f.Lines[0].Item)
		}
	})
}

func TestCreditMemoBody(t *testing.T) {
	f := InvoiceFields{
		Customer: "9", Date: "2026-11-03", Due: "2026-12-03", Notes: "sorry",
		Lines: []InvoiceLine{{Item: creditLineItem, Qty: 1000, Cents: 3000, Taxable: true}, {Item: "5", Qty: 2000, Cents: 2000}},
	}
	raw, _ := json.Marshal(creditMemoBody(f, "CM-1", "", "", "77"))
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["DocNumber"] != "CM-1" || got["TxnDate"] != "2026-11-03" {
		t.Errorf("header wrong: %s", raw)
	}
	if _, has := got["DueDate"]; has {
		t.Error("a credit memo has no due date")
	}
	lines := got["Line"].([]any)
	first := lines[0].(map[string]any)["SalesItemLineDetail"].(map[string]any)["ItemRef"].(map[string]any)["value"]
	second := lines[1].(map[string]any)["SalesItemLineDetail"].(map[string]any)["ItemRef"].(map[string]any)["value"]
	if first != "77" || second != "5" {
		t.Errorf("the credit line goes on the credit item: %s", raw)
	}
	if f.Lines[0].Item != creditLineItem {
		t.Error("the caller's fields must not be changed")
	}
}

func TestOnlyCreditLine(t *testing.T) {
	if !(InvoiceFields{Lines: []InvoiceLine{{Item: creditLineItem}}}).onlyCreditLine() {
		t.Error("one credit line with no description is an amount-only memo")
	}
	if (InvoiceFields{Lines: []InvoiceLine{{Item: creditLineItem, Desc: "Freight"}}}).onlyCreditLine() {
		t.Error("a described credit line is a free-text line")
	}
	if (InvoiceFields{Lines: []InvoiceLine{{Item: "5"}}}).onlyCreditLine() {
		t.Error("an item line is not a credit line")
	}
}

func TestLocalCreditMemoFields(t *testing.T) {
	customers := idx("cust-1", "9")
	items := idx("item-1", "5")
	base := localCreditMemo{CustomerUUID: "cust-1", Date: "2026-11-03", Status: "APPV", Subtotal: 100, Tax: 8, Grand: 108}

	t.Run("an amount-only memo is one credit line", func(t *testing.T) {
		f, why := base.fields(customers, items)
		if why != "" || len(f.Lines) != 1 || f.Lines[0].Item != creditLineItem || f.Lines[0].Cents != 10000 || !f.Lines[0].Taxable {
			t.Errorf("got %+v %q", f, why)
		}
		if !f.onlyCreditLine() {
			t.Error("it must read back as amount-only")
		}
	})
	t.Run("an empty memo has nothing to send", func(t *testing.T) {
		l := base
		l.Subtotal = 0
		if _, why := l.fields(customers, items); why != reasonNoLines {
			t.Errorf("got %q", why)
		}
	})
	t.Run("item lines and free-text lines", func(t *testing.T) {
		l := base
		l.Lines = []localInvoiceLine{
			{ItemUUID: "item-1", ItemName: "Slab", Qty: 2, Net: 60, Tax: 4},
			{ItemName: "Freight", Qty: 1, Net: 40},
		}
		f, why := l.fields(customers, items)
		if why != "" || len(f.Lines) != 2 || f.Lines[0].Item != "5" || f.Lines[1].Item != creditLineItem || f.Lines[1].Desc != "Freight" {
			t.Errorf("got %+v %q", f, why)
		}
	})
	t.Run("item not linked names the item", func(t *testing.T) {
		l := base
		l.Lines = []localInvoiceLine{{ItemUUID: "item-9", ItemName: "Granite", Qty: 1, Net: 1}}
		if _, why := l.fields(customers, items); !strings.Contains(why, "Granite") {
			t.Errorf("got %q", why)
		}
	})
	t.Run("customer not linked", func(t *testing.T) {
		l := base
		l.CustomerUUID = "other"
		if _, why := l.fields(customers, items); why != reasonNoCustomer {
			t.Errorf("got %q", why)
		}
	})
	t.Run("a negative adjustment is a discount, a positive one is refused", func(t *testing.T) {
		l := base
		l.Adjustment = -5
		if f, _ := l.fields(customers, items); f.DiscountCents != 500 {
			t.Errorf("discount = %d", f.DiscountCents)
		}
		l.Adjustment = 5
		if _, why := l.fields(customers, items); why != reasonPositiveAdj {
			t.Errorf("got %q", why)
		}
	})
	t.Run("voided needs only the customer", func(t *testing.T) {
		l := base
		l.Status = "VOID"
		if f, why := l.fields(customers, items); why != "" || !f.Voided {
			t.Errorf("got %+v %q", f, why)
		}
	})
}

func TestCreditAppFromQBO(t *testing.T) {
	ok := decodePayment(t, `{"Id":"90","SyncToken":"1","CustomerRef":{"value":"9"},"TotalAmt":0,
		"Line":[{"Amount":25,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"},{"TxnId":"5","TxnType":"CreditMemo"}]}]}`)
	app, isCredit, why := creditAppFromQBO(ok)
	if !isCredit || why != "" || app.Invoice != "7" || app.Memo != "5" || app.Cents != 2500 || app.PaymentID != "90" {
		t.Errorf("got %+v %v %q", app, isCredit, why)
	}

	split := decodePayment(t, `{"Id":"91","CustomerRef":{"value":"9"},"TotalAmt":0,"Line":[
		{"Amount":25,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"}]},{"Amount":25,"LinkedTxn":[{"TxnId":"5","TxnType":"CreditMemo"}]}]}`)
	if app, isCredit, why := creditAppFromQBO(split); !isCredit || why != "" || app.Cents != 2500 {
		t.Errorf("credit and invoice on separate lines is the same application: %+v %v %q", app, isCredit, why)
	}

	if _, isCredit, _ := creditAppFromQBO(decodePayment(t, `{"TotalAmt":10,"Line":[{"Amount":10,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"}]}]}`)); isCredit {
		t.Error("an ordinary payment is the payment sync's")
	}
	if _, isCredit, why := creditAppFromQBO(decodePayment(t, `{"TotalAmt":10,"Line":[{"Amount":10,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"},{"TxnId":"5","TxnType":"CreditMemo"}]}]}`)); !isCredit || why != reasonAppShape {
		t.Errorf("cash mixed with credit is not held: %v %q", isCredit, why)
	}
	if _, isCredit, why := creditAppFromQBO(decodePayment(t, `{"TotalAmt":0,"Line":[
		{"Amount":5,"LinkedTxn":[{"TxnId":"7","TxnType":"Invoice"},{"TxnId":"5","TxnType":"CreditMemo"}]},
		{"Amount":5,"LinkedTxn":[{"TxnId":"8","TxnType":"Invoice"},{"TxnId":"5","TxnType":"CreditMemo"}]}]}`)); !isCredit || why != reasonAppShape {
		t.Errorf("one credit over several invoices is not held: %v %q", isCredit, why)
	}
}

func TestCreditAppBody(t *testing.T) {
	raw, _ := json.Marshal(creditAppBody("9", "5", "7", "2026-11-03", 2500, "", ""))
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["TotalAmt"].(float64) != 0 || got["TxnDate"] != "2026-11-03" {
		t.Errorf("header wrong: %s", raw)
	}
	line := got["Line"].([]any)[0].(map[string]any)
	links := line["LinkedTxn"].([]any)
	if line["Amount"].(float64) != 25 || len(links) != 2 ||
		links[0].(map[string]any)["TxnType"] != "Invoice" || links[1].(map[string]any)["TxnType"] != "CreditMemo" {
		t.Errorf("line wrong: %s", raw)
	}
	if up := creditAppBody("9", "5", "7", "2026-11-03", 100, "90", "2"); up["Id"] != "90" || up["sparse"] != true {
		t.Errorf("an update is sparse with the id and token: %v", up)
	}
}

func TestAppHash(t *testing.T) {
	if appHash("5", "7", 100) == appHash("5", "7", 101) || appHash("5", "7", 100) == appHash("6", "7", 100) {
		t.Error("amount and both ends must change the hash")
	}
}

func TestCreditItemIsNotAnItem(t *testing.T) {
	if (qboItem{Name: " stonesuite credit ", Type: itemTypeService}).syncable() {
		t.Error("the credit item must never be synced as a StoneSuite item")
	}
	if !(qboItem{Name: "Granite", Type: itemTypeService}).syncable() {
		t.Error("a normal item still syncs")
	}
}
