#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
umask 077
out=${1:-"jazebeh-$(date -u +%Y%m%dT%H%M%SZ).dump"}
[ ! -e "$out" ] || { echo 'Backup target exists' >&2; exit 1; }
tmp="$out.partial"
trap 'rm -f "$tmp"' EXIT HUP INT TERM
docker compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "$tmp"
[ -s "$tmp" ]
mv "$tmp" "$out"
sha256sum "$out" > "$out.sha256"
