#!/usr/bin/env bash
# Requires the local PostgreSQL server tools, including btree_gist.
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
work=$(mktemp -d /tmp/jazebeh-console-test.XXXXXXXX)
trap 'pg_ctl -D "$work/data" stop -m fast >/dev/null 2>&1 || true; if [[ ! -e "$work/data/postmaster.pid" ]]; then rm -rf -- "$work"; fi' EXIT
initdb -D "$work/data" --no-locale -E UTF8 -A trust >/dev/null
pg_ctl -D "$work/data" -o "-c listen_addresses='' -k $work -p 55476" -l "$work/log" start
# Use a separate database because gateway upgrade tests install btree_gist in a private schema.
createdb -h "$work" -p 55476 gateway_test
TEST_DATABASE_URL="postgresql:///gateway_test?host=$work&port=55476" go test -race -count=1 -run '^TestPostgresGateway$' .
export PANEL_FRESH_CLUSTER_URL="postgresql:///postgres?host=$work&port=55476"
go test -race -count=1 -run '^TestPanel' .
export ADMIN_OPERATOR_URL="postgresql://jazebeh_operator@/postgres?host=$work&port=55476"
export ADMIN_TOTP_KEY
ADMIN_TOTP_KEY=$(printf '04%.0s' {1..32}) # Matches the disposable legacy enrollment in TestPanelPostgres.
export DATABASE_URL="postgresql://jazebeh_console@/postgres?host=$work&port=55476" DB_POOL_MAX=5 DB_POOL_MIN=0
export PROVIDER_MASTER_KEY="$(printf '01%.0s' {1..32})" API_KEY_PEPPER="$(printf '02%.0s' {1..32})"
export CURSOR_SECRET="$(printf '03%.0s' {1..32})" ADMIN_AUTH_KEY="$(printf '05%.0s' {1..32})"
export ADMIN_PREFIX="$(printf 'aa%.0s' {1..24})" ADMIN_PROXY_IP=192.0.2.1 ADMIN_SMS_KEY=fake ADMIN_SMS_SENDER=9812345
go build -o "$work/gateway" .
"$work/gateway" admin-check
PANEL_PIN_TEST_URL="$PANEL_FRESH_CLUSTER_URL" bash scripts/test-panel-deploy.sh
wrong=$(openssl rand -hex 32)
if ADMIN_TOTP_KEY="$wrong" "$work/gateway" admin-check 2>/dev/null; then exit 1; fi
if ADMIN_TOTP_KEY="$wrong" "$work/gateway" admin-account totp tester >/dev/null 2>&1; then exit 1; fi
if { openssl rand -hex 32; echo 989111111111; } | ADMIN_TOTP_KEY="$wrong" "$work/gateway" admin-account create demo >/dev/null 2>&1; then exit 1; fi
{ openssl rand -hex 32; echo 989111111111; } | "$work/gateway" admin-account create demo >/dev/null
echo support | "$work/gateway" admin-account grant demo
if echo supprot | "$work/gateway" admin-account revoke demo 2>/dev/null; then exit 1; fi
echo support | "$work/gateway" admin-account revoke demo
if echo support | "$work/gateway" admin-account revoke demo 2>/dev/null; then exit 1; fi
for op in activate disable unlock revoke-sessions remove; do
  "$work/gateway" admin-account "$op" demo
done
