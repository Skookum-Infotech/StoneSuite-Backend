# AI router propose templates — design

Date: 2026-12-02. This builds on the template router (`feat/ai-template-router`, PR #504). The source is
`docs/superpowers/2026-11-22-ai-agent-gap-analysis.md`: section C, section D (the propose tools), P1 item 3,
and G-1 and G-5.

## Goal

The router's three write-shaped templates stop falling through. For each one:
- the LLM still only picks the template and slots;
- Go builds the working set under the caller's scope;
- Go writes **ProposedAction rows owned by the asking human**.

Nothing executes until that user confirms through the existing `/api/tenant/actions/{id}/confirm`. That path
re-checks RBAC and scope under the user's *current* roles, re-validates, and runs the executor in one tx.

## Templates

| Template | Working set (Go, caller's scope) | Proposal per item |
|---|---|---|
| `followup_stale_quotes` (`days`, default 7) | quotes in SENT whose latest move to SENT (`quote_history`) is ≤ today−days, not converted (no `quote_conversion` row), owned within the caller's `quote` read scope | `crm_activity.create`: a `task` on the quote's customer, with subject "Follow up on Q-1001 (sent 12 days ago)" |
| `ar_followup_open_quotes` (`days` overdue threshold, default 0; optional `customer_name`) | customers with an overdue invoice (invoice Filter `Overdue`) ∩ customers with a SENT quote (quote Filter), both scoped | `crm_activity.create`: a `task` on the customer, with subject "Overdue $X on INV-…; open quotes Q-…" |
| `reorder_low_stock` (optional `vendor_name`) | `replenishment.LoadItems` items with `Needed > 0`; requires replenishment read (scope all, as the Replenishment page does) | `purchase_order.create`: one **draft** PO per vendor, using qty = `Needed` and the unit price from the last PO line |

**Vendor for reorder.** If the user names a vendor, it is resolved under scope with the same clarify rules as
v1, and all needed items go to that vendor. Otherwise each item goes to the vendor of its **most recent PO
line**. Items with no PO history are listed as "no vendor on record" and are not proposed.

**Reminders (G-1).** v1 proposes a follow-up *task*, not an email. An email needs a post-commit send hook in
`proposedaction`, which does not exist today. That hook is a separate decision and stays out of scope here.

All proposal text (subjects, PO lines) is rendered by Go from ids, numbers and amounts. The LLM writes none
of it.

## Limits and ownership
- At most **10 proposals per request**. Beyond that the answer says "showing the first 10 of N", taking the
  most overdue or stalest first.
- At most **30 proposals per user per rolling 24h**, counted from `ai_proposed_action` by `identity_id` and
  `created_at`. Over the cap the router refuses with a reason and creates no rows.
- **Pre-check.** Before proposing, `authz.Check(target resource, create)`. If the caller could never confirm,
  the router says so and creates nothing.
- `Proposal{Caller: asker, Source: agent}`. The proposal is owned by the asker (G-5 for interactive use;
  the automation-owned case is out of scope).

## Executors (new package `agentaction/`, registered in `main.go` next to `proposedentity.Register`)
- **`crm_activity` / create.** Payload `{customerId (uuid), subject, body, sourceRef}`.
  - `Validate`: uuid shape and length limits.
  - `Preview`: a subject plus the customer's name.
  - `InScope`: the parent customer is readable under the caller's `customer` scope, using the same
    owner check as the CRM handlers.
  - `Execute`: calls `crmactivity.CreateTx(tx, …, type task)`.
  - **New `CreateTx` twin.** It writes no notification. `Create` keeps its existing post-commit email by
    calling `CreateTx` and then notifying.
- **`purchase_order` / create.** Payload `{vendorId, lines[{itemId, qty, unitPrice}], sourceRef}`.
  - `Validate`: 1..50 lines, qty > 0, price ≥ 0.
  - `Preview`: the vendor name, line count and total.
  - `InScope`: always true (a new PO has no parent owner). RBAC is `purchase_order:create`.
  - `Execute`: calls `purchaseorder.CreateDraftTx`.
- Both executors audit with `LogAuditFull(tx, …)`, with `via=ai_agent` taken from provenance.

## Response
- The answer text lists what was proposed and says "Review and confirm them in Actions."
- Proposal ids reach the client as a new `proposalIds` field:
  - in the SSE `done` payload;
  - in the non-streaming ask JSON.
- They are carried by a request-scoped collector on the context, so `ragcore.AskResult` (vendored) is
  untouched.
- The route is `router_proposed`.

## Non-goals
- No email sending.
- No batch confirm endpoint.
- No `batch_id`/`conversation_id` columns, and so no migration.
- `customer_brief` keeps falling through.

## Testing
- Executors: table tests for Validate and Preview. Confirm-path tests with fakes cover:
  - out-of-scope customer → 404;
  - missing permission → 403;
  - Execute calls the store `*Tx` path.
- `quote` stale query and the last-vendor query: dbtests (skip without a DB) and SQL built with `$n` only.
- Router: fake deps for each template. They check the caps (10 per request, 30 per day), the create
  pre-check, that proposals belong to the caller, that there is still at most 1 LLM call, and that
  `proposalIds` reach the response.
