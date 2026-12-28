#!/bin/sh
# One-compose smoke over the real production file with local images.
#
#   sh tests/smoke/run.sh
#   GAME_IMAGE=... ENGINE_IMAGE=... SMOKE_USE_ENV_IMAGES=1 sh tests/smoke/run.sh
#
# The configuration is derived from config.yml.example, all inherited secrets are
# removed, and a temporary Telegram/LLM mock is attached to the project's
# providers network. The mock is not a production service.
set -eu
cd "$(dirname "$0")/../.."
root=$(pwd)

# Never inherit a live deployment from the caller's shell.
unset DATABASE_URL POSTGRES_PASSWORD POSTGRES_USER POSTGRES_DB POSTGRES_HOST POSTGRES_PORT \
	NATS_URL NATS_GAME_USER NATS_GAME_PASSWORD NATS_ENGINE_USER NATS_ENGINE_PASSWORD \
	TELEGRAM_BOT_TOKEN LLM_API_KEY CONFIG_FILE TEST_MODE
if [ "${SMOKE_USE_ENV_IMAGES:-0}" != "1" ]; then
	unset GAME_IMAGE ENGINE_IMAGE
fi

command -v curl >/dev/null 2>&1 || { echo "curl is required" >&2; exit 2; }
command -v docker >/dev/null 2>&1 || { echo "docker is required" >&2; exit 2; }

if [ "${SMOKE_USE_ENV_IMAGES:-0}" != "1" ]; then
	make images >/dev/null
	: "${GAME_IMAGE:=rp1936/game:local-$(git rev-parse --short HEAD)}"
	: "${ENGINE_IMAGE:=rp1936/engine:local-$(git rev-parse --short HEAD)}"
else
	: "${GAME_IMAGE:?GAME_IMAGE is required}"
	: "${ENGINE_IMAGE:?ENGINE_IMAGE is required}"
fi
export GAME_IMAGE ENGINE_IMAGE

project="rp1936-smoke-$(date +%s)-$$"
work=$(mktemp -d)
mock_image="rp1936-mock:$project"
mock_name="$project-mock"

