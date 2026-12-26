export PATH := $(CURDIR)/.tools:$(PATH)
GEN := contracts/v1/messages.pb.go internal/store/db
.PHONY: generate build test integration e2e live verify check-generated docker-verify
generate:
	@mkdir -p .tools
	@protoc-gen-go --version 2>/dev/null | grep -q 'v1\.36\.9$$' || GOBIN=$(CURDIR)/.tools go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.9
	@sqlc version 2>/dev/null | grep -q '^v1\.32\.0$$' || GOBIN=$(CURDIR)/.tools go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.32.0
	protoc --go_out=. --go_opt=paths=source_relative contracts/v1/messages.proto
	sed -i '/^\/\/ .*protoc .*v[0-9]/d' contracts/v1/messages.pb.go
	sqlc generate
check-generated:
	@set -e; temp=$$(mktemp -d); trap 'rm -rf "$$temp"' EXIT; cp -R --parents $(GEN) "$$temp"; $(MAKE) generate; for f in $(GEN); do diff -ru "$$temp/$$f" "$$f"; done
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/ ./cmd/...
test:
	go test ./...
integration e2e:
	sh scripts/test.sh $@
live:
	sh scripts/live.sh
verify: check-generated
	test -z "$$(gofmt -l cmd contracts internal templates tests)"
	go vet ./...
	go test -race -count=1 ./...
	$(MAKE) integration
	$(MAKE) e2e
metrics:
	docker compose exec -T game curl -fsS http://127.0.0.1:8000/metrics
	docker compose exec -T engine curl -fsS http://127.0.0.1:8000/metrics
docker-verify:
	sh scripts/docker-verify.sh
