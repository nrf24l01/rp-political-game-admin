#!/bin/sh
# Manual live run against the configured provider. Never part of verify.
#   LLM_API_KEY=... make live
set -eu
cd "$(dirname "$0")/../.."
: "${LLM_API_KEY:?set LLM_API_KEY for an explicit live run}"

# Reuse the isolated database runner but with the live build tag.
TEST_LIVE_KEY="$LLM_API_KEY" sh tests/run.sh live "$@"
