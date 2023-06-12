#!/usr/bin/env bash
# Exercise deployment ordering without contacting a Docker daemon or the network.
set -euo pipefail
unset PREBUILT_IMAGE_ID
umask 077
cd "$(dirname "$0")/.."
work=$(mktemp -d /tmp/jazebeh-deploy-test.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
if [[ ${CHECK_REAL_COMPOSE:-0} == 1 ]]; then export REAL_DOCKER=$(command -v docker); fi
export PATH="$work/bin:$PATH" PROJECT_DIR="$work" COMPOSE_PROJECT_NAME="test-${work##*.}"
COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME,,}
mkdir -p "$work/bin" "$work/deploy/admin-migrations"
touch "$work"/{deploy/admin-migrations/002_access.sql,deploy/admin-migrations/003_totp_key.sql}
cp compose.yaml "$work/"
cp deploy/{production,admin}.yaml "$work/deploy/"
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
cat >> "$work/.env.admin" <<ENV
ADMIN_SMS_KEY=fake-sms-test-key
ADMIN_PROXY_IP=192.0.2.1
ADMIN_PREFIX=$(printf 'aa%.0s' {1..24})
ADMIN_TOTP_KEY=$(printf '04%.0s' {1..32})
ADMIN_AUTH_KEY=$(printf '05%.0s' {1..32})
ADMIN_SMS_SENDER=9812345
ADMIN_IDLE=1m3.5s
ADMIN_LIFETIME=8h
ADMIN_WRITES=false
ENV
cp "$work/.env.admin" "$work/valid"
python3 -c "import hmac; print(hmac.digest(bytes([4])*32,b'jazebeh/admin-totp/v1','sha256').hex())" > "$work/verifier"
cat > "$work/bin/docker" <<'MOCK'
#!/usr/bin/env bash
set -eu
echo "$*" >> trace
case "$*" in
 'version --format '*) echo linux/amd64;;
 'image inspect --format {{.Id}} jazebeh-gateway-mvp:local')
   if [[ -f changed ]]; then echo changed; else cut -d' ' -f1 local-image; fi;;
 'image inspect --format '*" jazebeh-gateway-mvp:local") cat local-image;;
 'image inspect --format '*) cat metadata;;
 'image tag '*) echo "$3 linux/amd64" > local-image;;
 *' config --format json')
   if [[ -n ${REAL_DOCKER:-} ]]; then exec "$REAL_DOCKER" "$@"; fi
   python3 - <<'PYENV'
import json, pathlib
def env(name):
    return dict(line.split('=', 1) for line in pathlib.Path('.env.'+name).read_text().splitlines())
print(json.dumps({'services': {k: {'environment': env(v)} for k,v in
    [('app','app'), ('db','db'), ('console','admin')]}}))
PYENV
   ;;
 *'psql -X -qAt'*)
   if [[ -n ${PANEL_PIN_TEST_URL:-} && $(cat verifier) != legacy ]]; then
     exec psql -X -qAt -v ON_ERROR_STOP=1 "$PANEL_PIN_TEST_URL"
   fi
   cat >/dev/null; cat verifier;;
 *'console admin-check') [[ ! -f bad_candidate ]];;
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
export MIN_MEMORY_GIB=1 MIN_DISK_GIB=1 CONFIRM_PRODUCTION=DEPLOY_JAZEBEH
touch "$work/active"
# The normal deployment must work with a plain local tag, no Git checkout,
# revision label, Dockerfile or Go module files.
for arg in --check ''; do
  if bash scripts/deploy-production.sh ${arg:+"$arg"} > "$work/report" 2>&1; then exit 1; fi
  grep -q 'Missing local image jazebeh-gateway-mvp:local' "$work/report"
