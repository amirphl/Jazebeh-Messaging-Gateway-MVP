# Prepaid operations and Candoo routing

## Secrets and identifiers

| Value | Owner and use |
|---|---|
| `CANDOO_API_KEY` | Provider-issued secret. Startup or migration imports it as the credential labelled `global`. It can have one explicit outbound owner. It also supplies inbound polling and the default operator balance check. |
| `PROVIDER_MASTER_KEY` | Operator-generated 32 random bytes, encoded as exactly 64 hexadecimal characters. AES-256-GCM protects stored provider secrets with random nonces and authenticates the credential and version IDs. A keyed fingerprint detects duplicate registrations. |
| `API_KEY_PEPPER` | Independent server secret for customer API key digests. |
| `CURSOR_SECRET` | Independent server secret for signing pagination cursors. |
| Customer API key | Returned once by `key-issue`. The customer uses it in `X-API-Key`. Its administrative UUID is used with `key-revoke`. |
| Provider credential ID | Internal UUID returned by `provider-key-list` or `provider-key-create`. Supply this UUID to provider administration commands. Never give upstream secrets or assignments to customers. |
| Customer UUID and sender ID | Pass the UUID to `--customer`. Pass the opaque sender ID to `--sender` or API field `sender_id`. The approved service number is used to register that sender. |

For a fresh deployment `scripts/init-env.sh` generates independent application secrets and refuses to overwrite existing files. For an existing installation, generate a master key **only if missing**. Run `openssl rand -hex 32` in a private terminal and place the result in the protected environment. Keep secret files mode 600, excluded from Git, images, logs and support tickets. Every sender and status worker needs the same master key. Losing it prevents decryption, including for previously submitted messages. Provider secret rotation and master-key replacement are separate operations.

## Upgrading an existing deployment

Review the [known issues and release checks](KNOWN-ISSUES.md) for current risks, workarounds and acceptance criteria.

1. Close admission, stop all old application instances and take a checksummed database backup. Rehearse the upgrade and restore on a separate database. Allow disk and WAL headroom for table rewrites and index creation.
2. Preserve `PROVIDER_MASTER_KEY` or provision it as described above. Store a separate protected backup. All replicas must share this secret and use consistent environment credential settings. Keep the existing API key pepper and cursor secret. Only new installations should run `scripts/init-env.sh`.
3. Run the new image's `migrate` command with the original global Candoo key before changing credentials. Migration 004 creates zero-balance wallets, pins historical submissions to that credential, and reschedules outstanding lookups. Historical messages remain unbilled. Existing idempotency records still replay without a charge.
4. Migration 005 removes shared outbound routing. Existing explicit assignments remain active. Customers who previously relied on fallback need an explicit assignment before sending or resuming their queue. Start with admission closed. Configure prices and credit confirmed deposits. Review `unknown-list` and run `wallet-reconcile`. Check the backlog near the provider deadline, then open admission for a funded canary. Check its ledger and reports before restoring traffic.
5. Migration 006 authenticates all current and retired versions before recording a keyed verifier. Run `migrate` with the original master key before starting replicas or running admin commands. A database with no credentials can remain uninitialized until a master key is configured. Once initialized, every replica and admin command needs the matching key, even with no environment Candoo key.
6. After the first posting, keep all writers on a billing-aware version. For incidents, close admission, keep reconciliation running when safe and deploy a compatible fix. Restoring an old snapshot can discard payments and trigger duplicate sends.

On `PROVIDER_MASTER_KEY_MISMATCH`, `PROVIDER_MASTER_KEY_REQUIRED` or `PROVIDER_VAULT_UNREADABLE`, stop the rollout. Confirm that the database and backed-up master key belong together. If a previous installation contains secrets encrypted under different keys, recover them in a separate environment before upgrading. Keep the verifier and historical versions intact. For `PROVIDER_MASTER_CHECK_MISSING`, run the migration with the intended key.

## Administration

