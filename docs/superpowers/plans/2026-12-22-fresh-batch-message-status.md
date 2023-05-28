# Fresh Batch Message Status Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `POST /v1/messages/lookup` return statuses freshly obtained from Candoo for every matched submitted message, never stale database statuses.

**Architecture:** Keep the existing batch API and response shape. Resolve messages within the authenticated tenant, group and chunk provider status queries using existing active/archive rules and the shared status pacer, then overlay only recognized fresh observations onto returned details. Fail the complete request if any matched message cannot be freshly checked.

**Tech Stack:** Go, net/http, PostgreSQL/pgx, existing Candoo provider adapter, OpenAPI 3.1 YAML, Go tests.

**Spec:** `docs/superpowers/specs/2026-12-22-fresh-batch-message-status-design.md`

## Global Constraints

- Limit each request to at most 100 total identifiers across `message_ids` and `client_message_ids`.
- Never substitute the stored status when a message has not been submitted, Candoo is unavailable, or Candoo omits or returns an unrecognized status.
- Preserve tenant scoping, existing POST path, and existing request/response shapes.
- Respect active/archive provider lookup selection, configured status batch limits, and shared status rate limiter.
- Preserve existing omission of identifiers that do not match tenant-owned messages.
- Fresh batch lookup requires `CANDOO_STATUS_ENABLED` and configured provider status rate.

## Review Focus

- Mixed ID arrays exceeding 100 combined identifiers: pin acceptance at 100 and rejection at 101.
- Tenant isolation and unowned/missing IDs: prove no cross-tenant record is returned or queried.
- Candoo returns a newer state than PostgreSQL: prove response uses provider state and not the stored state.
- Candoo errors, missing rows, `NOT FOUND`, or unknown status codes: prove the request errors rather than returning stale or partial details.
- Unsubmitted and archived messages: prove unsubmitted rows fail fresh lookup, and old rows use the same archive selection as the worker or fail if no archive lookup is configured.

---

### Task 1: Bound and document batch lookup requests

**Files:**
- Modify: `http.go`
- Modify: `openapi-mvp.yaml`
- Modify: `core_test.go`
- Modify: `docs/CONTRACT.md`

**Interfaces:**
- Produce `parseLookupRequest([]byte) (Lookup, error)` for strict JSON validation of both ID arrays and the combined maximum of 100.
- Keep `Lookup` DTO and route unchanged.

- [x] **Step 1: Write failing parser tests**

Add tests proving 100 combined identifiers are accepted and 101 combined identifiers are rejected, including a mixed `message_ids` / `client_message_ids` payload.

- [x] **Step 2: Run the tests and verify the 101-item case fails**

Run: `go test -run 'TestLookupRequestLimit' ./...`
Expected: FAIL because the combined limit is not enforced yet.

- [x] **Step 3: Implement `parseLookupRequest` and use it in `API.lookup`**

Keep the existing JSON strictness and unknown-property validation. Reject the combined identifier count above 100. Set both OpenAPI `maxItems` values to 100 and document live-status/error behavior.

- [x] **Step 4: Run the targeted tests**

Run: `go test -run 'TestLookupRequestLimit' ./...`
Expected: PASS for the 100 and 101 identifier cases.

### Task 2: Return fresh provider status for matched submitted messages

**Files:**
- Modify: `http.go`
- Modify: `reports.go`
- Modify: `workers.go`
- Modify: `postgres_test.go`
- Modify: `docs/CONTRACT.md`

**Interfaces:**
- Add an internal status-target record containing `Detail`, provider correlation ID, optional provider message ID, and submitted timestamp.
- Add `Store.lookupStatusTargets(ctx, tenant, lookup)`, preserving tenant-scoped matching and existing output order.
- Add a worker/provider method that groups targets by active/archive query, chunks each group by `StatusBatch`, and consumes the shared `Workers.status` pacer before every Candoo call.
- Keep the public `MessageLookupResponse` shape unchanged; overwrite `status`, `verification_state`, and `last_status_at` from fresh provider observations before encoding.

- [x] **Step 1: Add failing integration tests**

Extend `TestPostgresGateway` with an injected fake provider and prove:
  - a provider `DELIVERED` observation overrides a stored nonterminal status;
  - a provider request error and an incomplete/unknown observation return an error response instead of cached details;
  - a matched but unsubmitted message fails the lookup;
  - an old message uses archive-by-message-ID lookup when possible, and fails if no supported archive route is configured;
  - disabled provider status checking fails without calling the provider;
  - IDs from another tenant remain omitted and do not reach the provider.

- [x] **Step 2: Run the focused integration test and verify it fails**

Run: `go test -run '^TestPostgresGateway$' -count=1 -v`
Expected: FAIL on stale status or missing fresh-provider behavior (requires `TEST_DATABASE_URL`).

- [x] **Step 3: Load tenant-scoped provider query targets**

Implement `Store.lookupStatusTargets` using the existing lookup filters and detail fields, plus the provider correlation/message IDs and submission time. Reject matched rows without `submitted_at` before making provider calls.

- [x] **Step 4: Implement bounded fresh provider lookup**

Group targets using the same 48-hour active/archive selection as `Workers.statusLoop`. Use provider message IDs for archive lookups when available; otherwise require the configured archive-by-correlation path. Chunk by `Config.StatusBatch`, call the shared status pacer, and fail the whole lookup on a provider error, missing/invalid observation, `NOT FOUND`, or unmapped status.

- [x] **Step 5: Overlay fresh observations and handle failures**

Use `mapStatus` to normalize each recognized provider status. Set returned verification to `provisional` and `last_status_at` to the check time. Return no cached or partial response if any matched row could not be refreshed. Return a clear service error when status checking is disabled or its rate is unavailable.

- [x] **Step 6: Run the focused integration test**

Run: `go test -run '^TestPostgresGateway$' -count=1 -v`
Expected: PASS for fresh-status override, no-stale failure behavior, tenant isolation, and unsubmitted messages.

### Task 3: Verify API contract and project tests

**Files:**
- Modify: `openapi-mvp.yaml`
- Modify: `docs/CONTRACT.md`
- Modify: `README.md`

- [x] **Step 1: Document the fresh lookup contract and example**

Explain that `POST /v1/messages/lookup` queries Candoo, uses up to 100 combined identifiers, and can fail rather than return stale data. Clarify that single-message GET and reports remain stored-state reads.

- [x] **Step 2: Run contract validation**

Run: `make check-contract`
Expected: PASS with generated routes/models unchanged unless the canonical schema requires regeneration.

- [x] **Step 3: Run all Go tests and static checks**

Run: `go test ./... && go vet ./...`
Expected: PASS; if PostgreSQL integration is not configured, its test reports skipped.
