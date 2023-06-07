# Jazebeh administration

The optional console runs as `jazebeh admin-serve`. The gateway and background workers continue to run as `serve`. The gateway applies public migrations. A database administrator applies the separate console upgrades. A console outage leaves the gateway running. Existing pauses stay in force.

The console serves an embedded HTML shell and local CSS and JavaScript. The browser keeps API responses in memory and has no persistent token store. Persian is the initial language. English and Persian share the same forms. IDs, technical statuses and RFC3339 timestamps retain their wire representation. All business amounts are in **toman**.

## Trust boundaries

* The console only accepts HTTPS forwarded by one configured Nginx peer for `api.jazebeh.ir`. The random path helps limit discovery. Anyone who knows it still needs a personal account and all factors. Never add links to public docs, analytics, sitemaps or customer OpenAPI.
* The gateway and console share a browser origin. A script compromise anywhere on this host can affect logged-in administrators. Only serve reviewed assets and JSON here. Audit Swagger upgrades, proxy-injected content, redirects, service workers and other locations. Use a separate browser profile for administration. Cookie path scoping does not isolate origins.
* The panel holds the gateway API key pepper and provider encryption key because it issues keys and manages providers. Treat a console compromise as a gateway credential incident. The web role cannot provision administrators, grant roles, change passwords or modify past audit events. A database owner, privileged host operator or compromised application can still cause harm. Export audit events independently.
* SMS and authenticator codes are susceptible to phishing. SMS also carries SIM-swap and provider risks. Use independent devices where possible, monitor changes to verified numbers and consider a future WebAuthn factor. There is no SMS-only recovery path.
* Keep the dedicated OTP provider account, its sender and billing separate from all customer accounts. Login submits directly over HTTPS. Customer wallets, messages and reports never receive these codes. A Candoo outage blocks new logins. Existing operator CLI recovery remains available.

## Install on a new or existing deployment

1. Confirm a tested, encrypted off-host backup, restore credentials and access to the current proxy. Record the gateway image digest and the results of customer contract, health and queue checks. Build the image using the repository Dockerfile, including the pinned Swagger assets.
2. Run the normal gateway migration with the existing provider master key, then roll out the gateway. Migration 007 adds the pause switches and a small leader heartbeat table. It defaults both switches to false. Migration 008 pins a verifier of API_KEY_PEPPER at the first gateway migration. Before that first run, verify the existing gateway authenticates a known active key. A verifier cannot validate historical key digests retroactively. Verify customer traffic and worker health before starting the console. The gateway checks admission approximately every two seconds and inbound pause at the start of each poll. Existing work can complete. Resuming cannot override environment switches, queue capacity checks or disabled workers.
3. As the database administrator, run `psql -X -v ON_ERROR_STOP=1 -f deploy/administration.sql -f deploy/admin-migrations/002_access.sql` against the gateway database **once**. This assumes the production gateway schema is public. The first file creates cluster roles and an isolated schema. The second records the baseline and applies the current version. Each file commits independently. If the second fails, correct the cause and rerun only the upgrade. It is intentionally separate from gateway migrations. On collision, inspect existing roles and grants. Never reset a database volume to fix provisioning. Set a random SCRAM password with the interactive psql command `\password jazebeh_console`. Give individual trusted operators separate database logins inheriting `jazebeh_operator` so session_user identifies the operator. Restrict PostgreSQL connections by role and source. Do not mount operator credentials in either web service.
4. Copy `deploy/admin.env.example` to a mode-0600 `.env.admin` on the host. Populate it from a secrets manager. Keep console and gateway environments separate. Do not pass real values in command arguments, captured Compose configuration, build args or tickets.
5. Provision a personal administrator as below. Configure a single console replica with writes disabled. Reserve the proxy address and set ADMIN_PROXY_IP before startup. The in-memory CAPTCHA store is per process. A restart invalidates pending CAPTCHAs. Sessions and authentication throttles reside in PostgreSQL.
6. Use the existing Compose project name, production overrides and freshly built image. The additional service has no published port and a five-connection pool. Verify the host has memory and connection headroom.

