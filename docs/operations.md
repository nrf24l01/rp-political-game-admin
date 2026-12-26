# Эксплуатация и восстановление

## Запуск
`docker compose up -d --build`. Четыре сервиса: game, engine, postgres, nats. Данные — в отдельных томах `postgres-data` и `jetstream-data`. Game применяет миграции Goose под advisory lock до polling.

## Перезапуск
Сервисы перезапускаются независимо. Game при старте заново выдаёт Scope через проверенный Begin, Engine дожидается consumers с backoff. Повторная инициализация потоков и consumers безопасна.

## Резервная копия
PostgreSQL содержит приватные данные. Копия требует тех же прав, что рабочая БД. Восстановление проверяйте на отдельной копии с выключенной отправкой Telegram (`TEST_MODE=true`, фиктивный `TELEGRAM_BASE_URL`).

## Диагностика
Логи содержат только непрозрачные ID, стадии, коды и счётчики. Тел сообщений, секретов, черновиков и аргументов инструментов там нет.

Проверки:
- `docker compose ps` — health всех четырёх.
- `/ping` внутри контейнера.
- SQL: `select kind,status,error_code,count(*) from job group by 1,2,3;`
- NATS: `nats consumer info AI_JOBS_V1 extract` (если установлен CLI).

Частые коды: `forbidden`, `stale_version`, `projection_pending`, `unavailable`, `invalid_input`, `delivery_unknown`. Публичная ошибка не раскрывает закрытую причину.
