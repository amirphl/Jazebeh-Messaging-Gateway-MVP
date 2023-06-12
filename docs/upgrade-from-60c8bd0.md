# Production upgrade from 60c8bd0

Use this once for a gateway on `60c8bd0cce3ef2827d293307b718ec93d64d8f44` with migrations 001–003 and no console. Schedule a maintenance window. Deploy the gateway first. The admin console is a separate, optional installation.

**Decide whether to proceed before the outage.** Every outbound customer now needs an exclusive provider credential, a positive unit price and a funded wallet. If several customers share the original Candoo key, arrange additional provider credentials and verify sender permissions first. Review [H4–H6 and the release checks](KNOWN-ISSUES.md). Rehearse the upgrade and restore on an isolated copy with external traffic and provider egress blocked. Measure the time for backup, table updates and index creation. Keep disk and WAL headroom.

## 1. Prepare an exact release

On the development machine, review and commit all intended changes, including new files. Run the [verification checklist](VERIFICATION.md#release-checklist) against a clean checkout, including `make verify` and `bash scripts/test-panel.sh`. Publish the tested revision to the production repository and record its full SHA. A pull of `a18d782` omits the latest fixes.

On the server, use Bash. Run each section separately and stop on any error or unexpected result. These defaults come from the [previous handoff](PRODUCTION-HANDOFF-2026-12.md). Confirm the actual directory, project, running image, database volume and Nginx network before changing anything. Use the same shell for the functions below.

```bash
cd /srv/Jazebeh-Messaging-Gateway-MVP
export COMPOSE_PROJECT_NAME=jazebeh-messaging-gateway-mvp
umask 077
gateway_compose() {
  docker compose -p "$COMPOSE_PROJECT_NAME" -f compose.yaml -f deploy/production.yaml "$@"
}
gateway_admin() {
  gateway_compose exec -T app /app/jazebeh admin "$@"
}
gateway_sql() {
  gateway_compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
}
git status --short --branch
git rev-parse HEAD
gateway_compose ps
docker inspect -f '{{.Image}}' "$(gateway_compose ps -q app)"
docker inspect -f '{{range .Mounts}}{{println .Name .Destination}}{{end}}' "$(gateway_compose ps -q db)"
gateway_sql <<'SQL'
SELECT version FROM public.schema_migrations ORDER BY version;
SELECT to_regnamespace('administration'), pg_database_size(current_database());
SELECT kind,count(*),min(due_at) FROM message_jobs GROUP BY kind;
SQL
gateway_admin customer-list
gateway_admin unknown-list
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
python3 scripts/production-canary.py --base https://api.jazebeh.ir
```

Expect a clean `main`, migrations through 003, no administration schema and the existing app and database. Resolve local overrides explicitly. If a console already exists, follow the [existing console procedure](administration.md#upgrading-an-existing-console) instead of bootstrapping it. Verify a known active customer key with the existing client's authenticated `GET /v1/senders` request and `senders:read` scope. Require HTTP 200 and the expected sender. The health-only canary above does not authenticate. Migration 008 pins the configured pepper and cannot detect an incorrect historical pepper on first use.

Keep the old image ID and a protected copy of the old configuration outside the checkout. Verify an encrypted off-host backup and restoration of the correlation sequence, jobs and idempotency records. Take a fresh backup before changing files.

```bash
mkdir -p -m 700 backups
dump="backups/before-prepaid-$(date -u +%Y%m%dT%H%M%SZ).dump"
sh scripts/backup.sh "$dump" && sha256sum -c "$dump.sha256"
```

Fetch only after reviewing the release. The following guard requires the tested revision to be reachable from the fetched main branch. If it fails, stop and investigate. Keep the existing volume and environment files.

```bash
read -r -p 'Tested full release SHA: ' RELEASE
(
  set -e
  [[ $RELEASE =~ ^[0-9a-f]{40}$ ]]
  [[ $(git branch --show-current) == main && -z $(git status --porcelain) ]]
  [[ $(git rev-parse HEAD) == 60c8bd0cce3ef2827d293307b718ec93d64d8f44 ]]
  git fetch origin main
  git merge-base --is-ancestor HEAD "$RELEASE"
  git merge-base --is-ancestor "$RELEASE" FETCH_HEAD
  for path in migrations/009_processing_health.sql deploy/admin-migrations/003_totp_key.sql \
              console_totp.go processing.go scripts/check-production-env.py
  do
    git cat-file -e "$RELEASE:$path"
  done
  git merge --ff-only "$RELEASE"
  [[ $(git rev-parse HEAD) == "$RELEASE" ]]
)
```

## 2. Configure the closed gateway

Edit the existing `.env.app` privately. Do not run `init-env.sh`, replace the file with the example, or change `.env.db`. Preserve the original `CANDOO_API_KEY` for historical submissions, `API_KEY_PEPPER`, `CURSOR_SECRET`, database credentials, correlation settings, provider timezone, proxy trust and approved rates.

* Add `PROVIDER_MASTER_KEY` only if absent. Generate an independent 32-byte secret with `openssl rand -hex 32` in a private terminal. Store it as 64 hex characters and back it up separately before migration. Never regenerate it on retry.
* Use a positive `MAX_DATABASE_BYTES` above the projected post-migration database size and below safe storage capacity. Check `MAX_PENDING_JOBS` against the backlog. Include space for two deployment backups, WAL and other host services.
* Remove obsolete `VERIFY_AFTER` and `UNKNOWN_REVIEW_AFTER`. Review the following defaults with the provider. The first status delay also affects outstanding lookups. Keep a positive, approved `CANDOO_STATUS_REQUESTS_PER_SECOND` for status processing. The example assumes status checks are authorized and inbound was off. If inbound is already in use, preserve its settings and add `CONFIRM_INBOUND=YES` to **both** deployment commands.

```dotenv
ADMISSION_CLOSED=true
CANDOO_SEND_ENABLED=false
CANDOO_STATUS_ENABLED=true
CANDOO_INBOUND_ENABLED=false
CANDOO_STATUS_INITIAL_DELAY=18h
CANDOO_STATUS_RETENTION=24h
CANDOO_STATUS_RETRY_INITIAL=1m
CANDOO_STATUS_RETRY_MAX=30m
CANDOO_STATUS_PENDING_INTERVAL=15m
CANDOO_STATUS_FINAL_MARGIN=5m
```

```bash
chmod 600 .env.app .env.db
bash scripts/deploy-production.sh --check
```

Require `PREFLIGHT PASS`, the correct project and `send=false`. Confirm that the reported ID for `jazebeh-gateway-mvp:local` matches the tested release. Updating the checkout alone leaves the old image and its embedded migrations unchanged. The check validates host resources and configuration. It does not migrate or test provider access. File edits leave the running old gateway unchanged.

## 3. Migrate during maintenance

Pause client submissions and block public send requests at the existing ingress, including batch sends. Keep this restriction until the canary passes. Stop other writers and drain old submissions where possible. Record outstanding jobs and investigate uncertain sends without resubmitting. The script manages only this Compose project.

```bash
CONFIRM_PRODUCTION=DEPLOY_JAZEBEH bash scripts/deploy-production.sh
```

The script checks the supplied local image, stops the app, takes another checksummed database dump, applies embedded migrations 004–009, checks provider balance when enabled and waits for gateway health. No intermediate release or manual gateway SQL is needed. Record the printed backup path, verify its checksum and protect the dump off-host. If the script fails, go to recovery below.

```bash
gateway_compose ps
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
python3 scripts/production-canary.py --base https://api.jazebeh.ir
gateway_sql <<'SQL'
SELECT version FROM public.schema_migrations ORDER BY version;
SELECT observed_at,leader_pid,sending_enabled,status_enabled,inbound_enabled,admission_open FROM gateway_activity;
SELECT kind,count(*),min(due_at) FROM message_jobs GROUP BY kind;
SQL
gateway_admin provider-key-list
gateway_admin unknown-list
gateway_admin wallet-reconcile
```

Require migration 009, a fresh leader heartbeat, HTTP 200, `admission_open=false`, `sending_enabled=false` and successful reconciliation. Repeat the authenticated sender check with the same customer key. If loopback works and public HTTPS fails, check Nginx upstream resolution after container replacement. Verify the actual trusted peer and test the configuration before any shared proxy reload.

## 4. Prepare each outbound customer

Migration 004 creates empty wallets. Historical messages remain unbilled. Migration 005 removes the shared fallback. The imported `global` key can belong to **one** outbound customer. For additional customers use [private credential registration](prepaid-operations.md#private-credentials). Only the environment account receives inbound polling. Unsent work follows the assigned route and its validity timer continues during maintenance.

Set the variables below from approved records. Use a customer UUID, a provider credential UUID from `provider-key-list`, an identified operator, a positive price in whole TOMAN per recipient and a verified deposit in TOMAN. Inspect the sender assignments, provider balance and ownership before assigning an enabled, unassigned key. Skip operations already completed.

```bash
gateway_admin sender-assignments --customer "${CUSTOMER:?}"
gateway_admin provider-balance --key "${PROVIDER_KEY_ID:?}"
gateway_admin provider-key-assign --key "$PROVIDER_KEY_ID" --customer "$CUSTOMER" --actor "${OPERATOR:?}"
gateway_admin customer-price-set --customer "$CUSTOMER" --amount "${PRICE_TOMAN:?}" --actor "$OPERATOR"
gateway_admin customer-price-show --customer "$CUSTOMER"
```

Only post an actual confirmed deposit. Use a stable, unique receipt reference. Retry an uncertain top-up with identical arguments and the same idempotency key. Verify refund headroom for large credits.

```bash
gateway_admin wallet-topup --customer "${CUSTOMER:?}" --amount "${DEPOSIT_TOMAN:?}" \
  --reason "${RECEIPT_REASON:?}" --actor "${OPERATOR:?}" --idempotency-key "${RECEIPT_ID:?}"
gateway_admin wallet-balance --customer "$CUSTOMER"
gateway_admin wallet-ledger --customer "$CUSTOMER"
gateway_admin provider-key-list
gateway_admin wallet-reconcile
```

## 5. Resume dispatch and verify billing

Keep non-canary clients blocked at ingress. Review **all** pending sends first. Enabling dispatch can immediately deliver previously queued work even with ingress closed. Only after approval, edit `.env.app` to set `ADMISSION_CLOSED=false`, `CANDOO_SEND_ENABLED=true` and `CANDOO_STATUS_ENABLED=true`. Confirm positive contracted message, request and status rates. Repeat preflight and deploy the same SHA. This second deployment includes another backup and interruption.

```bash
bash scripts/deploy-production.sh --check
```

After a pass with `send=true`, include the inbound confirmation if applicable.

```bash
CONFIRM_PRODUCTION=DEPLOY_JAZEBEH CONFIRM_LIVE_SEND=YES bash scripts/deploy-production.sh
curl --noproxy '*' -fsS http://127.0.0.1:8080/health
python3 scripts/production-canary.py --base https://api.jazebeh.ir
```

Require both health flags to be true. Allow only the authorized canary through ingress. For two approved phones, the following sends **two billable SMS** after interactive confirmation. Use the assigned `snd_...` sender ID. If testing inbound too, replace `--send` with `--end-to-end --reply-seconds 600` and follow the [two-phone procedure](../README.md#production-canary). Choose one mode.

```bash
python3 scripts/production-canary.py --base https://api.jazebeh.ir --send --poll-seconds 600
gateway_admin wallet-ledger --customer "${CANARY_CUSTOMER:?}"
gateway_admin wallet-reconcile
gateway_admin unknown-list
```

Check receipts, one debit per accepted canary message, idempotent replays, reports and provider-specific queue ages. A fresh lookup does not settle a charge. Monitor the first delayed settlement window and any refunds. Preserve the private canary record on uncertainty. A new run can send twice more. Restore regular traffic gradually after the checks pass.

## 6. Install the optional console separately

The deployment script leaves an absent console offline. For a first installation only, verify the administration schema and roles are absent, take a fresh backup and run the following as the database administrator. Each file commits independently. If one fails, investigate and resume at the pending file.

```bash
gateway_sql < deploy/administration.sql &&
  gateway_sql < deploy/admin-migrations/002_access.sql &&
  gateway_sql < deploy/admin-migrations/003_totp_key.sql
gateway_compose exec db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
```

In interactive psql verify versions 1–3, set a private password with `\password jazebeh_console`, and provision individual operator logins inheriting `jazebeh_operator`. Exit with `\q`. Follow [first installation steps 4–9](administration.md#install-on-a-new-or-existing-deployment) for `.env.admin`, personal enrollment, `admin-check`, one replica, the private Nginx network and HTTPS. Use a dedicated SMS account, independently backed-up TOTP key and `ADMIN_WRITES=false`. Keep port 8090 unpublished. Verify login, audit, permission denials, workstation locking and customer traffic before enabling writes. Subsequent deployments coordinate a running console automatically.

## Recovery

Keep ingress restricted on any failure. Inspect the failing step, `gateway_compose ps -a`, private app logs, database migration versions and backup checksums. The script can leave the app stopped. Preserve the original image, secrets and both pre-upgrade backups. Never run `docker compose down -v`, reset the database or clear key verifiers.

Before migration, if the original schema and stopped container are confirmed unchanged, restore the original settings and use `gateway_compose start app` to restart that container. After migration, prefer a compatible forward fix with admission closed and sending disabled. Do not start the old gateway against the upgraded database. After any new financial posting or provider activity, a snapshot restore can lose payments or duplicate sends. Restore in isolation, compare ledger, sequence, jobs and provider evidence, and reconcile before any cutover.
