# Jazebeh Messaging Gateway 1.1

Jazebeh is a prepaid multi-customer SMS gateway for Candoo. The default Compose deployment runs one Go application and one PostgreSQL database. PostgreSQL stores the queue, financial ledger and routing state. The existing Nginx remains under your control. An [optional admin console](docs/administration.md) runs separately. This is source code, not a prebuilt image. Review [open defects and operational risks](docs/KNOWN-ISSUES.md) and [verification and release gates](docs/VERIFICATION.md) before enabling real sending or exposing the console.

```text
Customers -- HTTPS / X-API-Key --> your existing Nginx
                                      |
                       127.0.0.1:8080 (host)
                                      |
                   +------------------+------------------+
                   | Docker Compose                      |
                   | Go / Fiber v3 <--> PostgreSQL 18    |
                   | API + workers       durable queue   |
                   +----------|--------------------------+
                              | HTTPS (Candoo API)
```

**Before upgrading**, read [prepaid operations](docs/prepaid-operations.md). Preserve any existing master key. Every outbound customer needs an active sender, an exclusive enabled provider credential, a configured price and sufficient funds. Migration 005 removes the shared fallback.

- [Known issues and release checks](docs/KNOWN-ISSUES.md) lists open defects, operational workarounds and verification criteria.
- [Engineering reference](docs/prepaid-gateway.md) covers routing, the Candoo status and refund table, wallet guarantees and queue sizing.
- [Verification record](docs/VERIFICATION.md) separates local live delivery, mock results and outstanding checks.
- [Customer API in English](docs/customer-api-guide.md) · [راهنمای فارسی](docs/customer-api-guide.fa.md) · [Wire contract](docs/CONTRACT.md)
- [Native local testing without Compose](docs/prepaid-operations.md#native-local-testing)

## 1. Start locally or on your server

Requirements: Docker Engine with Docker Compose v2, OpenSSL, adequate SSD space, internet access for initial image/module downloads. For native development: Go 1.27, PostgreSQL, Python 3 and the development dependencies in `scripts/requirements-dev.txt`.

```sh
./scripts/init-env.sh
docker compose up -d --build
docker compose ps
docker compose logs -f app
```

`init-env.sh` creates two mode-600 secret files without overwriting existing ones. PostgreSQL initializes a separate, non-superuser `jazebeh_app` database owner and a bootstrap/backup administrator. The app applies numbered embedded SQL migrations under a PostgreSQL advisory lock at startup. The database is on a named volume and has no published host port. App port 8080 is published only on host loopback. `docker compose down` preserves the data volume; **never run `docker compose down -v` on production data**. The first dependency-enabled build downloads modules and builds the pinned Swagger assets; see `docs/VERIFICATION.md` for checksums and verification limitations.

To use a loopback HTTP proxy for the image build only, run `env HTTP_PROXY=http://127.0.0.1:12334 HTTPS_PROXY=http://127.0.0.1:12334 docker compose build`, then start with `docker compose up -d --no-build`. Compose passes these as build arguments only; they are not added to the app runtime environment.

```sh
curl -fsS http://127.0.0.1:8080/health
curl -fsS http://127.0.0.1:8080/openapi.yaml
```

Swagger UI: `http://127.0.0.1:8080/docs/` or `https://api.jazebeh.ir/docs/` after your Nginx is configured. The runtime binary embeds the API contract and (when built by the Dockerfile) the Swagger assets. The two containers use separate backend/egress networks; provider traffic is outbound HTTPS. Do not expose PostgreSQL or the app's upstream port directly to the internet. Nginx should terminate TLS, set a suitable upstream timeout, support the 8 MiB request body limit, and overwrite `X-Real-IP` with a trusted client address rather than forwarding arbitrary input. Set `TRUSTED_PROXY_CIDRS` to the actual Nginx-to-app peer address/CIDR observed from Docker (not an arbitrary public network). Leave it empty to rate-limit by socket peer until configured. No Nginx configuration is changed by this project.

## 2. Create customers, keys and approved senders

Every outbound customer needs an explicitly assigned, enabled provider credential. Run `./jazebeh admin provider-key-list` and set `PROVIDER_KEY_ID` to an available UUID. The entry labelled `global` is the environment credential and can only be assigned to one customer. See [credential registration and transfers](docs/prepaid-operations.md#private-credentials).

For inbound SMS, follow the [customer setup and inbound verification runbook](docs/inbound-operations.md).

For a new database, configure the environment key before startup or [register a dedicated key](docs/prepaid-operations.md#private-credentials) before running the examples. Choose an enabled credential with no current owner.

The local admin CLI uses the same binary and database. The gateway exposes no administration routes. For the separate, opt-in bilingual console, see the [administration runbook](docs/administration.md). Customer IDs are UUIDs; sender IDs are opaque stable strings. The CLI outputs IDs to stdout, and only `key-issue` displays the new plaintext key (once). Never put the key into a URL or commit it to source control.

```sh
# Capture the UUID, then issue a scoped credential.
CUSTOMER=$(docker compose exec -T app /app/jazebeh admin customer-create --name 'Customer A')
docker compose exec -T app /app/jazebeh admin provider-key-assign --customer "$CUSTOMER" --key "$PROVIDER_KEY_ID" --actor demo
docker compose exec -T app /app/jazebeh admin customer-price-set --customer "$CUSTOMER" --amount 300 --actor demo
docker compose exec -T app /app/jazebeh admin wallet-topup --customer "$CUSTOMER" --amount 30000 --actor demo --reason 'Development credit' --idempotency-key demo-credit-001
docker compose exec -T app /app/jazebeh admin key-issue --customer "$CUSTOMER"

# Replace this illustrative sender number with a real Candoo-approved number.
SENDER=$(docker compose exec -T app /app/jazebeh admin sender-create \
  --number 982142750000 --label 'Service line')
docker compose exec -T app /app/jazebeh admin sender-assign \
  --customer "$CUSTOMER" --sender "$SENDER"
```

By default a key has all six documented scopes. To issue a send-only credential, use `--scopes messages:send`; use `--expires 2027-01-01T00:00:00Z` (or any future RFC3339 timestamp) for optional expiration. Customers can have multiple gateway authentication keys. Each customer can have only one outbound provider credential at a time. Repeat the commands for the next customer, with their own sender assignments. Every assignment includes inbound receipt. A customer retains access to messages received during each of its ownership periods, including replies imported after transfer. Use `sender-reassign --sender ID --from-customer OLD_UUID --customer NEW_UUID` for an atomic handoff, or `sender-unassign` to leave the line unowned.

Before upgrading a database that allowed shared senders, use this query to identify conflicting owners. Resolve each conflict with the approved owner before migration. The migration stops if any conflicts remain.

```sql
SELECT sender_id, array_agg(customer_id ORDER BY customer_id) AS owners
FROM customer_senders
WHERE enabled OR inbound_enabled
GROUP BY sender_id
HAVING count(*) > 1;
```

Other CLI commands (all after `docker compose exec -T app /app/jazebeh admin`):

| Command | Arguments / behavior |
|---|---|
| `customer-list` | List customers |
| `customer-disable`, `customer-enable` | `--customer UUID` |
| `key-list` | `--customer UUID`; no plaintext keys |
| `key-revoke` | `--key KEY_UUID`; blocks subsequent authentication |
| `sender-list` | List configured sender numbers |
| `sender-assignments` | `--customer UUID`; lists each assignment period, including repeated ownership |
| `sender-reassign` | `--sender ID --from-customer OLD_UUID --customer NEW_UUID`; transfers inbound and outbound ownership at one timestamp |
| `sender-unassign` | `--customer UUID --sender ID`; ends the current ownership period |
| `sender-disable`, `sender-enable` | `--sender ID` |
| `unknown-list` | List unresolved/manual-review message IDs and provider correlation IDs |
| `status-recheck` | `--message UUID`; schedules status lookup, never resends; safe to retry, active checks continue unchanged |
| `provider-balance` | Check Candoo credit for `--key UUID` or the environment account when omitted |
| `provider-key-create`, `provider-key-list`, `provider-key-rotate`, `provider-key-reactivate` | Register, list, rotate or [restore a retired provider key](docs/prepaid-operations.md#reactivating-a-retired-provider-key). Read secrets from protected standard input. |
| `provider-key-assign`, `provider-key-unassign`, `provider-key-reassign` | Manage exclusive outbound ownership |
| `provider-key-enable`, `provider-key-disable` | Resume or pause new dispatch decisions |
| `customer-price-set`, `customer-price-show` | Configure or inspect the current unit price in TOMAN |
| `wallet-topup`, `wallet-adjust` | Post an idempotent credit or signed correction |
| `wallet-balance`, `wallet-ledger`, `wallet-reconcile` | Inspect an account or audit financial consistency across all customers |
| `message-review` | Inspect one message, its charge and provider observations |

See [operator commands and examples](docs/prepaid-operations.md#administration) for flags and safeguards.

Administrative mutations are recorded in the database audit table. Disabling a customer/key/sender blocks new acceptance and access as applicable; already committed outbound work remains queued. Use `CANDOO_SEND_ENABLED=false` and restart the app to stop initiating new provider submissions. Do not delete accepted rows to cancel a send.

## 3. Customer API example

Set your issued API key in a shell variable without committing it. `read -rs` works in Bash; use your shell's equivalent secure prompt.

```bash
read -rs -p 'Customer API key: ' API_KEY; echo
BASE=http://127.0.0.1:8080/v1

curl -sS -X POST "$BASE/messages" \
  -H "X-API-Key: $API_KEY" \
  -H 'Idempotency-Key: demo-send-00000001' \
  -H 'Content-Type: application/json' \
  -d "{\"client_message_id\":\"demo-1\",\"sender_id\":\"$SENDER\",\"recipient\":\"989121234567\",\"body\":\"Local test only\",\"message_type\":\"informational\"}"
```

With the prerequisites above, HTTP 202 means the database committed the full charge and queued the messages. With provider sending disabled, work stays queued and remains subject to validity expiry. Use a disposable development database when experimenting. Do not enable real sending on a database with synthetic test messages pending. Retries with the same idempotency key and equivalent request return the original result. A reused key with a different payload returns 409. The customer should store the returned UUID and use `GET /v1/messages/{message_id}`. See `openapi-mvp.yaml` for all request and response schemas, error codes, scopes and examples.

`POST /v1/messages/lookup` returns fresh Candoo statuses rather than the stored snapshot: it accepts up to 100 total `message_ids` and `client_message_ids`, queries Candoo for every matched, submitted message, and returns an error instead of stale or partial data if any requested message cannot be freshly checked. Requesting a message that has not yet been submitted fails with `MESSAGE_NOT_SUBMITTED`; provider-side unavailability or unconfigured archive lookups return `503`. `GET /v1/messages/{message_id}` and the report endpoints continue to return stored gateway state.

| Method | Path (relative to `/v1`) | Scope |
|---|---|---|
| POST | `/messages` | messages:send |
| POST | `/messages/batch` | messages:send |
| GET | `/messages/{message_id}` | messages:read |
| POST | `/messages/lookup` | messages:read |
| GET | `/senders` | senders:read |
| GET | `/reports/messages` | reports:read |
| GET | `/reports/summary` | reports:read |
| GET | `/inbound-messages` | inbound:read |
| GET | `/account/balance` | account:read |
| GET | `/account/ledger` | account:read |

For report calls, use required `from` and `to` RFC3339 timestamps; for summary also provide `granularity=day|week|month|total`. For example:

```bash
curl -sS -G "$BASE/reports/summary" -H "X-API-Key: $API_KEY" \
  --data-urlencode 'from=2026-01-01T00:00:00Z' \
  --data-urlencode 'to=2027-01-01T00:00:00Z' \
  --data-urlencode 'granularity=total'
```

Use a current date range when testing actual data. For pagination, pass `next_cursor` unchanged, preserving filters. `include_body=true` includes body text only on the owning tenant's authorized report. The API never exposes Candoo's API key or another tenant's messages. The gateway charges the entire request at acceptance and returns HTTP 402 if funds are insufficient. See [wallet and provider administration](docs/prepaid-operations.md). See [contract notes](docs/CONTRACT.md).

### fish shell local canary

Fish uses `set NAME (command)` instead of `NAME=$(command)`, and `"$TEST_ID-idempotency"` instead of `"${TEST_ID}-idempotency"`. Do not echo the resulting API key. If a key is exposed, revoke it with `key-revoke` and issue a replacement.

```fish
set CUSTOMER (docker compose exec -T app /app/jazebeh admin customer-create --name 'Local test')
docker compose exec -T app /app/jazebeh admin provider-key-assign --customer "$CUSTOMER" --key "$PROVIDER_KEY_ID" --actor demo
docker compose exec -T app /app/jazebeh admin customer-price-set --customer "$CUSTOMER" --amount 300 --actor demo
docker compose exec -T app /app/jazebeh admin wallet-topup --customer "$CUSTOMER" --amount 30000 --actor demo --reason 'Development credit' --idempotency-key demo-credit-001
set KEY_OUTPUT (docker compose exec -T app /app/jazebeh admin key-issue --customer "$CUSTOMER" --scopes messages:send,messages:read,senders:read,reports:read)
set KEY_ID (printf '%s\n' $KEY_OUTPUT | sed -n 's/^key_id=//p')
set CUSTOMER_API_KEY (printf '%s\n' $KEY_OUTPUT | sed -n 's/^api_key=//p')
set -e KEY_OUTPUT

# Replace this with the approved Candoo service number.
set SENDER (docker compose exec -T app /app/jazebeh admin sender-create --number 982142750000 --label 'Local test sender')
docker compose exec -T app /app/jazebeh admin sender-assign --customer "$CUSTOMER" --sender "$SENDER"

set BASE 'http://127.0.0.1:8080/v1'
set RECIPIENT '989121234567' # Replace with a phone you control.
set TEST_ID "preflight-"(date -u +%Y%m%dT%H%M%SZ)
set IDEMPOTENCY_KEY "$TEST_ID-idempotency"

curl -fsS "$BASE/senders" -H "X-API-Key: $CUSTOMER_API_KEY" | python3 -m json.tool

function submit_canary
  curl -fsS -X POST "$BASE/messages" \
    -H "X-API-Key: $CUSTOMER_API_KEY" \
    -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
    -H 'Content-Type: application/json' \
    --data-binary "{\"client_message_id\":\"$TEST_ID\",\"sender_id\":\"$SENDER\",\"recipient\":\"$RECIPIENT\",\"body\":\"Jazebeh local pre-production test\",\"message_type\":\"informational\",\"delivery_options\":{\"retry_count\":0,\"validity_period_seconds\":3600}}"
end

# With sending enabled, this submits one real SMS. With sending disabled, it only queues.
set RESPONSE (submit_canary)
printf '%s\n' "$RESPONSE" | python3 -m json.tool
set MESSAGE_ID (printf '%s\n' "$RESPONSE" | python3 -c 'import json,sys; print(json.load(sys.stdin)["message"]["message_id"])')

for i in (seq 1 24)
  set DETAIL (curl -fsS "$BASE/messages/$MESSAGE_ID" -H "X-API-Key: $CUSTOMER_API_KEY")
  set STATE (printf '%s\n' "$DETAIL" | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])')
  set VERIFICATION (printf '%s\n' "$DETAIL" | python3 -c 'import json,sys; print(json.load(sys.stdin)["verification_state"])')
  echo "$STATE ($VERIFICATION)"
  if contains -- "$STATE" delivered failed blacklisted provider_rejected manual_review
    break
  end
  sleep 5
end

# Replaying the identical request returns the original UUID without another provider submission.
set REPLAY (submit_canary)
set REPLAY_ID (printf '%s\n' "$REPLAY" | python3 -c 'import json,sys; print(json.load(sys.stdin)["message"]["message_id"])')
test "$REPLAY_ID" = "$MESSAGE_ID"; and echo 'Idempotent replay passed'

set FROM (python3 -c 'from datetime import datetime, timedelta, timezone; print((datetime.now(timezone.utc) - timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
set TO (python3 -c 'from datetime import datetime, timedelta, timezone; print((datetime.now(timezone.utc) + timedelta(days=1)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
curl -fsS -G "$BASE/reports/summary" -H "X-API-Key: $CUSTOMER_API_KEY" \
  --data-urlencode "from=$FROM" --data-urlencode "to=$TO" \
  --data-urlencode 'granularity=total' | python3 -m json.tool

# Inspect or recheck an ambiguous result; status-recheck never resends.
docker compose exec -T app /app/jazebeh admin unknown-list
docker compose exec -T app /app/jazebeh admin status-recheck --message "$MESSAGE_ID"
```

To poll a single canary message by the UUID printed by `production-canary.py`, run:

```sh
python3 scripts/check_message_status.py "$MESSAGE_ID" \
  --base https://api.jazebeh.ir \
  --interval-seconds 10 \
  --timeout-seconds 900
```

Set `MESSAGE_ID` to the UUID printed for that message.
Stored results generally update after 18 hours. Use fresh lookup for immediate diagnostics. The script prompts for the customer API key without displaying it, polls immediately and then every 10 seconds, and stops on a terminal status or timeout. It exits successfully only when the status is `delivered`; a rejection, review state, or timeout exits nonzero. The key needs the `messages:read` scope. For local testing, omit `--base` to use `http://127.0.0.1:8080`.

To stop new provider submissions, set `CANDOO_SEND_ENABLED=false` in `.env.app` and recreate the app as shown below. Keep `CANDOO_STATUS_ENABLED=true` to continue reconciliation.

## 4. Enable Candoo safely

For the status table and configurable 18-hour check, see [delivery rules](docs/prepaid-gateway.md#candoo-status-reference).

The original provider document is `IT.WI.04.02`, supplied by the owner. The service uses `/api/v3.0.1/send`, active status by customerId (and messageId for the adapter), archived status by messageId/date, inbound messages and account balance. Each outbound provider message has a persistent numeric correlation ID. A separate configured Candoo account is strongly preferred; if other systems share the account, coordinate a non-overlapping `customerId` range. The `CANDOO_CORRELATION_START` setting applies only during the first migration; `0` chooses a large random initial range. Preserve the sequence on backup/restore and future migration.

Before enabling provider traffic, edit `.env.app` securely and verify:

- `CANDOO_BASE_URL`: the exact approved endpoint origin, HTTPS.
- `CANDOO_API_KEY`: optional environment credential for exclusive assignment, required for inbound polling. Never share with customers.
- `CANDOO_MESSAGES_PER_SECOND` and `CANDOO_REQUESTS_PER_SECOND`: confirmed contracted send limits, both required and strictly positive when enabled. No guessed production values are supplied.
- `CANDOO_STATUS_REQUESTS_PER_SECOND`, `CANDOO_INBOUND_REQUESTS_PER_SECOND`: confirmed separate limits before enabling the respective jobs; reserve headroom if Candoo imposes an overall cap.
- `CANDOO_TIMEZONE`: confirmed archive/date and inbound timestamp timezone, proposed `Asia/Tehran` until verified.
- `CANDOO_ARCHIVE_CUSTOMER_PATH`: exact confirmed archive-by-customerId path template containing `{date}`; leave empty if unconfirmed. Such ambiguous records remain available for manual review instead of guessing an endpoint.
- `INBOUND_START_AT`: an explicit RFC3339 timestamp for the initial inbound sync. Start after verified ownership assignment, or establish historical ownership before import. The persisted checkpoint is not reset when the environment changes.

Enable status and inbound as needed, and only after sandbox confirmation set `CANDOO_SEND_ENABLED=true`. Recreate the application container to pick up environment changes:

```sh
docker compose up -d --no-deps --force-recreate app
```

The provider rate limit is independent of ingress. Send batches are at most 100 and no larger than the configured messages-per-second cap. Each provider pacer waits one full rate window after process startup. Timeouts after possible transmission, partial/missing responses, unknown HTTP/provider errors and restarts in `submitting` become reconciliation jobs. The app only retries automatically when the transport indicates a safe pre-transmission failure, using bounded exponential backoff and jitter; PostgreSQL shares cooldowns across replicas for each credential version and operation, honoring a valid provider `Retry-After`. It never uses `NOT FOUND` as permission to resend. Unsubmitted messages whose nonzero validity period has elapsed fail locally and receive a refund if billed. No automatic provider failover. Provider semantics must still be verified with actual sandbox responses.

## 5. Runtime and performance

The design uses durable PostgreSQL commits, unique tenant/idempotency and client-message constraints, `pgxpool`, binary COPY for message and queue inserts in a single transaction, a batched SQL claim/attempt-recording operation, `FOR UPDATE SKIP LOCKED`, bounded worker goroutines, a reused HTTP client, short transactions, keyset report pagination and a report concurrency cap. Authentication hashes high-entropy keys with HMAC-SHA256 and the server pepper; rotate by issuing a new key and revoking the old one. Keep the pepper stable and back it up separately. No plaintext API keys or SMS body content is logged.

The [production Compose profile](deploy/production.yaml) targets one gateway on the documented 12 GB RAM / 24+ core server. Its environment entries take precedence over the same names in `.env.app`.

| Resource | Production setting |
|---|---:|
| PostgreSQL container memory limit | 8 GiB |
| Application memory limit | 2 GiB |
| Host/Nginx/reserve | approximately 2 GiB |
| PostgreSQL shared_buffers | 2 GiB |
| PostgreSQL effective_cache_size | 5 GiB (planner hint) |
| PostgreSQL max_connections | 80 |
| pgxpool maximum/minimum | 56 / 8 |
| Submit/status workers | 16 / 8 |
| Concurrent large acceptance handlers / reports | 32 / 4 |
| Fiber max concurrent connections | 64 (configurable) |
| Customer / provider batch max | 1,000 / 100 |
| Queue polling interval | 100 ms |
| Initial status delay / retention | 18 hours / 24 hours |
| Go soft memory target | 1400 MiB |

The gateway pool can serve 32 simultaneous submission handlers with up to 24 more connections for workers, reads, reports and maintenance. These slots are shared. The separate leader session and optional console pool bring the planned maximum to 62 of 80 connections. Leave the remainder for PostgreSQL reserved slots, operators, migrations and monitoring. Recalculate this budget before adding replicas. Keep HTTP concurrency bounded because Fiber can buffer 8 MiB per connection before the submission handler limit applies.

Eight status workers can overlap slow provider calls. They share the configured request rate. Check the [local comparison](docs/VERIFICATION.md#production-profile-comparison) and validate the profile using representative traffic and storage before increasing concurrency. CPU is not hard-pinned. At low traffic, the queue polling interval is the batching window; it is configurable. An advisory lock elects one worker leader. All HTTP replicas can accept requests. Ingress and fresh lookup limits are local to each process. The initial throughput goal is 2,000 accepted messages/second for batches; no guarantee is claimed without real benchmarks.

Gateway migration 009 adds [shared processing readiness](docs/prepaid-operations.md#processing-readiness). Leader loss or stalled submission or status processing makes `/health` return 503 and closes new admission. `MAX_PENDING_JOBS` counts submissions and due checks. Future checks count toward `MAX_DATABASE_BYTES`. The queue high-water check is periodic, not a transactional hard quota; it can overshoot briefly by concurrent accepts. Set `MAX_PENDING_JOBS` and `MAX_DATABASE_BYTES` to keep safe headroom. Admission closure rejects new messages with 503 but permits idempotent replays. The physical disk/WAL budget remains an operator responsibility. Do not disable PostgreSQL `fsync`, `synchronous_commit` or full-page writes to improve benchmark scores.

## 6. Development and verification

```sh
python3 -m pip install -r scripts/requirements-dev.txt
# In a network-enabled Go 1.27 environment:
go mod tidy
make generate
make verify
```

The generator produces actual Go wire DTOs and route/scope bindings from the exact OpenAPI YAML. No runtime Python or YAML library is required. Optional upstream Go SDK generation: `make sdk` (not required to build the service; generation needs the external pinned oapi-codegen module). Use `make check-contract` to validate regeneration and golden fixtures. `make offline-test` runs the dependency-free test subset with the installed compiler. `go test ./...` skips actual DB integration unless `TEST_DATABASE_URL` is explicitly supplied.

For a Docker-only integration test, run `./scripts/test-in-docker.sh`. It builds the test target, starts a uniquely named disposable PostgreSQL container on an isolated network, runs the full Go tests against it, and removes only those temporary resources. It does not access the production Compose database.

For a comprehensive local canary, use `scripts/test-local.sh` with a running, fully configured app and an approved Candoo sender. The script exits on the first error with step, line, command, and response details. It runs project verification, checks every public route, and sends exactly three real SMS messages (one single and one two-item batch), then checks delivery, idempotent replay, tenant isolation, scopes, reports, and pagination. Generated API keys are revoked on exit; database records are retained. Actual inbound synchronization still requires a separate SMS to the service number.

```sh
# Replace both numbers, and run only after confirming the recipient and three-message canary.
env TEST_RECIPIENT=989121234567 \
  TEST_SENDER_NUMBER=982142750000 \
  TEST_PROVIDER_KEY_ID="$PROVIDER_KEY_ID" \
  CONFIRM_REAL_SMS=I_OWN_THE_RECIPIENT \
  bash scripts/test-local.sh
```

The default app container is `jazebeh-host-test`; set `TEST_CONTAINER=jazebeh-go-mvp-app-1` for an ordinary Compose run. Set `RUN_PROJECT_TESTS=0` to repeat only the live canary without rerunning native and disposable integration tests. The script uses configured `HTTP_PROXY`/`HTTPS_PROXY` values, auto-detects `http://127.0.0.1:12334` when reachable, and uses host networking for Docker builds that need a loopback proxy. These values are passed only as Docker build arguments; app runtimes must use direct provider networking and disposable test runtimes explicitly clear proxy variables. Local API requests always bypass proxies. Use `bash scripts/test-local.sh --help` for all inputs.

By default, the live canary succeeds when Candoo has accepted all three messages, even if some remain `delivery_pending` after the polling window. Set `REQUIRE_DELIVERED=1` to require handset delivery instead. Increase `POLL_ATTEMPTS` for a longer delivery window. A rerun creates three new messages; check pending records before repeating a real canary.

For native integration, use an isolated disposable PostgreSQL database and set `TEST_DATABASE_URL` to a PostgreSQL URL whose role can create/drop a test schema. Do not point tests at production. The suite can run with your installed Go toolchain and a local test DB or with the Docker builder image attached to the Compose backend network; no additional running production services are required:

```sh
# On a development database only; supply real disposable credentials privately.
export TEST_DATABASE_URL='postgres://test_user:test_password@127.0.0.1:5432/jazebeh_test?sslmode=disable'
make integration
```

For a local mock provider, run `go run ./cmd/mock-candoo` (default loopback `18081`); use `ALLOW_INSECURE_PROVIDER_HTTP=true` and a reachable local test address. From inside Docker, localhost means the app container, not the host; arrange an explicitly local development network/host gateway or run the mock in a test container on that network. Configure the mock only for disposable test data. `go run ./cmd/loadtest -confirm-mock -sender "$SENDER" -batch 100 -workers 8 -duration 1m` uses a loopback gateway and `LOADTEST_API_KEY` from the environment. It records accepted messages/s, failed requests and p50/p95/p99 latency. It refuses to run without explicit mock/disabled-send confirmation and a loopback URL. Do not benchmark live Candoo. Test additional mixes and longer runs as described in `IMPLEMENTATION-SPEC.md` and `docs/VERIFICATION.md`.

## 7. Backup and operations

```sh
./scripts/backup.sh
./scripts/check-capacity.sh
# Follow logs (structured JSON, no provider credentials):
docker compose logs --tail 200 app
```

`backup.sh` produces a custom-format PostgreSQL dump plus SHA-256 checksum. Encrypt and copy it off-host together with separately protected `.env.app`/`.env.db` and configuration. Practice restoring to a **separate disposable database** with `pg_restore --exit-on-error --no-owner` under the appropriate database role; do not overwrite production to test restore. Ensure the provider correlation sequence and all idempotency/queue records survive. For upgrades, retain the named volume, take a backup, build the new image and coordinate the gateway and any running console with the deployment script. No blue-green deployment or staging stack is included. `docker compose stats` or `docker stats --no-stream` and PostgreSQL volume size checks are manual capacity tools; no monitoring services are installed.

All message, attempt, status-history, inbound, idempotency and audit records are retained; completed queue entries alone are removed. Schedule disk checks and expand storage. Candoo's archived status endpoint is separate from application data archival (application archiving is deferred). Keep sending disabled or set `ADMISSION_CLOSED=true` if the safe database size is reached; never prune customer data without a verified archive plan.

## 8. Production deployment

For an existing production gateway at `60c8bd0` with migrations 001–003, follow the [prepaid and console upgrade runbook](docs/upgrade-from-60c8bd0.md) before deploying. It covers the closed migration, exclusive provider assignments, wallet funding, canary and recovery.

On the Linux production host, use `/srv/Jazebeh-Messaging-Gateway-MVP` or set `PROJECT_DIR` to the checkout. Initialize secrets once with `./scripts/init-env.sh`; it refuses to overwrite existing files. Keep `.env.app` and `.env.db` at mode 600. Set a nonzero `MAX_DATABASE_BYTES` and a queue limit appropriate for the shared disk, including headroom for PostgreSQL WAL, backups, Docker images and other containers. Set Candoo credentials and confirmed rates before enabling provider jobs. Set `TRUSTED_PROXY_CIDRS` to the observed Nginx peer when available; an empty value rate-limits by socket peer. Provider sending and inbound synchronization each require an additional explicit confirmation when enabled.

Run the read-only preflight first:

```sh
cd /srv/Jazebeh-Messaging-Gateway-MVP
bash scripts/deploy-production.sh --check
```

Then deploy with an explicit confirmation:

```sh
CONFIRM_PRODUCTION=DEPLOY_JAZEBEH bash scripts/deploy-production.sh
# Add CONFIRM_LIVE_SEND=YES if CANDOO_SEND_ENABLED=true.
# Add CONFIRM_INBOUND=YES if CANDOO_INBOUND_ENABLED=true.
```

The script serializes deployments for the Compose project, checks memory, Docker and backup filesystem space, builds the image, and starts the database without recreating an existing container. For a running console it validates the resolved settings and runs the new image’s read-only `admin-check` before stopping either service. It stops any running console before stopping the gateway, takes a checksummed backup, applies gateway migrations, checks the provider if enabled and waits for gateway health. If the console was running, it then applies privileged console upgrades, recreates the console and checks its health. A stopped or absent console stays offline. See [console release and recovery](docs/administration.md#upgrading-an-existing-console). Expect an interruption during upgrades. A failure after the app stops can leave it stopped; inspect the reported step and backup before retrying. It never runs `compose down`, deletes volumes, edits Nginx, or intentionally changes other projects. `--check` does not run a deployment. Use the same project name for custom deployments by exporting `COMPOSE_PROJECT_NAME` before operational commands. Changing PostgreSQL configuration or image requires a separate planned database restart; this script deliberately does not recreate an existing database container.

Use the [production settings](#5-runtime-and-performance) via the deployment script. A plain `docker compose up` omits the production overrides. Preserve the contracted provider rates and set a host-specific database size limit in `.env.app`. Compose limits PostgreSQL to 8 GiB and the app to 2 GiB; these are limits rather than reserved memory or CPU. The initial preflight requires 10 GiB available RAM; when this project's database is already running it requires 2 GiB available, because existing database usage is already reflected in that measurement. It requires 20 GiB free on each checked filesystem by default. These checks are snapshots, not guarantees against later disk or memory exhaustion; monitor host and container usage, retained backups, and PostgreSQL WAL. Provider rates must come from the Candoo contract.

The app is published only at `http://127.0.0.1:8080`; configure the existing Nginx to proxy to that loopback upstream. No Nginx configuration is changed by the script. For an initial deployment, keep provider features disabled and verify provider behavior in the sandbox before a real canary. Re-run the deployment script with the relevant confirmation after changing `.env.app`. A local backup is not disaster recovery: copy encrypted backups and separately protected secrets off-host, and test restoration on a separate database.

### Deploying when Docker Hub is unavailable

If the build reports a certificate for an unrelated domain, keep TLS verification enabled. Check the registry DNS, routing, firewall and [Docker daemon proxy](https://docs.docker.com/engine/daemon/proxy/) with the host operator. Build arguments only help commands inside the build. The Dockerfile uses BuildKit's built-in frontend, but uncached base images still require a working registry connection. The build runs before service shutdown, backup and migration. Check the running gateway with `curl --noproxy '*' -fsS http://127.0.0.1:8080/health`.

For an existing installation with the database image already on the host, build on a trusted machine with working registry access. Get the target platform on production with `docker version --format '{{.Server.Os}}/{{.Server.Arch}}'`. Use a clean checkout of the exact reviewed release. Run the following in Bash on the builder, substituting the actual target platform. Keep archives outside the build context.

```bash
(
  set -euo pipefail
  umask 077
  revision=$(git rev-parse HEAD)
  platform=linux/amd64
  out=$(mktemp -d)
  image="jazebeh-gateway-mvp:$revision"
  git archive "$revision" | docker build --platform "$platform" --provenance=false \
    --label "org.opencontainers.image.revision=$revision" --build-arg HTTP_PROXY --build-arg HTTPS_PROXY \
    -t "$image" -
  docker image inspect --format '{{.Id}}' "$image"
  docker image save "$image" | gzip > "$out/gateway.tar.gz"
  cd "$out"
  sha256sum gateway.tar.gz
  pwd
)
```

Record the full image ID and archive checksum from the trusted builder. Transfer the archive over an authenticated channel to a private directory on production. Verify the checksum against the original before loading. Run these commands from the matching production checkout.

```bash
read -r -p 'Archive path: ' archive
read -r -p 'Trusted SHA-256 checksum: ' checksum
printf '%s  %s\n' "$checksum" "$archive" | sha256sum -c - && docker image load -i "$archive"
read -r -p 'Trusted image ID including sha256: ' PREBUILT_IMAGE_ID
export PREBUILT_IMAGE_ID
bash scripts/deploy-production.sh --check
```

Stop on any error. Keep `PREBUILT_IMAGE_ID` exported for the normal confirmed deployment command and any second deployment of the same revision. The script checks the local image ID, platform and revision label before tagging the candidate. It disables image pulls and preserves backups, migration, health checks and provider confirmations. The revision label is metadata. Trust the builder and verify the ID independently. Unset the variable to resume regular builds. Never substitute the previous gateway image ID for the new release.

### Production canary

After each deployment, run the round-trip check from the checkout. Use the public HTTPS origin to exercise the same route as customers. The command works in Fish and Bash.

```sh
python3 scripts/production-canary.py --base https://api.jazebeh.ir --end-to-end --poll-seconds 600 --reply-seconds 600
```

1. Have both phones available and use a priced, funded test customer with an exclusive enabled credential and an assigned two-way service number. Confirm replies reach the environment account used for inbound polling. Sending, status checks and inbound polling must be enabled. The customer key needs `senders:read`, `messages:send`, `messages:read`, `reports:read` and `inbound:read`. The script prompts privately for the key. Enter the gateway sender ID and two distinct mobile numbers in `989XXXXXXXXX` format.
2. Check the target origin and enter `SEND TWO` to authorize one billable outbound SMS per phone. The script replays each acceptance with the same idempotency key and verifies the returned message ID. It polls stored status, requests fresh provider status by client message ID, and checks both charged messages in reports. Stored delivery results normally arrive after 18 hours.
3. As soon as each SMS arrives, reply **from that same phone** to the assigned service number. Send only the code printed in that phone’s SMS, preserving case. You may send both replies while the delivery checks are still running. Inbound imports are asynchronous. The script polls for each phone separately and matches the sender ID, originating number and reply text.
4. Record the exit status and the private record path. `END-TO-END PASS` means both deliveries, both reports and both replies were observed. A missing reply, unsuccessful delivery, failed API check or timeout produces a nonzero exit. The two timeouts cover separate stages. For an empty inbox check the receiving service number, the sender ownership period and the inbound worker checkpoint using the [inbound operations runbook](docs/inbound-operations.md).

Each send run creates a mode-600 `canary-*.json` in the current directory with the payloads, phone numbers, idempotency keys, accepted IDs and any matched inbound IDs. Keep this file private. If interrupted after a POST, use its existing IDs to check delivery and reports. Retrying an uncertain submission requires the original payload and idempotency key. Starting a new canary creates two new sends.

For a health-only check, omit both mode flags. For the existing outbound-only check, use `--send`. The default origin is `http://127.0.0.1:8080`. Use the public origin above when verifying TLS and proxy routing after deployment.

## 9. Source layout

- `main.go`, `config.go`: startup, environment validation, Fiber, lifecycle.
- `http.go`, `routes_gen.go`, `models_gen.go`: exact OpenAPI routes, authentication, rate limiting, wire types, Swagger.
- `core.go`: validation, canonical hash, cryptographic IDs/keys/cursors, rate limiter.
- `store.go`, `uuidpg.go`, `migrations/`: PostgreSQL transactions, migration framework, auth, durable acceptance.
- `candoo.go`, `workers.go`, `status_logic.go`: provider adapter, batch submission, safe retries/reconciliation, status and inbound sync.
- `reports.go`, `admin.go`: tenant-scoped query/report APIs and operator CLI.
- `*_test.go`, `testdata/`, `scripts/`, `cmd/`: unit/mock/integration tests, fixtures, code generation, backup/capacity scripts, mock and load client.
- `Dockerfile`, `compose.yaml`, `deploy/`, `.env.*.example`: two-service deployment.
- `IMPLEMENTATION-SPEC.md`: original approved design baseline; the implementation-specific deviations and unverified gates in `docs/VERIFICATION.md` take precedence where they differ.

The MVP intentionally omits Kafka, Redis, ORM/GORM, webhooks, WebSockets, messenger APIs, HA and monitoring infrastructure. It does not promise exactly-once provider delivery or measured production throughput. The source preserves the customer API contract and has a small provider interface for future changes. See [verification](docs/VERIFICATION.md) and [contract](docs/CONTRACT.md) for precise limitations.
