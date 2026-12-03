package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// mustSlots builds a Slots bag from a JSON object literal.
func mustSlots(t *testing.T, s string) Slots {
	t.Helper()
	var out Slots
	assert.NoError(t, json.Unmarshal([]byte(s), &out))
	return out
}

func TestScoreCase(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		expTemplate  string
		expSlots     string
		wantValid    bool
		wantTemplate bool
		wantSlots    bool
		wantResult   map[string]string
	}{
		{
			name: "exact match", raw: `{"template":"count_records","confidence":0.9,"slots":{"record_type":"invoice","status":"draft"}}`,
			expTemplate: "count_records", expSlots: `{"record_type":"invoice","status":"draft"}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"record_type": outcomeOK, "status": outcomeOK},
		},
		{
			name: "case-insensitive names and trim", raw: `{"template":"customer_brief","slots":{"customer_name":"  ACME corp "}}`,
			expTemplate: "customer_brief", expSlots: `{"customer_name":"Acme Corp"}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"customer_name": outcomeOK},
		},
		{
			name: "number 5000 vs 5000.0", raw: `{"template":"list_records","slots":{"amount_min":5000.0}}`,
			expTemplate: "list_records", expSlots: `{"amount_min":5000}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"amount_min": outcomeOK},
		},
		{
			name: "wrong number value", raw: `{"template":"list_records","slots":{"amount_min":500}}`,
			expTemplate: "list_records", expSlots: `{"amount_min":5000}`,
			wantValid: true, wantTemplate: true, wantSlots: false,
			wantResult: map[string]string{"amount_min": outcomeWrong},
		},
		{
			name: "string where number expected is rejected by Parse", raw: `{"template":"list_records","slots":{"amount_min":"5000"}}`,
			expTemplate: "list_records", expSlots: `{"amount_min":5000}`,
			wantValid: true, wantTemplate: true, wantSlots: false,
			wantResult: map[string]string{"amount_min": outcomeMissing},
		},
		{
			name: "missing slot", raw: `{"template":"lookup_record","slots":{"record_type":"invoice"}}`,
			expTemplate: "lookup_record", expSlots: `{"record_type":"invoice","number":"INV-1042"}`,
			wantValid: true, wantTemplate: true, wantSlots: false,
			wantResult: map[string]string{"record_type": outcomeOK, "number": outcomeMissing},
		},
		{
			name: "extra slot", raw: `{"template":"count_records","slots":{"record_type":"invoice","overdue":true}}`,
			expTemplate: "count_records", expSlots: `{"record_type":"invoice"}`,
			wantValid: true, wantTemplate: true, wantSlots: false,
			wantResult: map[string]string{"record_type": outcomeOK, "overdue": outcomeExtra},
		},
		{
			name: "boolean false is sanitized away", raw: `{"template":"count_records","slots":{"record_type":"invoice","overdue":false}}`,
			expTemplate: "count_records", expSlots: `{"record_type":"invoice"}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"record_type": outcomeOK},
		},
		{
			name: "placeholder strings and zero are sanitized away", raw: `{"template":"list_records","slots":{"record_type":"invoice","status":"None","customer_name":"n/a","amount_min":0}}`,
			expTemplate: "list_records", expSlots: `{"record_type":"invoice"}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"record_type": outcomeOK},
		},
		{
			name: "slot not allowed by template is dropped before scoring", raw: `{"template":"lookup_record","slots":{"record_type":"invoice","number":"inv-7","status":"paid"}}`,
			expTemplate: "lookup_record", expSlots: `{"record_type":"invoice","number":"INV-7"}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"record_type": outcomeOK, "number": outcomeOK},
		},
		{
			name: "wrong template", raw: `{"template":"list_records","slots":{}}`,
			expTemplate: "help", expSlots: `{}`,
			wantValid: true, wantTemplate: false, wantSlots: true,
			wantResult: map[string]string{},
		},
		{
			name: "invalid json", raw: `not json`,
			expTemplate: "count_records", expSlots: `{"record_type":"invoice"}`,
			wantValid: false, wantTemplate: false, wantSlots: false,
			wantResult: map[string]string{"record_type": outcomeMissing},
		},
		{
			name: "missing required slots object is invalid", raw: `{"template":"help"}`,
			expTemplate: "help", expSlots: `{}`,
			wantValid: false, wantTemplate: false, wantSlots: false,
			wantResult: map[string]string{},
		},
		{
			name: "empty slot omission", raw: `{"template":"count_records","slots":{"record_type":"invoice","status":"","customer_name":null,"vendor_name":"  "}}`,
			expTemplate: "count_records", expSlots: `{"record_type":"invoice"}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{"record_type": outcomeOK},
		},
		{
			name: "expected empty slots are ignored too", raw: `{"template":"help","slots":{}}`,
			expTemplate: "help", expSlots: `{"status":""}`,
			wantValid: true, wantTemplate: true, wantSlots: true,
			wantResult: map[string]string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := scoreCase(tc.raw, Expect{Template: tc.expTemplate, Slots: mustSlots(t, tc.expSlots)})
			assert.Equal(t, tc.wantValid, got.JSONValid, "json_valid")
			assert.Equal(t, tc.wantTemplate, got.TemplateOK, "template_ok")
			assert.Equal(t, tc.wantSlots, got.SlotsOK, "slots_ok")
			assert.Equal(t, tc.wantResult, got.SlotResult)
		})
	}
}

func TestPercentileMS(t *testing.T) {
	tests := []struct {
		name string
		in   []int64
		p    float64
		want int64
	}{
		{"empty", nil, percentileP50, 0},
		{"p50 of five", []int64{500, 100, 300, 200, 400}, percentileP50, 300},
		{"p95 of five", []int64{500, 100, 300, 200, 400}, percentileP95, 500},
		{"single", []int64{42}, percentileP95, 42},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, percentileMS(tc.in, tc.p))
		})
	}
}

func TestScoreCaseRouteRejectedByParse(t *testing.T) {
	// Valid shape, but "Draft" is not a status enum value: production would reject the route.
	got := scoreCase(`{"template":"count_records","slots":{"record_type":"invoice","status":"Draft"}}`,
		Expect{Template: "count_records", Slots: mustSlots(t, `{"record_type":"invoice","status":"draft"}`)})
	assert.True(t, got.JSONValid)
	assert.True(t, got.TemplateOK, "template_ok uses the raw template field")
	assert.False(t, got.SlotsOK)
	assert.Equal(t, map[string]string{"record_type": outcomeMissing, "status": outcomeMissing}, got.SlotResult)
}
