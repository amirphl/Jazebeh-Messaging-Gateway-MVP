# Jazebeh Messaging Gateway — Go MVP

> **Historical 1.0 specification.** For version 1.1 use the [engineering reference](docs/prepaid-gateway.md), [operator runbook](docs/prepaid-operations.md) and [current contract](docs/CONTRACT.md). They supersede the finance exclusions, shared provider routing, status timing, account stubs and single-instance restrictions below.

**Version:** 1.0 MVP · 15 December 2026
**Public contract:** `openapi-mvp.yaml` (OpenAPI 3.1.0 profile of the supplied API)
**Deployment:** one Go application + one PostgreSQL database, one Dockerfile, one Compose file, one host; existing Nginx remains outside Compose and under the owner's control.

This specification supersedes the C++ infrastructure and feature requirements **for the MVP only**. Build a small production-capable service for multiple customers, initially one or two. Lower traffic is expected; the previous 1 million messages/minute target is not an MVP commitment. Retain the public API so the full C++ gateway can eventually replace it.

## 1. Scope and architecture

```text
 Customer A / B / ...
          | HTTPS / X-API-Key
 Existing Nginx (api.jazebeh.ir; owner-managed)
          | HTTP via loopback port
 +--------------------- Docker Compose ----------------------+
 | Go binary (Fiber v3)                                       |
 |   API handlers / authentication / tenant scoping          |
 |   submit workers / delivery polling / inbound polling     |
 |   admin CLI / report queries                               |
 |       | pgxpool                                            |
 | PostgreSQL (persistent volume; also durable work queue)    |
 +-------|----------------------------------------------------+
         | Go application makes outbound HTTPS calls
       Candoo
```

### Include
- Multiple customers, multiple scoped API keys per customer, approved sender assignments, one Candoo provider account configured initially. Tenant identity always derives from authentication.
- Single and batch SMS acceptance, idempotency, async provider submission, bounded parallel workers, configurable Candoo rate limits, retries where safe and ambiguous-submission reconciliation.
- Background status polling, verification, archive status lookup; inbound SMS via API polling; message detail/lookup, senders and reports.
- Basic structured logs, health endpoint, admin CLI, embedded OpenAPI documentation, SQL migrations, persistent data and simple backups. No monitoring infrastructure.
- All records retained; no automatic deletion, partition pruning or archive migration in MVP.

### Exclude
Kafka, Redis, external queues, wallet, pricing, charging, ledger, refunds, payment integration, customer quotas, automatic provider failover, customer webhooks, WebSockets, messenger/file APIs, inbound webhooks, external monitoring/Sentry, distributed tracing, HA, multiple nodes, Kubernetes, blue-green, staging, separate admin web app and ORM abstractions. A simple provider interface permits a future adapter but do not implement a routing engine.

The host is assumed available; still use durable commits, graceful restart and safe retries. No claim of survival of total disk/server loss or exactly-once Candoo delivery. The single process assumption permits in-memory limiters but never an in-memory-only message queue.

## 2. Stack and code structure

| Concern | Selection |
|---|---|
| Go | Go 1.26 or newer tested supported patch; pin exact toolchain and Alpine image digest |
| API | `github.com/gofiber/fiber/v3` |
| PostgreSQL | `github.com/jackc/pgx/v5` and `pgxpool`; SQL, no GORM |
| Provider HTTP | Standard `net/http`, one shared client/transport with keep-alive and deadlines |
| JSON / logs / context | Standard `encoding/json`, `log/slog`, `context` |
| Rate limiting | `golang.org/x/time/rate` for inbound request limiting; shared paced scheduler for Candoo |
| UUID | `github.com/google/uuid` or equivalent small maintained package |
| Contract | `oapi-codegen` release supporting OpenAPI 3.1 and Fiber v3; generated models/server bindings, pinned generator |
| Tests | Go `testing`, `httptest`, real local PostgreSQL integration tests |
| Database image | PostgreSQL 18 Alpine (supported major; pin tested patch/digest) |

Fiber is a reasonable fast server choice, but most throughput will depend on durable database writes, indexes, query shape and provider limits. Prefer native pgx to GORM here: explicit short transactions, bulk inserts, prepared statements and direct SQL for queue claims and reports. Do not mix multiple database libraries or use an ORM just for CRUD. Avoid custom JSON codecs, unsafe code, and additional caches unless a profile proves a benefit. Use generated API types as transport objects; domain/SQL types can remain simple Go structs. No framework-specific types cross the service boundary.

Suggested repository:

```text
main.go             # main, subcommands, lifecycle
config.go           # typed env configuration + validation
http.go             # Fiber setup, middleware, generated handler implementation
admin.go            # local operator CLI
store.go            # pgxpool, transaction/query helpers
messages.go         # acceptance, validation, message queries
candoo.go           # small provider adapter + reused HTTP client
workers.go          # submit, reconcile, status, inbound loops
reports.go          # report queries and cursor handling
migrations/         # embedded numbered SQL scripts
api/                # generated Go bindings, generator config
openapi-mvp.yaml    # canonical MVP contract, embedded
Dockerfile
compose.yaml
.env.example
README.md
*_test.go
```

