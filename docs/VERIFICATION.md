# Verification status and release gates

The repository includes Go source, SQL migrations, Docker and Compose configuration, generated contract bindings, the optional administration console and test code. Review [open high-priority defects](KNOWN-ISSUES.md#high-priority) and [remaining release checks](KNOWN-ISSUES.md#remaining-release-checks) before rollout. Earlier live observations apply only to the configurations described below.

## December 29–30, 2026 verification of 1.1

The following work ran locally with native Go and PostgreSQL. No production migration or deployment was performed. The live test used a loopback-only build, a private database and an approved line. Test customer credit was internal TOMAN accounting. Candoo account credit was checked separately. No secrets, telephone numbers, message contents or private record identifiers are required to reproduce these checks.

| Test | Result and boundary |
|---|---|
| Automated checks | `make verify` passed with a disposable `TEST_DATABASE_URL`, including contract regeneration checks, vet, race tests, PostgreSQL tests and build. Six Python unit tests and shell syntax checks passed during implementation. |
| Upgrade | A populated pre-billing schema retained the original acceptance response and queued status work. Settling a historical failure produced no retroactive refund. Migration 005 preserved both live submissions' pinned versions and left the previously unassigned test customer without an outbound route. |
| Concurrency | With 30,000 TOMAN at 300 per message, 200 concurrent requests produced exactly 100 acceptances and 100 insufficient-balance errors. The final balance was zero. Tests covered idempotent top-ups, immutable records, cursor isolation and stale job claims. |
| Mock provider | Two customers used distinct credentials. The test exercised HTTP 429 with `Retry-After`, a partial lookup, reassignment, disabling and restart. Only the missing item retried after a partial result. Four messages generated four submissions. Two deliveries kept their charges. Two failures returned 300 each after a price increase to 500. Both wallets reconciled. This exercise preceded removal of fallback. |
| Exclusive routing | The subsequent PostgreSQL suite tested unassigned single and batch rejection, exclusive assignment of the imported credential, a stale claim after reassignment, paused work, successful replay after unassignment, and historical lookups after rotation. Configuration tests covered outbound operation without an environment key. |
| Real Candoo | An empty wallet received HTTP 402 with no posting. A 600 TOMAN test credit covered two messages at 300 each. The same batch was replayed with matching IDs. There was one debit of 600 and one provider submission attempt per message. Candoo accepted both. The recipient confirmed both handset deliveries. |
| Reports and financial checks | Verified message report and ledger pagination, cross-route cursor rejection, both message allocations linked to the single debit, all four summary granularities, zero remaining balance and successful reconciliation. |

### Migration 006 regression coverage

Native tests use a disposable PostgreSQL cluster and mock provider. They cover adoption of an existing vault, wrong or missing master keys, private rotation rejection, non-overlapping credential handoff, isolated submission failures, shared status cooldowns across two worker objects, expiry during a cooldown, repeated conflicting rechecks, retention changes and detection of a missing financial review flag. These tests do not simulate process failover under load or send live SMS.

### Gateway 009 and administration 003 regression coverage

The following checks ran locally against the working tree. These changes have not been deployed to production.

| Check | Evidence and limits |
|---|---|
| Gateway readiness and admission | [PostgreSQL tests](../postgres_test.go) terminated the lock-owning backend, acquired a replacement lock and checked the old heartbeat, stale timestamps, separate submission and status stalls, restoration of progress, admission thresholds and the database-size guard. Timers were advanced using test data. Multi-process failover under sustained load remains unverified. |
| Mixed-provider jobs | [Six simulated providers](../processing_test.go) held calls open until independent workers reached each stage. All six messages settled. This tests lease isolation with controlled responses. It does not measure production throughput. |
| Retired credentials | [Regression tests](../provider_reactivation_test.go) covered concurrent retries, ownership, unreadable ciphertext, audit records, pinned historical versions and stale environment settings. Verify actual provider acceptance independently. |
| Console authentication and authorization | [Integration tests](../console_test.go) and [operator checks](../scripts/test-panel.sh) exercised first enrollment, legacy seed verification, key mismatches, restricted roles, OTP replay, concurrent verification, confirmations, audit rollback and bulk outcomes. The SMS sender was simulated. |
| Deployment | [Deployment tests](../scripts/test-panel-deploy.sh) covered invalid settings and wrong verifiers, failure before shutdown, stopped and running consoles and failed health checks. The configuration parser and PostgreSQL verifier query were also exercised locally. Container lifecycle commands were simulated. |
| Browser | [Chromium fixtures](../scripts/test-panel-browser.py) passed at 390 and 1440 pixels for ordinary idle cleanup, one-time key handling and the reactivation form. A separate experiment held a list request open and reproduced [H6](KNOWN-ISSUES.md#h6--a-stalled-request-can-keep-the-admin-screen-visible) at both widths. The passing suite does not exercise that condition. |

### Interpreting the live delivery result

The December 29 sends used the environment credential before migration 005. The temporary test settings shortened the initial check to 45 seconds and the pending interval to 30 seconds. Both active Candoo endpoints, `/api/v3.0.1/get-status-customer-id` and `/api/v3.0.1/get-status`, returned HTTP 200 with matching IDs and numeric `status` equal to 2. At the last recorded live check the gateway correctly counted two pending, zero finalized, 600 TOMAN charged and zero refunded. The delivery percentage was null. Handset receipt and provider confirmation are separate observations.

The test gateway was returned to status-only operation with normal timing. The recorded next checks were due around December 30 at 09:26 UTC (12:56 Tehran time), with retention deadlines around 15:26 UTC. These are scheduled times, not evidence that checks ran. Final provider settlement, real failures and refunds, real multi-account routing, inbound replies, multi-process failover under load and production throughput remain unverified in this session. Use [existing-message diagnostics](prepaid-operations.md#existing-message-diagnostics) before considering another billable run.

### Repeating local checks

Use a disposable database separate from any running gateway. Worker advisory locks are database-wide and two schemas in the same database still compete for leadership. The commands below use the repository test suites. The live test and custom two-account mock exercise were separate manual runs. No new SMS is needed for these checks.

```sh
# Export TEST_DATABASE_URL for a disposable database first.
test -n "$TEST_DATABASE_URL" && make verify
python3 -m unittest discover -s tests
bash -n scripts/test-local.sh
bash -n scripts/deploy-production.sh
sh -n scripts/init-env.sh
git diff --check
```

For the console and worker checks, use an unprivileged user with PostgreSQL 18 tools and `btree_gist`. The panel script creates a private cluster with two disposable databases. It also runs deployment simulations. Set `CHECK_REAL_COMPOSE=1` to parse the synthetic configuration using the installed Docker Compose CLI. The browser fixture requires Chromium. Never point `PANEL_FRESH_CLUSTER_URL` at a shared database.

```sh
CHECK_REAL_COMPOSE=1 bash scripts/test-panel.sh
CHROME=/path/to/chromium python3 scripts/test-panel-browser.py
```

## Earlier MVP verification record

These earlier results describe the original build environment. Repeat image, vulnerability and restore checks against the release candidate.

- Go 1.27.4 executed `make verify`: real Fiber/pgx dependency resolution, contract checks, `go vet`, race-enabled tests and a full build. `make offline-test` also passes.
- `govulncheck` v1.11.0 reported no vulnerabilities in the application dependency graph.
- Python scripts validated all local OpenAPI references, all ten operation/scope bindings, reproducibility of the 21 generated transport DTOs, and nine golden JSON responses using JSON Schema 2020-12.
- `go.sum` and indirect module requirements are checked in. Docker builds use `-mod=readonly`; the Go 1.27.5/Alpine 3.25 builder, Alpine 3.23.8 runtime, Swagger UI 5.32.15 and PostgreSQL 18.7/Alpine 3.25 images are pinned by digest.
- The complete runtime image builds successfully and runs as the non-root `jazebeh` user. `./scripts/test-in-docker.sh` passes against disposable PostgreSQL 18.7, including migration replay, tenant isolation, concurrent idempotency, atomic batches, reports, inbound deduplication/quarantine, validity expiry, submission recovery, late corrections and Fiber routing/error contracts.
- A disposable live-service smoke test passed for admin provisioning, health/OpenAPI/Swagger, acceptance/detail, real socket-level 413 problem JSON, restart with queued work, mock Candoo submission/status, summary counts, log redaction, and custom-format `pg_dump`/`pg_restore` into a separate database.
- YAML and shell syntax checks pass. The disposable Docker/PostgreSQL integration command is `./scripts/test-in-docker.sh`; proxy environments can forward `HTTP_PROXY`/`HTTPS_PROXY` and optionally set `DOCKER_BUILD_NETWORK=host` for a loopback-only host proxy.

The supplied Candoo API document establishes the documented send/status paths, status codes, limits and inbound API, but does not show a complete delivery-status response example, exact archive-by-customerId path, guaranteed provider idempotency, inbound filter ordering or confirmed timestamp timezone. The mock tests are evidence of adapter logic only, not a provider conformance certificate. Before enabling live sending, use the actual Candoo sandbox to validate the response shape, active/archived status IDs and date, rate limits, credentials, sender numbers and inbound paging/timezone. Do not guess missing provider contracts. The app deliberately refuses to construct an archive-by-customerId URL until an operator supplies a confirmed pattern.

## Production profile comparison

On December 30, 2026 a local comparison exercised [the single-gateway profile](../deploy/production.yaml) with disposable PostgreSQL 18.7 databases on temporary memory-backed storage and a loopback-only gateway. Each run submitted 100 prepaid batches of 100 short messages to one funded customer over five seconds. The offered rate was 2,000 messages per second. Outbound dispatch was disabled. Separately, 12,000 historical status jobs became due about half a second into the run. A local mock returned delivered after 250 ms per lookup with a test-only limit of 100 requests per second and batches of up to 100 IDs.

| Pool maximum / status workers | Accepted batches per run | Acceptance p95 in two runs | Elapsed from load start until all checks cleared |
|---|---|---|---|
| 40 / 4 | 100 of 100 | 12.8 ms, 15.5 ms | 10.55 s, 10.57 s |
| 56 / 8 | 100 of 100 | 13.9 ms, 13.3 ms | 5.87 s, 5.95 s |

Both profiles passed the final health and wallet reconciliation checks. An earlier unpaced stress run produced many unsuccessful requests on both profiles. It did not capture individual HTTP codes. Keep ingress limits enabled and monitor 429 and 503 separately.

The measured improvement was in processing delayed status checks. The experiment did not isolate the effect of pool size or saturate the new pool. It excluded live sends, large bodies, report scans, Nginx, production disk latency and a full retention window. Repeat with representative traffic on an isolated staging host. Monitor pool waits, oldest due jobs by provider, RSS, WAL growth and upstream throttling before increasing limits.

## Release checklist

Review [H4–H6](KNOWN-ISSUES.md#high-priority) for the capabilities being enabled. Verify the [admin release gates](administration.md#remaining-limitations-and-release-gates) before exposing the console. Record the revision and results from staging, including any unresolved limitations.

1. Run `go mod tidy`, `make check-contract`, `go vet ./...`, `go test -race ./...`, `go build ./...` using the pinned dependencies; run `govulncheck ./...` with a current installed scanner. Commit generated module checksums and verify clean regeneration.
2. Start the two containers with sending/status/inbound disabled. Confirm migrations, non-superuser DB app role, health, API key issuance, sender and provider assignments, pricing, funding, Swagger UI and OpenAPI download.
3. Run `TEST_DATABASE_URL` integration suite against a disposable PostgreSQL database. The suite creates an isolated schema and drops that schema on completion; it tests migration replay, tenant authentication/scopes, atomic batch acceptance, concurrent idempotency, sender ownership, report pagination, summary counts, inbound deduplication/quarantine, unknown submission recovery, wallet concurrency, refunds, versioned routing and Fiber adaptor path handling.
4. Exercise a local mock provider. Test a clean restart with queued messages, provider rejection, lost response, limits and late observations. Test a backup restore in a separate database. Use the actual Candoo sandbox for a small real canary only after verifying the provider contract and setting contracted limits.
5. Measure performance on the actual 12 GB / 24+ core server using durable database commits. Initial targets: 2,000 messages/s for batches of 100–1,000; p95 acceptance <=100 ms for 100 items and <=250 ms for 1,000; p95 single-message read <=50 ms; indexed report page <=250 ms. These are engineering goals, not measured guarantees. Check both direct gateway and Nginx paths. Measure mixed tenants, concurrent status/inbound/report workloads, CPU/RSS, PostgreSQL/WAL/SSD space, pool wait, queue age and failures. Increase load progressively and publish a measured safe limit with headroom. No live Candoo load test without explicit authorization.
6. Configure `MAX_DATABASE_BYTES` and a queue high-water mark with adequate physical disk/WAL headroom. Run `scripts/check-capacity.sh` periodically and expand storage; the database-size guard does not measure free physical space or WAL consumption. Data is retained indefinitely, so this is a capacity requirement, not an archival policy.

## Intentional simplifications / outstanding limitations

Review the [known issues and release checks](KNOWN-ISSUES.md) for current risks, workarounds and acceptance criteria.

- Single-host Compose deployment; no HA, Sentry, Kafka, Redis, distributed limiter, webhooks, WebSockets, messenger, archive storage or production monitoring stack. PostgreSQL owns all durable queue state.
- Requests use a generated route/scope manifest and generated DTOs via a small Python build-time generator rather than mandatory upstream Fiber-specific oapi-codegen handlers. This is an explicit implementation choice, documented in `CONTRACT.md`.
- Use Fiber v3's net/http adaptor to isolate the portable handler boundary. Direct native Fiber handlers may be benchmarked later; no throughput claim is based on framework microbenchmarks.
- A bounded worker poll interval provides batching/coalescing. No separate in-memory batch dispatcher. Rate limits govern local submission starts; network delivery timing and provider-side behavior cannot be guaranteed. Limits reset on process restart and each pacer waits one full rate window before its first call; the advisory lock limits background processing to one leader while other HTTP replicas can serve requests. This does not provide database failover. Provider ambiguity is intentionally conservative.
- Provider rate limits are independent send messages/s, send requests/s, status requests/s and inbound requests/s. If Candoo contracts a combined cap, reserve headroom across these or add a shared provider-wide cap before production.
- On initial migration the provider correlation sequence is seeded into a large positive range (or a reserved operator-supplied starting value); use a dedicated Candoo account or confirm non-overlapping `customerId` ranges across any other clients of the same provider account. Random seeding is not a contractual guarantee against collisions in unrelated systems. Never reset that sequence on restart or migration.
- Inbound polling uses time windows with overlap and deduplication; completeness is conditional on the provider returning stable pages and retaining data. Late records outside the overlap may require a deliberate operator backfill. Owner reassignment is not automated, to prevent disclosure of historical incoming SMS to the wrong tenant.
- Verified final statuses stop automatic polling; use the local admin status-recheck operation to refresh a known correction. Exact provider delivery time is not documented, so local observation time is used.
- No unconditional throughput, uptime, exactly-once handset delivery or server/disk-loss guarantee is asserted. A lost provider response may require manual resolution; a durable accepted message is retained rather than blindly resent.
