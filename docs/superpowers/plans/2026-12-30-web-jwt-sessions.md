# JWT web sessions Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Вход в веб-панель переживает рестарт `game` благодаря stateless JWT-cookie вместо in-memory сессий.

**Architecture:** Минимальный HS256-JWT на stdlib в `internal/web/jwt.go`; секрет выводится из учётных данных входа, claims несут `login`, `csrf`, `jti`, `iat`, `exp`. Скользящий срок — переиздание cookie на половине TTL; logout — in-memory denylist по `jti`.

**Tech Stack:** Go (stdlib crypto/hmac, base64, json), существующий HTTP-слой `internal/web`.

---

### 1. Токены

- [ ] `internal/web/jwt_test.go`: округление issue→parse, подделанная подпись, истёкший `exp`, `alg: none` и чужой `alg` отклоняются, постоянное-время сравнение (там, где проверяемо).
- [ ] `internal/web/jwt.go`: `jwtIssue(secret, claims)`, `jwtParse(secret, token)`; секрет `jwtKey(login, password) = HMAC-SHA256("1936-web-jwt-v1", login+"\x00"+password)`; только HS256, заголовок без `alg`-выбора, base64url без паддинга.
- [ ] `go test ./internal/web -run TestJWT` — сначала красный, затем зелёный. Commit.

### 2. Замена сессий

- [ ] `internal/web/sessions.go`: убрать store сессий; оставить limiter, cookie-хелперы и denylist `jti` со sweep. `internal/web/server.go`: login строит токен из конфига (`web.login/password` или `web.users`), `current` проверяет подпись, срок, учётку в конфиге, denylist; TelegramID из конфига по login; переиздание cookie при остатке < TTL/2.
- [ ] `internal/web/web_test.go`: дополнить тесты — сессия жива в новом `Server` с тем же конфигом; CSRF из login-ответа совпадает с claim; удалённая учётка — 401; logout → 401; переиздание cookie сохраняет `csrf`. Прежние тесты остаются зелёными.
- [ ] `go test ./internal/web -count=1`, `gofmt -l internal/web`. Commit.

### 3. Сборка

- [ ] `docs/admin.md`: абзац про JWT-сессии (сессия переживает рестарт, срок скользящий, logout до истечения токена).
- [ ] `make verify` полностью на чистой копии; только потом push и деплой.

---
