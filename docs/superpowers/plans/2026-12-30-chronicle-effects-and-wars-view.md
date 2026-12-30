# Chronicle parse results and wars view Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** В хронике всегда виден результат разбора события; в вебе есть страница «Войны» со списком конфликтов, заявками, последним расчётом и итогом (только чтение).

**Architecture:** `GET /api/events` расширяется эффектами из `effect_set` (привязка как у «Знаний»); новые `GET /api/wars` и `GET /api/wars/{thread}` читают `battle`, `battle_input`, `frozen`, `thread_name`, `war_post`, `pub_revision` и последний расчёт из `llm_call`. Фронтенд: блок разбора в `Chronicle.vue`, новая `Wars.vue` с рендером расчёта как в тестовом бою.

**Tech Stack:** Go, PostgreSQL, Vue 3, TypeScript, Bun.

---

### 1. Эффекты в /api/events

- [ ] Тест `internal/game` (integration): событие с принятым разбором → в `Events` заполнены `effects`/`unresolved`; после void или supersedе-поколения — пусто; неразобранное — пусто, статус не сломан.
- [ ] `internal/postgres/web.go`: в запрос `WebEvents` lateral-join `effect_set` (привязка из `knowledgeBase`: последняя невергнутая ревизия, текущее поколение), поля `Effects []byte`, `Unresolved []byte` (`'[]'::jsonb` по умолчанию).
- [ ] `internal/web/dto.go`: `EventRow.Effects []Effect`, `EventRow.Unresolved []string`; `Effect{Subject,Key,Op,Value string}`. `internal/game/web_glue.go`: распаковка jsonb.
- [ ] `GOFLAGS='-run=TestEvent' sh tests/run.sh integration` зелёный. Commit.

### 2. Блок разбора в Chronicle.vue

- [ ] `web/src/views/Chronicle.vue`: под текстом события блок «Разбор» — всегда виден: строка на эффект «Страна · Подпись ключа · значение», ниже список нераспознанных цитат; пустой разбор — «эффектов нет»; подписи ключей и эффектов — из `web/src/lib/llmlog.ts` (при отсутствии словаря — расширить).
- [ ] `bun check ./src`, `bun run build`, `bun test src/lib/`. Commit.

### 3. Wars API

- [ ] `internal/postgres/wars_web.go` (новый): `WarsList(ctx, tx)` — последний раунд `battle` по каждому топику + `thread_name.title` + день/статус последнего расчёта (`llm_call` stage='battle' через `job.input_id=frozen.id`) + итог (текст последней активной ревизии отрицательного `war_post`); `WarDetail(ctx, tx, thread)` — заявки последнего раунда без voided, вводные последнего `frozen`, JSON последнего успешного расчёта, итог.
- [ ] `internal/game/web_glue.go`: `Wars`, `War` провайдер-методы; `internal/web/{dto.go,handlers.go,server.go}`: DTO, маршруты `GET /api/wars`, `GET /api/wars/{thread}` за `auth`.
- [ ] Тест (integration): bind_war, заявки, расчёт (заглушка результата) — список и детали отдают стороны, заявки, расчёт; после завершения — итог, заявки скрыты как заявки. `GOFLAGS='-run=TestWar' sh tests/run.sh integration`.
- [ ] `go vet`, `gofmt`. Commit.

### 4. Страница Wars.vue

- [ ] `web/src/lib/api.ts`: `wars()`, `war(thread)`; типы. `web/src/main.ts` маршрут `/wars`, `App.vue` пункт меню «Войны».
- [ ] `web/src/views/Wars.vue`: список (статус цветом, стороны названиями, раунд, итог закрытых) + детали по клику (заявки по сторонам, расчёт — рендер как в `Sandbox.vue`, итог).
- [ ] `bun check ./src`, `bun run build`, `bun test src/lib/`. Commit.

### 5. Сборка

- [ ] `docs/admin.md`: абзацы про разбор в хронике и страницу «Войны».
- [ ] `make verify` на чистой копии, затем push, CI, деплой, проверка на сервере.
