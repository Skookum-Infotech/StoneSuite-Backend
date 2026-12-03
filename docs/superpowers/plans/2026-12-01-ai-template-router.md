# AI template router v1 — plan

Spec: `docs/superpowers/specs/2026-12-01-ai-template-router-design.md`. Branch `feat/ai-template-router`.

Order: Steps 1 and 2 run in parallel (no shared files). Then Step 3. Step 4 runs in parallel with Step 3,
because it touches only `cmd/ai-router-eval`.

## Step 1 — `airouter/` package (independent)
Files: new `airouter/*.go` + tests only.
- Port from `cmd/ai-router-eval`: `catalog.go` (templates, slot defs, ordered schema MarshalJSON),
  `prompt.go` (system prompt, few-shots, routing rules), `dates.go` (date table), `sanitize.go` (with the
  #501 name-side and product-name rules). Drop `confidence` from the schema, the examples and the output.
- Export: `Templates` consts, `RecordTypes`, `SystemPrompt(today) (string, error)`,
  `Schema(types []string) ([]byte, error)` (record_type enum = `types` ∩ catalog; empty → error),
  `Messages(question string, priorUserTurns []string) []rag.Message` (keeps the last 2 user turns only),
  `Parse(raw string, types []string) (Route, error)` with a typed `Slots` struct (pointer optionals,
  `time.Time` dates) and validation: known template, allowed slots, enums, dates, from ≤ to, amounts ≥ 0,
  days 1..365.
- Tests: port the eval's schema, sanitize and dates tests, plus Parse/validate tables and an isolation
  test.
- Must not import any app package (`go list -deps` check in a test, or keep the imports obvious).

## Step 2 — `globalsearch` Filter hook + 4 modules (independent)
Files: `globalsearch/ai.go` (types), new `globalsearch/ai_filter.go` (paging helper, ErrFilterUnsupported,
status-code→id helper), `globalsearch/ai_sales.go`, `globalsearch/ai_purchasing.go`, plus tests. Read the
module resolvers: `invoice/resolver.go`, `quote/resolver.go`, `salesorder/resolver.go`,
`purchaseorder/resolver.go`.
- Add `AIFilter`, `AIFilterRow`, `AIFilterFunc` and `AIHooks.Filter` exactly as in spec §2.
- Per module, build a `query.Request` using only that module's resolver keys and call its `Search`:
  - status: use `status_code` where it exists (SO, PO); otherwise map code→`lkp_record_status` id
    with a parameterised query (look for an existing helper first).
  - customer: `customer_id` (invoice, quote, SO); vendor: `vendor_uuid` (PO).
  - amount → `grand_total` gte/lte; created → `created_at`; due → invoice `due_date`, quote
    `valid_until`, SO `payment_due_date`, PO `expected_date`.
  - Overdue: invoice only (`due_date` lt today AND `balance_due` gt 0); other modules return
    `ErrFilterUnsupported`.
  - Map Page records to `AIFilterRow` (Party = customer or vendor name).
- `AIFilterCustomerKey`: document how the caller gets the internal customer id from a resolved customer.
  If the customer provider's `Result.ID` is a uuid, add a small scoped `customer uuid → internal id`
  lookup in the appropriate store. Never trust a client value.
- Tests: table tests for the filter → `query.Clause` mapping per module, and a `dbtest` for scope
  composition on invoice.

## Step 3 — controllers executor (sequential, after 1 and 2)
Files: new `controllers/ai_router.go`, `controllers/ai_router_entities.go`,
`controllers/ai_router_render.go` + tests; edit `controllers/ai_dispatch.go` (one hook call + route
const), `config/config.go` (+test) for `AI_ROUTER_ENABLED`, `usage/context.go` (`SourceRouter`),
`docs/ai-assistant.md`.
- Flag off or no `StructuredLLMClient` → no LLM call, fall through.
- Prior user turns are taken from `pa.history` (user role only).
- Types = record types in `pa.grants` ∩ `airouter.RecordTypes`.
- Behaviour per spec §4–§5. Clarify and refused answers are `AskResult` with `Grounded=false` and no
  citations. The route names are `routeRouter`, `routeRouterClarify` and `routeRouterRefused`.
- Scope: `grants[recordType]` for the document read. Entity search uses `authz.Check` for
  `customer`/`vendor` read.
- Tests with a fake ChatJSON: every outcome in spec §Testing, plus "at most 1 LLM call" and "router
  messages contain no assistant text".

## Step 4 — eval imports airouter (parallel with 3)
Files: `cmd/ai-router-eval/*` only. Replace the local catalog, prompt, schema, sanitize and dates with
`airouter`. Delete the duplicates and their tests. Scoring drops confidence (remove `confidence.go` and
the report line). `testdata/recorded_sample.json` replay test stays green (adjust only if confidence
removal changes the parse).

## Step 5 — verify
`go build ./... && go vet ./... && go test ./...`, plus the dbtest when `TEST_DATABASE_URL` is set. Then
run the eval against local Ollama with gemma4 and `-no-think` on both case files. The targets are
held-out template ≥ 90 and slots ≥ 85.
