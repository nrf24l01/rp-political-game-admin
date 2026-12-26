# План выполнения рефакторинга (PR-00 … PR-09)

Рабочий документ. Итоговый статус — в `docs/refactoring-status.md`.

## Этапы

| Этап | Содержание | Проверка |
|---|---|---|
| PR-00 | Инвентаризация, фиксация исходных дефектов, сохранение спецификационных проверок | `docs/audit.md`, `go test ./...` |
| PR-01 | Срочные исправления A01–A09, A13 без перестройки каталогов | unit + integration |
| PR-02 | Совместимая миграция `002_reconcile_legacy.sql`, `make upgrade` | `tests/upgrade` |
| PR-03 | Один `compose.yaml`, `deploy/`, `internal/postgres`, `internal/telegram`, `tests/` | `docker compose config`, smoke |
| PR-04 | Типизированный `internal/config`, секреты, health/readiness, graceful shutdown | unit + smoke |
| PR-05 | Операция `countries.AssignPlayer` — общая для команд и кнопок | contract-тест |
| PR-06 | `internal/telegram/{client,views,handlers}`, намерения доставки | unit + e2e |
| PR-07 | Перенос игровых модулей, единая реализация секретов и заметок | integration |
| PR-08 | Задания, транспорт, движок; запрет импорта хранилища движком | `go list` тест |
| PR-09 | CI: кандидаты → smoke → закрепление digest; документация | CI |

## Инженерные решения

1. `internal/postgres` — единственное место SQL. Пакет `postgres` содержит пул,
   миграции, sqlc-запросы и типизированные операции (`Repo`). `game` вызывает
   операции репозитория и не пишет SQL.
2. `internal/telegram/client` — Bot API; `internal/telegram/views` — шаблоны;
   `internal/telegram/handlers` — разбор команд и маршрутизация. Ни один из них
   не обращается к PostgreSQL.
3. `internal/game` — операции, права, атомарность, состояние мастеров. Единая
   функция операции используется и командой, и кнопкой.
4. Конфигурация читается один раз в `internal/config`, роль получает своё
   подмножество. Секретные значения — тип с маскированием.
5. Доставка Telegram: намерение пишется в транзакции, отправка — вне её,
   неоднозначный исход — `unknown`, без слепого повтора.
6. Миграции только вперёд. `001_core.sql` фиксируется как опубликованный.
