<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { api, type LLMCallRow, type LLMCallFull } from '../lib/api'
import {
  parseRequest, parseResponse, buildInputNodes, buildOutputNodes,
  type FieldNode, type RequestView, type ResponseView,
} from '../lib/llmlog'
import { buildTimeline, toolStepsFor, runTitle, type TimelineRun, type TimelineStep, type ToolStep } from '../lib/agentTimeline'
import FieldList from '../components/llmlog/FieldList.vue'
import RawJson from '../components/llmlog/RawJson.vue'
import CopyBtn from '../components/llmlog/CopyBtn.vue'
import ToolStepRow from '../components/llmlog/ToolStepRow.vue'

const listRows = ref<LLMCallRow[]>([])
/** Строки открытого запуска (все попытки и вызовы инструментов по trace_id). */
const feedRows = ref<LLMCallRow[] | null>(null)
const fulls = ref<Record<string, LLMCallFull>>({})
const loading = ref(false)
const error = ref('')
const loadError = ref('')
const stage = ref('')
const task = ref('')
const status = ref('')
const from = ref('')
const to = ref('')
const offset = ref(0)
const limit = 50
const selectedKey = ref('')
/** Раскрытые шаги инструментов: ключи «попытка:вызов» переживают обновление. */
const expanded = reactive(new Set<string>())

const FILTER_KEY = 'llmlog-filters-v1'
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
  load()
  timer = setInterval(refresh, 15000)
})
onBeforeUnmount(() => { if (timer) clearInterval(timer) })

watch([stage, task, status, from, to], () => {
  try { localStorage.setItem(FILTER_KEY, JSON.stringify({ stage: stage.value, task: task.value, status: status.value, from: from.value, to: to.value })) } catch { /* ignore */ }
})

async function load(silent = false) {
  if (!silent) loading.value = true
  try {
    const out = await api.llmCalls({
      stage: stage.value, task: task.value, status: status.value,
      from: from.value ? new Date(from.value).toISOString() : '',
      to: to.value ? new Date(to.value).toISOString() : '',
      offset: offset.value, limit,
    })
    listRows.value = out.calls
    error.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    loading.value = false
  }
}

async function loadTrace(traceId: string) {
  try {
    const out = await api.llmCalls({ trace_id: traceId, limit: 500 })
    feedRows.value = out.calls
  } catch (e) {
    loadError.value = e instanceof Error ? e.message : 'ошибка'
  }
}

// ── Запуски ──────────────────────────────────────────────────────────────────

const listRuns = computed(() => buildTimeline(listRows.value))
const feedRuns = computed(() => buildTimeline(feedRows.value ?? listRows.value))
const currentRun = computed(() => feedRuns.value.find((r) => r.key === selectedKey.value) ?? null)

async function openRun(run: TimelineRun) {
  selectedKey.value = run.key
  loadError.value = ''
  expanded.clear()
  if (run.traceId) await loadTrace(run.traceId)
  await refreshRun()
}

function closeRun() {
  selectedKey.value = ''
  feedRows.value = null
  expanded.clear()
}

function unfinished(f: LLMCallFull | null, row: LLMCallRow): boolean {
  if (f) return !f.finished_at || f.status === 'running'
  return row.status === 'running'
}

async function fetchFull(id: string, force = false) {
  if (!force && fulls.value[id]) return
  try {
    const f = await api.llmCall(id)
    fulls.value = { ...fulls.value, [id]: f }
  } catch { /* тело недоступно — показываем метаданные */ }
}

/** Тела попыток открытого запуска; незавершённые обновляются тихо. */
async function refreshRun() {
  const run = currentRun.value
  if (!run) return
  for (const s of run.steps) {
    const f = fulls.value[s.row.attempt_id]
    if (!f || unfinished(f, s.row)) await fetchFull(s.row.attempt_id, unfinished(f, s.row))
  }
}

