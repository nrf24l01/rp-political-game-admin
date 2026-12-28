#!/bin/sh
# Runs one isolated test tier against a throwaway PostgreSQL on 127.0.0.1.
#
#   tests/run.sh integration|e2e|upgrade|live
#
# Only the database image is taken from compose.yaml. No production project,
# environment or volume is touched. Two parallel runs use different names.
set -eu
cd "$(dirname "$0")/.."

tier="${1:-}"
case "$tier" in
integration) tags="integration"; packages="./internal/... ./cmd/engine" ;;
e2e) tags="e2e"; packages="./tests/e2e" ;;
upgrade) tags="upgrade"; packages="./tests/upgrade" ;;
live) tags="live"; packages="./tests/live" ;;
*) echo "usage: $0 integration|e2e|upgrade|live" >&2; exit 2 ;;
esac

# Only the live tier needs the extended timeout: reasoning-model stages and
# multi-minute battle workflows run against the real provider.
timeout=10m
[ "$tier" = "live" ] && timeout=20m

if [ "${CONTAINER_TEST:-}" = "1" ]; then
	if [ -z "${TEST_DATABASE_URL:-}" ]; then
		echo "CONTAINER_TEST=1 requires TEST_DATABASE_URL" >&2
		exit 2
	fi
	exec go test -race -count=1 -tags "$tags" -timeout "$timeout" $packages
fi

command -v docker >/dev/null 2>&1 || { echo "docker is required for $tier tests" >&2; exit 2; }

image=$(awk '
	/^  postgres:/ { inpg=1; next }
	inpg && /^  [a-z]/ { inpg=0 }
	inpg && /^    image:/ { gsub(/^    image:[[:space:]]*/, ""); print; exit }
' compose.yaml)
if [ -z "$image" ]; then
	echo "cannot read services.postgres.image from compose.yaml" >&2
	exit 2
fi

name="rp1936-$tier-$(date +%s)-$$"
password="test-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

docker run -d --rm --name "$name" \
	-p 127.0.0.1::5432 \
	-e POSTGRES_PASSWORD="$password" \
	-e POSTGRES_DB=postgres \
	"$image" >/dev/null

port=""
i=0
while [ "$i" -lt 60 ]; do
	if docker exec "$name" pg_isready -h 127.0.0.1 -U postgres -d postgres >/dev/null 2>&1; then
		port=$(docker port "$name" 5432/tcp | awk -F: 'NR==1{print $NF}')
		[ -n "$port" ] && break
	fi
	i=$((i + 1))
	sleep 1
done
if [ -z "$port" ]; then
	echo "postgres did not become ready in 60s" >&2
	exit 1
fi

export TEST_DATABASE_URL="postgres://postgres:$password@127.0.0.1:$port/postgres?sslmode=disable"
status=0
go test -race -count=1 -tags "$tags" -timeout "$timeout" $packages || status=$?
exit "$status"