Keep one main package apart from generated API code. One binary handles `serve`, `migrate` and `admin`; no separate worker containers. Keep API and worker concurrency independently configurable inside the process. Use explicit `context.Context` for SQL and provider I/O; create deadlines derived from the app lifecycle and request context. Fiber contexts and buffers are pooled: never retain `fiber.Ctx`, request strings or body slices after a handler returns, copy data when it must survive. Do not assume Fiber cancels on peer disconnect as net/http does; impose explicit deadlines. Background jobs use app context, not request context. A committed request is durable even if the client disconnects.

## 3. Public API contract and compatibility

The user's supplied OpenAPI 3.1.0 is the public interface authority. The companion MVP YAML retains its path names, HTTP methods, operation IDs, authentication header, scopes, UUIDs, status enums, pagination/filter fields, required properties and ordinary messaging JSON shapes. All paths below are under `/v1`.

| Method | Path | MVP behavior |
|---|---|---|
| POST | `/messages` | Atomic single acceptance, 202 |
| POST | `/messages/batch` | Atomic batch acceptance, 202; max 1,000 items |
| GET | `/messages/{message_id}` | Local current status |
| POST | `/messages/lookup` | Bounded lookup by UUID and/or client ID |
| GET | `/senders` | Assigned sender IDs and labels |
| GET | `/reports/messages` | Filtered detail, cursor page |
| GET | `/reports/summary` | day/week/month/total summary |
| GET | `/inbound-messages` | Filtered inbound page |
| GET | `/account/balance` | Authenticated/scoped 501 FINANCE_DISABLED |
| GET | `/account/ledger` | Authenticated/scoped 501 FINANCE_DISABLED |

`/health`, `/docs` and `/openapi.yaml` are auxiliary routes outside the business contract. Swagger UI uses bundled static assets, no CDN dependency. Do not add a competing `/messages/status` or change the contract to look like Candoo. Do not return provider credentials or provider account balance.

### Finance compatibility (explicit exception)
The full contract requires wallet reservation and financial state, so removing finance necessarily changes some behavior. Keep the two account routes as small authenticated 501 stubs (RFC 9457 Problem body, code `FINANCE_DISABLED`); never return a fictional wallet or empty successful ledger. For required `financial_state`, return existing enum value `review` as a documented MVP-only compatibility marker: it means not financially evaluated, not a pending financial review. Omit optional monetary amount fields rather than returning misleading zeroes. Keep required summary `currency: TOMAN` as a compatibility field only; do not calculate money. Do not return 402 in MVP. Clients must not use financial features or infer a charge from the placeholder. The MVP YAML explicitly documents these exceptions. The full gateway may enable account routes/402 and real financial states without renaming messaging endpoints. Keep the original customer-provided spec in version control for comparison.

### Contract-first implementation
- Pin a released generator with Fiber v3 + OpenAPI 3.1 support (verify with the actual YAML, including nullable unions, `const`, and `allOf` defaults). Generate server bindings/models; never hand-edit generated files. `go generate ./...` or `make generate` must be reproducible. If strict server generation cannot handle the schema, use generated models plus explicit Fiber handlers and contract tests, not a rewritten API.
- Generated bindings alone do not ensure all constraints; implement explicit strict validation and error mapping. Test additionalProperties, required fields, enums, dates, Unicode lengths, UUIDs, header lengths and defaults. Reject invalid UTF-8/duplicate JSON object keys rather than silently normalizing malformed input.
- Embed and serve the very same YAML used for generation. CI/local verification: lint OpenAPI, regenerate and check git diff, test requests/responses against schemas, test routes/scopes, and compare with supplied baseline. Pin tool dependencies in Go module/tool configuration.
- 202 body includes original `request_id`, `accepted_at`, UUID(s), `client_message_id`, `status: accepted` (or queued, choose accepted consistently), `status_url: /v1/messages/{uuid}`; original item ordering preserved. Per-message status/detail can change later; replay of acceptance returns the original snapshot.
- Return RFC 9457 `application/problem+json` with stable `type`, `title`, `status`, `code`, `request_id`, optional detail/errors. 401 missing/invalid/revoked key; 403 insufficient scope/unassigned sender; 404 other tenant or missing message; 409 conflict; 413 oversized body; 400 malformed; 422 semantic invalidity; 429 rate limit; 503 bounded overload/DB unavailable; 500 unexpected. Include X-Request-Id; 202 and 429 include contract rate-limit headers, 429/503 include Retry-After. A new transport request ID header may differ from stored original acceptance ID on replay; document this.

