// Тесты ленты: группировка запусков, сопоставление вызовов инструментов
// только по идентификаторам (ответы в обратном порядке, повторы контекста,
// пропущенные результаты, ошибки), записи реальных инструментов и старые логи.
import { test, expect } from 'bun:test'
import {
  buildTimeline, toolStepsFor, runTitle, runTools, statusOfRecord, needsBody,
  type TimelineRun, type ToolStep,
} from './agentTimeline'
import type { LLMCallRow, LLMCallFull } from './api'

function row(over: Partial<LLMCallRow>): LLMCallRow {
  return {
    attempt_id: 'a1', started_at: '2026-12-30T10:00:00Z', model: 'deepseek', stage: 'extract',
    task: 'extract', status: 'ok', http_status: 200, tokens_in: 10, tokens_out: 5,
    cost_usd: null, duration_ms: 100, ...over,
  }
}

function full(over: Partial<LLMCallFull>): LLMCallFull {
  return { ...row({}), request_body: '', response_body: '', finished_at: '2026-12-30T10:00:01Z', ...over }
}

// Старый лог: попытка, в запросе которой модель вызвала два инструмента,
// а результаты пришли в обратном порядке.
const oldBody = JSON.stringify({
  messages: [
    { role: 'system', content: 'инструкция' },
    { role: 'user', content: '{"input":{"source":{"text":"пост"}}}' },
    { role: 'assistant', content: null, tool_calls: [
      { id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{"date":"1936-01-02"}' } },
      { id: 'c2', type: 'function', function: { name: 'search_events', arguments: '{"query":"флот"}' } },
    ] },
    { role: 'tool', name: 'search_events', tool_call_id: 'c2', content: '{"hits":2}' },
    { role: 'tool', name: 'read_state', tool_call_id: 'c1', content: '{"facts":[]}' },
  ],
  tools: [],
})

test('buildTimeline: одна задача по trace_id объединяет стадии и попытки', () => {
  const runs = buildTimeline([
    row({ attempt_id: 'a1', stage: 'extract', trace_id: 't1' }),
    row({ attempt_id: 'a2', stage: 'battle', started_at: '2026-12-30T10:00:05Z', trace_id: 't1' }),
    row({ attempt_id: 'a3', trace_id: 't2' }),
  ])
  expect(runs).toHaveLength(2)
  const t1 = runs.find((r) => r.traceId === 't1') as TimelineRun
  expect(t1.steps).toHaveLength(2)
  expect(t1.steps[0].row.attempt_id).toBe('a1')
  expect(t1.steps[1].row.stage).toBe('battle')
})

test('buildTimeline: без trace_id каждая попытка — отдельный запуск', () => {
  const runs = buildTimeline([row({ attempt_id: 'a1' }), row({ attempt_id: 'a2' })])
  expect(runs).toHaveLength(2)
})

test('buildTimeline: записи инструментов с tool_call_id не считаются модельными запросами', () => {
  const runs = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 'read_state', parent_attempt_id: 'a1', trace_id: 't1', job_status: 'done' }),
    row({ attempt_id: 'a1#tc1', tool_call_id: 'c2', tool_name: 'search_events', parent_attempt_id: 'a1', trace_id: 't1', job_status: 'done' }),
  ])
  const run = runs[0]
  expect(run.steps).toHaveLength(1)
  const tools = toolStepsFor(run.steps[0], null, {})
  expect(tools).toHaveLength(2)
  expect(tools[0]).toMatchObject({ id: 'c1', name: 'read_state', status: 'ok', loaded: false })
  // Родитель неизвестен → отдельный шаг, не потерялся.
  const orphan = buildTimeline([row({ attempt_id: 'x', tool_call_id: 'z', tool_name: 't', job_status: 'done' })])
  expect(orphan[0].steps).toHaveLength(1)
  expect(orphan[0].steps[0].kind).toBe('tool')
})

test('toolStepsFor: старые логи связываются по id, ответы в обратном порядке', () => {
  const runs = buildTimeline([row({ attempt_id: 'a1' })])
  const tools = toolStepsFor(runs[0].steps[0], full({ request_body: oldBody, response_body: '{}' }), {})
  expect(tools).toHaveLength(2)
  // Порядок — по порядку вызовов модели, не по порядку результатов.
  expect(tools.map((t) => t.id)).toEqual(['c1', 'c2'])
  expect(tools[0]).toMatchObject({ name: 'read_state', resultJson: { facts: [] }, status: 'ok', loaded: true })
  expect(tools[1]).toMatchObject({ name: 'search_events', resultJson: { hits: 2 }, status: 'ok' })
})

