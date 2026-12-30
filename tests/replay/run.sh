#!/bin/sh
# Isolated replay E2E: the whole Telegram Desktop export is replayed as real
# Telegram Bot API traffic against an anonymized update stream, test containers,
# a test database and a local Telegram/LLM mock. The export is never copied into
# the repository and nothing leaves the machine; in offline mode no real LLM is
# contacted at all.
#
#   REPLAY_JSON=/abs/path/result.json sh tests/replay/run.sh
#
# Opt-in live provider (run manually, never started by another process):
#
#   REPLAY_JSON=/abs/path/result.json REPLAY_LIVE=1 LLM_API_KEY=... sh tests/replay/run.sh
#
# REPLAY_BIND_WAR=1 registers the battle with /bind_war instead of
# /battle JP CN: the service derives the parties itself and the verifier
# asserts the derivation. /resolve stays the calculation fallback.
#
# Live mode restrictions: the key is read from the environment only, is written
# solely into a temporary 0600 config outside every docker context, is never
# echoed, logged or stored; only anonymized battle text is sent to the provider,
# the rest of the export never leaves the machine. No key may appear in Git,
# logs or the command line of any process.
set -eu
cd "$(dirname "$0")/../.."
root=$(pwd)

# Never inherit a live deployment from the caller's shell.
unset DATABASE_URL POSTGRES_PASSWORD POSTGRES_USER POSTGRES_DB POSTGRES_HOST POSTGRES_PORT \
	NATS_URL NATS_GAME_USER NATS_GAME_PASSWORD NATS_ENGINE_USER NATS_ENGINE_PASSWORD \
	TELEGRAM_BOT_TOKEN CONFIG_FILE TEST_MODE
