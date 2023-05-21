# Customer wire contract and C++ replacement

The canonical runtime contract is `openapi-mvp.yaml` (OpenAPI 3.1.0), taken from the agreed Go MVP package based on the user's supplied API. The ten method/path pairs and operation IDs, scopes, message IDs, status enums, message field names, filters and pagination semantics are preserved. A relative `/v1` server is also listed so local Swagger UI does not default to the production hostname.

## Finance exception (intentional)

- `GET /v1/account/balance` and `GET /v1/account/ledger`: authorized callers receive HTTP 501 with `application/problem+json` and `code=FINANCE_DISABLED`.
- Required `financial_state` values are `review` as a compatibility placeholder only, not a financial assessment or an indication of a charge. Optional monetary fields are omitted. `currency=TOMAN` on summary reports is a compatibility field only.
- No wallet reservation or 402 is performed. The API contract is amended to describe this. The future C++ service can restore financial processing without changing non-financial routes; this remains a documented behavioral change.

## Other important semantics

- `202` means the gateway committed the request, messages, and jobs in PostgreSQL. It does not mean Candoo accepted or the handset received the SMS.
- Batch creation is atomic. An invalid item, unavailable sender or duplicate client message ID prevents the entire batch from being accepted. Customer batches are at most 1,000 items; provider batches are at most 100. Limits may be lowered through configuration.
- `Idempotency-Key` is scoped to the customer, not the credential. Same canonical operation/payload returns the original acceptance data; different operation/payload returns 409. Field order, explicit default values and optional leading `+` do not affect the canonical hash. JSON object order may differ on replay because PostgreSQL stores the response as JSONB. Client message IDs are unique forever within a customer, including across requests. A new key for an existing client message ID receives 409.
- `X-Request-Id` response header identifies each transport request. Replayed acceptance JSON retains the first request's `request_id`. IDs are UUIDs; provider IDs remain internal `BIGINT` values and are never encoded as floating point.
- Reports use `[from,to)` UTC timestamps, current message states, and cursor pagination, no OFFSET. UTC calendar buckets start at midnight, Monday for weeks and first day for months. A total report has a single bucket even if empty; other granularities contain matching buckets only. All status counts add up to the total; pending includes every state other than delivered/failed/blacklisted/provider_rejected.
- Status can be provisional. A terminal observation is verified only after the configured age and a matching observation. `delivered_at` records the first local delivered observation (Candoo's supplied document does not establish a provider delivery timestamp), including after a later correction. Admin can request a later recheck. An unknown submission is never resubmitted based on `NOT FOUND` alone.
- A nonzero delivery validity period is enforced from the original acceptance time. An expired unsubmitted message becomes `failed` with `verification_state=manual_review` and is never sent; zero retains the provider-default behavior.
- Outbound `body` is omitted from reports by default. Inbound messages are scoped to a unique approved receiving-number owner at the recorded receipt time. Unknown owners are quarantined in the database, never returned to customers.
- Extra/missing JSON properties, invalid UTF-8, duplicate JSON object keys, unpaired surrogate escapes, explicit null for non-nullable inputs, invalid enums and invalid lengths are rejected. Integer fields should be encoded as integer literals. Lookup must contain a nonempty ID list. Reports reject malformed and repeated query parameters.

## Generated contract

`make generate` or `go generate ./...` regenerates `routes_gen.go` and `models_gen.go` from the exact YAML. Both generated files are used by the running application; the former registers routes and required scopes, and the latter provides wire DTOs. This small project-specific generator avoids introducing a runtime OpenAPI validation framework. A pinned optional `make sdk` invokes upstream oapi-codegen for additional Go models/client generation; this optional path was not run in the build environment. The generator is intentionally limited to the schemas in this contract. A new unsupported schema must fail generation and be implemented deliberately. The API handlers perform explicit validation and semantic checks. `make check-contract` verifies regeneration, local `$ref`s, and golden wire responses against JSON Schema 2020-12. `make verify` additionally runs Go vet, race tests and the build.

When replacing Go with C++, retain the contract, test fixtures and canonical idempotency semantics. Stop old workers before new workers take over, migrate API-key digests and pepper, customer and sender IDs, accepted response snapshots, message/provider identifiers, correlation sequence, unresolved submission attempts, status history and inbound ownership/checkpoints. Never allow two independent provider send rate limiters to operate against the same queue. Validate counts and cross-tenant access before switching Nginx.
