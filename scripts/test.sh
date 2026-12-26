#!/bin/sh
set -eu
case "$1" in
  integration) packages="./internal/..." ;;
  e2e) packages="./tests/e2e" ;;
  *) exit 2 ;;
esac
if [ "${CONTAINER_TEST:-}" != 1 ]; then
  pg=$(docker run --rm -d -e POSTGRES_PASSWORD=temporary -p 127.0.0.1::5432 postgres:17-alpine@sha256:c7526c0f6c3f30260a563d7bcf8ad778effac59a44f8ffa86678c35418338609)
  trap 'docker rm -f "$pg" >/dev/null' EXIT
  for i in $(seq 1 60); do
    if docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres >/dev/null; then break; fi
    sleep 0.5
  done
  addr=$(docker port "$pg" 5432)
  export TEST_DATABASE_URL="postgres://postgres:temporary@$addr/postgres?sslmode=disable"
fi
go test -race -count=1 -tags "$1" -timeout 4m $packages
