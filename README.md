# «1936» — Telegram-бот политической игры

Два Go-сервиса: **game** (Telegram, PostgreSQL, вся запись состояния) и **engine** (модель через Eino, чтение только через Core NATS). Задания и публичные результаты идут через два файловых потока JetStream. Интерфейс — только Telegram.

## Быстрый старт

```bash
git clone https://github.com/nrf24l01/rp-political-game-admin.git
cd rp-political-game-admin
cp config.yml.example config.yml
vim config.yml
docker compose up -d
```

`config.yml` добавлен в `.gitignore` и в образ не вшивается — она монтируется в контейнеры. Токены и ключи остаются только у вас на сервере. `config.yml.example` — шаблон для копирования.

В `config.yml` заполните:

- `telegram.admin_user_id` — ваш числовой Telegram ID;
- `telegram.bot_token` — токен BotFather;
- `llm.base_url`, `llm.model`, `llm.api_key` — провайдер и ключ модели;
- при необходимости `game.timezone`, `schedule.*`, `npc.countries`, `logging.level`.

Не коммитьте `config.yml` после вписывания токенов: он уже в `.gitignore`. `game_chat_id` не нужен: после старта ведущий в ветке «События» пишет `/reg`, бот запоминает группу и ветку. Затем `/start` в личке открывает меню с кнопками.

Никаких `.env` и `export` не требуется. PostgreSQL/NATS поднимаются с локальными внутренними дефолтами и не публикуют порты; для смены их паролей можно отредактировать `compose.yaml` или экспортировать переменные окружения.

Обычный `compose.yaml` скачивает готовые образы из GHCR (`ghcr.io/nrf24l01/rp-political-game-admin/game:latest` и `engine:latest`) — сборка не нужна. Для разработки из исходников используйте `docker compose -f compose.dev.yaml up -d --build`. Для локального теста без реального Telegram/LLM: `TEST_MODE=true docker compose -f compose.dev.yaml up -d --build` (используется тестовый контур без внешней сети). Для отката/фиксации версии задайте `GAME_IMAGE`/`ENGINE_IMAGE` с тегом коммита.

Порты наружу не публикуются. Healthcheck: внутри контейнеров `GET http://127.0.0.1:8000/ping`.

## CI и GHCR

GitHub Actions (`.github/workflows/ci.yml`) запускается на push в `main`, на pull request и вручную (`workflow_dispatch`). Джоб `test` выполняет `make build` и `make verify` (формат, vet, race, интеграция, e2e). После успешных тестов джоб `images` собирает и публикует два образа:

- `ghcr.io/nrf24l01/rp-political-game-admin/game:latest` и `:<short-sha>`
- `ghcr.io/nrf24l01/rp-political-game-admin/engine:latest` и `:<short-sha>`

Для запуска без локальной сборки используйте `compose.prod.yaml` (образы из GHCR, можно переопределить `GAME_IMAGE`/`ENGINE_IMAGE`).

## Telegram

Основной интерфейс — inline-кнопки в личке с ботом: «Состояние», «Бои» (рассчитать/повторить/раунд/закрыть/уточнение), «Секреты» (пошаговый мастер: страны → срок → текст), «Расписание», «Игроки» (пауза/возобновить/передать), «Импорт», «Дата». Игрок может просто написать вопрос в личку без `/ask` или нажать «Задать вопрос». Команды ниже остаются для опытных и групповых веток.

Боту нужен доступ к сообщениям группы (privacy mode выключен). Роли проверяются по числовому user ID: `ADMIN_USER_ID`. Имена и текст сообщений полномочий не дают. Ветка «События» хранится как пара `chat_id + message_thread_id`, поэтому переименование безопасно.

Основные команды: `/status`, `/ask`, `/battle GB DE`, `/a`, `/b`, `/check`, `/resolve`, `/round`, `/close`, `/note B17`, `/secret DE GB до=1936-09-01`, `/reconcile`, `/void 101`, `/import_preview`, `/import_commit`, `/schedule_on`.

Все пользовательские тексты шаблонов лежат в `templates/telegram/*.tmpl`; промпты модели — в `internal/engine/bundle/prompts/`.

## Проверка

```
make generate      # protoc + sqlc, путь example.org заменён на модуль
make build         # статические бинарники в bin/
make test          # быстрые unit-тесты
make integration   # настоящие PostgreSQL и JetStream, изолированные схемы
make e2e           # сквозной сценарий раздела 00 с имитаторами Telegram/LLM
make live          # реальные стадии и сценарий по config.yml (нужен LLM_API_KEY в окружении)
make verify        # генерация без расхождений, gofmt, vet, race, интеграция, e2e
make docker-verify # то же в контейнере, если локального Go нет
```

Метрики: внутри контейнеров есть `/metrics` (Prometheus text, префикс `rp_admin_`), включая стоимость модели по стадиям/типам событий и сумму (`rp_admin_llm_cost_usd_total`, `rp_admin_llm_cost_usd_overall_total`) и ошибки по компонентам (`rp_admin_errors_total`). `make metrics` печатает оба набора. Логи — структурный JSON. Порты наружу по умолчанию не публикуются.

`make integration`/`e2e`/`live` поднимают временный PostgreSQL через `docker compose` (`compose.test.yaml`). `make docker-verify` использует `compose.verify.yaml`. Потеря данных допустима только в этих изолированных схемах и временных томах JetStream.

## Учебный сценарий

`data/scenario.json` — вымышленные данные, не историческая карта. В нём 13 NPC-стран и три игрока (GB, DE, JP), участок R7, город G, мост M, unit42, проект портов и соглашение AG8. Реальный регион можно загрузить отдельным проверенным каталогом (`geography` в сценарии, см. `docs/geography.md`); недостающая карта не подменяется современными данными.

## Ограничения

- Публикации NPC выходят автоматически только после `/schedule_on`.
- Боевой черновик живёт только в памяти Engine и личке ведущего. В БД, JetStream и контекст следующих запросов он не попадает.
- Доставка Telegram не имеет транзакции с PostgreSQL: при неизвестном исходе автоматический повтор запрещён, нужна сверка `/reconcile` или новая команда.
- Если историческая карта места не загружена, расчёт ограничивается известными данными и сообщает пробел.