## 4. Minimal relational data model

Use one PostgreSQL database, one migration history, ordinary tables to start. UTC `timestamptz`, UUID API identifiers, bigint internal provider correlation ID (never JSON float). SQL below is a design inventory, not executable migration DDL.

| Table | Essential columns / invariants |
|---|---|
| customers | id UUID PK, name, active, created_at |
| api_keys | id, customer_id FK, key lookup prefix, HMAC/SHA-256 digest of high-entropy secret, scopes text[], active, expires_at, created_at; unique lookup prefix |
| senders | sender_id text PK, service_number text, label, active, channel=sms; provider_id=candoo; unique provider account + service_number |
| customer_senders | assignment_id PK; customer_id, sender_id, enabled, valid_from, valid_until; non-overlapping periods per sender |
| send_requests | customer_id, idempotency_key, operation, canonical_hash, request_id, accepted_at, acceptance_response jsonb; unique(customer_id,idempotency_key) |
| messages | id UUID PK, customer_id, client_message_id, request FK, sender_id, source_number snapshot, recipient, body, type, client_reference, retry_count, validity_seconds, provider_id, provider_customer_id bigint UNIQUE, provider_message_id bigint nullable, status, verification_state, created_at, submitted_at, provider_accepted_at, last_status_at, delivered_at; UNIQUE(customer_id,client_message_id) |
| message_jobs | message_id + job_kind PK (submit, reconcile, status), due_at, lease_until, claim_token, attempt_count, last_error_code; FK to message |
| submission_attempts | attempt_id UUID, message_id, batch correlation, started_at, completed_at, outcome, sanitized provider response/code; persist attempt before call |
| status_history | message_id, observed_at, provider_code/status, normalized state, verification; insert on change or verification, not every identical poll; retain all stored rows |
| inbound_messages | id UUID, provider account/id, customer_id, sender_id, from_number, message, received_at, imported_at; unique provider account + provider message ID; unmapped rows quarantined, never exposed |
| inbound_sync_state | provider account, cursor/watermark, last sync, overlap/backfill state |

Store sender and tenant ownership at acceptance; later reassignment must not rewrite history. Inbound delivery must have exactly one authorized owner for a receiving number at a given timestamp. Each service number can have at most one customer with outbound or inbound rights at a time. An explicit transfer ends the old period and starts the new period at the same timestamp. Use the provider receipt timestamp to select the period, including for delayed imports. Do not guess ownership of old inbound messages.

Indexes: messages `(customer_id, created_at DESC, id DESC)`, unique `(customer_id,client_message_id)`, provider correlation, provider message ID scoped by account (where non-null); jobs `(job_kind,due_at,message_id)` and lease recovery index; inbound `(customer_id,received_at DESC,id DESC)`; add `(customer_id,sender_id,created_at)` or status/reference indexes only if measured filters justify them. Keep large body and raw response out of indexes. Use keyset pagination. No unnecessary partitioning initially; revisit when measured size/query latency demands it. Never purge idempotency records under keep-everything policy. Do not create a second copy of messages in a queue payload.

## 5. Acceptance transaction and idempotency

1. Authenticate once; authorize `messages:send`, request/key limits, validate all items including assigned active senders; validate all lengths and defaults. Recipient matches `^(\+?98)9[0-9]{9}$`, remove `+`. Body 1–900 Unicode code points and at most 3,600 UTF-8 bytes. `message_type` omitted = standard; delivery options default 0, explicit 0 remains provider default when applicable. Reject duplicate client IDs within batch. Max 1,000 items, body limit initially 8 MiB to accommodate escaped JSON; configurable downwards, align Nginx with app.
2. Canonicalize typed request using explicit field order/defaults, normalized number and preserved message text/order. Include operation identity and canonical version in SHA-256 hash. Scope idempotency to customer, not API key; rotating keys must not duplicate sends.
3. Begin short transaction. Insert idempotency row or resolve unique conflict. Same key + same hash: return original persisted response; same key + different hash/operation: 409. Concurrent duplicate requests wait only within deadline. Revalidate sender/customer authorization in transaction for new sends; replay may be returned to still-authorized key even after sender disabled. No network calls inside transaction.
4. Generate UUIDs and allocate unique bigint Candoo `customerId` from a PostgreSQL sequence, never reuse even after rollback. Insert message rows and submission jobs in bulk (multi-row insert or pgx `CopyFrom` in the same transaction, benchmark both; constraint conflicts roll back the batch). Save original 202 response. Commit with fsync/synchronous_commit enabled. All-or-nothing batch, including client ID conflicts. Return 202 only after successful commit.
5. If commit outcome is uncertain, return retryable error if possible and tell client to retry the same idempotency key. A repeat cannot insert duplicate messages. A later client ID collision under a new key returns 409. No provider request, wallet, or Kafka in the request path.

## 6. Worker design — PostgreSQL queue

