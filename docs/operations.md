# Эксплуатация и восстановление

## Запуск
`docker compose up -d --build`. Четыре сервиса: game, engine, postgres, nats. Данные — в отдельных томах `postgres-data` и `jetstream-data`. Game применяет миграции Goose под advisory lock до polling.

## Перезапуск
Сервисы перезапускаются независимо. Game при старте заново выдаёт Scope через проверенный Begin, Engine дожидается consumers с backoff. Повторная инициализация потоков и consumers безопасна.

## Резервная копия
PostgreSQL содержит приватные данные. Копия требует тех же прав, что рабочая БД. Восстановление проверяйте на отдельной копии с выключенной отправкой Telegram (`TEST_MODE=true`, фиктивный `TELEGRAM_BASE_URL`).

## Диагностика
Логи содержат только непрозрачные ID, стадии, коды и счётчики. Тел сообщений, секретов, черновиков и аргументов инструментов там нет.

## Метрики

`GET http://127.0.0.1:8000/metrics` внутри каждого контейнера; `make metrics` выводит оба набора. Префикс всех метрик — `rp_admin_`.

Game: состояние проекта
- `rp_admin_build_info{role,version}`, `rp_admin_db_up`;
- `rp_admin_projection_head`, `_ready`, `_lag`, `rp_admin_snapshot_age_seconds`;
- `rp_admin_jobs{kind,status}`, `rp_admin_job_oldest_age_seconds`, `rp_admin_jobs_terminal_total{kind,status,code}`, `rp_admin_jobs_enqueued_total{kind}`;
- `rp_admin_npc_slots{status}`, `rp_admin_battles{status}`, `rp_admin_deliveries{status}`;
- `rp_admin_public_revisions{origin}`, `rp_admin_voided_revisions`;
- `rp_admin_outbox_pending`, `rp_admin_outbox_oldest_age_seconds`, `rp_admin_outbox_publish_failures_total{kind}`;
- `rp_admin_corrections_stored`, `rp_admin_corrections_applied_total`;
- `rp_admin_active_secrets`, `rp_admin_disabled_secrets`, `rp_admin_secrets_total{event}`;
- `rp_admin_pending_questions`, `rp_admin_oldest_question_age_seconds`, `rp_admin_questions_total{event}`, `rp_admin_question_latency_seconds`;
- `rp_admin_thread_buffer_rows`, `rp_admin_unknown_deliveries`, `rp_admin_accepted_results`, `rp_admin_active_attempts`;
- `rp_admin_config_revision`, `rp_admin_access_revision`;
- `rp_admin_telegram_updates_total{result}`, `rp_admin_messages_total{origin,event}`;
- `rp_admin_deliveries_total{mode,result}`, `rp_admin_npc_posts_total{result}`, `rp_admin_battle_rounds_total{event}`;
- `rp_admin_import_messages_total{result}`, `rp_admin_extract_partial_total`, `rp_admin_nats_events_total{event}`.

Engine: модель и worker
- `rp_admin_llm_model_info{model,endpoint}`;
- `rp_admin_llm_calls_total{stage,result}`, `rp_admin_llm_failures_total{stage,code}`;
- `rp_admin_llm_duration_seconds{stage}`, `rp_admin_llm_context_bytes{stage}`;
- `rp_admin_llm_tokens_total{stage,kind}`;
- `rp_admin_llm_inflight{stage}`, `rp_admin_llm_stage_deadline_seconds{stage}`;
- `rp_admin_llm_repairs_total{stage,result}`, `rp_admin_llm_review_issues_total{task,code}`;
- `rp_admin_llm_tool_calls_total{stage,tool,result}`;
- `rp_admin_llm_cost_usd_total{stage,kind}`, `rp_admin_llm_cost_usd_overall_total`, `rp_admin_llm_cost_source_total{source}`;
- `rp_admin_errors_total{component,code}`;
- `rp_admin_worker_ack_total{kind,result}`.

Стоимость: `rp_admin_llm_cost_usd_total{stage,kind}` — по стадии и типу события (extract/npc/battle/answer/review), `rp_admin_llm_cost_usd_overall_total` — сумма. Источник: `provider`, если endpoint вернул `usage.cost`; иначе `tariff`, если заданы `LLM_COST_INPUT_PER_1M` и/или `LLM_COST_OUTPUT_PER_1M` (USD за 1M токенов). `rp_admin_llm_cost_source_total{source}` показывает, откуда взята цена.

Ошибки: `rp_admin_errors_total{component,code}`, где component ∈ game|engine|telegram|nats|db|llm|delivery|job|protocol, code ∈ internal|unavailable|timeout|rejected|forbidden|invalid|stale|provider|publish|scrape|rate_limit|unknown_delivery|migrate|invalid_job|gateway. Неизвестные значения сводятся к `other`/`internal`, кардинальность ограничена.

Метки не содержат текстов, имён, секретов, аргументов инструментов и токенов доступа.

## Логирование

Логи — структурный JSON в stderr с полями `time`, `level`, `msg`, `role`, `version` и техническими атрибутами (`event`, `job`, `update`, `kind`, `code`, `cycle`). Уровень задаётся `LOG_LEVEL` (debug|info|warn|error).

Правила:
- не логируются тела сообщений, тексты секретов, черновики, аргументы инструментов, токены и DSN;
- ошибки Telegram и БД сводятся к безопасным кодам; `rp_admin_errors_total` считает их по компонентам;
- идентификаторы (`update_id`, `job_id`, `event_id`, коды стран, номера циклов) допустимы;
- healthcheck и `/metrics` не засоряют лог (health отдаёт только статус, scrape не логируется).

Пример:

```json
{"time":"2026-12-26T19:00:00Z","level":"WARN","msg":"publish_deferred","role":"game","version":"dev","event":"..."}
```

Проверки:
- `docker compose ps` — health всех четырёх.
- `/ping` внутри контейнера.
- SQL: `select kind,status,error_code,count(*) from job group by 1,2,3;`
- NATS: `nats consumer info AI_JOBS_V1 extract` (если установлен CLI).

Частые коды: `forbidden`, `stale_version`, `projection_pending`, `unavailable`, `invalid_input`, `delivery_unknown`. Публичная ошибка не раскрывает закрытую причину.
