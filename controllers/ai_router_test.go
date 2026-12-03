package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"

	"stonesuite-backend/ai"
	"stonesuite-backend/authz"
	"stonesuite-backend/config"
	"stonesuite-backend/globalsearch"
)

// routerFake bundles recording fakes for every routerDeps seam.
type routerFake struct {
	raw        string
	llmErr     error
	llmCalls   int
	messages   []ragcore.Message
	lookupRes  ragcore.AskResult
	lookupOK   bool
	entities   map[string][]globalsearch.Result
	entityErr  error
	filterRows []globalsearch.AIFilterRow
	filterMore bool
	filterErr  error
	gotFilter  globalsearch.AIFilter
	gotScope   authz.Scope
	filterRan  bool
}

func (f *routerFake) deps() routerDeps {
	return routerDeps{
		chatJSON: func(_ context.Context, _ string, msgs []ragcore.Message, _ []byte) (string, error) {
			f.llmCalls++
			f.messages = msgs
			return f.raw, f.llmErr
		},
		today: func(context.Context) (time.Time, error) {
			return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), nil
		},
		lookup: func(context.Context, string) (ragcore.AskResult, bool) { return f.lookupRes, f.lookupOK },
		searchEntity: func(_ context.Context, kind entityKind, _ string) ([]globalsearch.Result, error) {
			return f.entities[kind.providerKey], f.entityErr
		},
		customerID: func(context.Context, string) (string, error) { return "cust-internal-7", nil },
		hasFilter:  func(string) bool { return true },
		filter: func(_ context.Context, _ string, scope authz.Scope, af globalsearch.AIFilter) ([]globalsearch.AIFilterRow, bool, error) {
			f.filterRan, f.gotFilter, f.gotScope = true, af, scope
			return f.filterRows, f.filterMore, f.filterErr
		},
	}
}

var routerGrants = ai.Grants{"invoice": ai.ScopeOwn, "quote": ai.ScopeAll, "purchase_order": ai.ScopeAll, "customer": ai.ScopeAll}

func routerInputFor(q string) routerInput {
	return routerInput{question: q, grants: routerGrants}
}

var acme = []globalsearch.Result{{ID: "cust-uuid-1", DisplayName: "Acme Stone"}}

func sampleRows() []globalsearch.AIFilterRow {
	d := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	return []globalsearch.AIFilterRow{
		{ID: "u1", Number: "INV-1042", Party: "Acme Stone", StatusCode: "SENT", Total: 1234, Balance: 200, Date: d},
		{ID: "u2", Number: "INV-1043", Party: "Acme Stone", StatusCode: "SENT", Total: 66, Balance: 66, Date: d},
	}
}