Start bounded worker pools, a simple ticker/wakeup channel as optimization, and persistent `due_at` as truth. Workers claim small batches via `SELECT ... FOR UPDATE SKIP LOCKED` and update job lease/claim token in a short transaction. Do not hold database locks while waiting for provider tokens or HTTP. Only one active claim per message/job kind. Use a compare-and-set claim token on completion, and recover expired claims. For submission, record attempt and set `submitting` in a committed transaction before any HTTP request may leave the process. A crash in this state must be reconciled, not assumed unsent. If lease expires while a submission might still be running, reconcile (never launch a duplicate submit). Do not rely on exact clock synchronization between threads; use DB clock for due timestamps. On success/failure, update message, attempt and next job/delete completed job atomically. Job row deletion is housekeeping only; message/history retained.

Simple provider port: `Submit(ctx, []ProviderMessage)`, `LookupStatus(ctx, IDs, options)`, `FetchInbound(ctx, filter)`; no cross-provider routing/failover. Keep Candoo-specific JSON inside `candoo.go`. Process separate status/inbound budgets so a busy submit stream cannot starve polling. Use configurable exponential backoff with jitter (initial 1s, max 60s for safe transient submit; longer reconciliation delays), cap attempts and move unresolved work to `manual_review`. Include a CLI to inspect/reconcile uncertain cases, not a blind resend command. Expired business validity must not silently trigger new sends.

## 7. Candoo integration (source: IT.WI.04.02, pp. 4–14, 19)

| Operation | Upstream interface |
|---|---|
| Submit SMS | POST `/api/v3.0.1/send`, array of objects, up to 100 per request |
| Active by correlation | POST `/api/v3.0.1/get-status-customer-id`, array of bigint IDs |
| Active by provider ID | POST `/api/v3.0.1/get-status`, array of bigint IDs |
| Archive by provider ID | POST `/api/v3.0.1/get-status-archive/{yyyy-MM-dd}` |
| Inbound | GET `/api/v3.0.1/inbound-messages` (query filters, page/size) |

Use configured HTTPS base URL (normally `https://api.candoosms.com`), `x-api-key` and `Content-Type: application/json` where applicable. `srcNum` from assigned sender, `recipient` normalized, `body`, `customerId` unique bigint, `type` 0 standard / 1 otp / 2 transactional / 3 commitment / 4 informational / 5 advertising, `retryCount` 0–10, `validityPeriod` 0–172800 seconds. These are provider-side delivery controls, not transport retries. Confirm service-number support for QoS options in sandbox. Use typed int64 parsing; provider messageId example exceeds int32. Response must be correlated by unique customerId, never array index; partial/missing/duplicate/malformed response items are ambiguous. HTTP 200 alone does not establish acceptance or delivery. Record provider result separately from normalized state.

### Rate and retry rules
- Required production config: actual send messages/sec; also request/sec when provider supplies it, plus status/inbound endpoint limits. Sending disabled if required rates unconfigured. Batch size max 100, dynamically lower when budget cannot fit. Use one process-wide limiter/pacer per provider account across all submission workers, reserve both message and request budgets before dispatch, count retries. Honor contract windows; if strict rolling-second ceiling required, enforce paced/sliding-window issuance without an initial unapproved burst. After restart initialize conservatively (e.g. wait one full rate window before first send). Do not claim rate limit of Candoo from PDF. For 429 honor Retry-After where available.
- Only retry automatically if provably not transmitted or provider confirms it did not accept the item and retry is permitted. DNS/connect failure before request transmission is a candidate; 429/5xx are **not** automatically safe unless provider semantics confirm rejection. Do not enable transport retries of POST via idempotency header unless provider guarantees it. Explicit non-retryable rejection is terminal. Lost response/timeout after possible transmission -> `submission_unknown`; reconcile via customerId. `NOT FOUND` alone is not proof of non-acceptance; eventual visibility and archive lag matter. No automatic resend without authoritative negative result or explicit provider idempotency contract. Escalate unresolved ambiguity. Persist attempts and state so reboot does not lose them.
- Shared `http.Transport` with TLS verification, bounded MaxConnsPerHost, idle connections, dial/TLS/header/overall deadlines; cap response body, close/read bounded bodies for connection reuse; no redirect to arbitrary host with credentials. One client per provider config, not per request. Initial submit concurrency 8–16; tune using provider limits and observed latency. Necessary in-flight requests roughly `(messages/s / mean batch size) × request latency in seconds` plus margin. Use a short batch flush (25–50ms) to reduce latency for low traffic, no extra delay if batch full.

