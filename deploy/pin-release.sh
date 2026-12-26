#!/bin/sh
# Pins the verified image pair by OCI digest in compose.yaml.
#
#   deploy/pin-release.sh <game-ref> <engine-ref> <version>
#
# <version> is recorded next to the pin (normally the full commit SHA).
# Both refs must already be published. The script never builds or retags.
set -eu
cd "$(dirname "$0")/.."

game_ref="${1:?usage: pin-release.sh <game-ref> <engine-ref> <version>}"
engine_ref="${2:?usage: pin-release.sh <game-ref> <engine-ref> <version>}"
version="${3:?usage: pin-release.sh <game-ref> <engine-ref> <version>}"

digest() {
	docker buildx imagetools inspect "$1" --format '{{.Manifest.Digest}}'
}

game_digest=$(digest "$game_ref")
engine_digest=$(digest "$engine_ref")
case "$game_digest" in sha256:*) ;; *) echo "invalid game digest: $game_digest" >&2; exit 1 ;; esac
case "$engine_digest" in sha256:*) ;; *) echo "invalid engine digest: $engine_digest" >&2; exit 1 ;; esac

game_repo=${game_ref%%:*}
engine_repo=${engine_ref%%:*}
game_repo=${game_repo%@*}
engine_repo=${engine_repo%@*}
game_image="${game_repo}@${game_digest}"
engine_image="${engine_repo}@${engine_digest}"

tmp=$(mktemp)
awk -v g="$game_image" -v e="$engine_image" -v v="$version" '
	/^  game:$/ { svc="game" }
	/^  engine:$/ { svc="engine" }
	svc=="game" && /^    image:/ { print "    image: ${GAME_IMAGE:-" g "} # release " v; svc=""; next }
	svc=="engine" && /^    image:/ { print "    image: ${ENGINE_IMAGE:-" e "} # release " v; svc=""; next }
	{ print }
' compose.yaml >"$tmp"
mv "$tmp" compose.yaml

cat >release.txt <<EOF
version=${version}
game=${game_image}
engine=${engine_image}
EOF
echo "pinned ${version}"
echo "  game   ${game_image}"
echo "  engine ${engine_image}"