Examples use the binary inside the app container. For native installations substitute the local binary path and use the same protected environment as the service. Substitute actual customer and operator IDs. Prices and amounts are whole TOMAN. Each accepted recipient costs one unit regardless of segmentation.

```sh
/app/jazebeh admin customer-price-set --customer "$CUSTOMER" --amount 300 --actor "$OPERATOR"
/app/jazebeh admin customer-price-show --customer "$CUSTOMER"
/app/jazebeh admin wallet-topup --customer "$CUSTOMER" --amount 30000 --reason 'Receipt 134' --actor "$OPERATOR" --idempotency-key receipt-134
/app/jazebeh admin wallet-balance --customer "$CUSTOMER"
/app/jazebeh admin wallet-ledger --customer "$CUSTOMER"
/app/jazebeh admin message-review --message "$MESSAGE"
/app/jazebeh admin wallet-reconcile
```

Record the posted entry ID. Retry a payment with exactly the same arguments and idempotency key. A conflicting request fails. Use `wallet-adjust` with the same flags as a top-up, a signed amount, a new operation key, and `--original-entry UUID` for a correction. Identify the affected message in the reason. Adjustments appear independently in the ledger. They do not rewrite provider evidence or automatic refund records. Resolve uncertain outcomes against provider evidence before making a manual financial correction.

For example, after verifying the supporting evidence, a 3,000 TOMAN positive correction to a specific debit can be recorded as follows. Use a negative amount for a debit. The resulting wallet cannot be negative.

```sh
/app/jazebeh admin wallet-adjust --customer "$CUSTOMER" --amount 3000 \
  --actor "$OPERATOR" --reason "Dispute $MESSAGE" \
  --original-entry "$TRANSACTION_ID" --idempotency-key correction-1001
```

The account ledger uses signed amounts and a per-wallet sequence. A message's `charge_entry_id` identifies its batch debit. A refund's `reference` identifies the message and `original_entry_id` identifies the debit. The ledger contains successful postings. A declined debit rolls back the full request. The application rejects direct updates and deletes to ledger entries and allocations through database triggers. Limit access to the schema owner and backups. A privileged database owner can alter triggers.

## Private credentials

To assign the existing environment credential, first run `migrate` with that secret configured. List credentials and select the UUID on the enabled, unassigned `global` row. The columns are internal ID, label, enabled flag and current customer UUID. A null owner means the key is available. If another customer owns it, verify the intended transfer and use `provider-key-reassign`. Never transfer an occupied key as part of routine onboarding.

```sh
./jazebeh admin provider-key-list
./jazebeh admin provider-balance --key "$PROVIDER_KEY_ID"
./jazebeh admin provider-key-assign --key "$PROVIDER_KEY_ID" --customer "$CUSTOMER" --actor "$OPERATOR"
```

For additional accounts, register or rotate a key through protected standard input. Supply a nonsecret label. Never put the secret in command arguments. The CLI prints the internal UUID. The following lines illustrate independent lifecycle operations. Run only the operations intended for this customer.

```sh
KEY=$(/app/jazebeh admin provider-key-create --label dedicated-1 --actor "$OPERATOR" < /run/secrets/candoo)
/app/jazebeh admin provider-key-list
/app/jazebeh admin provider-key-assign --key "$KEY" --customer "$CUSTOMER" --actor "$OPERATOR"
/app/jazebeh admin provider-key-disable --key "$KEY" --actor "$OPERATOR"
/app/jazebeh admin provider-key-enable --key "$KEY" --actor "$OPERATOR"
/app/jazebeh admin provider-key-rotate --key "$KEY" --actor "$OPERATOR" < /run/secrets/replacement
/app/jazebeh admin provider-key-reassign --key "$KEY" --from-customer "$CUSTOMER" --customer "$NEXT" --actor "$OPERATOR"
/app/jazebeh admin provider-key-unassign --key "$KEY" --customer "$NEXT" --actor "$OPERATOR"
```