```sh
docker compose -f compose.yaml -f deploy/production.yaml -f deploy/admin.yaml config --quiet
docker compose -f compose.yaml -f deploy/production.yaml -f deploy/admin.yaml up -d --no-deps console
docker compose -f compose.yaml -f deploy/production.yaml -f deploy/admin.yaml ps console
```

7. Attach the trusted Nginx container to `jazebeh_console_proxy` with a stable address. Reserve an unused subnet and address in the production network configuration if needed. Set `ADMIN_PROXY_IP` to the actual peer seen by the console. Recreate only the console if this changes. Docker DNS must resolve `console` on that network. Restrict membership and outbound access. The console requires HTTPS to Candoo. Do not expose port 8090 to the host.
8. Add the rate-limit zone from `deploy/admin-location.conf.example` to the Nginx http context. Create a protected location include from the example, replacing PREFIX with the random value. Include it **only** in the existing HTTPS virtual host. Preserve all customer locations. Reject unknown hosts, overwrite forwarding headers, verify the client address chain, disable HTTP for the console and enforce HTTPS for API clients. Configure HSTS at the server after checking existing clients. Avoid logging request URIs, cookies and bodies, including in error collectors. Validate the entire configuration with `nginx -t` before a graceful reload.
9. Verify the slash-terminated path, both languages, actual OTP delivery to an approved administrator, permission denials, audit recording and customer traffic. Test the public docs and compare existing API responses. Keep the console disabled if shared-origin security or forwarding cannot be verified. Set `ADMIN_WRITES=true` only after review. Stage business access by granting roles individually. Restart only the console after changing its environment. Use the coordinated deployment below for subsequent releases.

## Upgrading an existing console

