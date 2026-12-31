// Читаемый разбор журнала LLM-вызовов. Тела запросов и ответов — это сырые
// HTTP-тексты провайдера (формат OpenAI chat completions): запрос — сообщения
// и инструменты, ответ — choices[].message и usage. Эти хелперы превращают
// их в понятные блоки: инструкции, задача с вложенным input, вызовы
// инструментов, ответ модели. Текст никогда не вставляется как HTML.

export interface ToolDef {
  name: string
  description: string
}

export interface MsgView {
  role: string
  /** Имя инструмента / tool_call_id для role=tool. */
  name: string
  /** tool_call_id сообщения role=tool — единственная надёжная связь с вызовом. */
  toolCallId: string
  text: string
  /** Распознанный вложенный объект задачи (для user-сообщений). */
  input: Record<string, unknown> | null
  /** Распознанный JSON результата (для role=tool). */
  resultJson: unknown | null
  /** Вызовы инструментов, запрошенные этим сообщением assistant. */
  toolCalls: ToolCallView[]
}

export interface RequestView {
  /** Системные инструкции (склеенные системные сообщения). */
  system: string
  /** Все не-системные сообщения по порядку: задача, результаты инструментов, повторы. */
  messages: MsgView[]
  /** Инструменты, переданные модели. */
  tools: ToolDef[]
  /** true, если тело распознано как JSON с сообщениями. */
  parsed: boolean
}

export interface ToolCallView {
  /** Идентификатор вызова; связывается с tool_call_id результата только по нему. */
  id: string
  name: string
  args: string
  argsJson: unknown | null
}

export interface ResponseView {
  /** Финальный текст ответа модели. */
  content: string
  /** reasoning_content провайдера для этого шага, если он был возвращён. */
  reasoning: string
  /** Распознанный JSON внутри content (effects/unresolved, battle, review, npc, answer). */
  contentJson: unknown | null
  toolCalls: ToolCallView[]
  finishReason: string
  usage: { prompt: number; completion: number; total: number } | null
  parsed: boolean
}

function asString(v: unknown): string {
  return typeof v === 'string' ? v : v == null ? '' : JSON.stringify(v, null, 2)
}

function textOf(content: unknown): string {
  if (typeof content === 'string') return content
  // Некоторые провайдеры присылают контент массивом частей.
  if (Array.isArray(content)) {
    return content
      .map((p) => (p && typeof p === 'object' && 'text' in (p as object) ? String((p as { text: unknown }).text) : ''))
      .filter(Boolean)
      .join('\n')
  }
  return asString(content)
}

function parseObject(text: string): Record<string, unknown> | null {
  const t = text.trim()
  if (!t.startsWith('{')) return null
  try {
    const v = JSON.parse(t)
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : null
  } catch {
    return null
  }
}

function toolCallsOf(rec: Record<string, unknown>): ToolCallView[] {
  const out: ToolCallView[] = []
  if (!Array.isArray(rec.tool_calls)) return out
  for (const tc of rec.tool_calls) {
    if (!tc || typeof tc !== 'object') continue
    const fn = (tc as Record<string, unknown>).function as Record<string, unknown> | undefined
    if (!fn) continue
    const args = asString(fn.arguments)
    out.push({
      id: String((tc as Record<string, unknown>).id ?? ''),
      name: String(fn.name ?? ''),
      args,
      argsJson: tryParseAny(args),
    })
  }
  return out
}

