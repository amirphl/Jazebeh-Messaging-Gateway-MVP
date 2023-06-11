# Gateway and admin console known issues

Reviewed 30 December 2026 against the working tree through [gateway migration 009](../migrations/009_processing_health.sql) and [administration migration 003](../deploy/admin-migrations/003_totp_key.sql). The IDs preserve the original gateway priorities. H6 tracks the console inactivity finding from the P1 review. See the [verification record](VERIFICATION.md) for the scope of local tests.

**Three high-priority defects remain open.** Use this table to decide which parts of a release are affected. The precautions below reduce exposure while the defects remain open.

| Open item | Where it matters | Immediate precaution |
|---|---|---|
| [H4](#h4--a-refund-can-overflow-a-nearly-full-wallet) | Large wallet credits and automatic refunds | Check the balance plus all potentially refundable charges before a large credit. |
| [H5](#h5--queuing-can-extend-message-validity) | Queued customer SMS with a nonzero validity | Enforce time limits in the receiving application. Avoid a strict delivery deadline. |
| [H6](#h6--a-stalled-request-can-keep-the-admin-screen-visible) | Unattended administrator sessions, including read-only access | Use a workstation lock. Keep the console offline on shared or unattended devices. |

Also review M4 and M6 for capacity and rate limits, L3 for financial disputes and L4 for release packaging. The [release checks](#remaining-release-checks) cover open operational questions. The [disposition table](#disposition-of-other-review-findings) records implemented fixes and intentional behavior.

## High priority

### H4 — A refund can overflow a nearly full wallet

[Wallet posting and settlement](../migrations/004_prepaid.sql#L102) use signed 64-bit TOMAN amounts. A top-up or positive adjustment can leave less headroom than the value of outstanding refundable messages. For example, a balance of 9,223,372,036,854,775,707 has room for only 100 TOMAN. A 300 TOMAN refund fails. The transaction rolls back both the refund and the status change. Repeated attempts can fail until the balance changes, and the message can reach manual review.

- **Exposure.** Very low at ordinary balances. Large erroneous administrative credits are the more plausible trigger.
- **Until fixed.** Check unusually large credits against the balance plus outstanding refundable charges. Pause additional credits on an affected wallet, investigate the original posting and use an audited correction only when justified. Check the message, ledger and reconciliation before issuing any manual credit. A pending automatic refund could still post.
- **Close when** balance-changing operations preserve refund capacity under concurrent credits and settlement, or a wider representation supports the full range throughout storage and APIs. Test near the limit with multiple outstanding refunds and verify each posts exactly once.

### H5 — Queuing can extend message validity

The [dispatch worker](../workers.go#L570) rejects locally expired messages but forwards the full original validity to Candoo. With a 60-second validity and 55 seconds spent in the queue, the provider can receive another 60 seconds. The [API contract](CONTRACT.md) documents this limitation. Zero selects the provider default. The admin login SMS uses a separate direct submission path and its own server-side challenge expiry.

- **Until fixed.** Enforce OTP expiration in the application that validates the code. Avoid promising a strict handset delivery deadline. Monitor queue age and suspend time-sensitive submissions during long delays.
- **Close when** each submission attempt calculates remaining validity from acceptance, accounts for provider precision and minimums, and expires and refunds unsent messages that cannot fit. Test a delayed send, a safe retry, subsecond remaining time, fully expired work and zero validity. Never turn a positive remainder into the provider default by rounding to zero.

### H6 — A stalled request can keep the admin screen visible

**Confirmed on desktop and mobile.** The [browser request helper](../web/console/app.js#L66) sets a busy flag and has no client-side deadline. The [screen lock](../web/console/app.js#L94) retries every second while a request or action is pending. If a response never arrives, records and form values can remain visible past the inactivity limit. A late successful response can restart the timer. The server continues to check expiry on subsequent requests. Server-side expiry cannot erase information already displayed.

- **Reproduction.** In an isolated browser fixture, sign in with synthetic data, display a private table, then hold the next list response beyond the idle timeout. In the review experiment the table remained visible at widths of 390 and 1440 pixels. The [normal browser suite](../scripts/test-panel-browser.py) exercises idle cleanup with completed requests and does not cover this failure.
- **Until fixed.** Lock the workstation before leaving it. Sign out and close all console tabs when finished. If a write hangs, check the audit trail and resulting state from a trusted session before retrying. Revoke a newly issued key if its value was lost. Read-only mode still displays private records.
- **Close when** the screen clears independently of request completion, pending actions and the browser's network timeout. Bound requests, reject late results after locking and respect the server's remaining lifetime. Test a stalled list, a pending write, a late response and a suspended tab returning after expiry at both widths. Verify that neither data nor the previous session reappears automatically and that an uncertain write is never resubmitted automatically.

## Medium priority

### M4 — Claim latency under a large backlog · unverified performance risk

The [claim query](../workers.go#L18) joins jobs, messages, routes and cooldowns, then orders by a conditional deadline, due time and message ID. Existing indexes may require a large scan or sort before the batch limit. A slow query can exceed the five-second claim context. No production-scale query plan has established the impact.

- **Until fixed.** Watch claim failures and overdue age. Benchmark representative due, delayed, paused and blocked jobs on a disposable database.
- **Close when** measured query plans and concurrent load tests show adequate margin under the timeout at target volume. Evaluate separate claim queries and indexes for submission and status scheduling.

### M6 — Request budgets are local to each process

[HTTP limits](../http.go) and [provider pacing](../candoo.go#L386) are process-local. Three replicas configured for 100 requests per second per key can admit roughly 300 in aggregate. Fresh lookups on different replicas can collectively exhaust the provider budget. Submission, status and inbound limits are separate. Migration 006 shares error cooldowns by credential version and operation across replicas. Those cooldowns do not enforce an aggregate quota.

- **Until fixed.** Enforce customer limits at a shared ingress, budget fresh reads across replicas, and reserve capacity for scheduled checks. Confirm whether Candoo combines operation quotas.
- **Close when** concurrent requests across replicas, restarts and leadership changes stay within agreed aggregate and per-account limits without starving settlement.

## Low priority

### L3 — A wallet adjustment cannot close a message dispute

An [administrative adjustment](../finance.go#L42) changes the balance independently of the message. It does not update the message refund amount or resolve manual review. Migration 006 deliberately preserves contradictory evidence across rechecks. A manual credit and a later automatic refund can both post if the original message is still eligible for settlement.

- **Until fixed.** Follow the [dispute runbook](prepaid-operations.md#cooldowns-and-disputed-outcomes). Record the evidence, message ID, original entry, correction ID and operator decision externally. Check pending jobs and previous corrections before crediting.
- **Close when** an audited, idempotent resolution handles confirmed delivery, failure and existing adjustments atomically, preserves evidence and prevents duplicate compensation.

### L4 — Release completeness depends on including new files

The current working tree contains uncommitted changes and new files. A successful local test does not show that the intended release revision includes those files.

- **Before release**, check the release diff for the Go sources and tests, embedded web assets, gateway migrations through 009, admin bootstrap and upgrades through 003, [deployment validator](../scripts/check-production-env.py), test scripts and updated runbooks. Exclude real environments, generated private proxy configuration, database dumps and canary records.
- **Close when** a clean checkout of the release revision passes the [local checks](VERIFICATION.md#repeating-local-checks), builds the deployment image and upgrades a populated disposable gateway and console. Exercise both an existing console and a new enrollment.

## Remaining release checks

The following checks need environment-specific evidence. Record the tested revision, environment, date and result without credentials or customer data. A local pass with simulated dependencies covers only the paths exercised.

| Area | Remaining risk and verification needed |
|---|---|
| Worker readiness and capacity | [Readiness](prepaid-operations.md#processing-readiness) measures aggregate processing. Progress for one provider can mask another's backlog. Rescheduling a status lookup can count as progress. Verify alerts for per-provider delays, overdue jobs, lost leadership, stale inbound checkpoints and interrupted settlement. Exercise failover, slow providers, cooldowns and a full delayed-check window at expected load. |
| Storage and recovery | The default host has one PostgreSQL database. The advisory lock needs a stable session. Avoid transaction pooling for that connection. Future checks, records and audit logs consume storage. Size the database guard, WAL, backup space and retention separately. Restore an encrypted backup, roles, secrets and the correlation sequence in isolation, prevent live sending and reconcile balances before reopening. |
| Provider evidence | Two earlier live messages reached handsets. The [last recorded provider result](VERIFICATION.md#interpreting-the-live-delivery-result) was pending. Confirm final settlement, real rejection and refund behavior, multi-account routing, archive semantics, rate limits and inbound replies. Coordinate unique correlation ranges. A lost response may require investigation. Never resend solely because a lookup returned `NOT FOUND`. |
| Inbound coverage | Only the environment account is polled. Other outbound credentials do not create inbox pollers. Check paging, timestamps, retention and late events outside the overlap with the [backfill and ownership procedure](inbound-operations.md). |
| Keys and enrollment | The first pepper verifier cannot establish which pepper historical keys used. Verify a known active key before migration and audit existing key scopes and role combinations. The provider master key and TOTP key require protected backups. No automated in-place rotation or lost-key recovery is supplied. Rehearse [TOTP recovery](administration.md#totp-key-verification-and-recovery) and provider key restoration. |
| Console and proxy | Verify TLS, HSTS, forwarded addresses, the shared browser origin, proxy log redaction and network isolation on the intended host. Exercise live admin OTP delivery, timeout handling, browser login, logout, cross-tab expiry, confirmations and accessibility. Run the [admin release checks](administration.md#remaining-limitations-and-release-gates) including an independent security review. |
| Deployment | Rehearse [coordinated upgrades](administration.md#upgrading-an-existing-console) and recovery with real containers. A stopped console does not participate in automatic validation or upgrades. On a legacy database the preflight defers seed authentication to the candidate image before shutdown. A later failure can leave services stopped. Verify the backup and recovery procedure before rollout. |
| Audit and monitoring | Configure protected off-host export, retention, alert routing and recovery drills. Verify detection of missing final audit events and exporter lag. Legacy CLI history lacks complete actor information. Restrict access to database and host logs. Test expensive console queries at production volume. |

See [console coverage and operator boundaries](administration.md#console-coverage-and-operator-boundaries) for features available only through the customer API, operator CLI or deployment procedures.

## Disposition of other review findings

| ID | Disposition through gateway 009 and administration 003 |
|---|---|
| H1 | Startup and admin commands validate the master key. Initial adoption authenticates historical versions. Rotation checks the current ciphertext. |
| H2 | Submission and status cooldowns are isolated by version and operation, shared across replicas. Aggregate pacing remains M6. |
| H3 | Rechecks preserve disputed settlements and manual review. Migration 006 restores flags where the conflict reason survived. Explicit dispute resolution remains L3. |
| M1 | Retained by contract. `delivered_at` records the first observed delivery and can survive a correction. Read current status and verification together. |
| M2 | Stored deadlines govern scheduled and fresh lookup expiry. Rows without a deadline use configured retention. |
| M3 | [Claims](../workers.go) lease only the leading credential version. An [integration test](../processing_test.go) holds six simulated providers open concurrently during both submission and status lookup and verifies settlement. Load-test many slow accounts before sizing batches. |
| M5 | [Admission](../processing.go) counts unsent jobs and due checks. Future checks still consume storage. Tests cover moving work into the future, making it due again, and the database size limit. |
| M7 | [Readiness](../processing.go) verifies current leadership and heartbeat freshness across replicas. Stalled submission or status work closes admission. Tests cover lock loss, stale heartbeats and separate progress timers. Monitor provider-specific delays and test failover under load. |
| M8 | [Explicit reactivation](prepaid-operations.md#reactivating-a-retired-provider-key) reuses the original version after checking ownership and decrypting the stored secret. Tests cover concurrent retries, stale replicas, damaged ciphertext and pinned lookups. |
| L1 | New reassignments share a single handoff timestamp. Historical periods were not rewritten. |
| L2 | Reconciliation now checks sequence continuity, debit linkage, financial review markers and refund eligibility. It detects discrepancies and performs no repairs. |

### Administration fixes verified locally

| Previous finding | Implemented behavior and remaining check |
|---|---|
| Incorrect TOTP key could leave the console healthy | [Key verification](../console_totp.go) checks the stored verifier at startup, enrollment and seed replacement. Health checks verify it again. Initial adoption checks every non-removed seed. Rehearse recovery with the actual backup procedure. |
| Deployment accepted malformed console configuration | [Preflight](../scripts/check-production-env.py) validates resolved values for a running console. The candidate runs a read-only database check before shutdown. Confirm real proxy and provider behavior in staging. |
| Authentication, permissions and sensitive writes | [Console integration tests](../console_test.go) cover concurrent verification, replay, scoped grants, confirmation binding, audit rollback, idempotency and partial batches. Review existing keys separately. H6 remains open even when server-side expiry succeeds. |
