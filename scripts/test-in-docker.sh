#!/bin/sh
# Dependency-enabled build and integration test in disposable containers only.
set -eu
cd "$(dirname "$0")/.."
command -v docker >/dev/null
command -v openssl >/dev/null
suffix=$(openssl rand -hex 6)
network="jazebeh-test-$suffix"
db="jazebeh-db-test-$suffix"
image="jazebeh-test:$suffix"
cleanup() {
  docker rm -f "$db" >/dev/null 2>&1 || true
  docker network rm "$network" >/dev/null 2>&1 || true
  docker image rm "$image" >/dev/null 2>&1 || true
}
trap cleanup EXIT HUP INT TERM
set -- --target build -t "$image" .
BUILD_HTTP_PROXY=${BUILD_HTTP_PROXY:-${HTTP_PROXY:-}}
BUILD_HTTPS_PROXY=${BUILD_HTTPS_PROXY:-${HTTPS_PROXY:-}}
if [ -n "$BUILD_HTTP_PROXY" ]; then set -- --build-arg "HTTP_PROXY=$BUILD_HTTP_PROXY" "$@"; fi
if [ -n "$BUILD_HTTPS_PROXY" ]; then set -- --build-arg "HTTPS_PROXY=$BUILD_HTTPS_PROXY" "$@"; fi
if [ -n "${DOCKER_BUILD_NETWORK:-}" ]; then set -- --network "$DOCKER_BUILD_NETWORK" "$@"; fi
docker build "$@"
docker network create --internal "$network" >/dev/null
POSTGRES_PASSWORD=$(openssl rand -hex 24)
export POSTGRES_PASSWORD
docker run -d --rm --name "$db" --network "$network" --network-alias db \
  -e POSTGRES_PASSWORD -e POSTGRES_DB=jazebeh_test postgres:18.7-alpine3.25@sha256:160c9d77c84f677c94b26bd4756374f9e5a482a2d225b727776e4d8ad864bf58 >/dev/null
ready=false
for i in $(seq 1 60); do
  if docker exec "$db" pg_isready -U postgres -d jazebeh_test >/dev/null 2>&1; then ready=true; break; fi
  sleep 1
done
[ "$ready" = true ] || { echo 'Disposable PostgreSQL failed to start' >&2; exit 1; }
TEST_DATABASE_URL="postgres://postgres:$POSTGRES_PASSWORD@db:5432/jazebeh_test?sslmode=disable"
export TEST_DATABASE_URL
docker run --rm --network "$network" -e TEST_DATABASE_URL \
  -e HTTP_PROXY= -e HTTPS_PROXY= -e http_proxy= -e https_proxy= \
  --entrypoint sh "$image" -c 'test -z "$HTTP_PROXY$HTTPS_PROXY$http_proxy$https_proxy" && exec go test -count=1 -v ./...'
