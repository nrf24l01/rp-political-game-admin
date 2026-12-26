#!/bin/sh
# Generates the database password once and hands it to the stock PostgreSQL
# entrypoint. An existing data directory without a managed secret must never
# receive a fresh password silently.
set -eu

dir="${DB_SECRET_DIR:-/run/secrets/db}"
file="$dir/password"
data="${PGDATA:-/var/lib/postgresql/data}"
mkdir -p "$dir"

if [ ! -s "$file" ]; then
	if [ -n "${POSTGRES_PASSWORD:-}" ]; then
		umask 077
		printf '%s' "$POSTGRES_PASSWORD" >"$file.tmp"
		mv "$file.tmp" "$file"
	elif [ -s "$data/PG_VERSION" ]; then
		echo "credentials.migration_required: existing database in $data has no $file" >&2
		echo "Run once with POSTGRES_PASSWORD=<current password> docker compose up -d" >&2
		echo "or restore the documented backup. A new password is never generated over live data." >&2
		exit 78
	else
		umask 077
		head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$file.tmp"
		mv "$file.tmp" "$file"
	fi
fi

POSTGRES_PASSWORD="$(cat "$file")"
export POSTGRES_PASSWORD
unset POSTGRES_PASSWORD_FILE
exec docker-entrypoint.sh "$@"
