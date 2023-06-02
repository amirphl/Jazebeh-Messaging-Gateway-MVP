# Customer wire contract and C++ replacement

The canonical runtime contract is `openapi-mvp.yaml` (OpenAPI 3.1.0), taken from the agreed Go MVP package based on the user's supplied API. The ten method/path pairs and operation IDs, scopes, message IDs, status enums, message field names, filters and pagination semantics are preserved. A relative `/v1` server is also listed so local Swagger UI does not default to the production hostname.

## Prepaid billing

Both account routes require `account:read`. The available and total balance are equal. Reserved funds are zero. Signed ledger amounts use integer TOMAN. The ledger is ordered newest first with a customer-bound cursor.

HTTP 202 commits the debit alongside the request. HTTP 402 rejects the whole request. An unset price returns 409. A missing or disabled sending route returns 503 `SENDING_UNAVAILABLE` without charging the wallet or creating messages. Replays preserve acceptance even after price changes. Historical messages are `unbilled`. New messages are `charged`, `refunded` or under `review`. See [settlement rules](prepaid-operations.md).

### Acceptance and recovery

| HTTP | Problem code | Client action |
|---|---|---|
| 402 | `INSUFFICIENT_BALANCE` | Fund the wallet and retry the same request. No partial acceptance. |
| 403 | `SENDER_NOT_ASSIGNED` | Verify line ownership and activity. |
| 409 | `PRICING_NOT_CONFIGURED` | Ask support to configure pricing. |
| 409 | `IDEMPOTENCY_CONFLICT` | Recover the original operation and payload for this key. |
| 409 | `DUPLICATE_CLIENT_MESSAGE_ID` | Find the existing message before sending again. |
| 422 | `AMOUNT_OVERFLOW` | Check price and quantity with support. |
| 503 | `SENDING_UNAVAILABLE` | Ask support to verify outbound activation. No charge for this rejected request. |
| 503 | `ADMISSION_CLOSED` | Wait for admission to reopen. Existing successful requests can still replay. |
| 503 | `ACCEPTANCE_UNCERTAIN`, `DATABASE_BUSY`, `DATABASE_UNAVAILABLE` | Back off and retry the original payload and key. Never assume a lost response means no charge. |

A successful `GET /v1/account/balance` response can look like this.

```json
{
  "currency": "TOMAN",
  "available_amount_toman": 73000,
  "reserved_amount_toman": 0,
  "total_amount_toman": 73000,
  "as_of": "2026-12-29T15:00:00Z"
}
```

`GET /v1/account/ledger` accepts `limit` from 1 to 1,000 (default 100) and `cursor`. Use the returned `next_cursor` until null. The response exposes entry and journal IDs, operation, signed amount, currency, posting time, balances, status and applicable references. The debit's `reference` is the internal send-request UUID. The refund's `reference` is the message UUID. Its `original_entry_id` identifies the debit. Match the message's `charge_entry_id` to the ledger's `entry_id`. Administrative metadata and provider credentials remain private.

### Report interpretation

Both detail and message reports expose `financial_state` and applicable `charge_entry_id`, `charged_amount_toman`, `refunded_amount_toman` and `status_finalized_at`. Stored detail includes verification state. Historical unbilled rows have no charge allocation. A fresh lookup displays a provisional provider observation alongside the stored financial information. It cannot change a charge, issue a refund or finalize a report.

| Summary fields | Meaning |
|---|---|
| `total_messages` | Accepted message rows in the selected cohort, including queued and historical rows |
| `provider_submitted`, `provider_accepted` | Rows with recorded submission or acceptance timestamps respectively. Submission is recorded before provider I/O and can include uncertain attempts. |
| `delivered`, `failed`, `blacklisted`, `rejected`, `pending` | Mutually exclusive current status counts, including provisional results. These five sum to the total. |
| `manual_review` | Rows with verification state `manual_review`. This overlaps the status counts and can include previously settled disputes. |
| `finalized`, `outstanding` | Rows with a finalization timestamp, and rows without one that are outside manual review, respectively |
| `charged_amount_toman`, `refunded_amount_toman`, `net_amount_toman` | Gross original charges, automatic refunds and their difference, grouped by message acceptance date. Top-ups and manual adjustments appear only in the ledger. |
| `delivery_percentage`, `failure_percentage` | Delivered share of finalized messages with a submission timestamp, and its complement. Both are null when that denominator is zero. |

For example, 100 submissions at 300 TOMAN each, with 90 finalized deliveries and ten finalized failures, yield the following total bucket.