test('toolStepsFor: отсутствующий результат — «Результат не записан», незавершённый — «Выполняется»', () => {
  const noResults = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [
        { id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } },
        { id: 'c2', type: 'function', function: { name: 'search_events', arguments: '{}' } },
      ] },
    ],
  })
  const runs = buildTimeline([row({ attempt_id: 'a1', status: 'ok' })])
  const done = toolStepsFor(runs[0].steps[0], full({ request_body: noResults, response_body: '{}' }), {})
  expect(done.map((t) => t.status)).toEqual(['missing', 'missing'])

  const runs2 = buildTimeline([row({ attempt_id: 'a1', status: 'running' })])
  const active = toolStepsFor(runs2[0].steps[0], full({ request_body: noResults, finished_at: undefined, response_body: '' }), {})
  expect(active[0].status).toBe('running')
})

test('toolStepsFor: повторённый контекст не дублирует шаги', () => {
  // Один и тот же вызов встречается в сообщениях дважды (повтор контекста).
  const dup = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
    ],
  })
  const runs = buildTimeline([row({ attempt_id: 'a1' })])
  const tools = toolStepsFor(runs[0].steps[0], full({ request_body: dup, response_body: '{}' }), {})
  expect(tools).toHaveLength(1)
  expect(tools[0].id).toBe('c1')
})

test('toolStepsFor: новые записи и старые не дублируются, связь только по id', () => {
  // Запись инструмента c1 есть, в теле старого формата — c1 и c2 без результата.
  const runs = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 'read_state', parent_attempt_id: 'a1', trace_id: 't1', job_status: 'done' }),
  ])
  const tools = toolStepsFor(runs[0].steps[0], full({ request_body: oldBody, response_body: '{}' }), {})
  expect(tools.map((t) => t.id)).toEqual(['c1', 'c2'])
  // c1 — из записи (тело ещё не загружено), c2 — выведен из старого лога.
  expect(tools[0].loaded).toBe(false)
  expect(tools[1].loaded).toBe(true)
  // Тело записи инструмента подставляется отдельно.
  const withBody = toolStepsFor(runs[0].steps[0], null, { 'a1#tc0': full({ attempt_id: 'a1#tc0', request_body: '{"date":"1936-01-02"}', response_body: '{"facts":[]}' }) })
  expect(withBody[0]).toMatchObject({ id: 'c1', loaded: true, argsJson: { date: '1936-01-02' }, resultJson: { facts: [] } })
})

test('toolStepsFor: соответствие не угадывается по имени', () => {
  // Результат с именем инструмента, но чужим/пустым id — не связывается.
  const tricky = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', name: 'search_events', tool_call_id: 'other', content: '{"x":1}' },
    ],
  })
  const runs = buildTimeline([row({ attempt_id: 'a1', status: 'ok' })])
  const tools = toolStepsFor(runs[0].steps[0], full({ request_body: tricky, response_body: '{}' }), {})
  expect(tools).toHaveLength(1)
  expect(tools[0].status).toBe('missing')
})

test('статус запуска: ошибка попытки и выполняющиеся вызовы', () => {
  const err = buildTimeline([row({ attempt_id: 'a1', status: 'error', trace_id: 't1' })])
  expect(err[0].status).toBe('error')
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 't', parent_attempt_id: 'a1', trace_id: 't1', job_status: 'sending' }),
  ])[0]
  expect(run.status).toBe('running')
})

test('runTitle и msg_id запуска', () => {
  const run = buildTimeline([row({ attempt_id: 'a1', stage: 'battle', trace_id: 't1', msg_id: 42 })])[0]
  expect(run.msgId).toBe(42)
  expect(runTitle(run)).toContain('Бой')
})

test('buildTimeline: пустая строка trace_id — старые записи, по attempt_id', () => {
  const runs = buildTimeline([
    row({ attempt_id: 'a1', trace_id: '' }),
    row({ attempt_id: 'a2', trace_id: '' }),
  ])
  expect(runs).toHaveLength(2)
})

