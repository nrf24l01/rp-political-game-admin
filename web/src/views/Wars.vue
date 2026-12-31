<script setup lang="ts">
import { computed, onMounted, ref, onBeforeUnmount } from 'vue'
import { api, type Country, type Effect, type WarDetail, type WarInput, type WarRow } from '../lib/api'
import { effectKeyLabel } from '../lib/llmlog'

// Wars: the conflict's chronicle. The screen shows the active processed
// events of the war — date, author country, text and the parse result like
// the Chronicle — and one «Рассчитать» button. Rounds, заявки and freezing
// are not part of the UX; the winner is determined by the model.
const wars = ref<WarRow[]>([])
const countries = ref<Country[]>([])
const error = ref('')
const loading = ref(false)
// The expanded conflict and its loaded detail.
const open = ref<number | null>(null)
const detail = ref<WarDetail | null>(null)
const detailError = ref('')
const detailLoading = ref(false)
// The calculate action state: a click in flight and the polling timer.
const starting = ref<number | null>(null)
let poll: ReturnType<typeof setInterval> | null = null

onMounted(async () => {
  loading.value = true
  try {
    const out = await api.wars()
    wars.value = out.wars
    try {
      countries.value = (await api.countries()).countries
    } catch { /* titles degrade to codes */ }
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'Не удалось загрузить войны'
  } finally {
    loading.value = false
  }
})

onBeforeUnmount(stopPoll)

const title = (code: string) => countries.value.find((c) => c.code === code)?.title || code

const statusBadge = (w: WarRow) => (w.status === 'closed' ? 'ok' : w.calc_status === 'running' ? 'warn' : '')
const statusText = (w: WarRow) =>
  w.status === 'closed' ? 'война завершена' : w.calc_status === 'running' ? 'идёт расчёт' : 'открыта'

const calcText: Record<string, string> = { running: 'идёт', ready: 'готов', done: 'готов' }

// The side of an event follows its author's country at intake; the affected
// (target) countries never change it. The screen names the side by the
// party the author stands for.
const sideText: Record<string, string> = {
  A: 'Сторона A', B: 'Сторона B', admin: 'Ведущий', unknown: 'Сторона не определена',
}

// Sorted events: by round, then message id — the war reads as one list.
function byOrder(rows: WarInput[]) {
  return [...rows].sort((x, y) => x.round - y.round || x.msg - y.msg || x.part - y.part)
}

const countryTitle = (code: string) => countries.value.find((c) => c.code === code)?.title || ''

function effectLine(f: Effect): string {
  return `${countryTitle(f.subject) || f.subject} · ${effectKeyLabel(f.key)} · ${f.value}`
}

async function refresh(openThread: number) {
  try {
    const out = await api.wars()
    wars.value = out.wars
    if (open.value === openThread) {
      detail.value = await api.war(openThread)
      detailError.value = ''
    }
  } catch { /* transient: the next tick retries */ }
  if (!wars.value.some((w) => w.calc_status === 'running')) stopPoll()
}

function stopPoll() {
  if (poll) { clearInterval(poll); poll = null }
}

async function calculate(w: WarRow) {
  if (starting.value !== null || w.calc_status === 'running') return
  error.value = ''
  starting.value = w.thread
  try {
    await api.warCalculate(w.thread)
    open.value = w.thread
    detail.value = await api.war(w.thread)
    // While the model works the screen polls: the badge flips to ready/done.
    stopPoll()
    poll = setInterval(() => refresh(w.thread), 3000)
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'Не удалось запустить расчёт'
  } finally {
    starting.value = null
  }
}

async function expand(w: WarRow) {
  if (open.value === w.thread) { open.value = null; detail.value = null; stopPoll(); return }
  open.value = w.thread
  detail.value = null
  detailError.value = ''
  detailLoading.value = true
  try {
    detail.value = await api.war(w.thread)
    if (w.calc_status === 'running') {
      stopPoll()
      poll = setInterval(() => refresh(w.thread), 3000)
    }
  } catch (e) {
    detailError.value = e instanceof Error ? e.message : 'Не удалось загрузить конфликт'
  } finally {
    detailLoading.value = false
  }
}

