<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { api, type LLMCallRow, type LLMCallFull } from '../lib/api'
import {
  parseRequest, parseResponse, buildInputNodes, buildOutputNodes,
  type FieldNode, type RequestView, type ResponseView,
} from '../lib/llmlog'
import {
  buildTimeline, runTools, runTitle, needsBody, runJobStatusText,
  type TimelineRun, type TimelineStep, type ToolStep,
} from '../lib/agentTimeline'
import FieldList from '../components/llmlog/FieldList.vue'
import RawJson from '../components/llmlog/RawJson.vue'
import CopyBtn from '../components/llmlog/CopyBtn.vue'
import ToolStepRow from '../components/llmlog/ToolStepRow.vue'

// Сервер ограничивает limit двумястами: страницы трассы и списка — по 200.
const PAGE = 200
const MAX_PAGES = 25
const FILTER_KEY = 'llmlog-filters-v1'

const listRows = ref<LLMCallRow[]>([])
/** Строки открытого запуска (все попытки и вызовы инструментов по trace_id). */
const feedRows = ref<LLMCallRow[] | null>(null)
const fulls = ref<Record<string, LLMCallFull>>({})
const fullErrors = ref<Record<string, string>>({})
const loading = ref(false)
const error = ref('')
const loadError = ref('')
const stage = ref('')
const task = ref('')
const status = ref('')
const from = ref('')
const to = ref('')
const offset = ref(0)
const selectedKey = ref('')
/** Раскрытые шаги инструментов: ключи «попытка:вызов» переживают обновление. */
const expanded = reactive(new Set<string>())

// Sequence guard: устаревшие ответы гонок openRun/refresh/детали игнорируются.
let seq = 0
// Отдельный счётчик списка (фильтры/пагинация), чтобы refresh запуска
// не отменял его in-flight загрузки.
let listSeq = 0
let timer: ReturnType<typeof setInterval> | undefined

onMounted(() => {
  try {
    const saved = JSON.parse(localStorage.getItem(FILTER_KEY) ?? '{}') as Record<string, string>
    if (saved.stage) stage.value = saved.stage
    if (saved.task) task.value = saved.task
    if (saved.status) status.value = saved.status
    if (saved.from) from.value = saved.from
    if (saved.to) to.value = saved.to
  } catch { /* фильтры не обязательны */ }
  void load()
  timer = setInterval(() => void refresh(), 15000)
})
onBeforeUnmount(() => {
  seq++ // останавливаем все незавершённые загрузки
  listSeq++
  if (timer) clearInterval(timer)
})

watch([stage, task, status, from, to], () => {
  try {
    localStorage.setItem(FILTER_KEY, JSON.stringify({
      stage: stage.value, task: task.value, status: status.value, from: from.value, to: to.value,
    }))
  } catch { /* ignore */ }
})

async function load(silent = false) {
  // Отдельный счётчик списка: refresh/openRun не отменяют загрузку фильтров и страниц.
  const my = ++listSeq
  if (!silent) loading.value = true
  try {
    const out = await api.llmCalls({
      stage: stage.value, task: task.value, status: status.value,
      from: from.value ? new Date(from.value).toISOString() : '',
      to: to.value ? new Date(to.value).toISOString() : '',
      offset: offset.value, limit: PAGE,
    })
    if (listSeq !== my) return
    listRows.value = out.calls
    error.value = ''
  } catch (e) {
    if (listSeq !== my) return
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    if (listSeq === my) loading.value = false
  }
}

/** Все строки трассы, постранично по 200. Возвращает null, если гонка устарела. */
async function loadTrace(traceId: string, my: number): Promise<LLMCallRow[] | null> {
  const all: LLMCallRow[] = []
  for (let page = 0; page < MAX_PAGES; page++) {
    let calls: LLMCallRow[]
    try {
      const out = await api.llmCalls({ trace_id: traceId, limit: PAGE, offset: page * PAGE })
      calls = out.calls
    } catch (e) {
      if (seq !== my) return null
      loadError.value = e instanceof Error ? e.message : 'ошибка'
      return all.length ? all : null
    }
    if (seq !== my) return null
    all.push(...calls)
    if (calls.length < PAGE) break
  }
  return all
}

