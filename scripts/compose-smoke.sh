#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

# Shell variables take precedence over --env-file. Never inherit live endpoints,
# credentials or a Compose override from the caller.
unset DATABASE_URL POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB NATS_URL \
    NATS_GAME_USER NATS_GAME_PASSWORD NATS_ENGINE_USER NATS_ENGINE_PASSWORD \
    ADMIN_USER_ID GAME_CHAT_ID SCENARIO_PATH LLM_MODEL GAME_TZ NPC_CYCLE_STARTS \
    NPC_STEP TOPIC_BUFFER_TTL LOG_LEVEL
export TEST_MODE=true TELEGRAM_BOT_TOKEN='42:local-smoke-token' LLM_API_KEY=''
export TELEGRAM_BASE_URL=http://127.0.0.1:1 LLM_BASE_URL=http://127.0.0.1:1/v1
export BUILDX_BUILDER="${BUILDX_BUILDER:-default}"
project="rp1936-smoke-$(date +%s)-$$"
compose() {
    docker compose --env-file .env.example -p "$project" -f compose.yaml "$@"
}

check_health() {
    actual=$(compose ps --all --format '{{.Service}} {{.Health}}' | LC_ALL=C sort)
    if [ "$actual" != "engine healthy
game healthy
nats healthy
postgres healthy" ]; then
        printf 'Unexpected service health:\n%s\n' "$actual" >&2
        exit 1
    fi
}

compose config --quiet
# The stage A checkout may not have a scenario yet. Keep the bind source
# user-owned rather than letting the Docker daemon create it as root.
mkdir -p data
trap 'compose down --volumes' EXIT
trap 'exit 1' HUP INT TERM
compose up -d --build --pull never --wait --wait-timeout 120
check_health

# Restart from the same named volumes, discarding container-local state.
compose down
compose up -d --no-build --pull never --wait --wait-timeout 120
check_health
echo 'All four services healthy on clean start and restart.'
