package airouter

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// day builds a UTC date.
func day(y int, m time.Month, d int) *time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return &t
}

func TestParseValid(t *testing.T) {
	f2500, f100 := 2500.0, 100.0
	ten := 10
	allTypes := RecordTypes
	tests := []struct {
		name  string
		raw   string
		types []string
		want  Route
	}{
		{"lookup upper-cased", `{"template":"lookup_record","slots":{"record_type":"invoice","number":" inv-1042 "}}`, allTypes,
			Route{Template: TmplLookupRecord, Slots: Slots{RecordType: "invoice", Number: "INV-1042"}}},
		{"count with filters", `{"template":"count_records","slots":{"record_type":"quote","status":"draft","date_field":"created","date_from":"2026-10-01","date_to":"2026-10-31"}}`, allTypes,
			Route{Template: TmplCountRecords, Slots: Slots{RecordType: "quote", Status: StatusDraft, DateField: DateFieldCreated,
				DateFrom: day(2026, time.October, 1), DateTo: day(2026, time.October, 31)}}},
		{"sum with amounts and overdue", `{"template":"sum_amount","slots":{"record_type":"invoice","customer_name":"Northwind","amount_min":2500,"amount_max":2500,"overdue":true}}`, []string{"invoice"},
			Route{Template: TmplSumAmount, Slots: Slots{RecordType: "invoice", CustomerName: "Northwind", AmountMin: &f2500, AmountMax: &f2500, Overdue: true}}},
		{"name side fixed", `{"template":"list_records","slots":{"record_type":"purchase_order","customer_name":"Pinecrest"}}`, allTypes,
			Route{Template: TmplListRecords, Slots: Slots{RecordType: "purchase_order", VendorName: "Pinecrest"}}},
		{"placeholders dropped", `{"template":"list_records","slots":{"record_type":"invoice","status":"none","customer_name":"n/a","overdue":false}}`, allTypes,
			Route{Template: TmplListRecords, Slots: Slots{RecordType: "invoice"}}},
		{"days", `{"template":"followup_stale_quotes","slots":{"days":10}}`, nil,
			Route{Template: TmplFollowupStale, Slots: Slots{Days: &ten}}},
		{"help drops slots", `{"template":"help","slots":{"record_type":"quote"}}`, nil,
			Route{Template: TmplHelp}},
		{"missing slots object", `{"template":"unsupported"}`, nil,
			Route{Template: TmplUnsupported}},
		{"from equals to", `{"template":"list_records","slots":{"record_type":"invoice","date_from":"2026-10-01","date_to":"2026-10-01"}}`, allTypes,
			Route{Template: TmplListRecords, Slots: Slots{RecordType: "invoice", DateFrom: day(2026, time.October, 1), DateTo: day(2026, time.October, 1)}}},
		{"amount min 100 only", `{"template":"count_records","slots":{"record_type":"invoice","amount_min":100}}`, allTypes,
			Route{Template: TmplCountRecords, Slots: Slots{RecordType: "invoice", AmountMin: &f100}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.raw, tc.types)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseInvalid(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		types []string
	}{
		{"not json", `nope`, RecordTypes},
		{"empty", ``, RecordTypes},
		{"unknown template", `{"template":"drop_tables","slots":{}}`, RecordTypes},
		{"empty template", `{"slots":{}}`, RecordTypes},
		{"bad record type enum", `{"template":"count_records","slots":{"record_type":"widget"}}`, RecordTypes},
		{"record type not granted", `{"template":"count_records","slots":{"record_type":"invoice"}}`, []string{"quote"}},
		{"no grants at all", `{"template":"count_records","slots":{"record_type":"invoice"}}`, nil},
		{"bad status", `{"template":"count_records","slots":{"record_type":"invoice","status":"nearly_paid"}}`, RecordTypes},
		{"bad date field", `{"template":"count_records","slots":{"record_type":"invoice","date_field":"shipped"}}`, RecordTypes},
		{"bad date format", `{"template":"count_records","slots":{"record_type":"invoice","date_from":"10/01/2026"}}`, RecordTypes},
		{"impossible date", `{"template":"count_records","slots":{"record_type":"invoice","date_from":"2026-02-30"}}`, RecordTypes},
		{"from after to", `{"template":"count_records","slots":{"record_type":"invoice","date_from":"2026-11-01","date_to":"2026-10-01"}}`, RecordTypes},
		{"negative amount min", `{"template":"count_records","slots":{"record_type":"invoice","amount_min":-5}}`, RecordTypes},
		{"negative amount max", `{"template":"count_records","slots":{"record_type":"invoice","amount_max":-1}}`, RecordTypes},
		{"min above max", `{"template":"count_records","slots":{"record_type":"invoice","amount_min":10,"amount_max":5}}`, RecordTypes},
		{"amount is string", `{"template":"count_records","slots":{"record_type":"invoice","amount_min":"lots"}}`, RecordTypes},
		{"days too big", `{"template":"followup_stale_quotes","slots":{"days":366}}`, RecordTypes},
		{"days negative", `{"template":"followup_stale_quotes","slots":{"days":-3}}`, RecordTypes},
		{"days fractional", `{"template":"followup_stale_quotes","slots":{"days":2.5}}`, RecordTypes},
		{"name is number", `{"template":"customer_brief","slots":{"customer_name":42}}`, RecordTypes},
		{"overdue is string", `{"template":"count_records","slots":{"record_type":"invoice","overdue":"yes"}}`, RecordTypes},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.raw, tc.types)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalid)
		})
	}
}

func TestParseDaysBounds(t *testing.T) {
	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{`{"template":"followup_stale_quotes","slots":{"days":1}}`, true},
		{`{"template":"followup_stale_quotes","slots":{"days":365}}`, true},
		{`{"template":"followup_stale_quotes","slots":{"days":366}}`, false},
	} {
		_, err := Parse(tc.raw, nil)
		assert.Equal(t, tc.ok, err == nil, tc.raw)
	}
}

// TestParseDisallowedSlotsAreDropped checks slots a template does not allow never reach the route.
func TestParseDisallowedSlotsAreDropped(t *testing.T) {
	got, err := Parse(`{"template":"lookup_record","slots":{"record_type":"invoice","number":"INV-1","status":"paid","amount_min":5}}`, RecordTypes)
	require.NoError(t, err)
	assert.Equal(t, Slots{RecordType: "invoice", Number: "INV-1"}, got.Slots)
}
