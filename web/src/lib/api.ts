// API client: session cookie auth, CSRF header on mutations, SSE progress.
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
  me: () => request<{ login: string; csrf?: string }>('GET', '/api/me'),
  login: async (login: string, password: string) => {
    const out = await request<{ login: string; csrf: string }>('POST', '/api/login', { login, password })
    csrf = out.csrf
    return out
  },
  logout: () => request<{ ok: boolean }>('POST', '/api/logout'),
  overview: () => request<Overview>('GET', '/api/overview'),
  events: (f: { country?: string; query?: string; from?: string; to?: string; limit?: number }) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(f)) if (v) q.set(k, String(v))
    return request<{ events: EventRow[] }>('GET', `/api/events?${q}`)
  },
  addEvent: (e: AddEventRequest) => request('POST', '/api/events', e),
  countries: () => request<{ countries: Country[] }>('GET', '/api/countries'),
  assignCountry: (code: string, player: number) =>
    request('POST', `/api/countries/${encodeURIComponent(code)}/assign`, { player }),
  setCountryActive: (code: string, active: boolean) =>
    request('POST', `/api/countries/${encodeURIComponent(code)}/active`, { active }),
  setNPC: (code: string, enabled: boolean) =>
    request('POST', `/api/countries/${encodeURIComponent(code)}/npc`, { enabled }),
  players: () => request<Players>('GET', '/api/players'),
  setTag: (tag: string, country: string, player: number) => request('POST', '/api/players/tag', { tag, country, player }),
  fetchTagHints: (authors: number[] = []) => request<{ hints: { author: number; tag?: string; error?: string }[] }>('POST', '/api/players/fetch-tags', { authors }),
  suggestTags: () => request<{ suggestions: Suggestion[] }>('POST', '/api/players/suggest'),
  knowledge: (country: string, query: string, day?: string) => {
    const q = new URLSearchParams()
    if (country) q.set('country', country)
    if (query) q.set('query', query)
    if (day) q.set('day', day)
    return request<KnowledgePage>('GET', `/api/knowledge?${q}`)
  },
  sandboxBattle: (req: SandboxRequest) => request<SandboxResult>('POST', '/api/battle/sandbox', req),
  importUpload: async (file: File, boundaries: string, selected: number[]) => {
    const form = new FormData()
    form.append('file', file)
    if (boundaries) form.append('boundaries', boundaries)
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
  journal: () => request<{ events: EventRow[] }>('GET', '/api/journal'),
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
}
export interface Country {
  code: string
  title: string
  player_id: number
  npc_order: number | null
  active: boolean
  npc_enabled: boolean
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
export interface AddEventRequest { country: string; day: string; text: string; source: string }
export interface SandboxRequest {
  party_a: string
  party_b: string
  brief_a: string
  brief_b: string
  pools_a: string
  pools_b: string
  use_current_day: boolean
  manual_state: string
}
export interface SandboxResult { result: unknown; cost: number | null; error?: string }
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
