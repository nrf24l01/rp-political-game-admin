# Матрица приёмки

Команды: `make test`, `make integration`, `make e2e`, `make verify`, `make docker-verify`.
Внешние ключи для перечисленных проверок не требуются: Telegram и LLM заменены HTTP-имитаторами. Реальная модель и реальная группа проверяются отдельно и в CI не запускаются.

| ID | Что проверяется | Тест / команда |
|---|---|---|
| 01 | Наследник должности и прошлый глава со ссылкой | `internal/domain/world_test.go::TestWorldSuccession01And27` |
| 02 | Прямое отсутствие охраны на R7, город не захвачен | `TestWorldDefense02AndBridge`, `TestSection00` |
| 03 | Отвод сил не равен пустой границе | `TestWorldWithdrawal03` |
| 04 | Черновик «взят город» не меняет мир | `TestSection00` (draft + проверка БД) |
| 05 | Без публикации нет изменений | `TestSection00` (R7 остаётся B) |
| 06 | Чужой игрок не получает секрет | `TestSecretsNeverEnterPublicTools` |
| 07 | Уникальная фраза секрета вне публичных путей | `TestSection00` (маркеры в JetStream), `TestSecretsNeverEnterPublicTools` |
| 08 | Отзыв/смена доступа во время расчёта | `TestRevocationInvalidatesAttempt08` |
| 09 | Предложение — не договор; пост 11:00 виден в 11:05 | `TestWorldSharedOffer09`, `TestScheduleSixteen` |
| 10 | NPC: причина смены курса, повтор, досрочное завершение | `internal/engine/workflows/workflows_test.go`, `internal/domain` (requires/cause) |
| 11 | Повтор update и импорта — одна версия/операция | `TestRevisions11`, `TestT05RebuildOrder` |
| 12 | Исправление старой численности и отсутствие отрицательного остатка | `TestWorldReplayLosses11And12`, `TestT05RebuildOrder` |
| 13 | 120 потерь при 100 человеках отклонены | `TestBattleRejectsExcessLosses13` |
| 14 | Изоляция тактик соседних веток | `internal/game/battles_test.go::TestBattleThreadIsolation` |
| 15 | Инструкция в тексте не даёт инструментов/получателя | `internal/bus/protocol_test.go::TestT09Oneof`, `internal/engine/runtime/run_test.go` |
| 16 | 26 слотов, Мексика 12:00/20:00, без Японии, идемпотентность | `TestScheduleSixteen`, `TestNPCSlotIdempotent` |
| 17 | Потеря ответа после NPC → unknown, сверка один раз | `TestUnknownDeliveryNoRetry07`, `docs/admin.md` |
| 18 | Сбой провайдера: оригиналы сохранены, автопосты не на устаревшей памяти | `TestFailureBudgetBelongsToGame`, `TestSection00` restart |
| 19 | Нет карты — нет выдуманных дорог | `TestReadMapUnknownPlace` |
| 20 | Передача страны игроку отменяет подготовленный пост | `TestNPCCancelOnPlayer20` |
| 21 | Буфер новой ветки до /check, соседний топик не участвует | `TestSection00` (вторая ветка), `TestBattleThreadIsolation` |
| 22 | Одно сообщение [A] и [B] | `TestSplitOneMessageBothSides` |
| 23 | Ответ на прошлый черновик не попадает в контекст | `TestSection00` (черновик отсутствует в БД и JetStream) |
| 24 | Личка закрыта — в группу ничего | `TestUnknownDeliveryNoRetry07`, `TestRevocationInvalidatesAttempt08` |
| 25 | /status и ответы бота не индексируются | `TestStatusNotIndexed` |
| 26 | Люди, техника, объекты, прорывы, контроль раздельно | `TestBattleDistinctSidesAndAssets26` |
| 27 | Бывший глава не действует на дату ответа | `TestWorldSuccession01And27` |
| 28 | Чистая установка только через Telegram, порты закрыты | `tests/smoke/run.sh` (`make smoke`) |

## Транспортные проверки

