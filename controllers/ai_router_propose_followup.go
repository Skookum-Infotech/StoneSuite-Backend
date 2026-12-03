package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"stonesuite-backend/ai"
	"stonesuite-backend/airouter"
	"stonesuite-backend/authz"
	"stonesuite-backend/globalsearch"
)

const (
	hoursPerDay        = 24
	proposeBodyMax     = 2000
	proposeStatusSent  = "SENT"
	proposeDaysNote    = "Note: invoice due dates aren't available to this request, so the days setting was ignored and every overdue invoice is included."
	proposeEmptyStale  = "No sent quotes have gone %d days without a response."
	proposeEmptyAR     = "No customers have both overdue invoices and open quotes."
	proposeTaskNoun    = "follow-up task"
	proposeSubjectStal = "Follow up on %s (sent %s)"
)

// crmTaskProposal mirrors agentaction's crm_activity create payload (strictly decoded there).
type crmTaskProposal struct {
	SourceRef    string `json:"sourceRef"`
	CustomerID   string `json:"customerId"`
	CustomerName string `json:"customerName,omitempty"`
	Subject      string `json:"subject"`
	Body         string `json:"body,omitempty"`
}

// marshalProposal encodes a proposal payload built from Go values.
func marshalProposal(v crmTaskProposal) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal proposal payload: %w", err)
	}
	return raw, nil
}

// truncateRunes cuts s to at most n runes.
func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// daysAgo renders "1 day ago" / "12 days ago".
func daysAgo(n int) string {
	return fmt.Sprintf("%d %s ago", n, pluralize("day", n))
}

// routeStaleQuotes proposes one follow-up task per SENT quote that has had no response for days.
func routeStaleQuotes(ctx context.Context, deps routerDeps, in routerInput, route airouter.Route, today time.Time) routerOutcome {
	tmpl := route.Template
	scope := in.grants[routerTypeQuote]
	if (scope != ai.ScopeAll && scope != ai.ScopeOwn) || deps.staleQuotes == nil {
		return fallThrough(tmpl, reasonRecordType)
	}
	if out, ok := guardCreate(ctx, deps, in, tmpl, authz.ResourceCRMActivity, proposeNounTasks); !ok {
		return out
	}
	days := proposeDefaultStaleDays
	if route.Slots.Days != nil {
		days = *route.Slots.Days
	}
	cutoff := today.AddDate(0, 0, -days)
	quotes, err := deps.staleQuotes(ctx, authz.Scope(scope), cutoff, proposeStaleQueryLimit)
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	plan := proposalPlan{
		template: tmpl, resource: authz.ResourceCRMActivity, noun: proposeTaskNoun,
		empty: fmt.Sprintf(proposeEmptyStale, days),
	}
	for _, q := range quotes { // stalest first, as StaleSent orders them
		sent := q.SentAt.In(today.Location())
		sentDay := time.Date(sent.Year(), sent.Month(), sent.Day(), 0, 0, 0, 0, today.Location())
		ago := daysAgo(int(today.Sub(sentDay).Hours() / hoursPerDay))
		subject := truncateRunes(fmt.Sprintf(proposeSubjectStal, q.Number, ago), proposeSubjectMax)
		body := fmt.Sprintf("Quote %s for %s was sent on %s and has had no response.", q.Number, formatUSD(q.GrandTotal), sentDay.Format(routerDateLayout))
		raw, err := marshalProposal(crmTaskProposal{
			SourceRef: proposeSourceRefQuote + q.ID, CustomerID: q.CustomerUUID,
			CustomerName: cleanEntityName(q.CustomerName), Subject: subject, Body: body,
		})
		if err != nil {
			return fallThrough(tmpl, reasonFilter)
		}
		plan.items = append(plan.items, proposalItem{payload: raw, line: fmt.Sprintf("%s — %s (%s)", subject, cleanEntityName(q.CustomerName), formatUSD(q.GrandTotal))})
	}
	return submitPlan(ctx, deps, in, plan)
}

// arCustomer accumulates one customer's overdue invoices and open quotes.
type arCustomer struct {
	id, name string
	overdue  float64
	invoices []globalsearch.AIFilterRow
	quotes   []globalsearch.AIFilterRow
}

