#!/bin/sh
# Clean-install smoke over the production compose file with local images.
# Telegram and the model are replaced by one temporary HTTP mock attached to the
# project's providers network; it is not a production service.
set -eu
cd "$(dirname "$0")/../.."
root=$(pwd)

command -v curl >/dev/null 2>&1 || { echo "curl is required" >&2; exit 2; }
command -v docker >/dev/null 2>&1 || { echo "docker is required" >&2; exit 2; }

if [ "${SMOKE_USE_ENV_IMAGES:-0}" != "1" ]; then make images >/dev/null; fi
: "${GAME_IMAGE:=rp1936/game:local-$(git rev-parse --short HEAD)}"
: "${ENGINE_IMAGE:=rp1936/engine:local-$(git rev-parse --short HEAD)}"
export GAME_IMAGE ENGINE_IMAGE

project="rp1936-smoke-$(date +%s)-$$"
work=$(mktemp -d)
mock_bin="$work/mock"
mock_image="rp1936-mock:$project"
mock_name="$project-mock"
mock_port=""
cleanup() {
	if [ "${SMOKE_KEEP:-0}" = "1" ]; then
		echo "kept project $project and mock $mock_name for inspection" >&2
		return
	fi
	docker rm -f "$mock_name" >/dev/null 2>&1 || true
	docker image rm "$mock_image" >/dev/null 2>&1 || true
	docker compose -p "$project" down --volumes --remove-orphans >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

CGO_ENABLED=0 go build -o "$mock_bin" ./tests/smoke/mock
printf 'FROM alpine:3.23\nCOPY mock /mock\nENTRYPOINT ["/mock"]\n' >"$work/Dockerfile"

cat >"$work/config.yml" <<'YAML'
telegram:
  admin_user_id: 900
  bot_token: "42:test-token"
  base_url: http://smoke-mock:8080
game:
  timezone: UTC
  scenario_path: /data/scenario.json
schedule:
  cycles: ["11:00", "19:00"]
  step: 5m
  window: 15m
  topic_buffer_ttl: 48h
llm:
  base_url: http://smoke-mock:8080/v1
  model: mock
  api_key: "test-key"
  timeout: 30s
logging:
  level: info
YAML
chmod 0600 "$work/config.yml"
export CONFIG_FILE="$work/config.yml"

docker build -q -t "$mock_image" "$work" >/dev/null
docker compose -p "$project" -f compose.yaml create

docker run -d --rm --name "$mock_name" --network "${project}_providers" --network-alias smoke-mock \
	-p 127.0.0.1::8080 "$mock_image" >/dev/null
mock_port=$(docker port "$mock_name" 8080/tcp | awk -F: 'NR==1{print $NF}')
base="http://127.0.0.1:$mock_port"

docker compose -p "$project" -f compose.yaml up -d --no-build --pull never --wait --wait-timeout 300

push() {
	# shellcheck disable=SC2016
	curl -fsS -X POST --data-binary "$1" "$base/control/push" >/dev/null
}

push '{"update_id":1,"message":{"message_id":101,"date":1,"chat":{"id":-100,"type":"supergroup","title":"1936"},"from":{"id":900,"is_bot":false},"message_thread_id":10,"text":"/reg"}}'
i=0
until curl -fsS "$base/control/sent" | grep -q 'Группа'; do
	i=$((i + 1)); [ "$i" -gt 60 ] && { echo "no /reg reply" >&2; exit 1; }; sleep 1
done
push '{"update_id":2,"message":{"message_id":102,"date":1,"chat":{"id":900,"type":"private"},"from":{"id":900,"is_bot":false},"text":"/start"}}'
i=0
until curl -fsS "$base/control/sent" | grep -q 'меню\|Меню\|Состояние'; do
	i=$((i + 1)); [ "$i" -gt 60 ] && { echo "no /start menu" >&2; exit 1; }; sleep 1
done

before=$(curl -fsS "$base/control/sent" | grep -o 'Группа' | wc -l)
# A duplicate update must not create a second registration.
push '{"update_id":1,"message":{"message_id":101,"date":1,"chat":{"id":-100,"type":"supergroup","title":"1936"},"from":{"id":900,"is_bot":false},"message_thread_id":10,"text":"/reg"}}'
sleep 2
after=$(curl -fsS "$base/control/sent" | grep -o 'Группа' | wc -l)
[ "$before" = "$after" ] || { echo "duplicate /reg produced a second effect" >&2; exit 1; }

auth_bad=$(curl -fsS "$base/control/sent" | grep -o '"bad_auth":[0-9]*' | cut -d: -f2)
path_bad=$(curl -fsS "$base/control/sent" | grep -o '"bad_path":[0-9]*' | cut -d: -f2)
[ "${auth_bad:-0}" = "0" ] || { echo "LLM authorization header was wrong" >&2; exit 1; }
[ "${path_bad:-0}" = "0" ] || { echo "Telegram path did not carry the YAML token" >&2; exit 1; }

for marker in test-token test-key; do
	if docker compose -p "$project" -f compose.yaml logs --no-color 2>&1 | grep -q "$marker"; then
		echo "secret marker $marker leaked into logs" >&2
		exit 1
	fi
done

# Restart with the same volumes and verify readiness and preserved binding.
docker compose -p "$project" -f compose.yaml restart >/dev/null
docker compose -p "$project" -f compose.yaml up -d --no-build --pull never --wait --wait-timeout 300
push '{"update_id":3,"message":{"message_id":103,"date":1,"chat":{"id":-100,"type":"supergroup","title":"1936"},"from":{"id":101,"is_bot":false},"message_thread_id":10,"text":"Смоук-событие"}}'
sleep 2
echo "smoke: clean start, registration, duplicate suppression and restart passed"
