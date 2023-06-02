# Gateway 1.1 known issues and release checks

Reviewed 30 December 2026 against the working tree through [migration 006](../migrations/006_provider_safety.sql). IDs retain the original review priorities. This is a source review. The [verification record](VERIFICATION.md) identifies which scenarios were exercised.

**Two high-priority defects remain.** H4 affects refunds near the integer limit. H5 affects time-sensitive messages whenever the gateway queues them. For multiple replicas, review M6 and M7 before relying on aggregate rate limits or automatic failover.

## High priority

### H4 — A refund can overflow a nearly full wallet

[Wallet posting and settlement](../migrations/004_prepaid.sql#L102) use signed 64-bit TOMAN amounts. A top-up or positive adjustment can leave less headroom than the value of outstanding refundable messages. For example, a balance of 9,223,372,036,854,775,707 has room for only 100 TOMAN. A 300 TOMAN refund fails. The transaction rolls back both the refund and the status change. Repeated attempts can fail until the balance changes, and the message can reach manual review.

- **Exposure.** Very low at ordinary balances. Large erroneous administrative credits are the more plausible trigger.
- **Until fixed.** Check unusually large credits against the balance plus outstanding refundable charges. Pause additional credits on an affected wallet, investigate the original posting and use an audited correction only when justified. Check the message, ledger and reconciliation before issuing any manual credit. A pending automatic refund could still post.
- **Close when** balance-changing operations preserve refund capacity under concurrent credits and settlement, or a wider representation supports the full range throughout storage and APIs. Test near the limit with multiple outstanding refunds and verify each posts exactly once.

### H5 — Queuing can extend message validity

The [dispatch worker](../workers.go#L485) rejects locally expired messages but forwards the full original validity to Candoo. With a 60-second validity and 55 seconds spent in the queue, the provider can receive another 60 seconds. The [API contract](CONTRACT.md) documents this limitation. Zero selects the provider default.

- **Until fixed.** Enforce OTP expiration in the application that validates the code. Avoid promising a strict handset delivery deadline. Monitor queue age and suspend time-sensitive submissions during long delays.
- **Close when** each submission attempt calculates remaining validity from acceptance, accounts for provider precision and minimums, and expires and refunds unsent messages that cannot fit. Test a delayed send, a safe retry, subsecond remaining time, fully expired work and zero validity. Never turn a positive remainder into the provider default by rounding to zero.

## Medium priority

### M3 — Mixed-credential batches can outlive their leases · partially mitigated

[Submission](../workers.go#L485) and [status](../workers.go#L544) workers claim jobs together and process version groups sequentially. Many credentials or slow responses can exhaust the lease for later groups. Dispatch checks lease margin and claim ownership. Status workers now bound permit waits and defer groups with insufficient time. Earlier groups can still delay later work, wasting claims and reducing the time left for verification.

- **Until fixed.** Track oldest due jobs and remaining status windows. Reduce batch sizes when a batch spans many credentials. Measure throughput after tuning.
- **Close when** a many-account test with slow responses demonstrates bounded waiting, no dispatch from stale claims and timely settlement. Evaluate claiming by version or renewing leases with the current claim token.

### M4 — Claim latency under a large backlog · unverified performance risk

The [claim query](../workers.go#L18) joins jobs, messages, routes and cooldowns, then orders by a conditional deadline, due time and message ID. Existing indexes may require a large scan or sort before the batch limit. A slow query can exceed the five-second claim context. No production-scale query plan has established the impact.

- **Until fixed.** Watch claim failures and overdue age. Benchmark representative due, delayed, paused and blocked jobs on a disposable database.
- **Close when** measured query plans and concurrent load tests show adequate margin under the timeout at target volume. Evaluate separate claim queries and indexes for submission and status scheduling.

### M5 — Scheduled checks share the admission limit with unsent work

[Admission](../workers.go#L431) counts every job. At the default 18-hour delay, 100 submissions per second generate about 6.48 million waiting jobs before retries. The one-million default threshold corresponds to about 15.4 sustained submissions per second. Admission can close while dispatch is healthy. Periodic sampling can also overshoot the threshold. Additional replicas share this queue.

- **Until fixed.** Use the [capacity estimates](prepaid-gateway.md#capacity-and-limitations), include retries, and provision database storage, WAL and lookup capacity before increasing limits.
- **Close when** admission distinguishes delayed checks from unsent backlog while bounding total storage. Exercise a full delay window, a provider outage and backlog recovery at the target rate.

### M6 — Request budgets are local to each process

[HTTP limits](../http.go) and [provider pacing](../candoo.go#L386) are process-local. Three replicas configured for 100 requests per second per key can admit roughly 300 in aggregate. Fresh lookups on different replicas can collectively exhaust the provider budget. Submission, status and inbound limits are separate. Migration 006 shares error cooldowns by credential version and operation across replicas. Those cooldowns do not enforce an aggregate quota.

- **Until fixed.** Enforce customer limits at a shared ingress, budget fresh reads across replicas, and reserve capacity for scheduled checks. Confirm whether Candoo combines operation quotas.
- **Close when** concurrent requests across replicas, restarts and leadership changes stay within agreed aggregate and per-account limits without starving settlement.

### M7 — Healthy HTTP replicas can mask stalled processing

[Health checks](../http.go#L174) check database connectivity and a local liveness flag. A healthy standby can return success when no [leader](../main.go#L106) is processing jobs. A leader can hold its lock while provider work stalls. New requests may still be accepted and charged.

- **Until fixed.** Monitor leadership, actual submission and settlement progress, oldest due jobs, and approaching deadlines independently of HTTP health. If processing stalls, set `ADMISSION_CLOSED=true` on all replicas and restart with the updated configuration. Keep recovery and settlement running where safe.
- **Close when** external monitoring detects leader loss and a stalled leader while healthy standbys continue serving reads. Test leader termination and database session loss under load, then verify queue recovery, attempts, balances and refunds.

### M8 — Previously retired provider secrets cannot be reactivated

[Fingerprint uniqueness](../migrations/004_prepaid.sql#L8) covers retired versions. [Rotation](../credentials.go#L86) inserts a new row when the current secret changes. Rotating A → B → A therefore fails and rolls back, leaving B current. Restoring A in the environment can also prevent startup.

- **Until fixed.** Keep the current working secret available and use a previously unused replacement for rotation. Coordinate environment updates across replicas. Preserve retired versions for pinned lookups. Never remove the uniqueness constraint to force rollback.
- **Close when** an explicit audited reactivation can restore a version of the same credential, reject cross-credential reuse and preserve outstanding lookups. Test stale replica configuration and simultaneous rotations.

## Low priority

### L3 — A wallet adjustment cannot close a message dispute

An [administrative adjustment](../finance.go#L42) changes the balance independently of the message. It does not update the message refund amount or resolve manual review. Migration 006 deliberately preserves contradictory evidence across rechecks. A manual credit and a later automatic refund can both post if the original message is still eligible for settlement.

- **Until fixed.** Follow the [dispute runbook](prepaid-operations.md#cooldowns-and-disputed-outcomes). Record the evidence, message ID, original entry, correction ID and operator decision externally. Check pending jobs and previous corrections before crediting.
- **Close when** an audited, idempotent resolution handles confirmed delivery, failure and existing adjustments atomically, preserves evidence and prevents duplicate compensation.

### L4 — Release completeness depends on including new files

This is a packaging check. At review time Git listed new sources, tests, documentation and migrations as untracked. Local tests can pass with files absent from a release commit.

- **Before release**, verify the release revision includes `credentials.go`, `finance.go`, `finance_test.go`, migrations 004–006, both prepaid guides and this register. Exclude environment secrets and private canary records.
- **Close when** a clean checkout of the intended revision passes the [native verification suite](VERIFICATION.md) and upgrades a populated disposable database through 006.

## Other operational limits and verification gaps

- **Availability.** The default single-host deployment has one PostgreSQL database. Replicas add HTTP capacity and one elected worker group. Database failover, backup restoration, multi-process failover under load and production throughput need separate validation. The advisory lock needs a stable database session. A transaction-pooling proxy cannot guarantee that session.
- **Provider evidence.** Both live test messages reached the handsets. The last recorded live provider result was pending. Final settlement, real failures and refunds, real multi-account routing and inbound replies remain unverified. A lost send response can require manual investigation. Never infer permission to resend from `NOT FOUND`. Exact handset delivery time and exactly-once delivery are unavailable.
- **Inbound coverage.** Only the environment account is polled. Other outbound credentials do not create inbox pollers. Late records outside the overlap or unstable provider pagination can require [backfill and ownership checks](inbound-operations.md).
- **Credential recovery.** No in-place master-key replacement tool exists. Back up the original key separately, test restoration and preserve retired provider versions. The verifier detects mismatches but cannot recover lost keys. Coordinate unique provider correlation ranges with other clients using the same account.
- **Retention and monitoring.** Historical messages, financial records and audit data accumulate. Plan disk growth, external monitoring and restore drills. See the [operating guide](prepaid-operations.md) and [verification limitations](VERIFICATION.md#intentional-simplifications--outstanding-limitations).

## Disposition of other review findings

| ID | Disposition through migration 006 |
|---|---|
| H1 | Startup and admin commands validate the master key. Initial adoption authenticates historical versions. Rotation checks the current ciphertext. |
| H2 | Submission and status cooldowns are isolated by version and operation, shared across replicas. Aggregate pacing remains M6. |
| H3 | Rechecks preserve disputed settlements and manual review. Migration 006 restores flags where the conflict reason survived. Explicit dispute resolution remains L3. |
| M1 | Retained by contract. `delivered_at` records the first observed delivery and can survive a correction. Read current status and verification together. |
| M2 | Stored deadlines govern scheduled and fresh lookup expiry. Rows without a deadline use configured retention. |
| L1 | New reassignments share a single handoff timestamp. Historical periods were not rewritten. |
| L2 | Reconciliation now checks sequence continuity, debit linkage, financial review markers and refund eligibility. It detects discrepancies and performs no repairs. |
