#!/usr/bin/env bash
# Exercise deployment ordering without contacting a Docker daemon or the network.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
work=$(mktemp -d /tmp/jazebeh-deploy-test.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
export PATH="$work/bin:$PATH" PROJECT_DIR="$work" COMPOSE_PROJECT_NAME="test-${work##*.}"
COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME,,}
mkdir -p "$work/bin" "$work/deploy/admin-migrations"
touch "$work"/{compose.yaml,Dockerfile,go.mod,go.sum,deploy/production.yaml,deploy/admin.yaml,deploy/admin-migrations/002_access.sql}
cat > "$work/.env.db" <<'ENV'
POSTGRES_USER=owner
POSTGRES_DB=postgres
POSTGRES_PASSWORD=test
APP_DB_PASSWORD=test
ENV
cat > "$work/.env.app" <<EOF2
APP_PORT=8080
DATABASE_URL=postgresql://jazebeh_app:test@db:5432/postgres
CANDOO_BASE_URL=https://example.invalid
CANDOO_TIMEZONE=UTC
CANDOO_CORRELATION_START=0
MAX_PENDING_JOBS=1000
MAX_DATABASE_BYTES=10000
API_KEY_PEPPER=$(printf '01%.0s' {1..32})
PROVIDER_MASTER_KEY=$(printf '02%.0s' {1..32})
CURSOR_SECRET=$(printf '03%.0s' {1..32})
EOF2
sed 's/jazebeh_app/jazebeh_console/' "$work/.env.app" > "$work/.env.admin"
cat >> "$work/.env.admin" <<'ENV'
ADMIN_SMS_KEY=test
ADMIN_PROXY_IP=192.0.2.1
ADMIN_PREFIX=test
ADMIN_TOTP_KEY=test
ADMIN_AUTH_KEY=test
ADMIN_SMS_SENDER=test
ENV
cat > "$work/bin/docker" <<'MOCK'
#!/usr/bin/env bash
set -eu
echo "$*" >> trace
case "$*" in
 'ps -q '*) if [[ -f active ]]; then echo console_id; fi;;
 'info --format '*) echo "$PWD";;
 'inspect -f '*Running*) echo true;;
 'inspect -f '*Health*) echo healthy;;
 'inspect -f '*) echo test-image;;
 *' ps -a -q app') echo app_id;;
 *' ps -a -q db'|*' ps -q db') echo db_id;;
 *' stop console') rm -f active;;
 *pg_dump*) echo backup;;
 *' --force-recreate '*console) touch active; [[ ! -f unhealthy ]];;
esac
MOCK
printf '#!/bin/sh\nexit 0\n' > "$work/bin/curl"
cp "$work/bin/curl" "$work/bin/ss"
chmod 700 "$work/bin/"*
export HTTP_PROXY=http://example.invalid MIN_MEMORY_GIB=1 MIN_DISK_GIB=1 CONFIRM_PRODUCTION=DEPLOY_JAZEBEH
for scenario in disabled running unhealthy; do
  : > "$work/trace"
  if [[ $scenario != disabled ]]; then touch "$work/active"; fi
  if [[ $scenario == unhealthy ]]; then touch "$work/unhealthy"; fi
  rc=0
  bash scripts/deploy-production.sh > "$work/report" 2>&1 || rc=$?
  if [[ $scenario == unhealthy ]]; then
    [[ $rc != 0 && ! -f "$work/active" ]] && grep -q 'Console failed health checks' "$work/report" || { cat "$work/report"; exit 1; }
  else
    [[ $rc == 0 ]] || { cat "$work/report"; exit 1; }
  fi
  if [[ $scenario == disabled ]]; then
    if grep -Eq 'stop console|force-recreate|admin.yaml' "$work/trace"; then exit 1; fi
  else
    awk '/stop console/ && !stop{stop=NR} /stop app/{app=NR} /pg_dump/{backup=NR} /app migrate/{mig=NR} /psql -X/{panel=NR} /force-recreate/{up=NR}
         END {exit !(stop && stop<app && app<backup && backup<mig && mig<panel && panel<up)}' "$work/trace"
  fi
  echo "PASS $scenario"
done
