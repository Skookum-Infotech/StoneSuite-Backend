package quickbooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func idx(pairs ...string) *mappingIndex {
	i := &mappingIndex{byLocal: map[string]Mapping{}, byQBO: map[string]Mapping{}}
	for n := 0; n+1 < len(pairs); n += 2 {
		i.set(Mapping{LocalID: pairs[n], QBOID: pairs[n+1]})
	}
	return i
}

func decodeInvoice(t *testing.T, s string) qboInvoice {
	t.Helper()
	var q qboInvoice
	if err := json.Unmarshal([]byte(s), &q); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return q
}

func TestInvoiceFieldsHash(t *testing.T) {
	base := InvoiceFields{Customer: "9", Date: "2026-11-01", Lines: []InvoiceLine{{Item: "5", Qty: 2000, Cents: 5000}}}
	t.Run("the tax code steers the body only, not the comparison", func(t *testing.T) {
		other := base
		other.Lines = []InvoiceLine{{Item: "5", Qty: 2000, Cents: 5000, Taxable: true}}
		if base.Hash() != other.Hash() {
			t.Fatal("Taxable must not change the hash")
		}
	})
	t.Run("a changed amount changes the hash", func(t *testing.T) {
		other := base
		other.Lines = []InvoiceLine{{Item: "5", Qty: 2000, Cents: 5001}}
		if base.Hash() == other.Hash() {
			t.Fatal("hash ignored the amount")
		}
	})
	t.Run("blanks around the memo do not count", func(t *testing.T) {
		a, b := base, base
		a.Notes, b.Notes = "thanks", "  thanks "
		if a.Hash() != b.Hash() {
			t.Fatal("whitespace changed the hash")
		}
	})
	t.Run("a voided invoice is compared on that alone", func(t *testing.T) {
		a := InvoiceFields{Customer: "9", Voided: true, Date: "2026-01-01", Lines: []InvoiceLine{{Item: "1", Cents: 100}}}
		b := InvoiceFields{Customer: "9", Voided: true}
		if a.Hash() != b.Hash() {
			t.Fatal("voided invoices with different content must hash the same")
		}
		if a.Hash() == base.Hash() {
			t.Fatal("voided must differ from live")
		}
	})
}

func TestIgnoringWhatLocalLacks(t *testing.T) {
	local := InvoiceFields{Date: "2026-11-01"}
	got := InvoiceFields{Date: "2026-11-01", Due: "2026-12-01"}.ignoringWhatLocalLacks(local)
	if got.Due != "" {
		t.Fatalf("a due date StoneSuite has none for must not read as an edit, got %q", got.Due)
	}
	local.Due = "2026-11-15"
	got = InvoiceFields{Due: "2026-12-01"}.ignoringWhatLocalLacks(local)
	if got.Due != "2026-12-01" {
		t.Fatalf("a real due date must be kept, got %q", got.Due)
	}
}

