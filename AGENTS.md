# StoneSuite Backend — Codex Memory

## What This Service Is
Go backend for **StoneSuite**, a multi-tenant, white-label dynamic CRM platform built on database-per-tenant architecture. Each customer org gets a fully isolated database with a dynamic workflow engine, custom fields (≤15 per workflow, JSONB), dynamic RBAC (resource + action + scope), multi-user workspaces, and central auth (email/password + JWT + OAuth SSO via Entra ID/Cognito/Okta).

The frontend (React 19 + TypeScript + Vite) lives in a separate repo: [Skookum-Infotech/StoneSuite](https://github.com/Skookum-Infotech/StoneSuite). This repo was split out of that monorepo's `backend/` directory on 2026-07-02, with git history preserved; treat it as the sole source of truth for backend code going forward.

## Repo Structure
```
.
├── fly.toml                 # Fly.io deploy config (v2); ollama/ ships its own fly.toml
├── Dockerfile               # Multi-stage Alpine build (CGO_ENABLED=0)
├── main.go                  # Entry point: init CP, apply migrations, wire routes, start server
├── config/                  # Env-based AppConfig struct
├── tenancy/                 # Control-plane registry, resolver, router, middleware
├── authz/                   # RBAC: permission catalog, enforcer
├── workflow/                # Workflow engine: state machines, custom fields, seed data
├── crmstore/                # v1 JSONB + v2 relational CRM record stores
├── query/                   # Store-agnostic record filter/sort/keyset-pagination engine
├── controllers/             # HTTP handlers + module route wiring (tenant, CRM, RBAC, onboarding)
├── middleware/              # JWT auth, tenancy resolver, request logging, recover, rate limiting
├── userstore/               # Tenant user store
├── quote/ estimate/ salesorder/ invoice/ payment/ creditmemo/ refund/ vendors/
│                            # Relational document modules (clone twins) — see "Document Modules"
├── purchaseorder/ requisition/ itemreceipt/ vendorbill/ vendorcredit/ vendorpayment/ expense/
│                            # Purchasing & AP document modules (same clone discipline)
├── fabrication/ orderform/ portal/
│                            # Fabrication & Installation jobs; customer-portal order form + read surface
├── inventory/ inventoryadjustment/ inventorycount/ inventorytransfer/ bintransfer/
│                            # Inventory items + stock documents (IADJ, cycle count, ITRF, BTRF)
├── chartofaccounts/ accountingperiod/ journal/ cashtransfer/
│                            # Accounting: CoA, fiscal calendar, journal entries, cash transfers
├── approvalchain/           # Shared approval engine + module registry + Notify* helpers
├── globalsearch/            # Cross-module search fan-out + AI (RAG) per-module hooks
├── docflow/ docpdf/ docextract/ docextractjob/ importer/ recordemail/
│                            # Document status plumbing, PDF rendering, extraction, CSV/XLSX import, record email threads
├── companyprofile/ companylocation/ onboardingseed/ aisettings/ dashboardui/ feedback/ auditstore/ crmactivity/ customernote/ mytransactions/
│                            # Tenant settings, onboarding seed, dashboards, feedback, audit read model, activity/notes
├── saml/                    # SAML 2.0 SSO wrapper (see docs/SAML_SETUP.md)
├── duplicate/ kitref/ linedim/ dateonly/ dbtestutil/
│                            # Small shared helpers (dup-error, kit/line-dimension resolution, DATE type, DB test fixtures)
├── apidocs/ scripts/ deployment/
│                            # OpenAPI/Postman generation (cmd/gen-apidocs), dev scripts, deploy assets
├── ai/                      # Provider-agnostic RAG primitives (Embedder/LLMClient, orchestrator); dep-free of app pkgs
├── ollama/                  # Self-hosted Ollama LLM — its own Fly app (Dockerfile/fly.toml/entrypoint)
├── cmd/                     # CLIs: rag-ingest-help, gen-apidocs, ai-e2e, docextract-eval, backfill-* one-offs
├── jobqueue/                # Async job queue
├── automation/              # Date-triggered automation: tick Runner, Jobs, tenant clock, send window
├── automation-cron/         # Cloudflare Worker that signs the 15-min automation tick
├── provisioning/            # Provisioner: queue, worker, async job runner
├── services/                # Email service, provisioning helpers
├── storage/                 # R2 per-tenant bucket client
├── secret/                  # Field-level secret encryption (SECRET_ENCRYPTION_KEY)
├── cache/ models/           # In-process cache; shared model types
├── metrics/ logship/        # Prometheus metrics, Axiom log shipping
├── docs/                    # Embedded help-doc corpus (docs/embed.go) + concept notes
└── database/migrations/
    ├── control_plane/schema.sql  # Canonical CP schema: tenants, identities, invites, sso_configs, audit_logs
    └── tenant/schema.sql         # Canonical tenant template: workflows, states, transitions, records, module tables, audit_logs
```

## Common Commands
```bash
go run .                  # start server → http://localhost:8080
go test ./...             # run all tests
go test -tags dbtest ./... # run DB-backed tests too (needs TEST_DATABASE_URL; skip cleanly otherwise)
go build ./...             # verify build compiles
golangci-lint run          # lint (requires golangci-lint installed)
```

**Note:** `gh` CLI may not be authenticated in this environment — if `gh pr create`/`gh auth login` fails, use the GitHub MCP connector tools (`mcp__github__create_pull_request`, etc.) instead.

## Feature Pipeline

`/feature <description>` (`.Codex/commands/feature.md`) drives a feature end-to-end:
classify → design + plan → **approval gate** → implement → verify → conditional review
fan-out → capped fix loop → report. It stops with a dirty tree and a suggested commit
message; it never commits, pushes, or opens a PR.

| Stage | Runs as | Model |
|---|---|---|
| Orchestrate, design, plan, triage | main session | Opus 4.8 |
| Implement a plan step / apply fixes | `go-implementer` | Sonnet 5 |
| Tests + consolidated report | `go-verifier` | Sonnet 5 |
| Drift / tenancy / migration / filter checks | the 4 existing agents | haiku |

Design/plan/orchestration is `superpowers` (`brainstorming`, `writing-plans`,
`dispatching-parallel-agents`) — do **not** build parallel design, planner, or reviewer
agents; they duplicate it and pay a cold-start context tax at every handoff.

**Push each new check to the cheapest layer that can catch it:**
hooks (`.Codex/hooks/`, zero tokens, deterministic only) → CI (zero tokens, needs real
execution) → haiku agents (`.Codex/agents/`, read-only, narrow judgement) → skills
(`.Codex/skills/`, domain knowledge, progressive disclosure via `references/`) →
superpowers → `/feature`.

Two rules learned the hard way: a guard that fires on known-good content gets ignored, so
scope whole-file checks to what is *never* legitimate and diff-scope the rest; and an
agent whose rules find nothing on known-drifted code is worthless, so write rules against
measured drift, not principle.

## Deployment (Fly.io)

**Stack:** Fly.io (single Go app, `iad` region, **scale-to-zero** — the Machine stops when idle and auto-starts on the next request, ~1-2s cold start; costs nothing at idle) + Neon Postgres (single project, ~30 tenant databases + control-plane DB).

**Deploy pipeline:** `.github/workflows/deploy-backend.yml` runs on every PR merged to `master`: test → `flyctl deploy` → health-check `GET /api` → auto-rollback on failure. `.github/workflows/ci-backend.yml` gates PRs and pushes to `develop`/`master` with build/vet/test + `govulncheck`.

**One-time setup:**
```bash
brew install flyctl
fly auth login
```

**Secrets** (`fly secrets set ...`): `CONTROL_PLANE_DB_URL`, `PROVISION_ADMIN_DB_URL`, `JWT_SECRET`, `SECRET_ENCRYPTION_KEY`, `NOTIFY_URL` (`https://stonesuite-notify.fly.dev` for **every** env — the one shared notify service), `NOTIFY_API_KEY` (the `X-Internal-Secret` shared secret `stonesuite-notify` checks; must match that app's `INTERNAL_SERVICE_SECRET`); optional `R2_ACCOUNT_ID`/`R2_ACCESS_KEY_ID`/`R2_SECRET_ACCESS_KEY`/`CLOUDFLARE_API_TOKEN`, `SENTRY_DSN`, `METRICS_TOKEN`, `AXIOM_TOKEN`/`AXIOM_DATASET`, `AUTOMATION_TICK_SECRET` (≥32 chars; must equal the `automation-cron` Worker's secret — unset disables date-triggered automation, so scheduled vendor payments never dispatch), `AUTOMATION_DEFAULT_TIMEZONE` (default `America/Chicago`, for tenants with no company-profile timezone), `AUTOMATION_KV_NAMESPACE_ID` + `AUTOMATION_KV_API_TOKEN` (with `CLOUDFLARE_ACCOUNT_ID`; all three or none — lets the platform switch mirror into the Worker's KV namespace; the token needs only Workers KV Storage: Edit, not the broad R2 token). (`SMTP_*`/`SENDER_*`/`RESEND_API_KEY` are dead config — every email now goes through `stonesuite-notify`, no direct SMTP/Resend path remains in this repo.) If `NOTIFY_URL`/`NOTIFY_API_KEY` are unset or wrong, `services.SendNotification` fails and document-send returns 502; if they're right but `stonesuite-notify`'s own downstream (Resend) is failing, sends return 200 and the email silently never arrives — check `fly logs -a stonesuite-notify` and the Resend dashboard.

**GitHub Actions secret required:** `FLY_API_TOKEN` (repo secret, `environment: Prod`) — needed for `deploy-backend.yml` to run `flyctl deploy`.

**Manual deploy:**
```bash
fly deploy
fly logs
fly status
```

`fly.toml` is source-controlled — never edit deploy config via the Fly dashboard. `CORS_ORIGIN`/`FRONTEND_URL` must match the deployed frontend's exact origin (Cloudflare Pages URL); a mismatch blocks all browser API calls with CORS errors.

**Never use down-migrations** — recovery is via Neon point-in-time restore or branching.

## Go Rules (always enforce)
- Package names: lowercase, single word, no underscores.
- Errors: always check and wrap — `fmt.Errorf("context: %w", err)`. Never swallow.
- No `panic()` in production paths — return errors up the call stack.
- Struct fields: PascalCase (exported) for JSON marshaling; lowercase for internal.
- Interfaces: define at point of use (consumer side), not at implementation.
- HTTP handlers: `func (h *Handler) Name(w http.ResponseWriter, r *http.Request)`.
- Service/DB functions: `context.Context` as first parameter.
- All config via env vars — never hardcode values; use `config.AppConfig`.
- No global mutable state — inject dependencies via constructor.
- Tests: `testify`, table-driven for all pure functions.
- Goroutines: must have explicit exit strategy (WaitGroup or channel).

## Strict Implementation Rules (CRITICAL)

### Multi-Tenancy (Inviolable)
1. **Every query is tenant-scoped by construction.** No `WHERE tenant_id` filters. Instead: separate databases (`tenant_<slug>`) — the DB connection itself is the scope; in control-plane queries, always explicitly filter by `identity.tenant_id` or `tenant.id`.
2. **Never select/join across tenant databases.** Tenants are fully isolated.
3. **TenantResolver middleware is MANDATORY** on all tenant-scoped routes. Missing it = security bug.
4. **JWT carries `tenant_id` + `user_id` + `identity_id`.** Every handler gets these from context via `TenantFromContext()`, `UserFromContext()`, etc.

### RBAC (Permission Enforcement)
1. **Every mutation (POST/PATCH/DELETE) must check `Require(resource, action)`** before executing.
2. **Every list/read (GET) must apply scope filtering** (`all|own`) from the caller's roles. The scope model is two-level and fail-closed — the `team` scope was retired in `2dd211f`, and anything unrecognized narrows to `own`.
3. **Single-record access must enforce ownership scope, not just the permission (IDOR guard).** Use `recordInScope(ctx, pool, scope, identityID, ownerUserID)` (controllers/scope.go:29) on every single-record GET/PATCH/DELETE/transition. CRM record handlers get this for free via `authCRMByRecordID`; `WorkflowOps` uses `enforceRecordScope`. On scope denial return **404** (not 403) so ids can't be enumerated.
4. **No permission bypass.** If a handler ever skips the enforcer, it's a bug.
5. **System roles (super_admin, guest) are immutable** — cannot be deleted or modified by users.
6. **Log security events.** Failed logins, permission denials, IDOR attempts, and rate-limit hits go through `logSecurityEvent(r, "<event>", kv...)` or `slog.Warn("security event", ...)` with a stable `security_event` key. Never log passwords or raw tokens.

### Document Modules (Clone Discipline)
The relational document modules — `quote`, `estimate`, `salesorder`, `invoice`, `payment`, `creditmemo`, `refund`, `vendors` — are structural **copy-paste twins** cloned from one skeleton (package + `tenant/schema.sql` tables + controller wired in `controllers/` + RBAC catalog entries + status/approval flow). There is no shared base, so a cross-cutting fix (auth chain, scope plumbing, `logSecurityEvent`, registration) must be **hand-ported to every module**.
1. **Scaffold new modules with the `new-module` skill** — it wires the full security chain; don't hand-roll.
2. **After editing any module, run the `module-drift-checker` agent** to catch copy-paste leftovers and missing auth/scope/logging.
3. A module's `store.go` should be split by verb (`store_create.go`/`store_update.go`/`store_transition.go`/`store_search.go` or `search.go`, naming varies by module vintage) once it grows large; `invoice/store_line_resolve.go` is the reference pattern for pulling out shared line-resolution helpers. Some existing "clean" siblings (`quote`, `estimate`) still exceed the 300-line file cap — known pre-existing drift, not a new problem to fix reflexively.

### Notifications (`approvalchain/` + `services/notify.go` + `stonesuite-notify`)
Approval/transition notifications route through the shared `approvalchain` engine to a
separate deployed service, `stonesuite-notify` (its own repo, shares this app's
`JWT_SECRET` so a StoneSuite JWT authenticates against both).
1. **A module is notification-dead until it's registered in `approvalchain/registry.go`.**
   Every `Notify*` helper in `approvalchain/notify.go` (`NotifyApprovalRequested`,
   `NotifyApprovalRejected`) and the shared `engine.Approve()` no-op immediately when
   `ModuleConfig.DisplayName == ""` (`approvalchain/notify.go:55,86,128`) — this is the
   guard `registry_test.go` checks against. Scaffolding a module without filling in
   `DisplayName`/`Resource`/`OwnerColumn`/`NumberColumn` on its `Record`/`ModuleConfig`
   silently ships approvals with zero notifications; same clone-discipline trap as the
   module system itself, and just as easy to miss in review.
2. **Every transition handler must call a `notifyTransition` hook after a successful
   status change** — see `invoice/store_transition.go` for the reference pattern (compute
   `requiredHere`/`targetApprovers` via `approvalchain.ActiveApproverCount`, then call
   `approvalchain.NotifyApprovalRequested`/`NotifyApprovalRejected` with an `EventContext`).
   Approve/reject already fire from the shared engine; transition does not, so hand-port
   this call to every new module the same way as auth/scope/logging.
3. **Set `ActorUserID` on every `services.NotificationRequest`** you build outside the
   engine (e.g. document-send in `controllers/documents.go`, workspace invites in
   `controllers/user.go` via `services.SendUserInviteEmailWithResult`) — omitting it means
   Notify can't tell who performed the action, which breaks any "you just did this"
   notification addressed back to the actor.
4. **Don't inline notify HTTP calls into `controllers/`** — go through `services/notify.go`'s
   existing client.
5. **A handler that sends a transactional email must surface the outcome, not swallow it.**
   Return `"emailSent": bool` in the JSON response and log failures via `slog` (never a new
   `log.Printf` — CI guards this in the request-path packages). Best-effort delivery is fine
   (the invite/reset link is still returned), but a silent "sent" when Notify or its
   downstream Resend is failing is the bug that keeps recurring. Persist the returned notify
   ids on the domain row (`SendNotificationWithResult` + a `notify_notification_ids TEXT[]`
   column) so a "did it actually arrive?" reconciliation is possible — `controllers/user.go`
   `InviteUser` and `controllers/documents.go` `Send` are the reference.
6. **This backend never talks to Resend — inbound included.** A customer's reply to a record
   email (Communication tab) is received by Resend, whose `email.received` event goes to
   `stonesuite-notify`'s `POST /api/webhooks/resend`; notify fetches the mail and forwards it to
   `POST /api/internal/email/inbound` (HMAC-signed with `NOTIFY_API_KEY`, verified by
   `middleware.VerifyInternalSignature` + `ReplayGuard`). Don't add `RESEND_API_KEY`, a Resend
   SDK/HTTP client or a Svix verifier here. `REPLY_EMAIL_DOMAIN` must equal notify's value —
   notify uses it to decide which received mail to forward. Files attached to a reply follow the
   same rule: the mail route only records their metadata (and answers with `uploadRef` + `pending`),
   then notify sends each file to `PUT /api/internal/email/inbound/{ref}/attachments/{id}`
   (signed, raw bytes, `recordemail` limits) and the backend copies it into the tenant's R2 bucket
   (`record_email_attachment`). Staff attachments on a reply are multipart, 5 MB total
   (`recordemail.ReplyMaxTotalBytes`, mirrored in the web app's `lib/recordEmail.ts`).

### Global Search (`globalsearch/` + `GET /api/tenant/search`)
Cross-module search fans a term out to every registered provider in parallel, each
through that module's own `query.SearchResolver`, gated by its own RBAC resource +
scope; denied/erroring groups are silently omitted. Results are grouped by entity
type and carry `Domain`/`Module` route segments the frontend feeds to
`recordRoute()`.
1. **A module is search-dead until it's registered in `globalsearch/registry.go`**
   (a `providers_*.go` `addProvider(...)`) **and added to
   `globalsearch/registry_test.go`'s `TestRegistry_ExpectedKeys`.** Same
   clone-discipline trap as `approvalchain/registry.go` — the `new-module` skill
   covers this step.
2. **`Provider.Module` is the frontend route segment, not always the registry
   `Key`** (e.g. `fabrication_job` → `sales/installation`, `inventory_item` →
   `inventory/item`). Cross-check every value against the frontend router.
3. **The fan-out runs no SQL of its own** — a provider calls its module's existing
   `Search(...)` with `query.Request{Search: term}`. Don't hand-roll search SQL in
   `globalsearch/`; the exceptions (`userstore.Search`, `crmstore.SearchActivity`)
   still use `query.StripLikeMeta` + `$n` params, never interpolation.

### Automation Engine (`automation/` + `POST /api/internal/automation/tick`)
The `automation-cron` Worker signs a tick once a day (14:00 UTC); `automation.Runner` runs every
`DefaultJobs()` entry per servable tenant **inside the request** (scale-to-zero can stop the
machine after the response).
0. **Platform on/off, default OFF** (`platform_automation_settings`, control plane;
   `GET/PUT /api/platform/automation`, platform-admin only). Every tick wakes the Fly
   machine and Neon, so the Worker reads a Cloudflare KV mirror (`automation_enabled`) and
   does not call the backend unless it is `"1"`; the tick re-checks the DB flag as a
   backstop and fails closed. The DB row is the source of truth, KV is a mirror: PUT writes
   DB first, then KV (502 + retry if KV fails). It also gates scheduled vendor-payment
   dispatch. Any new job inherits this; don't add a second scheduler path around it.
1. **"Today" is tenant-local, computed in Go** (`automation.TenantToday` /
   `TenantLocation`, from `company_profile.timezone`, fallback
   `AUTOMATION_DEFAULT_TIMEZONE`) and passed as a `$n` param. Automation SQL never uses
   `CURRENT_DATE`. External sends respect `InSendWindow` (08:00–18:00 local).
2. **Writes made by automation run under `automation.WithSystemActor(ctx)`**, so audit
   observers ignore them (loop guard: check `automation.IsSystemActor(ctx)` — an empty
   `AuditEvent.ActorUserID` does **not** mean automation; several human write paths pass
   `""`). Employee-keyed columns use
   `automation.SystemEmployeeID` (seeded employee 1). There is no automation `users` row;
   don't add one.
3. **Every outbound send carries `services.NotificationRequest.IdempotencyKey`** set to
   `sha256hex(occurrence key or digest key)` (always 64 bytes; notify caps keys at 128 and
   already scopes them per recipient, so never put the recipient in it), so a retry after a
   timeout can't double-send.
4. **Audit observers are a list** (`workflow.RegisterAuditObserver`). Each one runs
   panic-isolated, and none may block the write.
5. **AR dunning (`ar_dunning`, `automation/ar_*.go`)** emails one digest per customer per
   day for overdue/due-soon invoices. All six system automation rules (`ar_dunning`, `quote_expiry`, `estimate_expiry`, `approval_stuck`, `install_tomorrow`, `anomaly_scan`) are seeded **enabled** with `enabled_at` stamped (a NULL `enabled_at` makes every stage `pre_enable` forever), so the platform switch is the only master gate; tenants can still toggle it via
   `GET /api/tenant/automation/rules` (`automation:read`) and `PUT /api/tenant/automation/rules/{key}`
   (`automation:configure`, body `{"enabled":bool}`). Enabling stamps `automation_state.enabled_at`
   only on a disabled-to-enabled change (re-enable resets it, so no backlog blast); the rule
   flip and state write share one transaction. Each tick runs plan first (idempotent occurrence
   rows, window `due_date` in [today-60, today+3], stages never before their date), then `drain`
   (leases, guards, retry states). Caps and the tenant kill switch **defer** a digest (`planned`,
   `run_at` pushed) rather than skip it; rows go `stale` 48h after `created_at`. `unknown` sends
   count toward the weekly/daily caps. Disabling a rule skips its unsent rows (`rule_disabled`).
   Admin read endpoints: `GET /api/tenant/automation/deliveries` (delivery log, keyset
   pagination) and `POST /api/tenant/automation/rules/{key}/preview` (dry run, writes nothing).
   Both expose tenant-wide records and recipients, so they need `automation:read` at scope `all`.
   Deferred: owner in-app notes, stop-reminders link, `unknown` reconciliation, cadence edit API (P2).
6. **Expiry reminders (`quote_expiry`, `estimate_expiry`)** are seeded **enabled** and use a
   `-3d` cadence (3 days before expiry). They send owner-only **internal** digests through the
   drain's internal-recipient path, which honors only the tenant kill switch and ignores the
   external caps and suppression. Eligible documents are `SENT`, not converted, with an active
   user as owner. Each document links to its app page (`/sales/<resource>/<uuid>`), not the
   customer's public PDF link.
7. **Stuck approvals (`approval_stuck`, job `approval_reminders`, `automation/approval_*.go`)** is seeded **enabled**
   with a `+2/+4/+6`-day cadence after the record entered its approval gate (max 3 reminders).
   Covers `approvalchain` registry modules that have a reminder label (`ModuleConfig.ReminderLabel()`: `DisplayName`, or `ReminderName` for `quote`, `estimate` and `sales_order`, which stay notification-dark) and only
   gates whose `Reject != RejectInPlace`. Each unsigned live approver gets an **internal**
   digest, one per approver per day across all modules; when no unsigned live approver remains
   it falls back to the record owner plus active super admins. The clock restarts when the
   record re-enters the gate (new history row, new anchor). The internal path honours only the
   kill switch (plus the 08:00–18:00 send window), and the email links in-app (login required),
   not a public link. The preview endpoint does not support this rule.

8. **Install reminders (`install_tomorrow`, job `install_reminders`, `automation/install_*.go`)** go to the **customer**, not the crew. Seeded **enabled** (`enabled_at` stamped), audience `external`, `-1d` cadence relative to `install_appointment.local_start_date`. One delivery per visit, addressed to the sales order's customer (`customer_contact_email`); a customer with several visits the same day gets one email. External rows go through the drain's guards (kill switch, suppressions, weekly/daily caps) on top of the 08:00-18:00 window. A customer who has a portal login (`PortalLookup`, `automation/portal.go`) also gets an in-app copy that opens the sales order; without one it is email only. Candidates are `scheduled` install visits on live, non-`CANC` jobs dated today..today+2 (a missed stage is a catch-up send worded "today"). Skipped at plan time: `no_email`, `do_not_contact`, `customer_deleted`. The renderer re-checks live and drops `cancelled`, `completed`, `voided`, `anchor_changed`, `customer_deleted`, `do_not_contact`, `no_email`, `recipient_changed`. The email never exposes crew or internal ids. The preview endpoint does not support this rule.
9. **Vendor bill due reminders (`vendor_bill_due`, job `vendor_bill_reminders`, `automation/vendorbill_*.go`)** are seeded **enabled** (`enabled_at` stamped) with a `-3/0`-day cadence relative to `vendor_bill_due_date`. Recipients (`vendorBillRecipients`): the bill's owner when they are an active user with an email, otherwise every live approver of vendor bills (`approvalchain.LiveApproverJoin`); a bill with neither is recorded as skipped (`no_email`). One **internal** delivery per bill x recipient (kill switch + 08:00-18:00 window only), email plus in-app, the in-app copy opens the bill. Candidates are `APPV`/`PART`/`ODUE` bills with a live balance due in [today-2, today+3]; `PINI` is excluded. The renderer re-checks live and drops `voided`, `paid`, `payment_initiated`, `not_payable`, `anchor_changed`, and per recipient `recipient_changed`. The preview endpoint does not support this rule.
10. **Daily digest (`daily_digest`, job `daily_digest`, `automation/digest_*.go`)** is seeded **enabled** (`enabled_at` stamped) but sends nothing until a user opts in: preferences live in `automation_digest_prefs` (no row = off; `send_hour` 8..17 tenant-local, flags `include_installs` / `include_vendor_bills` / `include_approvals`, `skip_empty`), read/written by the caller only via `GET`/`PUT /api/tenant/automation/digest/me` (self-service: login + tenant, no id in the request) and edited in Account Settings > Notifications. No cadence. One **internal** delivery per opted-in user per tenant-local day, email plus one in-app notification. Sections: installations today..+3 days the user is on the crew of or owns the job for; vendor bills due within 3 days or overdue that the user is responsible for (same owner-else-approvers rule as item 9); pending approvals for `quote`/`estimate`/`sales_order` only (`approvalinbox.CountWith` with a check that denies every other module). Each section also needs the user's read permission on what it reports. The renderer re-reads prefs and content live and drops `digest_off`, `recipient_changed`, `empty`. The preview endpoint does not support this rule.
### QuickBooks (`quickbooks/` + `POST /api/webhooks/quickbooks`)
Two-way sync with one QuickBooks Online company per tenant. `Service.AutoSync` runs the
entities in dependency order — **customers → items → invoices → payments → credit memos →
refunds** — because a record only syncs once the records it points at are linked. Never add a
path that syncs one entity out of that order; `pullTarget` is the one exception and it pulls
only (no push, no cursor move).
1. **The webhook is the only push from Intuit, and it is public.** Intuit cannot carry a JWT,
   so `controllers.QuickBooksWebhookOps.Receive` is registered outside `RequireAuth` and the
   base64 HMAC-SHA256 over the **raw body** (`QBO_WEBHOOK_VERIFIER_TOKEN`) is its only gate.
   Verify before parsing, and never re-marshal the body first — that breaks the signature.
   Nothing else is signed, so there is no replay window to check.
2. **Realm → tenant lives in the control plane** (`qbo_realm_tenant`, `tenancy/qbo_realms.go`).
   Intuit posts every company's events to one app-level URL naming only the `realmId`, while
   `qbo_connection` is per tenant database. `QuickBooksOps` writes the index on connect and
   clears it on disconnect; a webhook for an unknown realm rebuilds it from the tenant
   databases **at most once per `rebuildCooldown`**, which also covers pre-index connections.
3. **Record first, pull second** (`qbo_webhook_event`). Intuit wants a prompt 200 and this
   machine scales to zero, so events are queued, acknowledged, then drained in the same
   request; the daily tick drains whatever is left (`QuickBooksSync.Run` drains before it
   syncs). The partial unique index collapses repeat events for one record onto one pending
   row. A drain that meets `ErrSyncInProgress` leaves everything pending — that run covers it.
4. **Status codes drive Intuit's retries.** Anything we cannot act on (a realm nobody owns, an
   entity we do not sync, an unreadable body) is acknowledged with 200; only a failure a retry
   could fix answers 5xx. A failed *pull* never changes the answer — the queue already has it.
5. **A targeted pull must not move the pull cursor.** The webhook said nothing about the rest
   of the window, so the next full sync must still cover it. Re-pulling is free (content hash).
6. **The UI has one Sync now, not one per entity** (`useQuickBooksSync`). Per-entity buttons
   produce "…is not in StoneSuite yet (sync invoices first)" skips by running out of order.

### HubSpot (`hubspot/` + `POST /api/webhooks/hubspot`)
One HubSpot account per tenant. A lead, the prospect and the customer converted from it are separate
rows that share **one** HubSpot contact; only the newest stage syncs.
1. **StoneSuite owns stages and statuses.** HubSpot can only change contact details (`pullProps`),
   never stage, status or approval, and new HubSpot contacts are not imported.
2. **Every sync pulls before it pushes** (`pullFirst`; `pullLinked` for a single record), so a push does not overwrite a newer
   HubSpot edit. Changed contacts reach `hs_webhook_event` from the webhook or from `queueModified`,
   which asks HubSpot directly, so localhost works without a webhook (Sync now).
3. **Last edit wins, per field** (`pullInput.incoming`), using HubSpot's own change time for each
   property. Changes up to `last_synced_at` are not news; that is what stops our own pushes echoing back.
4. **Customers obey `syncrule.MayChange`**; leads and prospects have no rule.
5. **HubSpot signs the URL too.** `API_BASE_URL` must be the address in the app's `targetUrl`, or the
   proxy must keep the Host header. Setup: copy `integrations/hubspot/webhooks.example.json` to
   `src/app/webhooks/webhooks-hsmeta.json`, set `targetUrl`, then `hs project upload`.

### Record Filter Engine (`query/`)
The `query` package is the **single, store-agnostic** way to do server-side filtering, sorting, and keyset pagination on records. Both record-list designs (v1 JSONB `workflow.ListRecordsFiltered`, v2 relational `relationalStore.SearchRecords`) route through it. Do not hand-roll record filtering elsewhere.
1. **Filter ⨯ scope is ANDed, never OR.** The RBAC scope clause and the user filter compose with `AND` — a filter can only narrow the caller's permitted set, never widen it. Keep `workflow/filter_test.go` green.
2. **Field keys are a whitelist via `query.FieldResolver`.** An unresolved key is `400` (`*query.InvalidFilterError`), never raw SQL.
3. **All values are parameterized** (`$n`). Never interpolate client values.
4. **Pagination is keyset (opaque base64 cursor), not offset.** Page size caps at `MaxLimit` (100), default 25.
5. **Sortable fields are restricted** to stable non-null columns (`created_at`, `updated_at`, `record_number`).
6. **Map errors correctly.** `*query.InvalidFilterError` → 400, never a 500.
7. **`query` imports nothing app-specific** — keep it dependency-free.

### AI / RAG (`ai/`)
1. **`ai/` is provider-agnostic and dependency-free of app packages** (Embedder + LLMClient interfaces, RAG orchestrator, record rendering) — same discipline as `query/`. Keep app types out of it.
2. **LLM + embeddings are self-hosted via Ollama** (`ollama/` is its own Fly app), not a hosted API — chosen for data-residency/security. Don't swap in a hosted embeddings/LLM API without that trade-off being decided explicitly.
3. **Help corpus is embedded** (`docs/embed.go`, an explicit end-user-only manifest) and ingested with `go run ./cmd/rag-ingest-help`; reindex via `POST /api/platform/ai/reindex-help`.
4. **Tenant RAG Q&A is `POST /api/tenant/ai/ask`** (auth + TenantResolver); `/api/embeddings` + `/api/chat` proxy the model.
5. **Every business module is answerable through `globalsearch/`'s AI hooks.** A module is *AI-dead* until it has an `addAI(...)` entry (`globalsearch/ai_<domain>.go`: `Load` summarizer, `ListLive`, `Count`, `OwnScoped`, `Label`/`Nouns`) — the `new-module` skill covers it. Grants (`controllers/ai_scope.go`), retrieval scope, counts and record-number lookups are all generated from that registry; the queue carries `rag_index_queue.record_type`; writes re-index through the `workflow.LogAuditFull` observer (a module whose controller never audits is only caught by the 10-minute reconcile). A document's `Core` keys follow the shared convention (`number`, `status`, `customer`/`vendor`, `date`, `due_date`, `grand_total`, `balance`, `memo`, `po_number`, `line_items`) because the fast path reads them by name. Never widen a grant: a module's type is in `Grants` only when `authz.Check(read)` allowed it, and modules without an owner column (`OwnScoped=false`) are treated as `all`.
6. **Help corpus is end-user docs only** (`docs/embed.go` explicit list). A user-visible feature change must update the matching help doc; the corpus re-ingests itself on the next boot when doc content changes (`cp_help_corpus_state`). `TestHelpCorpusIsUserFacing` guards against engineering content.

### Custom Fields & JSONB (Data Integrity)
1. **custom_fields JSONB must validate against `workflow_field_definitions` before save** (type, required, enum, regex).
2. **Max 15 custom fields per workflow** — enforce in validator before INSERT/UPDATE.
3. **Never manually craft JSONB.** Use helpers to build `map[string]any`, validate, then marshal.

### Database & Migrations
1. **Control-plane migrations are idempotent.** Use `CREATE TABLE IF NOT EXISTS`, `ON CONFLICT DO NOTHING`.
2. **Append columns with `ALTER TABLE x ADD COLUMN IF NOT EXISTS`** — that is the mechanism `tenant/schema.sql` is built on (see its header) and what `/add-migration` prescribes. **Never edit an existing `CREATE TABLE` body to add a column:** `CREATE TABLE IF NOT EXISTS` is a no-op on every existing tenant, so the column would reach fresh databases only and diverge permanently. Still forbidden: `DROP TABLE`, `DROP COLUMN`, `TRUNCATE`, data-losing `ALTER COLUMN ... TYPE`, renames, and down-migrations.
3. **`ADD CONSTRAINT` is not idempotent** — a bare one errors on the second boot and breaks every tenant. Guard new CHECKs with a `DO $$` / `pg_constraint` existence check.
4. **Changing an existing index means correcting it in place, not dropping and recreating it at EOF.** Recreating at the end leaves the old definition upstream, so the next boot rebuilds the old index before the drop runs — harmless on empty tables, and a boot-blocking failure once real data violates the old key. Correct the canonical statement; use an appended `DROP INDEX IF EXISTS` only to retire the old *name*.
5. **Tenant `schema_version` table tracks all applied versions.**
6. **Never run raw SQL in handlers.** Always use prepared statements (pgx named params).
7. **All queries accept `context.Context` as first parameter.**

### API & HTTP
1. **Routes are prefixed by scope:** `/api/` general, `/api/auth/` auth, `/api/platform/` platform admin, `/api/onboarding/` public, `/api/tenant/` tenant-scoped (auth + TenantResolver required), `/api/internal/` machine-only (HMAC-signed via `middleware.VerifyInternalSignature`, no JWT — currently just the `automation/` tick the `automation-cron` Cloudflare Worker calls once a day at 14:00 UTC, since scale-to-zero rules out in-process tickers; that tick is itself gated by the platform switch at `/api/platform/automation`).
2. **All responses are JSON.** Status codes: 200, 400, 401, 403, 404, 409, 500.
3. **Error responses always include `success: false, message: "..."`.**
4. **Handlers must validate input.**

### Goroutines & Async (Reliability)
1. **Every goroutine must have an explicit exit strategy** (WaitGroup, channel, context cancellation).
2. **Long-running jobs (provisioning, migration fan-out) must be resumable.**
3. **Provisioning jobs are enqueued atomically.** All-or-nothing.
4. **No `defer` without checking error.**

### Observability & Middleware
1. **Structured logging only** (`log/slog`, JSON handler). No new `log.Printf` in request paths.
2. **Every request is correlated** via `middleware.RequestLogger` (request id, one line per response).
3. **Panics never crash the VM** — `middleware.Recover` wraps all routes.
4. **Global chain is `RequestLogger(Recover(corsHandler))`.**
5. **Unauthenticated credential endpoints are per-IP rate-limited.** Use `middleware.ClientIP(r)` for IP keying.
6. **`GET /api/healthz`** liveness, **`GET /api/readyz`** readiness (control-plane DB ping), **`GET /api/metrics`** Prometheus.
7. **Error tracking + log shipping are optional + graceful** (`SENTRY_DSN`, `AXIOM_TOKEN`+`AXIOM_DATASET`). The log shipper must never call `slog` (infinite loop).

### Code Quality
1. **No magic strings or numbers.** Constants for anything > 1.
2. **Errors are wrapped with context.**
3. **All public functions are documented** (single-line comment above declaration).
4. **Types are never `any`.**
5. **Table-driven tests for all pure functions** (`testify/assert`).

## General Rules
- **Commits:** Conventional Commits — `feat:`, `fix:`, `refactor:`, `chore:`, `docs:`. Be specific.
- **Never commit `.env`, `*.key`, `credentials.json`, or secrets.**
- **New features need tests.** Tests must pass locally and in CI before merging to `develop`.
- **Files over 300 lines: split them.**
