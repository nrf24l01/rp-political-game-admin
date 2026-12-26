# Разработка

## Требования

- Go 1.27 (`go version`);
- Docker с Compose (для integration/e2e/upgrade/smoke);
- `protoc` и `sqlc` устанавливаются `make generate` в `.tools/`, если их нет.

Секреты и `config.yml` для тестов не нужны.

## Быстрый цикл

```bash
make build      # два бинарника в bin/
make test       # быстрые unit-тесты, без сети и БД
make lint       # gofmt + go vet
make verify     # генерация, lint, race, integration, e2e, upgrade
```

| Команда | Что делает | Нужны ключи |
|---|---|---|
| `make help` | краткая справка | нет |
| `make generate` | protobuf и sqlc | нет |
| `make check-generated` | падает при расхождении генерации | нет |
| `make integration` | PostgreSQL + JetStream, изолированные схемы | нет |
| `make e2e` | раздел 00 с имитаторами Telegram и модели | нет |
| `make upgrade` | матрица старых схем и повторный старт | нет |
| `make docker-verify` | то же в контейнере без локального Go | нет |
| `make smoke` | один Compose, чистый старт и рестарт | нет |
| `make live` | ручной прогон реальной модели | `LLM_API_KEY` |

`tests/run.sh` создаёт временный PostgreSQL через `docker run` на
`127.0.0.1` с динамическим портом и удаляет только свой контейнер. Образ
берётся из `services.postgres.image` в `compose.yaml`.

## Локальный стенд

```bash
make images
cp config.yml.example config.dev.yml
vim config.dev.yml        # ОТДЕЛЬНЫЙ тестовый бот, не бот рабочей партии
make dev
make dev-stop
```

`make dev` использует project `rp1936-dev`, локальные теги и
`--pull never --no-build`. Не запускайте второе polling-подключение к боту
рабочей партии.

## Генерация

```bash
make generate
```

- protobuf: `contracts/v1/messages.proto` → `contracts/v1/messages.pb.go`;
- SQL: `internal/postgres/queries/*.sql` + `internal/postgres/migrations` →
  `internal/postgres/db` (`sqlc generate -f internal/postgres/sqlc.yaml`).

Версии инструментов закреплены в `Makefile`. CI запускает те же цели, что и
разработчик.

## Структура

```text
cmd/{game,engine}          точки сборки зависимостей
internal/config            типизированная конфигурация и секреты
internal/app               жизненный цикл, пробы, остановка
internal/domain            чистые правила и схемы
internal/game              операции, права, транзакции, состояние мастеров
internal/telegram/client   Bot API (единственный адаптер)
internal/telegram/handlers разбор команд
internal/telegram/views    шаблоны и кнопки
internal/postgres          пул, миграции, SQL и типизированные операции
internal/bus               протокол NATS
internal/engine            worker, workflow, runtime, provider, bundle
internal/audit, metrics    наблюдаемость
internal/testkit           схемы БД и встроенный NATS для тестов
tests/{e2e,live,upgrade,smoke,testdata}
```

Проверка направлений зависимостей — `internal/architecture`: domain не
импортирует pgx/NATS/Eino/Telegram, engine не импортирует хранилище и
Telegram, пакеты `internal/telegram/*` не импортируют хранилище, а
`router.go`/`ui.go` не содержат SQL.

## Добавление миграции

1. Новый файл `internal/postgres/migrations/NNN_name.sql` с `-- +goose Up`.
2. Никогда не редактируйте уже выпущенные миграции.
3. Проверка: `make upgrade` (пустая схема, старая схема, несовместимый тип).
4. Для новой таблицы — операция и тест, которые её используют.

## Спецификационные проверки исторического каталога

`internal/domain/world_checks_test.go` описывает более строгий контракт
исторического атласа и требует `data/geography-macau.json`, которого нет в
поставке. Файл сохранён под тегом:

```bash
go test -tags geocontract ./internal/domain
```

Это отдельная задача исторического каталога; основной набор зелёный не
означает её решения.
