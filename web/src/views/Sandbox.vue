<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api, type CountryTitle, type SandboxResult } from '../lib/api'

// Sandbox battle: fully isolated. Inputs are hand-entered, the real engine
// runs over a direct request channel, nothing touches the live game.
const form = ref({
  party_a: '', party_b: '', brief_a: '', brief_b: '',
  use_current_day: false,
})
const busy = ref(false)
const error = ref('')
const result = ref<SandboxResult | null>(null)
const titles = ref<CountryTitle[]>([])
// Countries as sent with the last run: editing the form must not rename the
// winner of an already shown result.
const sent = ref({ a: '', b: '' })

onMounted(async () => {
  try {
    titles.value = (await api.countryTitles()).titles
  } catch { /* hints are optional; free input always works */ }
})

const hints = computed(() => {
  const seen = new Set<string>()
  const out: string[] = []
  for (const t of titles.value) {
    for (const name of [t.title, ...(t.aliases ?? [])]) {
      const n = name.trim()
      if (n && !seen.has(n)) { seen.add(n); out.push(n) }
    }
  }
  return out
})

interface BattleDraft {
  outcome?: 'A' | 'B' | 'draw' | 'partial' | 'insufficient'
  summary?: string
  sides?: { side?: string; achieved?: string[]; failed?: string[]; breakthroughs?: string[]; losses?: { pool?: string; unit?: string; min?: number; max?: number; basis?: string }[] }[]
  damage?: { owner?: string; asset?: string; state?: string; refs?: string[] }[]
  changes?: { region?: string; before?: string; after?: string }[]
  caveats?: string[]
}

const outcomeText: Record<string, string> = {
  A: 'победила сторона A', B: 'победила сторона B',
  draw: 'ничья', partial: 'частичный успех', insufficient: 'недостаточно данных',
}

const draft = computed(() => (result.value?.result ?? null) as BattleDraft | null)

const winner = computed(() => {
  const outcome = draft.value?.outcome
  if (!outcome) return ''
  const label = outcomeText[outcome] ?? outcome
  if (outcome === 'A' && sent.value.a) return `Победитель: ${sent.value.a} (сторона A).`
  if (outcome === 'B' && sent.value.b) return `Победитель: ${sent.value.b} (сторона B).`
  return `Итог: ${label}.`
})

const damageText: Record<string, string> = {
  damaged: 'повреждён', disabled: 'выведен из строя',
  destroyed: 'уничтожен', unknown: 'состояние неизвестно',
}

function list(items: string[] | undefined): string { return (items ?? []).join('; ') }

async function run() {
  busy.value = true
  error.value = ''
  result.value = null
  sent.value = { a: form.value.party_a.trim(), b: form.value.party_b.trim() }
  try {
    const out = await api.sandboxBattle(form.value)
    if (out.error) {
      error.value = 'Движок отклонил расчёт: ' + out.error
    } else {
      result.value = out
    }
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <h1 class="page-title">Тестовый бой</h1>
  <p class="page-sub">
    Изолированная песочница: настоящий расчёт движка по вашим вводным. Игра не затрагивается,
    публикации в Telegram не отправляются, результат виден только вам.
  </p>

  <div class="grid cols-2">
    <div class="card">
      <h3>Сторона A</h3>
      <label class="field"><span>Сторона (страна)</span>
        <input v-model="form.party_a" list="sandbox-countries" placeholder="СССР или SU" />
      </label>
      <label class="field"><span>Вводные</span><textarea v-model="form.brief_a" rows="5" placeholder="Силы, позиции, план…" /></label>
    </div>
    <div class="card">
      <h3>Сторона B</h3>
      <label class="field"><span>Сторона (страна)</span>
        <input v-model="form.party_b" list="sandbox-countries" placeholder="Польша или PL" />
      </label>
      <label class="field"><span>Вводные</span><textarea v-model="form.brief_b" rows="5" /></label>
    </div>
  </div>
  <datalist id="sandbox-countries">
    <option v-for="h in hints" :key="h" :value="h" />
  </datalist>

  <div class="card">
    <h3>Контекст</h3>
    <label style="display:flex; gap:8px; align-items:center; color: var(--text)">
      <input type="checkbox" style="width:auto" v-model="form.use_current_day" />
      Использовать контекст игры — только публичные данные этих двух сторон на текущий день
    </label>
    <button class="btn primary mt" :disabled="busy" @click="run">{{ busy ? 'Расчёт идёт…' : 'Запустить расчёт' }}</button>
    <p v-if="busy" class="dim mt">Расчёт может занять несколько минут. Прогресс появится в уведомлениях.</p>
    <p v-if="error" class="mt" style="color: var(--danger)">{{ error }}</p>
  </div>

  <div v-if="result" class="card">
    <h3>Результат</h3>
    <p style="font-weight: 600">{{ winner }}</p>
    <p v-if="draft?.summary">{{ draft.summary }}</p>
    <template v-for="s in draft?.sides ?? []" :key="s.side">
      <p class="mt"><strong>{{ s.side === 'A' ? 'Сторона A' : 'Сторона B' }}</strong>
        <span v-if="list(s.achieved)"> — достигнуто: {{ list(s.achieved) }}.</span>
        <span v-if="list(s.failed)"> — не удалось: {{ list(s.failed) }}.</span>
        <span v-if="list(s.breakthroughs)"> — прорывы: {{ list(s.breakthroughs) }}.</span>
      </p>
      <p v-if="s.losses?.length" class="dim">Потери:
        <template v-for="(l, i) in s.losses" :key="i">
          {{ l.pool || '—' }} {{ l.unit || '' }}: {{ l.min ?? 0 }}–{{ l.max ?? 0 }}
          <template v-if="l.basis"> ({{ l.basis }})</template><template v-if="i < s.losses.length - 1">; </template>
        </template>
      </p>
    </template>
    <p v-if="draft?.changes?.length" class="mt">Изменения на карте:
      <template v-for="(c, i) in draft.changes" :key="i">
        {{ c.region }}: {{ c.before || '—' }} → {{ c.after || '—' }}<template v-if="i < draft.changes.length - 1">; </template>
      </template>
    </p>
    <p v-if="draft?.damage?.length" class="mt">Повреждения:
      <template v-for="(d, i) in draft.damage" :key="i">
        {{ d.owner }}/{{ d.asset }} — {{ damageText[d.state ?? 'unknown'] ?? d.state }}<template v-if="i < draft.damage.length - 1">; </template>
      </template>
    </p>
    <p v-for="(c, i) in draft?.caveats ?? []" :key="i" class="dim">⚠ {{ c }}</p>
    <p class="dim">Стоимость: {{ result.cost != null ? '$' + result.cost.toFixed(4) : 'провайдер не сообщил' }}</p>
    <button class="btn" @click="run">Повторить</button>
  </div>
</template>
