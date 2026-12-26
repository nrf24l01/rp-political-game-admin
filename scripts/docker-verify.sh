#!/bin/sh
set -eu
net=worldverify-$$
docker network create "$net" >/dev/null
trap 'docker rm -f "$net-pg" >/dev/null; docker network rm "$net" >/dev/null' EXIT
docker run -d --name "$net-pg" --network "$net" -e POSTGRES_PASSWORD=temporary postgres:17-alpine@sha256:c7526c0f6c3f30260a563d7bcf8ad778effac59a44f8ffa86678c35418338609
docker run --rm --network "$net" -v "$PWD:/src:ro" \
  -e TEST_DATABASE_URL="postgres://postgres:temporary@$net-pg/postgres?sslmode=disable" \
  -e CONTAINER_TEST=1 golang:1.27-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414 \
  sh -ec 'apk add --no-cache make coreutils diffutils protobuf-dev build-base git
  mkdir /work
  cd /work
  cp -r /src/Makefile /src/go.* /src/sqlc.yaml /src/cmd /src/contracts /src/internal /src/templates /src/scripts /src/deploy /src/tests /src/data .
  make build verify'
