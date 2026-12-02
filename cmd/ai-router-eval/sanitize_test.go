package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeOutput(t *testing.T) {
	tests := []struct {
		name     string
		template string
		slots    string
		want     string
	}{
		{"drops disallowed slots", tmplLookupRecord, `{"record_type":"invoice","number":"INV-1","status":"paid"}`, `{"record_type":"invoice","number":"INV-1"}`},
		{"help allows no slots", tmplHelp, `{"record_type":"quote"}`, `{}`},
		{"unknown template drops all", "bogus", `{"record_type":"quote"}`, `{}`},
		{"false and zero are absent", tmplListRecords, `{"record_type":"invoice","overdue":false,"amount_min":0,"amount_max":0.0}`, `{"record_type":"invoice"}`},
		{"true and non-zero kept", tmplListRecords, `{"overdue":true,"amount_min":2500.5}`, `{"overdue":true,"amount_min":2500.5}`},
		{"vendor-side type moves customer to vendor", tmplListRecords, `{"record_type":"purchase_order","customer_name":"Arizona Tile"}`, `{"record_type":"purchase_order","vendor_name":"Arizona Tile"}`},
		{"customer-side type moves vendor to customer", tmplSumAmount, `{"record_type":"invoice","vendor_name":"Acme"}`, `{"record_type":"invoice","customer_name":"Acme"}`},
		{"both names set are left alone", tmplListRecords, `{"record_type":"vendor_bill","customer_name":"A","vendor_name":"B"}`, `{"record_type":"vendor_bill","customer_name":"A","vendor_name":"B"}`},
		{"no record type leaves names", tmplARFollowup, `{"customer_name":"Acme"}`, `{"customer_name":"Acme"}`},
		{"product phrase is not a name", tmplReorderLowStock, `{"vendor_name":"quartz slabs"}`, `{}`},
		{"company with a product word is kept", tmplReorderLowStock, `{"vendor_name":"Granite Depot"}`, `{"vendor_name":"Granite Depot"}`},
		{"placeholder strings", tmplListRecords, `{"status":"none","customer_name":" N/A ","vendor_name":"Unknown","date_field":"ANY","date_from":"all","date_to":"","record_type":"null"}`, `{}`},
		{"explicit null", tmplListRecords, `{"status":null,"record_type":"invoice"}`, `{"record_type":"invoice"}`},
		{"number upper-cased and trimmed", tmplLookupRecord, `{"record_type":"invoice","number":"  inv-1042 "}`, `{"record_type":"invoice","number":"INV-1042"}`},
		{"strings trimmed, case kept", tmplCustomerBrief, `{"customer_name":"  Acme Stone  "}`, `{"customer_name":"Acme Stone"}`},
		{"days zero dropped", tmplFollowupStale, `{"days":0}`, `{}`},
		{"days kept", tmplFollowupStale, `{"days":10}`, `{"days":10}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := Output{Template: tc.template, Slots: mustSlots(t, tc.slots)}
			got := sanitizeOutput(in)
			assert.Equal(t, tc.template, got.Template)
			assert.Equal(t, normaliseSlots(mustSlots(t, tc.want)), normaliseSlots(got.Slots))
			assert.Len(t, got.Slots, len(mustSlots(t, tc.want)))
		})
	}
}

func TestSanitizeOutputDoesNotMutateInput(t *testing.T) {
	conf := 0.5
	in := Output{Template: tmplHelp, Confidence: &conf, Slots: mustSlots(t, `{"record_type":"quote"}`)}
	got := sanitizeOutput(in)
	assert.Len(t, in.Slots, 1)
	assert.Equal(t, &conf, got.Confidence)
}