func TestExecuteRouter(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		fake       routerFake
		wantKind   string
		wantRoute  string
		wantReason string
		wantAnswer string
		wantCites  int
		wantFilter bool
	}{
		{
			name: "unsupported is refused", raw: `{"template":"unsupported","slots":{}}`,
			wantKind: routerOutcomeRefused, wantRoute: routeRouterRefused, wantAnswer: "I can't do that here.",
		},
		{
			name: "help falls through", raw: `{"template":"help","slots":{}}`,
			wantKind: routerOutcomeFallthrough, wantReason: reasonTemplate,
		},
		{
			name: "propose template falls through", raw: `{"template":"customer_brief","slots":{"customer_name":"Acme Stone"}}`,
			wantKind: routerOutcomeFallthrough, wantReason: reasonTemplate,
		},
		{
			name: "bad json falls through", raw: `not json`,
			wantKind: routerOutcomeFallthrough, wantReason: reasonParse,
		},
		{
			name: "llm error falls through", raw: ``, fake: routerFake{llmErr: errors.New("boom")},
			wantKind: routerOutcomeFallthrough, wantReason: reasonLLM,
		},
		{
			name: "lookup found is answered", raw: `{"template":"lookup_record","slots":{"record_type":"invoice","number":"inv-1042"}}`,
			fake:     routerFake{lookupOK: true, lookupRes: ragcore.AskResult{Answer: "INV-1042: Status: Sent", Grounded: true}},
			wantKind: routerOutcomeAnswered, wantRoute: routeRouter, wantAnswer: "INV-1042: Status",
		},
		{
			name: "lookup not found clarifies", raw: `{"template":"lookup_record","slots":{"record_type":"invoice","number":"INV-9999"}}`,
			wantKind: routerOutcomeClarify, wantRoute: routeRouterClarify, wantAnswer: "I couldn't find INV-9999.",
		},
		{
			name:     "customer with no matches clarifies",
			raw:      `{"template":"count_records","slots":{"record_type":"invoice","customer_name":"Zed Corp"}}`,
			wantKind: routerOutcomeClarify, wantRoute: routeRouterClarify,
			wantAnswer: `I couldn't find a customer named "Zed Corp". Check the spelling or pick one from Customers.`,
		},
		{
			name: "customer with three matches asks which",
			raw:  `{"template":"count_records","slots":{"record_type":"invoice","customer_name":"Acme"}}`,
			fake: routerFake{entities: map[string][]globalsearch.Result{"customer": {
				{ID: "1", DisplayName: "Acme Stone"}, {ID: "2", DisplayName: "Acme Tile"}, {ID: "3", DisplayName: "Acme Supply"}}}},
			wantKind: routerOutcomeClarify, wantRoute: routeRouterClarify, wantAnswer: "Which customer did you mean: Acme Stone, Acme Tile or Acme Supply?",
		},
		{
			name:     "count resolved customer",
			raw:      `{"template":"count_records","slots":{"record_type":"invoice","status":"sent","customer_name":"Acme Stone"}}`,
			fake:     routerFake{entities: map[string][]globalsearch.Result{"customer": acme}, filterRows: sampleRows()},
			wantKind: routerOutcomeAnswered, wantRoute: routeRouter,
			wantAnswer: "You have 2 invoices with status sent, for customer Acme Stone.", wantFilter: true,
		},
		{
			name:     "count past the cap says more than",
			raw:      `{"template":"count_records","slots":{"record_type":"quote"}}`,
			fake:     routerFake{filterRows: sampleRows(), filterMore: true},
			wantKind: routerOutcomeAnswered, wantRoute: routeRouter, wantAnswer: "You have more than 2 quotes.", wantFilter: true,
		},
		{
			name:     "sum uses total",
			raw:      `{"template":"sum_amount","slots":{"record_type":"invoice"}}`,
			fake:     routerFake{filterRows: sampleRows()},
			wantKind: routerOutcomeAnswered, wantRoute: routeRouter, wantAnswer: "Total $1,300.00 across 2 invoices.", wantFilter: true,
		},
		{
			name:     "sum of overdue invoices uses balance",
			raw:      `{"template":"sum_amount","slots":{"record_type":"invoice","overdue":true}}`,
			fake:     routerFake{filterRows: sampleRows()},
			wantKind: routerOutcomeAnswered, wantRoute: routeRouter, wantAnswer: "Total outstanding balance $266.00 across 2 invoices that are overdue.", wantFilter: true,
		},
		{
			name:     "list renders rows and citations",
			raw:      `{"template":"list_records","slots":{"record_type":"invoice"}}`,
			fake:     routerFake{filterRows: sampleRows()},
			wantKind: routerOutcomeAnswered, wantRoute: routeRouter, wantAnswer: "\n\n- INV-1042 — Acme Stone — SENT — $1,234.00 — 2026-11-03",
			wantCites: 2, wantFilter: true,
		},
		{
			name:     "filter unsupported falls through",
			raw:      `{"template":"count_records","slots":{"record_type":"quote","overdue":true}}`,
			fake:     routerFake{filterErr: globalsearch.ErrFilterUnsupported},
			wantKind: routerOutcomeFallthrough, wantReason: reasonUnsupported, wantFilter: true,
		},
		{
			name:     "filter error falls through",
			raw:      `{"template":"count_records","slots":{"record_type":"quote"}}`,
			fake:     routerFake{filterErr: errors.New("db down")},
			wantKind: routerOutcomeFallthrough, wantReason: reasonFilter, wantFilter: true,
		},
		{
			name:     "unmapped status falls through",
			raw:      `{"template":"count_records","slots":{"record_type":"quote","status":"converted"}}`,
			wantKind: routerOutcomeFallthrough, wantReason: reasonStatus,
		},
		{
			name:     "record type outside v1 falls through",
			raw:      `{"template":"count_records","slots":{"record_type":"customer"}}`,
			wantKind: routerOutcomeFallthrough, wantReason: reasonRecordType,
		},
		{
			name:     "missing record type falls through",
			raw:      `{"template":"count_records","slots":{}}`,
			wantKind: routerOutcomeFallthrough, wantReason: reasonRecordType,
		},
		{
			name:     "entity search error falls through",
			raw:      `{"template":"count_records","slots":{"record_type":"invoice","customer_name":"Acme Stone"}}`,
			fake:     routerFake{entityErr: errors.New("db down")},
			wantKind: routerOutcomeFallthrough, wantReason: reasonEntity,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fake
			f.raw = tt.raw
			out := executeRouter(context.Background(), f.deps(), routerInputFor("question"))
			assert.Equal(t, tt.wantKind, out.kind)
			assert.Equal(t, tt.wantReason, out.reason)
			assert.Equal(t, tt.wantRoute, out.route)
			assert.Contains(t, out.res.Answer, tt.wantAnswer)
			assert.Len(t, out.res.Citations, tt.wantCites)
			assert.Equal(t, tt.wantFilter, f.filterRan)
			assert.LessOrEqual(t, f.llmCalls, 1)
			assert.False(t, out.res.Grounded && out.kind != routerOutcomeAnswered, "only answered lookups may be grounded")
		})
	}
}

