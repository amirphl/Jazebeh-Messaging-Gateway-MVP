#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
[ ! -e .env.app ] && [ ! -e .env.db ] || { echo 'Refusing to overwrite existing environment files' >&2; exit 1; }
command -v openssl >/dev/null
umask 077
admin=$(openssl rand -hex 32)
pass=$(openssl rand -hex 32)
pepper=$(openssl rand -hex 32)
cursor=$(openssl rand -hex 32)
printf 'POSTGRES_DB=jazebeh\nPOSTGRES_USER=jazebeh_admin\nPOSTGRES_PASSWORD=%s\nAPP_DB_PASSWORD=%s\n' "$admin" "$pass" > .env.db
while IFS= read -r line; do
  case "$line" in
    DATABASE_URL=*) printf 'DATABASE_URL=postgres://jazebeh_app:%s@db:5432/jazebeh?sslmode=disable\n' "$pass" ;;
    API_KEY_PEPPER=*) printf 'API_KEY_PEPPER=%s\n' "$pepper" ;;
    PROVIDER_MASTER_KEY=*) printf 'PROVIDER_MASTER_KEY=%s\n' "$(openssl rand -hex 32)" ;;
    CURSOR_SECRET=*) printf 'CURSOR_SECRET=%s\n' "$cursor" ;;
    *) printf '%s\n' "$line" ;;
  esac
done < .env.app.example > .env.app
chmod 600 .env.app .env.db
printf '%s\n' 'Environment files created. Provider features remain disabled.'
