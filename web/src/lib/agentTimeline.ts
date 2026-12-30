// Лента работы ИИ: группировка обращений к модели в запуски (по trace_id,
// без него — по attempt_id; пустая строка trace_id — старые записи) и сборка
// шагов инструментов. Связь результатов с вызовами — только по
// идентификаторам (tool_call id), никогда по имени, времени или порядку:
// ответы могут приходить в обратном порядке, контекст может повторяться.
// Записи с tool_call_id — реальные вызовы инструментов, parent_attempt_id
// указывает на HTTP-попытку модели; их request_body — это аргументы,
// response_body — выход, модельным запросом они не считаются. Реальные
// записи никогда не скрываются; подавляется только повторённый контекст
// старых логов. Trace_id старых записей восстанавливает backend.
import type { LLMCallRow, LLMCallFull } from './api'
import { parseRequest, parseResponse, type RequestView, type ResponseView } from './llmlog'

export type ToolStatus = 'ok' | 'missing' | 'running' | 'error'
export type RunStatus = 'ok' | 'running' | 'error' | 'incomplete'

/** Активные состояния задачи (internal/postgres/migrations/001_core.sql: job.status). */
export const JOB_ACTIVE = new Set(['pending', 'queued', 'active', 'sending'])

export interface ToolStep {
  /** Идентификатор вызова инструмента (tool_call id). */
  id: string
  name: string
  status: ToolStatus
  /** Аргументы (вход): текст и распознанный JSON. */
  argsText: string
  argsJson: unknown | null
  /** Выход: результат, ошибка или пустая строка. */
  resultText: string
  resultJson: unknown | null
  /** Тела загружены (иначе показываются только метаданные записи). */
  loaded: boolean
  durationMs: number | null
  error: string
  /** Отдельная запись вызова инструмента, если она есть. */
  record: LLMCallRow | null
}

export interface TimelineStep {
  kind: 'model' | 'tool'
  row: LLMCallRow
  /** Записи реальных вызовов инструментов этой попытки (из ленты, без тел). */
  toolRecords: LLMCallRow[]
}

export interface TimelineRun {
  key: string
  traceId: string | null
  msgId: number | null
  steps: TimelineStep[]
  startedAt: string
  status: RunStatus
}

export function isToolRecord(r: LLMCallRow): boolean {
  return !!r.tool_call_id
}

/** Незавершено ли тело записи (нуждается в догрузке). */
export function bodyIncomplete(f: LLMCallFull | null): boolean {
  if (!f) return true
  return !f.finished_at || f.status === 'running' || f.status === 'incomplete'
}

/** Финальный ли статус попытки записи (дальше не изменится). */
function attemptFinal(status: string): boolean {
  return status === 'ok' || status === 'error' || status === 'timeout'
}

/**
 * Нужна ли догрузка/обновление тела записи. Без кэша — да. Законченный кэш
 * (finished_at и терминальный статус) не перекачивается никогда, даже пока
 * родительская задача активна. Неполный кэш догружается только при переходе
 * записи в финальный статус; постоянно неполные записи не перекачиваются.
 */
export function needsBody(rec: LLMCallRow, cached: LLMCallFull | null | undefined): boolean {
  if (!cached) return true
  if (!bodyIncomplete(cached)) return false
  return attemptFinal(rec.status)
}

/** Активна ли задача по состоянию записи (job_status игры / статус попытки). */
function attemptUnfinished(r: LLMCallFull | null, row: LLMCallRow): boolean {
  return needsBody(row, r) || bodyIncomplete(r)
}

/**
 * Статус вызова инструмента — по его собственной HTTP-попытке. Незавершённая
 * запись при активной задаче — «Выполняется», иначе «Результат не записан».
 * Состояние задачи не меняет завершённые шаги.
 */
export function statusOfRecord(r: LLMCallRow): ToolStatus {
  if (r.status === 'error' || r.status === 'timeout') return 'error'
  if (r.status === 'running') return 'running'
  if (r.status === 'incomplete') return JOB_ACTIVE.has(r.job_status ?? '') ? 'running' : 'missing'
  return 'ok'
}

