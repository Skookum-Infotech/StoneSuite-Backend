# AI Assistant (RAG)

StoneSuite's AI assistant answers questions about a tenant's CRM records (leads,
prospects, customers) and about how to use the app, using retrieval-augmented
generation. Every answer is grounded only in retrieved context and scoped to what
the asking user is allowed to see.

## How it works

1. A record write (create/update/transition/delete/convert on a lead, prospect, or
   customer) enqueues a job on that tenant's `rag_index_queue`.
2. A per-tenant background worker drains the queue every few seconds: it loads the
   record, renders it to text, embeds the text, and upserts the vector into that
   tenant's `rag_chunks` table.
3. A question to `POST /api/tenant/ai/ask` is embedded, then matched against
   `rag_chunks` (RBAC-scoped to the caller's `all`/`own` permission) and
   against `cp_rag_chunks` (unscoped app-help docs, shared across all tenants).
   The LLM is instructed to answer only from that retrieved context. Questions
   over 2000 characters are rejected with `400` before embedding — well under
   the embedder's ~512-token context window, so a long question fails fast
   with a clear message instead of a generic error from Ollama.

## Retrieval: hybrid + a relevance floor

Each of the two sources above (tenant records, app-help) is actually searched
twice and the results fused:

- **Vector arm** — pgvector cosine similarity (`embedding <=> $1`, HNSW index).
  Finds conceptually related content even with no shared words.
- **Lexical arm** — Postgres full-text search (`content_tsv`, a generated
  `tsvector` + GIN index, `simple` config so identifiers like
  `INC-2023-Q4-011` survive tokenization unstemmed). Finds exact terms and
  rare tokens a 768-dim embedding can blur — record numbers, names, codes.

The two ranked lists are merged with **Reciprocal Rank Fusion** (`ai/fuse.go`,
`rrfK = 60`): a chunk ranked highly in *both* arms outranks one ranked highly
in only one. The lexical arm degrades gracefully — a full-text query error is
logged and retrieval falls back to vector-only rather than failing the whole
`ask` — while the vector arm staying broken is still fatal, since it's the
primary path.

`buildScopedSearch` and `buildScopedLexicalSearch` (`ai/store.go`) share one
`scopeClause` helper, so the RBAC scope is guaranteed identical on both arms —
see `ai/store_scope_test.go` and the `dbtest`-tagged ownership tests in
`ai/store_test.go`.

Because top-k similarity search alone always returns k chunks regardless of
true relevance, a **relevance floor** (`ai/orchestrator.go`,
`relevanceFloorDistance`) drops an arm's results entirely if none of them
clear the bar — any lexical hit (a literal term match needs no distance
floor) or any vector hit at or under the floor — rather than grounding a
small, weak model in noise it might hallucinate over. Applied per-source, so
a genuinely relevant help match still grounds the answer even when nothing
relevant was found in the tenant's own records, and vice versa.

## Analytical questions: a separate, exact fast-path for pure counts

RAG (retrieval over individual record chunks) fundamentally cannot answer
"how many customers do we have" — there's no single chunk containing a count.
Rather than let those questions reach the LLM and get an honest but
unsatisfying refusal, `POST /api/tenant/ai/ask` classifies the question first
(`controllers/ai_analytical.go`, `classifyCountQuestion`): a narrow
regex/keyword match for "how many" / "count of" / "number of" / "total"
combined with a CRM type word (lead/prospect/customer, or "record(s)"/"crm"
for all three). A match short-circuits straight to `crmstore.Store`'s new
`CountRecords` method — the same RBAC scope (`all`/`own`) and caller
identity the RAG path would have used, just a `SELECT COUNT(*)` instead of
retrieval — and returns a deterministic sentence with **zero LLM calls**: no
generation latency, no hallucination risk, no cost.

**Deliberately narrow scope**: this path answers *unfiltered totals only*. A
question with any date/status/outcome language ("last week", "won", "closed",
"since", etc. — see `filterHintWords`) is rejected by the classifier and falls
through to the normal RAG path, which honestly says "I don't have that
information" — rather than this path silently returning an unfiltered total
mislabeled as the answer to a filtered question. Answering "which customers
won in the last week" correctly would need a reliable status-change timestamp
the schema doesn't have today (the customer table's `customer_approved_at` is
Closed-Won-approval-only, not a general "when did this change status" column)
— a real schema/product decision, not something to guess at silently.

