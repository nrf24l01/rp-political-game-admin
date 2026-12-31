// API client: session cookie auth, CSRF header on mutations, SSE progress.
// CSRF token restored from /api/me after a page reload; every mutation
// carries it. Cleared on logout.
let csrf = ''

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {}
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  if (method !== 'GET') headers['X-CSRF-Token'] = csrf
  const res = await fetch(path, {
    method,
    headers,
    credentials: 'same-origin',
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) throw new ApiError(res.status, data.error ?? 'ошибка запроса')
  return data as T
}

export const api = {
  me: async () => {
    const out = await request<{ login: string; csrf?: string }>('GET', '/api/me')
    // A live sessioncookie survives F5: restore the CSRF so mutations (and
    // logout itself) keep working without a re-login.
    if (out.csrf) csrf = out.csrf
    return out
  },
  login: async (login: string, password: string) => {
    const out = await request<{ login: string; csrf: string }>('POST', '/api/login', { login, password })
    csrf = out.csrf
    return out
  },
  logout: async () => {
    const out = await request<{ ok: boolean }>('POST', '/api/logout')
    csrf = ''
    return out
  },
  overview: () => request<Overview>('GET', '/api/overview'),
  events: (f: { countries?: string[]; country?: string; query?: string; from?: string; to?: string; limit?: number; msg_id?: number }) => {
    const q = new URLSearchParams()
    if (f.countries?.length) q.set('countries', f.countries.join(','))
    for (const [k, v] of Object.entries(f)) if (v && k !== 'countries') q.set(k, String(v))
    return request<{ events: EventRow[] }>('GET', `/api/events?${q}`)
  },
  parseStatus: () => request<ParseStatus>('GET', '/api/parse-status'),
  setNPCList: (list: string) => request<{ count: number }>('POST', '/api/countries/npc-list', { list }),
  npcList: () => request<{ list: string }>('GET', '/api/countries/npc-list'),
  addEvent: (e: AddEventRequest) => request('POST', '/api/events', e),
  retryExtract: (e: { msg_id: number; rev: number }) =>
    request<{ ok: boolean }>('POST', '/api/events/retry-extract', e),
  eventAction: (e: EventActionRequest) =>
    request<{ ok: boolean }>('POST', '/api/events/action', e),
  countries: () => request<{ countries: Country[] }>('GET', '/api/countries'),
  countryTitles: () => request<{ titles: CountryTitle[] }>('GET', '/api/countries/titles'),
  addCountryTitle: (title: string) => request<{ code: string }>('POST', '/api/countries/titles', { title }),
  renameCountryTitle: (code: string, title: string) => request('POST', `/api/country-titles/${encodeURIComponent(code)}`, { title }),
deleteCountryTitle: (code: string) => request('DELETE', `/api/country-titles/${encodeURIComponent(code)}`),
  releaseCountry: (code: string) =>
    request<{ code: string; former_player: number; released: boolean }>(
      'POST', `/api/countries/${encodeURIComponent(code)}/release`)
,  assignCountry: (code: string, player: number) =>
    request('POST', `/api/countries/${encodeURIComponent(code)}/assign`, { player }),
  setCountryActive: (code: string, active: boolean) =>
    request('POST', `/api/countries/${encodeURIComponent(code)}/active`, { active }),
  setNPC: (code: string, enabled: boolean) =>
    request('POST', `/api/countries/${encodeURIComponent(code)}/npc`, { enabled }),
  players: () => request<Players>('GET', '/api/players'),
  setTag: (tag: string, country: string, player: number) => request('POST', '/api/players/tag', { tag, country, player }),
  fetchTagHints: (authors: number[] = []) => request<{ hints: { author: number; tag?: string; error?: string }[] }>('POST', '/api/players/fetch-tags', { authors }),
  suggestTags: () => request<{ suggestions: Suggestion[] }>('POST', '/api/players/suggest'),
  resolveUnknownTag: (tag: string, author: number, texts: string[] = []) =>
    request<{ tag: string; code?: string; known: boolean; pending?: boolean; reason?: string }>(
      'POST', '/api/players/resolve-tag', { tag, author, texts }),
  knowledge: (country: string, query: string, day?: string) => {
    const q = new URLSearchParams()
    if (country) q.set('country', country)
    if (query) q.set('query', query)
    if (day) q.set('day', day)
    return request<KnowledgePage>('GET', `/api/knowledge?${q}`)
  },
  sandboxBattle: (req: SandboxRequest) => request<SandboxResult>('POST', '/api/battle/sandbox', req),
  wars: () => request<{ wars: WarRow[] }>('GET', '/api/wars'),
  war: (thread: number) => request<WarDetail>('GET', `/api/wars/${thread}`),
  warCalculate: (thread: number) =>
    request<{ ok: boolean; status: string }>('POST', `/api/wars/${thread}/calculate`),
  importUpload: async (file: File, boundaries: string, topic: string, selected: number[]) => {
    const form = new FormData()
    form.append('file', file)
    if (boundaries) form.append('boundaries', boundaries)
    if (topic) form.append('topic', topic)
    if (selected.length) form.append('selected', selected.join(','))
    const res = await fetch('/api/import/upload', { method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': csrf }, body: form })
    const data = await res.json().catch(() => ({}))
    if (!res.ok) throw new ApiError(res.status, data.error ?? 'ошибка загрузки')
    return data as ImportPreview
  },
  importState: () => request<ImportState>('GET', '/api/import'),
  importStart: () => request('POST', '/api/import/start'),
  importPause: () => request('POST', '/api/import/pause'),
  importResume: () => request('POST', '/api/import/resume'),
  stats: () => request<Record<string, number>>('GET', '/api/stats'),
  llmCalls: (f: LLMCallFilter) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(f)) if (v) q.set(k, String(v))
    return request<{ calls: LLMCallRow[] }>('GET', `/api/llmcalls?${q}`)
  },
  llmCall: (id: string) => request<LLMCallFull>('GET', `/api/llmcalls/${encodeURIComponent(id)}`),
  journal: () => request<{ events: EventRow[] }>('GET', '/api/journal'),
  knowledgeEffects: (f: {
    country?: string; key?: string; from?: string; to?: string
    query?: string; unresolved?: boolean; limit?: number; offset?: number
  }) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(f)) {
      // unresolved accepts only "1" on the backend, never "true".
      if (v && k !== 'unresolved') q.set(k, String(v))
    }
    if (f.unresolved) q.set('unresolved', '1')
    return request<KnowledgeEffectsPage>('GET', `/api/knowledge-effects?${q}`)
  },
  knowledgeFix: (req: KnowledgeChange) =>
    request<{ ok: boolean }>('POST', '/api/knowledge-effects/fix', req),
  knowledgeDeleteFact: (req: KnowledgeChange) =>
    request<{ ok: boolean }>('POST', '/api/knowledge-effects/delete', req),
}

