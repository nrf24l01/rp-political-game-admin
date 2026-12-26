#!/bin/sh
set -eu
: "${LLM_BASE_URL:?set LLM_BASE_URL}"
: "${LLM_API_KEY:?set LLM_API_KEY}"
: "${LLM_MODEL:?set LLM_MODEL}"
project="rp1936-live-$$"
compose() {
  docker compose -p "$project" -f compose.test.yaml "$@"
}
trap 'compose down --volumes --remove-orphans' EXIT
trap 'exit 1' HUP INT TERM
compose up -d --wait
addr=$(compose port postgres 5432)
export TEST_DATABASE_URL="postgres://postgres:temporary@$addr/postgres?sslmode=disable"
go test -tags live ./tests/live -v -count=1 -timeout 30m "$@"
