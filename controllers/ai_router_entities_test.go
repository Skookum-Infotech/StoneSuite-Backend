package controllers

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/airouter"
	"stonesuite-backend/globalsearch"
)

func TestPickEntity(t *testing.T) {
	r := func(id, name string) globalsearch.Result { return globalsearch.Result{ID: id, DisplayName: name} }
	tests := []struct {
		name        string
		query       string
		results     []globalsearch.Result
		wantID      string
		wantClarify string
	}{
		{"none", "Zed", nil, "", `I couldn't find a customer named "Zed". Check the spelling or pick one from Customers.`},
		{"single non-exact result resolves", "acme", []globalsearch.Result{r("1", "Acme Stone")}, "1", ""},
		{"exact match among several resolves", "acme stone", []globalsearch.Result{r("1", "Acme Stone"), r("2", "Acme Stone Supply")}, "1", ""},
		{"several non-exact ask which", "acme", []globalsearch.Result{r("1", "Acme A"), r("2", "Acme B")}, "", "Which customer did you mean: Acme A or Acme B?"},
		{"two exact ask which", "acme", []globalsearch.Result{r("1", "Acme"), r("2", "ACME"), r("3", "Acme Tile")}, "", "Which customer did you mean: Acme or ACME?"},
		{"list capped at five", "a", []globalsearch.Result{r("1", "A1"), r("2", "A2"), r("3", "A3"), r("4", "A4"), r("5", "A5"), r("6", "A6")}, "", "Which customer did you mean: A1, A2, A3, A4 or A5?"},
		{"quotes and newlines stripped from echoed name", "Bad\"\nName", nil, "", `I couldn't find a customer named "Bad Name". Check the spelling or pick one from Customers.`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pickEntity(kindCustomer, tt.query, tt.results)
			assert.Equal(t, tt.wantID, got.id)
			assert.Equal(t, tt.wantClarify, got.clarify)
		})
	}
}

func TestPickEntity_VendorWording(t *testing.T) {
	got := pickEntity(kindVendor, "Granite", nil)
	assert.Equal(t, `I couldn't find a vendor named "Granite". Check the spelling or pick one from Vendors.`, got.clarify)
}

func TestCleanEntityName_CapsLength(t *testing.T) {
	assert.Len(t, []rune(cleanEntityName(strings.Repeat("x", 500))), entityNameMaxLen)
}

func TestFormatUSD(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{{0, "$0.00"}, {5, "$5.00"}, {1234.5, "$1,234.50"}, {1234567.891, "$1,234,567.89"}, {-1000, "-$1,000.00"}, {999.999, "$1,000.00"}}
	for _, tt := range tests {
		assert.Equal(t, tt.want, formatUSD(tt.in))
	}
}

func TestRenderRouterList_CapsRowsAndCountsRest(t *testing.T) {
	rows := make([]globalsearch.AIFilterRow, 13)
	for i := range rows {
		rows[i] = globalsearch.AIFilterRow{ID: "id", Number: "INV-1", Date: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
	}
	res := renderRouterAnswer(airouter.TmplListRecords, "invoice", "", false, rows, false)
	assert.Equal(t, 10, strings.Count(res.Answer, "\n- "))
	assert.Contains(t, res.Answer, "Found 13 invoices:")
	assert.Contains(t, res.Answer, "\n\n…and 3 more.")
	assert.Len(t, res.Citations, 10)

	empty := renderRouterAnswer(airouter.TmplListRecords, "invoice", "with status paid", false, nil, false)
	assert.Equal(t, "No invoices found with status paid.", empty.Answer)
}

func TestRenderRouterSum_PastCapDeclines(t *testing.T) {
	res := renderRouterAnswer(airouter.TmplSumAmount, "quote", "", false, make([]globalsearch.AIFilterRow, 500), true)
	assert.Contains(t, res.Answer, "can't total them reliably")
}