done
echo 'test-image linux/arm64' > "$work/local-image"
if bash scripts/deploy-production.sh --check > "$work/report" 2>&1; then exit 1; fi
grep -q 'must match Docker platform' "$work/report"
echo 'test-image linux/amd64' > "$work/local-image"
touch "$work/changed"
if bash scripts/deploy-production.sh > "$work/report" 2>&1; then exit 1; fi
grep -q 'changed during deployment' "$work/report"
rm "$work/changed"
if grep -Eq '^build |^pull |^image tag | stop | up | run |pg_dump' "$work/trace"; then exit 1; fi
echo 'PASS missing, incompatible or replaced local image rejected before service changes'
bash scripts/deploy-production.sh --check > "$work/report" 2>&1 || { cat "$work/report"; exit 1; }
for invalid in ADMIN_PREFIX=short ADMIN_PROXY_IP=invalid ADMIN_PROXY_IP=0.0.0.0 ADMIN_AUTH_KEY=test \
  ADMIN_TOTP_KEY=wrong ADMIN_SMS_SENDER=123 ADMIN_IDLE=59s ADMIN_LIFETIME=25h ADMIN_LIFETIME=1m \
  ADMIN_WRITES=yes ADMIN_IDLE=1second CURSOR_SECRET=bad \
  "ADMIN_AUTH_KEY=$(printf '04%.0s' {1..32})" "ADMIN_TOTP_KEY=$(printf '06%.0s' {1..32})"; do
  sed "s/^${invalid%%=*}=.*/$invalid/" "$work/valid" > "$work/.env.admin"
  if bash scripts/deploy-production.sh --check > "$work/report" 2>&1; then
    echo "Accepted invalid ${invalid%%=*}"; exit 1
  fi
  grep -q 'Environment validation failed' "$work/report" || { cat "$work/report"; exit 1; }
  if grep -Eq 'fake-sms-test-key|040404040404|060606060606' "$work/report"; then exit 1; fi
done
cp "$work/valid" "$work/.env.admin"
echo 'PASS configuration and verifier checks'
touch "$work/bad_candidate"
echo legacy > "$work/verifier"
if bash scripts/deploy-production.sh > "$work/report" 2>&1; then exit 1; fi
grep -q 'console admin-check' "$work/trace"
if grep -Eq 'stop console|stop app|app migrate|pg_dump' "$work/trace"; then exit 1; fi
echo 'PASS candidate rejected before shutdown'
rm "$work/bad_candidate" "$work/active"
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
    awk '/console admin-check/{check=NR} /stop console/ && !stop{stop=NR} /stop app/{app=NR} /pg_dump/{backup=NR} /app migrate/{mig=NR} /psql -X/{panel=NR} /force-recreate/{up=NR}
         END {exit !(check && check<stop && stop<app && app<backup && backup<mig && mig<panel && panel<up)}' "$work/trace"
  fi
  grep -q 'image inspect .*jazebeh-gateway-mvp:local' "$work/trace"
  grep -q 'app migrate' "$work/trace"
  if grep -Eq '^build |^pull |^image tag | compose build ' "$work/trace"; then exit 1; fi
  if grep -E ' (run|up) ' "$work/trace" | grep -v -- '--pull never'; then exit 1; fi
  if grep ' up ' "$work/trace" | grep -v -- '--no-build'; then exit 1; fi
  echo "PASS $scenario with the supplied local image"
done

# Test an offline deployment with the same gateway and console image.
rm -f "$work/unhealthy"
touch "$work/active"
git -C "$work" init -q
git -C "$work" add compose.yaml deploy
git -C "$work" -c user.name=test -c user.email=test@example.invalid commit -qm fixture
revision=$(git -C "$work" rev-parse HEAD)
image="sha256:$(printf 'ab%.0s' {1..32})"
: > "$work/trace"
for metadata in "$image linux/arm64 $revision" "$image linux/amd64 wrong" "wrong linux/amd64 $revision"; do
  echo "$metadata" > "$work/metadata"
  if PREBUILT_IMAGE_ID="$image" bash scripts/deploy-production.sh > "$work/report" 2>&1; then exit 1; fi
  grep -q 'does not match' "$work/report" || { cat "$work/report"; exit 1; }
done
echo "$image linux/amd64 $revision" > "$work/metadata"
for invalid in '' jazebeh-gateway-mvp:local; do
  if PREBUILT_IMAGE_ID="$invalid" bash scripts/deploy-production.sh > "$work/report" 2>&1; then exit 1; fi
  grep -q 'Invalid PREBUILT_IMAGE_ID' "$work/report"
done
export PREBUILT_IMAGE_ID="$image"
bash scripts/deploy-production.sh --check > "$work/report" 2>&1 || { cat "$work/report"; exit 1; }
if grep -Eq '^build |^image tag | stop | up | run |pg_dump' "$work/trace"; then exit 1; fi
bash scripts/deploy-production.sh > "$work/report" 2>&1 || { cat "$work/report"; exit 1; }
grep -q "^image tag $image jazebeh-gateway-mvp:local$" "$work/trace"
grep -q 'app migrate' "$work/trace"
grep -q 'console admin-check' "$work/trace"
grep -q 'force-recreate.*console' "$work/trace"
if grep -q '^build ' "$work/trace" || grep -E ' (run|up) ' "$work/trace" | grep -v -- '--pull never'; then exit 1; fi
echo 'PASS prebuilt image verification and deployment without registry pulls'
