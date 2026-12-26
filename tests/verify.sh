#!/bin/sh
# Creates a one-shot network and PostgreSQL, then runs the pinned verify image
# without a Docker socket. The container never calls Docker itself.
set -eu
cd "$(dirname "$0")/.."

tag="rp1936-verify:$(date +%s)-$$"
network="rp1936-verify-net-$(date +%s)-$$"
db="rp1936-verify-db-$(date +%s)-$$"
password="test-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"

cleanup() {
	docker rm -f "$db" >/dev/null 2>&1 || true
	docker network rm "$network" >/dev/null 2>&1 || true
	docker image rm "$tag" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

docker build -f deploy/Dockerfile --target verify -t "$tag" .
docker network create "$network" >/dev/null

image=$(awk '
	/^  postgres:/ { inpg=1; next }
	inpg && /^  [a-z]/ { inpg=0 }
	inpg && /^    image:/ { gsub(/^    image:[[:space:]]*/, ""); print; exit }
' compose.yaml)
docker run -d --rm --name "$db" --network "$network" \
	-e POSTGRES_PASSWORD="$password" -e POSTGRES_DB=postgres "$image" >/dev/null

i=0
while [ "$i" -lt 60 ]; do
	docker exec "$db" pg_isready -h 127.0.0.1 -U postgres -d postgres >/dev/null 2>&1 && break
	i=$((i + 1))
	sleep 1
done

docker run --rm --network "$network" \
	-e CONTAINER_TEST=1 \
	-e TEST_DATABASE_URL="postgres://postgres:$password@$db:5432/postgres?sslmode=disable" \
	"$tag"
