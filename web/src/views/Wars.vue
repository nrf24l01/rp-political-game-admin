<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api, type Country, type WarDetail, type WarInput, type WarRow } from '../lib/api'

// Wars: a read-only view of the conflicts. Binding, freezing, calculating and
// finishing stay in Telegram — this screen only mirrors the state.
const wars = ref<WarRow[]>([])
const countries = ref<Country[]>([])
const error = ref('')
const loading = ref(false)
// The expanded conflict and its loaded detail.
const open = ref<number | null>(null)
const detail = ref<WarDetail | null>(null)
const detailError = ref('')
const detailLoading = ref(false)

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

const title = (code: string) => countries.value.find((c) => c.code === code)?.title || code

const statusBadge = (w: WarRow) => (w.status === 'closed' ? 'ok' : w.calc_status === 'running' ? 'warn' : '')
const statusText = (w: WarRow) =>
  w.status === 'closed' ? 'война завершена' : w.calc_status === 'running' ? 'идёт расчёт' : 'открыта'

const calcText: Record<string, string> = { running: 'идёт', ready: 'готов' }

const sideText: Record<string, string> = {
  A: 'Сторона A', B: 'Сторона B', admin: 'Ведущий', unknown: 'Сторона не определена',
}

// Sorted inputs: A, B, admin, unknown — stable per side by message id.
function bySide(rows: WarInput[]) {
  const order: Record<string, number> = { A: 0, B: 1, admin: 2, unknown: 3 }
  return [...rows].sort((x, y) => (order[x.side] ?? 9) - (order[y.side] ?? 9) || x.msg - y.msg)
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

async function expand(w: WarRow) {
  if (open.value === w.thread) { open.value = null; detail.value = null; return }
  open.value = w.thread
  detail.value = null
  detailError.value = ''
  detailLoading.value = true
  try {
    detail.value = await api.war(w.thread)
  } catch (e) {
    detailError.value = e instanceof Error ? e.message : 'Не удалось загрузить конфликт'
  } finally {
    detailLoading.value = false
  }
}
</script>

<template>
  <h1 class="page-title">Войны</h1>
  <p class="page-sub">
    Конфликты и их расчёты: только чтение. Привязка, заморозка, расчёт и завершение — в Telegram.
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
      <span class="mono war-round">бой {{ w.no }} · раунд {{ w.round }}</span>
      <span v-if="w.calc_status" class="dim">расчёт: {{ calcText[w.calc_status] ?? w.calc_status }}</span>
    </button>

    <div v-if="open === w.thread" class="war-body">
      <p v-if="detailLoading" class="dim">Загрузка…</p>
      <p v-if="detailError" class="chron-error">{{ detailError }}</p>
      <template v-if="detail">
        <p class="dim mono">игровой день {{ detail.game_day }}<template v-if="detail.calc_day"> · расчёт от {{ detail.calc_day }}</template></p>

        <h4>Заявки раунда</h4>
        <template v-if="detail.inputs.length">
          <div v-for="i in bySide(detail.inputs)" :key="i.msg + '.' + i.part" class="war-input">
            <span class="badge">{{ sideText[i.side] ?? i.side }}</span>
            <span class="mono war-day">{{ i.day }}</span>
            <span class="war-text">{{ i.body }}</span>
          </div>
        </template>
        <p v-else class="dim">Заявок в раунде нет.</p>

        <template v-if="detail.frozen.length">
          <h4>Замороженный снимок расчёта</h4>
          <div v-for="(i, n) in bySide(detail.frozen)" :key="'f' + n" class="war-input">
            <span class="badge">{{ sideText[i.side] ?? i.side }}</span>
            <span class="mono war-day">{{ i.day }}</span>
            <span class="war-text">{{ i.body }}</span>
          </div>
        </template>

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
.war-input { display: flex; gap: 8px; align-items: baseline; margin-bottom: 6px; }
.war-day { font-size: 12px; color: var(--text-dim); white-space: nowrap; }
.war-text { word-break: break-word; }
.war-calc-line { margin: 4px 0; }
.war-result { white-space: pre-wrap; word-break: break-word; }
.war-raw summary { cursor: pointer; color: var(--text-dim); font-size: 13px; }
.war-raw pre { overflow-x: auto; font-size: 12px; }
</style>