cleanup() {
	if [ "${SMOKE_KEEP:-0}" = "1" ]; then
		echo "kept project $project and mock $mock_name for inspection" >&2
		return
	fi
	docker rm -f "$mock_name" >/dev/null 2>&1 || true
	docker image rm "$mock_image" >/dev/null 2>&1 || true
	docker compose --env-file /dev/null -p "$project" down --volumes --remove-orphans >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

CGO_ENABLED=0 go build -o "$work/mock" ./tests/smoke/mock
printf 'FROM alpine:3.23\nCOPY mock /mock\nENTRYPOINT ["/mock"]\n' >"$work/Dockerfile"

# Start from the tracked template, then set only the fields a test instance needs.
cp config.yml.example "$work/config.yml"
python3 - "$work/config.yml" <<'PY'
import re, sys
p = sys.argv[1]
s = open(p).read()
s = re.sub(r'(?m)^  admin_user_id:.*$', '  admin_user_id: 900', s, count=1)
s = re.sub(r'(?m)^  bot_token:.*$', '  bot_token: "42:test-token"', s, count=1)
s = re.sub(r'(?m)^  base_url: https://api.telegram.org.*$', '  base_url: http://smoke-mock:8080', s, count=1)
s = re.sub(r'(?m)^  allow_insecure_base_url:.*$', '  allow_insecure_base_url: true', s, count=1)
s = re.sub(r'(?m)^  timezone:.*$', '  timezone: UTC', s, count=1)
s = re.sub(r'(?m)^  scenario_path:.*$', '  scenario_path: /data/scenario.json', s, count=1)
s = re.sub(r'(?m)^  base_url: https://cla.*$', '  base_url: http://smoke-mock:8080/v1', s, count=1)
s = re.sub(r'(?m)^  model:.*$', '  model: mock', s, count=1)
s = re.sub(r'(?m)^  api_key:.*$', '  api_key: "test-key"', s, count=1)
open(p, 'w').write(s)
PY
chmod 0600 "$work/config.yml"
export CONFIG_FILE="$work/config.yml"

docker build -q -t "$mock_image" "$work" >/dev/null
docker compose --env-file /dev/null -p "$project" -f compose.yaml create
docker run -d --rm --name "$mock_name" --network "${project}_providers" --network-alias smoke-mock \
	-p 127.0.0.1::8080 "$mock_image" >/dev/null
mock_port=$(docker port "$mock_name" 8080/tcp | awk -F: 'NR==1{print $NF}')
base="http://127.0.0.1:$mock_port"

up() {
	if ! docker compose --env-file /dev/null -p "$project" -f compose.yaml up -d --no-build --pull never --wait --wait-timeout 300; then
		docker compose --env-file /dev/null -p "$project" -f compose.yaml ps >&2 || true
		docker compose --env-file /dev/null -p "$project" -f compose.yaml logs --no-color --tail 80 >&2 || true
		return 1
	fi
}
up

push() { curl -fsS -X POST --data-binary "$1" "$base/control/push" >/dev/null; }
sent() { curl -fsS "$base/control/sent"; }
pg() { docker compose --env-file /dev/null -p "$project" -f compose.yaml exec -T postgres psql -U game -d game -tAc "$1"; }
ready() { docker compose --env-file /dev/null -p "$project" -f compose.yaml exec -T "$1" curl -fsS -o /dev/null -w '%{http_code}' http://127.0.0.1:8000/ready 2>/dev/null || true; }

wait_text() {
	i=0
	until sent | grep -q "$1"; do
		i=$((i + 1)); [ "$i" -gt 60 ] && { echo "missing reply: $1" >&2; exit 1; }; sleep 1
	done
}

# The engine must be ready (NATS event-date subject subscribed) before the
# first dated event: the game probes the signature date over NATS before
# storing the post.
i=0
until [ "$(ready engine)" = "200" ]; do
	i=$((i + 1)); [ "$i" -gt 120 ] && { echo "engine was not ready before the event" >&2; exit 1; }; sleep 1
done

# Registration, menu, public event and a question. The question forces an LLM call.
push '{"update_id":1,"message":{"message_id":101,"date":1,"chat":{"id":-100,"type":"supergroup","title":"1936"},"from":{"id":900,"is_bot":false},"message_thread_id":10,"text":"/reg"}}'
wait_text 'Группа'
push '{"update_id":2,"message":{"message_id":102,"date":1,"chat":{"id":900,"type":"private"},"from":{"id":900,"is_bot":false},"text":"/start"}}'
wait_text 'меню'
push '{"update_id":3,"message":{"message_id":103,"date":1,"chat":{"id":-100,"type":"supergroup","title":"1936"},"from":{"id":101,"is_bot":false},"message_thread_id":10,"text":"На участке R7 охраны нет.\n1936-06-02"}}'
push '{"update_id":4,"message":{"message_id":104,"date":1,"chat":{"id":101,"type":"private"},"from":{"id":101,"is_bot":false},"text":"СМОК_ПРИВАТНЫЙ_МАРКЕР: есть ли охрана на R7?"}}'
i=0
until [ "$(pg 'select count(*) from pub_revision where msg_id=103')" = "1" ]; do
	i=$((i + 1)); [ "$i" -gt 60 ] && { echo "event was not stored" >&2; exit 1; }; sleep 1
done
i=0
until [ "$(sent | grep -o '"llm_calls":[0-9]*' | cut -d: -f2)" -gt 0 ]; do
	i=$((i + 1)); [ "$i" -gt 90 ] && { echo "LLM was never called" >&2; exit 1; }; sleep 1
done
# The event-date probe must have reached the mock as a distinguishable
# raw-text request before the post was stored.
i=0
until [ "$(sent | grep -o '"event_date_calls":[0-9]*' | cut -d: -f2)" -gt 0 ]; do
	i=$((i + 1)); [ "$i" -gt 90 ] && { echo "event-date probe never reached the engine" >&2; exit 1; }; sleep 1
done
# The stored event keeps the recognized signature date.
[ "$(pg "select count(*) from pub_revision where msg_id=103 and game_day='1936-06-02'")" = "1" ] || { echo "event stored without the recognized date" >&2; exit 1; }

# The duplicate update must not create a second registration.
before=$(sent | grep -o 'Группа' | wc -l)
push '{"update_id":1,"message":{"message_id":101,"date":1,"chat":{"id":-100,"type":"supergroup","title":"1936"},"from":{"id":900,"is_bot":false},"message_thread_id":10,"text":"/reg"}}'
sleep 2
after=$(sent | grep -o 'Группа' | wc -l)
[ "$before" = "$after" ] || { echo "duplicate /reg produced a second effect" >&2; exit 1; }

# NPC switch is persisted before the restart.
push '{"update_id":5,"message":{"message_id":105,"date":1,"chat":{"id":900,"type":"private"},"from":{"id":900,"is_bot":false},"text":"/assign ES 9001"}}'
i=0
until [ "$(pg "select count(*) from country where code='ES' and player_id=9001")" = "1" ]; do
	i=$((i + 1)); [ "$i" -gt 30 ] && { echo "assignment not stored" >&2; exit 1; }; sleep 1
done
pg "update country set npc_enabled=false where code='PT'" >/dev/null

# Restart on the same volumes: binding, event, owner and NPC switch survive.
docker compose --env-file /dev/null -p "$project" -f compose.yaml restart >/dev/null
up
[ "$(pg "select count(*) from pub_revision where msg_id=103")" = "1" ] || { echo "event lost after restart" >&2; exit 1; }
[ "$(pg "select count(*) from game where tg_chat=-100 and events_thread=10")" = "1" ] || { echo "binding lost after restart" >&2; exit 1; }
[ "$(pg "select count(*) from country where code='ES' and player_id=9001")" = "1" ] || { echo "owner lost after restart" >&2; exit 1; }
[ "$(pg "select npc_enabled::int from country where code='PT'")" = "0" ] || { echo "NPC switch lost after restart" >&2; exit 1; }

# Provider failure is visible on engine /ready after a real failed model call.
curl -fsS "$base/control/llm?up=0" >/dev/null
push '{"update_id":6,"message":{"message_id":106,"date":1,"chat":{"id":101,"type":"private"},"from":{"id":101,"is_bot":false},"text":"Провайдер недоступен?"}}'
i=0
until [ "$(ready engine)" = "503" ]; do
	i=$((i + 1)); [ "$i" -gt 120 ] && { echo "engine readiness did not fail on provider outage" >&2; exit 1; }; sleep 1
done
curl -fsS "$base/control/llm?up=1" >/dev/null
push '{"update_id":7,"message":{"message_id":107,"date":1,"chat":{"id":101,"type":"private"},"from":{"id":101,"is_bot":false},"text":"Провайдер снова доступен?"}}'
i=0
until [ "$(ready engine)" = "200" ]; do
	i=$((i + 1)); [ "$i" -gt 120 ] && { echo "engine readiness did not recover" >&2; exit 1; }; sleep 1
done

# Telegram failure is visible on game /ready; both recover on the same volumes.
docker rm -f "$mock_name" >/dev/null
i=0
until [ "$(ready game)" = "503" ]; do
	i=$((i + 1)); [ "$i" -gt 90 ] && { echo "readiness did not fail without provider" >&2; exit 1; }; sleep 1
done
docker run -d --rm --name "$mock_name" --network "${project}_providers" --network-alias smoke-mock \
	-p 127.0.0.1::8080 "$mock_image" >/dev/null
mock_port=$(docker port "$mock_name" 8080/tcp | awk -F: 'NR==1{print $NF}')
base="http://127.0.0.1:$mock_port"
i=0
until [ "$(ready game)" = "200" ]; do
	i=$((i + 1)); [ "$i" -gt 120 ] && { echo "readiness did not recover" >&2; exit 1; }; sleep 1
done

auth_bad=$(sent | grep -o '"bad_auth":[0-9]*' | cut -d: -f2)
path_bad=$(sent | grep -o '"bad_path":[0-9]*' | cut -d: -f2)
[ "${auth_bad:-0}" = "0" ] || { echo "LLM authorization header was wrong" >&2; exit 1; }
[ "${path_bad:-0}" = "0" ] || { echo "Telegram path did not carry the YAML token" >&2; exit 1; }

if docker compose --env-file /dev/null -p "$project" -f compose.yaml logs --no-color 2>&1 | grep -q 'СМОК_ПРИВАТНЫЙ_МАРКЕР'; then
	echo "private marker leaked into logs" >&2
	exit 1
fi
for marker in test-token test-key; do
	if docker compose --env-file /dev/null -p "$project" -f compose.yaml logs --no-color 2>&1 | grep -q "$marker"; then
		echo "secret marker $marker leaked into logs" >&2
		exit 1
	fi
done

echo "smoke: config example, LLM call, persistence, duplicate suppression, restart and readiness transitions passed"
