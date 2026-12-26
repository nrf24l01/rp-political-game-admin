#!/bin/sh
set -eu
project="rp1936-verify-$$"
compose() {
  docker compose -p "$project" -f compose.verify.yaml "$@"
}
trap 'compose down --volumes --remove-orphans' EXIT
trap 'exit 1' HUP INT TERM
compose up --abort-on-container-exit --exit-code-from verify
