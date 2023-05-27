#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
umask 077
if command -v sha256sum >/dev/null 2>&1; then
  checksum=sha256sum
elif command -v shasum >/dev/null 2>&1; then
  checksum=shasum
else
  echo 'A SHA-256 checksum command (sha256sum or shasum) is required' >&2
  exit 1
fi
out=${1:-"jazebeh-$(date -u +%Y%m%dT%H%M%SZ).dump"}
[ ! -e "$out" ] || { echo 'Backup target exists' >&2; exit 1; }
tmp="$out.partial"
trap 'rm -f "$tmp"' EXIT HUP INT TERM
docker compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "$tmp"
[ -s "$tmp" ]
mv "$tmp" "$out"
if [ "$checksum" = shasum ]; then
  shasum -a 256 "$out" > "$out.sha256"
else
  sha256sum "$out" > "$out.sha256"
fi