**Golden-question regression set**: `controllers/ai_golden_test.go` runs ~30
realistic CRM questions through this same classifier and asserts the routing
decision (analytical count vs. fall-through to RAG) on every `go test ./...`
— a wrong routing decision here is either a silently-wrong "confidently
exact" number or an unnecessary refusal, so it's covered as a CI regression
gate. It deliberately only covers the classifier, which is pure and needs no
DB/Ollama; grading live RAG answer quality (retrieval recall, citation
correctness, refusal rate) needs a seeded tenant and a running model, which
CI doesn't have today — `ai_refusals_total` / `ai_asks_total` (below) is the
production substitute for that signal.

## Filtered counts: one LLM call resolves what the fast-path refuses

The fast-path above answers *unfiltered* counts only — a question naming a
date/status/outcome concept falls through to full RAG, which honestly refuses
rather than silently mislabeling an unfiltered total as the filtered answer.
`hasFilterHintCountIntent` + `resolveRoutedFilteredCount`
(`controllers/ai_analytical.go`) close part of that gap: when a question hits
exactly that refusal case, one schema-constrained LLM call
(`route.Extract`, from `github.com/Skookum-Infotech/go-rag/route`) classifies
it and — if the model returns `intent=count` with filters entirely inside a
small, fixed field whitelist (`status`, `created_at`, `updated_at`,
`record_number`) and a comparison-only operator set — resolves it to a real
`crmstore.Store.CountRecordsFiltered` call instead of falling through.

**The model chooses WHAT to filter on, never WHOSE data.** Scope and caller
identity are already resolved from request context before routing runs and
are never influenced by anything the model returns. Fields shaped like
identity (`owner_user_id`, `team_id`, `id`) are excluded from the whitelist as
defense in depth, even though the ANDed scope clause would already prevent
them from widening a result — the model simply isn't offered that vocabulary.
Any failure mode — routing unsupported, malformed/adversarial model output, an
unknown workflow key, a filter naming a field or operator outside the
whitelist, or the count query itself erroring — falls back to plain RAG
rather than erroring the request. See `route`'s package doc in go-rag for the
full contract.

This makes the dispatch a three-way choice per ask: unfiltered count (regex
only, zero LLM calls) → filtered count (one LLM call, no synthesis) → full RAG
(embed + retrieve + synthesize). `ai_query_route_total{route}` (below) is the
mix, and the metric the architecture plan calls out as deciding whether
further retrieval-quality or hardware investment is worth it.

## Conversation history: multi-turn context

`POST /api/tenant/ai/ask` accepts an optional `conversation_id`. When set,
`ConversationStore` (`ai/conversations.go`) loads that conversation's most
recent messages (bounded — `historyLimit`, currently 20 — so a long-lived
thread's prompt doesn't grow without bound) and threads them into the LLM
call ahead of the current turn (`rag.AskRequest.History`), for both the RAG
path and the routed-filtered-count path (`route.Extract` also takes history,
so a follow-up like "what about last month?" can resolve against the earlier
turn). After answering, both the question and the answer are appended to the
conversation and its title is set from the first question if not already set.

**Conversations are managed via `/api/tenant/ai/conversations/*`**
(`controllers/ai_conversations.go`): `POST` starts a new, empty, untitled one;
`GET` lists the caller's own, most recently active first; `GET .../{id}`
returns one conversation plus its full transcript; `DELETE .../{id}` removes
it (cascades to its messages). Every single-conversation operation enforces
strict owner-only access — `Conversation.OwnerUserID` (the same internal
user id `owner_user_id` columns use elsewhere, resolved via
`workflow.UserIDByIdentity`) must equal the caller's, or the response is
**404, never 403** — the same IDOR-safe convention as `recordInScope`
elsewhere in this codebase. **This is ownership, not RBAC scope**: a
conversation is personal chat history, visible only to the user who started
it, regardless of what "all"/"own" CRM scope they hold.

