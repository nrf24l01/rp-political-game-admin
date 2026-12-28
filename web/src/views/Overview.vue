<script setup lang="ts">
import { onMounted, onBeforeUnmount, ref } from 'vue'
import { api, type Overview as OV, type EventRow, type KnowledgePage } from '../lib/api'

const ov = ref<OV | null>(null)
const country = ref('')
// Multi-select: several countries in one filter.
const selCountries = ref<string[]>([])
const query = ref('')
const events = ref<EventRow[]>([])
const detail = ref<EventRow | null>(null)
const showAdd = ref(false)
const addForm = ref<{ country: string; countries: string[]; day: string; text: string; source: string }>({ country: '', countries: [], day: '', text: '', source: '' })
// Independent per-block errors: a failing block never hides the others.
const eventsError = ref('')
const ovError = ref('')
const addError = ref('')

// Knowledge view: what the model is allowed to know about the selected
// country, computed from the snapshot — no LLM cost.
const knCountry = ref('')
const knQuery = ref('')
const page = ref<KnowledgePage | null>(null)
const knLoading = ref(false)
const knError = ref('')

// Import parse status lives on the overview too.
const importStatus = ref<ImportStateLite | null>(null)
interface ImportStateLite { id?: string; status: string; total: number; done: number; error?: string }
const importError = ref('')

// Post parse statuses (the extraction pipeline, not the import).
const parse = ref<ParseStatusLite | null>(null)
interface ParseStatusLite { posts: Record<string, string>; pending: number; active: number; done: number; failed: number; total: number }
const parseError = ref('')

onMounted(async () => {
  // Promise.allSettled: one failing block never blocks the rest.
  const [ovRes, evRes, knRes, impRes, parseRes] = await Promise.allSettled([
    api.overview(),
    api.events({ countries: selCountries.value, country: country.value, query: query.value }),
    api.knowledge(knCountry.value, knQuery.value),
    api.importState(),
    api.parseStatus(),
  ])
  if (ovRes.status === 'fulfilled') {
    ov.value = ovRes.value
    ovError.value = ''
  } else {
    ovError.value = errText(ovRes.reason)
  }
  if (evRes.status === 'fulfilled') {
    events.value = evRes.value.events
    eventsError.value = ''
  } else {
    eventsError.value = errText(evRes.reason)
  }
  if (knRes.status === 'fulfilled') {
    page.value = knRes.value
    knError.value = ''
  } else {
    knError.value = errText(knRes.reason)
  }
  if (impRes.status === 'fulfilled') {
    importStatus.value = impRes.value
    importError.value = ''
  } else {
    importError.value = errText(impRes.reason)
  }
  if (parseRes.status === 'fulfilled') {
    parse.value = parseRes.value
    parseError.value = ''
  } else {
    parseError.value = errText(parseRes.reason)
  }
})

function parseBadge(status?: string) {
  if (!status || status === 'superseded') return ''
  if (status === 'done' || status === 'accepted' || status === 'sending') return 'ok'
  if (status === 'pending') return 'warn'
  if (status === 'active') return 'warn'
  return 'danger'
}

function errText(e: unknown): string {
  return e instanceof Error ? e.message : 'ошибка'
}

async function search() {
  try {
    const out = await api.events({ countries: selCountries.value, country: country.value, query: query.value })
    events.value = out.events
    eventsError.value = ''
  } catch (e) {
    eventsError.value = errText(e)
  }
}

async function loadKnowledge() {
  knLoading.value = true
  try {
    page.value = await api.knowledge(knCountry.value, knQuery.value)
    knError.value = ''
  } catch (e) {
    knError.value = errText(e)
  } finally {
    knLoading.value = false
  }
}

async function refreshImport() {
  try {
    importStatus.value = await api.importState()
    importError.value = ''
  } catch (e) {
    importError.value = errText(e)
  }
}