test('runTools: повторённый контекст следующей попытки не дублирует вызовы', () => {
  // Попытка A вызвала c1; попытка B в истории повторяет c1 и добавляет c3.
  const bodyA = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
    ],
  })
  const bodyB = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c3', type: 'function', function: { name: 'read_map', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c3', content: '{"map":true}' },
    ],
  })
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a2', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
  ])[0]
  const tools = runTools(run, {
    a1: full({ attempt_id: 'a1', request_body: bodyA, response_body: '{}' }),
    a2: full({ attempt_id: 'a2', request_body: bodyB, response_body: '{}' }),
  })
  expect((tools.get('a1') as ToolStep[]).map((t) => t.id)).toEqual(['c1'])
  const b = tools.get('a2') as ToolStep[]
  // c1 уже показан на попытке A — в B только новый c3.
  expect(b.map((t) => t.id)).toEqual(['c3'])
})

test('runTools: тело ранней попытки без вызовов — вызов B не скрывается', () => {
  // c1 известен только из B: ранняя попытка его не содержала, скрывать не по чему.
  const bodyB = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
    ],
  })
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a2', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
  ])[0]
  const tools = runTools(run, { a2: full({ attempt_id: 'a2', request_body: bodyB, response_body: '{}' }) })
  expect(tools.get('a1')).toHaveLength(0)
  expect((tools.get('a2') as ToolStep[]).map((t) => t.id)).toEqual(['c1'])
})

test('runTools: одна попытка — повторённый контекст внутри тела не дублируется', () => {
  const dup = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
    ],
  })
  const run = buildTimeline([row({ attempt_id: 'a1', trace_id: 't1' })])[0]
  const tools = runTools(run, { a1: full({ request_body: dup, response_body: '{}' }) })
  expect(tools.get('a1')).toHaveLength(1)
})

test('buildTimeline: осиротевший tool без job_status и без модели — итог по последней записи', () => {
  const orphan = buildTimeline([
    row({ attempt_id: 'x1', tool_call_id: 'c1', tool_name: 't', parent_attempt_id: '', trace_id: '', status: 'error' }),
  ])[0]
  expect(orphan.status).toBe('error')
  const inc = buildTimeline([
    row({ attempt_id: 'x1', tool_call_id: 'c1', tool_name: 't', trace_id: '', status: 'incomplete' }),
  ])[0]
  expect(inc.status).toBe('incomplete')
})

test('статусы вызова: job_status задачи не меняет завершённые шаги', () => {
  const mk = (over: Partial<LLMCallRow>) =>
    statusOfRecord(row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', parent_attempt_id: 'a1', ...over }))
  expect(mk({ status: 'ok', job_status: 'queued' })).toBe('ok')
  expect(mk({ status: 'ok', job_status: 'sending' })).toBe('ok')
  expect(mk({ status: 'ok', job_status: 'active' })).toBe('ok')
  // Успешный вызов не становится ошибкой из-за состояния задачи.
  expect(mk({ status: 'ok', job_status: 'failed' })).toBe('ok')
  expect(mk({ status: 'ok', job_status: 'stale' })).toBe('ok')
  expect(mk({ status: 'ok', job_status: 'done' })).toBe('ok')
  expect(mk({ status: 'incomplete' })).toBe('missing')
  expect(mk({ status: 'timeout' })).toBe('error')
  // Активная задача — запускается; завершённый вызов остаётся завершённым.
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 't', parent_attempt_id: 'a1', trace_id: 't1', job_status: 'sending' }),
  ])[0]
  expect(run.status).toBe('running')
  expect(statusOfRecord(run.steps[0].toolRecords[0])).toBe('ok')
})