Every outbound customer needs one enabled provider credential. Each credential can serve only one customer at a time. The entry labelled `global` is the imported `CANDOO_API_KEY`. Use its UUID from `provider-key-list` with the same assignment commands as any other key. Rotate that entry only through coordinated environment updates and restart. An installation using database credentials alone can omit `CANDOO_API_KEY` when inbound polling is disabled. Removing the environment variable does not revoke an imported credential. Use `provider-key-disable` to stop dispatch. Versioned AES-GCM ciphertext preserves old secrets for outstanding lookups. Keep old credentials valid at the provider through the last outstanding status window. Rotation assumes the same provider account and message ID namespace. Back up the master key separately from the database. Changing the master key requires a separate re-encryption migration.

Verify that the destination account can use the customer's sender before assignment. Unsent messages follow the current route at dispatch. Removing or disabling an assignment blocks acceptance and pauses dispatch, while validity timers continue. Disabling does not revoke the key at Candoo. In-flight submissions and status requests still use the pinned version. Inbox polling uses the environment credential. Use `provider-balance --key UUID` for a specific account. Without that flag the command uses the environment credential.

### Reactivating a retired provider key

Use `provider-key-reactivate` with the credential UUID and the previously used secret from protected standard input. The operation requires an actor. It validates the encrypted version, reuses its original ID, retains its cooldowns and records the action. It preserves ownership, enabled state and all historical lookups. Retrying for the current secret is safe. A secret from another credential or an unknown secret is rejected. Verify that the provider still accepts the old key before restoring it.

```sh
/app/jazebeh admin provider-key-reactivate --key "$KEY" --actor "$OPERATOR" < /run/secrets/previous
```

For the environment-managed global credential, stop affected workers and coordinate the target `CANDOO_API_KEY` across replicas. Run the command from a one-off CLI with that same target value in its environment, then migrate and start with matching settings. The web console cannot change this credential. Ordinary startup and rotation reject a retired value with `PROVIDER_REACTIVATION_REQUIRED`, so stale replicas cannot silently undo a rotation.

## Native local testing

Use a private PostgreSQL database and isolated development network. The binary reads exported environment variables. It does not load `.env.app` automatically. Set `DATABASE_URL` to the native database URL. A Compose hostname such as `db` usually cannot be resolved by a native process. The default binary listens on all interfaces at `APP_PORT`. Restrict access with a firewall or an isolated host. A loopback URL in a client command alone does not restrict the server listener.

The following Bash example uses only a local mock. It assumes a fresh disposable database, a protected shell, Go, OpenSSL and exported `DATABASE_URL`. Keep gateway secrets consistent across CLI invocations and restarts using this test database. Never reuse these settings with a real queue.

```bash
# Terminal 1, from the checkout
go run ./cmd/mock-candoo -listen 127.0.0.1:18081 -provider-status 1
```

```bash
# Terminal 2, from the checkout
: "${DATABASE_URL:?Set the URL of a disposable local database}"
export API_KEY_PEPPER="$(openssl rand -hex 32)"
export CURSOR_SECRET="$(openssl rand -hex 32)"
export PROVIDER_MASTER_KEY="$(openssl rand -hex 32)"
export APP_PORT=58442 CANDOO_BASE_URL=http://127.0.0.1:18081
export ALLOW_INSECURE_PROVIDER_HTTP=true CANDOO_API_KEY=mock-only
export CANDOO_INBOUND_ENABLED=false CANDOO_SEND_ENABLED=true CANDOO_STATUS_ENABLED=true
export CANDOO_MESSAGES_PER_SECOND=10 CANDOO_REQUESTS_PER_SECOND=10
export CANDOO_STATUS_REQUESTS_PER_SECOND=10 CANDOO_STATUS_INITIAL_DELAY=5s
go build -o ./jazebeh .
./jazebeh migrate
./jazebeh admin provider-key-list
```