const calc = computed(() => (detail.value?.calc ?? null) as BattleDraft | null)
interface BattleDraft {
  outcome?: 'A' | 'B' | 'draw' | 'partial' | 'insufficient'
  summary?: string
  sides?: { side?: string; achieved?: string[]; failed?: string[]; breakthroughs?: string[]; losses?: { pool?: string; unit?: string; min?: number; max?: number; basis?: string }[] }[]
  damage?: { owner?: string; asset?: string; state?: string }[]
  changes?: { region?: string; before?: string; after?: string }[]
  caveats?: string[]
}
const outcomeText: Record<string, string> = {
  A: 'победила сторона A', B: 'победила сторона B',
  draw: 'ничья', partial: 'частичный успех', insufficient: 'недостаточно данных',
}
const winner = computed(() => {
  const outcome = calc.value?.outcome
  if (!outcome) return ''
  const d = detail.value
  if (outcome === 'A' && d?.party_a) return `Победитель: ${title(d.party_a)} (сторона A).`
  if (outcome === 'B' && d?.party_b) return `Победитель: ${title(d.party_b)} (сторона B).`
  return `Итог: ${outcomeText[outcome] ?? outcome}.`
})
const list = (items: string[] | undefined): string => (items ?? []).join('; ')
const damageText: Record<string, string> = {
  damaged: 'повреждён', disabled: 'выведен из строя',
  destroyed: 'уничтожен', unknown: 'состояние неизвестно',
}
</script>

