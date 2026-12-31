# War events Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development.

**Goal:** Ведущий видит события войны с разбором и рассчитывает победителя одной кнопкой.

**Architecture:** Актуальные события хроники задают состав войны. Веб и Telegram используют общую очередь, приватный расчёт отделён от утверждения.

**Tech Stack:** Go, PostgreSQL, Vue, Bun.

---

- [ ] `internal/engine/workflows/battle.go`: проверить A-only/B-only, убрать принудительный insufficient, запретить выдуманные действия. `go test ./internal/engine/workflows -run Battle`.
- [ ] `internal/postgres/wars_web.go`, `internal/game/web_glue.go`: в `TestWarsViewListAndDetail` сверить события и принятый расчёт, использовать `job.created_at` и текущие ревизии.
- [ ] `internal/web/handlers.go`: POST `/api/wars/{thread}/calculate` с CSRF, инициатором и защитой повторного запуска. `go test ./internal/web`.
- [ ] `web/src/views/Wars.vue`: вывести `events`, разбор и кнопку, обновлять до завершения. `bun run build`.
- [ ] Проверить восстановление старого сообщения без выдуманной даты, не перезапускать уже принятые события.
- [ ] `make verify`, CI, проверить на сервере стороны и наличие результатов обработки.
