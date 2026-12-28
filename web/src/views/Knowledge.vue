<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api, ApiError, type Country, type KnowledgeEffectRow, type KnowledgeChange } from '../lib/api'

const limit = 50
const rows = ref<KnowledgeEffectRow[]>([])
const version = ref(0)
const loading = ref(false)
const error = ref('')

const country = ref('')
const key = ref('')
const from = ref('')
const to = ref('')
const query = ref('')
const unresolved = ref(false)
const offset = ref(0)
const countries = ref<Country[]>([])

onMounted(async () => {
  try {
    countries.value = (await api.countries()).countries
  } catch { /* filter stays free-form */ }
  await load()
})

async function load() {
  loading.value = true
  try {
    const out = await api.knowledgeEffects({
      country: country.value, key: key.value, from: from.value, to: to.value,
      query: query.value, unresolved: unresolved.value, limit, offset: offset.value,
    })
    rows.value = out.effects ?? []
    version.value = out.version
    error.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    loading.value = false
  }
}

function applyFilters() {
  offset.value = 0
  notice.value = ''
  load()
}

async function page(delta: number) {
  offset.value = Math.max(0, offset.value + delta * limit)
  await load()
}

const countryTitle = computed(() => {
  const m = new Map(countries.value.map((c) => [c.code, c.title]))
  return (code: string) => m.get(code) ?? code
})

// Real operations of the extract; report is not a fact but an unconfirmed
// message the model saw, so it is labeled and styled separately.
const OPS = [
  { v: 'set', label: 'установить' },
  { v: 'add', label: 'изменение' },
  { v: 'end', label: 'завершение' },
  { v: 'report', label: 'неподтверждённое сообщение' },
]
const opLabel = (op: string) => OPS.find((o) => o.v === op)?.label ?? op
const isReport = (op: string) => op === 'report'

// Russian names for the known effect keys (domain.Keys); unknown keys fall
// back to their raw value.
const KEY_LABELS: Record<string, string> = {
  control: 'контроль территории',
  defense: 'оборона участка',
  personnel: 'личный состав',
  operational_aircraft: 'боевые самолёты',
  location: 'дислокация',
  readiness: 'боеготовность',
  state: 'состояние актива',
  stage: 'стадия проекта',
  promised_by: 'обещанный срок',
  status: 'статус',
  parties: 'участники соглашения',
  prime_minister: 'премьер-министр',
  policy: 'политика',
}
const KEY_OPTIONS = Object.keys(KEY_LABELS)
const keyLabel = (k: string) => KEY_LABELS[k] ?? k

// Source of the revision in Russian; unknown origins fall back to the code.
const ORIGIN_LABELS: Record<string, string> = {
  player: 'сообщение игрока', admin: 'сообщение ведущего',
  npc: 'приказ НПС', import: 'импорт', world: 'мировая сводка',
}
const originLabel = (o: string) => ORIGIN_LABELS[o] ?? o

// Records with neither effects nor unresolved fragments: show them too,
// marked as an extract without facts.
const hasFacts = (r: KnowledgeEffectRow) =>
  (r.Effects && r.Effects.length > 0) || (r.Unresolved && r.Unresolved.length > 0)

// --- fix / delete ---

const editRow = ref<KnowledgeEffectRow | null>(null)
const editIndex = ref(0)
const editValue = ref('')
const editQuote = ref('')
const editNewQuote = ref('')
const editError = ref('')
const saving = ref(false)

const delRow = ref<KnowledgeEffectRow | null>(null)
const delIndex = ref(0)
const deleting = ref(false)
const delError = ref('')

// Notice shown after a successful change: the backend starts a recount that
// calls the AI again; the list may stay stale (or empty) until it finishes.
const notice = ref('')

const REBUILD_NOTE =
  'После сохранения запустится пересчёт хроники с повторными обращениями к ИИ. ' +
  'Это может занять время, а список здесь обновится не сразу и может временно стать пустым.'

function startEdit(r: KnowledgeEffectRow, i: number) {
  const e = r.Effects?.[i]
  if (!e) return
  editRow.value = r
  editIndex.value = i
  editValue.value = e.value
  editQuote.value = e.quote
  editNewQuote.value = ''
  editError.value = ''
}

function startDelete(r: KnowledgeEffectRow, i: number) {
  delRow.value = r
  delIndex.value = i
  delError.value = ''
}

function changeReq(r: KnowledgeEffectRow, i: number): KnowledgeChange | null {
  const e = r.Effects?.[i]
  if (!e) return null
  return {
    msg_id: r.Msg, rev: r.Rev, generation: r.Generation, version: version.value,
    index: i, subject: e.subject, key: e.key, op: e.op, quote: e.quote,
    value: e.value, new_quote: '',
  }
}

async function saveEdit() {
  const r = editRow.value
  if (!r) return
  saving.value = true
  editError.value = ''
  try {
    const base = changeReq(r, editIndex.value)!
    await api.knowledgeFix({ ...base, value: editValue.value, new_quote: editNewQuote.value })
    editRow.value = null
    notice.value = 'Правка сохранена: запущен пересчёт хроники с обращениями к ИИ. Список обновится не сразу и может пока быть пустым.'
    await load()
  } catch (e) {
    editError.value = e instanceof ApiError ? e.message : 'ошибка'
  } finally {
    saving.value = false
  }
}

