package controllers

import (
	"context"
	"testing"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/airouter"
)

func TestAsksUnpaid(t *testing.T) {
	inv := airouter.Slots{RecordType: routerTypeInvoice}
	named := func(name string) airouter.Slots {
		return airouter.Slots{RecordType: routerTypeInvoice, CustomerName: name}
	}
	tests := []struct {
		name     string
		question string
		prior    []string
		slots    airouter.Slots
		want     bool
	}{
		{"unpaid", "What is the total of unpaid invoices?", nil, inv, true},
		{"outstanding", "list outstanding invoices", nil, inv, true},
		{"owes", "how much does Acme owe on invoices", nil, named("Acme"), true},
		{"not yet paid", "which invoices are not yet paid", nil, inv, true},
		{"haven't been paid", "invoices that haven't been paid", nil, inv, true},
		{"paid", "total of paid invoices", nil, inv, false},
		{"plain", "total of all invoices", nil, inv, false},
		{"customer name is not a filter", "invoices for Outstanding Countertops", nil, named("Outstanding Countertops"), false},
		{"follow-up keeps it", "and for Acme?", []string{"total of unpaid invoices"}, named("Acme"), true},
		{"second follow-up keeps it", "and Beta?", []string{"total of unpaid invoices", "and for Acme?"}, named("Beta"), true},
		{"new question drops it", "how many invoices this month?", []string{"total of unpaid invoices"}, inv, false},
		{"earlier question drops it", "and for Acme?", []string{"total of unpaid invoices", "list all invoices"}, named("Acme"), false},
		{"follow-up naming a status drops it", "what about paid ones?", []string{"total of unpaid invoices"},
			airouter.Slots{RecordType: routerTypeInvoice, Status: airouter.StatusPaid}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, asksUnpaid(tc.question, tc.prior, tc.slots))
		})
	}
}

func TestExecuteRouter_UnpaidTotalsTheBalance(t *testing.T) {
	f := routerFake{raw: `{"template":"sum_amount","slots":{"record_type":"invoice"}}`, filterRows: sampleRows()}
	out := executeRouter(context.Background(), f.deps(), routerInputFor("What is the total of unpaid invoices?"))
	require.Equal(t, routerOutcomeAnswered, out.kind)
	assert.True(t, f.gotFilter.Unpaid)
	assert.Equal(t, "Total outstanding balance $266.00 across 2 invoices that are unpaid.", out.res.Answer)

	f.raw = `{"template":"list_records","slots":{"record_type":"invoice"}}`
	in := routerInputFor("which ones?")
	in.history = []ragcore.Message{{Role: routerRoleUser, Content: "total of unpaid invoices"}}
	out = executeRouter(context.Background(), f.deps(), in)
	assert.Contains(t, out.res.Answer, "$200.00 due")
}

func TestExecuteRouter_OpenMeansOpenForTheRecordType(t *testing.T) {
	tests := []struct {
		recordType string
		wantCodes  []string
		wantUnpaid bool
	}{
		{routerTypeQuote, []string{"SENT"}, false},
		{routerTypePurchaseOrder, []string{"SENT", "PART"}, false},
		{routerTypeInvoice, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.recordType, func(t *testing.T) {
			f := routerFake{raw: `{"template":"list_records","slots":{"record_type":"` + tc.recordType + `","status":"open"}}`, filterRows: sampleRows()}
			out := executeRouter(context.Background(), f.deps(), routerInputFor("List the ones that are still open"))
			require.Equal(t, routerOutcomeAnswered, out.kind)
			assert.Equal(t, tc.wantCodes, f.gotFilter.StatusCodes)
			assert.Equal(t, tc.wantUnpaid, f.gotFilter.Unpaid)
			assert.Contains(t, out.res.Answer, "that are open")
		})
	}
}