async function addEvent() {
  try {
    await api.addEvent({ ...addForm.value, countries: selCountries.value })
    showAdd.value = false
    addForm.value = { country: '', day: '', text: '', source: '' }
    addError.value = ''
    await search()
    await loadKnowledge()
  } catch (e) {
    addError.value = errText(e)
  }
}
</script>

<template>
  <h1 class="page-title">Обзор</h1>
  <p class="page-sub" v-if="ov">
    Текущий игровой день: <b>{{ ov.day }}</b> · событий в базе: {{ ov.counts.events }}
  </p>
  <p v-else-if="ovError" style="color: var(--danger)">Обзор: {{ ovError }}</p>

  <div class="card">
    <h3>Что знает нейронка о выбранной стране</h3>
    <p class="dim">
      Факты и источники из снимка мира на {{ page?.day }} (снимок #{{ page?.snapshot }}) — та же выборка и та же
      видимость, которую использует контекст страны. Чистое чтение базы: запросы к модели не расходуются.
    </p>
    <div class="filters">
      <select v-model="knCountry" @change="loadKnowledge">
        <option value="">Полный вид ведущего</option>
        <option v-for="c in ov?.countries ?? []" :key="c.code" :value="c.code">{{ c.code }} — {{ c.title }}</option>
      </select>
      <input v-model="knQuery" placeholder="Поиск по фактам и событиям…" @keyup.enter="loadKnowledge" />
      <button class="btn" @click="loadKnowledge">Показать</button>
    </div>
    <div v-if="page" class="grid cols-2 mt">
      <div>
        <h3>Факты состояния ({{ page.facts.length }})</h3>
        <table class="tbl" v-if="page.facts.length">
          <thead><tr><th>Субъект</th><th>Ключ</th><th>Значение</th><th>Источник</th></tr></thead>
          <tbody>
            <tr v-for="f in page.facts" :key="f.subject + f.key + f.ref + f.since">
              <td class="mono">{{ f.subject }}</td>
              <td>{{ f.key }}</td>
              <td>{{ f.value }} <span v-if="f.until" class="dim">(до {{ f.until }})</span></td>
              <td class="mono dim">{{ f.ref }}</td>
            </tr>
          </tbody>
        </table>
        <p v-else class="dim">Фактов на эту дату нет.</p>
      </div>
      <div>
        <h3>Источники ({{ page.sources.length }})</h3>
        <table class="tbl" v-if="page.sources.length">
          <thead><tr><th>ID</th><th>Текст</th><th>Автор</th></tr></thead>
          <tbody>
            <tr v-for="s in page.sources" :key="s.id">
              <td class="mono">{{ s.id }}</td>
              <td>{{ s.text.length > 90 ? s.text.slice(0, 90) + '…' : s.text }}</td>
              <td>
                <span v-if="s.author_tag">{{ s.author_tag }}</span>
                <span v-else class="dim">{{ s.author || '—' }}</span>
              </td>
            </tr>
          </tbody>
        </table>
        <p v-else class="dim">Источников не найдено.</p>
      </div>
    </div>
    <p v-if="knLoading" class="dim mt">Загрузка…</p>
    <p v-if="knError" class="mt" style="color: var(--danger)">Раздел знаний: {{ knError }}</p>
  </div>

  <div class="card">
    <h3>Разбор импорта</h3>
    <p v-if="importStatus && importStatus.status !== 'none'" class="row">
      <span class="badge" :class="{ ok: importStatus.status === 'done' }">{{ importStatus.status }}</span>
      <span>{{ importStatus.done }} / {{ importStatus.total }}</span>
      <button class="btn small" @click="refreshImport">Обновить</button>
    </p>
    <p v-else class="dim">Активного разбора нет.</p>
    <p v-if="importStatus?.error" style="color: var(--danger)">{{ importStatus.error }}</p>
    <p v-if="importError" style="color: var(--danger)">Статус разбора: {{ importError }}</p>
  </div>

  <div class="card">
    <h3>Разбор постов</h3>
    <p v-if="parse" class="row">
      <span class="badge">всего: {{ parse.total }}</span>
      <span class="badge warn">ожидают: {{ parse.pending }}</span>
      <span class="badge warn">в работе: {{ parse.active }}</span>
      <span class="badge ok">разобрано: {{ parse.done }}</span>
      <span class="badge danger">ошибки: {{ parse.failed }}</span>
    </p>
    <p v-else-if="parseError" style="color: var(--danger)">Разбор: {{ parseError }}</p>
    <p v-else class="dim">Статус разбора появится после первых постов.</p>
  </div>

  <div class="card">
    <h3>События</h3>
    <div class="filters">
      <select v-model="selCountries" multiple size="4" style="min-width: 180px">
        <option v-for="c in ov?.countries ?? []" :key="c.code" :value="c.code">{{ c.code }} — {{ c.title }}</option>
      </select>
      <input v-model="query" placeholder="Поиск по тексту…" @keyup.enter="search" />
      <button class="btn" @click="search">Найти</button>
      <button class="btn" v-if="selCountries.length" @click="selCountries = []; search()">Сбросить</button>
      <button class="btn primary" @click="showAdd = !showAdd">Добавить событие</button>
    </div>

    <div v-if="showAdd" class="card">
      <h3>Ручное событие с источником</h3>
      <div class="grid cols-2">
        <label class="field"><span>Затронутые страны (можно несколько)</span>
          <select v-model="addForm.countries" multiple size="4">
            <option v-for="c in ov?.countries ?? []" :key="c.code" :value="c.code">{{ c.code }} — {{ c.title }}</option>
          </select>
        </label>
        <label class="field"><span>Игровая дата (ГГГГ-ММ-ДД)</span><input v-model="addForm.day" placeholder="1936-03-05" /></label>
      </div>
      <label class="field"><span>Текст события</span><textarea v-model="addForm.text" rows="3" /></label>
      <label class="field"><span>Источник</span><input v-model="addForm.source" placeholder="сообщение, ссылка или документ" /></label>
      <button class="btn primary" @click="addEvent">Сохранить</button>
      <p v-if="addError" style="color: var(--danger)">{{ addError }}</p>
    </div>

    <p v-if="eventsError" style="color: var(--danger)">События: {{ eventsError }}</p>

    <table class="tbl mt" v-if="events.length">
      <thead>
        <tr><th>Дата</th><th>Автор</th><th>Затронуто</th><th>Разбор</th><th>Тип</th><th>Тег автора</th><th>Текст</th></tr>
      </thead>
      <tbody>
        <tr v-for="e in events" :key="e.msg_id + '.' + e.rev" @click="detail = e" style="cursor: pointer">
          <td class="mono">{{ e.day }}</td>
          <td>{{ e.country || '—' }}</td>
          <td class="mono">{{ e.affected || '—' }}</td>
          <td><span class="badge" :class="parseBadge(parse?.posts?.[String(e.msg_id)])">{{ parse?.posts?.[String(e.msg_id)] || '—' }}</span></td>
          <td><span class="badge">{{ e.origin }}</span></td>
          <td>{{ e.sender_tag || '—' }}</td>
          <td>{{ e.body.length > 120 ? e.body.slice(0, 120) + '…' : e.body }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else class="dim">Событий пока нет.</p>
  </div>

  <div v-if="detail" class="card">
    <h3>Событие #{{ detail.msg_id }} · ревизия {{ detail.rev }}</h3>
    <p class="dim mono">день {{ detail.day }} · опубликовано {{ new Date(detail.posted_at).toLocaleString('ru') }}</p>
    <p style="white-space: pre-wrap">{{ detail.body }}</p>
    <p class="dim">
      Автор: {{ detail.author_id }} <span v-if="detail.sender_tag">· тег: {{ detail.sender_tag }}</span>
      · страна: {{ detail.country || '—' }} · происхождение: {{ detail.origin }}
    </p>
    <button class="btn small" @click="detail = null">Закрыть</button>
  </div>
</template>
