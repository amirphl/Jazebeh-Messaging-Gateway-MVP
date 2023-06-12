# Jazebeh 1.1 — outbound messaging and prepaid billing

This is the engineering reference for the Go gateway with migrations [004](../migrations/004_prepaid.sql), [005](../migrations/005_require_provider_assignment.sql) and later migrations through [009](../migrations/009_processing_health.sql). For setup and incident response use [prepaid operations](prepaid-operations.md). For customer integrations use the [API contract](CONTRACT.md), [English guide](customer-api-guide.md) or [Persian guide](customer-api-guide.fa.md). [Verification records](VERIFICATION.md) distinguish real SMS results from simulated failures.

## What happens to a send

1. Authenticate the customer API key and check its scope. Validate the single request or whole batch. A customer batch can contain up to 1,000 messages by default.
2. In [Store.accept](../store.go), claim the customer and idempotency key. A matching committed request returns its original acceptance response before new admission, routing, pricing or wallet checks. Authentication and request validation still apply.
3. For new work, check admission, customer and key activity, sender ownership, an explicit enabled provider route and an active price. The sender line, customer authentication key and upstream credential are three separate things.
4. Calculate the full cost using checked signed 64-bit integer TOMAN. Each message costs one unit regardless of segmentation. Bulk-copy the messages and jobs, post one debit, allocate its cost to each message and save the response. Commit synchronously before HTTP 202. Any failure rolls back the entire request, including the idempotency claim. No provider HTTP call occurs in this transaction.
5. The [worker](../workers.go) claims eligible jobs with expiring leases and `FOR UPDATE SKIP LOCKED`. Each claim leases only jobs matching the first eligible credential version within a bounded candidate window. Other versions remain available to concurrent workers once the claim transaction ends. The worker observes local rate limits and uses provider batches of at most 100 messages. It locks and rechecks the route before recording the attempt, correlation ID association, submission time and deadline. It commits before contacting Candoo.
6. An accepted provider response schedules a delayed status check. A missing or ambiguous response schedules reconciliation. Each result must still own its job claim token. Provider ID conflicts are isolated and treated as unresolved.
7. The status worker records evidence, applies the settlement rules below and deletes completed jobs. PostgreSQL commits the message change, any refund, history and job changes together. The original message, request, attempts, allocations and ledger remain available.

### Exclusive credential routing

Each outbound customer needs an explicit credential assignment. The credential labelled `global` comes from `CANDOO_API_KEY`. Its name reflects its origin. Migration 005 removed all automatic outbound fallback, including for previously queued work. No customer inherits this credential during upgrade.

| Event | New requests and queued work | Existing submissions |
|---|---|---|
| No assignment, no current secret version or disabled key | HTTP 503 `SENDING_UNAVAILABLE` for otherwise valid new sends. Queued work pauses and validity continues to run. | Keep checking with the recorded version. |
| Assignment changes before dispatch | Resolve the new route. A stale claim cannot authorize a send under the old assignment. | Preserve original customer ownership and billing. |
| Rotation or reassignment after dispatch authorization | Future dispatches use the current route. In-flight requests can complete. | Scheduled and fresh lookups use the pinned version, even if disabled locally. |
| Provider revokes an old secret | Configure an operational credential for future sends. | Old lookups can fail. Investigate before the retention deadline. |

Provider-created message IDs are unique per credential identity. Gateway correlation IDs are globally unique within the database. Preserve the sequence across restores. Assignment and credential details stay internal. Inbound polling still uses one environment account and the sender ownership period at receipt time. Changing outbound credentials does not move inbound messages.

## Candoo status reference

The provider status table supplied on December 30, 2026 defines these delivery codes. They are separate from HTTP codes and the codes on the initial send response. See the [adapter](../candoo.go), [status transitions](../status_logic.go) and [settlement trigger](../migrations/004_prepaid.sql).

| Code | Provider label | عنوان فارسی | Provider final | Gateway status | Automatic credit for a billed message |
|---:|---|---|---|---|---|
| −1 | NOT FOUND | پیام یافت نشد | Unspecified | Keep the prior state and retry | None on this evidence |
| 0 | ENQUEUED | پیام در صف ارسال | No | `delivery_pending` | No |
| 1 | DELIVERED | رسیده به گوشی | Yes | `delivered` | No |
| 2 | PENDING | در انتظار تعیین وضعیت | No | `delivery_pending` | No |
| 3 | FAILED | نرسیده به گوشی | Yes | `failed` | Yes, once verified |
| 4 | BLACKLISTED | لیست سیاه | Yes | `blacklisted` | Yes, once verified |
| 7 | REJECTED | نرسیده به مخابرات | Yes | `provider_rejected` | Yes, once verified |