**Only plain question/answer text is stored — never citations or retrieved
chunks.** Retrieval always re-runs fresh for the current turn under the
caller's CURRENT scope, so replaying history can never surface data a
since-revoked permission would now deny. The one residual gap the
architecture plan flags and this doesn't solve: a stored *answer*'s own text
could still quote something the caller can no longer read directly — an
explicit retention/redaction policy is future work, not something this
schema enforces today. History is also untrusted input reaching the
prompt exactly like retrieved record content already does — the injection-
scanning `guard/` package the plan calls for is a later phase, not built yet.

## Observability

`GET /api/metrics` (Prometheus) exposes AI-specific series alongside the
generic HTTP ones, all defined in `metrics/ai.go`:

- `ai_embed_duration_seconds`, `ai_llm_duration_seconds` — per-stage latency
  histograms for one `/ai/ask` (embed step, chat-completion step).
- `ai_llm_timeouts_total` — chat completions that failed specifically because
  the LLM client's own deadline elapsed (`ai/ollama_llm.go`'s 60s timeout),
  distinct from any other failure.
- `ai_asks_total` / `ai_refusals_total` — **refusal rate** (`ai_refusals_total
  / ai_asks_total`) is the primary answer-quality signal: the share of asks
  where the model said "I don't have that information" instead of answering.
  Watch this around any deploy touching retrieval, the chat model, or
  grounding content. Counts only asks that reach a chat completion — the
  analytical count fast-path (below) is exact and never refuses, so it's
  intentionally excluded.
- `ai_query_route_total{route}` — one ask's dispatch route: `count_direct`
  (zero-LLM deterministic count), `count_routed` (one LLM call resolves a
  filtered count), or `rag` (full retrieval + synthesis). The query-mix signal
  that decides whether investing further in retrieval quality or hardware is
  worth it.