[ -n "${REPLAY_JSON:-}" ] || { echo "REPLAY_JSON=/abs/path/result.json is required" >&2; exit 2; }
[ -f "$REPLAY_JSON" ] || { echo "REPLAY_JSON does not point at a readable file" >&2; exit 2; }
case "$REPLAY_JSON" in /*) ;; *) echo "REPLAY_JSON must be absolute" >&2; exit 2;; esac

live=${REPLAY_LIVE:-0}
bind_war=${REPLAY_BIND_WAR:-0}
if [ "$live" = "1" ]; then
	[ -n "${LLM_API_KEY:-}" ] || { echo "REPLAY_LIVE=1 needs LLM_API_KEY in the environment" >&2; exit 2; }
	llm_key="$LLM_API_KEY"
	unset LLM_API_KEY
else
	unset LLM_API_KEY
fi

command -v curl >/dev/null 2>&1 || { echo "curl is required" >&2; exit 2; }
command -v docker >/dev/null 2>&1 || { echo "docker is required" >&2; exit 2; }
command -v python3 >/dev/null 2>&1 || { echo "python3 is required" >&2; exit 2; }
command -v go >/dev/null 2>&1 || { echo "go is required" >&2; exit 2; }

if [ "${REPLAY_USE_ENV_IMAGES:-0}" != "1" ]; then
	unset GAME_IMAGE ENGINE_IMAGE
	# One VERSION / LOCAL_TAG pair for the whole run, exactly like the
	# Makefile default: local-<git sha> instead of a stale local-dev tag.
	VERSION=${REPLAY_VERSION:-$(git -C "$root" rev-parse --short HEAD 2>/dev/null || echo dev)}
	LOCAL_TAG="local-$VERSION"
	make images VERSION="$VERSION" LOCAL_TAG="$LOCAL_TAG" >/dev/null
	GAME_IMAGE="rp1936/game:$LOCAL_TAG"
	ENGINE_IMAGE="rp1936/engine:$LOCAL_TAG"
else
	: "${GAME_IMAGE:?GAME_IMAGE is required}"
	: "${ENGINE_IMAGE:?ENGINE_IMAGE is required}"
fi
export GAME_IMAGE ENGINE_IMAGE

web_port=${REPLAY_WEB_PORT:-18082}
llm_port=${REPLAY_MOCK_PORT:-18083}
project="rp1936-replay-$(date +%s)-$$"
# /tmp/opencode is preferred but not required; plain /tmp works too.
if [ -d /tmp/opencode ]; then
	work=$(mktemp -d /tmp/opencode/replay-XXXXXXXX)
else
	work=$(mktemp -d /tmp/rp1936-replay-XXXXXXXX)
fi
mock_image="rp1936-replay-mock:$project"
mock_name="$project-mock"

cleanup() {
	if [ "${REPLAY_KEEP:-0}" = "1" ]; then
		echo "kept project $project, mock $mock_name and work dir $work" >&2
		return
	fi
	docker rm -f "$mock_name" >/dev/null 2>&1 || true
	docker image rm "$mock_image" >/dev/null 2>&1 || true
	docker compose --env-file /dev/null -p "$project" -f compose.yaml down --volumes --remove-orphans >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

CGO_ENABLED=0 go build -o "$work/mock" ./tests/replay/mock
printf 'FROM alpine:3.23\nCOPY mock /mock\nENTRYPOINT ["/mock"]\n' >"$work/Dockerfile"
docker build -q -t "$mock_image" "$work" >/dev/null

# The anonymized update stream is produced from the export in place; the work
# dir holds it only and is removed on exit.
# live=1 narrows the stream to explicit game formulations — no neural-network
# metatexts, at least one Japanese-division game order — before anything is
# written, so the provider can only ever receive game posts. bind_war=1 swaps
# /battle JP CN for /bind_war with the topic name carried in the update.
python3 tests/replay/convert.py "$REPLAY_JSON" "$work" \
	"$([ "$live" = 1 ] && echo live)" "$([ "$bind_war" = 1 ] && echo bindwar)"

# Configuration derived from the tracked template. In live mode the provider
# key is added here, in a 0600 temp file that is bind-mounted read-only and
# never enters a docker context or build cache.
cp config.yml.example "$work/config.yml"
[ "$live" = "1" ] && export REPLAY_LLM_KEY="$llm_key"
if [ "$live" = "1" ]; then
	llm_kind=live
else
	llm_kind=mock
fi
python3 - "$work/config.yml" "$llm_kind" <<'PY'
import re, sys, os
p, kind = sys.argv[1], sys.argv[2]
key = os.environ.get("REPLAY_LLM_KEY", "")
s = open(p).read()
def sub(pat, rep, s): return re.sub(pat, rep, s, count=1, flags=re.M)
s = sub(r'^  admin_user_id:.*$', '  admin_user_id: 900', s)
s = sub(r'^  bot_token:.*$', '  bot_token: "42:replay-token"', s)
s = sub(r'(?m)^  base_url: https://api.telegram.org.*$', '  base_url: http://replay-mock:8080', s)
s = sub(r'^  allow_insecure_base_url:.*$', '  allow_insecure_base_url: true', s)
s = sub(r'^  timezone:.*$', '  timezone: UTC', s)
s = sub(r'^  scenario_path:.*$', '  scenario_path: /data/game1936.json', s)
if kind == "live":
    s = sub(r'(?m)^  base_url: https://cla.*$', '  base_url: https://cla.de.bober.cc/v1', s)
    s = sub(r'^  model:.*$', '  model: deepseek-v4.1-flash', s)
    s = sub(r'^  reasoning_effort:.*$', '  reasoning_effort: low', s)
    s = sub(r'^  api_key:.*$', '  api_key: "%s"' % key, s)
else:
    s = sub(r'(?m)^  base_url: https://cla.*$', '  base_url: http://replay-mock:8080/v1', s)
    s = sub(r'^  model:.*$', '  model: replay-mock', s)
    s = sub(r'^  api_key:.*$', '  api_key: "replay-key"', s)
s = sub(r'^  addr: 127.0.0.1:8080$', '  addr: 127.0.0.1:8080', s)
s = sub(r'^  login: ""$', '  login: replay-admin', s)
s = sub(r'^  password: ""$', '  password: replay-pass-1936', s)
open(p, "w").write(s)
PY
unset REPLAY_LLM_KEY
chmod 0600 "$work/config.yml"

# Web panel published only on loopback on the isolated port; the mock control
# plane is reachable on the second loopback port. The override keeps the
# relative paths of the tracked compose file intact.
printf 'services:\n  game:\n    ports: !override ["127.0.0.1:%s:8080"]\n' "$web_port" >"$work/compose.replay.yaml"
cflags="--env-file /dev/null -p $project -f compose.yaml -f $work/compose.replay.yaml"

export CONFIG_FILE="$work/config.yml"

docker compose $cflags create >/dev/null
docker run -d --rm --name "$mock_name" --network "${project}_providers" --network-alias replay-mock \
	-p "127.0.0.1:$llm_port:8080" "$mock_image" >/dev/null
mock="http://127.0.0.1:$llm_port"
base="http://127.0.0.1:$web_port"

up() {
	if ! docker compose $cflags up -d --no-build --pull never --wait --wait-timeout 300; then
		# Diagnostics stay structural: ps and safe aggregates only. Container
		# logs may carry private game material and are never printed.
		docker compose $cflags ps >&2 || true
		exit 1
	fi
}
up

pg() { docker compose $cflags exec -T postgres psql -U game -d game -tAc "$1"; }
mctl() { curl -q -fsS "$@"; }
push() { curl -q -fsS -X POST --data-binary "$1" "$mock/control/push" >/dev/null; }
i=0
until mctl "$mock/healthz" >/dev/null 2>&1; do
	i=$((i + 1)); [ "$i" -gt 30 ] && { echo "mock not ready" >&2; exit 1; }; sleep 1
done

# Safe failure diagnostics: only aggregates — kind/status/error_code of the
# jobs, stage/status/token sums of the model calls, delivery modes. No bodies,
# no texts, no container logs.
diag() {
	echo "job: $(pg "select kind, status, coalesce(error_code,'') as ec, count(*)
		from job group by 1, 2, 3")" >&2
	echo "llm: $(pg "select stage, status, sum(coalesce(tokens_in,0)),
		sum(coalesce(tokens_out,0)), count(*) filter (where finished_at is not null),
		count(*) from llm_call where coalesce(tool_call_id::text,'')='' group by 1, 2")" >&2
	echo "delivery: $(pg "select mode, status, count(*) from delivery group by 1, 2")" >&2
}

wait_sql() {
	sql=$1
	want=$2
	label=$3
	iters=${4:-180}
	i=0
	until [ "$(pg "$sql")" = "$want" ]; do
		i=$((i + 1)); [ "$i" -gt "$iters" ] && {
			echo "timeout waiting for $label" >&2
			diag
			exit 1
		}; sleep 2
	done
}

# The transcript is pushed in order; the game's own Bot API polling drains it.
n=0
while IFS= read -r line; do
	push "$line"
	n=$((n + 1))
done <"$work/updates.jsonl"

exp_events=$(python3 -c "
import json,sys
d=json.load(open(sys.argv[1]))
print(len(d['events']) + (len(d['battle']) if d.get('bind_war') else 0))" "$work/expected.json")
exp_battle=$(python3 -c "import json,sys;print(len(json.load(open(sys.argv[1]))['battle']))" "$work/expected.json")

wait_sql "select count(*) from pub_revision" "$exp_events" "events stored"
wait_sql "select count(*) from battle_input" "$exp_battle" "battle inputs stored"

# In bindwar mode the calculation starts only through the real user path:
# the bot answers /bind_war with a private «Рассчитать» button, the driver
# waits for it and presses it with a real callback_query of the host —
# correct update_id, message reference and callback_data. No /resolve is
# ever sent on this path.
if [ "$bind_war" = "1" ]; then
	button=""
	i=0
	until button=$(mctl "$mock/control/sent" | python3 -c '
import json,sys
d=json.load(sys.stdin)
for s in d["sent"]:
	if s.get("chat") == 900 and s.get("reply_markup"):
		for row in s["reply_markup"].get("inline_keyboard", []):
			for b in row:
				if b.get("callback_data") and b.get("text") == "Рассчитать":
					print(s["message_id"], b["callback_data"])
					raise SystemExit
sys.exit(1)'); do
		i=$((i + 1)); [ "$i" -gt 60 ] && {
			echo "no Рассчитать button appeared in the host DM" >&2
			exit 1
		}; sleep 2
	done
	msg_id=$(printf '%s' "$button" | cut -d' ' -f1)
	token=$(printf '%s' "$button" | cut -d' ' -f2)
	case "$msg_id" in ''|*[!0-9]*) echo "bad button message id" >&2; exit 1;; esac
	case "$token" in ''|*[!A-Za-z0-9-]*) echo "bad callback token" >&2; exit 1;; esac
	python3 - "$mock" "$msg_id" "$token" <<'PY'
import json, sys, urllib.request
mock, msg, token = sys.argv[1], int(sys.argv[2]), sys.argv[3]
upd = {"update_id": 999999, "callback_query": {
	"id": "replay-callback-1",
	"from": {"id": 900, "is_bot": False, "first_name": "Ведущий"},
	"message": {"message_id": msg, "date": 1, "chat": {"id": 900, "type": "private"},
				"from": {"id": 42, "is_bot": True, "first_name": "replay"}},
	"data": token}}
req = urllib.request.Request(mock + "/control/push", data=json.dumps(upd).encode(), method="POST")
urllib.request.urlopen(req).read()
PY
fi
# Extraction settles at the game's own pace and the calculation is started by
# the callback or the /resolve fallback; the long window stays for the normal
# live course. But once an extract or battle job ends terminal failed there is
# nothing left to wait for: the failure is diagnosed and reported immediately
# with safe aggregates only.
calc_iter=450
i=0
until [ "$(pg "select count(*) from job
	where status in ('pending','active','sending')")" = "0" ]; do
	failed=$(pg "select count(*) from job
		where kind in ('extract','battle') and status='failed'")
	[ "$failed" != "0" ] && {
		echo "terminal failed extract/battle job, not waiting" >&2
		diag
		exit 1
	}
	i=$((i + 1)); [ "$i" -gt "$calc_iter" ] && {
		echo "timeout waiting for all jobs to settle" >&2
		diag
		exit 1
	}; sleep 2
done
wait_sql "select count(*) from delivery where mode='dm' and status='sent'" "1" "battle draft delivered" 60

# A real duplicate: the mock serves the /reg update a second time.
reg_id=$(sed -n '2p' "$work/updates.jsonl" | python3 -c "import json,sys;print(json.load(sys.stdin)['update_id'])")
mctl -X POST --data-binary "{\"update_id\":$reg_id}" "$mock/control/resend" >/dev/null
sleep 4

# Secret hygiene: neither the bot token, nor the mock key, nor (in live mode)
# the provider key may appear anywhere in the compose logs.
logs=$(docker compose $cflags logs --no-color 2>&1 || true)
for marker in "42:replay-token" "replay-key"; do
	case "$logs" in *"$marker"*) echo "secret marker leaked into logs" >&2; exit 1;; esac
done
if [ "$live" = "1" ]; then
	case "$logs" in *"$llm_key"*) echo "provider key leaked into logs" >&2; exit 1;; esac
fi

# Dumps for the assertion pass. JSON keeps multi-line bodies intact. The LLM
# journal carries the full bodies: the verifier compares every attempt with
# the real panel API details (fetched below through the session) and with the
# real replayed input.
mctl "$mock/control/sent" >"$work/mock_sent.json"
mctl "$mock/control/llmlog" >"$work/mock_llm.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select msg_id, body from pub_revision order by msg_id) t" >"$work/db_events.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select msg_id, body from battle_input order by msg_id) t" >"$work/db_battle.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select attempt_id, stage, status, coalesce(http_status,0) as http_status,
		coalesce(tokens_in,0) as tokens_in, coalesce(tokens_out,0) as tokens_out,
		coalesce(error,'') as error, finished_at is not null as finished,
		coalesce(tool_call_id::text,'') as tool_call_id,
		coalesce(tool_name::text,'') as tool_name,
		coalesce(parent_attempt_id::text,'') as parent_attempt_id,
		coalesce(trace_id::text,'') as trace_id,
		length(request_body) as req_len, length(response_body) as resp_len,
		request_body, response_body
	from llm_call order by started_at) t" >"$work/db_llm.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select mode, status from delivery) t" >"$work/db_delivery.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select msg_id, rev, generation, effects, unresolved from effect_set
	order by msg_id, rev, generation) t" >"$work/db_effects.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select kind, status, count(*) from job group by kind, status) t" >"$work/db_jobs.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select dedup from job where kind='extract' and status='accepted') t" \
	>"$work/db_accepted_extract.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select distinct thread_id, round_no, party_a, party_b, status from battle) t" \
	>"$work/db_battle_sides.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select distinct side from battle_input) t" >"$work/db_battle_inputs_sides.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select distinct side, author_id from battle_input) t" \
	>"$work/db_battle_input_authors.json"
pg "select coalesce(json_agg(row_to_json(t)),'[]'::json) from (
	select thread_id, title from thread_name) t" >"$work/db_thread_name.json"

# Web panel over the isolated loopback port; the journal list and every
# per-attempt detail come from the real API through the panel session.
jar="$work/cookies.txt"
code=$(curl -q -sS -o "$work/me.json" -w '%{http_code}' -c "$jar" "$base/api/me" || true)
curl -q -sS -c "$jar" -X POST -H 'Content-Type: application/json' \
	--data '{"login":"replay-admin","password":"replay-pass-1936"}' "$base/api/login" >/dev/null
curl -q -sS -b "$jar" "$base/api/overview" >"$work/api_overview.json"
curl -q -sS -b "$jar" "$base/api/events?limit=500" >"$work/api_events.json"
curl -q -sS -b "$jar" "$base/api/players" >"$work/api_players.json"
curl -q -sS -b "$jar" "$base/api/knowledge" >"$work/api_knowledge.json"
curl -q -sS -b "$jar" "$base/api/llmcalls?limit=200" >"$work/api_llmcalls.json"
python3 -c "
import json,sys
for c in json.load(open(sys.argv[1]))['calls']:
    print(c['attempt_id'])" "$work/api_llmcalls.json" >"$work/attempt_ids.txt"
while read -r attempt; do
	[ -n "$attempt" ] || continue
	case "$attempt" in *[!A-Za-z0-9-]*) echo "bad attempt id" >&2; exit 1;; esac
	curl -q -sS -b "$jar" "$base/api/llmcalls/$attempt" >"$work/api_llmcall_$attempt.json"
done <"$work/attempt_ids.txt"

mode=offline
[ "$live" = "1" ] && mode=live
llm_count=$(pg "select count(*) from llm_call where coalesce(tool_call_id::text,'')=''")
echo "replay mode=$mode updates=$n events=$exp_events battle=$exp_battle llm_calls=$llm_count bind_war=$bind_war"
python3 tests/replay/verify.py "$work"