### Delivery status
Map `-1 NOT FOUND` to unresolved (retain last known state), `0 ENQUEUED`/`2 PENDING` to `delivery_pending`, `1 DELIVERED` to `delivered`, `3 FAILED` to `failed`, `4 BLACKLISTED` to `blacklisted`, `7 REJECTED` to `provider_rejected`; distinguish provider submission acceptance from delivery confirmation. Unknown raw codes remain unresolved/manual review. Preserve raw status and timestamp. Use `verification_state: provisional` until configured verification age and a confirming terminal observation. Proposed default 60 minutes after submission, adjustable 15–120 minutes; poll at e.g. 1, 5, 15, 30 and 60 minutes, then every 30 minutes until terminal verified, or every several hours for old unresolved rows. Do not treat elapsed time as proof of delivery. Use bounded status requests with configurable batch size initially conservative (e.g. 100, verify actual supported limit) and group by send date for archive. Do not stop unresolved work at 48h; switch to archive lookup with known provider IDs and verified archive date/timezone. The PDF p. 9 repeats active customerId URL for archive without date; confirm actual archive-by-customerId endpoint and date timezone in sandbox before relying on it; if only correlation ID is known, retain manual review for unresolved cases. No guessed endpoint. For late correction, append history, update current state based on documented provider precedence and observation time; do not allow stale pending data to silently overwrite verified final states. Single-message detail and reports read local state. Batch lookup obtains a fresh provider observation for each matched submitted message.

### Inbound polling
Candoo inbound endpoint supports `seenStatus`, `srcNumber`, `fromId`, `toId`, `dateFrom`, `dateTo`, page (0-based) and size <=100 (pp. 12–14). Response examples use `inboundMessages`; response table uses singular spelling. Confirm filter meaning, response shape, timestamp zone and whether read changes seen status in sandbox. Do not rely on `unseen` alone: poll all via stable ID/date windows with overlap, deduplicate on provider account + message ID, paginate bounded pages, checkpoint only after durable insertion, and periodically backfill recent windows for late data. Route by `serviceNumber` and ownership at received time; quarantine unknown/ambiguous ownership. Start polling every 30–60s subject to Candoo limits. No webhook or public write endpoint.

## 8. Reporting semantics

All report and lookup queries include `customer_id` from auth. Batch lookup ORs matching message UUIDs/client IDs, deduplicates results; accept at most 100 identifiers across both arrays and reject empty or oversized lookups (400); omit unknown/foreign IDs without revealing existence. Sender list returns assigned senders only, including disabled ones as specified. Inbound listing applies same tenant scope.

`from` inclusive, `to` exclusive; RFC3339 with explicit offset, store UTC. Proposed bucket timezone UTC for deterministic C++ interoperability (day midnight UTC, week starts Monday, month Gregorian); document this in customer integration, not implicit local time. Reports use created_at for outbound and received_at for inbound. Detail filters are exact except date range, `include_body` false by default; body is returned only when true. Sort descending by `(created_at,id)` or `(received_at,id)`. Signed opaque base64url cursor binds customer, filter hash, route, order and last position; validate signature and type, reject mismatches. Limit defaults 100, max 1000. Use no OFFSET and no total-count query for detail. Return next_cursor null when exhausted.

Summary uses SQL `count(*) FILTER (WHERE ...)` and date bucketing, same filters as detail. `total_messages` includes all matching current message rows; delivered, failed, blacklisted, rejected (provider_rejected), pending (all other normalized states including manual_review and submission_unknown) are mutually exclusive and sum to total. Counts reflect latest recorded state, even provisional; they are not final invoices. Return zero counts where applicable, only buckets with matching rows (for `total` return one zero bucket when empty, period_start=from). For other buckets period_start is UTC bucket start. Currency compatibility only. Limit concurrent summaries (e.g. 2–4), set report-specific statement deadline (e.g. 5–10s); optimize slow reports via EXPLAIN ANALYZE, then add incremental rollups only if needed. No hard deletion or archive database now. Keep capacity headroom; refuse new work before disk exhaustion, but preserve existing rows and report access where possible.

## 9. Authentication, provisioning and minimal security

One key per initial customer is enough, schema supports many. Generate cryptographically random 32-byte secrets, prefix for indexed lookup, store HMAC-SHA256 with server pepper (or SHA-256 for high-entropy keys), compare constant-time; never store/log plaintext. Scope names exactly as contract: messages:send/read, senders:read, reports:read, inbound:read, account:read reserved for stubs. Key active/expiry and customer active checked. Initially query indexed identity per request; short bounded in-process auth cache only if measured necessary and revocation latency explicitly accepted. Scope and sender checks not optional; cross-tenant IDs return no data. Per-key and per-IP request limits via in-memory token buckets, bounded map/idle expiry and conservative overload. Example defaults 100 req/s/key with burst 100, 200 req/s/IP with burst 200, configurable; not message quotas. Effective limit/remaining computed from both enforced buckets. Trust forwarded client address only from explicitly trusted Nginx peer; owner config must overwrite X-Forwarded-For/real-IP rather than pass spoofed values. Never expose container port publicly. DB has no host port; dedicated application DB role, admin/migration role where practical; secrets via protected env file/Compose secrets, no repo or image embedding. Do not log SMS contents, phone numbers, request body, API keys, or raw provider response with secrets. Basic `slog` JSON events include IDs, timings, status and error codes. Use error codes with no sensitive payload in customer errors.

