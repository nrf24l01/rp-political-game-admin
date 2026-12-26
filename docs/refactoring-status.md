# Статус рефакторинга (PR-00 … PR-09)

Все этапы кода и проверок выполнены. Остаётся один внешний шаг: первая публикация пары в GHCR и release-PR с digest (см. ограничения). Ниже — фактическое состояние и evidence.

## Этапы

| Этап | Статус | Что сделано |
|---|---|---|
| PR-00 | выполнен | инвентаризация `docs/audit.md`; `world_checks_test.go` восстановлен и запускается по умолчанию; имитаторы в `tests/smoke/mock` |
| PR-01 | выполнен | A01–A09, A13; доставка через намерения, `round_frozen`, единая операция стран, пакетный импорт, коды ошибок, версия через `-X` |
| PR-02 | выполнен | `002_reconcile_legacy.sql`, `003_delivery_intent.sql`, матрица `tests/upgrade` |
| PR-03 | выполнен | один `compose.yaml`, `deploy/`, `internal/postgres`, `internal/telegram`, `tests/`, Makefile |
| PR-04 | выполнен | типизированный `internal/config`, секретные тома, `/live` `/ready` `/ping` `/metrics`, shutdown, `getMe` |
| PR-05 | выполнен | `internal/game/countries` — одна реализация для команд и кнопок |
| PR-06 | выполнен | `internal/telegram/{client,handlers,views}`; намерения доставки; ответ на callback; маршрутизация без SQL |
| PR-07 | выполнен | модули `internal/game/{administration,battles,chronicle,countries,delivery,knowledge,schedule,secrets}`; SQL только в `internal/postgres` |
| PR-08 | выполнен | `internal/game/jobs`; `internal/engine/{worker,workflows,runtime}`; глобальные дедлайны удалены |
| PR-09 | выполнен | CI: verify → SHA-пара → smoke → release-PR с digest; документация и smoke обновлены |

## Критерии R01–R16

| ID | Статус | Подтверждение |
|---|---|---|
| R01 | да | один `compose.yaml`; локальные конфиги и импорт не отслеживаются |
| R02 | да | 4 сервиса, GHCR-образы, без `build`, портов, `privileged` |
| R03 | да | smoke стартует из `config.yml.example` без `.env` |
| R04 | да | smoke: реальный путь токена и заголовок LLM, `bad_path=0`, `bad_auth=0` |
| R05 | да | `internal/config/config_test.go` (все коды, маскирование) |
| R06 | да | `tests/upgrade`: отсутствующая колонка, сохранённый `false`, несовместимый тип, повтор |
| R07 | да | `internal/architecture`: границы всех пакетов, SQL только в `postgres`, ноль SQL в `game`/`telegram` |
| R08 | да | `TestAssignCommandAndButtonAreOneOperation`, `TestAssignErrorsDistinct` |
| R09 | да | `TestFrozenRoundDoesNotConfirmSaved`, `TestDeliveryIntentRecordsOutcome`, `TestSection00` |
| R10 | да | `TestPrivateFirstWordDoesNotEnterLogs`, `TestSecretsNeverEnterPublicTools`, smoke-маркеры |
| R11 | да | `pending → sending → sent/rejected/unknown`, повтор без слепой отправки |
| R12 | да | `internal/game/unit_test.go::TestScheduleSixteen`, `internal/game/battles_test.go::TestNPCSlotIdempotent`, `TestAssignCancelsPreparedSlots` |
| R13 | да | smoke: остановка провайдера → `/ready` 503 → восстановление 200; отказы БД/NATS/401/429 |
| R14 | да | `make verify`, `make docker-verify` |
| R15 | механизм | `deploy/pin-release.sh` + release-PR по digest; до первого релиза `compose.yaml` использует `latest` как bootstrap (нет прав `write:packages` в этой среде) |
| R16 | да | README и все документы в `docs/`; ссылки проверены |

## Фактические проверки

```text
make verify           EXIT=0 (generation, gofmt, vet, unit, race, integration, e2e, upgrade)
make docker-verify    EXIT=0
make smoke            конфиг-шаблон, LLM, персистентность, рестарт, readiness
go test ./internal/domain 36 тестов, включая исторический каталог
```

## Оставшиеся ограничения

1. **R15 требует первого релиза.** Механизм закрепления по digest реализован и
   проверен на реальном registry, но в текущей среде у токена нет
   `write:packages`, поэтому опубликовать пару этого коммита нельзя. После
   merge CI публикует SHA-пару, прогоняет smoke и открывает release-PR;
   только он заменяет `latest` на digest в `compose.yaml`. До этого default
   `latest` — bootstrap, а не «проверенная пара».
2. Корневой пакет `internal/game` остаётся входящим адаптером (меню и разбор
   update); операции и SQL вынесены, но файл `router.go`/`ui.go` крупный.
3. Исторический каталог содержит один учебный регион (`data/geography-macau.json`);
   расширение атласа — контентная задача, правила загрузки уже проверяются.
4. `make live` требует реального ключа провайдера и в CI не запускается (по ТЗ).