- `rag_index_queue_pending` / `rag_index_queue_oldest_pending_age_seconds`
  (labeled by tenant) — published every drain tick (`ai/index.Queue.Stats`,
  `main.go`'s `runTenantIndexWorker`); a growing backlog or aging oldest-job
  means indexing is falling behind that tenant's write volume.

`ai.Orchestrator.WithMetrics` wires these in (default: a no-op sink, so
building an `Orchestrator` without it — as every existing test does — records
nothing and behaves exactly as before this existed).

## Security model

- **Tenant isolation**: `rag_chunks` lives in each tenant's own database. Retrieval
  can never see another tenant's vectors — there is no shared record vector store.
- **RBAC scope**: the caller's most restrictive granted scope across the CRM
  resources (lead/prospect/customer) is ANDed onto both the vector and lexical
  search (same `scopeClause`, see above). An unrecognized or ungranted scope
  returns zero results (fail closed), never a wider result set.
- **App-help** (`cp_rag_chunks`) has no scope clause — it's identical, non-private
  content for every tenant.

## Template router

With `AI_ROUTER_ENABLED=true` the assistant makes one schema-constrained chat call that maps a
question to a template (`lookup_record`, `count_records`, `list_records`, `sum_amount`, `help`,
`unsupported`, plus recognised-but-not-yet-handled templates) and its slots. Go validates the
slots, resolves customer and vendor names under the caller's own read scope, runs the module's
own filtered search and writes the answer itself, so a routed answer costs one model call and no
generation step.

- Runs after the zero-LLM fast paths and before the filtered-count router. Anything it cannot
  handle (bad model output, a template or record type it does not cover, a filter the module
  cannot express, any error) falls through to the existing path unchanged.
- The model sees only the caller's own words: the current question plus up to two previous user
  turns. Never assistant text, retrieved records or record fields.
- A name that matches no customer or vendor, or several, gets a clarifying question rather than a
  guess. A record number that cannot be found says so, identically for missing and out-of-scope
  records.
- Counts, lists and totals cover invoices, quotes, sales orders and purchase orders, and read at
  most 500 rows; past that the answer says "more than 500".
- Recommended model: `AI_ROUTER_MODEL=gemma4`, leaving `AI_CHAT_MODEL` on `llama3.2:3b` for everything
  else. Set it on the Ollama app too, so the box pulls it. On an 8-CPU/16 GB Fly machine gemma4 routes
  in 4-10 s once warm, but the first call after a restart takes 35-41 s, past the router's 20 s limit.
  `POST /api/tenant/ai/warm` (sent when the help menu opens) loads the router's model and prompt ahead
  of that first question.
  A question sent during that warm-up waits for it (up to 75 seconds), and one sent while Ollama is
  stopped starts it first.
- "Open" means: a quote that has been sent, an invoice that still owes money, a committed sales order,
  or a purchase order that has been sent or partly received.
- Logs one `ai_router` line per attempt (template, outcome, reason, duration; never slot values).
  Usage is metered under the `router` source.

### Suggested actions

With the router on, three questions create suggestions for you to review instead of answering from
records. Each suggestion appears under the answer with **Confirm** and **Cancel** buttons.
Nothing is created until you confirm, and no emails are sent. Suggestions expire after 15 minutes.

- **Quotes with no response** (default 7 days, or "for N days"): one follow-up task per sent quote
  that has had no response, on the quote's customer, stalest first.
- **Customers with overdue invoices and open quotes** (optionally one customer): one follow-up task
  per customer, listing the overdue invoices and open quotes. The days setting is not applied yet.
- **Low stock** (optionally one vendor): one draft purchase order per vendor for items below their
  reorder point, priced from the item's last purchase order. Items with no purchase history are
  listed but not proposed. Needs Replenishment access.

Limits: at most 10 suggestions per question ("showing the first 10 of N") and 30 per user per 24
hours. You need permission to create tasks or purchase orders; confirming re-checks your access.
All wording in a suggestion is built from your records, never written by the model.

## Environment variables

| Variable | Required | Default | Notes |
|----------|----------|---------|-------|
| `AI_EMBED_MODEL` | No | `snowflake-arctic-embed:m` | Must stay in sync with `AI_EMBED_DIM`. Changing this requires re-embedding every existing chunk — different models are different vector spaces even at the same dimension. |
| `AI_EMBED_DIM` | No | `768` | Must match the `vector(N)` columns in schema.sql. |
| `OLLAMA_BASE_URL` | Yes | `http://localhost:11434` | Points at the self-hosted box serving both embeddings and chat — `http://stonesuite-ollama.internal:11434` in prod (see below). |
| `AI_CHAT_MODEL` | No | `llama3.2:3b` | An Ollama model tag — must already be pulled on the box (see `ollama/entrypoint.sh`). |
| `AI_KEEP_ALIVE` | No | *(Ollama default, 5m)* | How long the chat model stays loaded after a request, e.g. `30m`. |
| `AI_THINK` | No | *(unset: flag not sent)* | Ollama's `think` flag for chat requests. Set `false` for thinking models (qwen3, gemma4); otherwise their hidden reasoning uses up the token cap and answers come back empty or cut off. Leave unset for llama3.2. |
| `AI_ROUTER_ENABLED` | No | `false` | Turns on the template router (see below). Ships dark. Only takes effect when the chat client supports structured output. |
| `AI_ROUTER_MODEL` | No | *(unset: uses `AI_CHAT_MODEL`)* | Separate Ollama model for the template router, always called with thinking off. |
| `AI_CONVERSATION_RETENTION_DAYS` | No | `90` | Assistant conversations idle longer than this are deleted. `0` keeps them forever. |
| `FLY_OLLAMA_API_TOKEN` | Prod only | — | Deploy-scoped token for the Ollama app (see lifecycle section below). Unset = lifecycle control skipped entirely. |
| `FLY_OLLAMA_APP_NAME` | No | `stonesuite-ollama` | Which Fly app the backend starts/stops. |

## The Ollama box (embeddings + chat)

Both embeddings and chat completions are fully self-hosted (data residency
from day one, per ADR-001; no third-party LLM account, API key, or quota at
all) — nothing is sent to a third-party AI API. `ai.OllamaLLMClient`
(`ai/ollama_llm.go`) talks to Ollama's `/api/chat` endpoint; `ai.OllamaEmbedder`
talks to `/api/embeddings`. Both hit the same box.

In production this runs as a second Fly app, `stonesuite-ollama` (see `ollama/`:
`Dockerfile` + `fly.toml`), reachable only over Fly's private network at
`http://stonesuite-ollama.internal:11434` (direct 6PN, not flycast — see below)
— **it has no public IP and is never internet-reachable.**

### Networking: `.internal`, not flycast

Fly's private-proxy address (`stonesuite-ollama.flycast`) was tried first, since
it's the mechanism that supports autostart on private traffic. Verified broken
live: Ollama's own logs never saw the backend's requests at all — every call
reset before reaching the app, even with the Machine confirmed healthy and
running. Direct 6PN addressing (`.internal`) bypasses Fly's proxy layer
entirely and was confirmed working (curl from a backend Machine returns
correctly). The trade-off: `.internal` has no autostart of its own — which is
fine, since lifecycle is handled explicitly (next section).

### Lifecycle: on demand, stops when idle

The box runs only while someone uses the assistant:

- **Start:** the backend starts it through Fly's Machines API (`services.OllamaWaker`) on the
  first question, document extraction or DOCX/PDF import that needs it, or when the help menu
  opens (`POST /api/tenant/ai/warm`). Booting a backend does not start it.
- **Stop:** `ollama/entrypoint.sh` stops the Machine after `IDLE_STOP_SECONDS` (300) without a
  question. Background indexing does not count as use. A backend's graceful shutdown also stops it
  when no other backend holds a lease.

Record indexing waits while the box is off and catches up the next time it runs, so a record saved
in between may be missing from the first answer.

#### Known limitation: multi-Machine coordination

`stonesuite-backend` can scale to more than
one Machine under load; each independently calls start/stop with no
coordination, so one Machine going idle and calling stop while a sibling
Machine is still actively serving traffic would kill Ollama out from under it.
Acceptable at current traffic (concurrent multi-Machine periods are rare), but
worth revisiting (e.g. a shared "how many backend instances are up" counter)
if multi-Machine concurrency becomes routine.

The pulled models persist across restarts on a mounted volume (`ollama_data`).

For local dev, provision a small box (or run Ollama directly on your machine):

```bash
ollama pull snowflake-arctic-embed:m
ollama pull llama3.2:3b
```

Record indexing can tolerate a cold start (it's async, off the request path —
see the worker below), but note `POST /api/tenant/ai/ask` embeds the caller's
question **and** generates the chat completion **synchronously**, so a cold or
overloaded Ollama machine adds latency to that one request.

### Chat model sizing

`llama3.2:3b` (bumped from `:1b` after live use showed the 1b model
over-refusing — see "Retrieval: hybrid + a relevance floor" above) was chosen
to fit this box's RAM alongside the embedder — but it's genuinely CPU-bound
work, not just a memory concern. A synchronous chat
request has a hard ceiling: `main.go`'s `http.Server.WriteTimeout` forcibly
closes the connection once it elapses, even if the handler is about to
finish with a correct answer — this was long misattributed to "Fly's proxy
dropping slow requests" (see git history), but reproduced live with
`WriteTimeout` at 15s: the backend logged a real 200 while the client saw a
bare connection-closed error. Now set to 90s (comfortably above
`OllamaLLMClient`'s own 60s timeout, so that one fires first and the caller
gets a clean JSON error instead of a dropped connection). Two levers keep a
request comfortably under that ceiling in practice:

- **Context size**: `groundingContent` (`ai/store.go`) caps how much of each
  retrieved chunk reaches the model. Keep this conservative for a CPU-bound
  local model — a long prompt means long prefill time before the model even
  starts generating.
- **`num_predict`** (`ai/ollama_llm.go`): caps how many tokens the model is
  allowed to generate, bounding worst-case generation time regardless of the
  question.

If responses are still too slow after tuning both, the fix is more CPU on
`ollama/fly.toml`'s `[[vm]]` (a modest, fixed Fly infra cost — not a
per-request API bill), not a smaller model or more retries. Even at `:3b`,
this is still noticeably weaker than a larger hosted model — expect it to
occasionally cite less reliably or need a nudge.
`ollama/fly.toml` already runs a dedicated (`performance`) CPU core rather
than a shared one for exactly this reason — CPU-bound inference suffers
badly from shared-vCPU noisy-neighbor throttling.

