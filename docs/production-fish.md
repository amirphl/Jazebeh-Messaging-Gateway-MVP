# Production upgrade and first console installation using Fish

For a first upgrade, the historical starting point was gateway `1.0.0-mvp`, public migrations 001–003, checkout `774d041` and a supplied `jazebeh-gateway-mvp:local` image reporting `1.1.0`. Verify today's state in section 1 before choosing a procedure.

**Resuming the December 30 installation?** The server transcript showed gateway 1.1.0, public migrations 001–009, administration migrations 1–3, and healthy app, database and console containers. It recorded creation, platform grant and activation for `amir`. The external health canary timed out. The successful HTTPS route checks used loopback and preceded the final console recreation. Start with the section 1 helpers and [verify the installed release](#13-verify-the-installed-release). Skip completed migrations, enrollment, wallet credits and deployments. The transcript does not establish a successful browser login, the effective write mode or live customer delivery.

Run the Fish blocks **one at a time** in the same private terminal. Stop on any error or unexpected result. Only the blocks marked SQL run inside psql. Keep command recording off during credential setup. If you reconnect, repeat the helper definitions and read-only checks before resuming.

Plan two short gateway outages plus any time needed for database backup and migration. Rehearse on an isolated restore first. Read the [open risks](KNOWN-ISSUES.md#high-priority) around very large wallet credits, queued SMS expiry and unattended admin screens. Arrange a dedicated provider credential for each outbound customer and a separate account for administrator SMS. Keep the console offline until its own checks pass.

## 1. Identify the running project

```fish
cd /srv/Jazebeh-Messaging-Gateway-MVP
umask 077
git status --short --branch
git rev-parse --short HEAD
docker compose ps -a
docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' (docker compose ps -q db)
```

The expected project is `jazebeh-messaging-gateway-mvp`. If different, use the actual project name below. Never switch to a new project or volume during the upgrade.

```fish
set -gx COMPOSE_PROJECT_NAME jazebeh-messaging-gateway-mvp
set -gx PROJECT_DIR (pwd)
set -gx BACKUP_DIR "$PROJECT_DIR/backups"

function gateway_compose
    docker compose -f compose.yaml -f deploy/production.yaml $argv
end
function console_compose
    docker compose -f compose.yaml -f deploy/production.yaml -f deploy/admin.yaml $argv
end
function gateway_sql
    gateway_compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
end
function gateway_admin
    gateway_compose exec -T app /app/jazebeh admin $argv
end
function gateway_backup
    set -l dump "$BACKUP_DIR"/gateway-(date -u +%Y%m%dT%H%M%SZ).dump
    sh scripts/backup.sh "$dump"
    and sha256sum -c "$dump.sha256"
end
function gateway_preflight
    env -u PREBUILT_IMAGE_ID bash scripts/deploy-production.sh --check
    or return 1
    gateway_compose config --format json | python3 -c 'import json,sys; e=json.load(sys.stdin)["services"]["app"]["environment"]; print({k:e.get(k,"false") for k in ("ADMISSION_CLOSED","CANDOO_SEND_ENABLED","CANDOO_STATUS_ENABLED","CANDOO_INBOUND_ENABLED")})'
end
```

These functions exist only in this Fish session. The last one prints only four switches. Avoid printing the full resolved Compose environment.

```fish
gateway_compose ps -a
docker inspect -f '{{.Image}}' (gateway_compose ps -q app)
docker inspect -f '{{range .Mounts}}{{println .Name .Destination}}{{end}}' (gateway_compose ps -q db)
gateway_compose exec -T app /app/jazebeh --version
docker image inspect -f '{{.Id}} {{.Os}}/{{.Architecture}}' jazebeh-gateway-mvp:local
docker run --rm --pull never --network none jazebeh-gateway-mvp:local --version
echo "SELECT current_database(),pg_size_pretty(pg_database_size(current_database())); SELECT version FROM public.schema_migrations ORDER BY version; SELECT kind,count(*),min(due_at) FROM message_jobs GROUP BY kind;" | gateway_sql
echo "SELECT to_regnamespace('administration'),to_regrole('jazebeh_console'),to_regrole('jazebeh_operator');" | gateway_sql
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
python3 scripts/production-canary.py --base https://api.jazebeh.ir
```

Record the old and candidate image IDs, database name, volume, backlog and active settings. Check the candidate ID against the trusted release. A version string alone cannot prove which migrations are embedded. If the gateway already runs 1.1.0 with migration 009, skip the first deployment and verify its current switches before proceeding. If 009 is present but the app failed to start, see recovery.

Before the first migration, verify a known active customer key with `senders:read` on a trusted terminal. This uses the existing public HTTPS route, with no redirects or proxy and no key in the process arguments. Require HTTP 200 and the expected sender. Repeat after migration.

```fish
function verify_sender
    read -s -P 'Existing gateway API key: ' gateway_key
    or return 1
    printf 'X-API-Key: %s\n' "$gateway_key" | curl --noproxy '*' -fsS --max-time 15 -H @- -w '\nHTTP %{http_code}\n' https://api.jazebeh.ir/v1/senders
end
verify_sender
```

Migration 008 pins the configured pepper. A health check cannot detect an incorrect historical pepper on first use.

## 2. Protect the current deployment

```fish
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"
chmod 600 .env.app .env.db
gateway_backup
```

Require a successful checksum. Store an encrypted off-host copy and separately protect the old environment files, image, proxy configuration and database roles. Check disk and WAL headroom for several dumps and table rewrites. The upgrade script also takes a backup after stopping the gateway. Never run `init-env.sh` on this installation.

## 3. Prepare the first deployment with admission closed

```fish
nano .env.app
```

Edit existing entries in place. Keep one entry per variable. Preserve the existing `DATABASE_URL`, `API_KEY_PEPPER`, `CURSOR_SECRET`, original `CANDOO_API_KEY`, correlation settings, proxy trust, inbound settings and contracted rates. Leave `.env.db` unchanged.

* Keep any existing `PROVIDER_MASTER_KEY`. Only if missing, generate it once with `openssl rand -hex 32` in a private terminal. Store the 64 hex characters and back them up separately. Never regenerate on retry.
* Set a positive `MAX_DATABASE_BYTES` above the projected post-upgrade database size, leaving physical room for backups, WAL, other applications and growth. Set `MAX_PENDING_JOBS` for the expected backlog. Keep a positive approved `CANDOO_STATUS_REQUESTS_PER_SECOND` for outstanding lookups.
* Remove obsolete `VERIFY_AFTER` and `UNKNOWN_REVIEW_AFTER`. Confirm the following status timing with your provider. The new delay also applies to historical outstanding lookups.

```dotenv
ADMISSION_CLOSED=true
CANDOO_SEND_ENABLED=false
CANDOO_STATUS_ENABLED=true
CANDOO_STATUS_INITIAL_DELAY=18h
CANDOO_STATUS_RETENTION=24h
CANDOO_STATUS_RETRY_INITIAL=1m
CANDOO_STATUS_RETRY_MAX=30m
CANDOO_STATUS_PENDING_INTERVAL=15m
CANDOO_STATUS_FINAL_MARGIN=5m
```

```fish
gateway_preflight
```

Require `PREFLIGHT PASS`, the intended image and project, admission closed, sending off and status on. File edits have not changed the running old gateway. If inbound is enabled, verify its approved rate and original start timestamp.

## 4. Upgrade the gateway

Begin maintenance. Pause clients, restrict both single and batch submission routes at ingress, stop other writers and allow old submissions to drain where possible. Record uncertain outcomes. Keep regular clients blocked until the controlled canary passes. Stop if provider access is unavailable, since the deployment performs a balance check after migration.

Choose **one** command according to the preflight output. For inbound disabled, run

```fish
env -u PREBUILT_IMAGE_ID -u CONFIRM_LIVE_SEND -u CONFIRM_INBOUND CONFIRM_PRODUCTION=DEPLOY_JAZEBEH bash scripts/deploy-production.sh
```

For inbound enabled, run

```fish
env -u PREBUILT_IMAGE_ID -u CONFIRM_LIVE_SEND CONFIRM_INBOUND=YES CONFIRM_PRODUCTION=DEPLOY_JAZEBEH bash scripts/deploy-production.sh
```

Wait for `DEPLOYMENT PASS`. Save the reported backup and checksum off-host. The application applies migrations 004–009 and the associated data updates. Never feed these gateway SQL files directly into psql.

```fish
gateway_compose ps
gateway_compose exec -T app /app/jazebeh --version
docker inspect -f '{{.Image}}' (gateway_compose ps -q app)
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
python3 scripts/production-canary.py --base https://api.jazebeh.ir
echo "SELECT version FROM public.schema_migrations ORDER BY version; SELECT to_regclass('public.provider_credentials'); SELECT observed_at,leader_pid,sending_enabled,status_enabled,inbound_enabled,admission_open FROM gateway_activity;" | gateway_sql
gateway_admin unknown-list
gateway_admin wallet-reconcile
```

Require version 1.1.0, the candidate image ID, all nine rows through `009_processing_health.sql`, the provider table, a fresh leader heartbeat and successful reconciliation. During this first stage both `admission_open` and `sending_enabled` should be false. Repeat the authenticated sender check. If loopback works but public HTTPS fails, check Nginx's upstream address and Docker network after app replacement.

## 5. Prepare customers before resuming sends

```fish
gateway_admin customer-list
gateway_admin sender-list
gateway_admin provider-key-list
echo "SELECT m.customer_id,j.kind,count(*),min(j.due_at) FROM message_jobs j JOIN messages m ON m.id=j.message_id GROUP BY 1,2 ORDER BY 1,2;" | gateway_sql
```

Existing wallets start at zero and historical messages remain unbilled. The imported `global` credential may serve **one** outbound customer. For additional customers follow [private credential registration](prepaid-operations.md#private-credentials). Only the environment account receives inbound polling. Verify sender permissions at the provider. Unsent jobs follow the current route and validity timers continue.

For each **additional** dedicated account only, register its credential like this. Skip this block for the existing global key. Keep the printed UUID and verify the resulting ownership before assigning it.

```fish
read -P 'Operator identifier: ' operator
read -P 'Unique nonsecret provider label: ' provider_label
read -s -P 'Dedicated provider secret: ' provider_secret
printf '%s' "$provider_secret" | gateway_admin provider-key-create --label "$provider_label" --actor "$operator"
set -e provider_secret
```

Repeat per outbound customer, including the test customer. Enter the internal provider UUID, never its secret. Skip any mutation already completed.

```fish
read -P 'Operator identifier: ' operator
read -P 'Customer UUID: ' customer
read -P 'Provider credential UUID: ' credential
gateway_admin sender-assignments --customer "$customer"
gateway_admin provider-balance --key "$credential"
gateway_admin customer-price-show --customer "$customer"
gateway_admin wallet-balance --customer "$customer"
```

Only assign an enabled and unassigned credential to its intended owner. Set the approved positive price in whole TOMAN per recipient.

```fish
gateway_admin provider-key-assign --key "$credential" --customer "$customer" --actor "$operator"
read -P 'Agreed unit price in TOMAN: ' price
gateway_admin customer-price-set --customer "$customer" --amount "$price" --actor "$operator"
gateway_admin customer-price-show --customer "$customer"
```

Only credit a verified deposit. Check outstanding refund headroom before large credits. Preserve the original receipt ID and arguments for any retry.

```fish
read -P 'Confirmed deposit in TOMAN: ' deposit
read -P 'Unique receipt ID: ' receipt
gateway_admin wallet-topup --customer "$customer" --amount "$deposit" --actor "$operator" --reason "Receipt $receipt" --idempotency-key "$receipt"
gateway_admin wallet-ledger --customer "$customer"
gateway_admin wallet-balance --customer "$customer"
gateway_admin provider-key-list
gateway_admin wallet-reconcile
```

## 6. Enable dispatch and test billing

Review every queued submission first. Dispatch can send old jobs immediately, even while public ingress is restricted. Keep other clients blocked. Set the following in `.env.app` only when authorized to resume live sending. Verify the approved positive `CANDOO_MESSAGES_PER_SECOND`, `CANDOO_REQUESTS_PER_SECOND` and status rate.

```dotenv
ADMISSION_CLOSED=false
CANDOO_SEND_ENABLED=true
CANDOO_STATUS_ENABLED=true
```

```fish
gateway_preflight
```

Require a pass, the same image, admission enabled and sending enabled. This second deployment includes another backup and interruption. Choose **one** command. For inbound disabled, run

```fish
env -u PREBUILT_IMAGE_ID -u CONFIRM_INBOUND CONFIRM_PRODUCTION=DEPLOY_JAZEBEH CONFIRM_LIVE_SEND=YES bash scripts/deploy-production.sh
```

For inbound enabled, run

```fish
env -u PREBUILT_IMAGE_ID CONFIRM_PRODUCTION=DEPLOY_JAZEBEH CONFIRM_LIVE_SEND=YES CONFIRM_INBOUND=YES bash scripts/deploy-production.sh
```

After `DEPLOYMENT PASS`, verify both health flags are true.

```fish
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
python3 scripts/production-canary.py --base https://api.jazebeh.ir
```

Allow the approved test client through ingress. The next command sends **two billable SMS** after interactive confirmation. Use the funded customer's key, its `snd_...` sender ID and two controlled phones. For a two-way test with inbound enabled, replace `--send` with `--end-to-end --reply-seconds 600`. Run only one mode.

```fish
read -P 'Test customer UUID: ' canary_customer
python3 scripts/production-canary.py --base https://api.jazebeh.ir --send --poll-seconds 600
gateway_admin wallet-ledger --customer "$canary_customer"
gateway_admin wallet-reconcile
gateway_admin unknown-list
```

Confirm receipts, two individual debits, no extra charge from replay, reports and any inbound replies. Preserve the private canary file on timeout. A fresh run sends new messages. Reopen regular traffic gradually. Monitor provider-specific backlog, database growth and settlement through the 18–24 hour window. Fresh status lookups do not settle charges.

## 7. Install the optional console database

The gateway works without the console. The deployment script leaves an absent console offline. Take a new backup before adding database roles. The following guard requires the public provider table and migration 009 and refuses to repeat bootstrap when the roles or schema already exist.

```fish
gateway_backup
```

```fish
function first_console_install
    set -l ready (echo "SELECT EXISTS(SELECT FROM public.schema_migrations WHERE version='009_processing_health.sql') AND to_regclass('public.provider_credentials') IS NOT NULL AND to_regnamespace('administration') IS NULL AND to_regrole('jazebeh_console') IS NULL AND to_regrole('jazebeh_operator') IS NULL;" | gateway_compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -qAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"')
    if test "$ready" != t
        echo 'Stop. Check gateway migrations, console schema and roles.'
        return 1
    end
    for migration in deploy/administration.sql deploy/admin-migrations/002_access.sql deploy/admin-migrations/003_totp_key.sql
        echo "Applying $migration"
        gateway_sql < "$migration"
        or return 1
    end
end
first_console_install
```

```fish
echo "SELECT version FROM administration.schema_migrations ORDER BY version;" | gateway_sql
```

Require versions 1, 2 and 3. Each file commits independently. If bootstrap succeeded and an upgrade failed, fix the cause and resume with the pending versioned files using `gateway_sql < deploy/admin-migrations/002_access.sql` and then `gateway_sql < deploy/admin-migrations/003_totp_key.sql` as applicable. Never recreate existing roles or drop the volume.

## 8. Set database passwords

Use two independent 64-character hexadecimal passwords from a password manager or two private runs of `openssl rand -hex 32`. The console role connects from the web service. A personal operator login administers accounts offline. The example uses `jazebeh_ops_amir`. Use a distinct login per trusted operator. Skip creation and password changes for existing, working accounts.

```fish
gateway_compose exec db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
```

Inside psql, run each line separately and answer both password prompts for each role.

```sql
SELECT current_database();
SET password_encryption = 'scram-sha-256';
\password jazebeh_console
CREATE ROLE jazebeh_ops_amir LOGIN INHERIT IN ROLE jazebeh_operator;
\password jazebeh_ops_amir
\q
```

## 9. Prepare the private network and console settings

```fish
cp -n deploy/admin.env.example .env.admin
chmod 600 .env.admin
docker ps --format '{{.Names}}'
console_compose run --rm --no-deps --pull never -T console --version
docker network inspect jazebeh_console_proxy --format '{{range .Containers}}{{println .Name .IPv4Address}}{{end}}'
```

The version command lets Compose create the private network without starting the web console. Confirm the trusted Nginx container name. The last reported name was `yamata-nginx-beta`. The block below connects it only if absent from that network. Adjust the name if needed.

```fish
set nginx_container yamata-nginx-beta
if not docker network inspect jazebeh_console_proxy --format '{{range .Containers}}{{println .Name}}{{end}}' | grep -Fxq "$nginx_container"
    docker network connect jazebeh_console_proxy "$nginx_container"
end
```

```fish
docker inspect -f '{{(index .NetworkSettings.Networks "jazebeh_console_proxy").IPAddress}}' "$nginx_container"
nano .env.admin
```

Use the reported private IP without a port or CIDR. Reserve a stable address in the Nginx deployment and persist the network attachment. Recheck after any proxy replacement. Do not copy the historical gateway egress address. Keep port 8090 unpublished.

For the shared Yamata edge, add the existing network to the **Nginx service in Yamata's Compose configuration**. Keep all its existing network memberships. Declare the additional network under top-level `networks`, for example:

```yaml
networks:
  console_proxy:
    external: true
    name: jazebeh_console_proxy
```

Inspect the network's IPAM configuration (`docker network inspect jazebeh_console_proxy --format '{{json .IPAM.Config}}'`). For a network provisioned with an explicit subnet, reserve an available peer address and set `ipv4_address` under the Nginx service's `networks.console_proxy` entry. If the current network cannot support the reservation, plan the network change with the edge owner. In the meantime recheck the assigned peer after each replacement, update `ADMIN_PROXY_IP` if it changed and recreate only the console. Validate the effective Yamata Compose configuration with its normal beta files and environment. A manual network connection lasts only for that container.

Fill the existing file using this table. Never paste secrets into chat or shell arguments. Preserve existing independent keys on a retry.

| Field | Value |
|---|---|
| `DATABASE_URL` | `postgresql://jazebeh_console:CONSOLE_PASSWORD@db:5432/jazebeh?sslmode=disable` with the console password and actual database name from step 8 |
| `API_KEY_PEPPER` and `PROVIDER_MASTER_KEY` | Copy the exact respective values from production `.env.app` |
| `CURSOR_SECRET`, `ADMIN_TOTP_KEY`, `ADMIN_AUTH_KEY` | Generate each independently with a separate `openssl rand -hex 32` |
| `ADMIN_PREFIX` | Generate once with `openssl rand -hex 24` and enter without slashes |
| `ADMIN_PROXY_IP` | Nginx address on `jazebeh_console_proxy` |
| `ADMIN_SMS_KEY` | Dedicated Candoo login SMS key, distinct from all customer credentials and the gateway environment key |
| `ADMIN_SMS_SENDER` | OTP-approved service number on that account, digits starting with 98 and no plus sign |
| `ADMIN_IDLE`, `ADMIN_LIFETIME`, `ADMIN_WRITES` | `15m`, `8h`, `false` respectively |

Back up the TOTP key and the other secrets separately from PostgreSQL. Leave the global gateway credential and worker flags out of this file. Keep the operator URL out of web service configuration.

## 10. Enroll a personal administrator

Create a private operator file **outside the checkout**. Keep the two lines below in plain Docker env-file format with no quotation marks. Replace the password and database name. Copy the exact same TOTP key from `.env.admin`.

```fish
mkdir -p -m 700 "$HOME/.config/jazebeh"
set operator_file "$HOME/.config/jazebeh/operator.env"
touch "$operator_file"
chmod 600 "$operator_file"
nano "$operator_file"
```

```dotenv
ADMIN_OPERATOR_URL=postgresql://jazebeh_ops_amir:OPERATOR_PASSWORD@db:5432/jazebeh?sslmode=disable
ADMIN_TOTP_KEY=SAME_VALUE_AS_ADMIN_TOTP_KEY_IN_ENV_ADMIN
```

Check the backend network name. The account command runs in a temporary container with no published ports. Use a private, unrecorded terminal. The command displays the authenticator seed **once**.

```fish
set backend (string join '' "$COMPOSE_PROJECT_NAME" _backend)
docker network inspect "$backend" --format '{{range .Containers}}{{println .Name}}{{end}}'
function admin_account
    docker run --rm -i --pull never --network "$backend" --env-file "$operator_file" jazebeh-gateway-mvp:local admin-account $argv
end
set admin_user amir
read -s -P 'New unique admin password, at least 15 characters: ' admin_password
read -s -P 'Verified admin phone in 989XXXXXXXXX format: ' admin_phone
printf '%s\n%s\n' "$admin_password" "$admin_phone" | admin_account create "$admin_user"
set enrollment_status $status
set -e admin_password admin_phone
echo "Enrollment exit code $enrollment_status"
```

Confirm exit code zero. Store the Base32 seed in the intended administrator's authenticator as time-based SHA-1, six digits, 30 seconds. Sync clocks. Verify enrollment before activation. Do not repeat create for an existing identity. If the seed is lost, follow [TOTP recovery](administration.md#totp-key-verification-and-recovery).

The next example grants full business permissions to an authorized platform administrator. Choose `auditor` instead for monitoring only. Administrative account management always stays with the offline operator.

```fish
printf '%s\n' platform | admin_account grant "$admin_user"
and admin_account activate "$admin_user"
```

## 11. Validate and start one read-only console

The first enrollment is required before `admin-check` can succeed. The check validates credentials and keys without sending an SMS.

```fish
console_compose config --quiet
and console_compose run --rm --no-deps --pull never -T console admin-check
and console_compose up -d --wait --wait-timeout 90 --no-build --no-deps --pull never console
console_compose ps console
gateway_preflight
```

Require a healthy console and a successful deployment preflight. The deployment script checks the console configuration only when it is running. On failure keep the proxy route disabled, inspect private logs and stop only the console with `console_compose stop console`.

## 12. Configure the existing HTTPS proxy

Find the shared Nginx configuration mounts. Edit the host's persistent configuration and save its previous version. The actual host paths must come from this inspection.

```fish
docker inspect -f '{{range .Mounts}}{{println .Source .Destination}}{{end}}' "$nginx_container"
cat deploy/admin-location.conf.example
```

1. Add `limit_req_zone $binary_remote_addr zone=jazebeh_console:10m rate=10r/s;` once inside the Nginx `http` block.
2. Copy the two location blocks from [the template](../deploy/admin-location.conf.example) to a protected include mounted inside Nginx. Replace both `PREFIX` placeholders with the actual `ADMIN_PREFIX`. Keep the private file outside version control and outside public document roots.
3. Include it only in the existing HTTPS server for `api.jazebeh.ir`. Preserve the customer locations, Docker DNS resolver, overwritten forwarding headers and disabled logging for the secret path. Verify real client IP handling, TLS, HSTS and shared-origin security. Do not expose the path over HTTP or to unknown hosts.

```fish
docker exec "$nginx_container" nginx -t
and docker exec "$nginx_container" nginx -s reload
python3 scripts/production-canary.py --base https://api.jazebeh.ir
```

Open `https://api.jazebeh.ir/ADMIN_PREFIX/` using the real prefix and trailing slash. Check login with password, CAPTCHA, live SMS and TOTP, permissions, logout and audit records. Use a workstation lock because stalled requests can defer browser cleanup. Verify customer traffic again. Keep `ADMIN_WRITES=false` until reviewed. If approved, change it to `true` and repeat the check and recreate **only** the console.

```fish
console_compose run --rm --no-deps --pull never -T console admin-check
and console_compose up -d --wait --wait-timeout 90 --no-build --no-deps --pull never --force-recreate console
```

If the real prefix appeared in a Git revision, generated diff or shared transcript, replace it. In a private terminal generate a fresh value with `openssl rand -hex 24`. Stage it in `.env.admin` and in both locations of the protected Nginx include. Keep only the include directive in the tracked Yamata template. Verify the include is mounted and readable by the Nginx configuration loader. Update the source used by the beta site generator as well as the active site so regeneration preserves the include. Keep a protected copy of the previous site outside included directories. Validate and recreate the console using the two commands above, then test and reload Nginx as in section 12. On validation failure restore the previous site before any reload and keep the console offline if the two configurations disagree. Confirm the former URL no longer serves the console.

## 13. Verify the installed release

From the gateway checkout on the server, define the section 1 helpers in the current Fish session. Run these read-only checks after the **last** console recreation or proxy change.

```fish
console_compose ps
gateway_preflight
console_compose run --rm --no-deps --pull never -T console admin-check
echo "SELECT version FROM administration.schema_migrations ORDER BY version;" | gateway_sql
gateway_compose exec -T app /app/jazebeh --version
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
```

For this release expect 1.1.0, administration versions 1, 2 and 3, three healthy services and a passing preflight and admin check. Verify public migrations and the running image ID with section 1. Match admission and sending flags to the intended operating mode. Only the gateway should publish a host port, bound to loopback.

Check the local TLS virtual host with its real hostname. This Fish block reads the prefix privately and supplies URLs to curl on stdin. The three status codes, in order, should be **200, 404, 200** for gateway health, the bare prefix and the console entry page.

```fish
function check_edge_routes
    read -s -P 'Private console prefix without slashes: ' -l prefix
    or return 1
    string match -qr '^[0-9a-f]{32,64}$' -- "$prefix"
    or return 1
    for route in /health "/$prefix" "/$prefix/"
        printf 'url = "https://api.jazebeh.ir%s"\n' "$route" | curl --config - --noproxy '*' --resolve api.jazebeh.ir:443:127.0.0.1 --max-time 10 -s -o /dev/null -w '%{http_code}\n'
        or return 1
    end
end
check_edge_routes
```

From the administrator's workstation with the checkout, run `python3 scripts/production-canary.py --base https://api.jazebeh.ir` through normal DNS. This default mode only checks health. If it times out while the three local checks pass, verify DNS, TCP/443 reachability and TLS from that workstation before retrying. A local 502 on the console route calls for checking both containers' network membership and Docker DNS. If the entry page returns an unexpected 404, compare the configured prefix, trailing slash, host and trusted peer IP in private.

Sign in from that workstation with the enrolled account. Complete the CAPTCHA, password, SMS and authenticator challenges, open a view allowed by its role, and confirm the displayed permissions and write mode match the intended configuration. For a platform administrator, confirm the session permissions include `configuration.update`. Checking the grant requires no change to admission or inbound processing. Sign out, verify that the protected view requires login again, and check the login and logout audit events on the next authorized session. Record the time, role, write mode and outcomes without recording the private URL, credentials or codes. Verify customer authentication with the section 1 sender check. Record delivery and billing separately using the authorized canary in section 6.

After enrollment or a prefix change, run `gateway_backup` and require its checksum to pass. The database dump omits cluster roles. In the same private Fish session, with the section 1 umask, export them separately:

```fish
set roles_dump "$BACKUP_DIR"/roles-(date -u +%Y%m%dT%H%M%SZ).sql
gateway_compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" pg_dumpall --roles-only -U "$POSTGRES_USER"' > "$roles_dump"
and test -s "$roles_dump"
and sha256sum "$roles_dump" > "$roles_dump.sha256"
and sha256sum -c "$roles_dump.sha256"
```

Protect the role export as a credential backup. Store encrypted off-host copies of the verified dumps and separately protect the gateway, console and operator settings, the persistent edge configuration and its private include. Verify recovery on an isolated database with provider traffic disabled. Record the backup identifiers and restore result in the private handoff. On later releases the deployment script coordinates a running console under the same Compose project.

## Recovery

* Keep public send routes restricted. Inspect the failed step, `gateway_compose ps -a`, private logs and migration versions. Verify backups. Never use `docker compose down -v`, delete the database, clear key verifiers or resubmit uncertain messages.
* Before migration, if the original schema, configuration and stopped container are confirmed unchanged, `gateway_compose start app` starts the old container. After migration, keep all writers billing-aware. Correct the failure and repeat the deployment with admission closed and sending disabled. A failure during the provider balance check can occur after migration 009 has committed.
* If only the console failed, keep it offline while the healthy gateway continues. Never repeat a successful bootstrap. Correct the pending upgrade, credentials, network or proxy and recheck before reopening.
* After any new financial or provider activity, restoring a snapshot can lose payments or duplicate sends. Restore in isolation, compare the ledger, idempotency records, correlation sequence, outstanding jobs and provider evidence before cutover.