Codes 0 and 2 share one customer-facing state. The original codes appear in `status_history` when observed by the worker. Identical repeated observations may be deduplicated. A missing, conflicting, malformed or unknown result is unresolved. A fresh lookup requires a recognized result for every matched submitted message and returns an error if one is unavailable.

### Three independent states

- **Message** — `accepted` or `queued` advances to `submitting`. A successful send response becomes `provider_accepted`. An uncertain transmission becomes `submission_unknown`. Subsequent observations follow the table. After the deadline, unresolved work enters `manual_review`.
- **Verification** — `provisional` observations can change. The first valid terminal scheduled observation at or after the configured delay becomes `verified`. A contradictory terminal result on an operator recheck flags `manual_review` and preserves the settled outcome and money. Later rechecks can record evidence but cannot clear that review flag.
- **Financial** — `charged` starts at gateway acceptance. Verified delivery keeps the charge. Eligible failures become `refunded`. Unresolved billed messages become `review` with the charge retained. Historical `unbilled` messages generate no automatic postings.

An explicit per-message rejection during submission, expiry before transmission and exhaustion of retries proven never transmitted settle immediately. A timeout after possible transmission triggers reconciliation without a blind resend. A safe retry can resolve the customer's current route again. The default submission attempt limit is five. A missing provider record alone proves neither failure nor permission to resend.

### Scheduling and retries

The default 18-hour delay allows late deliveries, including a delivery at hour 17, while leaving six hours for retries within the stated 24-hour provider window. A message submitted six hours ago ordinarily has about 12 hours left before its first scheduled check. Timing starts at durable `submitted_at`, just before provider I/O. Existing submissions retain their stored deadline for scheduled and fresh lookups when retention settings change. Rows without a deadline use the configured retention as a fallback. Queue wait time before submission is excluded. Nonzero message validity still runs from gateway acceptance.

| Setting | Default | Purpose |
|---|---:|---|
| `CANDOO_STATUS_INITIAL_DELAY` | 18h | First normal check and minimum verification age |
| `CANDOO_STATUS_RETENTION` | 24h | Active lookup window, capped at 24 hours |
| `CANDOO_STATUS_RETRY_INITIAL` | 1m | Base for unresolved results and request failures |
| `CANDOO_STATUS_RETRY_MAX` | 30m | Exponential backoff ceiling before jitter |
| `CANDOO_STATUS_PENDING_INTERVAL` | 15m | Repeat interval for pending results after the initial delay |
| `CANDOO_STATUS_FINAL_MARGIN` | 5m | Target a final opportunity before expiry |
| `PROVIDER_STATUS_BATCH_MAX` | 100 | Status identifiers per request |
| `STATUS_WORKERS` | 4 locally, 8 in production | Concurrent status workers on the leader, sharing the configured status request rate |
| `CANDOO_STATUS_REQUESTS_PER_SECOND` | 0 | Set the contracted positive rate before enabling status checks |

The initial delay plus final margin must be less than retention. The initial retry interval cannot exceed its maximum. The former `VERIFY_AFTER` and `UNKNOWN_REVIEW_AFTER` settings have been superseded. Configuration changes require restart. Existing jobs retain persisted due times and deadlines unless explicitly rescheduled.

The worker prioritizes due jobs approaching expiry and groups them by pinned credential version. An ambiguous submission can be checked early. A terminal observation before the verification age remains provisional. Failed lookups back off exponentially with jitter. PostgreSQL records separate submission and status cooldowns per credential version. Replicas honor the longest outstanding delay, including `Retry-After`. The scheduler skips blocked versions while still processing local expiry. Calls already in flight can complete. Provider-wide pacing remains in effect. Authorization failures are logged. Pending results and missing items remain scheduled independently. Settlement groups contain at most 20 jobs per customer, with individual retries if a group fails.

For example, out of 100 observations, 70 verified deliveries and 10 verified failures leave only 15 pending and five missing items to retry. Rate limits, outages and an offline worker can prevent a last check. Unresolved jobs stop automatic polling when processed at expiry. Fresh archive investigations depend on provider support and never settle money.