/** Человекочитаемый статус выполнения задачи игрой — отдельно от HTTP-статуса. */
export function jobStatusText(r: LLMCallRow): string {
  switch (r.job_status) {
    case 'pending': case 'queued': return 'в очереди'
    case 'active': return 'выполняется игрой'
    case 'sending': return 'отправляется'
    case 'accepted': return 'принято игрой'
    case 'done': return 'принято игрой'
    case 'failed': return 'отклонено игрой'
    case 'stale': return 'устарело'
    case 'superseded': return 'заменено повтором'
    case 'missed': return 'пропущено'
    case 'unknown': return 'статус неизвестен'
    default: return ''
  }
}

/** Сводный статус задачи по всем записям запуска: «игрой: …». */
export function runJobStatusText(run: TimelineRun): string {
  const texts = new Set<string>()
  for (const s of run.steps) {
    for (const r of [s.row, ...s.toolRecords]) {
      if (r.job_status) {
        const t = jobStatusText(r)
        if (t) texts.add(t)
      }
    }
  }
  return [...texts].join(', ')
}

function recordToToolStep(r: LLMCallRow, body: LLMCallFull | undefined): ToolStep {
  const t: ToolStep = {
    id: r.tool_call_id ?? '',
    name: r.tool_name ?? '',
    status: statusOfRecord(r),
    argsText: body ? body.request_body : '',
    argsJson: null,
    resultText: body ? body.response_body : '',
    resultJson: null,
    loaded: !!body,
    durationMs: r.duration_ms || null,
    error: r.error ?? '',
    record: r,
  }
  if (t.loaded && t.status !== 'error') {
    // Аргументы и выход записи: request_body=args, response_body=выход.
    t.argsJson = tryParse(t.argsText)
    t.resultJson = tryParse(t.resultText)
  }
  return t
}

/** Группирует строки журнала в запуски: по trace_id, иначе по attempt_id. */
export function buildTimeline(rows: LLMCallRow[]): TimelineRun[] {
  const hasTrace = rows.some((r) => r.trace_id)
  const keyOf = (r: LLMCallRow) => (hasTrace && r.trace_id ? r.trace_id : 'attempt:' + r.attempt_id)
  const groups = new Map<string, LLMCallRow[]>()
  for (const r of rows) {
    const k = keyOf(r)
    const g = groups.get(k)
    if (g) g.push(r)
    else groups.set(k, [r])
  }
  const runs: TimelineRun[] = []
  for (const [key, grp] of groups) {
    const sorted = grp.slice().sort((a, b) => a.started_at.localeCompare(b.started_at))
    const modelRows = sorted.filter((r) => !isToolRecord(r))
    const steps: TimelineStep[] = modelRows.map((r) => ({
      kind: 'model' as const, row: r,
      toolRecords: sorted.filter((t) => isToolRecord(t) && t.parent_attempt_id === r.attempt_id),
    }))
    // Вызовы инструментов без известной попытки-родителя — отдельные шаги.
    for (const t of sorted.filter((r) => isToolRecord(r) && !modelRows.some((m) => m.attempt_id === r.parent_attempt_id))) {
      steps.push({ kind: 'tool', row: t, toolRecords: [t] })
    }
    steps.sort((a, b) => a.row.started_at.localeCompare(b.row.started_at))
    // Итог: активное — вперёд. Окончательное состояние задачи (failed, stale,
    // missed, superseded, unknown) важнее отдельной удавшейся попытки — итог
    // красный. done/accepted — завершено. Без job_status итог определяет
    // последняя модельная попытка: ok→error = ошибка, error→ok = успех.
    let status: RunStatus
    const running = grp.some((r) => r.status === 'running' || JOB_ACTIVE.has(r.job_status ?? ''))
    const jobFailed = grp.some((r) =>
      r.job_status === 'failed' || r.job_status === 'stale' || r.job_status === 'missed'
      || r.job_status === 'superseded' || r.job_status === 'unknown')
    const jobDone = grp.some((r) => r.job_status === 'done' || r.job_status === 'accepted')
    if (running) status = 'running'
    else if (jobFailed) status = 'error'
    else if (jobDone) status = 'ok'
    else {
      const lastModel = modelRows.length ? modelRows[modelRows.length - 1] : null
      if (!lastModel) {
        // Только записи инструментов (осиротевшие вызовы): итог — по статусу
        // последней записи, а не безусловный успех.
        const last = sorted[sorted.length - 1]
        status = last.status === 'error' || last.status === 'timeout' ? 'error'
          : last.status === 'incomplete' ? 'incomplete'
          : 'ok'
      } else status = lastModel.status === 'error' || lastModel.status === 'timeout' ? 'error'
        : lastModel.status === 'incomplete' ? 'incomplete'
        : 'ok'
    }
    runs.push({
      key,
      traceId: grp.find((r) => r.trace_id)?.trace_id ?? null,
      msgId: grp.find((r) => r.msg_id != null)?.msg_id ?? null,
      steps,
      startedAt: sorted[0]?.started_at ?? '',
      status,
    })
  }
  return runs.sort((a, b) => b.startedAt.localeCompare(a.startedAt))
}