async function fetchFull(id: string, force = false, my = seq) {
  if (!force && fulls.value[id]) return
  try {
    const f = await api.llmCall(id)
    if (seq !== my) return
    fulls.value = { ...fulls.value, [id]: f }
    const errs = { ...fullErrors.value }
    delete errs[id]
    fullErrors.value = errs
  } catch (e) {
    if (seq !== my) return
    fullErrors.value = { ...fullErrors.value, [id]: e instanceof Error ? e.message : 'ошибка' }
  }
}

/** Тела попыток и раскрытых вызовов открытого запуска; обновляются только
     изменившиеся: без кэша, активные или перешедшие incomplete→финал. */
async function refreshRun(my: number) {
  const run = currentRun.value
  if (!run) return
  for (const s of run.steps) {
    if (needsBody(s.row, fulls.value[s.row.attempt_id])) {
      await fetchFull(s.row.attempt_id, true, my)
    }
    for (const rec of s.toolRecords) {
      // Тела раскрытых вызовов: догрузка и переход incomplete→финал.
      if (expanded.has(s.row.attempt_id + ':' + (rec.tool_call_id ?? '')) && needsBody(rec, fulls.value[rec.attempt_id])) {
        await fetchFull(rec.attempt_id, true, my)
      }
    }
  }
}

// ── Запуски ──────────────────────────────────────────────────────────────────

const listRuns = computed(() => buildTimeline(listRows.value))
const feedRuns = computed(() => buildTimeline(feedRows.value ?? listRows.value))
const currentRun = computed(() => feedRuns.value.find((r) => r.key === selectedKey.value) ?? null)

/** Чужие тела не держим: после смены запуска остаются только его попытки. */
function pruneFulls() {
  const keep = new Set((feedRows.value ?? listRows.value).map((r) => r.attempt_id))
  const next: Record<string, LLMCallFull> = {}
  for (const [id, f] of Object.entries(fulls.value)) if (keep.has(id)) next[id] = f
  fulls.value = next
  const errs: Record<string, string> = {}
  for (const [id, msg] of Object.entries(fullErrors.value)) if (keep.has(id)) errs[id] = msg
  fullErrors.value = errs
}

async function openRun(run: TimelineRun) {
  const my = ++seq
  selectedKey.value = run.key
  feedRows.value = null // старый→новый: лента сбрасывается до загрузки трассы
  expanded.clear()
  loadError.value = ''
  if (run.traceId) {
    const rows = await loadTrace(run.traceId, my)
    if (seq !== my) return
    feedRows.value = rows
  }
  pruneFulls()
  if (seq === my) await refreshRun(my)
}

function closeRun() {
  seq++
  selectedKey.value = ''
  feedRows.value = null
  expanded.clear()
  pruneFulls()
}

/** Тихое обновление: позиция чтения и раскрытые строки сохраняются,
     неизменённые тела повторно не скачиваются. */
async function refresh() {
  const my = ++seq
  await load(true) // список на своём счётчике, запуск — на seq
  if (seq !== my) return
  const run = currentRun.value
  if (run?.traceId) {
    const rows = await loadTrace(run.traceId, my)
    if (seq !== my || !rows) return
    feedRows.value = rows
  }
  if (seq === my) await refreshRun(my)
}

function retryFull(id: string) {
  void fetchFull(id, true, seq)
}

function toggleTool(step: TimelineStep, tool: ToolStep) {
  const key = step.row.attempt_id + ':' + tool.id
  if (expanded.has(key)) expanded.delete(key)
  else {
    expanded.add(key)
    // Тело записи: при повторном раскрытии проверяем, не устарел ли кэш
    // (переход incomplete→финал), финальные не перекачиваем.
    if (tool.record && needsBody(tool.record, fulls.value[tool.record.attempt_id])) {
      void fetchFull(tool.record.attempt_id, true)
    }
  }
}

// ── Разбор открытого запуска ────────────────────────────────────────────────

const toolsByStep = computed<Map<string, ToolStep[]>>(() => {
  if (!currentRun.value) return new Map()
  return runTools(currentRun.value, Object.fromEntries(Object.entries(fulls.value)))
})