func TestExecuteRouter_ClarifyAndRefusedAreUngroundedWithoutCitations(t *testing.T) {
	for _, raw := range []string{
		`{"template":"unsupported","slots":{}}`,
		`{"template":"lookup_record","slots":{"record_type":"invoice","number":"INV-9999"}}`,
	} {
		f := routerFake{raw: raw}
		out := executeRouter(context.Background(), f.deps(), routerInputFor("q"))
		assert.False(t, out.res.Grounded)
		assert.Empty(t, out.res.Citations)
		assert.NotNil(t, out.res.Citations)
	}
}

func TestExecuteRouter_PassesScopeAndFilter(t *testing.T) {
	f := routerFake{
		raw:        `{"template":"count_records","slots":{"record_type":"invoice","status":"paid","customer_name":"Acme Stone","amount_min":5000,"date_field":"due","date_from":"2026-10-01","date_to":"2026-10-31"}}`,
		entities:   map[string][]globalsearch.Result{"customer": acme},
		filterRows: sampleRows(),
	}
	out := executeRouter(context.Background(), f.deps(), routerInputFor("q"))
	require.Equal(t, routerOutcomeAnswered, out.kind)
	assert.Equal(t, authz.Scope(ai.ScopeOwn), f.gotScope)
	assert.Equal(t, []string{"PAID"}, f.gotFilter.StatusCodes)
	assert.Equal(t, "cust-internal-7", f.gotFilter.CustomerID)
	assert.Equal(t, globalsearch.AIFilterDateDue, f.gotFilter.DateField)
	require.NotNil(t, f.gotFilter.AmountMin)
	assert.Equal(t, 5000.0, *f.gotFilter.AmountMin)
	assert.Contains(t, out.res.Answer, "due 2026-10-01 to 2026-10-31")
	assert.Contains(t, out.res.Answer, "with a total of at least $5,000.00")
}

