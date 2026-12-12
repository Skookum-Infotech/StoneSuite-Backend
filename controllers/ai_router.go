package controllers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"

	"stonesuite-backend/ai"
	"stonesuite-backend/airouter"
	"stonesuite-backend/authz"
	"stonesuite-backend/config"
	"stonesuite-backend/globalsearch"
	"stonesuite-backend/usage"
)

// Dispatch routes of the template router.
const (
	routeRouter        = "router"
	routeRouterClarify = "router_clarify"
	routeRouterRefused = "router_refused"
)

// Router outcomes, logged as the ai_router "outcome" field.
const (
	routerOutcomeAnswered    = "answered"
	routerOutcomeClarify     = "clarify"
	routerOutcomeRefused     = "refused"
	routerOutcomeFallthrough = "fallthrough"
)

const (
	// routerCallTimeout is the hard deadline of the single router model call.
	routerCallTimeout = 20 * time.Second
	// routerWarmWait is how long a question waits for a model warm-up; it must
	// leave time to answer within askMaxDuration.
	routerWarmWait = 75 * time.Second
	// routerMaxTokens caps the router call's output; a route is a tiny JSON object.
	routerMaxTokens = 400
	// routerRoleUser is the only chat role the router ever sends or reads.
	routerRoleUser = "user"
	// routerRefusedAnswer is the fixed reply for a request outside the assistant's remit.
	routerRefusedAnswer = "I can't do that here. I can look up, count, list and total your records, or explain how StoneSuite works."
)

// Fall-through reasons, logged as the ai_router "reason" field.
const (
	reasonNoTypes     = "no_types"
	reasonToday       = "today_failed"
	reasonPrompt      = "prompt_failed"
	reasonLLM         = "llm_failed"
	reasonDown        = "llm_down"
	reasonParse       = "parse_failed"
	reasonTemplate    = "template_not_handled"
	reasonRecordType  = "record_type_not_handled"
	reasonNoNumber    = "no_number"
	reasonNotFound    = "not_found_unscoped"
	reasonStatus      = "status_not_mapped"
	reasonDateField   = "date_field_not_handled"
	reasonNameSide    = "name_side_mismatch"
	reasonEntity      = "entity_lookup_failed"
	reasonFilter      = "filter_failed"
	reasonUnsupported = "filter_unsupported"
)

// routerOutcome is the result of one router attempt.
type routerOutcome struct {
	res      ragcore.AskResult
	route    string
	kind     string
	reason   string
	template string
}

// fallThrough is the outcome that hands the question to the existing path.
func fallThrough(template, reason string) routerOutcome {
	return routerOutcome{kind: routerOutcomeFallthrough, reason: reason, template: template}
}

// clarifyOutcome wraps a clarifying question as an ungrounded, citation-free answer.
func clarifyOutcome(template, text string) routerOutcome {
	return routerOutcome{
		res:      ragcore.AskResult{Answer: text, Citations: []ragcore.Citation{}},
		route:    routeRouterClarify,
		kind:     routerOutcomeClarify,
		template: template,
	}
}

// routerInput is everything the executor needs from the request.
type routerInput struct {
	question string
	history  []ragcore.Message
	grants   ai.Grants
	// identityID and userID are the asker's, from the JWT; proposals are owned by them.
	identityID string
	userID     string
}

// routerDeps are the executor's seams: the model call, tenant clock, record
// lookup, entity search and module filter. Production wires them to the real
// stores; tests inject fakes.
type routerDeps struct {
	chatJSON     func(ctx context.Context, system string, msgs []ragcore.Message, schema []byte) (string, error)
	today        func(ctx context.Context) (time.Time, error)
	lookup       func(ctx context.Context, number string) (ragcore.AskResult, bool)
	searchEntity func(ctx context.Context, kind entityKind, name string) ([]globalsearch.Result, error)
	customerID   func(ctx context.Context, customerUUID string) (string, error)
	hasFilter    func(recordType string) bool
	filter       func(ctx context.Context, recordType string, scope authz.Scope, f globalsearch.AIFilter) ([]globalsearch.AIFilterRow, bool, error)
	proposeDeps
}

