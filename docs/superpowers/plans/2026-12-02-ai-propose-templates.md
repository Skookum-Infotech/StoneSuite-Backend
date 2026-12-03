# AI router propose templates — plan

Spec: `docs/superpowers/specs/2026-12-02-ai-propose-templates-design.md`. Worktree
`.claude/worktrees/ai-propose-templates`, branch `feat/ai-propose-templates` (stacked on
`feat/ai-template-router`).

Steps 1–3 are independent and run in parallel. Step 4 needs step 1. Step 5 needs steps 2–4.

## Step 1 — `crmactivity.CreateTx` (independent)
Files: `crmactivity/store.go` (or a new `crmactivity/store_create_tx.go`) + test.
- Extract the insert part of `Create` into `CreateTx(ctx, tx pgx.Tx, recordUUID string, in CreateActivityInput, actorEmployeeID int) (*Activity, error)`.
  It sends **no** notification.
- `Create` opens the tx, calls `CreateTx`, commits, and then fires its existing confirmation email
  exactly as today. Behaviour must not change.
- Test: a `CreateTx` dbtest (skip without a DB). The existing tests stay green.

## Step 2 — working-set queries (independent)
Files: new `quote/store_stale.go` + test; new `purchaseorder/store_last_vendor.go` + test; a `PartyID` field on
`globalsearch.AIFilterRow` (customer uuid on invoice, quote and sales order; vendor uuid on purchase order),
filled in `globalsearch/ai_filter_sales.go` / `ai_filter_purchasing.go`.
- `quote.StaleSent(ctx, pool, scope, actorIdentityID string, cutoff time.Time, limit int) ([]StaleQuote, error)`:
  - finds SENT quotes whose latest `quote_history` move to SENT has `at < cutoff+1day`, with no
    `quote_conversion` row;
  - applies the same owner-scope predicate as `quote.Search`;
  - orders by sent-at ascending.
  - `StaleQuote{ID, Number, CustomerUUID, CustomerName string; SentAt time.Time; GrandTotal float64}`.
- `purchaseorder.LastVendorForItems(ctx, pool, itemUUIDs []string) (map[string]LastVendor, error)`:
  - for each item, takes the vendor uuid and name, plus the unit price, from its most recent PO line.
  - `LastVendor{VendorUUID, VendorName string; UnitPrice float64}`.
- All SQL uses `$n` parameters. Reuse the existing scope helper in each package; do not hand-roll a new one.

## Step 3 — proposal cap query (independent)
Files: `proposedaction/store_count.go` + test.
- `(*Store).CountSince(ctx, q Querier, identityID string, since time.Time) (int, error)`, run over
  `ai_proposed_action` and bound to the caller's identity.

## Step 4 — `agentaction/` executors (after step 1)
Files: new `agentaction/{register.go, crm_task.go, purchase_order.go}` + tests; `main.go` (one
`agentaction.Register(proposedActionRegistry)` call right after `proposedentity.Register`). Reference shape:
`proposedentity/vendor.go`, `proposedentity/register.go`.
- Implement both executors exactly as spec §Executors describes.
- `crm_activity` `InScope`: load the customer by uuid and apply the caller's `customer` scope (the same check
  CRM handlers use, `controllers/scope.go recordInScope` logic or its store equivalent). A missing customer
  means false.
- Both `Execute`s resolve the actor employee the way `proposedentity` does, and write `LogAuditFull(tx, …)`.
- Tests: Validate and Preview tables; registry contains both keys.

## Step 5 — router propose branch (after 2–4)
Files: new `controllers/ai_router_propose.go`, `controllers/ai_router_propose_render.go` + tests; edit
`controllers/ai_router.go` (`dispatchRoute` cases plus `routerDeps` seams), `controllers/ai_stream.go` and
`controllers/ai_ask.go` (`proposalIds` in `done` and in the JSON), `docs/ai-assistant.md`.
- Implement spec §Templates, §Limits, §Response.
- Seams on `routerDeps`: `staleQuotes`, `filter` (existing), `loadReplenishment`, `lastVendors`,
  `canCreate(resource)`, `countRecent`, `propose(Proposal) (id, error)`.
- The request-scoped proposal collector: `withProposalSink(ctx)` / `proposalSink(ctx)` in controllers. Ask
  and stream create the sink and read it when finishing.
- Answer text and `proposalIds`. The route is `router_proposed`. A cap refusal uses
  `routeRouterRefused` with reason `proposal_cap`.
- Tests per spec §Testing.
