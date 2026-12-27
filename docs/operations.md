# Эксплуатация, обновление и восстановление

## Что где лежит

| Объект | Где | Кто читает |
|---|---|---|
| Настройки приложения | `config.yml` на хосте, `0600` | обе роли, каждая только своё подмножество |
| Пароль PostgreSQL | том `rp-political-game-admin_db-secret` | `postgres` (rw), `game` (ro) |
| Пароль NATS для game | том `..._nats-game-secret` | `nats` (rw), `game` (ro) |
| Пароль NATS для engine | том `..._nats-engine-secret` | `nats` (rw), `engine` (ro) |
| База | том `postgres-data` | `postgres` |
| JetStream | том `jetstream-data` | `nats` |
| Партия в Telegram | таблица `game` | `game` |

Имя Compose-проекта — каталог репозитория. **Не меняйте его**: другой project
name увидит пустые тома и покажет пустую партию. Тома и durable consumers
сохраняются при обновлениях.

`config.yml` не входит в Git, контекст сборки и образ. Внутри контейнера
entrypoint делает приватную копию в `tmpfs` (`/run/rp1936/config.yml`,
`0600`) и запускает процесс от пользователя `app`.

## Переменные окружения

Обязательных переменных нет. Необязательные overrides:

- `CONFIG_FILE` — путь к файлу на хосте (по умолчанию `./config.yml`);
- `GAME_IMAGE`, `ENGINE_IMAGE` — пара образов для отката;
- `POSTGRES_PASSWORD` — только при переносе уже существующей БД;
- `TELEGRAM_BOT_TOKEN`, `LLM_API_KEY` — приоритетнее значения в YAML.

Пароли инфраструктуры генерируются при первом старте. Не задавайте их
вручную для новой установки.

## Запуск и проверка

```bash
docker compose up -d
docker compose up -d --wait --wait-timeout 180
docker compose ps
```

| Проба | Смысл |
|---|---|
| `/live` | процесс жив, HTTP отвечает |
| `/ready` | PostgreSQL, NATS, consumers и Telegram готовы |
| `/ping` | алиас `/ready` для совместимости |
| `/metrics` | Prometheus, доступен и в degraded-состоянии |

Неизвестный путь — 404, неготовность — 503 с безопасной причиной.
Обычный Compose не перезапускает контейнер из-за `unhealthy`: восстановимые
подключения восстанавливаются приложением, фатальная ошибка даёт ненулевой
exit code.

## Первый старт на существующей БД

Прежние версии использовали общеизвестный пароль `local-only-db`. Если
`PGDATA` уже существует, а файла секрета ещё нет, `postgres` останавливается:

```text
credentials.migration_required: existing database ... has no .../password
```

Один раз передайте текущий пароль; он будет сохранён и дальше не требуется:

```bash
POSTGRES_PASSWORD=local-only-db docker compose up -d
docker compose ps
```

После этого смените пароль плановой ротацией (см. ниже). Новый пароль поверх
живой БД никогда не генерируется автоматически.

## Резервная копия

Копия должна быть согласованной: не копируйте активный каталог БД как файлы.

1. Остановите приём новых действий: `docker compose stop game engine`.
2. Снимите дамп:

   ```bash
   docker compose exec -T postgres pg_dump -U game -d game -Fc > game-$(date +%F).dump
   ```

3. Скопируйте JetStream: `docker compose stop nats`, затем
   `docker run --rm -v rp-political-game-admin_jetstream-data:/data:ro -v "$PWD:/out" alpine tar czf /out/jetstream-$(date +%F).tgz -C /data .`
4. Скопируйте `config.yml` и три секретных тома либо их значения.
5. Зафиксируйте версии обоих образов (`docker compose images`) и версию схемы
   (`select max(version_id) from goose_db_version`).
6. Запустите: `docker compose start nats`, затем `docker compose up -d`.

## Обновление

Перед первым `git pull` с версии до рефакторинга сохраните пользовательский
импорт, если он есть: отслеживаемый образец `data/import.json` переехал в
`tests/testdata/`. Скопируйте рабочий файл в `data/local/import.json` — игра
читает его первым и больше не перезаписывает:

```bash
mkdir -p data/local
[ -f data/import.json ] && cp -p data/import.json data/local/import.json
```

```bash
git pull --ff-only
docker compose pull
docker compose up -d --wait
```

При push в `main` (кроме изменений только документации) или ручном запуске
на `main` GitHub Actions выполняет `make build`, `make verify`, собирает оба
образа и проверяет их вместе через smoke. Затем публикует их в GHCR с тегами
полного SHA и `latest`. Достаточно `contents: read` и `packages: write`
для задания публикации. На входящих PR выполняется только проверка.
Два тега `latest` обновляются последовательно. Обновляйте сервер после
успешного завершения workflow или задайте обоим образам один SHA.

`game` применяет миграции Goose под advisory lock до polling. Схема только
вперёд: `001_core.sql` не редактируется, различия закрывает
`002_reconcile_legacy.sql`. Несовместимый тип колонки останавливает
обновление с `incompatible_schema`; polling и публикация не начинаются.

Проверьте после обновления:

```bash
docker compose ps
docker compose exec -T postgres psql -U game -d game -c \
  'select version_id,is_applied from goose_db_version order by version_id;'
```

