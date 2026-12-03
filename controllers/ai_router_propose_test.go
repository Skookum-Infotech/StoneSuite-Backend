package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/ai"
	"stonesuite-backend/authz"
	"stonesuite-backend/globalsearch"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/quote"
	"stonesuite-backend/replenishment"
)

const (
	propIdentity = "ident-1"
	propUser     = "user-1"
	testCustA    = "11111111-1111-1111-1111-111111111111"
	testCustB    = "22222222-2222-2222-2222-222222222222"
	testVendorA  = "33333333-3333-3333-3333-333333333333"
	testItem1    = "44444444-4444-4444-4444-444444444441"
	testItem2    = "44444444-4444-4444-4444-444444444442"
)

// proposeFake records every propose-seam call.
type proposeFake struct {
	routerFake
	quotes       []quote.StaleQuote
	invoiceRows  []globalsearch.AIFilterRow
	quoteRows    []globalsearch.AIFilterRow
	repl         replenishment.Result
	vendors      map[string]purchaseorder.LastVendor
	createOK     bool
	reorderOK    bool
	recent       int
	proposeErrAt int // 1-based call that fails; 0 = never
	proposals    []proposedaction.Proposal
	gotCutoff    time.Time
	gotScope     authz.Scope
}

func newProposeFake() *proposeFake { return &proposeFake{createOK: true, reorderOK: true} }

func (f *proposeFake) proposeDeps() routerDeps {
	d := f.routerFake.deps()
	d.filter = func(_ context.Context, rt string, _ authz.Scope, _ globalsearch.AIFilter) ([]globalsearch.AIFilterRow, bool, error) {
		if rt == routerTypeInvoice {
			return f.invoiceRows, false, nil
		}
		return f.quoteRows, false, nil
	}
	d.proposeDeps = proposeDeps{
		staleQuotes: func(_ context.Context, scope authz.Scope, cutoff time.Time, _ int) ([]quote.StaleQuote, error) {
			f.gotScope, f.gotCutoff = scope, cutoff
			return f.quotes, nil
		},
		loadReplenishment: func(context.Context, time.Time) (replenishment.Result, error) { return f.repl, nil },
		lastVendors: func(context.Context, []string) (map[string]purchaseorder.LastVendor, error) {
			return f.vendors, nil
		},
		canCreate:   func(context.Context, authz.Resource) (bool, error) { return f.createOK, nil },
		canReorder:  func(context.Context) (bool, error) { return f.reorderOK, nil },
		countRecent: func(context.Context, time.Time) (int, error) { return f.recent, nil },
		propose: func(_ context.Context, p proposedaction.Proposal) (string, error) {
			f.proposals = append(f.proposals, p)
			if f.proposeErrAt == len(f.proposals) {
				return "", errors.New("store down")
			}
			return fmt.Sprintf("pa-%d", len(f.proposals)), nil
		},
	}
	return d
}

func (f *proposeFake) run(raw string) (routerOutcome, *proposalCollector) {
	f.routerFake.raw = raw
	ctx, sink := withProposalSink(context.Background())
	in := routerInput{question: "q", grants: routerGrants, identityID: propIdentity, userID: propUser}
	return executeRouter(ctx, f.proposeDeps(), in), sink
}

func staleQuotes(n int) []quote.StaleQuote {
	out := make([]quote.StaleQuote, n)
	for i := range out {
		out[i] = quote.StaleQuote{
			ID: fmt.Sprintf("quote-%d", i+1), Number: fmt.Sprintf("Q-%d", 1001+i), CustomerUUID: testCustA,
			CustomerName: "Acme Stone", SentAt: time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC), GrandTotal: 1500,
		}
	}
	return out
}

