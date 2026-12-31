<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type ImportPreview, type ImportState } from '../lib/api'

// The backend reports the chosen subset separately from everything parsed.
type ImportPreviewWithSelected = ImportPreview & { selected: number }

const file = ref<File | null>(null)
const boundaries = ref('')
const topic = ref('')
const manualIds = ref('')
const manualError = ref('')
const preview = ref<ImportPreviewWithSelected | null>(null)
const state = ref<ImportState | null>(null)
const busy = ref(false)
const error = ref('')

// parseManualIds accepts a comma/space/newline separated list of positive,
// unique message ids. The automatic «События» branch is never replaced: the
// list only adds messages the reliable chain does not already cover.
function parseManualIds(): number[] | null {
  const out: number[] = []
  const seen = new Set<number>()
  for (const token of manualIds.value.split(/[\s,;]+/)) {
    if (!token) continue
    if (!/^\d+$/.test(token)) {
      manualError.value = `некорректный ID: «${token}» — только положительные числа`
      return null
    }
    const id = Number(token)
    if (!Number.isSafeInteger(id) || id <= 0) {
      manualError.value = `некорректный ID: «${token}» — только положительные числа`
      return null
    }
    if (seen.has(id)) {
      manualError.value = `дубликат ID: ${id}`
      return null
    }
    seen.add(id)
    out.push(id)
  }
  manualError.value = ''
  return out
}

onMounted(async () => {
  state.value = await api.importState()
})

function pick(e: Event) {
  const files = (e.target as HTMLInputElement).files
  if (files && files.length) file.value = files[0]
}

async function upload() {
  if (!file.value) return
  const selected = parseManualIds()
  if (selected === null) return
  busy.value = true
  error.value = ''
  try {
    preview.value = (await api.importUpload(file.value, boundaries.value, topic.value, selected)) as ImportPreviewWithSelected
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    busy.value = false
  }
}

async function start() {
  await api.importStart()
  state.value = await api.importState()
}
async function pause() {
  await api.importPause()
  state.value = await api.importState()
}
async function resume() {
  await api.importResume()
  state.value = await api.importState()
}
async function refresh() {
  state.value = await api.importState()
}
</script>

<template>
  <h1 class="page-title">Импорт Telegram</h1>
  <p class="page-sub">
    Загрузите result.json из экспорта Telegram Desktop. Укажите тему ссылкой на любое её сообщение —
    импортируются все сообщения этой темы; остальное разбирается только по ручному отбору.
    Разбор в хронику идёт фоном существующей цепочкой.
  </p>

  <div class="card">
    <h3>1. Загрузка и превью</h3>
    <input type="file" accept="application/json,.json" @change="pick" />
    <label class="field mt"><span>Тема для импорта: ссылка на любое сообщение нужной темы (например t.me/mygame/20/456) — импортируются все сообщения этой темы, даже если её начало не попало в выгрузку</span>
      <input v-model="topic" placeholder="https://t.me/mygame/20/456" />
    </label>
    <label class="field mt"><span>Границы (ID сообщения, диапазон 12-40 или ссылка t.me) — до сообщения включительно</span>
      <input v-model="boundaries" placeholder="например 100-250" />
    </label>
    <label class="field mt"><span>Ручной выбор: ID сообщений из других веток через запятую или пробел — добавляются к выбранной теме, не заменяют её</span>
      <input v-model="manualIds" placeholder="например 15611, 15760, 16002" />
    </label>
    <p v-if="manualError" class="mt" style="color: var(--danger)">{{ manualError }}</p>
    <button class="btn primary" :disabled="busy || !file" @click="upload">{{ busy ? 'Разбор…' : 'Разобрать' }}</button>
    <p v-if="error" style="color: var(--danger)">{{ error }}</p>
  </div>

  <div v-if="preview" class="card">
    <h3>2. Превью</h3>
    <div class="row mt">
      <span class="badge">разобрано всего: {{ preview.parsed }}</span>
      <span class="badge ok">выбрано для импорта: {{ preview.selected }}</span>
      <span class="badge ok">новых: {{ preview.fresh }}</span>
      <span class="badge warn">дубликатов: {{ preview.duplicate }}</span>
      <span class="badge">надёжно в выбранной теме: {{ preview.in_topic }}</span>
    </div>
    <p class="dim mt">
      Прогресс разбора считается по выбранным сообщениям, а не по всему файлу.
    </p>
    <table class="tbl mt" v-if="preview.authors.length">
      <thead><tr><th>Автор</th><th>Имя</th><th>Сообщений</th></tr></thead>
      <tbody>
        <tr v-for="a in preview.authors" :key="a.author">
          <td class="mono">{{ a.author }}</td>
          <td>{{ a.ref || '—' }}</td>
          <td>{{ a.messages }}</td>
        </tr>
      </tbody>
    </table>
    <p class="dim mt">
      Сообщения вне выбранной темы не смешиваются автоматически: их нужно
      отобрать вручную (укажите границы или сверьтесь с превью), чтобы не импортировать чужие темы.
    </p>
    <button class="btn primary" @click="start">Подтвердить и запустить импорт</button>
  </div>

  <div v-if="state" class="card">
    <h3>3. Ход разбора</h3>
    <template v-if="state.status !== 'none'">
      <div class="row">
        <span class="badge" :class="{ ok: state.status === 'done' }">{{ state.status }}</span>
        <span>{{ state.done }} / {{ state.total }}</span>
        <span style="flex:1"></span>
        <button class="btn small" @click="pause" :disabled="state.status !== 'running'">Пауза</button>
        <button class="btn small" @click="resume" :disabled="state.status !== 'paused'">Продолжить</button>
        <button class="btn small" @click="refresh">Обновить</button>
      </div>
      <div class="progress mt"><div :style="{ width: state.total ? (state.done / state.total * 100) + '%' : '0%' }" /></div>
      <p v-if="state.error" style="color: var(--danger)">{{ state.error }}</p>
    </template>
    <p v-else class="dim">Нет активного импорта.</p>
  </div>
</template>
