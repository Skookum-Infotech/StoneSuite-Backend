package airouter

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mustSlots decodes a JSON object into rawSlots.
func mustSlots(t *testing.T, s string) rawSlots {
	t.Helper()
	var out rawSlots
	require.NoError(t, json.Unmarshal([]byte(s), &out))
	return out
}

// normaliseSlots re-encodes every value so equal JSON compares equal.
func normaliseSlots(in rawSlots) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		var x any
		if err := json.Unmarshal(v, &x); err == nil {
			out[k] = x
		}
	}
	return out
}

func TestSanitizeSlots(t *testing.T) {
	tests := []struct {
		name     string
		template string
		slots    string
		want     string
	}{
		{"drops disallowed slots", TmplLookupRecord, `{"record_type":"invoice","number":"INV-1","status":"paid"}`, `{"record_type":"invoice","number":"INV-1"}`},
		{"help allows no slots", TmplHelp, `{"record_type":"quote"}`, `{}`},
		{"unknown template drops all", "bogus", `{"record_type":"quote"}`, `{}`},
		{"false and zero are absent", TmplListRecords, `{"record_type":"invoice","overdue":false,"amount_min":0,"amount_max":0.0}`, `{"record_type":"invoice"}`},
		{"true and non-zero kept", TmplListRecords, `{"overdue":true,"amount_min":2500.5}`, `{"overdue":true,"amount_min":2500.5}`},
		{"vendor-side type moves customer to vendor", TmplListRecords, `{"record_type":"purchase_order","customer_name":"Arizona Tile"}`, `{"record_type":"purchase_order","vendor_name":"Arizona Tile"}`},
		{"customer-side type moves vendor to customer", TmplSumAmount, `{"record_type":"invoice","vendor_name":"Acme"}`, `{"record_type":"invoice","customer_name":"Acme"}`},
		{"both names set are left alone", TmplListRecords, `{"record_type":"vendor_bill","customer_name":"A","vendor_name":"B"}`, `{"record_type":"vendor_bill","customer_name":"A","vendor_name":"B"}`},
		{"no record type leaves names", TmplARFollowup, `{"customer_name":"Acme"}`, `{"customer_name":"Acme"}`},
		{"product phrase is not a name", TmplReorderLowStock, `{"vendor_name":"quartz slabs"}`, `{}`},
		{"company with a product word is kept", TmplReorderLowStock, `{"vendor_name":"Granite Depot"}`, `{"vendor_name":"Granite Depot"}`},
		{"placeholder strings", TmplListRecords, `{"status":"none","customer_name":" N/A ","vendor_name":"Unknown","date_field":"ANY","date_from":"all","date_to":"","record_type":"null"}`, `{}`},
		{"explicit null", TmplListRecords, `{"status":null,"record_type":"invoice"}`, `{"record_type":"invoice"}`},
		{"number upper-cased and trimmed", TmplLookupRecord, `{"record_type":"invoice","number":"  inv-1042 "}`, `{"record_type":"invoice","number":"INV-1042"}`},
		{"strings trimmed, case kept", TmplCustomerBrief, `{"customer_name":"  Acme Stone  "}`, `{"customer_name":"Acme Stone"}`},
		{"days zero dropped", TmplFollowupStale, `{"days":0}`, `{}`},
		{"days kept", TmplFollowupStale, `{"days":10}`, `{"days":10}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeSlots(tc.template, mustSlots(t, tc.slots))
			assert.Equal(t, normaliseSlots(mustSlots(t, tc.want)), normaliseSlots(got))
			assert.Len(t, got, len(mustSlots(t, tc.want)))
		})
	}
}

func TestSanitizeSlotsDoesNotMutateInput(t *testing.T) {
	in := mustSlots(t, `{"record_type":"quote"}`)
	_ = sanitizeSlots(TmplHelp, in)
	assert.Len(t, in, 1)
}
