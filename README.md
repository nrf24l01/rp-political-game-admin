# «1936» — Telegram-бот политической игры

Одна установка обслуживает одну партию. Ведущий управляет игрой из Telegram:
дата, игроки, NPC, расписание, бои, секреты, импорт. Игроки публикуют события и
задают вопросы. Модель предлагает разбор, но состояние меняет только `game`
после проверки.

Два процесса в одном репозитории:

- **game** — Telegram, PostgreSQL и все изменения состояния;
- **engine** — ограниченные задания модели через NATS JetStream.

## Требования

- Docker Engine 24+ с Compose v2;
- 2 ГБ RAM и 2 ГБ диска;
- наружу нужен только исходящий HTTPS (Telegram и провайдер модели).

Go, Make, `.env`, `export`, protoc и учётная запись GHCR **не нужны**.

## Запуск с нуля

```bash
git clone https://github.com/nrf24l01/rp-political-game-admin.git
cd rp-political-game-admin
cp config.yml.example config.yml
chmod 600 config.yml
vim config.yml
docker compose up -d
```

Заполните три поля: `telegram.admin_user_id`, `telegram.bot_token`,
`llm.api_key`. Остальное имеет рабочие значения по умолчанию. `config.yml`
исключён из Git и не попадает в образ или контекст сборки.

Проверьте готовность:

```bash
docker compose ps
docker compose up -d --wait --wait-timeout 180
```

Четыре сервиса должны быть `healthy`: `postgres`, `nats`, `game`, `engine`.
Порты наружу не публикуются; пробы доступны только внутри контейнеров:
`/live` (процесс жив), `/ready` (готов работать), `/ping` (алиас `/ready`),
`/metrics`.

## Первые шаги в Telegram

1. В нужной ветке форума напишите `/reg` — бот запомнит группу и тему событий.
2. В личке с ботом отправьте `/start` — откроется меню кнопок.
3. Порядок `/reg` и `/start` не важен: бот подскажет следующий шаг.
4. Публикации NPC включаются кнопкой «Расписание» или `/schedule_on`.

ID группы вводить не нужно. Регистрация хранится в базе, а не в конфигурации.

## Обновление

```bash
git pull --ff-only
docker compose pull
docker compose up -d --wait
```

После первого релиза пара образов закреплена в `compose.yaml` по digest и
обновляется одним release-PR после проверки и smoke; отдельного «сначала game,
потом engine» нет. До первого релиза используется `latest` как bootstrap. Перед обновлением с прежней
версии прочитайте [docs/operations.md](docs/operations.md): резервная копия
PostgreSQL и JetStream, перенос `data/import.json` в `data/local/import.json`,
совместимость схемы и порядок отката.

## Диагностика

| Симптом | Что проверить |
|---|---|
| `config_error: config.required` | заполнены ли три поля в `config.yml` |
| `config_error: config.syntax` | отступы YAML и один документ в файле |
| `credentials.migration_required` | существующая БД без управляемого пароля: см. operations.md |
| `game` не готов, `postgres` healthy | `docker compose logs game` — миграции и сценарий |
| `telegram.unauthorized` | токен отозван или принадлежит другому боту |
| `provider`/429 | ключ и лимиты провайдера модели; события при этом сохраняются |

Полный регламент — [docs/operations.md](docs/operations.md). Команды
ведущего — [docs/admin.md](docs/admin.md).

## Документация

- [docs/admin.md](docs/admin.md) — управление партией из Telegram.
- [docs/operations.md](docs/operations.md) — эксплуатация, обновление, бэкап.
- [docs/development.md](docs/development.md) — тесты и генераторы.
- [docs/architecture.md](docs/architecture.md) — границы модулей и решения.
- [docs/acceptance.md](docs/acceptance.md) — матрица приёмки.
- [docs/bus.md](docs/bus.md) — контракты NATS.
- [docs/geography.md](docs/geography.md) — исторический каталог.

## Ограничения

- Доставка Telegram не является транзакционной. Неоднозначный исход
  помечается `unknown`; слепого повтора нет, нужна сверка `/reconcile`.
- Черновик боя живёт только в памяти engine и личке ведущего.
- Без загруженного исторического каталога расчёт ограничен известными
  данными и сообщает пробел.
- Если `PGDATA` уже существует без управляемого пароля, первый старт
  останавливается с `credentials.migration_required`: см. operations.md.
