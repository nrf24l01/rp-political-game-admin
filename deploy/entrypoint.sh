#!/bin/sh
set -eu
src="${CONFIG_PATH:-/app/config.yml}"
dst="/run/rp1936/config.yml"
if [ ! -r "$src" ]; then
  echo "config_error: config file not found or unreadable at $src (copy config.yml.example to config.yml)" >&2
  exit 1
fi
mkdir -p /run/rp1936
cp "$src" "$dst"
chmod 600 "$dst"
if [ "$(id -u)" = 0 ]; then
  chown app:app "$dst" 2>/dev/null || true
  export CONFIG_PATH="$dst"
  exec su-exec app "$@"
fi
export CONFIG_PATH="$dst"
exec "$@"