test('итог запуска: финальное состояние задачи важнее отдельной попытки', () => {
  // Без job_status итог определяет последняя модельная попытка.
  const retry = buildTimeline([
    row({ attempt_id: 'a1', status: 'error', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a2', status: 'ok', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
  ])[0]
  expect(retry.status).toBe('ok') // error→ok = успех
  const regression = buildTimeline([
    row({ attempt_id: 'a1', status: 'ok', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a2', status: 'error', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
  ])[0]
  expect(regression.status).toBe('error') // ok→error = ошибка
  // job failed — красный, даже если одна HTTP-попытка удалась.
  const failedJob = buildTimeline([
    row({ attempt_id: 'a1', status: 'ok', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', parent_attempt_id: 'a1', trace_id: 't1', status: 'ok', job_status: 'failed' }),
  ])[0]
  expect(failedJob.status).toBe('error')
  // superseded / missed / unknown успеха не показывают.
  for (const js of ['superseded', 'missed', 'unknown']) {
    const run = buildTimeline([
      row({ attempt_id: 'a1', status: 'ok', trace_id: 't1' }),
      row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', parent_attempt_id: 'a1', trace_id: 't1', status: 'ok', job_status: js }),
    ])[0]
    expect(run.status).toBe('error')
  }
  // done — завершено даже при ошибочной попытке.
  const doneJob = buildTimeline([
    row({ attempt_id: 'a1', status: 'error', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', parent_attempt_id: 'a1', trace_id: 't1', status: 'ok', job_status: 'done' }),
  ])[0]
  expect(doneJob.status).toBe('ok')
})

test('статус незавершённой записи зависит от активности задачи', () => {
  expect(statusOfRecord(row({ attempt_id: 'x', tool_call_id: 'c1', status: 'incomplete', job_status: 'active' }))).toBe('running')
  expect(statusOfRecord(row({ attempt_id: 'x', tool_call_id: 'c1', status: 'incomplete', job_status: 'pending' }))).toBe('running')
  expect(statusOfRecord(row({ attempt_id: 'x', tool_call_id: 'c1', status: 'incomplete' }))).toBe('missing')
})

test('статус запуска: незавершённая попытка — не успех', () => {
  const run = buildTimeline([row({ attempt_id: 'a1', status: 'incomplete', trace_id: 't1' })])[0]
  expect(run.status).toBe('incomplete')
})

test('runTools: реальные записи с одним id из разных попыток не скрываются', () => {
  // Повтор модели: обе попытки имеют настоящую запись вызова c1.
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 'read_state', parent_attempt_id: 'a1', trace_id: 't1', status: 'ok', job_status: 'done', started_at: '2026-12-30T10:00:01Z' }),
    row({ attempt_id: 'a2', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
    row({ attempt_id: 'a2#tc0', tool_call_id: 'c1', tool_name: 'read_state', parent_attempt_id: 'a2', trace_id: 't1', status: 'ok', job_status: 'done', started_at: '2026-12-30T10:00:11Z' }),
  ])[0]
  const tools = runTools(run, {})
  expect((tools.get('a1') as ToolStep[]).map((t) => t.id)).toEqual(['c1'])
  expect((tools.get('a2') as ToolStep[]).map((t) => t.id)).toEqual(['c1'])
})

test('runTools: реальная запись + повтор истории c1 в двух следующих попытках не дублируется', () => {
  // Попытка A имеет РЕАЛЬНУЮ запись c1; попытки B и C повторяют историю
  // (assistant.tool_calls + tool) c1 и добавляют новые вызовы.
  const hist = (newId: string) => JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'assistant', content: null, tool_calls: [{ id: newId, type: 'function', function: { name: 'read_map', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: newId, content: `{"id":"${newId}"}` },
    ],
  })
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 'read_state', parent_attempt_id: 'a1', trace_id: 't1', status: 'ok', job_status: 'done', started_at: '2026-12-30T10:00:01Z' }),
    row({ attempt_id: 'a2', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
    row({ attempt_id: 'a3', trace_id: 't1', started_at: '2026-12-30T10:00:20Z' }),
  ])[0]
  const tools = runTools(run, {
    a2: full({ attempt_id: 'a2', request_body: hist('c2'), response_body: '{}' }),
    a3: full({ attempt_id: 'a3', request_body: hist('c3'), response_body: '{}' }),
  })
  // A: только реальная запись c1.
  expect((tools.get('a1') as ToolStep[]).map((t) => t.id)).toEqual(['c1'])
  // B/C: повторённый контекст c1 подавлен — только новые вызовы.
  expect((tools.get('a2') as ToolStep[]).map((t) => t.id)).toEqual(['c2'])
  expect((tools.get('a3') as ToolStep[]).map((t) => t.id)).toEqual(['c3'])
})

test('runTools: preview аргументов записи из ответа попытки до открытия тела', () => {
  const respBody = JSON.stringify({
    choices: [{ message: { role: 'assistant', content: null, tool_calls: [
      { id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{"date":"1936-01-02"}' } },
    ] }, finish_reason: 'tool_calls' }],
  })
  const run = buildTimeline([
    row({ attempt_id: 'a1', trace_id: 't1' }),
    row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', tool_name: 'read_state', parent_attempt_id: 'a1', trace_id: 't1', status: 'ok', job_status: 'done' }),
  ])[0]
  const tools = runTools(run, { a1: full({ request_body: '', response_body: respBody }) })
  const t = (tools.get('a1') as ToolStep[])[0]
  expect(t.loaded).toBe(false)
  expect(t.argsText).toBe('{"date":"1936-01-02"}')
  expect(t.argsJson).toEqual({ date: '1936-01-02' })
})

test('runTools: missing добирается из однозначного результата trace', () => {
  // Попытка A: вызов c1 без результата; попытка B: история с результатом c1.
  const bodyA = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
    ],
  })
  const bodyB = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c2', type: 'function', function: { name: 'read_map', arguments: '{}' } }] },
    ],
  })
  const run = buildTimeline([
    row({ attempt_id: 'a1', status: 'ok', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a2', status: 'ok', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
  ])[0]
  const tools = runTools(run, {
    a1: full({ attempt_id: 'a1', request_body: bodyA, response_body: '{}' }),
    a2: full({ attempt_id: 'a2', request_body: bodyB, response_body: '{}' }),
  })
  const a = tools.get('a1') as ToolStep[]
  expect(a[0]).toMatchObject({ id: 'c1', status: 'ok', resultJson: { n: 1 } })
  // Повторённый контекст c1 в B подавлен, новый c2 показан.
  expect((tools.get('a2') as ToolStep[]).map((t) => t.id)).toEqual(['c2'])
})

