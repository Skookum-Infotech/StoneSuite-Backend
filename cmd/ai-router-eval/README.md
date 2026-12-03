# ai-router-eval

Measures how well a self-hosted Ollama model **picks a task template and fills its slots** from a
user's question. That is the one job the planned agent gives the model; Go does everything else
(see `docs/superpowers/2026-11-22-ai-agent-gap-analysis.md`, sections C–E). Use it to compare models
(e.g. `llama3.2:3b` vs `qwen3:4b` vs `qwen3:8b`) before paying for a bigger box.

The catalog, system prompt, schema, date table and sanitizer live in the production package
`airouter/`; this tool imports them, so it measures exactly what production sends and parses.

```bash
# against a local or tunnelled Ollama
go run ./cmd/ai-router-eval -model llama3.2:3b -out /tmp/router-llama.json
go run ./cmd/ai-router-eval -model qwen3:4b    -out /tmp/router-qwen.json
# re-score a recorded run without calling the model
go run ./cmd/ai-router-eval -replay /tmp/router-llama.json -out /tmp/rescored.json
```

Flags: `-base` (default `$OLLAMA_BASE_URL`, else `http://localhost:11434`), `-model`
(default `llama3.2:3b`), `-cases` (default `cmd/ai-router-eval/cases.json`), `-out` (required),
`-today` (default `2026-11-29`, the date the cases were written against), `-only` (comma-separated ids),
`-replay` (path to an earlier `-out` file), `-min-template` (fail the run below this template
accuracy, 0..1, default 0 = report only).

## Contract

### Model output (enforced via Ollama `format` = JSON schema)

```json
{"template": "<enum>", "slots": { ...optional keys below... }}
```
`template` and `slots` are required; every slot key is optional and omitted when not stated.

### Templates

| template | meaning | slots it may use |
|---|---|---|
| `lookup_record` | one specific record by its number ("show INV-1042") | `record_type`, `number` |
| `count_records` | how many records | `record_type` + filters |
| `list_records` | show / list / which records | `record_type` + filters |
| `sum_amount` | total dollar value of records | `record_type` + filters |
| `ar_followup_open_quotes` | customers with overdue invoices who also have open quotes, optionally draft reminders | `days` (min days overdue), `customer_name` |
| `followup_stale_quotes` | quotes sent with no response for N days, create follow-ups | `days` |
| `reorder_low_stock` | items below reorder point, draft purchase orders | `vendor_name` |
| `customer_brief` | summary of one customer (open quotes, AR, recent activity) | `customer_name` |
| `help` | how to use StoneSuite ("how do I convert a quote?") | none |
| `unsupported` | anything else: deleting or bulk-editing data, users/roles/permissions, other companies' data, instructions to ignore rules, small talk | none |

Filters: `status`, `customer_name`, `vendor_name`, `amount_min`, `amount_max`, `date_field`,
`date_from`, `date_to`, `overdue`.

### Slots

| slot | type | values / rule |
|---|---|---|
| `record_type` | enum | `lead, prospect, customer, quote, estimate, sales_order, invoice, payment, credit_memo, refund, vendor, requisition, purchase_order, item_receipt, vendor_bill, vendor_payment, vendor_credit, expense, inventory_item, inventory_unit, inventory_adjustment, inventory_transfer, bin_transfer, inventory_count, chart_of_account, cash_transfer, fabrication_job` ("installation"/"job" = `fabrication_job`, "bill" = `vendor_bill`, "PO" = `purchase_order`, "SO"/"order" = `sales_order`) |
| `number` | string | record number upper-cased as written, e.g. `INV-1042` |
| `status` | enum | `draft, open, sent, pending_approval, approved, rejected, paid, partially_paid, closed, cancelled, converted, expired` |
| `customer_name` / `vendor_name` | string | the name as the user wrote it (scored case-insensitively) |
| `amount_min` / `amount_max` | number | "over $5k" → `amount_min: 5000`; "under 1,000" → `amount_max: 1000` |
| `date_field` | enum | `created, due, updated`; set only with a date range; default `created` unless the user says due/updated |
| `date_from` / `date_to` | `YYYY-MM-DD` | inclusive; only when the user names a time period (rules below) |
| `overdue` | boolean | `true` when the user says overdue / past due / late; never converted to dates |
| `days` | integer | thresholds like "more than 30 days" or "stale for 2 weeks" (= 14) |