// routeTemplate runs the template router when AI_ROUTER_ENABLED is on and the
// chat client supports structured output; ok=false means "fall through to the
// existing path" and is returned for every failure.
func (h *AIOps) routeTemplate(ctx context.Context, pa preparedAsk, question string) (ragcore.AskResult, string, bool) {
	if !config.AppConfig.AIRouterEnabled {
		return ragcore.AskResult{}, "", false
	}
	if _, ok := h.routerClient().(ragcore.StructuredLLMClient); !ok {
		return ragcore.AskResult{}, "", false
	}
	in := routerInput{question: question, history: pa.history, grants: pa.grants, identityID: pa.identityID, userID: pa.callerUserID}
	warm := func() { h.launchWarmUp(ctx, pa.tenant.ID, pa.pool) }
	out := h.runRouterWarm(ctx, h.newRouterDeps(pa), in, warm)
	return out.res, out.route, out.kind != routerOutcomeFallthrough
}

// runRouterWarm runs the router once the model is warm. A question sent during
// a warm-up waits for it: on a CPU box the two slow each other past
// routerCallTimeout. When the box turns out to be stopped, warm starts it and
// the router runs once more.
func (h *AIOps) runRouterWarm(ctx context.Context, deps routerDeps, in routerInput, warm func()) routerOutcome {
	if h.waker == nil || h.warmer == nil {
		return runRouter(ctx, deps, in)
	}
	h.warmer.wait(ctx, routerWarmWait)
	out := runRouter(ctx, deps, in)
	if out.reason != reasonDown {
		return out
	}
	h.warmer.forget()
	warm()
	h.warmer.wait(ctx, routerWarmWait)
	return runRouter(ctx, deps, in)
}

// newRouterDeps wires the executor's seams to the request's pool and caller.
func (h *AIOps) newRouterDeps(pa preparedAsk) routerDeps {
	deps := routerDeps{
		chatJSON: h.routerChatJSON,
		today:    func(ctx context.Context) (time.Time, error) { return routerToday(ctx, pa.pool) },
		lookup: func(ctx context.Context, number string) (ragcore.AskResult, bool) {
			return lookupModuleAnswer(ctx, pa.pool, pa.grants, pa.identityID, number, "", true)
		},
		searchEntity: func(ctx context.Context, kind entityKind, name string) ([]globalsearch.Result, error) {
			return searchEntityUnderScope(ctx, pa.pool, pa.identityID, kind, name)
		},
		customerID: func(ctx context.Context, customerUUID string) (string, error) {
			return globalsearch.ResolveCustomerInternalID(ctx, pa.pool, customerUUID)
		},
		hasFilter: func(recordType string) bool {
			p, ok := globalsearch.AIByRecordType(recordType)
			return ok && p.AI.Filter != nil
		},
		filter: func(ctx context.Context, recordType string, scope authz.Scope, f globalsearch.AIFilter) ([]globalsearch.AIFilterRow, bool, error) {
			p, ok := globalsearch.AIByRecordType(recordType)
			if !ok || p.AI.Filter == nil {
				return nil, false, globalsearch.ErrFilterUnsupported
			}
			return p.AI.Filter(ctx, pa.pool, scope, pa.identityID, f, globalsearch.AIFilterMaxRows)
		},
	}
	deps.proposeDeps = h.newProposeDeps(pa)
	return deps
}

// routerToday is today's date in the tenant's own timezone, via the shared
// tenantToday helper (company-profile timezone, configured fallback).
func routerToday(ctx context.Context, pool *pgxpool.Pool) (time.Time, error) {
	fallback, err := time.LoadLocation(config.AppConfig.AutomationDefaultTimezone)
	if err != nil {
		fallback = time.UTC
	}
	return tenantToday(ctx, pool, fallback), nil
}

