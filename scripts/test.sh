#!/bin/sh
set -eu
case "${1:-}" in
  integration) packages="./internal/..." ;;
  e2e) packages="./tests/e2e" ;;
  *) echo "usage: $0 integration|e2e" >&2; exit 2 ;;
esac

if [ "${CONTAINER_TEST:-}" != 1 ]; then
  project="rp1936-test-$$"
  compose() {
    docker compose -p "$project" -f compose.test.yaml "$@"
  }
  trap 'compose down --volumes --remove-orphans' EXIT
  trap 'exit 1' HUP INT TERM
  compose up -d --wait
  addr=$(compose port postgres 5432)
  export TEST_DATABASE_URL="postgres://postgres:temporary@$addr/postgres?sslmode=disable"
fi

go test -race -count=1 -tags "$1" -timeout 8m $packages