// routeARFollowup proposes one follow-up task per customer with both an overdue invoice and a SENT quote.
func routeARFollowup(ctx context.Context, deps routerDeps, in routerInput, route airouter.Route, today time.Time) routerOutcome {
	tmpl := route.Template
	for _, t := range []string{routerTypeInvoice, routerTypeQuote} {
		if scope := in.grants[t]; (scope != ai.ScopeAll && scope != ai.ScopeOwn) || !deps.hasFilter(t) {
			return fallThrough(tmpl, reasonRecordType)
		}
	}
	wantID := ""
	if name := route.Slots.CustomerName; name != "" {
		results, err := deps.searchEntity(ctx, kindCustomer, name)
		if err != nil {
			return fallThrough(tmpl, reasonEntity)
		}
		pick := pickEntity(kindCustomer, name, results)
		if !pick.resolved() {
			return clarifyOutcome(tmpl, pick.clarify)
		}
		wantID = pick.id
	}
	if out, ok := guardCreate(ctx, deps, in, tmpl, authz.ResourceCRMActivity, proposeNounTasks); !ok {
		return out
	}
	invoices, _, err := deps.filter(ctx, routerTypeInvoice, authz.Scope(in.grants[routerTypeInvoice]), globalsearch.AIFilter{Overdue: true, Today: today})
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	quotes, _, err := deps.filter(ctx, routerTypeQuote, authz.Scope(in.grants[routerTypeQuote]), globalsearch.AIFilter{StatusCodes: []string{proposeStatusSent}})
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	byCustomer := map[string]*arCustomer{}
	for _, r := range invoices {
		if r.PartyID == "" || (wantID != "" && r.PartyID != wantID) {
			continue
		}
		byCustomer[r.PartyID] = &arCustomer{id: r.PartyID, name: r.Party}
	}
	// A customer counts only when it has both sides; rebuild invoices after the quote join.
	for _, r := range quotes {
		if c, ok := byCustomer[r.PartyID]; ok {
			c.quotes = append(c.quotes, r)
		}
	}
	var joined []*arCustomer
	for _, r := range invoices {
		if c, ok := byCustomer[r.PartyID]; ok && len(c.quotes) > 0 {
			c.invoices = append(c.invoices, r)
			c.overdue += r.Balance
		}
	}
	for _, c := range byCustomer {
		if len(c.invoices) > 0 {
			joined = append(joined, c)
		}
	}
	sort.Slice(joined, func(i, j int) bool {
		if joined[i].overdue != joined[j].overdue {
			return joined[i].overdue > joined[j].overdue
		}
		if joined[i].name != joined[j].name {
			return joined[i].name < joined[j].name
		}
		return joined[i].id < joined[j].id
	})
	plan := proposalPlan{template: tmpl, resource: authz.ResourceCRMActivity, noun: proposeTaskNoun, empty: proposeEmptyAR}
	if route.Slots.Days != nil {
		plan.notes = append(plan.notes, proposeDaysNote)
	}
	for _, c := range joined {
		subject, body := arTaskText(c)
		raw, err := marshalProposal(crmTaskProposal{
			SourceRef: proposeSourceRefCustomer + c.id, CustomerID: c.id,
			CustomerName: cleanEntityName(c.name), Subject: subject, Body: body,
		})
		if err != nil {
			return fallThrough(tmpl, reasonFilter)
		}
		plan.items = append(plan.items, proposalItem{payload: raw, line: fmt.Sprintf("%s — %s", cleanEntityName(c.name), subject)})
	}
	return submitPlan(ctx, deps, in, plan)
}

// arTaskText renders the task subject and body from the customer's rows.
func arTaskText(c *arCustomer) (subject, body string) {
	invNums, qNums := make([]string, 0, len(c.invoices)), make([]string, 0, len(c.quotes))
	var b strings.Builder
	b.WriteString("Overdue invoices:")
	for _, r := range c.invoices {
		invNums = append(invNums, r.Number)
		fmt.Fprintf(&b, "\n- %s: %s outstanding of %s", r.Number, formatUSD(r.Balance), formatUSD(r.Total))
	}
	b.WriteString("\nOpen quotes:")
	for _, r := range c.quotes {
		qNums = append(qNums, r.Number)
		fmt.Fprintf(&b, "\n- %s: %s", r.Number, formatUSD(r.Total))
	}
	subject = fmt.Sprintf("Overdue %s on %s; open quotes %s", formatUSD(c.overdue), strings.Join(invNums, ", "), strings.Join(qNums, ", "))
	return truncateRunes(subject, proposeSubjectMax), truncateRunes(b.String(), proposeBodyMax)
}