func TestStaleQuotesProposals(t *testing.T) {
	f := newProposeFake()
	f.quotes = staleQuotes(1)
	out, sink := f.run(`{"template":"followup_stale_quotes","slots":{"days":14}}`)

	assert.Equal(t, routeRouterProposed, out.route)
	assert.Equal(t, 1, f.llmCalls)
	assert.Equal(t, []string{"pa-1"}, sink.IDs())
	assert.Equal(t, authz.Scope("all"), f.gotScope)
	assert.Equal(t, time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC), f.gotCutoff)
	require.Len(t, f.proposals, 1)
	p := f.proposals[0]
	assert.Equal(t, proposedaction.Caller{IdentityID: propIdentity, UserID: propUser}, p.Caller)
	assert.Equal(t, proposedaction.SourceAgent, p.Source)
	assert.Equal(t, proposedaction.KindCreate, p.Kind)
	assert.Equal(t, string(authz.ResourceCRMActivity), p.Resource)
	var got crmTaskProposal
	require.NoError(t, json.Unmarshal(p.Payload, &got))
	assert.Equal(t, "quote:quote-1", got.SourceRef)
	assert.Equal(t, testCustA, got.CustomerID)
	assert.Equal(t, "Follow up on Q-1001 (sent 13 days ago)", got.Subject)
	assert.Equal(t, "Quote Q-1001 for $1,500.00 was sent on 2026-11-18 and has had no response.", got.Body)
	assert.Contains(t, out.res.Answer, "I've prepared 1 follow-up task for you to review:")
	assert.Contains(t, out.res.Answer, "Review and confirm them in Actions.")
	assert.Empty(t, out.res.Citations)
}

func TestProposalGuards(t *testing.T) {
	stale := `{"template":"followup_stale_quotes","slots":{}}`
	tests := []struct {
		name       string
		setup      func(f *proposeFake)
		raw        string
		wantKind   string
		wantRoute  string
		wantReason string
		wantAnswer string
		wantCalls  int
		wantIDs    int
	}{
		{"empty set answers, no rows", func(f *proposeFake) {}, stale,
			routerOutcomeAnswered, routeRouter, "", "No sent quotes have gone 7 days without a response.", 0, 0},
		{"no create permission refuses", func(f *proposeFake) { f.quotes = staleQuotes(2); f.createOK = false }, stale,
			routerOutcomeRefused, routeRouterRefused, reasonNoCreate, "You don't have permission to create tasks.", 0, 0},
		{"daily cap reached refuses", func(f *proposeFake) { f.quotes = staleQuotes(2); f.recent = 30 }, stale,
			routerOutcomeRefused, routeRouterRefused, reasonProposalCap, "You've reached today's limit of 30 suggested actions.", 0, 0},
		{"per-request cap of 10", func(f *proposeFake) { f.quotes = staleQuotes(12) }, stale,
			routerOutcomeAnswered, routeRouterProposed, "", "Showing the first 10 of 12.", 10, 10},
		{"daily remainder limits the batch", func(f *proposeFake) { f.quotes = staleQuotes(12); f.recent = 26 }, stale,
			routerOutcomeAnswered, routeRouterProposed, "", "Showing the first 4 of 12.", 4, 4},
		{"propose error stops and reports what was created", func(f *proposeFake) { f.quotes = staleQuotes(5); f.proposeErrAt = 3 }, stale,
			routerOutcomeAnswered, routeRouterProposed, "", "I've prepared 2 follow-up tasks", 3, 2},
		{"first propose error answers without ids", func(f *proposeFake) { f.quotes = staleQuotes(2); f.proposeErrAt = 1 }, stale,
			routerOutcomeAnswered, routeRouter, reasonProposeFailed, "I couldn't prepare those suggestions", 1, 0},
		{"quote grant missing falls through", func(f *proposeFake) { f.quotes = staleQuotes(1) }, stale,
			routerOutcomeFallthrough, "", reasonRecordType, "", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newProposeFake()
			tt.setup(f)
			if tt.wantReason == reasonRecordType {
				in := routerInput{question: "q", grants: ai.Grants{"invoice": ai.ScopeAll}, identityID: propIdentity}
				f.routerFake.raw = tt.raw
				out := executeRouter(context.Background(), f.proposeDeps(), in)
				assert.Equal(t, tt.wantKind, out.kind)
				assert.Empty(t, f.proposals)
				return
			}
			out, sink := f.run(tt.raw)
			assert.Equal(t, tt.wantKind, out.kind)
			assert.Equal(t, tt.wantRoute, out.route)
			assert.Equal(t, tt.wantReason, out.reason)
			assert.Contains(t, out.res.Answer, tt.wantAnswer)
			assert.Len(t, f.proposals, tt.wantCalls)
			assert.Len(t, sink.IDs(), tt.wantIDs)
			assert.LessOrEqual(t, f.llmCalls, 1)
		})
	}
}