function stepTools(s: TimelineStep): ToolStep[] {
  return toolsByStep.value.get(s.row.attempt_id) ?? []
}
function stepFull(s: TimelineStep) {
  return fulls.value[s.row.attempt_id] ?? null
}
const parsed = computed<Record<string, { req: RequestView; resp: ResponseView }>>(() => {
  const out: Record<string, { req: RequestView; resp: ResponseView }> = {}
  for (const s of currentRun.value?.steps ?? []) {
    const f = fulls.value[s.row.attempt_id]
    if (f) out[s.row.attempt_id] = { req: parseRequest(f.request_body), resp: parseResponse(f.response_body) }
  }
  return out
})
function stepParsed(s: TimelineStep) {
  return parsed.value[s.row.attempt_id] ?? null
}

/** Исходное сообщение и задача: первое user-сообщение первой попытки.
     Цитируется только текст: source.text, короткое текстовое поле
     структурированного input или простой user-текст — но не JSON. */
const source = computed(() => {
  const run = currentRun.value
  if (!run) return null
  for (const s of run.steps) {
    const p = stepParsed(s)
    const taskMsg = p?.req.messages.find((m) => m.role === 'user')
    if (!taskMsg) continue
    const QUOTE_KEYS = ['question', 'task', 'text', 'option', 'candidate']
    let quote = ''
    let nodes: FieldNode[] = []
    if (taskMsg.input) {
      nodes = buildInputNodes(taskMsg.input)
      const src = taskMsg.input.source
      if (src && typeof src === 'object' && !Array.isArray(src) && 'text' in src) {
        quote = String((src as Record<string, unknown>).text)
      } else {
        // Структурированный input без source: короткое текстовое поле, не JSON.
        for (const key of QUOTE_KEYS) {
          const v = taskMsg.input[key]
          if (typeof v === 'string' && v.trim() && v.length <= 300) {
            quote = v
            break
          }
        }
      }
    } else {
      quote = taskMsg.text
    }
    if (!quote && !nodes.length) continue
    return { quote, nodes }
  }
  return null
})

function answerNodes(s: TimelineStep): FieldNode[] {
  const p = stepParsed(s)
  const j = p?.resp.contentJson
  return j && typeof j === 'object' && !Array.isArray(j) ? buildOutputNodes(j as Record<string, unknown>) : []
}

// ── Оформление ───────────────────────────────────────────────────────────────

const STAGE_TASKS: Record<string, string> = {
  event_date: 'Нормализация даты события',
  extract: 'Извлечение событий из сообщения игрока',
  npc_plan: 'Планирование действий НПС',
  npc_select: 'Выбор варианта поведения НПС',
  npc_write: 'Написание приказа НПС',
  battle: 'Арбитраж боя',
  answer: 'Ответ на вопрос ведущего',
  review: 'Проверка черновика',
  tagsuggest: 'Подсказка привязки тега',
}
const STAGE_SHORT: Record<string, string> = {
  event_date: 'Дата события', extract: 'Извлечение', npc_plan: 'План НПС',
  npc_select: 'Выбор НПС', npc_write: 'Приказ НПС', battle: 'Бой',
  answer: 'Ответ', review: 'Проверка', tagsuggest: 'Тег',
}

