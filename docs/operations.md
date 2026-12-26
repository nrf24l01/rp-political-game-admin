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

`GET http://127.0.0.1:8000/metrics` внутри каждого контейнера; `make metrics` выводит оба набора.

Game:
- `world1936_projection_head`, `_ready`, `_lag`;
- `world1936_jobs{kind,status}`, `world1936_job_oldest_age_seconds`;
- `world1936_npc_slots{status}`;
- `world1936_outbox_pending`, `world1936_corrections_total`, `world1936_active_secrets`;
- `world1936_pending_questions`, `world1936_thread_buffer_rows`;
- `world1936_unknown_deliveries`, `world1936_accepted_results`;
- `world1936_telegram_updates_total{result}`, `world1936_messages_total{origin,event}`;
- `world1936_jobs_enqueued_total{kind}`, `world1936_deliveries_total{mode,result}`, `world1936_npc_posts_total{result}`.

Engine:
- `world1936_llm_calls_total{stage,result}`, `world1936_llm_duration_seconds{stage}`;
- `world1936_llm_tokens_total{stage,kind}`, `world1936_llm_inflight{stage}`, `world1936_llm_stage_deadline_seconds{stage}`;
- `world1936_llm_repairs_total{stage,result}`, `world1936_llm_tool_calls_total{stage,tool,result}`;
- `world1936_llm_model_info{model,endpoint}`.

Метки не содержат текстов, имён, секретов, аргументов инструментов и токенов. Стоимость в токенах есть; денежная стоимость зависит от тарифа провайдера и здесь не считается.

Проверки:
- `docker compose ps` — health всех четырёх.
- `/ping` внутри контейнера.
- SQL: `select kind,status,error_code,count(*) from job group by 1,2,3;`
- NATS: `nats consumer info AI_JOBS_V1 extract` (если установлен CLI).

Частые коды: `forbidden`, `stale_version`, `projection_pending`, `unavailable`, `invalid_input`, `delivery_unknown`. Публичная ошибка не раскрывает закрытую причину.