/** Разбирает request_body: инструкции, все сообщения и список инструментов. */
export function parseRequest(body: string): RequestView {
  const empty: RequestView = { system: '', messages: [], tools: [], parsed: false }
  if (!body) return empty
  let v: unknown
  try {
    v = JSON.parse(body)
  } catch {
    return empty
  }
  if (!v || typeof v !== 'object') return empty
  const obj = v as Record<string, unknown>
  const msgs = Array.isArray(obj.messages) ? obj.messages : []
  let system = ''
  const messages: MsgView[] = []
  for (const m of msgs) {
    if (!m || typeof m !== 'object') continue
    const rec = m as Record<string, unknown>
    const role = String(rec.role ?? '')
    const text = textOf(rec.content)
    if (role === 'system') system = system ? system + '\n\n' + text : text
    else {
      const unwrapped = parseObject(text)
      // Задача стадии приходит как {"input": {...}} — показываем вложенный объект.
      const input = unwrapped && unwrapped.input && typeof unwrapped.input === 'object'
        ? (unwrapped.input as Record<string, unknown>)
        : unwrapped
      const resultJson = role === 'tool' ? tryParseAny(text) : null
      messages.push({
        role,
        name: String(rec.name ?? rec.tool_call_id ?? ''),
        toolCallId: role === 'tool' ? String(rec.tool_call_id ?? '') : '',
        text,
        input,
        resultJson,
        toolCalls: role === 'assistant' ? toolCallsOf(rec) : [],
      })
    }
  }
  const tools: ToolDef[] = []
  if (Array.isArray(obj.tools)) {
    for (const t of obj.tools) {
      if (!t || typeof t !== 'object') continue
      const fn = (t as Record<string, unknown>).function as Record<string, unknown> | undefined
      if (fn) tools.push({ name: String(fn.name ?? ''), description: String(fn.description ?? '') })
    }
  }
  return { system, messages, tools, parsed: msgs.length > 0 }
}

function tryParseAny(text: string): unknown | null {
  const t = text.trim()
  if (!t.startsWith('{') && !t.startsWith('[')) return null
  try {
    return JSON.parse(t)
  } catch {
    return null
  }
}

/** Разбирает response_body: текст ответа, вызовы инструментов и статистику. */
export function parseResponse(body: string): ResponseView {
  const empty: ResponseView = {
    content: '', reasoning: '', contentJson: null, toolCalls: [], finishReason: '', usage: null, parsed: false,
  }
  if (!body) return empty
  let v: unknown
  try {
    v = JSON.parse(body)
  } catch {
    return { ...empty, content: body }
  }
  if (!v || typeof v !== 'object') return empty
  const obj = v as Record<string, unknown>
  const choices = Array.isArray(obj.choices) ? obj.choices : []
  const first = choices[0] as Record<string, unknown> | undefined
  const msg = (first?.message ?? null) as Record<string, unknown> | null
  const content = msg ? textOf(msg.content) : ''
  const reasoning = msg
    ? (typeof msg.reasoning_content === 'string' ? msg.reasoning_content : typeof msg.reasoning === 'string' ? msg.reasoning : '')
    : ''
  const toolCalls: ToolCallView[] = msg ? toolCallsOf(msg) : []
  let usage: ResponseView['usage'] = null
  if (obj.usage && typeof obj.usage === 'object') {
    const u = obj.usage as Record<string, unknown>
    usage = {
      prompt: Number(u.prompt_tokens ?? 0),
      completion: Number(u.completion_tokens ?? 0),
      total: Number(u.total_tokens ?? 0),
    }
  }
  return {
    content,
    reasoning,
    contentJson: tryParseAny(content),
    toolCalls,
    finishReason: String(first?.finish_reason ?? ''),
    usage,
    parsed: true,
  }
}

// ── Рекурсивное читаемое дерево ──────────────────────────────────────────────

// Понятные подписи для известных полей задач и ответов. Неизвестные ключи
// показываются как есть, поэтому словарь — только улучшение, не требование.
const INPUT_LABELS: Record<string, string> = {
  source: 'Источник (сообщение игрока)',
  context: 'Контекст',
  question: 'Вопрос',
  date: 'Игровая дата',
  cutoff: 'Дата отсечения',
  evidence: 'Свидетельства (события, документы)',
  state: 'Состояние мира (факты)',
  places: 'Объекты и места',
  aliases: 'Справочник сущностей и псевдонимов',
  entities: 'Сущности',
  keys: 'Ключи сущностей',
  facts: 'Факты',
  A: 'Сторона A',
  B: 'Сторона B',
  party_a: 'Игрок стороны A',
  party_b: 'Игрок стороны B',
  brief_a: 'Заявка стороны A',
  brief_b: 'Заявка стороны B',
  pools_a: 'Пулы стороны A',
  pools_b: 'Пулы стороны B',
  pools: 'Пулы юнитов',
  overrides: 'Уточнения ведущего',
  unknown: 'Неопределённые источники',
  sides_without_orders: 'Стороны без приказов',
  manual_state: 'Ручное состояние',
  country: 'Страна',
  profile: 'Профиль НПС',
  recent: 'Недавние события',
  options: 'Варианты',
  option: 'Выбранный вариант',
  restricted: 'Ограничения',
  candidate: 'Кандидат на проверку',
  task: 'Задача',
  text: 'Текст',
  id: 'Идентификатор',
  refs: 'Ссылки на события',
}