Run `bash scripts/deploy-production.sh --check` with the original project name before following the [production deployment procedure](../README.md#8-production-deployment). The deployment identifies the running console by Compose project and service labels. Stop any temporary one-off console containers beforehand. The checked-out SQL and Dockerfile will execute with administrative privileges, so review the release first.

* A running console requires a private `.env.admin` matching the gateway database, pepper and provider master key. The script builds the common image, records previous image IDs in the deployment output, stops the console before backup and leaves Nginx unchanged.
* After gateway migration and health checks, the script runs the ordered files in `deploy/admin-migrations/` through the database administrator. It recreates the previously running console and waits up to 90 seconds for health. Failure leaves the console offline. A stopped console stays stopped even when its env file exists.
* For a previously installed but stopped console, apply the upgrades manually as the schema owner after the gateway migration and before bringing the console back. For this release use `psql -X -v ON_ERROR_STOP=1 -f deploy/admin-migrations/002_access.sql`. Do not repeat bootstrap. Query `SELECT * FROM administration.schema_migrations ORDER BY version` and verify version 2. The upgrade discards pending login challenges. Existing sessions recheck grants on every call. Refresh open tabs after release.
* During recovery, keep the console offline until gateway, schema, proxy and secrets match. Use the recorded image IDs and the checksummed backup to plan rollback. A version 1 console lacks the new checks and is incompatible with the restricted grants. Prefer a forward fix and recreate the console explicitly. The deployment script deliberately avoids automatic data restoration and permission downgrades.
* The gateway and console reject an unexpected pepper. Never clear the verifier to bypass an error. For planned rotation, schedule downtime, revoke affected customer keys, coordinate both environments and replace the verifier under controlled database administration before reissuing keys. Retain the old secret for protected backup recovery.

### Environment

| Variable | Value |
|---|---|
| DATABASE_URL | Connection as jazebeh_console, using the existing database and private network |
| API_KEY_PEPPER, PROVIDER_MASTER_KEY | Same values as the gateway, required for customer authentication compatibility and credential encryption |
| CURSOR_SECRET | Separate random 32-byte hex secret required by common config |
| ADMIN_PREFIX | Output of `openssl rand -hex 24` without any slashes, 32–64 lowercase hex characters |
| ADMIN_PROXY_IP | One exact Nginx peer IP |
| ADMIN_AUTH_KEY, ADMIN_TOTP_KEY | Two independent random 32-byte hex secrets from separate `openssl rand -hex 32` calls |
| ADMIN_SMS_KEY, ADMIN_SMS_SENDER | Dedicated Candoo account key and OTP-approved 98-format sender |
| ADMIN_IDLE, ADMIN_LIFETIME | Go durations, defaults 15m and 8h, each from 1m through 24h |
| ADMIN_WRITES | Defaults false. Only literal true opens sensitive actions, including message contents |
| APP_PORT, DB_POOL_MIN, DB_POOL_MAX | Compose sets 8090, 0 and 5 for the console |
| ADMIN_OPERATOR_URL | Only for the offline account command. Use a personal operator login |

Leave gateway sending, status workers, inbound workers, insecure HTTP and global provider key unset in the console environment. The default Candoo HTTPS origin is shared with the existing adapter. Treat a custom CANDOO_BASE_URL as a trusted credential destination.

## Account lifecycle

Run `jazebeh admin-account ACTION USER` from a controlled terminal with ADMIN_OPERATOR_URL. Usernames are lowercase, start with a letter and contain 3–63 letters, digits, dots, underscores or hyphens. Use protected stdin from a password manager or a non-echoing prompt. The command reads plain lines and does not hide terminal echo. Never put secrets in arguments or shell history. Disable terminal recording.

| Action | Input and effect |
|---|---|
| create | Password then verified phone on separate lines. Creates a disabled identity and prints the new Base32 authenticator seed once. Requires ADMIN_TOTP_KEY |
| grant, revoke | One role name on stdin. Multiple grants combine. Unknown roles and revocations of absent assignments fail without changing sessions or recording success |
| activate, disable | Enable after enrollment or suspend immediately |
| password, phone | One new password or verified Iranian mobile number on stdin |
| totp | Replace the seed and print it once. Requires ADMIN_TOTP_KEY |
| unlock | Clear failure count and temporary lock. Rate limits remain |
| revoke-sessions | End all sessions and pending SMS challenges |
| remove | Permanently disable the historical identity. Its name and phone remain reserved |

Use a random unique password of at least 15 characters. Whitespace padding, low character diversity and repeated patterns are rejected. Passwords are salted and hashed with Argon2id using 64 MiB, three iterations and two lanes. The local weak-pattern check is limited. Use a password manager's compromised-password screening too. Verify the person and phone out of band. Transfer the seed separately and configure SHA-1 TOTP with 6 digits and 30-second periods. Confirm enrollment before activation. Seed material is sealed with AES-GCM. All account changes invalidate sessions and pending codes. Keep an authorized operator recovery path available.

| Role | Access |
|---|---|
| auditor | Operations and audit history |
| support | Customers and masked message and inbox metadata |
| operations | Customers, sender management, provider inspection, jobs and status recovery |
| finance | Customers, prices, balances, ledger, adjustments, top-ups and reconciliation |
| credentials | Customers, customer key revocation, key issuance restricted to senders:read, and provider lifecycle |
| platform | All business permissions, configuration and sensitive message contents |

Every requested customer scope requires both `keys.issue` and its matching `keys.grant.<scope>` permission. Only platform receives all six by default. Assess delegated customer access before adding any scope. Existing issued keys retain their original permissions and expiration. Review and revoke overly broad historical keys separately.

The permission matrix comes from `deploy/administration.sql` and the versioned upgrades. Review it with `SELECT role,permission FROM administration.grants ORDER BY 1,2`. No web role includes account administration.

## Private HTTP contract

All API calls use POST JSON under the private prefix followed by `api/v1/`. The request limit is 16 KiB. Send exact Origin https://api.jazebeh.ir, browser cookies, Content-Type application/json and the latest X-CSRF header except on auth/start. No query strings. The session cookie is Secure, HttpOnly, SameSite Strict and path scoped. Session identifiers rotate at each login stage. Requests recheck identity, browser agent, expiry and grants.

* `auth/start` accepts an empty object and returns the signed CAPTCHA ticket, base64 PNG, WAV audio and csrf, or the current profile. `auth/login` accepts Username, Password, Captcha and Answer. It returns a rotated csrf on SMS submission. Restart the login flow to resend after cooldown. The server commits the quota and a pending challenge before calling Candoo. Only an accepted submission for the same unexpired challenge enables verification. Timeouts fail closed and consume the reservation. A late SMS may be unusable. Never retry submissions automatically.
* `auth/verify` accepts SMS and TOTP and returns username, csrf, permissions, actions, allowed scopes, idle and remaining seconds, and writes. Checking auth/start alone never renews activity. An inactive tab clears sensitive data without polling or reloading. All roles require both codes. `auth/logout` consumes the session. `sessions` lists the caller's sessions.
* Lists accept optional Query (substring), Filter (exact field value), Sort (default field or id), Desc (boolean) and Cursor. Responses contain items, sort and next. A page contains up to 50 records. Cursors are signed and scoped to the administrator, view and filters.
* Lists include customers, keys, senders, senders/history, providers, pricing, wallets, wallets/summary, wallets/ledger, wallets/reconcile, messages, messages/history, messages/review, inbound, operations, operations/jobs, operations/cooldowns, audit, audit/legacy and sessions. Use Filter with a customer or message UUID to inspect related records. Reconciliation returns discrepancies. Run the operator CLI for lengthy scans exceeding the web timeout.
* `providers/balance` takes Data.Key containing the provider credential UUID. `actions/<operation>` takes Data, TOTP and optional IDs. Send the exact Data and IDs with `Prepare: true` first, including Data.Reason. After reviewing the confirmation, repeat the same action and payload with the returned value in Intent, omit Prepare and supply a fresh TOTP. Preparation never executes the action. The server binds a random confirmation to the account, session, action and full payload for two minutes. Preparing another action replaces it. The confirmation and TOTP are checked in the operation transaction. This binds the server request, while the authenticator itself still displays a standard time-based code. Wait for the next authenticator period after login or a previous operation.
* Errors contain code and request_id. HTTP 401 requires authentication, 403 indicates denial or fresh verification, 409 indicates an operation conflict, 429 indicates throttling and 503 indicates unavailable dependencies. On interrupted requests check audit and state before retrying.

| Operation under actions/ | Data fields besides Reason |
|---|---|
| customer-create, customer-rename | Name, plus Customer UUID for rename |
| customer-enable, customer-disable | Customer, or up to 25 top-level IDs |
| key-issue, key-revoke | Customer, comma-separated Scopes and optional RFC3339 Expires for issue. Key UUID for revoke |
| sender-create | Number, Label, optional Sender |
| sender-enable, sender-disable | Sender, or up to 25 top-level IDs |
| sender-assign, sender-unassign, sender-reassign | Sender, Customer, and Previous for transfers |
| provider-key-create, provider-key-rotate | Label and Secret for create, Key and Secret for rotate |
| provider-key-enable, provider-key-disable | Key |
| provider-key-assign, provider-key-unassign, provider-key-reassign | Key, Customer, and Previous for transfers |
| customer-price-set | Customer and positive integer Amount |
| wallet-topup, wallet-adjust | Customer, integer Amount and Idempotency. Optional Original ledger UUID for adjustment |
| status-recheck, message-content, inbound-content | Message UUID |
| pause-admission, resume-admission, pause-inbound, resume-inbound | No extra fields |

Save newly issued api_key values immediately in a credential vault. Lost keys must be revoked and replaced. Provider secrets are write-only. Environment-managed provider credentials still rotate through the deployment. Never paste secrets into a label, name, reference or reason. Bulk enablement takes one ID per line in the UI and rejects duplicates. Each ID has its own savepoint. Inspect results, succeeded and failed. HTTP 200 means full success, 207 means partial success and 422 with BATCH_FAILED means no item succeeded. Retry only failed items after review. Reuse an identical financial idempotency reference, actor and payload on retry. Status rechecks never resubmit a message.

## Monitoring, recovery and release checks

The private loopback health check verifies the console process and PostgreSQL connectivity. The operations view reports the latest successful queue-maintenance heartbeat, queue depth, active cooldowns, pauses and environment switches. It does not establish provider reachability or handset delivery. Monitor the gateway's existing backlog logs and actual delivery canaries separately.

Use a protected log collector to ship structured console and gateway logs off-host. Configure a separate read-only collector to continuously archive administration.events to immutable storage. Deduplicate by event ID and overlap polling windows to handle transactions committing out of order. Alert on exporter lag, audit failures, spikes of 401/403/429, SMS failures, lockouts, unusual key rotations, wallet changes and missing leader heartbeats. Define retention and restricted access for IP addresses and identifiers. Audit events record authentication strength, error codes, scope and target metadata, changes in flags, assignments, versions, prices and balances, and financial replays. The console stores a keyed reason reference instead of copying free text. Financial reasons still appear in the ledger. Human-readable names and message contents are excluded from change snapshots. Group password_pending, sms_reserved and balance_reserved events with the final outcome by request ID. Alert on reservations without a final outcome. Disable PostgreSQL parameter logging and raw request capture. The application cannot enforce the external collector's retention policy.

Default throttles include 120 requests per IP per minute, 10 login attempts per IP per minute, 12 per username per 15 minutes, 5 SMS per account per hour, 15 per IP per hour and 100 globally per hour. SMS and CAPTCHA expire after two minutes. SMS resend waits 60 seconds. Five failed factor attempts trigger a 15-minute lock, increasing to two hours. Authenticator steps cannot be reused. Synchronize clocks.

Before release run `go test -race ./...`, `go vet ./...`, `python scripts/check_contract.py`, and `bash scripts/test-panel.sh` as an unprivileged user with PostgreSQL 18 tools. The last command creates its own private cluster, runs gateway and console integration tests in separate databases and uses a fake SMS sender. The audited updates use PostgreSQL 18 OLD and NEW values. Run `bash scripts/test-panel-deploy.sh` for simulated rollout ordering and `CHROME=/path/to/chromium python3 scripts/test-panel-browser.py` for the desktop and mobile fixture tests. Never set PANEL_FRESH_CLUSTER_URL to a shared server. Run govulncheck, image scanning, an ASVS review, concurrent-load tests and browser acceptance in staging. Repeat after dependency or proxy changes.

For rollback, record and restore the intended pause values first. If the panel is unavailable, the database operator can inspect and update public.operational_pauses under incident change control. Remove the Nginx location, validate and reload, stop only the console and revoke sessions. Keep additive tables and audit history. Previous gateway binaries ignore pauses, so enforce emergency stops through deployment settings before downgrading.

Use the existing backup script under the database administrator, encrypt off-host copies and back up role definitions and secrets separately. Restore roles before restoring the custom-format dump to an isolated database. Block outbound SMS during recovery. Clear sessions and challenges, rotate ADMIN_AUTH_KEY, verify the original provider and TOTP encryption keys, check grants, reconcile wallets and verify the audit archive before reopening access. A lost TOTP key requires controlled re-enrollment. Do not replace the provider master key without a separate credential migration.


## Remaining limitations and release gates

| Area | Remaining work |
|---|---|
| Infrastructure | Verify TLS, HSTS, forwarded addresses, Docker DNS, proxy log redaction and the complete shared Nginx configuration on the target host. Exercise the coordinated upgrade and recovery in staging. The deployment test uses command doubles. |
| Provider and authentication | Confirm OTP acceptance and actual handset delivery with the dedicated Candoo account. Test provider timeouts under load. A reservation and an external SMS cannot commit atomically. The local password rules do not include a comprehensive breached-password corpus. Screen new passwords offline and consider phishing-resistant authentication. |
| Browser | The fixture uses mocked HTTP responses. Verify login, cross-tab expiry, native confirmation dialogs, language switching and accessibility with the actual proxy and service. Escape is blocked during submission and one-time key display. A closed browser, failed connection or idle lock can still lose a newly issued key. Revoke and reissue it. |
| Database privileges | The web role uses masked message views and a fixed single-record content function. It still needs access to authentication verifiers, encrypted credentials, session state and financial writes. Restrict database access and manage the application host as privileged. Stronger isolation would require separate services or narrower database procedures. |
| Performance | The console admits two simultaneous list queries and uses typed UUID filters on high-volume views. Substring searches, other exact filters, reconciliation and aggregate totals can still scan large tables. Benchmark realistic volumes, inspect query plans and consider additional indexes, date bounds or cached summaries before high-volume use. |
| Audit and monitoring | Configure protected off-host export, retention, alarms and recovery drills. Legacy CLI rows lack full administrator identity. Audit data excludes unstructured before-and-after values. Outages can leave only application error logs. The heartbeat tracks queue maintenance and cannot establish individual worker or delivery health. |
| Operational policy | Review historical customer keys, privileged role combinations, operator enrollment and the shared browser origin. Run an independent security review and load test before public exposure. |