async function confirmDelete() {
  const r = delRow.value
  if (!r) return
  deleting.value = true
  delError.value = ''
  try {
    await api.knowledgeDeleteFact(changeReq(r, delIndex.value)!)
    delRow.value = null
    notice.value = 'Факт удалён: запущен пересчёт хроники с обращениями к ИИ. Список обновится не сразу и может пока быть пустым.'
    await load()
  } catch (e) {
    delError.value = e instanceof ApiError ? e.message : 'ошибка'
  } finally {
    deleting.value = false
  }
}

const editEffect = computed(() => editRow.value?.Effects?.[editIndex.value] ?? null)
const delEffect = computed(() => delRow.value?.Effects?.[delIndex.value] ?? null)
</script>

<template>
  <h1 class="page-title">Знания ИИ</h1>
  <p class="page-sub">
    Разбор публичных отчётов моделью: какие факты извлечены и из какой цитаты в сообщении.
    Это отчёты участников — не подтверждённые сообщения и не намерения; операции вида
    «неподтверждённое сообщение» помечены отдельно, и их не стоит считать установленным фактом.
    Фрагменты, которые модель не разобрала, показаны отдельно. Значение или цитату факта
    можно исправить, неверный факт — удалить.
  </p>

  <div class="card">
    <div class="filters">
      <select v-model="country" @change="applyFilters">
        <option value="">Все страны</option>
        <option v-for="c in countries" :key="c.code" :value="c.code">
          {{ c.title || c.code }}
        </option>
      </select>
      <select v-model="key" @change="applyFilters">
        <option value="">Все ключи</option>
        <option v-for="k in KEY_OPTIONS" :key="k" :value="k">{{ KEY_LABELS[k] }} ({{ k }})</option>
      </select>
      <input v-model="query" placeholder="поиск по тексту" @change="applyFilters" />
      <input type="date" v-model="from" @change="applyFilters" />
      <input type="date" v-model="to" @change="applyFilters" />
      <label class="kn-check">
        <input type="checkbox" v-model="unresolved" @change="applyFilters" />
        только неразобранные
      </label>
      <button class="btn" @click="applyFilters">Обновить</button>
    </div>

    <p v-if="notice" class="kn-notice">{{ notice }}</p>
    <p v-if="error" class="kn-error">{{ error }}</p>
    <p v-if="loading" class="dim">Загрузка…</p>

    <template v-else>
      <div v-if="!rows.length" class="dim">
        Записей нет. Проверьте фильтры — либо разборы за выбранный период отсутствуют.
      </div>

      <div v-for="r in rows" :key="`${r.Msg}.${r.Rev}`" class="kn-rec">
        <div class="kn-rec-head">
          <span class="kn-day mono">{{ r.Day }}</span>
          <span class="kn-country">{{ countryTitle(r.Country) || r.Country || '—' }}</span>
          <span class="dim kn-origin">{{ originLabel(r.Origin) }}</span>
          <span class="dim mono kn-msg">сообщение {{ r.Msg }}</span>
        </div>

        <template v-if="r.Effects && r.Effects.length">
          <div v-for="(e, i) in r.Effects" :key="i" class="kn-eff" :class="{ 'kn-eff-report': isReport(e.op) }">
            <div class="kn-eff-main">
              <span class="badge" :class="{ warn: isReport(e.op) }">{{ opLabel(e.op) }}</span>
              <span class="kn-subj mono">{{ e.subject }}</span>
              <span class="dim">·</span>
              <span :title="e.key">{{ keyLabel(e.key) }}</span>
              <span v-if="e.at" class="dim mono" :title="'внутренняя дата события'">с {{ e.at }}</span>
              <span class="kn-value">{{ e.value }}</span>
            </div>
            <blockquote class="kn-quote" v-if="e.quote">«{{ e.quote }}»</blockquote>
            <div class="row kn-eff-actions">
              <button class="btn small" @click="startEdit(r, i)">Исправить</button>
              <button class="btn small danger" @click="startDelete(r, i)">Удалить факт</button>
            </div>
          </div>
        </template>

        <p v-if="!hasFacts(r)" class="dim kn-none">
          Модель не извлекла фактов из этого сообщения.
        </p>

        <details v-if="r.Unresolved && r.Unresolved.length" class="kn-unres">
          <summary>Неразобранные фрагменты ({{ r.Unresolved.length }})</summary>
          <p v-for="(u, i) in r.Unresolved" :key="i" class="kn-unres-item">«{{ u }}»</p>
        </details>

        <details class="kn-src">
          <summary>Исходное сообщение</summary>
          <p class="kn-src-body">{{ r.Body }}</p>
        </details>
      </div>

      <div class="row mt" v-if="rows.length">
        <button class="btn small" :disabled="offset === 0" @click="page(-1)">Назад</button>
        <button class="btn small" :disabled="rows.length < limit" @click="page(1)">Далее</button>
      </div>
    </template>
  </div>

  <!-- Fix dialog -->
  <div v-if="editRow && editEffect" class="kn-modal-bg" @click.self="editRow = null">
    <div class="card kn-modal">
      <h3>Исправить факт</h3>
      <p class="dim mono kn-modal-meta">
        сообщение {{ editRow.Msg }} · {{ editEffect.subject }} ·
        {{ keyLabel(editEffect.key) }} · {{ opLabel(editEffect.op) }}
      </p>
      <label class="fld-label">Значение</label>
      <input v-model="editValue" />
      <label class="fld-label">Цитата из сообщения</label>
      <p class="kn-quote">«{{ editEffect.quote }}»</p>
      <label class="fld-label">
        Новая цитата <span class="dim">(необязательно; должна быть точным фрагментом исходного сообщения)</span>
      </label>
      <textarea v-model="editNewQuote" rows="3"></textarea>
      <p class="kn-warn">{{ REBUILD_NOTE }}</p>
      <p v-if="editError" class="kn-error">{{ editError }}</p>
      <div class="row">
        <button class="btn primary" :disabled="saving || !editValue.trim()" @click="saveEdit">
          {{ saving ? 'Сохранение…' : 'Сохранить' }}
        </button>
        <button class="btn" :disabled="saving" @click="editRow = null">Отмена</button>
      </div>
    </div>
  </div>

  <!-- Delete confirmation -->
  <div v-if="delRow && delEffect" class="kn-modal-bg" @click.self="delRow = null">
    <div class="card kn-modal">
      <h3>Удалить факт?</h3>
      <p class="mono kn-modal-meta">
        {{ delEffect.subject }} · {{ keyLabel(delEffect.key) }} · {{ delEffect.value }}
      </p>
      <blockquote class="kn-quote" v-if="delEffect.quote">«{{ delEffect.quote }}»</blockquote>
      <p class="kn-warn">
        Факт исчезнет из знаний. {{ REBUILD_NOTE }} Исходное сообщение останется без изменений.
      </p>
      <p v-if="delError" class="kn-error">{{ delError }}</p>
      <div class="row">
        <button class="btn danger" :disabled="deleting" @click="confirmDelete">
          {{ deleting ? 'Удаление…' : 'Удалить' }}
        </button>
        <button class="btn" :disabled="deleting" @click="delRow = null">Отмена</button>
      </div>
    </div>
  </div>