Minimal CLI via `docker compose exec app /app/jazebeh admin ...`: customer create/disable/list; key issue/revoke/list; sender create/assign/disable/list; inspect unknown submissions. Key issue prints secret once to operator terminal (not logs); do not accept secrets as CLI args. Run operator via host access; no public admin routes. Candoo credential only application env/secret. Ensure sending legal/authorized by owner/provider; opt-out automation remains excluded pending policy. Do not expose inbound content from other customers.

## 10. Configuration and starting performance settings

Environment parsed once at startup, typed values/ranges, fail startup on invalid required values. Example values below are tuning starting points, **not measured guarantees**. The production send rate must be supplied by owner. Missing rate keeps sending disabled, not unlimited.

```dotenv
APP_PORT=8080
PUBLIC_BASE_URL=https://api.jazebeh.ir/v1
DATABASE_URL= # protected secret, internal db host
API_KEY_PEPPER= # secret
CURSOR_SECRET= # secret
CANDOO_BASE_URL=https://api.candoosms.com
CANDOO_API_KEY= # secret
CANDOO_SEND_ENABLED=false
CANDOO_MESSAGES_PER_SECOND= # required before enabling
CANDOO_REQUESTS_PER_SECOND= # set to contracted value or explicitly confirm no separate limit
CANDOO_STATUS_REQUESTS_PER_SECOND= # configure after sandbox/contract confirmation
CANDOO_INBOUND_REQUESTS_PER_SECOND= # configure after sandbox/contract confirmation
PUBLIC_BATCH_MAX=1000
HTTP_BODY_MAX_BYTES=8388608
KEY_REQUESTS_PER_SECOND=100
KEY_BURST=100
IP_REQUESTS_PER_SECOND=200
IP_BURST=200
DB_POOL_MAX=40
DB_POOL_MIN=8
DB_ACQUIRE_TIMEOUT=2s
ACCEPT_TIMEOUT=5s
REPORT_TIMEOUT=10s
REPORT_CONCURRENCY=4
SUBMIT_WORKERS=16
STATUS_WORKERS=4
PROVIDER_BATCH_MAX=100
PROVIDER_STATUS_BATCH_MAX=100
PROVIDER_HTTP_TIMEOUT=10s
BATCH_FLUSH_INTERVAL=25ms
QUEUE_POLL_INTERVAL=100ms
JOB_LEASE=60s
VERIFY_AFTER=60m
INBOUND_POLL_INTERVAL=60s
GOMEMLIMIT=1400MiB
```

Define a global bound for pending HTTP requests and body buffering (e.g. 32 concurrent large batch handlers, bounded pool acquisition). Ensure lease exceeds provider request deadline and permit wait/processing or renew safely; avoid claiming long before a permit is available. Report concurrency cap prevents scans from saturating all DB connections. Rate/admission limits are deliberate protections, not arbitrary business quotas. On disk pressure use an operator-controlled admission switch or periodic DB/filesystem check; queue high watermark and free-space threshold configurable; 503 + Retry-After before safe capacity is exhausted. Separate local DB timeout from Candoo timeout.

### 12 GB RAM, 24+ CPU cores

| Setting | Initial value |
|---|---|
| DB container memory limit | 8 GiB |
| Go app container memory limit | 2 GiB |
| Host/Nginx/reserve | about 2 GiB; reduce budgets if actual host RAM is lower |
| DB shared_buffers | 2 GiB |
| DB effective_cache_size | 5 GiB (planner estimate, not allocated RAM) |
| DB work_mem | 4 MiB (per operation, not per server; raise report session only if measured) |
| DB maintenance_work_mem | 128 MiB |
| DB max_connections | 80, including admin headroom |
| DB max_wal_size | 2–4 GiB initially; ensure SSD headroom |
| DB shm_size | 512 MiB initially |
| Go memory target | 1.4 GiB soft GC limit, actual memory cap 2 GiB |
| CPU | No hard core pinning initially; let Go/PostgreSQL share available cores; tune concurrency using CPU/IO measurements |

Enable autovacuum, fsync, full_page_writes and synchronous_commit. Tune checkpoint/WAL settings only after real load; never disable durable commit for benchmarks. Use SSD/NVMe if available. Track table/index size and WAL/disk pressure manually; keep 20–30% disk free as proposed initial operator threshold. Memory limits do not imply guaranteed throughput. More CPU will not fix slow storage or Candoo throttling. Avoid oversizing pools just because 24 cores exist. Test pool 24/40/64, worker 8/16/32 and report concurrency 2/4. Use PostgreSQL statistics and Go pprof in local testing only (never public).

