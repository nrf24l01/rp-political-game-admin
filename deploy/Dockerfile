# syntax=docker/dockerfile:1
# Build context is the repository root. Two runtime targets: game and engine.
ARG GO_IMAGE=golang:1.27-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414
FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY contracts ./contracts
COPY internal ./internal
COPY deploy ./deploy
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -mod=readonly -trimpath \
    -ldflags="-s -w -X github.com/nrf24l01/rp-political-game-admin/internal/app.Version=${VERSION}" \
    -o /out/ ./cmd/game ./cmd/engine

FROM alpine:3.23@sha256:85fe1e81d6758c208f3e1eed4338a1997e19d4be002d4dd32d3100c9a8c010a0 AS runtime
WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata curl su-exec \
    && addgroup -S app && adduser -S -G app -H app \
    && mkdir -p /run/rp1936 && chown app:app /run/rp1936
COPY --chown=root:root deploy/entrypoint.sh /usr/local/bin/rp1936-entrypoint
RUN chmod 0755 /usr/local/bin/rp1936-entrypoint
EXPOSE 8000

FROM runtime AS game
COPY --from=build /out/game /app/game
ENTRYPOINT ["/usr/local/bin/rp1936-entrypoint", "/app/game"]

FROM runtime AS engine
COPY --from=build /out/engine /app/engine
ENTRYPOINT ["/usr/local/bin/rp1936-entrypoint", "/app/engine"]

# Verification image: same checks as `make verify`, no Docker socket, no host
# directory mount with live secrets.
FROM golang:1.27-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414 AS verify
RUN apk add --no-cache git make bash protobuf-dev build-base diffutils curl
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY Makefile ./
COPY cmd ./cmd
COPY contracts ./contracts
COPY internal ./internal
COPY deploy ./deploy
COPY tests ./tests
COPY data ./data
COPY config.yml.example ./
RUN --mount=type=cache,target=/go/pkg/mod \
    GOBIN=/usr/local/bin go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.9 \
    && GOBIN=/usr/local/bin go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.32.0
ENV CONTAINER_TEST=1
CMD ["make", "verify"]
