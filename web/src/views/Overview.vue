<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type Overview as OV, type EventRow, type KnowledgePage } from '../lib/api'

const ov = ref<OV | null>(null)
const country = ref('')
const query = ref('')
const events = ref<EventRow[]>([])
const detail = ref<EventRow | null>(null)
const showAdd = ref(false)
const addForm = ref({ country: '', day: '', text: '', source: '' })
const error = ref('')

// Knowledge view: what the model is allowed to know about the selected
// country, computed from the snapshot — no LLM cost.
const knCountry = ref('')
const knQuery = ref('')
const page = ref<KnowledgePage | null>(null)
const knLoading = ref(false)

onMounted(async () => {
  ov.value = await api.overview()
  await search()
  await loadKnowledge()
})

async function search() {
  try {
    const out = await api.events({ country: country.value, query: query.value })
    events.value = out.events
    error.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}

async function loadKnowledge() {
  knLoading.value = true
  try {
    page.value = await api.knowledge(knCountry.value, knQuery.value)
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    knLoading.value = false
  }
}

function sourceById(id: string) {
  return page.value?.sources.find((s) => s.id === id)
}

async function addEvent() {
  try {
    await api.addEvent(addForm.value)
    showAdd.value = false
    addForm.value = { country: '', day: '', text: '', source: '' }
    await search()
    await loadKnowledge()
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}
</script>

<template>
  <h1 class="page-title">Обзор</h1>
  <p class="page-sub" v-if="ov">
    Текущий игровой день: <b>{{ ov.day }}</b> · событий в базе: {{ ov.counts.events }}
  </p>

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
  </div>

  <div class="card">
    <h3>События</h3>
    <div class="filters">
      <select v-model="country" @change="search">
        <option value="">Все страны</option>
        <option v-for="c in ov?.countries ?? []" :key="c.code" :value="c.code">{{ c.code }} — {{ c.title }}</option>
      </select>
      <input v-model="query" placeholder="Поиск по тексту…" @keyup.enter="search" />
      <button class="btn" @click="search">Найти</button>
      <button class="btn primary" @click="showAdd = !showAdd">Добавить событие</button>
    </div>

    <div v-if="showAdd" class="card">
      <h3>Ручное событие с источником</h3>
      <div class="grid cols-2">
        <label class="field"><span>Страна</span>
          <select v-model="addForm.country">
            <option value="">—</option>
            <option v-for="c in ov?.countries ?? []" :key="c.code" :value="c.code">{{ c.code }}</option>
          </select>
        </label>
        <label class="field"><span>Игровая дата (ГГГГ-ММ-ДД)</span><input v-model="addForm.day" placeholder="1936-03-05" /></label>
      </div>
      <label class="field"><span>Текст события</span><textarea v-model="addForm.text" rows="3" /></label>
      <label class="field"><span>Источник</span><input v-model="addForm.source" placeholder="сообщение, ссылка или документ" /></label>
      <button class="btn primary" @click="addEvent">Сохранить</button>
    </div>

    <p v-if="error" style="color: var(--danger)">{{ error }}</p>

    <table class="tbl mt" v-if="events.length">
      <thead>
        <tr><th>Дата</th><th>Страна</th><th>Тип</th><th>Тег автора</th><th>Текст</th></tr>
      </thead>
      <tbody>
        <tr v-for="e in events" :key="e.msg_id + '.' + e.rev" @click="detail = e" style="cursor: pointer">
          <td class="mono">{{ e.day }}</td>
          <td>{{ e.country || '—' }}</td>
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
