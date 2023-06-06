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
ADMIN_TOTP_KEY=$(openssl rand -hex 32)
go build -o "$work/gateway" .
{ openssl rand -hex 32; echo 989111111111; } | "$work/gateway" admin-account create demo >/dev/null
echo support | "$work/gateway" admin-account grant demo
if echo supprot | "$work/gateway" admin-account revoke demo 2>/dev/null; then exit 1; fi
echo support | "$work/gateway" admin-account revoke demo
if echo support | "$work/gateway" admin-account revoke demo 2>/dev/null; then exit 1; fi
for op in activate disable unlock revoke-sessions remove; do
  "$work/gateway" admin-account "$op" demo
done