function tryParse(text: string): unknown | null {
  const t = text.trim()
  if (!t.startsWith('{') && !t.startsWith('[')) return null
  try { return JSON.parse(t) } catch { return null }
}

/**
 * Шаги инструментов одной попытки (вне контекста запуска). Новые записи
 * берутся из toolRecords (тела — из recordFulls по attempt_id записи); для
 * старых логов шаги выводятся из тел попытки: assistant.tool_calls и
 * role=tool связываются только по id. Вызовы, уже покрытые записями этой
 * попытки и переданные в skip (повторённый контекст), не дублируются;
 * реальные записи из skip не исключаются.
 */
export function toolStepsFor(
  step: TimelineStep,
  full: LLMCallFull | null,
  recordFulls: Record<string, LLMCallFull | undefined>,
  skip?: Set<string>,
): ToolStep[] {
  const out: ToolStep[] = []
  const covered = new Set<string>(skip ?? [])
  for (const r of step.toolRecords) {
    // Реальные записи не скрываются никогда, даже с уже виденным id.
    const t = recordToToolStep(r, recordFulls[r.attempt_id])
    if (t.id) covered.add(t.id)
    out.push(t)
  }
  if (step.kind === 'model' && full) {
    for (const d of derivedToolSteps(step, full)) {
      if (d.id && covered.has(d.id)) continue
      if (d.id) covered.add(d.id)
      out.push(d)
    }
  }
  return out
}

/**
 * Шаги инструментов всего запуска по порядку. Реальные записи (в том числе
 * повтор модели с тем же tool_call id из другой попытки) показываются всегда;
 * подавляется только выведенный из истории повторённый контекст. Результат
 * вызова, не записанный в своей попытке, добирается из однозначного
 * совпадения id в trace. Возвращает карту «attempt_id → шаги».
 */
