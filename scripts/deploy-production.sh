#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

usage() {
  cat <<'EOF'
Usage:
  bash scripts/deploy-production.sh --check
  CONFIRM_PRODUCTION=DEPLOY_JAZEBEH bash scripts/deploy-production.sh

Required when provider features are enabled:
  CONFIRM_LIVE_SEND=YES       Confirm production SMS submission
  CONFIRM_INBOUND=YES         Confirm production inbound synchronization

Optional environment:
  PROJECT_DIR=/srv/Jazebeh-Messaging-Gateway-MVP
  COMPOSE_PROJECT_NAME=jazebeh-messaging-gateway-mvp
  HTTP_PROXY=http://127.0.0.1:12334
  HTTPS_PROXY=http://127.0.0.1:12334
  BACKUP_DIR=/srv/Jazebeh-Messaging-Gateway-MVP/backups
  MIN_MEMORY_GIB=10
  MIN_DISK_GIB=20

The script uses only the named project, creates a backup before migration, and
never runs compose down, deletes volumes, edits Nginx, or touches other projects.
Proxy values are used only as Docker build arguments.
EOF
}

if [[ ${1:-} == --help || ${1:-} == -h ]]; then
  usage
  exit 0
fi

CHECK_ONLY=0
if [[ ${1:-} == --check ]]; then
  CHECK_ONLY=1