## 11. Deployment — one Dockerfile, one Compose file

Use a multi-stage Dockerfile: official `golang:1.26-alpine` builder with locked module dependencies, `CGO_ENABLED=0`, `go build -trimpath -ldflags='-s -w'`; official minimal Alpine runtime with CA certificates and tzdata if needed. Pin exact supported image tags and digests before release. Create non-root user, copy one binary with embedded migrations/OpenAPI/Swagger UI. No shell/compiler tooling in runtime beyond minimal Alpine necessities. Set read-only root filesystem if possible, tmpfs for `/tmp`, drop capabilities, no-new-privileges. Dockerfile is the only custom image definition; PostgreSQL uses official image directly.

Compose has exactly two services `app` and `db` (an admin/migration command uses the same app service image, not a third running service). Use named DB volume and internal network; app additionally needs outbound HTTPS. Do not set Docker network `internal: true` for the only app network unless another egress network exists. Publish `127.0.0.1:8080:8080` only (host Nginx). If existing Nginx is itself a container, use explicitly shared network instead, do not publish publicly. Nginx config is deliberately out of scope; coordinate upstream timeout, request-body size, TLS and trusted forwarding.

Starting Compose design (template, not a runnable release until app and secrets exist):

```yaml
services:
  db:
    image: postgres:18-alpine # pin patch/digest before release
    env_file: .env.db
    volumes:
      - pgdata:/var/lib/postgresql # PG18 official image layout
    command:
      - postgres
      - -c
      - shared_buffers=2GB
      - -c
      - effective_cache_size=5GB
      - -c
      - work_mem=4MB
      - -c
      - maintenance_work_mem=128MB
      - -c
      - max_connections=80
      - -c
      - max_wal_size=4GB
    mem_limit: 8g
    shm_size: 512m
    restart: unless-stopped
    healthcheck:
      test: [CMD-SHELL, 'pg_isready -U "$${POSTGRES_USER}" -d "$${POSTGRES_DB}"']
      interval: 5s
      timeout: 3s
      retries: 20
  app:
    build: .
    env_file: .env.app
    ports: ['127.0.0.1:8080:8080']
    depends_on:
      db: {condition: service_healthy}
    mem_limit: 2g
    restart: unless-stopped
    stop_grace_period: 30s
    init: true
    read_only: true
    tmpfs: [/tmp]
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    logging:
      driver: json-file
      options: {max-size: '20m', max-file: '3'}
volumes:
  pgdata:
```

Use a migration command with PostgreSQL advisory lock and numbered embedded scripts; run on first start/upgrade or explicit Compose run before serve, fail on migration error. Do not run destructive migrations automatically. Configure app role privileges after initialization. `.env.app` and `.env.db` gitignored chmod 600; separate example files with placeholders. DB service health uses `pg_isready`; app `/health` confirms DB access and worker loop liveness without calling provider. Startup waits/retries bounded DB connection; restart policy handles process exit. SIGTERM stop accepting, cancel loops, let in-flight bounded operations complete where possible, leave unfinished attempts for safe reconciliation. Local development uses same compose with local secrets and fake provider via Go httptest or configurable mock URL; no real messages during tests. Simple `docker compose up -d --build`, `docker compose logs -f app`; no staging or blue-green. `docker compose down -v` is destructive and never an upgrade instruction.

Keep basic backup command (`pg_dump -Fc` with credentials inside db container or trusted local client), copy encrypted backup off-host periodically, test restore into isolated DB; not a new running service. Full infrastructure loss remains outside availability assumption. Do not log secrets or include backups in source control.

## 12. Performance acceptance and tests

No numerical throughput guarantee can be made from core count/RAM alone: storage latency, actual Candoo rates, traffic shape and report cardinality are unknown. Set measurable **provisional** goals and certify on the real host with a mock provider and durable PostgreSQL. Separate ingress from egress. Start with a realistic target of 2,000 messages/s for batches of 100–1000 (e.g. 20 × 100 per second), p95 acceptance <=100ms for 100-item batches and <=250ms for 1,000-item batches; 100 single-send requests/s with p95 <=100ms; status detail/lookup p95 <=50ms/150ms for small lookup and detail report p95 <=250ms on representative indexed month. Summary targets depend on rows and filters; initially p95 <=2s for representative range. These are engineering goals, not promised SLA. Measure local and through Nginx separately; test at higher loads until saturation, publish the measured safe limit with headroom. Include p99, errors, queue age, DB wait, RSS, CPU, disk/WAL, and actual egress rate. Use benchmark script/k6 or Go load client only during testing, not new production services. Test 1-minute ramps and 10-minute sustained workloads plus 30-minute soak with polling and reports. Test both a hot customer and mixed tenants. Measure ingress accepted messages/sec, not only HTTP requests/sec. When provider throughput is below ingress, backlog grows by difference; measure drain time and reject before unsafe capacity. Never send load tests to live Candoo without explicit permission.

