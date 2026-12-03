package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"

	"stonesuite-backend/airouter"
	"stonesuite-backend/authz"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/quote"
	"stonesuite-backend/replenishment"
)

// Propose-template limits (see the AI propose templates design).
const (
	// proposeMaxPerRequest caps proposals created by one question.
	proposeMaxPerRequest = 10
	// proposeMaxPerDay caps proposals one user may create per rolling proposeWindow.
	proposeMaxPerDay = 30
	// proposeWindow is the rolling window the daily cap counts over.
	proposeWindow = 24 * time.Hour
	// proposeDefaultStaleDays is the quiet period of followup_stale_quotes when no days slot is given.
	proposeDefaultStaleDays = 7
	// proposeStaleQueryLimit is how many stale quotes are read before the per-request cap applies.
	proposeStaleQueryLimit = 100
	// proposeMaxPOLines is the most lines one purchase-order proposal carries (agentaction limit).
	proposeMaxPOLines = 50
	// proposeSubjectMax is the longest task subject (agentaction limit).
	proposeSubjectMax = 200
	// proposeSourceRefQuote, proposeSourceRefCustomer and proposeSourceRefReorder prefix the proposal sourceRef.
	proposeSourceRefQuote    = "quote:"
	proposeSourceRefCustomer = "customer:"
	proposeSourceRefReorder  = "reorder:"
)

// Dispatch route and reasons of the propose templates.
const (
	routeRouterProposed = "router_proposed"
	reasonProposalCap   = "proposal_cap"
	reasonNoCreate      = "no_create_permission"
	reasonNoAccess      = "no_access"
	reasonProposeFailed = "propose_failed"
)

// Fixed answers of the propose templates.
const (
	proposeCapAnswer      = "You've reached today's limit of 30 suggested actions. Review the pending ones in Actions."
	proposeFailedAnswer   = "I couldn't prepare those suggestions just now. Please try again in a moment."
	proposeReviewLine     = "Review and confirm them in Actions."
	proposeNoCreateFormat = "You don't have permission to create %s."
	proposeNounTasks      = "tasks"
	proposeNounPOs        = "purchase orders"
)

// proposeDeps are the seams the propose templates use; nil propose means the
// proposal store is not wired and the templates fall through.
type proposeDeps struct {
	staleQuotes       func(ctx context.Context, scope authz.Scope, cutoff time.Time, limit int) ([]quote.StaleQuote, error)
	loadReplenishment func(ctx context.Context, now time.Time) (replenishment.Result, error)
	lastVendors       func(ctx context.Context, itemUUIDs []string) (map[string]purchaseorder.LastVendor, error)
	canCreate         func(ctx context.Context, resource authz.Resource) (bool, error)
	canReorder        func(ctx context.Context) (bool, error)
	countRecent       func(ctx context.Context, since time.Time) (int, error)
	propose           func(ctx context.Context, p proposedaction.Proposal) (string, error)
}

// proposalItem is one proposal to create plus its bullet in the answer.
type proposalItem struct {
	payload json.RawMessage
	line    string
}

// proposalPlan is a template's working set, ready to propose.
type proposalPlan struct {
	template string
	resource authz.Resource
	noun     string // "follow-up task" or "draft purchase order"
	items    []proposalItem
	notes    []string // extra lines after the bullets (e.g. items with no vendor)
	empty    string   // answer when items is empty
}

type proposalSinkKey struct{}

// proposalCollector gathers the ids of the proposals one request created.
type proposalCollector struct {
	mu  sync.Mutex
	ids []string
}

// withProposalSink returns a context carrying a fresh request-scoped collector.
func withProposalSink(ctx context.Context) (context.Context, *proposalCollector) {
	c := &proposalCollector{}
	return context.WithValue(ctx, proposalSinkKey{}, c), c
}

// proposalSink returns the request's collector, or nil outside an ask request.
func proposalSink(ctx context.Context) *proposalCollector {
	c, _ := ctx.Value(proposalSinkKey{}).(*proposalCollector)
	return c
}

// add records a created proposal id; a nil collector ignores it.
func (c *proposalCollector) add(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ids = append(c.ids, id)
}

// IDs returns a copy of the collected ids (nil when none or on a nil collector).
func (c *proposalCollector) IDs() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.ids) == 0 {
		return nil
	}
	return append([]string(nil), c.ids...)
}

