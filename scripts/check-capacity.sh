#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
docker compose exec -T db df -h /var/lib/postgresql
docker compose exec -T db sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "SELECT pg_size_pretty(pg_database_size(current_database())) AS database_size; SELECT kind,count(*) AS jobs,min(due_at) AS oldest_due FROM message_jobs GROUP BY kind ORDER BY kind;"'
docker compose stats --no-stream || docker stats --no-stream