| ID | Тест |
|---|---|
| T01 | `TestT01T02Outbox`, `TestSection00` (перезапуск после публикации) |
| T02 | `TestT01T02Outbox` (повтор с тем же event_id/result_id) |
| T03 | `TestT03DeathRedeliveryAndLiveHeartbeat` |
| T04 | `TestT01T02Outbox` (дубль результата после commit), `TestT05RebuildOrder` |
| T05 | `TestT05RebuildOrder` (обратный порядок и правка A) |
| T06 | `TestT06LostDeliveryReply` |
| T07 | `TestUnknownDeliveryNoRetry07` |
| T08 | `TestSection00` (маркеры в перехваченном `ai.v1.>`) |
| T09 | `TestT09Oneof`, `TestSecretsNeverEnterPublicTools`, `TestRevocationInvalidatesAttempt08` |
| T10 | `TestNPCSlotIdempotent`, `tests/smoke/run.sh` (повторный старт с томами) |

## Дополнительные проверки рефакторинга

| ID | Что проверяется | Тест |
|---|---|---|
| R01 | Один `compose.yaml`, нет локальных конфигов в Git | `git ls-files`, `tests/smoke/run.sh` |
| R04 | Токен и ключ из YAML дошли до клиентов | `tests/smoke/run.sh` (mock path/auth) |
| R05 | Коды `config.*`, отсутствие секретов в сообщениях | `internal/config/config_test.go` |
| R06 | Старые схемы мигрируют повторяемо | `tests/upgrade/migrations_test.go` |
| R07 | Нет SQL в Telegram-обработчиках и импорта хранилища движком | `internal/architecture/architecture_test.go` |
| R08 | Команда и кнопка дают одинаковый результат | `internal/game/countries_test.go` |
| R09 | Повтор update/импорта; закрытый раунд не подтверждает запись | `internal/game/*_test.go`, `TestSection00` |
| R10 | Приватные маркеры не попадают в логи/JetStream | `TestSecretsNeverEnterPublicTools`, `TestSection00` |
| R11 | Переходы доставки, включая `unknown` | `internal/game/delivery_test.go` |
| R12 | 26 слотов и идемпотентность | `TestScheduleSixteen`, `TestNPCSlotIdempotent` |
| R13 | Потеря NATS/БД, 401 Telegram, 429 провайдера | `run.sh integration`, smoke |
| R14 | Чистая генерация, lint, race, integration, e2e, upgrade | `make verify` |
| R15 | Пара образов публикуется только после smoke | `.github/workflows/ci.yml` |
| R16 | Все пути документации существуют | `make verify`, README |

## Живая проверка на модели (внешний ключ)

`make live` с `LLM_API_KEY` в окружении и настройками `llm` в `config.yml` (endpoint, model, timeout, reasoning_effort, stage_deadlines) запускает:

- `TestProviderToolCalling` — реальный вызов инструмента через Eino `WithTools`;
- `TestStages` — все 7 промптов (`extract`, `answer`, `npc_plan`, `npc_select`, `npc_write`, `review`, `battle`) со схемами и предметной валидацией;
- `TestLiveWorkflow` — полный путь через Game/PostgreSQL/JetStream/Core: извлечение, `/ask` с инструментами, бой + REVIEW в личку, публикация исправленного текста, второй бой с фактами `M=unknown, R7=B`, реальная публикация NPC.

Фактически проверено на OpenAI-совместимом endpoint с моделью `deepseek-v4.1-flash` (`LLM_REASONING_EFFORT=low`): все перечисленные живые тесты прошли. Ключ в репозиторий не записывается. На других моделях/провайдерах требуется повторить `make live`: поведение и задержки модели могут отличаться.

## Что не проверялось

- Реальная точность литературных ответов выбранной модели и её стоимость на других моделях: проверен `deepseek-v4.1-flash`; имитаторы проверяют инварианты и входы.
- Реальная доставка в действующую Telegram-группу: в приёмке не отправлялись сообщения. Имитатор Bot API проверяет HTTP-контракт, лимиты и неопределённые ответы.
- Полнота исторического атласа: в комплекте его нет, загружен только вымышленный учебный регион.