export function runTools(
  run: TimelineRun,
  fulls: Record<string, LLMCallFull | undefined>,
): Map<string, ToolStep[]> {
  // Разбор тел один раз на попытку.
  const parsedCache = new Map<string, { req: RequestView; resp: ResponseView } | null>()
  const parsedOf = (id: string) => {
    if (!parsedCache.has(id)) {
      const f = fulls[id]
      parsedCache.set(id, f ? { req: parseRequest(f.request_body), resp: parseResponse(f.response_body) } : null)
    }
    return parsedCache.get(id) ?? null
  }
  // Однозначные результаты вызовов по всему trace: id → {текст → json}.
  const traceResults = new Map<string, Map<string, unknown | null>>()
  for (const step of run.steps) {
    const p = parsedOf(step.row.attempt_id)
    if (!p) continue
    for (const m of p.req.messages) {
      if (m.role !== 'tool' || !m.toolCallId) continue
      let variants = traceResults.get(m.toolCallId)
      if (!variants) {
        variants = new Map()
        traceResults.set(m.toolCallId, variants)
      }
      variants.set(m.text, m.resultJson)
    }
  }
  const seen = new Set<string>()
  const out = new Map<string, ToolStep[]>()
  for (const step of run.steps) {
    const tools: ToolStep[] = []
    const covered = new Set(seen)
    for (const r of step.toolRecords) {
      // Реальные записи не скрываются никогда, даже с уже виденным id.
      const t = recordToToolStep(r, fulls[r.attempt_id])
      if (!t.loaded && t.id) {
        // Preview аргументов до открытия тела: из tool_calls попытки-родителя.
        const p = parsedOf(step.row.attempt_id)
        const call = p
          ? [...p.req.messages.flatMap((m) => (m.role === 'assistant' ? m.toolCalls : [])), ...p.resp.toolCalls]
              .find((tc) => tc.id === t.id)
          : undefined
        if (call) {
          t.argsText = call.args
          t.argsJson = call.argsJson
        }
      }
      if (t.id) {
        covered.add(t.id)
        // Реальная запись подавляет выведенный повтор контекста в следующих
        // попытках; сами реальные записи не скрываются никогда.
        seen.add(t.id)
      }
      tools.push(t)
    }
    const full = fulls[step.row.attempt_id] ?? null
    if (step.kind === 'model' && full) {
      for (const d of derivedToolSteps(step, full)) {
        if (d.id && covered.has(d.id)) continue
        if (d.id) {
          covered.add(d.id)
          seen.add(d.id)
        }
        // «Результат не записан» → однозначный результат из другого шага trace.
        if (d.status === 'missing' && d.id) {
          const variants = traceResults.get(d.id)
          if (variants && variants.size === 1) {
            const [text, json] = [...variants.entries()][0]
            d.resultText = text
            d.resultJson = json
            d.status = 'ok'
          }
        }
        tools.push(d)
      }
    }
    out.set(step.row.attempt_id, tools)
  }
  return out
}

/** Старые логи: вызовы из тела попытки, результаты — строго по id. */
function derivedToolSteps(step: TimelineStep, full: LLMCallFull): ToolStep[] {
  const req = parseRequest(full.request_body)
  const resp = parseResponse(full.response_body)
  const infos = new Map<string, { id: string; name: string; argsText: string; argsJson: unknown | null }>()
  // Порядок вызовов: сначала из истории сообщений, затем из ответа.
  for (const m of req.messages) {
    if (m.role !== 'assistant') continue
    for (const tc of m.toolCalls) {
      if (!tc.id || infos.has(tc.id)) continue
      infos.set(tc.id, { id: tc.id, name: tc.name, argsText: tc.args, argsJson: tc.argsJson })
    }
  }
  for (const tc of resp.toolCalls) {
    if (!tc.id || infos.has(tc.id)) continue
    infos.set(tc.id, { id: tc.id, name: tc.name, argsText: tc.args, argsJson: tc.argsJson })
  }
  // Первый результат каждого id; повторы контекста не создают шагов.
  const results = new Map<string, { text: string; json: unknown | null }>()
  for (const m of req.messages) {
    if (m.role !== 'tool' || !m.toolCallId || results.has(m.toolCallId)) continue
    results.set(m.toolCallId, { text: m.text, json: m.resultJson })
  }
  const unfinished = attemptUnfinished(full, step.row)
  return [...infos.values()].map((info) => {
    const res = results.get(info.id)
    return {
      id: info.id,
      name: info.name,
      status: res ? 'ok' as const : unfinished ? 'running' as const : 'missing' as const,
      argsText: info.argsText,
      argsJson: info.argsJson,
      resultText: res?.text ?? '',
      resultJson: res?.json ?? null,
      loaded: true,
      durationMs: null,
      error: '',
      record: null,
    }
  })
}

/** Заголовок запуска: стадия первой попытки. */
export function runTitle(run: TimelineRun): string {
  const STAGE_SHORT: Record<string, string> = {
    event_date: 'Дата события', extract: 'Извлечение', npc_plan: 'План НПС',
    npc_select: 'Выбор НПС', npc_write: 'Приказ НПС', battle: 'Бой',
    answer: 'Ответ', review: 'Проверка', tagsuggest: 'Тег',
  }
  const stage = run.steps[0]?.row.stage ?? ''
  return STAGE_SHORT[stage] ?? stage
}