Set `PROVIDER_KEY_ID` to the listed UUID. Use the same terminal for the remaining commands. The customer key printed by `key-issue` belongs in a private test client.

```bash
CUSTOMER=$(./jazebeh admin customer-create --name 'Mock customer')
SENDER=$(./jazebeh admin sender-create --number 982142750000 --label 'Mock line')
./jazebeh admin sender-assign --customer "$CUSTOMER" --sender "$SENDER"
./jazebeh admin provider-key-assign --key "$PROVIDER_KEY_ID" --customer "$CUSTOMER" --actor tester
./jazebeh admin customer-price-set --customer "$CUSTOMER" --amount 300 --actor tester
./jazebeh admin wallet-topup --customer "$CUSTOMER" --amount 600 --actor tester --reason 'Test credit' --idempotency-key mock-credit-001
./jazebeh admin key-issue --customer "$CUSTOMER" --scopes messages:send,messages:read,senders:read,reports:read,account:read
./jazebeh serve
```

Use the [customer guide](customer-api-guide.md) with `BASE=http://127.0.0.1:58442/v1`. For a separate mock failure run use `-provider-status 3` and a fresh disposable database. Mock provider IDs reset on restart. A failed message should restore its original price once. Stop the test processes and discard the mock environment before configuring real provider access.