const OUTPUT_LABELS: Record<string, string> = {
  effects: 'Извлечённые события',
  unresolved: 'Неразобранные места',
  summary: 'Итог',
  sides: 'Разбор сторон',
  damage: 'Ущерб',
  changes: 'Территориальные изменения',
  caveats: 'Допущения',
  outcome: 'Исход',
  verdict: 'Вердикт',
  issues: 'Замечания',
  status: 'Статус',
  answer: 'Ответ',
  refs: 'Ссылки на события',
  assumptions: 'Предположения',
  actions: 'Действия НПС',
  order: 'Приказ',
  name: 'Имя',
  text: 'Текст',
  opinion: 'Мнение',
  goals: 'Цели',
  met: 'Выполнено',
  failed: 'Сорвано',
  breakthroughs: 'Прорывы',
  owner: 'Владелец',
  min: 'Минимум',
  max: 'Максимум',
  unit: 'Единица',
  basis: 'Основание оценки',
  source: 'Источник оценки',
  control: 'Контроль',
  defense: 'Оборона',
  personnel: 'Личный состав',
  policy: 'Действия и решения',
  operational_aircraft: 'Авиация',
  location: 'Позиция',
  readiness: 'Готовность',
  stage: 'Стадия',
  promised_by: 'Обещано к',
  parties: 'Участники',
  prime_minister: 'Премьер-министр',
  place: 'Место',
}

// Тяжёлые справочники: показываются сворачиваемыми секциями.
const HEAVY_KEYS = new Set([
  'aliases', 'entities', 'places', 'facts', 'keys', 'state', 'pools',
  'pools_a', 'pools_b', 'evidence', 'recent', 'context_keys',
])

/** Человеческая подпись ключа эффекта разбора; неизвестный ключ — как есть. */
export function effectKeyLabel(key: string): string {
  return OUTPUT_LABELS[key] ?? key
}

// Порядок показа полей задачи: источник и вопрос — первыми.
const INPUT_ORDER = [
  'source', 'question', 'date', 'cutoff', 'A', 'B', 'brief_a', 'brief_b',
  'party_a', 'party_b', 'task', 'candidate', 'option', 'country',
]

export type FieldNode =
  | { kind: 'text'; key: string; label: string; text: string; strong: boolean }
  | { kind: 'group'; key: string; label: string; summary: string; children: FieldNode[]; collapsible: boolean }
  | { kind: 'list'; key: string; label: string; items: FieldNode[] }

function labelFor(key: string, out: boolean): string {
  return (out ? OUTPUT_LABELS[key] : undefined) ?? INPUT_LABELS[key] ?? key
}

function isHeavy(key: string): boolean {
  return HEAVY_KEYS.has(key)
}

/** Короткая строка-описание объекта: первые скалярные поля. */
function shortSummary(obj: Record<string, unknown>, out: boolean): string {
  const parts: string[] = []
  for (const [k, v] of Object.entries(obj)) {
    if (v == null || typeof v === 'object') continue
    const s = String(v)
    if (!s) continue
    parts.push(`${labelFor(k, out)}: ${s.length > 60 ? s.slice(0, 60) + '…' : s}`)
    if (parts.length >= 3) break
  }
  return parts.join(' · ') || '(пусто)'
}