<template>
  <h1 class="page-title">Войны</h1>
  <p class="page-sub">
    События конфликта с разбором и расчёт победителя одной кнопкой. Итоговый расчёт — черновик для ведущего, окончательный итог утверждается отдельно.
  </p>

  <p v-if="error" class="chron-error">{{ error }}</p>
  <p v-if="loading" class="dim">Загрузка…</p>
  <div v-if="!loading && !wars.length" class="dim">Конфликтов нет.</div>

  <div v-for="w in wars" :key="w.thread" class="card war-card">
    <button type="button" class="war-head" @click="expand(w)">
      <span class="badge" :class="statusBadge(w)">{{ statusText(w) }}</span>
      <span class="war-title">{{ w.title || 'топик ' + w.thread }}</span>
      <span v-if="w.party_a || w.party_b" class="war-parties">
        {{ w.party_a ? title(w.party_a) : '—' }} против {{ w.party_b ? title(w.party_b) : '—' }}
      </span>
      <span v-if="w.calc_status" class="dim">расчёт: {{ calcText[w.calc_status] ?? w.calc_status }}</span>
    </button>

    <div v-if="open === w.thread" class="war-body">
      <p v-if="detailLoading" class="dim">Загрузка…</p>
      <p v-if="detailError" class="chron-error">{{ detailError }}</p>
      <template v-if="detail">
        <button
          v-if="w.status !== 'closed' && detail.party_a && detail.party_b"
          type="button" class="btn small war-calc"
          :disabled="starting !== null || detail.calc_status === 'running'"
          @click="calculate(w)"
        >
          {{ detail.calc_status === 'running' ? 'Расчёт идёт…' : 'Рассчитать' }}
        </button>
        <p v-else-if="!detail.party_a || !detail.party_b" class="dim">Стороны конфликта не определены — расчёт недоступен.</p>

        <h4>События войны</h4>
        <template v-if="detail.inputs.length">
          <div v-for="i in byOrder(detail.inputs)" :key="i.msg + '.' + i.rev + '.' + i.part" class="war-event">
            <div class="war-event-head">
              <span class="badge">{{ sideText[i.side] ?? i.side }}</span>
              <span class="mono war-day">{{ i.day || 'без даты' }}</span>
              <span class="war-parties">{{ i.country ? (countryTitle(i.country) || i.country) : 'автор не определён' }}</span>
              <span class="mono war-round">сообщение {{ i.msg }}</span>
            </div>
            <p class="war-text">{{ i.body }}</p>
            <!-- The parse result is always visible, like in the Chronicle. -->
            <div class="chron-parse">
              <span class="chron-parse-title">Разбор</span>
              <template v-if="i.effects?.length || i.unresolved?.length">
                <p v-for="(f, n) in i.effects" :key="n" class="chron-effect">{{ effectLine(f) }}</p>
                <p v-for="(u, n) in i.unresolved" :key="'u' + n" class="chron-unresolved">не разобрано: {{ u }}</p>
              </template>
              <p v-else class="dim chron-effect">эффектов нет</p>
            </div>
          </div>
        </template>
        <p v-else class="dim">Событий войны нет.</p>

        <template v-if="calc">
          <h4>Последний расчёт</h4>
          <p style="font-weight: 600">{{ winner }}</p>
          <p v-if="calc.summary">{{ calc.summary }}</p>
          <template v-for="s in calc.sides ?? []" :key="s.side">
            <p class="war-calc-line"><strong>{{ s.side === 'A' ? 'Сторона A' : 'Сторона B' }}</strong>
              <span v-if="list(s.achieved)"> — достигнуто: {{ list(s.achieved) }}.</span>
              <span v-if="list(s.failed)"> — не удалось: {{ list(s.failed) }}.</span>
              <span v-if="list(s.breakthroughs)"> — прорывы: {{ list(s.breakthroughs) }}.</span>
            </p>
            <p v-if="s.losses?.length" class="dim">Потери:
              <template v-for="(l, i) in s.losses" :key="i">
                {{ l.pool || '—' }} {{ l.unit || '' }}: {{ l.min ?? 0 }}–{{ l.max ?? 0 }}<template v-if="l.basis"> ({{ l.basis }})</template><template v-if="i < s.losses.length - 1">; </template>
              </template>
            </p>
          </template>
          <p v-if="calc.changes?.length" class="war-calc-line">Изменения на карте:
            <template v-for="(c, i) in calc.changes" :key="i">
              {{ c.region }}: {{ c.before || '—' }} → {{ c.after || '—' }}<template v-if="i < calc.changes.length - 1">; </template>
            </template>
          </p>
          <p v-if="calc.damage?.length" class="war-calc-line">Повреждения:
            <template v-for="(dmg, i) in calc.damage" :key="i">
              {{ dmg.owner }}/{{ dmg.asset }} — {{ damageText[dmg.state ?? 'unknown'] ?? dmg.state }}<template v-if="i < calc.damage.length - 1">; </template>
            </template>
          </p>
          <p v-for="(c, i) in calc.caveats ?? []" :key="'c' + i" class="dim">⚠ {{ c }}</p>
          <details v-if="detail.raw_calc" class="war-raw">
            <summary>Ответ модели как есть</summary>
            <pre>{{ detail.raw_calc }}</pre>
          </details>
        </template>
        <p v-else-if="!detail.calc_status" class="dim">Расчётов ещё не было.</p>

        <template v-if="detail.result">
          <h4>Итог войны</h4>
          <p class="war-result">{{ detail.result }}</p>
        </template>
      </template>
    </div>
  </div>
</template>

<!-- All class names are war- prefixed: this CSS is injected globally. -->
<style>
.war-card { padding: 0; overflow: hidden; }
.war-head {
  display: flex; gap: 10px; align-items: baseline; flex-wrap: wrap;
  width: 100%; border: 0; background: transparent; cursor: pointer;
  padding: 10px 12px; text-align: left; color: var(--text);
  font-size: 14px;
}
.war-head:hover { background: var(--bg-hover); }
.war-title { font-weight: 600; }
.war-parties { font-size: 13px; }
.war-round { font-size: 12px; }
.war-body { border-top: 1px solid var(--border); padding: 10px 12px; }
.war-body h4 { margin: 10px 0 6px; font-size: 13px; }
.war-calc { margin-bottom: 4px; }
.war-event { margin-bottom: 10px; }
.war-event-head { display: flex; gap: 8px; align-items: baseline; flex-wrap: wrap; }
.war-day { font-size: 12px; color: var(--text-dim); white-space: nowrap; }
.war-text { margin: 4px 0 2px; word-break: break-word; }
.war-calc-line { margin: 4px 0; }
.war-result { white-space: pre-wrap; word-break: break-word; }
.war-raw summary { cursor: pointer; color: var(--text-dim); font-size: 13px; }
.war-raw pre { overflow-x: auto; font-size: 12px; }
</style>