`OLLAMA_MAX_LOADED_MODELS=2` (`ollama/fly.toml`) keeps both the embed and chat
models resident at once, since every `/ai/ask` call uses both back to back —
without it, Ollama's default eviction would swap one model out to load the
other on nearly every request.

## Known limitations that need frontend changes

Two cold-start/reliability items from the architecture review are blocked on
the separate [StoneSuite frontend repo](https://github.com/Skookum-Infotech/StoneSuite)
and cannot be finished from this backend alone:

- **Streaming responses.** `POST /api/tenant/ai/ask` answers in one shot —
  the client waits out the full embed + retrieval + chat-completion latency
  (worst case, tens of seconds on a cold/CPU-bound Ollama box) before seeing
  anything. Switching Ollama's `/api/chat` call to `stream:true` and relaying
  tokens over SSE/chunked HTTP as they're generated would get a first token
  back in ~1-2s and keep the connection visibly alive, which is a much more
  robust fix for the "Network Error" cold-start UX than raising timeouts
  further. This needs a backend streaming endpoint *and* a frontend consumer
  for it — half the work (frontend) is out of this repo's scope.
- **Frontend request timeout.** The backend's `http.Server.WriteTimeout` is
  90s (see "Chat model sizing" above) specifically so a slow-but-legitimate
  chat completion finishes with a clean JSON response instead of a dropped
  connection. If the frontend's own HTTP client (fetch/axios) times out the
  `/ai/ask` request before 90s, the user sees an error for a request the
  backend actually completed successfully — the frontend's timeout for this
  one endpoint needs to be ≥ 90s. This is a frontend-repo config change; it
  cannot be fixed here.

## Re-ingesting app-help docs

Run after editing any file this doc set covers:

```bash
go run ./cmd/rag-ingest-help
```

Reads every `docs/*.md`, chunks by heading, embeds each section, and replaces
that file's chunks in `cp_rag_chunks`. Idempotent — safe to re-run.

## Forcing a full reindex

After changing what a record renders as, an admin can force every CRM record to
re-embed:

```bash
curl -X POST https://<host>/api/tenant/ai/reindex \
  -H "Authorization: Bearer <admin JWT>"
```

Requires `workflow_config:configure` (the same permission that gates other
workspace-admin actions). Enqueues every lead/prospect/customer record; the
background worker drains it at its normal pace.

**After an `AI_EMBED_MODEL` change**, run this for every tenant *and* re-run
`go run ./cmd/rag-ingest-help` (above) for `cp_rag_chunks` — the reindex endpoint
only covers tenant CRM records, not app-help docs. Different embedding models
produce incompatible vector spaces even at the same dimension, so every stored
chunk (both tables) must be re-embedded with the new model; `Upsert` overwrites
in place keyed by `source_id`, so no manual `TRUNCATE` is needed as long as every
chunk gets revisited.