// proposeReady reports whether the propose seams are wired.
func (d routerDeps) proposeReady() bool { return d.propose != nil }

// guardCreate refuses (nil ok=false) when the caller could never confirm a create on resource.
func guardCreate(ctx context.Context, deps routerDeps, in routerInput, template string, resource authz.Resource, noun string) (routerOutcome, bool) {
	allowed, err := deps.canCreate(ctx, resource)
	if err != nil {
		return fallThrough(template, reasonFilter), false
	}
	if !allowed {
		slog.WarnContext(ctx, "security event", "security_event", "permission_denied",
			"source", "ai_router", "resource", resource, "action", authz.ActionCreate, "identity_id", in.identityID)
		return refusedOutcome(template, reasonNoCreate, fmt.Sprintf(proposeNoCreateFormat, noun)), false
	}
	return routerOutcome{}, true
}

// refusedOutcome wraps a fixed refusal as a router_refused answer.
func refusedOutcome(template, reason, text string) routerOutcome {
	return routerOutcome{
		res:      ragcore.AskResult{Answer: text, Citations: []ragcore.Citation{}},
		route:    routeRouterRefused,
		kind:     routerOutcomeRefused,
		reason:   reason,
		template: template,
	}
}

// answeredOutcome wraps a Go-written answer on the plain router route.
func answeredOutcome(template, text string) routerOutcome {
	return routerOutcome{
		res:      ragcore.AskResult{Answer: text, Citations: []ragcore.Citation{}},
		route:    routeRouter,
		kind:     routerOutcomeAnswered,
		template: template,
	}
}

// submitPlan applies the daily and per-request caps, then proposes up to the
// allowed number of items as the asker. A propose error stops the batch and
// the answer reports what was created; the client never sees an error.
func submitPlan(ctx context.Context, deps routerDeps, in routerInput, plan proposalPlan) routerOutcome {
	if len(plan.items) == 0 {
		return answeredOutcome(plan.template, plan.empty)
	}
	recent, err := deps.countRecent(ctx, time.Now().Add(-proposeWindow))
	if err != nil {
		slog.WarnContext(ctx, "ai_router propose count failed", "template", plan.template, "err", err)
		return fallThrough(plan.template, reasonFilter)
	}
	remaining := proposeMaxPerDay - recent
	if remaining <= 0 {
		return refusedOutcome(plan.template, reasonProposalCap, proposeCapAnswer)
	}
	limit := min(proposeMaxPerRequest, remaining, len(plan.items))
	created := make([]proposalItem, 0, limit)
	for _, it := range plan.items[:limit] {
		id, err := deps.propose(ctx, proposedaction.Proposal{
			Caller:   proposedaction.Caller{IdentityID: in.identityID, UserID: in.userID},
			Kind:     proposedaction.KindCreate,
			Resource: string(plan.resource),
			Source:   proposedaction.SourceAgent,
			Payload:  it.payload,
		})
		if err != nil {
			slog.ErrorContext(ctx, "ai_router propose failed", "template", plan.template, "resource", plan.resource, "err", err)
			break
		}
		proposalSink(ctx).add(id)
		created = append(created, it)
	}
	if len(created) == 0 {
		out := answeredOutcome(plan.template, proposeFailedAnswer)
		out.reason = reasonProposeFailed
		return out
	}
	out := answeredOutcome(plan.template, renderProposed(plan, created, len(plan.items)))
	out.route = routeRouterProposed
	return out
}

// routeProposal dispatches the three propose templates; handled=false means "not a propose template".
func routeProposal(ctx context.Context, deps routerDeps, in routerInput, route airouter.Route, today time.Time) (routerOutcome, bool) {
	switch route.Template {
	case airouter.TmplFollowupStale, airouter.TmplARFollowup, airouter.TmplReorderLowStock:
	default:
		return routerOutcome{}, false
	}
	if !deps.proposeReady() {
		return fallThrough(route.Template, reasonTemplate), true
	}
	switch route.Template {
	case airouter.TmplFollowupStale:
		return routeStaleQuotes(ctx, deps, in, route, today), true
	case airouter.TmplARFollowup:
		return routeARFollowup(ctx, deps, in, route, today), true
	default:
		return routeReorder(ctx, deps, in, route, today), true
	}
}