func TestSameLines(t *testing.T) {
	a := InvoiceFields{Lines: []InvoiceLine{{Item: "1", Qty: 1000, Cents: 100, Desc: "x"}}, ShipCents: 50}
	cases := []struct {
		name string
		b    InvoiceFields
		want bool
	}{
		{"equal", InvoiceFields{Lines: []InvoiceLine{{Item: "1", Qty: 1000, Cents: 100, Desc: " x "}}, ShipCents: 50}, true},
		{"other item", InvoiceFields{Lines: []InvoiceLine{{Item: "2", Qty: 1000, Cents: 100, Desc: "x"}}, ShipCents: 50}, false},
		{"other shipping", InvoiceFields{Lines: a.Lines, ShipCents: 0}, false},
		{"extra line", InvoiceFields{Lines: append(append([]InvoiceLine{}, a.Lines...), a.Lines...), ShipCents: 50}, false},
	}
	for _, c := range cases {
		if got := a.sameLines(c.b); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestFieldsFromQBOInvoice(t *testing.T) {
	q := decodeInvoice(t, `{
		"Id":"77","SyncToken":"2","DocNumber":"1001","TxnDate":"2026-11-02","DueDate":"2026-12-02",
		"CustomerRef":{"value":"9"},"CustomerMemo":{"value":"Thank you"},"TotalAmt":116.50,
		"TxnTaxDetail":{"TotalTax":8.50},
		"Line":[
		 {"Amount":50,"DetailType":"SalesItemLineDetail","Description":"Slab","SalesItemLineDetail":{"ItemRef":{"value":"5"},"Qty":2.5,"UnitPrice":20,"TaxCodeRef":{"value":"TAX"}}},
		 {"Amount":60,"DetailType":"SalesItemLineDetail","SalesItemLineDetail":{"ItemRef":{"value":"6"},"TaxCodeRef":{"value":"NON"}}},
		 {"Amount":10,"DetailType":"SalesItemLineDetail","SalesItemLineDetail":{"ItemRef":{"value":"SHIPPING_ITEM_ID"}}},
		 {"Amount":5,"DetailType":"DiscountLineDetail","DiscountLineDetail":{"PercentBased":false}},
		 {"Amount":110,"DetailType":"SubTotalLineDetail"}
		]}`)
	f, why := fieldsFromQBOInvoice(q)
	if why != "" {
		t.Fatalf("unexpected reason %q", why)
	}
	if f.Customer != "9" || f.Date != "2026-11-02" || f.Due != "2026-12-02" || f.Notes != "Thank you" {
		t.Errorf("header wrong: %+v", f)
	}
	if len(f.Lines) != 2 {
		t.Fatalf("want 2 item lines (shipping and subtotal are not items), got %d", len(f.Lines))
	}
	if l := f.Lines[0]; l.Item != "5" || l.Qty != 2500 || l.Cents != 5000 || !l.Taxable || l.Desc != "Slab" {
		t.Errorf("line 1 wrong: %+v", l)
	}
	if l := f.Lines[1]; l.Qty != 1000 || l.Taxable {
		t.Errorf("a line with no Qty is one unit, and NON is not taxable: %+v", l)
	}
	if f.ShipCents != 1000 || f.DiscountCents != 500 {
		t.Errorf("shipping %d discount %d", f.ShipCents, f.DiscountCents)
	}
	// 8.50 tax on the one taxed line of 50.00 = 17%.
	if got := q.taxRatePercent(); got != 17 {
		t.Errorf("tax rate = %v, want 17", got)
	}
}

func TestFieldsFromQBOInvoiceUnsupportedAndVoided(t *testing.T) {
	_, why := fieldsFromQBOInvoice(decodeInvoice(t, `{"CustomerRef":{"value":"9"},"Line":[{"Amount":5,"DetailType":"DescriptionOnly"}]}`))
	if !strings.Contains(why, "DescriptionOnly") {
		t.Errorf("a description-only line cannot be held, got %q", why)
	}
	_, why = fieldsFromQBOInvoice(decodeInvoice(t, `{"CustomerRef":{"value":"9"},"Line":[{"Amount":5,"DetailType":"SalesItemLineDetail","SalesItemLineDetail":{}}]}`))
	if why == "" {
		t.Error("a line with no item cannot be held")
	}
	v := decodeInvoice(t, `{"CustomerRef":{"value":"9"},"TotalAmt":0,"PrivateNote":"Voided","Line":[{"Amount":0,"DetailType":"DescriptionOnly"}]}`)
	f, why := fieldsFromQBOInvoice(v)
	if why != "" || !f.Voided {
		t.Errorf("a voided invoice is held as voided whatever its lines: voided=%v why=%q", f.Voided, why)
	}
	if decodeInvoice(t, `{"TotalAmt":10,"PrivateNote":"Voided"}`).voided() {
		t.Error("a non-zero total is not a void")
	}
}

func TestInvoiceBody(t *testing.T) {
	f := InvoiceFields{
		Customer: "9", Date: "2026-11-02", Due: "2026-12-02", Notes: "hi", ShipCents: 1000, DiscountCents: 500,
		Lines: []InvoiceLine{{Item: "5", Qty: 2500, Cents: 5000, Taxable: true, Desc: "Slab"}, {Item: "6", Qty: 1000, Cents: 600}},
	}
	b := invoiceBody(f, "INV-7", "", "")
	raw, _ := json.Marshal(b)
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["DocNumber"] != "INV-7" || got["TxnDate"] != "2026-11-02" || got["DueDate"] != "2026-12-02" {
		t.Errorf("header wrong: %s", raw)
	}
	if _, has := got["Id"]; has {
		t.Error("a create carries no Id")
	}
	lines := got["Line"].([]any)
	if len(lines) != 4 {
		t.Fatalf("2 items + shipping + discount = 4 lines, got %d", len(lines))
	}
	first := lines[0].(map[string]any)
	detail := first["SalesItemLineDetail"].(map[string]any)
	if first["Amount"].(float64) != 50 || detail["Qty"].(float64) != 2.5 || detail["UnitPrice"].(float64) != 20 {
		t.Errorf("line 1 money wrong: %v", first)
	}
	if detail["TaxCodeRef"].(map[string]any)["value"] != "TAX" || lines[1].(map[string]any)["SalesItemLineDetail"].(map[string]any)["TaxCodeRef"].(map[string]any)["value"] != "NON" {
		t.Errorf("tax codes wrong: %s", raw)
	}
	if lines[2].(map[string]any)["SalesItemLineDetail"].(map[string]any)["ItemRef"].(map[string]any)["value"] != "SHIPPING_ITEM_ID" {
		t.Errorf("shipping line wrong: %v", lines[2])
	}
	if lines[3].(map[string]any)["DetailType"] != "DiscountLineDetail" {
		t.Errorf("discount line wrong: %v", lines[3])
	}

	up := invoiceBody(InvoiceFields{Customer: "9", Date: "2026-11-02", Lines: []InvoiceLine{{Item: "5", Qty: 1000, Cents: 100}}}, "", "77", "3")
	if up["Id"] != "77" || up["SyncToken"] != "3" || up["sparse"] != true {
		t.Errorf("an update is sparse with the id and token: %v", up)
	}
	if memo, ok := up["CustomerMemo"].(qboRef); !ok || memo.Value != "" {
		t.Errorf("an update must be able to clear the memo: %v", up["CustomerMemo"])
	}
}

func TestLocalInvoiceFields(t *testing.T) {
	customers := idx("cust-1", "9")
	items := idx("item-1", "5")
	line := localInvoiceLine{ItemUUID: "item-1", ItemName: "Slab", Desc: "d", Qty: 2.5, Net: 50, Tax: 4}
	base := localInvoice{CustomerUUID: "cust-1", Date: "2026-11-02", Status: "SENT", Shipping: 10, Adjustment: -5, Lines: []localInvoiceLine{line}}

	f, why := base.fields(customers, items)
	if why != "" {
		t.Fatalf("unexpected reason %q", why)
	}
	if f.Customer != "9" || f.ShipCents != 1000 || f.DiscountCents != 500 || f.Lines[0].Item != "5" || f.Lines[0].Qty != 2500 || !f.Lines[0].Taxable {
		t.Errorf("fields wrong: %+v", f)
	}

	t.Run("customer not linked", func(t *testing.T) {
		l := base
		l.CustomerUUID = "other"
		if _, why := l.fields(customers, items); why != reasonNoCustomer {
			t.Errorf("got %q", why)
		}
	})
	t.Run("item not linked names the item", func(t *testing.T) {
		l := base
		l.Lines = []localInvoiceLine{{ItemUUID: "item-9", ItemName: "Granite", Qty: 1, Net: 1}}
		if _, why := l.fields(customers, items); !strings.Contains(why, "Granite") {
			t.Errorf("got %q", why)
		}
	})
	t.Run("free text line", func(t *testing.T) {
		l := base
		l.Lines = []localInvoiceLine{{Desc: "labour", Qty: 1, Net: 1}}
		if _, why := l.fields(customers, items); why != reasonFreeTextLine {
			t.Errorf("got %q", why)
		}
	})
	t.Run("no lines", func(t *testing.T) {
		l := base
		l.Lines = nil
		if _, why := l.fields(customers, items); why != reasonNoLines {
			t.Errorf("got %q", why)
		}
	})
	t.Run("positive adjustment", func(t *testing.T) {
		l := base
		l.Adjustment = 3
		if _, why := l.fields(customers, items); why != reasonPositiveAdj {
			t.Errorf("got %q", why)
		}
	})
	t.Run("a voided invoice needs only its customer", func(t *testing.T) {
		l := base
		l.Status, l.Lines = "VOID", nil
		f, why := l.fields(customers, items)
		if why != "" || !f.Voided {
			t.Errorf("voided=%v why=%q", f.Voided, why)
		}
	})
}

func TestUnitPrice(t *testing.T) {
	cases := []struct {
		net, qty int64
		want     float64
	}{
		{5000, 2500, 20},
		{10000, 3000, 33.33},
		{700, 0, 0},
	}
	for _, c := range cases {
		if got := unitPrice(c.net, c.qty); got != c.want {
			t.Errorf("unitPrice(%d,%d) = %v, want %v", c.net, c.qty, got, c.want)
		}
	}
}

func TestTotalNote(t *testing.T) {
	if totalNote(100, 100.004) != "" {
		t.Error("totals within half a cent agree")
	}
	if !strings.Contains(totalNote(100, 108.5), "108.50") {
		t.Error("a real difference is reported with both figures")
	}
}