// Types mirror the Go DTOs.
export interface EventRow {
  msg_id: number
  rev: number
  day: string
  posted_at: string
  country: string
  origin: string
  body: string
  author_id: number
  sender_tag: string
  affected: string
  extract_failed: boolean
  version: number
  processing: boolean
  extract_error?: string
  effects: Effect[]
  unresolved: string[]
}
// One accepted extraction of the event's parse.
export interface Effect {
  subject: string
  key: string
  op: string
  value: string
}
// One of the three actions on a stored event; day/body optional per action.
export interface EventActionRequest {
  action: 'edit' | 'delete' | 'reprocess'
  msg_id: number
  rev: number
  version: number
  day?: string
  body?: string
}
export interface ParseStatus {
  posts: Record<string, string>
  pending: number
  active: number
  done: number
  failed: number
  total: number
}
export interface Country {
  code: string
  title: string
  player_id: number
  npc_order: number | null
  active: boolean
  npc_enabled: boolean
}
export interface CountryTitle {
  code: string
  title: string
  aliases: string[]
  legacy: boolean
}
export interface Player {
  author: number
  tag: string
  posts: number
  last_seen: string
  bound: boolean
  countries: number
}
export interface Binding { tag: string; country: string; player: number }
export interface Suggestion { tag: string; country: string; confidence: number; reason: string }
export interface Overview { day: string; countries: Country[]; counts: Record<string, number> }
export interface Players {
  countries: Country[]
  authors: Player[]
  bindings: Binding[]
  conflicts: Binding[]
}
export interface AddEventRequest { country: string; countries?: string[]; day: string; text: string; source: string }
export interface SandboxRequest {
  party_a: string
  party_b: string
  brief_a: string
  brief_b: string
  use_current_day: boolean
}
export interface SandboxResult { result: unknown; cost: number | null; error?: string }

