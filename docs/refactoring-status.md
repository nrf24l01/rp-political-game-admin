# Статус рефакторинга (PR-00 … PR-09)

Дата: 26.12.2026. Исходная точка: `5912aa6`. Целевое ТЗ — `docs/refactoring.md`.
Этот файл фиксирует фактическое состояние, а не намерения.

## Этапы

| Этап | Статус | Что сделано | Проверка |
|---|---|---|---|
| PR-00 | выполнен | инвентаризация `docs/audit.md`; спецификационные проверки сохранены под тегом `geocontract`; имитаторы Telegram/LLM в `tests/smoke/mock` | `go test ./...`, `make smoke` |
| PR-01 | выполнен | A01, A02, A04–A09, A13: единый токен, приватность первого слова, намерения доставки, `round_frozen`, одна операция назначения, группа из БД, пакетный импорт, коды ошибок, версия в `-X` | unit + integration + e2e |
| PR-02 | выполнен | `002_reconcile_legacy.sql`, `003_delivery_intent.sql`, матрица `tests/upgrade` | `make upgrade` |
| PR-03 | выполнен | один `compose.yaml`; `deploy/`; `internal/postgres`; `internal/telegram`; `tests/`; Makefile; `.dockerignore`/`.gitignore` | `docker compose config`, `make verify`, `make docker-verify`, `make smoke` |
| PR-04 | выполнен | `internal/config` (load/validate/redact), секретные тома, entrypoint без `chown \|\| true`, `/live` `/ready` `/ping` `/metrics`, graceful shutdown, `getMe` | `internal/config` тесты, smoke |
| PR-05 | выполнен | `assignPlayer` + `setCountryActive` + `setNPCEnabled`: команда и кнопка используют одну реализацию | `internal/game/countries_test.go` |
| PR-06 | частично | Bot API в `internal/telegram/client`, шаблоны в `internal/telegram/views`, разбор команд в `internal/telegram/handlers`, намерения доставки, ответ на callback. Маршрутизация update осталась в `internal/game` (без SQL) | `TestDeliveryIntentRecordsOutcome`, smoke |
| PR-07 | частично | секреты и заметки: одна реализация `createSecret`/`saveSecret` и `createNote`/`saveNote`; импорт вынесен в `imports.go`. Остальные модули остались файлами `internal/game` | integration |
| PR-08 | частично | SQL вынесен из Telegram-обработчиков; движок не импортирует хранилище. Разделение `engine/{worker,workflows,runtime}` и глобальные дедлайны стадий не переписаны | `internal/architecture`, `make verify` |
| PR-09 | выполнен | CI: verify → публикация пары по SHA → smoke → продвижение `latest`; документация обновлена; smoke/upgrade прогнаны | GitHub Actions, локальные прогоны |

## Критерии R01–R16

| ID | Статус | Подтверждение |
|---|---|---|
| R01 | да | один `compose.yaml`; `config.yml`, `data/import.json`, `data/local/` не отслеживаются |
| R02 | да | `docker compose config`: 4 сервиса, без `build`, портов, `container_name`, `privileged` |
| R03 | да | `tests/smoke/run.sh`: `cp config.yml.example` → `docker compose up` без `.env` |
| R04 | да | smoke: путь `/bot42:test-token/`, `Authorization` LLM, `bad_path=0`, `bad_auth=0` |
| R05 | да | `internal/config/config_test.go`: `config.required/invalid/syntax/deprecated/unreadable/too_large`, секреты не печатаются |
| R06 | да | `tests/upgrade`: пустая схема, отсутствующая колонка, сохранённый `false`, несовместимый тип, повторный старт |
| R07 | да | `internal/architecture`: domain/engine/telegram без запрещённых импортов; `router.go`, `ui.go`, `countries.go`, `imports.go` без SQL |
| R08 | да | `TestAssignCommandAndButtonAreOneOperation`, `TestAssignErrorsDistinct` |
| R09 | да | `TestFrozenRoundDoesNotConfirmSaved`, `TestDeliveryIntentRecordsOutcome`, `TestSection00` |
| R10 | да | `TestSecretsNeverEnterPublicTools`, `TestPrivateFirstWordDoesNotEnterLogs`, smoke-маркеры, `TestSection00` |
| R11 | да | `pending/sending/sent/unknown/rejected`, повтор без слепой отправки, `message is not modified` |
| R12 | да | `TestScheduleSixteen` (26 слотов, MX 12:00/20:00), `TestNPCSlotIdempotent`, `TestAssignCancelsPreparedSlots` |
| R13 | да | smoke (потеря имитатора/рестарт), `handler`-тесты 401/429, readiness БД/NATS, SIGTERM |
| R14 | да | `make verify` и `make docker-verify` фактически прошли |
| R15 | да | CI: пара по SHA публикуется только после verify; `latest` — после smoke; сбой одного target не продвигает пару |
| R16 | да | README, `docs/{admin,operations,development,architecture,acceptance,bus,geography}.md`, архив |

## Что осталось (известные ограничения)

1. **SQL в `internal/game`.** Весь SQL Telegram-обработчиков и новые модули
   (`countries`, `imports`, `delivery`) вынесены в `internal/postgres`. В
   `battles.go`, `chronicle.go`, `jobs.go`, `knowledge.go`, `npc.go`,
   `prepare.go`, `transport.go`, `stats.go`, `maintenance.go` запросы пока
   остаются в пакете `game`. Это следующий вертикальный срез PR-07/PR-08;
   архитектурный тест уже запрещает регресс в обработчиках.
2. **Пакеты `game/*`.** Модули разделены файлами, а не каталогами
   `game/{administration,countries,…}`. Операции стран, импорт и доставка
   имеют самостоятельные реализации и тесты.
3. **Движок.** `engine` не разделён на подпакеты; дедлайны стадий остаются
   изменяемой картой пакета `runtime` (PR-08).
4. **Доставка AI-ответов** использует существующую таблицу `delivery` с
   `public_text IS NULL`; общий `delivery_intent` покрывает ответы
   обработчиков Telegram.
5. **Исторический каталог.** `world_checks_test.go` сохранён, но требует
   `data/geography-macau.json`; запускается `go test -tags geocontract`.
6. **Релизная репетиция** на реальных GHCR digest не выполнялась: CI-пайплайн
   описан и локально проверен на паре локальных образов через `make smoke`.
