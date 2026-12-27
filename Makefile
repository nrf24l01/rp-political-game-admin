# Makefile binds commands only. Business logic lives in tests/ and internal/.

SHELL := /bin/sh
VERSION ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
LOCAL_TAG ?= local-$(VERSION)
GO_LDFLAGS := -s -w -X github.com/nrf24l01/rp-political-game-admin/internal/app.Version=$(VERSION)
GOFILES := cmd contracts internal

.PHONY: help build web-install web-build images dev dev-stop generate check-generated test lint integration e2e upgrade verify docker-verify smoke live metrics

help:
	@printf '%s\n' \
		'make build           build the web UI (Bun) and compile game and engine into bin/' \
		'make web-build       build the Vue admin UI with Bun into internal/web/static/dist' \
		'make images          build both local Docker targets' \
		'make dev             run an isolated local stand (config.dev.yml)' \
		'make dev-stop        stop only that stand' \
		'make generate        regenerate protobuf and sqlc' \
		'make check-generated fail if generated files differ' \
		'make test            fast unit tests' \
		'make lint            gofmt and go vet' \
		'make integration     real PostgreSQL and JetStream' \
		'make e2e             section 00 end-to-end' \
		'make upgrade         migration matrix on legacy schemas' \
		'make verify          full local gate' \
		'make docker-verify   the same gate inside a container' \
		'make smoke           one compose file, clean start and restart' \
		'make live            explicit manual model run (needs a key)' \
		'make metrics         both /metrics from inside the containers'

web-install:
	cd web && bun install

# Frontend build: Bun only (no Vite/npm). Output goes to
# internal/web/static/dist for go:embed; .gitkeep keeps the embed valid
# before the first build.
web-build: web-install
	cd web && bun check ./src && bun run build

build: web-build
	CGO_ENABLED=0 go build -trimpath -ldflags="$(GO_LDFLAGS)" -o bin/ ./cmd/...

images:
	docker build -f deploy/Dockerfile --target game --build-arg VERSION=$(VERSION) -t rp1936/game:$(LOCAL_TAG) .
	docker build -f deploy/Dockerfile --target engine --build-arg VERSION=$(VERSION) -t rp1936/engine:$(LOCAL_TAG) .

dev: images
	@test -f config.dev.yml || { cp config.yml.example config.dev.yml; echo "edit config.dev.yml (test bot only), then rerun make dev"; exit 2; }
	GAME_IMAGE=rp1936/game:$(LOCAL_TAG) ENGINE_IMAGE=rp1936/engine:$(LOCAL_TAG) \
	CONFIG_FILE=config.dev.yml docker compose -p rp1936-dev up -d --pull never --no-build --wait --wait-timeout 180

dev-stop:
	docker compose -p rp1936-dev down

generate:
	@mkdir -p .tools
	@protoc-gen-go --version 2>/dev/null | grep -q 'v1\.36\.9$$' || GOBIN=$(CURDIR)/.tools go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.9
	@sqlc version 2>/dev/null | grep -q '^v1\.32\.0$$' || GOBIN=$(CURDIR)/.tools go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.32.0
	PATH=$(CURDIR)/.tools:$$PATH protoc --go_out=. --go_opt=paths=source_relative contracts/v1/messages.proto
	sed -i '/^\/\/ .*protoc .*v[0-9]/d' contracts/v1/messages.pb.go
	PATH=$(CURDIR)/.tools:$$PATH sqlc generate -f internal/postgres/sqlc.yaml

check-generated:
	@set -e; temp=$$(mktemp -d); trap 'rm -rf "$$temp"' EXIT; \
	cp -R --parents contracts/v1/messages.pb.go internal/postgres/db "$$temp"; \
	$(MAKE) generate; \
	for f in contracts/v1/messages.pb.go internal/postgres/db; do diff -ru "$$temp/$$f" "$$f"; done; \
	find "$$temp/internal/postgres/db" -type f | sed "s#$$temp/##" | while read -r f; do test -e "$$f" || { echo "generated file removed: $$f"; exit 1; }; done; \
	for f in internal/postgres/db/*.sql.go; do base=$$(basename "$$f" .sql.go); test -f "internal/postgres/queries/$$base.sql" || { echo "stale generated file: $$f"; exit 1; }; done

test:
	go test ./...

lint:
	@test -z "$$(gofmt -l $(GOFILES) tests)" || { gofmt -l $(GOFILES) tests; echo "run gofmt -w"; exit 1; }
	go vet ./...

integration:
	sh tests/run.sh integration

e2e:
	sh tests/run.sh e2e

upgrade:
	sh tests/run.sh upgrade

verify: check-generated lint test
	go test -race -count=1 ./...
	$(MAKE) integration
	$(MAKE) e2e
	$(MAKE) upgrade

docker-verify:
	sh tests/verify.sh

smoke:
	sh tests/smoke/run.sh

live:
	sh tests/live/run.sh

metrics:
	docker compose exec -T game curl -fsS http://127.0.0.1:8000/metrics
	docker compose exec -T engine curl -fsS http://127.0.0.1:8000/metrics