function fmtTime(iso: string) {
  return new Date(iso).toLocaleTimeString('ru')
}
function fmtDur(ms: number) {
  return ms >= 1000 ? (ms / 1000).toFixed(1) + ' с' : ms + ' мс'
}
function fmtCost(usd: number | null) {
  return usd != null ? '$' + usd.toFixed(4) : '—'
}
function runMeta(run: TimelineRun) {
  const rows = run.steps.flatMap((s) => [s.row, ...s.toolRecords])
  const tin = rows.reduce((a, r) => a + (r.tokens_in || 0), 0)
  const tout = rows.reduce((a, r) => a + (r.tokens_out || 0), 0)
  const models = [...new Set(rows.map((r) => r.model).filter(Boolean))]
  // Стоимость только из реально заданных значений: нет данных — «—».
  const costRows = rows.filter((r) => r.cost_usd != null)
  const cost = costRows.length
    ? costRows.reduce((a, r) => a + (r.cost_usd ?? 0), 0)
    : null
  const dur = rows.reduce((a, r) => a + (r.duration_ms || 0), 0)
  return { tin, tout, cost, dur, model: models.join(', ') }
}
function runStatusText(run: TimelineRun) {
  return run.status === 'error' ? 'Ошибка' : run.status === 'running' ? 'Выполняется'
    : run.status === 'incomplete' ? 'Незавершено' : 'Завершено'
}
function runDot(run: TimelineRun) {
  return run.status === 'error' ? 'altl-dot-err' : run.status === 'running' ? 'altl-dot-run'
    : run.status === 'incomplete' ? 'altl-dot-miss' : 'altl-dot-ok'
}
function toolKey(s: TimelineStep, t: ToolStep) {
  return s.row.attempt_id + ':' + t.id
}
function toolDot(t: ToolStep) {
  return t.status === 'error' ? 'altl-dot-err' : t.status === 'running' ? 'altl-dot-run'
    : t.status === 'missing' ? 'altl-dot-miss' : 'altl-dot-ok'
}
</script>