For real tests, use a separate clean database, approved sender, authorized recipient phones, the HTTPS provider origin, contracted limits and a funded wallet. Keep insecure HTTP disabled. The [production canary](../README.md#production-canary) issues two billable single sends after confirmation. A health-only check omits both send flags. The three-message `scripts/test-local.sh` canary requires a container and an enabled, unassigned `TEST_PROVIDER_KEY_ID`. It temporarily assigns that UUID to a test customer and releases it on cleanup.

## Existing message diagnostics

Start with read-only checks. Use the original message UUID and a customer key with `messages:read`. Do not repeat a live canary to check an existing send.

```bash
curl -fsS "$BASE/messages/$MESSAGE" -H "X-API-Key: $API_KEY"
jq -n --arg id "$MESSAGE" '{message_ids:[$id]}' |
  curl -fsS "$BASE/messages/lookup" -H "X-API-Key: $API_KEY" \
    -H 'Content-Type: application/json' --data-binary @-
./jazebeh admin message-review --message "$MESSAGE"
./jazebeh admin unknown-list
./jazebeh admin wallet-reconcile
```

Use `status-recheck --message UUID` only when intentionally scheduling another worker observation within retention. It can affect settlement and never resends. For fresh lookup after expiry, the adapter uses the provider message ID and submission date in `CANDOO_TIMEZONE` when available. With only a correlation ID it needs a confirmed `CANDOO_ARCHIVE_CUSTOMER_PATH` containing `{date}`. An unavailable archive leaves the stored record available for investigation.

For status-only operation, restart with `CANDOO_SEND_ENABLED=false`, `CANDOO_STATUS_ENABLED=true` and a positive status request rate. Set `ADMISSION_CLOSED=true` as well to block new charges. Disabling dispatch alone still allows otherwise eligible requests to be accepted and charged. Already accepted work remains queued and validity timers continue.

## Delivery and recovery

The gateway debits at HTTP 202. An explicit provider rejection, pre-transmission expiry or exhaustion of safe retries returns the original price immediately. A possibly transmitted request enters reconciliation without a resend. Early evidence may be provisional. Ordinary polling starts at `submitted_at + CANDOO_STATUS_INITIAL_DELAY` (18h). The first valid terminal lookup at or after this delay settles the message. Codes 3, 4 and 7 refund once. Code 1 keeps the charge.

Missing or invalid items retry with jitter from one minute up to 30 minutes. Pending items retry every 15 minutes. A final check is targeted five minutes before the 24-hour retention deadline. See `.env.app.example` for all timing options. After expiry unresolved charges enter review. Use fresh lookup for archive investigation where the provider supports it. A fresh lookup never posts a financial movement. Within retention, `status-recheck` schedules a check without sending again. Conflicting evidence on a settled message requires operator review.

HTTP replicas share PostgreSQL. One advisory-lock holder runs the dispatch, synchronization, inbound and reconciliation loops. Keep worker configuration consistent across replicas. Fresh customer lookups use per-process rate limits, so reserve provider capacity across replicas. Size `MAX_PENDING_JOBS` for all submission jobs plus status and reconciliation jobs due now. Provision `MAX_DATABASE_BYTES` separately for delayed checks and retained data. At 10 messages per second, 18 hours of waiting alone requires 648,000 jobs.

### Processing readiness

Gateway migration 009 adds the leader PID and per-queue progress timestamps. Every replica checks the PostgreSQL advisory lock, the matching leader configuration, a heartbeat less than 30 seconds old and a local admission check less than 15 seconds old. A missing leader or stale processing state returns HTTP 503 on `/health`. New submissions close on the next admission check, normally within two seconds. Matching idempotent replays and reads remain available. A deliberate admission pause or capacity limit can yield HTTP 200 with `admission_open=false`.

When an enabled queue has continuously due work, a lack of committed progress triggers a stall after the greater of two minutes and `JOB_LEASE + QUEUE_POLL_INTERVAL + PROVIDER_HTTP_TIMEOUT + 15s`. The leader samples submission and status work separately approximately every six seconds. Leased jobs still count. Disabled and unassigned routes do not start a submission timer. A long provider cooldown can keep due work waiting. Investigate queue ages, configuration, cooldowns and settlement errors before restarting. Keep recovery and settlement running. Readiness recovers automatically once work progresses or clears.

These checks measure aggregate queue processing. A successful reschedule can count as status progress. Monitor individual providers, delivery evidence, the inbound checkpoint and each customer's backlog separately.

Monitor overdue jobs, retention headroom, provider errors, stalled assignments, slow wallet postings, financial reviews and refunds. The leader checks ledger consistency at startup and daily. The CLI exits nonzero and reports affected IDs on discrepancies. Investigate before making corrections. Never delete ledger or idempotency rows.

### Cooldowns and disputed outcomes

Check active cooldowns without exposing provider secrets. A blocked version can still reach its local status deadline. A different credential can continue working. The same checks apply across replicas.

```sql
SELECT k.label, v.id AS version_id, b.operation, b.blocked_until
FROM provider_cooldowns b
JOIN provider_versions v ON v.id=b.version_id
JOIN provider_credentials k ON k.id=v.credential_id
WHERE b.blocked_until>now() ORDER BY b.blocked_until;
```

A contradictory terminal result leaves the posted charge or refund intact and sets `verification_state=manual_review`. Migration 006 restores flags where the recorded reason still identifies conflicting evidence. Inspect `unknown-list` and `message-review`. Further rechecks and wallet adjustments cannot close a dispute. Record any resolution externally until an audited resolution workflow is available.

### Reconciliation and alerts

The [reconciliation query](../finance.go) compares wallet balances with signed posting totals, wallet sequence with posting count, and consecutive before/after balances. It compares each debit with its allocations, each billed amount with its allocation, and each refund with the original debit, amount and financial state. It checks sequence continuity, matches allocations to their original send requests and flags missing eligible refunds, refunds outside finalized failure states and inconsistent financial review markers. A failed check exits nonzero and prints up to 100 affected identifiers on discrepancies. A database error or timeout also fails the check. Preserve evidence and investigate before posting a correction. The checker never repairs records automatically.

The worker leader checks at startup and every 24 hours. Every five minutes the backlog log includes due jobs, provisional messages within one hour of expiry, financial reviews, hourly refund count and amount, and oldest overdue status age. Watch for authorization failures, missing assignments, slow wallet postings, insufficient funds, status errors and leadership changes. These logs need an external alerting setup for unattended operations. Review [queue sizing and limitations](prepaid-gateway.md#capacity-and-limitations) before raising live traffic.