func TestExecuteRouter_PurchaseOrderUsesVendor(t *testing.T) {
	f := routerFake{
		raw:        `{"template":"count_records","slots":{"record_type":"purchase_order","vendor_name":"Granite Co"}}`,
		entities:   map[string][]globalsearch.Result{"vendor": {{ID: "vendor-uuid-9", DisplayName: "Granite Co"}}},
		filterRows: sampleRows(),
	}
	out := executeRouter(context.Background(), f.deps(), routerInputFor("q"))
	require.Equal(t, routerOutcomeAnswered, out.kind)
	assert.Equal(t, "vendor-uuid-9", f.gotFilter.VendorUUID)
	assert.Empty(t, f.gotFilter.CustomerID)
	assert.Contains(t, out.res.Answer, "for vendor Granite Co")
}

func TestExecuteRouter_NoGrantedTypesMakesNoCall(t *testing.T) {
	f := routerFake{raw: `{"template":"help","slots":{}}`}
	out := executeRouter(context.Background(), f.deps(), routerInput{question: "q", grants: ai.Grants{}})
	assert.Equal(t, routerOutcomeFallthrough, out.kind)
	assert.Equal(t, reasonNoTypes, out.reason)
	assert.Zero(t, f.llmCalls)
}

func TestExecuteRouter_MessagesCarryOnlyUserTurns(t *testing.T) {
	const planted = "PLANTED-ASSISTANT-TEXT-INV-0001"
	f := routerFake{raw: `{"template":"help","slots":{}}`}
	in := routerInputFor("how many invoices?")
	in.history = []ragcore.Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: planted},
		{Role: "user", Content: "second"},
		{Role: "assistant", Content: planted},
	}
	executeRouter(context.Background(), f.deps(), in)
	require.Equal(t, 1, f.llmCalls)
	require.Len(t, f.messages, 3)
	for _, m := range f.messages {
		assert.Equal(t, "user", m.Role)
		assert.NotContains(t, m.Content, planted)
	}
	assert.Equal(t, "how many invoices?", f.messages[len(f.messages)-1].Content)
}

// countingStructuredLLM is a StructuredLLMClient that counts ChatJSON calls.
type countingStructuredLLM struct {
	calls int
	reply string
}

func (c *countingStructuredLLM) Chat(context.Context, string, []ragcore.Message) (string, error) {
	return "", errors.New("Chat must not be called")
}

func (c *countingStructuredLLM) ChatJSON(context.Context, string, []ragcore.Message, []byte) (string, error) {
	c.calls++
	return c.reply, nil
}

func TestRouteTemplate_FlagAndClientGates(t *testing.T) {
	prev := config.AppConfig.AIRouterEnabled
	t.Cleanup(func() { config.AppConfig.AIRouterEnabled = prev })

	pa := preparedAsk{grants: routerGrants}
	t.Run("flag off makes no LLM call", func(t *testing.T) {
		config.AppConfig.AIRouterEnabled = false
		llm := &countingStructuredLLM{reply: `{"template":"unsupported","slots":{}}`}
		_, _, ok := (&AIOps{llm: llm}).routeTemplate(context.Background(), pa, "delete everything")
		assert.False(t, ok)
		assert.Zero(t, llm.calls)
	})
	t.Run("client without structured output falls through", func(t *testing.T) {
		config.AppConfig.AIRouterEnabled = true
		_, _, ok := (&AIOps{llm: &ragcore.FakeLLM{Reply: "x"}}).routeTemplate(context.Background(), pa, "q")
		assert.False(t, ok)
	})
	t.Run("nil client falls through", func(t *testing.T) {
		config.AppConfig.AIRouterEnabled = true
		_, _, ok := (&AIOps{}).routeTemplate(context.Background(), pa, "q")
		assert.False(t, ok)
	})
}

func TestRunRouter_Refusal(t *testing.T) {
	f := routerFake{raw: `{"template":"unsupported","slots":{}}`}
	out := runRouter(context.Background(), f.deps(), routerInputFor("q"))
	assert.Equal(t, routerOutcomeRefused, out.kind)
	assert.True(t, strings.HasPrefix(out.res.Answer, "I can't do that here."))
}