<template>
  <h1 class="page-title">Лента работы ИИ</h1>
  <p class="page-sub">
    Ход задачи по порядку: исходное сообщение, рассуждения, вызовы инструментов и ответ модели.
    Сырые данные — в раскрываемых деталях; доступ только для ведущих, с аудитом.
  </p>

  <div class="card">
    <div class="filters">
      <select v-model="stage" @change="offset = 0; load()">
        <option value="">Все стадии</option>
        <option value="extract">Извлечение событий</option>
        <option value="event_date">Дата события</option>
        <option value="npc_plan">План НПС</option>
        <option value="npc_select">Выбор НПС</option>
        <option value="npc_write">Приказ НПС</option>
        <option value="battle">Бой</option>
        <option value="answer">Ответ на вопрос</option>
        <option value="review">Проверка</option>
        <option value="tagsuggest">Подсказка тега</option>
      </select>
      <select v-model="task" @change="offset = 0; load()">
        <option value="">Все задачи</option>
        <option value="extract">extract</option>
        <option value="npc">npc</option>
        <option value="battle">battle</option>
        <option value="answer">answer</option>
        <option value="review">review</option>
        <option value="sandbox">sandbox</option>
        <option value="other">other</option>
      </select>
      <select v-model="status" @change="offset = 0; load()">
        <option value="">Все результаты</option>
        <option value="ok">ok</option>
        <option value="error">ошибки</option>
        <option value="timeout">таймауты</option>
        <option value="incomplete">незавершённые</option>
      </select>
      <input type="datetime-local" v-model="from" @change="offset = 0; load()" aria-label="С" />
      <input type="datetime-local" v-model="to" @change="offset = 0; load()" aria-label="По" />
      <button class="btn" @click="load()">Обновить</button>
    </div>
    <p v-if="error" class="altl-error">{{ error }}</p>
    <div class="row mt">
      <button class="btn small" :disabled="offset === 0" @click="offset = Math.max(0, offset - PAGE); load(true)">Назад</button>
      <button class="btn small" :disabled="listRows.length < PAGE" @click="offset += PAGE; load(true)">Далее</button>
      <span v-if="loading" class="dim altl-hint">Загрузка…</span>
    </div>
  </div>

  <div class="altl-layout">
    <aside class="altl-runs" aria-label="Запуски">
      <button
        v-for="run in listRuns" :key="run.key" type="button"
        class="altl-run" :class="{ 'altl-run-active': run.key === selectedKey }"
        @click="openRun(run)"
      >
        <span class="altl-dot" :class="runDot(run)"></span>
        <span class="altl-run-main">
          <span class="altl-run-title">{{ runTitle(run) }} · {{ runStatusText(run) }}</span>
          <span class="altl-run-sub">
            {{ new Date(run.startedAt).toLocaleString('ru') }}
            <template v-if="run.steps.length > 1"> · Попыток: {{ run.steps.length }}</template>
          </span>
        </span>
        <span class="altl-run-cost">{{ fmtCost(runMeta(run).cost) }}</span>
      </button>
      <p v-if="!listRuns.length && !loading" class="dim altl-hint">Записей нет. Журнал начинается с обновления процесса.</p>
    </aside>

    <section v-if="currentRun" class="altl-feed" aria-label="Лента задачи">
      <header class="altl-feed-head">
        <div class="altl-feed-headline">
          <h3 class="altl-feed-title">{{ STAGE_TASKS[currentRun.steps[0]?.row.stage] ?? 'Задача «' + (currentRun.steps[0]?.row.stage ?? '') + '»' }}</h3>
          <p class="altl-feed-meta mono">
            {{ new Date(currentRun.startedAt).toLocaleString('ru') }}
            · {{ runStatusText(currentRun) }}
            <template v-if="runMeta(currentRun).model"> · {{ runMeta(currentRun).model }}</template>
            · {{ runMeta(currentRun).tin }}/{{ runMeta(currentRun).tout }} токенов
            · {{ fmtDur(runMeta(currentRun).dur) }}
            · {{ fmtCost(runMeta(currentRun).cost) }}
            <template v-if="runJobStatusText(currentRun)"> · {{ runJobStatusText(currentRun) }}</template>
          </p>
        </div>
        <div class="altl-feed-actions">
          <router-link
            v-if="currentRun.msgId != null"
            class="btn small" :to="{ path: '/chronicle', query: { msg_id: currentRun.msgId } }"
          >Событие в хронике</router-link>
          <button class="btn small" @click="refresh">Обновить</button>
          <button class="btn small" @click="closeRun">Закрыть</button>
        </div>
      </header>
      <p v-if="loadError" class="altl-error">{{ loadError }}</p>

      <section v-if="source" class="altl-source">
        <div class="altl-source-label">Исходное сообщение и задача</div>
        <blockquote v-if="source.quote" class="altl-quote">{{ source.quote }}</blockquote>
        <details v-if="source.nodes.length" class="altl-fold">
          <summary>Входные данные задачи</summary>
          <div class="altl-fold-body"><FieldList :nodes="source.nodes" /></div>
        </details>
      </section>

      <ol class="altl-steps">
        <li v-for="step in currentRun.steps" :key="step.row.attempt_id" class="altl-step">
          <span class="altl-dot altl-step-dot" :class="step.row.status === 'error' || step.row.error ? 'altl-dot-err' : step.row.status === 'running' ? 'altl-dot-run' : step.row.status === 'incomplete' ? 'altl-dot-miss' : 'altl-dot-ok'" aria-hidden="true"></span>
          <div class="altl-step-main">
            <div class="altl-step-head">
              <span class="altl-step-stage">{{ STAGE_SHORT[step.row.stage] ?? step.row.stage }}</span>
              <span v-if="step.kind === 'tool'" class="altl-step-tag">вызов инструмента</span>
              <span class="altl-step-meta mono">
                {{ fmtTime(step.row.started_at) }}
                · HTTP {{ step.row.http_status || '—' }}
                <template v-if="step.row.duration_ms"> · {{ fmtDur(step.row.duration_ms) }}</template>
                · {{ step.row.model }}
                · {{ step.row.tokens_in || 0 }}/{{ step.row.tokens_out || 0 }} токенов
                · {{ fmtCost(step.row.cost_usd) }}
              </span>
              <span v-if="step.row.error" class="altl-step-status altl-st-err">ошибка</span>
              <span v-else-if="step.row.status === 'running'" class="altl-step-status altl-st-run">выполняется</span>
            </div>
            <p v-if="step.row.error" class="altl-error">{{ step.row.error }}</p>

            <template v-if="stepFull(step)">
              <details v-if="stepParsed(step)?.resp.reasoning" class="altl-fold altl-reasoning">
                <summary>Рассуждения</summary>
                <p class="altl-reasoning-text">{{ stepParsed(step)!.resp.reasoning }}</p>
              </details>

              <div v-if="stepTools(step).length" class="altl-tools">
                <ToolStepRow
                  v-for="t in stepTools(step)" :key="toolKey(step, t)"
                  :step="t" :open="expanded.has(toolKey(step, t))"
                  :body-error="t.record ? fullErrors[t.record.attempt_id] : ''"
                  @toggle="toggleTool(step, t)" @retry="t.record && retryFull(t.record.attempt_id)"
                />
              </div>

              <section v-if="stepParsed(step)?.resp.content" class="altl-answer">
                <div class="altl-io-head">
                  <span class="altl-io-title">Ответ модели</span>
                  <CopyBtn :text="stepParsed(step)!.resp.content" />
                </div>
                <FieldList v-if="answerNodes(step).length" :nodes="answerNodes(step)" />
                <p v-else class="altl-plain">{{ stepParsed(step)!.resp.content }}</p>
              </section>
              <p v-else-if="!stepTools(step).length && step.row.status !== 'running' && step.row.status !== 'incomplete'" class="dim altl-hint">Нет текстового ответа.</p>

              <details class="altl-fold altl-tech">
                <summary>Технические детали</summary>
                <div class="altl-tech-body">
                  <details v-if="stepParsed(step)?.req.system" class="altl-fold">
                    <summary>Системные инструкции{{ stepParsed(step)!.req.tools.length ? ' и ' + stepParsed(step)!.req.tools.length + ' инструментов' : '' }}</summary>
                    <pre class="altl-plain altl-fold-pre mono">{{ stepParsed(step)!.req.system }}</pre>
                    <ul v-if="stepParsed(step)!.req.tools.length" class="altl-fold-list">
                      <li v-for="t in stepParsed(step)!.req.tools" :key="t.name">
                        <span class="mono">{{ t.name }}</span>
                        <span v-if="t.description" class="dim"> — {{ t.description }}</span>
                      </li>
                    </ul>
                  </details>
                  <RawJson title="Полный JSON запроса (сырой)" :json="stepFull(step)!.request_body" />
                  <RawJson title="Полный JSON ответа (сырой)" :json="stepFull(step)!.response_body" />
                </div>
              </details>
            </template>
            <div v-else class="altl-loadfail">
              <p v-if="fullErrors[step.row.attempt_id]" class="altl-error">
                Не удалось загрузить попытку: {{ fullErrors[step.row.attempt_id] }}
                <button class="btn small" @click="retryFull(step.row.attempt_id)">Повторить</button>
              </p>
              <p v-else class="dim altl-hint">Загрузка попытки…</p>
            </div>
          </div>
        </li>
      </ol>
    </section>

    <section v-else class="card altl-empty">
      <p class="dim">Выберите запуск слева: лента покажет исходное сообщение, рассуждения, вызовы инструментов и ответ по порядку.</p>
    </section>
  </div>