## Storage and financial controls

| Relation | Responsibility |
|---|---|
| `provider_master_check`, `provider_cooldowns` | Master key verifier and per-version submission or lookup pauses |
| `provider_credentials`, `provider_versions` | Stable identity, enabled flag, encrypted versions, keyed fingerprint and retirement dates |
| `provider_credential_assignments`, `customer_routes` | Assignment periods and current route view. Partial unique indexes allow one active owner per credential and one credential per customer. |
| `customer_wallets`, `customer_message_prices` | One zero-initialized wallet per customer, posting sequence, price history and one active positive price |
| `send_requests`, `messages` | Original response, canonical hash, batch UUID, message price snapshot, route, sync attempts, deadlines, errors and financial state |
| `submission_attempts`, `message_jobs`, `status_history` | Provider attempt and pinned version, durable schedule, lease, retry count and evidence |
| `wallet_ledger`, `message_charges` | Signed wallet movements and one allocation per billed message linking the original debit, price and customer |

The [financial code](../finance.go) uses a fixed per-message pricing rule. Price changes close the preceding price period. Refunds use the allocation recorded on acceptance. A 100-message request at 300 TOMAN costs 30,000 TOMAN. Ten eligible failures return 3,000 TOMAN even if the price later rises to 500. A starting balance of 100,000 ends at 73,000.

Each ledger record has an entry UUID, journal UUID, customer, per-wallet sequence, operation, signed amount, before and after balances, posting time, status, operation key, actor, description and metadata. Optional references identify a request, message or original posting. Operations are `top_up`, `message_charge`, `refund` and `adjustment`. A journal UUID alone does not group a refund with its debit. Follow `original_entry_id` and the message allocation. Only committed movements have ledger status `posted`. Declines leave no financial posting.

PostgreSQL locks the wallet row while calculating its next sequence and balance. Triggers post the movement and update the balance in the same transaction. Constraints prevent negative balances, duplicate debits per request, duplicate allocations per message, duplicate refunds per message and duplicate operation keys per customer. Composite foreign keys enforce customer ownership. Allocation and ledger triggers reject updates, deletes and truncation. Corrections use separate signed entries. Protect the schema owner because it can change those guards.

Acceptance and worker persistence use bounded retries for PostgreSQL deadlock or serialization aborts. An uncertain commit requires the original idempotency key. Never generate a new send identifier just to recover a missing response. These controls protect wallet postings. Delivery across an external provider cannot be guaranteed exactly once.

## Capacity and limitations

Review the [known issues and release checks](KNOWN-ISSUES.md) for current risks, workarounds and acceptance criteria.

Every HTTP replica can accept transactions. One PostgreSQL advisory-lock holder runs submission, status, inbound, queue recovery and reconciliation. The submission decision uses the lock-owning session. Losing the session stops that instance and allows a standby to acquire leadership. Expired in-flight submission leases enter reconciliation. The default lease is 60 seconds. Keep provider limits consistent across instances. Fresh lookups and ingress rate limits remain local to each process.

`MAX_PENDING_JOBS` counts all unsent submission jobs and due status or reconciliation jobs. A future status check consumes storage and becomes part of the backlog only when due. For steady successful submission, estimate waiting jobs as messages per second × 64,800 seconds. These are sizing estimates before retries and backlog.

| Messages per second | Jobs waiting at hour 18 |
|---:|---:|
| 1 | 64,800 |
| 5 | 324,000 |
| 10 | 648,000 |
| 20 | 1,296,000 |
| 100 | 6,480,000 |
| 1,000 | 64,800,000 |
| 2,000 | 129,600,000 |

Admission is sampled every two seconds and can overshoot. Set a nonzero `MAX_DATABASE_BYTES` in production to bound storage used by future checks and historical data. Reserve separate space for WAL and backups. Verify that status processing keeps pace as delayed checks come due.

Open work includes production throughput and failover validation, per-credential or distributed rate limiting, per-account inbound polling, a dedicated dispute-resolution workflow and master-key re-encryption tooling. The platform currently provides an auditable prepaid wallet. Double-entry accounting, card payments, invoices, discounts, segment pricing, low-balance alerts, dashboards, customer webhooks and additional provider adapters remain outside this release.
