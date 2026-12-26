# Шина: контракты и восстановление

## Потоки
- `AI_JOBS_V1` (WorkQueue, файловое хранилище): `ai.v1.jobs.extract|npc|battle|answer`.
- `AI_RESULTS_V1`: только `ai.v1.results.extract|npc`. Личные результаты боя и ответа идут Core Request/Reply.

Durable consumers: `extract`, `npc`, `battle`, `answer`, `result_extract`, `result_npc`. AckWait 90 с, InProgress 20 с, MaxAckPending 8, MaxDeliver -1. Повторы ограничивает Game: провайдер — до 5 неудач, затем `failed`; формат — Term; ожидание проекции — NakWithDelay.

## Маршруты Core
`game.v1.run.begin|status|fail`, `game.v1.world.state`, `game.v1.events.search|get`, `game.v1.country.strategy`, `game.v1.battles.history`, `game.v1.geography.get`, `game.v1.knowledge.get` (только закрытый выбор NPC), `game.v1.battle.deliver`, `game.v1.answer.deliver`.

Каждый запрос и ответ — Protobuf. Неизвестный subject, неверная ветка oneof, пустой ID, нулевой Kind/Code, неизвестное поле и просроченный Scope отклоняются.

## Outbox
Событие и job пишутся в одной транзакции. Издатель публикует с `Nats-Msg-Id = event_id`, ждёт PublishAck, затем ставит `published_at`. Сбой между ACK и отметкой даёт повтор с тем же ID. Транзакция не удерживается во время сети.

## Попытки
`Begin` передаёт job, attempt, stream и sequence. Game хранит только активного владельца; более старая пара (sequence, delivery) не вытесняет новую. Принятый результат идемпотентен по `result_id`; второй результат того же job фиксируется как superseded. Медленный живой обработчик продлевает ACK через InProgress.

## Сверка
Периодическая очистка: просроченный буфер, вопросы, задания; `sending` старше 5 минут → `unknown`; prepared NPC публикуется только после повторной проверки head/access/config и владельца страны.