/** Короткое описание одного эффекта извлечения. */
function effectSummary(e: Record<string, unknown>): string {
  const subject = e.subject != null ? String(e.subject) : '?'
  const key = labelFor(String(e.key ?? ''), true)
  const op = String(e.op ?? '')
  const value = e.value != null ? String(e.value) : ''
  const mid = value ? `${op === 'set' ? '→' : op} ${value}` : op
  return `${subject}: ${key}${mid ? ' ' + mid : ''}`
}

/** Рекурсивно разбирает вложенный объект в дерево понятных полей. */
export function buildNodes(obj: Record<string, unknown>, out = false): FieldNode[] {
  const keys = Object.keys(obj)
  const sorted = out
    ? keys
    : keys.slice().sort((a, b) => {
        const ia = INPUT_ORDER.indexOf(a), ib = INPUT_ORDER.indexOf(b)
        const ha = isHeavy(a) ? 1 : 0, hb = isHeavy(b) ? 1 : 0
        if (ha !== hb) return ha - hb
        if (ia !== ib) return (ia < 0 ? 999 : ia) - (ib < 0 ? 999 : ib)
        return 0
      })
  return sorted.map((key) => buildValue(key, obj[key], out))
}

function buildValue(key: string, value: unknown, out: boolean): FieldNode {
  const label = labelFor(key, out)
  if (value == null || typeof value !== 'object') {
    return { kind: 'text', key, label, text: String(value ?? ''), strong: false }
  }
  if (Array.isArray(value)) {
    return { kind: 'list', key, label, items: buildListItems(value, key, out) }
  }
  const children = buildNodes(value as Record<string, unknown>, out)
  return {
    kind: 'group', key, label,
    summary: shortSummary(value as Record<string, unknown>, out),
    children,
    collapsible: isHeavy(key),
  }
}

function buildListItems(items: unknown[], key: string, out: boolean): FieldNode[] {
  return items.map((item, i) => {
    const label = `${labelFor(key, out)} ${i + 1}`
    if (item == null || typeof item !== 'object') {
      return { kind: 'text', key, label, text: String(item ?? ''), strong: false }
    }
    if (Array.isArray(item)) {
      return { kind: 'list', key, label, items: buildListItems(item, key, out) }
    }
    const rec = item as Record<string, unknown>
    const summary = key === 'effects' ? effectSummary(rec) : shortSummary(rec, out)
    return {
      kind: 'group', key, label: `${label}: ${summary}`,
      summary, children: buildNodes(rec, out), collapsible: false,
    }
  })
}

/** Поля задачи (input стадии): source.text — первым и выделенным. */
export function buildInputNodes(input: Record<string, unknown>): FieldNode[] {
  const rest = buildNodes(input)
  const src = input.source
  if (src == null || typeof src !== 'object' || Array.isArray(src)) return rest
  const rec = src as Record<string, unknown>
  const nodes: FieldNode[] = []
  if (rec.text != null) {
    nodes.push({ kind: 'text', key: 'source', label: 'Источник — текст сообщения', text: String(rec.text), strong: true })
  }
  for (const [k, v] of Object.entries(rec)) {
    if (k === 'text') continue
    nodes.push(buildValue(k, v, false))
  }
  return [...nodes, ...rest.filter((n) => n.key !== 'source')]
}

/** Поля ответа модели (распознанный JSON). */
export function buildOutputNodes(json: Record<string, unknown>): FieldNode[] {
  return buildNodes(json, true)
}

/** Поля результата инструмента (role=tool) или аргументов вызова. */
export function buildToolNodes(json: unknown): FieldNode[] {
  if (Array.isArray(json)) {
    return [{ kind: 'list', key: 'items', label: 'Значения', items: buildListItems(json, 'items', false) }]
  }
  if (!json || typeof json !== 'object') return []
  return buildNodes(json as Record<string, unknown>)
}

/** Краткая однострочная сводка аргументов вызова для строки ленты. */
export function argsPreview(json: unknown | null): string {
  if (json == null || typeof json !== 'object' || Array.isArray(json)) return ''
  return shortSummary(json as Record<string, unknown>, false)
}

/** Один шаг инструмента для показа: имя и аргументы. */
export function toolSummary(c: ToolCallView): string {
  return c.name + (c.args && c.args !== '{}' ? ` (${c.args})` : ' ()')
}