</template>

<style>
/* Все классы с префиксом altl- принадлежат только этой странице. */
.altl-error { color: var(--danger); font-size: 13px; margin: 6px 0; }
.altl-hint { font-size: 13px; margin: 4px 0; }
.altl-layout { display: grid; grid-template-columns: 300px minmax(0, 1fr); gap: 14px; align-items: start; margin-top: 14px; }
.altl-runs {
  display: flex; flex-direction: column; gap: 2px; min-width: 0;
  position: sticky; top: 10px;
  max-height: calc(100vh - 90px); overflow-y: auto; padding-right: 2px;
}
.altl-run {
  display: flex; align-items: center; gap: 10px;
  width: 100%; max-width: 100%; text-align: left;
  background: none; border: 1px solid transparent; border-radius: var(--radius);
  padding: 8px 10px; cursor: pointer; color: var(--text);
}
.altl-run:hover { background: var(--bg-hover); }
.altl-run-active { border-color: var(--border); background: var(--bg-raised); }
.altl-run-main { display: flex; flex-direction: column; gap: 1px; min-width: 0; flex: 1; }
.altl-run-title { font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.altl-run-sub { font-size: 12px; color: var(--text-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.altl-run-cost { font-size: 12px; color: var(--text-dim); flex: none; }
.altl-feed { min-width: 0; }
.altl-feed-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 10px; flex-wrap: wrap; margin-bottom: 10px; }
.altl-feed-headline { min-width: 0; }
.altl-feed-title { margin: 0 0 4px; font-size: 15px; overflow-wrap: anywhere; }
.altl-feed-meta { margin: 0; font-size: 12px; color: var(--text-dim); overflow-wrap: anywhere; }
.altl-feed-actions { display: flex; gap: 8px; flex-wrap: wrap; }
.altl-source { border: 1px solid var(--border); border-radius: var(--radius); background: var(--bg-raised); padding: 10px 12px; margin-bottom: 14px; }
.altl-source-label {
  font-size: 11px; text-transform: uppercase; letter-spacing: 0.06em;
  color: var(--text-dim); margin-bottom: 6px;
}
.altl-quote { margin: 0 0 8px; padding: 2px 0 2px 12px; border-left: 2px solid var(--accent); white-space: pre-wrap; word-break: break-word; }
.altl-fold { border: 1px solid var(--border); border-radius: 8px; background: var(--bg); margin-top: 8px; }
.altl-fold summary {
  cursor: pointer; padding: 7px 10px; font-size: 13px; color: var(--text-dim);
  user-select: none; list-style: none; display: flex; align-items: center; gap: 6px;
}
.altl-fold summary::before { content: '›'; transition: transform 0.15s ease; color: var(--text-dim); }
.altl-fold[open] summary::before { transform: rotate(90deg); }
.altl-fold summary:hover { color: var(--text); }
.altl-fold-body { padding: 4px 12px 10px; border-top: 1px solid var(--border); }
.altl-fold-pre { margin: 0; padding: 10px 12px; border-top: 1px solid var(--border); white-space: pre-wrap; word-break: break-word; max-height: 260px; overflow: auto; }
.altl-fold-list { margin: 8px 12px 10px; padding-left: 20px; font-size: 13px; }
.altl-tech-body { padding: 6px 10px 10px; border-top: 1px solid var(--border); display: grid; grid-template-columns: minmax(0, 1fr); min-width: 0; }
.altl-tech-body > * { min-width: 0; overflow-wrap: anywhere; }
.altl-reasoning-text {
  margin: 0; padding: 10px 12px; border-top: 1px solid var(--border);
  white-space: pre-wrap; word-break: break-word;
  color: var(--text-dim); font-size: 13px; font-style: italic;
  max-height: 300px; overflow: auto;
}
.altl-steps { list-style: none; margin: 0; padding: 0 0 0 6px; }
.altl-step { position: relative; padding: 0 0 14px 18px; border-left: 1px solid var(--border); }
.altl-step:last-child { border-left-color: transparent; }
.altl-step-dot { position: absolute; left: -4px; top: 5px; }
.altl-step-main { min-width: 0; }
.altl-step-head { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; margin-bottom: 4px; }
.altl-step-stage { font-size: 13px; font-weight: 600; }
.altl-step-tag { font-size: 11px; color: var(--text-dim); border: 1px solid var(--border); border-radius: 6px; padding: 0 6px; }
.altl-step-meta { font-size: 12px; color: var(--text-dim); overflow-wrap: anywhere; }
.altl-step-status { font-size: 12px; }
.altl-step-status.altl-st-run { color: var(--accent); }
.altl-step-status.altl-st-err { color: var(--danger); }
.altl-tools { margin: 6px 0; display: grid; grid-template-columns: minmax(0, 1fr); gap: 2px; }
.altl-answer {
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--bg); padding: 8px 10px; margin: 8px 0;
}
.altl-plain { margin: 0; white-space: pre-wrap; word-break: break-word; overflow-wrap: anywhere; min-width: 0; }
.altl-loadfail { margin: 4px 0; }
.altl-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; display: inline-block; }
.altl-dot-ok { background: var(--ok); }
.altl-dot-run { background: var(--accent); }
.altl-dot-miss { background: var(--text-dim); opacity: 0.5; }
.altl-dot-err { background: var(--danger); }
.altl-empty { margin: 0; }

@media (max-width: 1024px) {
  .altl-layout { grid-template-columns: minmax(0, 1fr); }
  .altl-runs { position: static; max-height: 30vh; overflow-y: auto; padding-right: 2px; }
  .altl-run-cost { display: none; }
}
@media (max-width: 720px) {
  .altl-step { padding-left: 12px; }
  .altl-feed-actions { width: 100%; }
  .altl-step-meta { overflow-wrap: anywhere; min-width: 0; }
}
</style>
