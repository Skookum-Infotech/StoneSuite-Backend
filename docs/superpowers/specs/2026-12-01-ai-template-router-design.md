# AI template router (v1) — design

Date: 2026-12-01. Source: `docs/superpowers/2026-11-22-ai-agent-gap-analysis.md` sections C/D, P1 item 2;
eval results in PR #501 (gemma4 8B, think off: held-out template 95%, slots 90%).

## Goal

One schema-constrained LLM call turns a question into `{template, slots}`. Go does everything else:
validation, sanitising, tenant-local dates, entity resolution under the caller's scope, the query, and
the answer text. When a named customer, vendor or record is not found or is ambiguous, the user gets a
clarifying question, never a guess.

## Non-goals (v1)

- Propose/write templates (`ar_followup_open_quotes`, `followup_stale_quotes`, `reorder_low_stock`) and
  `customer_brief`: the router recognises them, and v1 falls through to the existing path. The next PR
  adds the ProposedAction executors.
- Record types beyond invoice, quote, sales_order and purchase_order for filtered count/list/sum.
  Others fall through.
- An LLM compose step: v1 answers are rendered by Go (0 extra LLM calls).
- Any gate on model self-reported confidence. The eval showed it is constant (~0.9) and uninformative,
  so the schema drops the field.

## Constraints (unchanged)

Self-hosted Ollama only. The LLM never writes. Tenant isolation by DB. RBAC scope on every read.
"Not found" and "out of scope" are indistinguishable (IDOR rule). The router call sees **only the
user's own words**: the current question plus up to the 2 previous **user** turns, never assistant
text, retrieved chunks or record fields.

## Components

### 1. `airouter/` (new, pure, no DB, no app imports except none)
Ported from `cmd/ai-router-eval` (catalog, schema with fixed property order, prompt + few-shots, date
table, sanitize incl. name-side and product-name rules), minus `confidence`.
- `Catalog(types []string)`: the record_type enum is restricted to the record types the caller has
  grants for (computed in Go, before the call). The template list is fixed.
- `SystemPrompt(today time.Time)`, `Schema(types)`, `Messages(question, priorUserTurns)`.
- `Parse(raw string, types []string) (Route, error)`: JSON parse, then sanitize, then validate
  (template known, slots allowed, enums in range, dates `YYYY-MM-DD` with from ≤ to, amounts ≥ 0,
  days 1..365). Any failure is an error, which the caller treats as a fall-through.
- `Route{Template string; Slots Slots}` with typed `Slots` (pointer fields for optional values).

### 2. `globalsearch.AIHooks.Filter` (new optional hook)
```go
type AIFilter struct {
    StatusCodes []string      // lkp_record_status codes, e.g. "SENT"
    CustomerID  string        // module's customer key (internal id), resolved by the caller
    VendorUUID  string
    AmountMin, AmountMax *float64   // on grand_total
    DateField   string        // "created" | "due"
    From, To    *time.Time    // inclusive, tenant-local dates
    Overdue     bool          // invoice: due_date < today AND balance_due > 0
    Today       time.Time
}
type AIFilterRow struct { ID, Number, Party, StatusCode string; Total, Balance float64; Date time.Time }
type AIFilterFunc func(ctx, pool, scope authz.Scope, identityID string, f AIFilter, limit int) (rows []AIFilterRow, more bool, err error)
```
Implemented for invoice, quote, sales_order and purchase_order by building a `query.Request` against the
module's **own** resolver keys and calling its **own** `Search` (so scope ANDs with the filter). Status
codes map to the numeric `lkp_record_status` id where the module has no `status_code` key. An
unsupported filter for a module (e.g. `Overdue` on a quote) returns `ErrFilterUnsupported`, and the
router falls through.

Count and sum page through `Search` up to a cap of 500 rows. Past the cap the answer says
"more than 500" rather than a wrong number.

### 3. Status mapping
The router status enum maps to codes per module (for example `sent`→`SENT`, `paid`→`PAID`,
`pending_approval`→`PAPV`, `overdue` stays a bool). A status the module does not have falls through.

### 4. Entity resolution (`controllers/ai_router_entities.go`)
`customer_name` / `vendor_name` are resolved by the globalsearch provider's `Search` under
`authz.Check(<resource>, read)` scope:
- exactly one case-insensitive exact `DisplayName` match, or exactly one result overall → resolved;
- 0 results, or no read permission → clarify: *"I couldn't find a customer named "X". Check the
  spelling or pick one from Customers."*
- more than 1 → clarify: *"Which customer did you mean: A, B or C?"* (up to 5 names, all already within
  the caller's scope).
`lookup_record` with a number that does not resolve → *"I couldn't find INV-1042."* This is identical for
missing and out-of-scope records.

### 5. Executor (`controllers/ai_router.go`)
Runs in `runAskDispatch` after the zero-LLM fast paths and before `hasFilterHintCountIntent`, only when
`AI_ROUTER_ENABLED=true` (default false, ships dark) and the client supports `ChatJSON`.
- One `ChatJSON` call, with a 20s deadline and `usage.SourceRouter`.
- On LLM error or parse error → fall through, logged.
- `help` → fall through (existing help/RAG path). `unsupported` → fixed refusal text, route
  `router_refused`. v1-unsupported templates or types → fall through.
- `lookup_record` → existing `findModuleRecordByNumber` + `lookupModuleAnswer`.
- `count_records` / `list_records` / `sum_amount` → `Filter`; the answer is rendered by Go and states the
  applied filters (reuse the `describeFilters` style). A list shows up to 10 rows plus "and N more", with
  citations to the rows.
- At most 1 LLM call on the router path (hard rule; tested).
- `ai_router` slog line: template, outcome (`answered|clarify|refused|fallthrough:<reason>`), ms. No
  slot values (PII).

### 6. Config and observability
`AI_ROUTER_ENABLED` (bool, default false). New `usage.SourceRouter = "router"`. A new route label
`router` on the existing route metric. Docs: `docs/ai-assistant.md` rows for `AI_ROUTER_ENABLED`, and
the recommended `AI_CHAT_MODEL=gemma4` + `AI_THINK=false`.

### 7. Eval uses production code
`cmd/ai-router-eval` imports `airouter` for the catalog, prompt, schema, sanitize and dates, and deletes
its copies, so the eval measures exactly what ships. Scoring ignores confidence.

## Testing
- `airouter`: table-driven tests for schema order, sanitize (ported cases), Parse/validate (bad enum,
  bad date, from>to, disallowed slot), the date table, and grant-filtered record types.
- An isolation test: `Messages` never includes assistant turns; the system prompt contains no record
  text.
- `globalsearch` filter: unit tests for filter → `query.Request` mapping per module; a dbtest for
  scope composition (an `own` caller never sees others' rows).
- `controllers`: a fake `ChatJSON` drives each outcome (answered, not-found clarify, ambiguous clarify,
  refused, fallthrough on bad JSON, flag off means no LLM call, at most one LLM call).
