#!/bin/sh
# Generates per-role NATS passwords once. Each role mount sees only its file.
set -eu

generate() {
	dir="$1"
	file="$dir/password"
	mkdir -p "$dir"
	if [ ! -s "$file" ]; then
		umask 077
		head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$file.tmp"
		mv "$file.tmp" "$file"
	fi
	# NATS parses environment values as config literals. A hex password
	# starting with e.g. 20e0 can be misread as a number. Quote only the
	# server's literal; clients keep reading the original bytes on disk.
	printf '"%s"' "$(cat "$file")"
}

NATS_GAME_PASSWORD="${NATS_GAME_PASSWORD:-$(generate "${NATS_GAME_SECRET_DIR:-/run/secrets/nats-game}")}"
NATS_ENGINE_PASSWORD="${NATS_ENGINE_PASSWORD:-$(generate "${NATS_ENGINE_SECRET_DIR:-/run/secrets/nats-engine}")}"
export NATS_GAME_PASSWORD NATS_ENGINE_PASSWORD
export NATS_GAME_USER="${NATS_GAME_USER:-game}"
export NATS_ENGINE_USER="${NATS_ENGINE_USER:-engine}"
unset NATS_GAME_PASSWORD_FILE NATS_ENGINE_PASSWORD_FILE

exec nats-server -c /etc/nats/nats-server.conf