// Read-only wars view types (mirror the Go DTOs).
export interface WarRow {
  thread: number
  title: string
  no: number
  round: number
  party_a: string
  party_b: string
  status: string
  calc_day?: string
  calc_status?: string
  result?: string
}
export interface WarInput {
  side: string
  body: string
  day: string
  msg: number
  rev: number
  part: number
  round: number
  country?: string
  effects: Effect[]
  unresolved: string[]
}
export interface WarDetail extends WarRow {
  decision?: string
  decision_hidden?: boolean
  game_day: string
  inputs: WarInput[]
  frozen: WarInput[]
  calc?: Record<string, unknown>
  raw_calc?: string
}
export interface ImportPreview {
  batch_id: string
  parsed: number
  fresh: number
  duplicate: number
  in_topic: number
  authors: { author: number; ref: string; messages: number }[]
}
export interface ImportState { id?: string; status: string; total: number; done: number; error?: string }
export interface FactView {
  subject: string
  key: string
  value: string
  ref: string
  since: string
  until: string
  status: string
}
export interface SourceView {
  id: string
  text: string
  date?: string
  country?: string
  author?: number
  author_tag?: string
}
export interface KnowledgePage {
  day: string
  snapshot: number
  facts: FactView[]
  sources: SourceView[]
}
export interface LLMCallFilter {
  from?: string
  to?: string
  stage?: string
  task?: string
  status?: string
  /** Все попытки и вызовы инструментов одной задачи. */
  trace_id?: string
  limit?: number
  offset?: number
}
export interface LLMCallRow {
  attempt_id: string
  started_at: string
  model: string
  stage: string
  task: string
  status: string
  http_status: number
  tokens_in: number
  tokens_out: number
  cost_usd: number | null
  duration_ms: number
  error?: string
  /** Идентификатор задачи (хода модели), связывающей вызовы. */
  trace_id?: string
  /** Задан только у записей реальных вызовов инструментов. */
  tool_call_id?: string
  tool_name?: string
  /** HTTP-попытка модели, к которой относится вызов инструмента. */
  parent_attempt_id?: string
  /** Состояние вызова инструмента: running / done / error. */
  job_status?: string
  /** Связанное событие хроники, если известно. */
  msg_id?: number
}
export interface LLMCallFull extends LLMCallRow {
  request_body: string
  response_body: string
  finished_at?: string
}
// One extracted fact: the raw strings come straight from the model.
export interface KnowledgeEffect {
  subject: string
  key: string
  op: string
  value: string
  quote: string
  at?: string
}
// One public revision with its extract: effects and unresolved fragments
// may both be absent (null), e.g. a report that produced nothing.
export interface KnowledgeEffectRow {
  Msg: number
  Rev: number
  Generation: number
  Day: string
  Country: string
  Origin: string
  Body: string
  Effects: KnowledgeEffect[] | null
  Unresolved: string[] | null
}
export interface KnowledgeEffectsPage {
  effects: KnowledgeEffectRow[]
  version: number
}
// Optimistic change of one effect: version/Generation pin the state the host
// saw; quote pins the exact effect when several share subject and key.
export interface KnowledgeChange {
  msg_id: number
  rev: number
  generation: number
  version: number
  /** 0-based index of the effect in the original extract. */
  index: number
  subject: string
  key: string
  op: string
  value: string
  quote: string
  new_quote: string
}