async function refresh() {
  // Тихое обновление: позиция чтения и раскрытые строки сохраняются,
  // неизменённые тела повторно не скачиваются.
  if (loading.value) return
  await load(true)
  await refreshRun()
}

function toggleTool(step: TimelineStep, tool: ToolStep) {
  const key = step.row.attempt_id + ':' + tool.id
  if (expanded.has(key)) expanded.delete(key)
  else {
    expanded.add(key)
    // Тела записи инструмента лениво: большие ответы не качаем без нужды.
    if (tool.record) void fetchFull(tool.record.attempt_id)
  }
}

// ── Разбор открытого запуска ────────────────────────────────────────────────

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
function stepFull(s: TimelineStep) {
  return fulls.value[s.row.attempt_id] ?? null
}
function toolsOf(s: TimelineStep): ToolStep[] {
  return toolStepsFor(s, stepFull(s), fulls.value)
}

/** Исходный пост и задача: первое user-сообщение с input первой попытки. */
const source = computed(() => {
  const run = currentRun.value
  if (!run) return null
  for (const s of run.steps) {
    const p = stepParsed(s)
    const taskMsg = p?.req.messages.find((m) => m.role === 'user' && m.input)
    if (!taskMsg?.input) continue
    const src = taskMsg.input.source
    const text = src && typeof src === 'object' && !Array.isArray(src) && 'text' in src ? String((src as Record<string, unknown>).text) : ''
    return { text, nodes: buildInputNodes(taskMsg.input) }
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
  extract: 'Извлечение', npc_plan: 'План НПС', npc_select: 'Выбор НПС', npc_write: 'Приказ НПС',
  battle: 'Бой', answer: 'Ответ', review: 'Проверка', tagsuggest: 'Тег',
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
  const rows = run.steps.map((s) => s.row)
  const tin = rows.reduce((a, r) => a + (r.tokens_in || 0), 0)
  const tout = rows.reduce((a, r) => a + (r.tokens_out || 0), 0)
  const cost = rows.reduce((a, r) => a + (r.cost_usd ?? 0), 0)
  const dur = rows.reduce((a, r) => a + (r.duration_ms || 0), 0)
  return { tin, tout, cost, dur }
}
function runStatusText(run: TimelineRun) {
  return run.status === 'error' ? 'Ошибка' : run.status === 'running' ? 'Выполняется' : 'Завершено'
}
function toolKey(s: TimelineStep, t: ToolStep) {
  return s.row.attempt_id + ':' + t.id
}
</script>

<template>
  <h1 class="page-title">Лента работы ИИ</h1>
  <p class="page-sub">
    Последовательный ход задачи: исходное сообщение, рассуждения, вызовы инструментов и ответ модели.
    Технические детали и сырые данные скрыты в раскрываемых блоках. Ключи и заголовки авторизации не
    сохраняются; доступ только для ведущих, открытие записи фиксируется в аудите.
  </p>

  <div class="card">
    <div class="filters">
      <select v-model="stage" @change="load(); offset = 0">
        <option value="">Все стадии</option>
        <option value="extract">Извлечение событий</option>
        <option value="npc_plan">План НПС</option>
        <option value="npc_select">Выбор НПС</option>
        <option value="npc_write">Приказ НПС</option>
        <option value="battle">Бой</option>
        <option value="answer">Ответ на вопрос</option>
        <option value="review">Проверка</option>
        <option value="tagsuggest">Подсказка тега</option>
      </select>
      <select v-model="task" @change="load(); offset = 0">
        <option value="">Все задачи</option>
        <option value="extract">extract</option>
        <option value="npc">npc</option>
        <option value="battle">battle</option>
        <option value="answer">answer</option>
        <option value="review">review</option>
        <option value="sandbox">sandbox</option>
        <option value="other">other</option>
      </select>
      <select v-model="status" @change="load(); offset = 0">
        <option value="">Все результаты</option>
        <option value="ok">ok</option>
        <option value="error">ошибки</option>
        <option value="timeout">таймауты</option>
        <option value="incomplete">незавершённые</option>
      </select>
      <input type="datetime-local" v-model="from" @change="load(); offset = 0" aria-label="С" />
      <input type="datetime-local" v-model="to" @change="load(); offset = 0" aria-label="По" />
      <button class="btn" @click="load()">Обновить</button>
    </div>
    <p v-if="error" class="altl-error">{{ error }}</p>
    <div class="row mt">
      <button class="btn small" :disabled="offset === 0" @click="offset = Math.max(0, offset - limit); load(true)">Назад</button>
      <button class="btn small" :disabled="listRows.length < limit" @click="offset += limit; load(true)">Далее</button>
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
        <span class="altl-dot" :class="run.status === 'error' ? 'altl-dot-err' : run.status === 'running' ? 'altl-dot-run' : 'altl-dot-ok'"></span>
        <span class="altl-run-main">
          <span class="altl-run-title">{{ runTitle(run) }} · {{ runStatusText(run) }}</span>
          <span class="altl-run-sub">
            {{ new Date(run.startedAt).toLocaleString('ru') }}
            <template v-if="run.steps.length > 1"> · {{ run.steps.length }} попытки</template>
          </span>
        </span>
        <span class="altl-run-cost">{{ fmtCost(runMeta(run).cost) }}</span>
      </button>
      <p v-if="!listRuns.length && !loading" class="dim altl-hint">Записей нет. Журнал начинается с обновления процесса.</p>
    </aside>

    <section v-if="currentRun" class="altl-feed" aria-label="Лента задачи">
      <header class="altl-feed-head">
        <div>
          <h3 class="altl-feed-title">{{ STAGE_TASKS[currentRun.steps[0]?.row.stage] ?? 'Задача «' + (currentRun.steps[0]?.row.stage ?? '') + '»' }}</h3>
          <p class="altl-feed-meta mono">
            {{ new Date(currentRun.startedAt).toLocaleString('ru') }}
            · {{ runStatusText(currentRun) }}
            · {{ runMeta(currentRun).tin }}/{{ runMeta(currentRun).tout }} токенов
            · {{ fmtDur(runMeta(currentRun).dur) }}
            · {{ fmtCost(runMeta(currentRun).cost) }}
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
        <blockquote v-if="source.text" class="altl-quote">{{ source.text }}</blockquote>
        <details class="altl-fold">
          <summary>Входные данные задачи</summary>
          <div class="altl-fold-body"><FieldList :nodes="source.nodes" /></div>
        </details>
      </section>

      <ol class="altl-steps">
        <li v-for="step in currentRun.steps" :key="step.row.attempt_id" class="altl-step">
          <span class="altl-dot altl-step-dot" :class="step.row.status === 'error' || step.row.error ? 'altl-dot-err' : step.row.status === 'running' ? 'altl-dot-run' : 'altl-dot-ok'" aria-hidden="true"></span>
          <div class="altl-step-main">
            <div class="altl-step-head">
              <span class="altl-step-stage">{{ STAGE_SHORT[step.row.stage] ?? step.row.stage }}</span>
              <span v-if="step.kind === 'tool'" class="altl-step-tag">вызов инструмента</span>
              <span class="altl-step-meta mono">
                {{ fmtTime(step.row.started_at) }}
                · HTTP {{ step.row.http_status || '—' }}
                <template v-if="step.row.duration_ms"> · {{ fmtDur(step.row.duration_ms) }}</template>
                · {{ step.row.model }}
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

              <div v-if="toolsOf(step).length" class="altl-tools">
                <ToolStepRow
                  v-for="t in toolsOf(step)" :key="toolKey(step, t)"
                  :step="t" :open="expanded.has(toolKey(step, t))" @toggle="toggleTool(step, t)"
                />
              </div>

              <section v-if="stepParsed(step)?.resp.content" class="altl-answer">
                <div class="altl-io-head">
                  <span class="altl-io-title">Ответ модели</span>
                  <CopyBtn :text="stepParsed(step)!.resp.content" />
                </div>
                <FieldList v-if="answerNodes(step).length" :nodes="answerNodes(step)" />
                <p v-else class="altl-plain">{{ stepParsed(step)!.resp.content }}</p>
                <RawJson title="Ответ — сырые данные" :json="stepFull(step)!.response_body" />
              </section>
            </template>
            <p v-else class="dim altl-hint">Загрузка попытки…</p>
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
.altl-runs { display: flex; flex-direction: column; gap: 2px; }
.altl-run {
  display: flex; align-items: center; gap: 10px;
  width: 100%; text-align: left;
  background: none; border: 1px solid transparent; border-radius: var(--radius);
  padding: 8px 10px; cursor: pointer; color: var(--text);
}
.altl-run:hover { background: var(--bg-hover); }
.altl-run-active { border-color: var(--border); background: var(--bg-raised); }
.altl-run-main { display: flex; flex-direction: column; gap: 1px; min-width: 0; flex: 1; }
.altl-run-title { font-size: 13px; }
.altl-run-sub { font-size: 12px; color: var(--text-dim); }
.altl-run-cost { font-size: 12px; color: var(--text-dim); flex: none; }
.altl-feed { min-width: 0; }
.altl-feed-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 10px; flex-wrap: wrap; margin-bottom: 10px; }
.altl-feed-title { margin: 0 0 4px; font-size: 15px; }
.altl-feed-meta { margin: 0; font-size: 12px; color: var(--text-dim); }
.altl-feed-actions { display: flex; gap: 8px; flex-wrap: wrap; }
.altl-source { border: 1px solid var(--border); border-radius: var(--radius); background: var(--bg-raised); padding: 10px 12px; margin-bottom: 14px; }
.altl-source-label, .altl-io-title {
  font-size: 11px; text-transform: uppercase; letter-spacing: 0.06em;
  color: var(--text-dim); margin-bottom: 6px;
}
.altl-quote { margin: 0 0 8px; padding: 2px 0 2px 12px; border-left: 2px solid var(--accent); white-space: pre-wrap; word-break: break-word; }
.altl-fold { border: 1px solid var(--border); border-radius: 8px; background: var(--bg); }
.altl-fold + .altl-fold { margin-top: 8px; }
.altl-fold summary {
  cursor: pointer; padding: 7px 10px; font-size: 13px; color: var(--text-dim);
  user-select: none; list-style: none; display: flex; align-items: center; gap: 6px;
}
.altl-fold summary::before { content: '›'; transition: transform 0.15s ease; color: var(--text-dim); }
.altl-fold[open] summary::before { transform: rotate(90deg); }
.altl-fold summary:hover { color: var(--text); }
.altl-fold-body { padding: 4px 12px 10px; border-top: 1px solid var(--border); }
.altl-reasoning { margin: 8px 0; }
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
.altl-step-meta { font-size: 12px; color: var(--text-dim); }
.altl-step-status { font-size: 12px; }
.altl-step-status.altl-st-run { color: var(--accent); }
.altl-step-status.altl-st-err { color: var(--danger); }
.altl-tools { margin: 6px 0; display: grid; gap: 2px; }
.altl-answer {
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--bg); padding: 8px 10px; margin: 8px 0;
}
.altl-plain { margin: 0; white-space: pre-wrap; word-break: break-word; }
.altl-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; display: inline-block; }
.altl-dot-ok { background: var(--ok); }
.altl-dot-run { background: var(--accent); }
.altl-dot-err { background: var(--danger); }
.altl-empty { margin: 0; }

@media (max-width: 860px) {
  .altl-layout { grid-template-columns: 1fr; }
  .altl-run-cost { display: none; }
}
@media (max-width: 720px) {
  .altl-step { padding-left: 12px; }
  .altl-feed-actions { width: 100%; }
}
</style>