</template>

<style>
.kn-check { display: flex; align-items: center; gap: 6px; font-size: 14px; }
.kn-error { color: var(--danger); }
.kn-notice {
  color: var(--ok); border: 1px solid var(--border); border-radius: var(--radius);
  padding: 8px 12px; margin-bottom: 12px; font-size: 13px;
}
.kn-warn { color: var(--danger); font-size: 13px; }
.kn-rec { border: 1px solid var(--border); border-radius: var(--radius); padding: 10px 12px; margin-bottom: 10px; }
.kn-rec-head { display: flex; gap: 10px; flex-wrap: wrap; align-items: baseline; margin-bottom: 6px; }
.kn-country { font-weight: 600; }
.kn-origin { font-size: 13px; }
.kn-msg { font-size: 12px; margin-left: auto; }
.kn-eff { border-top: 1px solid var(--border); padding: 8px 0 6px; }
.kn-eff:first-of-type { border-top: none; }
.kn-eff-main { display: flex; gap: 8px; flex-wrap: wrap; align-items: baseline; }
.kn-subj { font-weight: 600; }
.kn-value { font-weight: 600; color: var(--accent); }
.kn-quote {
  margin: 6px 0; padding: 4px 10px; border-left: 3px solid var(--border);
  color: var(--text-dim); font-size: 13px; white-space: pre-wrap; word-break: break-word;
}
.kn-eff-actions { margin-top: 4px; }
.kn-eff-report { opacity: 0.85; }
.kn-eff-report .kn-value { color: var(--text-dim); font-style: italic; }
.kn-none { margin: 4px 0; }
.kn-unres, .kn-src { margin-top: 6px; }
.kn-unres summary, .kn-src summary { cursor: pointer; font-size: 13px; color: var(--text-dim); }
.kn-unres summary:hover, .kn-src summary:hover { color: var(--text); }
.kn-unres-item { margin: 6px 0 0 14px; color: var(--text-dim); font-size: 13px; }
.kn-src-body { margin: 8px 0 0; white-space: pre-wrap; word-break: break-word; }
.kn-modal-bg {
  position: fixed; inset: 0; background: rgba(0,0,0,0.5);
  display: flex; align-items: flex-start; justify-content: center;
  padding: 40px 16px; overflow: auto; z-index: 10;
}
.kn-modal { width: 100%; max-width: 560px; }
.kn-modal .fld-label { display: block; margin: 12px 0 4px; font-weight: 600; font-size: 13px; }
.kn-modal textarea { width: 100%; }
.kn-modal-meta { font-size: 12px; margin: 0 0 6px; }
.kn-modal input { width: 100%; }
@media (max-width: 720px) {
  .kn-msg { margin-left: 0; width: 100%; }
  .kn-modal-bg { padding: 16px 8px; }
}
</style>