```json
{
  "granularity": "total",
  "currency": "TOMAN",
  "buckets": [{
    "period_start": "2026-12-29T00:00:00Z",
    "total_messages": 100, "provider_submitted": 100, "provider_accepted": 100,
    "delivered": 90, "failed": 10, "blacklisted": 0, "rejected": 0, "pending": 0,
    "manual_review": 0, "finalized": 100, "outstanding": 0,
    "charged_amount_toman": 30000, "refunded_amount_toman": 3000, "net_amount_toman": 27000,
    "delivery_percentage": 90, "failure_percentage": 10
  }]
}
```

## Other important semantics

- `202` means the gateway committed the request, messages, and jobs in PostgreSQL. It does not mean Candoo accepted or the handset received the SMS.
- Batch creation is atomic. An invalid item, unavailable sender or duplicate client message ID prevents the entire batch from being accepted. Customer batches are at most 1,000 items; provider batches are at most 100. Limits may be lowered through configuration.
- `Idempotency-Key` is scoped to the customer, not the credential. Same canonical operation/payload returns the original acceptance data; different operation/payload returns 409. Field order, explicit default values and optional leading `+` do not affect the canonical hash. JSON object order may differ on replay because PostgreSQL stores the response as JSONB. Client message IDs are unique forever within a customer, including across requests. A new key for an existing client message ID receives 409.
- `X-Request-Id` response header identifies each transport request. Replayed acceptance JSON retains the first request's `request_id`. IDs are UUIDs; provider IDs remain internal `BIGINT` values and are never encoded as floating point.
- Reports use `[from,to)` UTC timestamps, current message states, and cursor pagination, no OFFSET. UTC calendar buckets start at midnight, Monday for weeks and first day for months. A total report has a single bucket even if empty; other granularities contain matching buckets only. The five current status counts add up to the total; pending includes every state other than delivered/failed/blacklisted/provider_rejected.
- Status can be provisional. The first terminal lookup after the configured delay is verified. Definitive submission rejections and proven non-transmissions settle immediately. `delivered_at` in stored detail records the first delivered observation persisted by the background worker (Candoo's supplied document does not establish a provider delivery timestamp), including after a later correction. An operator can request a recheck within active retention. An unknown submission is never resubmitted based on `NOT FOUND` alone.
- `POST /v1/messages/lookup` accepts at most 100 total `message_ids` and `client_message_ids` and queries Candoo for every matched submitted message before returning. If any matched message is unsubmitted or Candoo cannot provide a recognized fresh result for the full lookup, the request fails rather than falling back to stored statuses. The lookup is read-only. For a fresh delivered result, it returns the stored `delivered_at` when available, or the time of this lookup observation otherwise. IDs not matching the authenticated customer remain omitted. `GET /v1/messages/{message_id}` and report endpoints continue to return stored gateway state.
- The contract measures nonzero SMS validity from gateway acceptance. **Known limitation:** the gateway checks expiry before submission, then sends the original validity duration to Candoo. A message with 60 seconds of validity that spends 55 seconds queued gives Candoo another 60 seconds for delivery. An expired unsubmitted message becomes `failed` and is refunded if billed. Zero uses the provider default.
- Outbound `body` is omitted from reports by default. Inbound messages are scoped to a unique approved receiving-number owner at the recorded receipt time. Unknown owners are quarantined in the database, never returned to customers.
- Extra/missing JSON properties, invalid UTF-8, duplicate JSON object keys, unpaired surrogate escapes, explicit null for non-nullable inputs, invalid enums and invalid lengths are rejected. Integer fields should be encoded as integer literals. Lookup must contain a nonempty identifier list and no more than 100 total identifiers. Reports reject malformed and repeated query parameters.

## Generated contract

`make generate` or `go generate ./...` regenerates `routes_gen.go` and `models_gen.go` from the exact YAML. Both generated files are used by the running application; the former registers routes and required scopes, and the latter provides wire DTOs. This small project-specific generator avoids introducing a runtime OpenAPI validation framework. A pinned optional `make sdk` invokes upstream oapi-codegen for additional Go models/client generation; this optional path was not run in the build environment. The generator is intentionally limited to the schemas in this contract. A new unsupported schema must fail generation and be implemented deliberately. The API handlers perform explicit validation and semantic checks. `make check-contract` verifies regeneration, local `$ref`s, and golden wire responses against JSON Schema 2020-12. `make verify` additionally runs Go vet, race tests and the build.

When replacing Go with C++, retain the contract, test fixtures and canonical idempotency semantics. Stop old workers before new workers take over, migrate API-key digests and pepper, customer and sender IDs, accepted response snapshots, message/provider identifiers, correlation sequence, unresolved submission attempts, status history, inbound ownership/checkpoints, wallets, ledger sequences, allocations, price periods, encrypted versions and assignment history. Preserve the master key separately and reconcile all wallets before reopening admission. Never allow two independent provider send rate limiters to operate against the same queue. Validate counts and cross-tenant access before switching Nginx.