Required tests:
- Strict contract validation, 202 shapes, all route scopes, default fields, error body and headers, finance 501/placeholder behavior; validate full API wire schema and golden fixtures for future C++.
- Multi-tenant isolation across single/lookup/report/inbound/sender, keys rotation/revocation, spoofed IP header, no secret logs, no body leakage by default.
- Concurrent identical idempotency, different payload conflict, duplicate client IDs, invalid/oversize batch, atomic rollback, disconnect/commit uncertainty, restart with queued work.
- Mock provider out-of-order/mixed responses, 100-item cap, partial response, safe connection failure, lost response after accepted, unknown status, rate enforcement across workers, archive path/sandbox confirmation, late correction.
- Inbound paging, duplicate and late messages, unknown sender quarantine, cursor recovery, cross-tenant scope. Reports date boundaries/timezone, count invariants, cursor tamper and body opt-in.
- Race detector `go test -race ./...`, `go vet ./...`, `govulncheck ./...`, integration tests against actual PostgreSQL, generator diff/lint; Docker startup/restart and backup restore smoke tests. CI optional but one local `make verify` or documented equivalent mandatory.

## 13. Implementation order (small PRs)

| Step | Implement | Completion gate |
|---|---|---|
| 1 | Go module, Fiber skeleton, Dockerfile, two-service Compose, typed config, health, pgxpool, migrations | Local build/start, DB persists on restart; no Candoo send |
| 2 | Generate/serve OpenAPI and Problem mapping, customer/API keys/scopes/sender assignment, admin CLI, in-memory request limiter | Contract and tenant isolation tests; issue two keys for two tenants |
| 3 | Message and request tables, bulk acceptance, durable queue, UUID/correlation IDs and idempotency | Atomic acceptance and parallel duplicate tests; 202 after commit |
| 4 | Provider adapter, submit worker, global pacing, leases/attempts, mock and sandbox | Correct batch response correlation, safe retry and unknown recovery; no blind sends |
| 5 | Status polling/verification/archive lookup + inbound sync | Status/inbound sandbox and multi-tenant tests; no data loss on checkpoint retry |
| 6 | Detail/lookup, senders, reports, pagination, finance compatibility stubs | Public API contract suite passes all operations; report totals and scopes correct |
| 7 | Performance tuning, local load tests, backups, README, production Compose settings | Actual host benchmark, confirmed provider rates, deploy small real canary, backup restore test |

After each step, run tests and merge a working increment. Do not add excluded components. Before production enable send only after approved Candoo limits, endpoint semantics, credentials/senders and admission cap are verified. No high-volume production guarantee until measured.

## 14. C++ replacement contract

The Go service is temporary; the public wire contract and identifiers are not. Preserve operation IDs, URL paths, scopes, idempotency and client ID semantics, UTC date filtering, error codes, UUIDs and provider correlation IDs. Keep a versioned acceptance response fixture suite and schema validation for both implementations. At migration, drain submission workers, freeze new writes briefly or coordinate a compatible shared schema, migrate customers/API key digests+pepper, sender assignments, idempotency response snapshots, messages, bigint correlation sequences, attempts/statuses, inbound rows and checkpoints. Reconcile all ambiguous submissions before enabling new workers; never run two independent rate limiters or submit workers on the same queue. Validate counts/checksums and sample status/lookup/report outputs. The C++ service can restore financial behavior as a documented feature change; clients using only MVP SMS/status/reports continue using the same API. No requirement for identical internal DB schema; migration mapping must be explicit.

## 15. Remaining inputs and decisions

Implementation can start now. Before enabling production sending confirm: provider rate(s), status batch size/rate, archive by customerId path/date timezone, inbound filter semantics/timestamp zone, real SSD/free disk/IO latency, and desired measured traffic envelope. The verification default (60m), UTC buckets, resource budget, rate limits and throughput goals are proposed defaults, adjustable. Finance 501/`review` marker is the deliberate compatibility compromise; the supplied full contract cannot be behaviorally identical while removing finance. Actual source code, container images and executable migration files are implementation work, not claimed complete in this specification.

References for implementation: [Fiber v3](https://docs.gofiber.io/), [Fiber context](https://docs.gofiber.io/api/ctx/), [pgx](https://pkg.go.dev/github.com/jackc/pgx/v5), [pgxpool](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool), [oapi-codegen](https://github.com/oapi-codegen/oapi-codegen), [PostgreSQL locking](https://www.postgresql.org/docs/18/sql-select.html), [Docker PostgreSQL guide](https://docs.docker.com/guides/postgresql/immediate-setup-and-data-persistence/). Provider specification: user-supplied IT.WI.04.02, 19 pages; public contract: user's inline OpenAPI 3.1.0.