test('runTools: неоднозначный результат trace не подставляется', () => {
  const bodyA = JSON.stringify({
    messages: [
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{}' } }] },
    ],
  })
  const bodyB = JSON.stringify({
    messages: [
      { role: 'tool', tool_call_id: 'c1', content: '{"n":1}' },
      { role: 'tool', tool_call_id: 'c1', content: '{"n":2}' },
    ],
  })
  const run = buildTimeline([
    row({ attempt_id: 'a1', status: 'ok', trace_id: 't1', started_at: '2026-12-30T10:00:00Z' }),
    row({ attempt_id: 'a2', status: 'ok', trace_id: 't1', started_at: '2026-12-30T10:00:10Z' }),
  ])[0]
  const tools = runTools(run, {
    a1: full({ attempt_id: 'a1', request_body: bodyA, response_body: '{}' }),
    a2: full({ attempt_id: 'a2', request_body: bodyB, response_body: '{}' }),
  })
  expect((tools.get('a1') as ToolStep[])[0].status).toBe('missing')
})

test('needsBody: финализированный кэш не перекачивается, неполный — только при переходе в финал', () => {
  const recOk = row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', status: 'ok', job_status: 'done' })
  const incompleteFull = full({ attempt_id: 'a1#tc0', finished_at: undefined, status: 'incomplete' })
  const doneFull = full({ attempt_id: 'a1#tc0', status: 'ok' })
  const runningFull = full({ attempt_id: 'a1#tc0', finished_at: undefined, status: 'running' })
  expect(needsBody(recOk, undefined)).toBe(true)
  expect(needsBody(recOk, incompleteFull)).toBe(true) // кэш неполный, запись финальная
  expect(needsBody(recOk, doneFull)).toBe(false) // финал не перекачивается
  const recIncomplete = row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', status: 'incomplete' })
  expect(needsBody(recIncomplete, incompleteFull)).toBe(false) // без изменения — не спамить
  // Активная задача не перекачивает завершённые тела предыдущих попыток.
  const recActive = row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', status: 'ok', job_status: 'sending' })
  expect(needsBody(recActive, doneFull)).toBe(false)
  // Неполный кэш обновляется при переходе записи в финал, но не постоянно.
  expect(needsBody(recOk, runningFull)).toBe(true)
  const recRunning = row({ attempt_id: 'a1#tc0', tool_call_id: 'c1', status: 'running' })
  expect(needsBody(recRunning, runningFull)).toBe(false)
})
