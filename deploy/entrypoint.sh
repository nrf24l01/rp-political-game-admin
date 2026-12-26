#!/bin/sh
# Prepares a private copy of the configuration, resolves file-based secrets and
# drops privileges. Runs before either application binary.
set -eu

src="${CONFIG_PATH:-/app/config.yml}"
runtime="${RUNTIME_DIR:-/run/rp1936}"
dst="$runtime/config.yml"

if [ ! -r "$src" ]; then
	echo "config_error: config.unreadable: cannot read $src (copy config.yml.example to config.yml)" >&2
	exit 1
fi

umask 077
mkdir -p "$runtime"
cp "$src" "$dst"
chmod 0600 "$dst"

read_secret() {
	# usage: read_secret ENV_NAME FILE_VAR
	var="$1"
	path="$2"
	eval "current=\${$var:-}"
	if [ -z "$current" ] && [ -n "$path" ] && [ -r "$path" ]; then
		current="$(cat "$path")"
	fi
	if [ -n "$current" ]; then
		export "$var=$current"
	fi
}

read_secret POSTGRES_PASSWORD "${DB_PASSWORD_FILE:-}"
read_secret NATS_GAME_PASSWORD "${NATS_GAME_PASSWORD_FILE:-}"
read_secret NATS_ENGINE_PASSWORD "${NATS_ENGINE_PASSWORD_FILE:-}"
export CONFIG_PATH="$dst"

if [ "$(id -u)" = "0" ]; then
	chown app:app "$runtime" "$dst"
	exec su-exec app:app "$@"
fi
exec "$@"