// runRouter makes at most one model call, executes the chosen template and
// logs one ai_router line (never slot values).
func runRouter(ctx context.Context, deps routerDeps, in routerInput) routerOutcome {
	start := time.Now()
	out := executeRouter(ctx, deps, in)
	slog.Info("ai_router", "template", out.template, "outcome", out.kind, "reason", out.reason, "ms", time.Since(start).Milliseconds())
	return out
}

// executeRouter is runRouter without the logging.
func executeRouter(ctx context.Context, deps routerDeps, in routerInput) routerOutcome {
	types := routerTypes(in.grants)
	if len(types) == 0 {
		return fallThrough("", reasonNoTypes)
	}
	today, err := deps.today(ctx)
	if err != nil {
		return fallThrough("", reasonToday)
	}
	system, err := airouter.SystemPrompt(today)
	if err != nil {
		return fallThrough("", reasonPrompt)
	}
	schema, err := airouter.Schema(types)
	if err != nil {
		return fallThrough("", reasonPrompt)
	}
	callCtx, cancel := context.WithTimeout(usage.WithSource(ctx, usage.SourceRouter), routerCallTimeout)
	defer cancel()
	raw, err := deps.chatJSON(callCtx, system, airouter.Messages(in.question, priorUserTurns(in.history)), schema)
	if err != nil {
		// A timeout is also reported as unavailable; only a live deadline means "down".
		if errors.Is(err, ragcore.ErrUnavailable) && callCtx.Err() == nil {
			return fallThrough("", reasonDown)
		}
		return fallThrough("", reasonLLM)
	}
	route, err := airouter.Parse(raw, types)
	if err != nil {
		return fallThrough("", reasonParse)
	}
	return dispatchRoute(ctx, deps, in, route, today)
}

// dispatchRoute executes a validated route; every template v1 does not handle falls through.
func dispatchRoute(ctx context.Context, deps routerDeps, in routerInput, route airouter.Route, today time.Time) routerOutcome {
	switch route.Template {
	case airouter.TmplUnsupported:
		return routerOutcome{
			res:      ragcore.AskResult{Answer: routerRefusedAnswer, Citations: []ragcore.Citation{}},
			route:    routeRouterRefused,
			kind:     routerOutcomeRefused,
			template: route.Template,
		}
	case airouter.TmplLookupRecord:
		return routeLookupRecord(ctx, deps, route)
	case airouter.TmplCountRecords, airouter.TmplListRecords, airouter.TmplSumAmount:
		return routeFiltered(ctx, deps, in, route, today)
	default:
		if out, handled := routeProposal(ctx, deps, in, route, today); handled {
			return out
		}
		return fallThrough(route.Template, reasonTemplate)
	}
}

// routeLookupRecord answers a record-number lookup through the existing module
// lookup. A number that resolves to nothing in scope is a clarify, identical
// for missing and out-of-scope records; a CRM or untyped number that no module
// holds falls through, since the router did not search CRM records.
func routeLookupRecord(ctx context.Context, deps routerDeps, route airouter.Route) routerOutcome {
	number := strings.ToUpper(strings.TrimSpace(route.Slots.Number))
	if number == "" {
		return fallThrough(route.Template, reasonNoNumber)
	}
	if res, found := deps.lookup(ctx, number); found {
		return routerOutcome{res: res, route: routeRouter, kind: routerOutcomeAnswered, template: route.Template}
	}
	if !isModuleType(route.Slots.RecordType) {
		return fallThrough(route.Template, reasonNotFound)
	}
	return clarifyOutcome(route.Template, fmt.Sprintf("I couldn't find %s.", number))
}

// routerTypes is the record types the caller may read, restricted to the router's catalog.
func routerTypes(grants ai.Grants) []string {
	var out []string
	for _, t := range grants.Types() {
		for _, known := range airouter.RecordTypes {
			if t == known {
				out = append(out, t)
				break
			}
		}
	}
	return out
}

// priorUserTurns returns the user-role turns of history; assistant text never reaches the router.
func priorUserTurns(history []ragcore.Message) []string {
	var out []string
	for _, m := range history {
		if m.Role == routerRoleUser {
			out = append(out, m.Content)
		}
	}
	return out
}
