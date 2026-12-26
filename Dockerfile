# syntax=docker/dockerfile:1
FROM golang:1.27-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" \
    -o /out/ ./cmd/game ./cmd/engine

FROM alpine:3.23@sha256:85fe1e81d6758c208f3e1eed4338a1997e19d4be002d4dd32d3100c9a8c010a0 AS runtime
WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata curl \
    && addgroup -S app && adduser -S -G app -H app
USER app
EXPOSE 8000

FROM runtime AS game
COPY --from=build /out/game /app/game
COPY --chown=app:app config.yml /app/config.yml
ENTRYPOINT ["/app/game"]

FROM runtime AS engine
COPY --from=build /out/engine /app/engine
COPY --chown=app:app config.yml /app/config.yml
ENTRYPOINT ["/app/engine"]