elif (($#)); then
  usage >&2
  exit 2
fi

STEP=initialization
on_error() {
  local rc=$?
  printf '\nDEPLOYMENT ERROR: step=%s line=%s exit=%s command=%s\n' \
    "$STEP" "$1" "$rc" "$2" >&2
  exit "$rc"
}
trap 'on_error "$LINENO" "$BASH_COMMAND"' ERR

fail() {
  printf 'DEPLOYMENT ERROR: %s\n' "$*" >&2
  exit 1
}

PROJECT_DIR=${PROJECT_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}
COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-jazebeh-messaging-gateway-mvp}
BACKUP_DIR=${BACKUP_DIR:-$PROJECT_DIR/backups}
MIN_MEMORY_GIB=${MIN_MEMORY_GIB:-10}
MIN_DISK_GIB=${MIN_DISK_GIB:-20}
[[ $COMPOSE_PROJECT_NAME =~ ^[a-z0-9][a-z0-9_-]+$ ]] || fail "Invalid COMPOSE_PROJECT_NAME"
[[ $MIN_MEMORY_GIB =~ ^[1-9][0-9]*$ ]] || fail "MIN_MEMORY_GIB must be a positive integer"
[[ $MIN_DISK_GIB =~ ^[1-9][0-9]*$ ]] || fail "MIN_DISK_GIB must be a positive integer"
cd "$PROJECT_DIR"

STEP="Check required tools and files"
for command_name in docker python3 curl ss sha256sum stat df awk flock; do
  command -v "$command_name" >/dev/null 2>&1 || fail "Missing command: $command_name"
done
for path in compose.yaml deploy/production.yaml Dockerfile go.mod go.sum .env.app .env.db; do
  [[ -f $path ]] || fail "Missing required file: $PROJECT_DIR/$path"
done
for path in .env.app .env.db; do
  mode=$(stat -c '%a' "$path")
  (( (8#$mode & 8#077) == 0 )) || fail "$path must be mode 600; run chmod 600 $path"
done
docker info >/dev/null 2>&1 || fail "Docker is not available to the current user"
docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 is required"

# Only coordinate an already-running console. A secrets file alone never enables it.
running_console() {
  docker ps -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --filter "label=com.docker.compose.service=console"
}
console_id=$(running_console)
if [[ -n $console_id ]]; then
  [[ $console_id != *$'\n'* ]] || fail "Multiple administration replicas are unsupported"
  [[ -f .env.admin && -f deploy/admin.yaml && -f deploy/admin-migrations/002_access.sql ]] || fail "Active console requires its environment, overlay and migration"
  mode=$(stat -c '%a' .env.admin)
  (( (8#$mode & 8#077) == 0 )) || fail ".env.admin must be private"
fi

STEP="Validate environment without printing secrets"
ENV_SUMMARY=$(python3 - "$console_id" <<'PY'
import datetime
import ipaddress
import pathlib
import re
import sys
import urllib.parse
import zoneinfo


def load(name):
    values = {}
    for number, original in enumerate(pathlib.Path(name).read_text().splitlines(), 1):
        line = original.strip()
        if not line or line.startswith('#'):
            continue
        if line.startswith('export '):
            line = line[7:].lstrip()
        if '=' not in line:
            raise ValueError(f'{name}:{number} is not KEY=VALUE')
        key, value = line.split('=', 1)
        key = key.strip()
        value = value.strip()
        if not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*', key):
            raise ValueError(f'{name}:{number} has an invalid key')
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ('\"', "'"):
            value = value[1:-1]
        values[key] = value
    return values


def require(values, *keys):
    for key in keys:
        if not values.get(key, '').strip():
            raise ValueError(f'{key} is required and must not be empty')


def boolean(values, key):
    value = values.get(key, 'false').lower()
    if value not in ('true', 'false'):
        raise ValueError(f'{key} must be true or false')
    return value == 'true'


def positive(values, key, allow_zero=False):
    try:
        number = int(values.get(key, '0'))
    except ValueError:
        raise ValueError(f'{key} must be an integer')
    if number < 0 or (number == 0 and not allow_zero):
        raise ValueError(f'{key} must be ' + ('nonnegative' if allow_zero else 'positive'))
    return number


try:
    app = load('.env.app')
    db = load('.env.db')
    require(app, 'APP_PORT', 'DATABASE_URL', 'API_KEY_PEPPER', 'CURSOR_SECRET',
            'CANDOO_BASE_URL', 'CANDOO_TIMEZONE',
            'CANDOO_CORRELATION_START', 'MAX_PENDING_JOBS', 'MAX_DATABASE_BYTES')
    require(db, 'POSTGRES_DB', 'POSTGRES_USER', 'POSTGRES_PASSWORD', 'APP_DB_PASSWORD')
    if db['POSTGRES_USER'] == 'jazebeh_app':
        raise ValueError('POSTGRES_USER must be a separate bootstrap administrator')
    if app['APP_PORT'] != '8080':
        raise ValueError('APP_PORT must be 8080 to match the loopback Compose mapping')
    for key in ('API_KEY_PEPPER', 'CURSOR_SECRET'):
        value = app[key]
        if len(value) < 64 or len(value) % 2 or not re.fullmatch(r'[0-9a-fA-F]+', value):
            raise ValueError(f'{key} must be hex encoding of at least 32 bytes')
    master = app.get('PROVIDER_MASTER_KEY', '')
    if not re.fullmatch(r'[0-9a-fA-F]{64}', master) or master.lower() in (app['API_KEY_PEPPER'].lower(), app['CURSOR_SECRET'].lower()):
        raise ValueError('PROVIDER_MASTER_KEY must be an independent 32-byte hex secret')
    if any(marker in app.get('CANDOO_API_KEY', '').upper() for marker in ('YOUR_', 'PASTE', 'CHANGE_ME')):
        raise ValueError('CANDOO_API_KEY still contains a placeholder')
    url = urllib.parse.urlparse(app['CANDOO_BASE_URL'])
    if url.scheme != 'https' or not url.hostname or url.username or url.query or url.fragment or url.path not in ('', '/'):
        raise ValueError('CANDOO_BASE_URL must be a bare HTTPS origin')
    if boolean(app, 'ALLOW_INSECURE_PROVIDER_HTTP'):
        raise ValueError('ALLOW_INSECURE_PROVIDER_HTTP must be false in production')
    for key in ('API_KEY_PEPPER', 'CURSOR_SECRET'):
        if app[key] == app.get('CANDOO_API_KEY', ''):
            raise ValueError('Provider and application secrets must be different')
    for cidr in app.get('TRUSTED_PROXY_CIDRS', '').split(','):
        if cidr.strip():
            ipaddress.ip_network(cidr.strip(), strict=False)
    zoneinfo.ZoneInfo(app['CANDOO_TIMEZONE'])
    positive(app, 'CANDOO_CORRELATION_START', allow_zero=True)
    positive(app, 'MAX_PENDING_JOBS')
    positive(app, 'MAX_DATABASE_BYTES')
    send = boolean(app, 'CANDOO_SEND_ENABLED')
    status = boolean(app, 'CANDOO_STATUS_ENABLED')
    inbound = boolean(app, 'CANDOO_INBOUND_ENABLED')
    if inbound:
        require(app, 'CANDOO_API_KEY')
    if send and not status:
        raise ValueError('CANDOO_STATUS_ENABLED=true is required when sending is enabled')
    if send:
        positive(app, 'CANDOO_MESSAGES_PER_SECOND')
        positive(app, 'CANDOO_REQUESTS_PER_SECOND')
    if status:
        positive(app, 'CANDOO_STATUS_REQUESTS_PER_SECOND')
    if inbound:
        positive(app, 'CANDOO_INBOUND_REQUESTS_PER_SECOND')
        require(app, 'INBOUND_START_AT')
        datetime.datetime.fromisoformat(app['INBOUND_START_AT'].replace('Z', '+00:00'))
    database_url = urllib.parse.urlparse(app['DATABASE_URL'])
    if database_url.scheme not in ('postgres', 'postgresql') or database_url.hostname != 'db':
        raise ValueError('DATABASE_URL must use the Compose db hostname')
    if database_url.port != 5432:
        raise ValueError('DATABASE_URL must use db:5432')
    if database_url.username != 'jazebeh_app':
        raise ValueError('DATABASE_URL must use the jazebeh_app role')
    if urllib.parse.unquote(database_url.password or '') != db['APP_DB_PASSWORD']:
        raise ValueError('DATABASE_URL password does not match APP_DB_PASSWORD')
    if database_url.path.lstrip('/') != db['POSTGRES_DB']:
        raise ValueError('DATABASE_URL database does not match POSTGRES_DB')
    if sys.argv[1]:
        admin = load('.env.admin')
        require(admin, 'ADMIN_SMS_KEY', 'ADMIN_PROXY_IP', 'ADMIN_PREFIX', 'ADMIN_TOTP_KEY',
                'ADMIN_AUTH_KEY', 'ADMIN_SMS_SENDER', 'DATABASE_URL', 'CURSOR_SECRET')
        for key in ['PROVIDER_MASTER_KEY','API_KEY_PEPPER']:
            if admin.get(key,'').lower() != app[key].lower():
                raise ValueError(f'Console {key} mismatch')
        if admin['ADMIN_SMS_KEY'] == app.get('CANDOO_API_KEY'):
            raise ValueError('Dedicated admin SMS credentials required')
        panel_db = urllib.parse.urlparse(admin['DATABASE_URL'])
        if (panel_db.hostname, panel_db.port, panel_db.path, panel_db.username) != ('db',5432,database_url.path,'jazebeh_console'):
            raise ValueError('Console must use the restricted role on the gateway database')
    print('true' if send else 'false', 'true' if status else 'false', 'true' if inbound else 'false', app['APP_PORT'], 'true' if app.get('CANDOO_API_KEY') else 'false')
except (ValueError, KeyError, zoneinfo.ZoneInfoNotFoundError) as error:
    sys.exit(f'Environment validation failed: {error}')
PY
)
read -r SEND_ENABLED STATUS_ENABLED INBOUND_ENABLED APP_PORT HAS_ENV_KEY <<<"$ENV_SUMMARY"

COMPOSE=(docker compose --project-name "$COMPOSE_PROJECT_NAME" -f compose.yaml -f deploy/production.yaml)
if [[ -n $console_id ]]; then COMPOSE+=(-f deploy/admin.yaml); fi
"${COMPOSE[@]}" config --quiet

STEP="Check memory, disk, and loopback port"
memory_kb=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
docker_root=$(docker info --format '{{.DockerRootDir}}')
[[ -d $docker_root ]] || fail "Docker storage is not accessible on this host; use a local Docker daemon"
backup_parent=$BACKUP_DIR
while [[ ! -d $backup_parent && $backup_parent != / ]]; do backup_parent=$(dirname "$backup_parent"); done
for storage_path in "$docker_root" "$backup_parent"; do
  disk_kb=$(df -Pk "$storage_path" | awk 'NR == 2 {print $4}')
  ((disk_kb >= MIN_DISK_GIB * 1024 * 1024)) || fail "Less than ${MIN_DISK_GIB} GiB is free at $storage_path"
  printf 'Storage preflight: path=%s available_kib=%s\n' "$storage_path" "$disk_kb"
done
own_app=$("${COMPOSE[@]}" ps -a -q app 2>/dev/null || true)
own_db=$("${COMPOSE[@]}" ps -a -q db 2>/dev/null || true)
required_memory_gib=$MIN_MEMORY_GIB
if [[ -n $own_db ]] && [[ $(docker inspect -f '{{.State.Running}}' "$own_db" 2>/dev/null) == true ]]; then
  # Existing database memory is already charged against MemAvailable on retries.
  required_memory_gib=2
fi
((memory_kb >= required_memory_gib * 1024 * 1024)) || fail "Less than ${required_memory_gib} GiB is currently available"
own_app_running=false
if [[ -n $own_app ]] && [[ $(docker inspect -f '{{.State.Running}}' "$own_app" 2>/dev/null) == true ]]; then
  own_app_running=true
fi

if [[ $own_app_running != true ]] && [[ -n $(ss -ltnH "( sport = :$APP_PORT )") ]]; then
  fail "TCP port $APP_PORT is already in use by another process; no containers were changed"
fi

if ((CHECK_ONLY)); then
  printf 'PREFLIGHT PASS: project=%s port=%s memory_available_kib=%s send=%s inbound=%s\n' \
    "$COMPOSE_PROJECT_NAME" "$APP_PORT" "$memory_kb" "$SEND_ENABLED" "$INBOUND_ENABLED"
  printf 'No image, container, database, backup, or Nginx changes were made.\n'
  exit 0
fi

[[ ${CONFIRM_PRODUCTION:-} == DEPLOY_JAZEBEH ]] || \
  fail "Set CONFIRM_PRODUCTION=DEPLOY_JAZEBEH after a successful --check"
if [[ $SEND_ENABLED == true ]]; then
  [[ ${CONFIRM_LIVE_SEND:-} == YES ]] || fail "Sending is enabled; set CONFIRM_LIVE_SEND=YES"
fi
if [[ $INBOUND_ENABLED == true ]]; then
  [[ ${CONFIRM_INBOUND:-} == YES ]] || fail "Inbound is enabled; set CONFIRM_INBOUND=YES"
fi

# Serialize deploys for this project, then refresh the app state after locking.
exec 9>"/tmp/jazebeh-deploy-${COMPOSE_PROJECT_NAME}.lock"
flock -n 9 || fail "Another deployment for this project is running"
own_app=$("${COMPOSE[@]}" ps -a -q app 2>/dev/null || true)
own_app_running=false
if [[ -n $own_app ]] && [[ $(docker inspect -f '{{.State.Running}}' "$own_app" 2>/dev/null) == true ]]; then
  own_app_running=true
fi

current_console=$(running_console)
[[ $current_console == "$console_id" ]] || fail "Console changed during preflight. Run the deployment again."
if [[ -n $console_id ]]; then
  printf 'Previous console image: %s\n' "$(docker inspect -f '{{.Image}}' "$console_id")"
fi
if [[ $own_app_running == true ]]; then
  printf 'Previous gateway image: %s\n' "$(docker inspect -f '{{.Image}}' "$own_app")"
fi

STEP="Select build-only proxy settings"
BUILD_HTTP_PROXY=${HTTP_PROXY:-${http_proxy:-}}
BUILD_HTTPS_PROXY=${HTTPS_PROXY:-${https_proxy:-}}
if [[ -z $BUILD_HTTP_PROXY && -z $BUILD_HTTPS_PROXY ]]; then
  if (exec 3<>/dev/tcp/127.0.0.1/12334) 2>/dev/null; then
    BUILD_HTTP_PROXY='http://127.0.0.1:12334'
    BUILD_HTTPS_PROXY=$BUILD_HTTP_PROXY
  fi
fi
BUILD_HTTP_PROXY=${BUILD_HTTP_PROXY:-$BUILD_HTTPS_PROXY}
BUILD_HTTPS_PROXY=${BUILD_HTTPS_PROXY:-$BUILD_HTTP_PROXY}

STEP="Build the application image without changing running services"
env HTTP_PROXY="$BUILD_HTTP_PROXY" HTTPS_PROXY="$BUILD_HTTPS_PROXY" docker build --network host \
  --build-arg HTTP_PROXY --build-arg HTTPS_PROXY -t jazebeh-gateway-mvp:local .

STEP="Start or verify only this project's database"
"${COMPOSE[@]}" up -d --no-build --no-recreate db
healthy=false
for attempt in $(seq 1 60); do
  db_id=$("${COMPOSE[@]}" ps -q db)
  if [[ -n $db_id ]] && [[ $(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$db_id") == healthy ]]; then
    healthy=true
    break
  fi
  sleep 2
done
[[ $healthy == true ]] || fail "Project database did not become healthy"

STEP="Quiesce the console before stopping the gateway"
current_console=$(running_console)
[[ $current_console == "$console_id" ]] || fail "Console state changed during build"
if [[ -n $console_id ]]; then
  "${COMPOSE[@]}" stop console
  current_console=$(running_console)
  [[ -z $current_console ]] || fail "Console still running"
  printf 'Console stopped. On failure keep it offline until gateway and schema compatibility are verified.\n'
fi
STEP="Stop this project's application before backup and migration"
if [[ $own_app_running == true ]]; then
  "${COMPOSE[@]}" stop app
fi

BACKUP_FILE=''
STEP="Back up the project database before migration"
if [[ ! -d $BACKUP_DIR ]]; then
  mkdir -p -m 700 "$BACKUP_DIR"
fi
backup_mode=$(stat -c '%a' "$BACKUP_DIR")
(( (8#$backup_mode & 8#077) == 0 )) || fail "Backup directory must not be accessible to group or others: $BACKUP_DIR"
BACKUP_FILE="$BACKUP_DIR/pre-deploy-$(date -u +%Y%m%dT%H%M%SZ)-$$.dump"
partial="$BACKUP_FILE.partial"
trap 'rm -f "${partial:-}"' EXIT
"${COMPOSE[@]}" exec -T db sh -c \
  'PGPASSWORD="$POSTGRES_PASSWORD" pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "$partial"
[[ -s $partial ]] || fail "Database backup is empty"
mv "$partial" "$BACKUP_FILE"
partial=''
sha256sum "$BACKUP_FILE" > "$BACKUP_FILE.sha256"
trap - EXIT
printf 'Backup created: %s\n' "$BACKUP_FILE"

STEP="Apply embedded migrations with the advisory lock"
"${COMPOSE[@]}" run --rm --no-deps app migrate

if [[ $HAS_ENV_KEY == true && ( $SEND_ENABLED == true || $STATUS_ENABLED == true || $INBOUND_ENABLED == true ) ]]; then
  STEP="Verify direct provider access"
  "${COMPOSE[@]}" run --rm --no-deps app admin provider-balance >/dev/null
fi

STEP="Start or update only this project's application"
"${COMPOSE[@]}" up -d --no-build --no-deps app
healthy=false
for attempt in $(seq 1 60); do
  if curl --noproxy '*' -fsS --max-time 2 "http://127.0.0.1:$APP_PORT/health" >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 2
done
[[ $healthy == true ]] || fail "Application did not become healthy; inspect project logs and retain the backup"

if [[ -n $console_id ]]; then
  # The gateway is healthy first, so an administration upgrade cannot hold it offline.
  STEP="Apply versioned console migrations"
  for migration in deploy/admin-migrations/*.sql; do
    "${COMPOSE[@]}" exec -T db sh -c \
      'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' < "$migration"
  done
  STEP="Recreate and verify the previously running console"
  if ! "${COMPOSE[@]}" up -d --wait --wait-timeout 90 --force-recreate --no-deps --no-build console; then
    "${COMPOSE[@]}" stop console
    fail "Console failed health checks and was stopped. Gateway is up. Keep the console offline until recovery."
  fi
fi
STEP="Report deployment result"
"${COMPOSE[@]}" ps
printf '\nDEPLOYMENT PASS: project=%s upstream=http://127.0.0.1:%s send=%s inbound=%s\n' \
  "$COMPOSE_PROJECT_NAME" "$APP_PORT" "$SEND_ENABLED" "$INBOUND_ENABLED"
printf 'Configure Nginx to proxy to that loopback upstream. No Nginx or unrelated-container changes were made.\n'
if [[ -n $BACKUP_FILE ]]; then
  printf 'Pre-migration backup: %s\n' "$BACKUP_FILE"
fi