func TestARFollowupProposals(t *testing.T) {
	f := newProposeFake()
	f.invoiceRows = []globalsearch.AIFilterRow{
		{ID: "i1", Number: "INV-1042", Party: "Acme Stone", PartyID: testCustA, Total: 3000, Balance: 3000},
		{ID: "i2", Number: "INV-1050", Party: "Acme Stone", PartyID: testCustA, Total: 1500, Balance: 1200},
		{ID: "i3", Number: "INV-2000", Party: "No Quotes Inc", PartyID: testCustB, Total: 99, Balance: 99},
	}
	f.quoteRows = []globalsearch.AIFilterRow{{ID: "q1", Number: "Q-1001", Party: "Acme Stone", PartyID: testCustA, Total: 800}}
	out, sink := f.run(`{"template":"ar_followup_open_quotes","slots":{}}`)

	assert.Equal(t, routeRouterProposed, out.route)
	assert.Equal(t, []string{"pa-1"}, sink.IDs())
	require.Len(t, f.proposals, 1)
	assert.Equal(t, proposedaction.Caller{IdentityID: propIdentity, UserID: propUser}, f.proposals[0].Caller)
	var got crmTaskProposal
	require.NoError(t, json.Unmarshal(f.proposals[0].Payload, &got))
	assert.Equal(t, "customer:"+testCustA, got.SourceRef)
	assert.Equal(t, testCustA, got.CustomerID)
	assert.Equal(t, "Overdue $4,200.00 on INV-1042, INV-1050; open quotes Q-1001", got.Subject)
	assert.Contains(t, got.Body, "INV-1050: $1,200.00 outstanding of $1,500.00")
	assert.Contains(t, got.Body, "Q-1001: $800.00")

	// days is accepted but cannot be applied; the answer says so.
	f2 := newProposeFake()
	f2.invoiceRows, f2.quoteRows = f.invoiceRows, f.quoteRows
	out2, _ := f2.run(`{"template":"ar_followup_open_quotes","slots":{"days":10}}`)
	assert.Contains(t, out2.res.Answer, "days setting was ignored")
}

func TestARFollowupEmptyAndNamedCustomer(t *testing.T) {
	f := newProposeFake()
	out, _ := f.run(`{"template":"ar_followup_open_quotes","slots":{}}`)
	assert.Equal(t, routeRouter, out.route)
	assert.Equal(t, "No customers have both overdue invoices and open quotes.", out.res.Answer)
	assert.Empty(t, f.proposals)

	f = newProposeFake()
	f.invoiceRows = []globalsearch.AIFilterRow{
		{Number: "INV-1", PartyID: testCustA, Party: "Acme Stone", Balance: 10},
		{Number: "INV-2", PartyID: testCustB, Party: "Beta", Balance: 20},
	}
	f.quoteRows = []globalsearch.AIFilterRow{{Number: "Q-1", PartyID: testCustA}, {Number: "Q-2", PartyID: testCustB}}
	f.entities = map[string][]globalsearch.Result{"customer": {{ID: testCustB, DisplayName: "Beta"}}}
	f.run(`{"template":"ar_followup_open_quotes","slots":{"customer_name":"Beta"}}`)
	require.Len(t, f.proposals, 1)
	var got crmTaskProposal
	require.NoError(t, json.Unmarshal(f.proposals[0].Payload, &got))
	assert.Equal(t, testCustB, got.CustomerID)

	f = newProposeFake()
	out, _ = f.run(`{"template":"ar_followup_open_quotes","slots":{"customer_name":"Zed"}}`)
	assert.Equal(t, routerOutcomeClarify, out.kind)
	assert.Empty(t, f.proposals)
}

func TestProposeNotWiredFallsThrough(t *testing.T) {
	f := newProposeFake()
	f.routerFake.raw = `{"template":"followup_stale_quotes","slots":{}}`
	d := f.routerFake.deps()
	in := routerInput{question: "q", grants: routerGrants}
	out := executeRouter(context.Background(), d, in)
	assert.Equal(t, routerOutcomeFallthrough, out.kind)
	assert.Equal(t, reasonTemplate, out.reason)
}

func TestProposalSinkNilSafe(t *testing.T) {
	var c *proposalCollector
	c.add("x")
	assert.Nil(t, c.IDs())
	assert.Nil(t, proposalSink(context.Background()))
}
