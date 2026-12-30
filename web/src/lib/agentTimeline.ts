// Лента работы ИИ: группировка обращений к модели в запуски (по trace_id,
// без него — по attempt_id) и сборка шагов инструментов. Связь результатов
// с вызовами — только по идентификаторам (tool_call id), никогда по имени,
// времени или порядку: ответы могут приходить в обратном порядке, контекст
// может повторяться. Записи с tool_call_id — реальные вызовы инструментов,
// parent_attempt_id указывает на HTTP-попытку модели; их request_body — это
// аргументы, response_body — выход, модельным запросом они не считаются.
import type { LLMCallRow, LLMCallFull } from './api'
import { parseRequest, parseResponse } from './llmlog'

export type ToolStatus = 'ok' | 'missing' | 'running' | 'error'
export type RunStatus = 'ok' | 'running' | 'error'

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

function attemptUnfinished(r: LLMCallFull | null, row: LLMCallRow): boolean {
  if (r) return !r.finished_at || r.status === 'running'
  return row.status === 'running'
}

function statusOfRecord(r: LLMCallRow): ToolStatus {
  if (r.job_status === 'running' || r.status === 'running') return 'running'
  if (r.status === 'error' || r.status === 'timeout' || r.job_status === 'error') return 'error'
  return 'ok'
}

function recordToToolStep(r: LLMCallRow, body: LLMCallFull | undefined): ToolStep {
  return {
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
}

/** Группирует строки журнала в запуски: по trace_id, иначе по attempt_id. */
export function buildTimeline(rows: LLMCallRow[]): TimelineRun[] {
  const keyOf = (r: LLMCallRow) => (rows.some((x) => x.trace_id) ? (r.trace_id ?? 'attempt:' + r.attempt_id) : 'attempt:' + r.attempt_id)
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
    let status: RunStatus = 'ok'
    if (grp.some((r) => statusOfRecord(r) === 'error' || (r.error && r.status !== 'ok'))) status = 'error'
    else if (grp.some((r) => statusOfRecord(r) === 'running' || r.status === 'running')) status = 'running'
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

/**
 * Шаги инструментов одной попытки. Новые записи берутся из toolRecords
 * (тела — из recordFulls по attempt_id записи); для старых логов шаги
 * выводятся из тел попытки: assistant.tool_calls и role=tool связываются
 * только по id. Уже покрытые записями вызовы не дублируются.
 */
export function toolStepsFor(
  step: TimelineStep,
  full: LLMCallFull | null,
  recordFulls: Record<string, LLMCallFull | undefined>,
): ToolStep[] {
  const out: ToolStep[] = step.toolRecords.map((r) => {
    const t = recordToToolStep(r, recordFulls[r.attempt_id])
    if (t.loaded && !t.error) {
      // Аргументы и выход записи: request_body=args, response_body=выход.
      t.argsJson = tryParse(t.argsText)
      t.resultJson = tryParse(t.resultText)
    }
    return t
  })
  const covered = new Set(out.map((t) => t.id).filter(Boolean))
  if (step.kind === 'model' && full) {
    for (const d of derivedToolSteps(step, full)) {
      if (d.id && covered.has(d.id)) continue
      out.push(d)
    }
  }
  return out
}

function tryParse(text: string): unknown | null {
  const t = text.trim()
  if (!t.startsWith('{') && !t.startsWith('[')) return null
  try { return JSON.parse(t) } catch { return null }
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
    extract: 'Извлечение', npc_plan: 'План НПС', npc_select: 'Выбор НПС', npc_write: 'Приказ НПС',
    battle: 'Бой', answer: 'Ответ', review: 'Проверка', tagsuggest: 'Тег',
  }
  const stage = run.steps[0]?.row.stage ?? ''
  return STAGE_SHORT[stage] ?? stage
}