## Восстановление и откат

Репетируйте на отдельном каталоге и project name с изолированной сетью и
фальшивыми провайдерами (см. `make smoke`).

1. Создайте новый project name и пустые тома.
2. Восстановите дамп: `pg_restore -U game -d game --clean --if-exists`.
3. Распакуйте JetStream в новый том до запуска `nats`.
4. Запустите пару образов той же версии, что и снимок.
5. Проверьте историю, владельцев стран, настройки NPC, открытый бой,
   `pending` задания и отсутствие повторной публикации.

Откат приложений — предыдущая совместимая пара образов:

```bash
GAME_IMAGE=ghcr.io/nrf24l01/rp-political-game-admin/game:<sha> \
ENGINE_IMAGE=ghcr.io/nrf24l01/rp-political-game-admin/engine:<sha> \
docker compose up -d --wait
```

При несовместимой схеме откат требует согласованной копии данных и прежней
версии; изменения после снимка будут потеряны. Удаление томов — не инструкция
обновления.

## Ротация паролей

1. Сгенерируйте новый пароль и примените его в PostgreSQL:
   `ALTER ROLE game PASSWORD '...'`.
2. Запишите его в секретный том (`/run/secrets/db/password` внутри `postgres`).
3. Перезапустите `game`: `docker compose up -d --force-recreate game`.
4. Аналогично для NATS: обновите файл в томе и перезапустите `nats`, `game`,
   `engine`.

Обе роли читают только свои файлы; engine не имеет доступа к паролю БД.

## Диагностика

Логи — структурный JSON в stderr: `role`, `version`, `component`,
`operation`, стабильный `code`, `retryable` и корреляционные ID. Тела
сообщений, секретов, тактик, промптов, DSN и токенов там отсутствуют.

| Код | Значение |
|---|---|
| `config.required` / `config.invalid` / `config.syntax` | исправьте `config.yml` (exit 2 у `check-config`) |
| `config.unreadable` | файл недоступен процессу |
| `credentials.migration_required` | существующая БД без управляемого секрета |
| `incompatible_schema` | миграция остановлена, данные не тронуты |
| `telegram.unauthorized` | токен отозван или не совпадает с BotID |
| `telegram.unknown` | исход отправки неизвестен, слепого повтора нет |
| `nats.unavailable` | брокер недоступен; readiness 503 |
| `database.unavailable` | PostgreSQL недоступен; readiness 503 |
| `provider.invalid_config` | ключ или модель отклонены провайдером |

Проверка конфигурации без сети и побочных эффектов:

```bash
docker compose run --rm --no-deps game check-config
docker compose run --rm --no-deps engine check-config
```

Exit 0 — корректно, 2 — ошибка пользовательских настроек. Секреты не
печатаются.

Дополнительно: `docker compose ps`, `/ready` внутри контейнера,
`select kind,status,error_code,count(*) from job group by 1,2,3;`.

## Метрики и логи

`GET http://127.0.0.1:8000/metrics` внутри каждого контейнера; `make metrics`
выводит оба набора. Префикс всех метрик — `rp_admin_`. Метки не содержат
текстов, имён, секретов, аргументов инструментов и токенов.

Game: `rp_admin_build_info{role,version}`, `rp_admin_db_up`,
`rp_admin_projection_head/_ready/_lag`, `rp_admin_snapshot_age_seconds`,
`rp_admin_jobs{kind,status}`, `rp_admin_job_oldest_age_seconds`,
`rp_admin_jobs_terminal_total{kind,status,code}`,
`rp_admin_jobs_enqueued_total{kind}`, `rp_admin_npc_slots{status}`,
`rp_admin_battles{status}`, `rp_admin_deliveries{status}`,
`rp_admin_public_revisions{origin}`, `rp_admin_outbox_pending`,
`rp_admin_outbox_oldest_age_seconds`, `rp_admin_telegram_updates_total{result}`,
`rp_admin_telegram_intents_total{result}`,
`rp_admin_messages_total{origin,event}`, `rp_admin_deliveries_total{mode,result}`,
`rp_admin_questions_total{event}`, `rp_admin_question_latency_seconds`,
`rp_admin_errors_total{component,code}`.

Engine: `rp_admin_llm_model_info{model,endpoint}`,
`rp_admin_llm_calls_total{stage,result}`, `rp_admin_llm_duration_seconds{stage}`,
`rp_admin_llm_tokens_total{stage,kind}`, `rp_admin_llm_stage_deadline_seconds{stage}`,
`rp_admin_llm_cost_usd_total{stage,kind}`, `rp_admin_llm_cost_usd_overall_total`,
`rp_admin_worker_ack_total{kind,result}`, `rp_admin_errors_total{component,code}`.

Аудит-события: `tg_update`, `pub_revision`, `thread_buffer`, `job_state`,
`outbox_publish`, `extraction_applied`, `projection_rebuild`, `battle_event`,
`battle_input`, `restricted_note`, `delivery`, `npc_slot`, `llm_stage`,
`llm_cost`, `llm_tool`, `command`. По этим ID любую запись можно найти в БД;
тела секретов, заметок, тактик и черновиков в логи не попадают.