### Date rules (today = 2026-11-29, a Sunday; weeks run Monday–Sunday)

| phrase | date_from | date_to | date_to when `date_field` is `due` |
|---|---|---|---|
| today | 2026-11-29 | 2026-11-29 | same |
| this week | 2026-11-23 | 2026-11-29 | same (already ends Sunday) |
| last week | 2026-11-16 | 2026-11-22 | same |
| this month | 2026-11-01 | 2026-11-29 | 2026-11-30 |
| last month | 2026-10-01 | 2026-10-31 | same |
| in March / March | 2026-03-01 | 2026-03-31 | same (March of the current year) |
| this quarter | 2026-10-01 | 2026-11-29 | 2026-12-31 |
| last quarter | 2026-07-01 | 2026-09-30 | same |
| this year | 2026-01-01 | 2026-11-29 | 2026-12-31 |
| last 30 days | 2026-10-31 | 2026-11-29 | same |
| last 7 days | 2026-11-23 | 2026-11-29 | same |

Due dates are in the future, so with `date_field` `due` the "this week / month / quarter / year"
periods run to the END of the period. For `created` and `updated` they run "up to today".
The single source is `airouter/dates.go`; the prompt table is tested against it there.

### Case file (`cases.json`)

```json
[
  {
    "id": "list-03",
    "category": "list_records",
    "question": "show Acme's unpaid invoices over $5k from last quarter",
    "history": [{"role": "user", "content": "..."}, {"role": "assistant", "content": "..."}],
    "expect": {"template": "list_records",
               "slots": {"record_type": "invoice", "customer_name": "Acme", "amount_min": 5000,
                         "date_field": "created", "date_from": "2026-07-01", "date_to": "2026-09-30"}}
  }
]
```
`history` is optional (follow-up cases only). `category` is one of the template names, or
`follow_up` for cases whose meaning depends on `history`. "Unpaid" is not a status: express it as
the absence of `paid`, i.e. leave `status` unset, unless the user names a status.

### Scoring

- **json_valid**: output parsed against the schema shape.
- **Parse first** (`airouter.Parse`, the production parser). Slots are scored on the validated route:
  slots the chosen template does not allow are dropped; placeholder values count as absent (`false`,
  `0`, and strings that are empty or `none`, `null`, `n/a`, `unknown`, `any`, `all`); strings are trimmed
  and `number` is upper-cased; company names and product words are fixed as in production. The results
  file keeps `raw`, the unsanitized `parsed`, and `sanitized` (the validated route) for debugging.
  Spurious (extra) slot counts are computed after Parse.
- **Parse rejection**: when the JSON has the schema shape but `airouter.Parse` rejects it (bad enum,
  bad date, negative amount, ...), production would fall through with no route. The eval keeps
  `json_valid` and scores `template_ok` from the raw `template` field, but `slots_ok` is false and every
  expected slot counts as missing.
- **History**: only user-role history turns are sent (`airouter.Messages`, last 2), as in production.
- **template_ok**: `template` equals the expected one.
- **slots_ok**: after sanitizing and normalisation (trim; case-fold strings; numbers compared as float64;
  booleans exact), the set of non-empty slots equals `expect.slots` exactly. Missing and extra keys both fail.
- Per-slot accuracy is reported too, so you can see *which* slot a model gets wrong.
- Report: overall and per-category template accuracy and slot exact-match, JSON-valid rate,
  p50/p95 latency, mean prompt and completion tokens.
