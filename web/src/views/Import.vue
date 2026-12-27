<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type ImportPreview, type ImportState } from '../lib/api'

const file = ref<File | null>(null)
const boundaries = ref('')
const preview = ref<ImportPreview | null>(null)
const state = ref<ImportState | null>(null)
const busy = ref(false)
const error = ref('')

onMounted(async () => {
  state.value = await api.importState()
})

function pick(e: Event) {
  const files = (e.target as HTMLInputElement).files
  if (files && files.length) file.value = files[0]
}

async function upload() {
  if (!file.value) return
  busy.value = true
  error.value = ''
  try {
    preview.value = await api.importUpload(file.value, boundaries.value, [])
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
    Загрузите result.json из экспорта Telegram Desktop. В «События» попадают сообщения,
    надёжно привязанные к зарегистрированной теме; остальное разбирается только по ручному отбору.
    Разбор в хронику идёт фоном существующей цепочкой.
  </p>

  <div class="card">
    <h3>1. Загрузка и превью</h3>
    <input type="file" accept="application/json,.json" @change="pick" />
    <label class="field mt"><span>Границы (ID сообщения, диапазон 12-40 или ссылка t.me) — до сообщения включительно</span>
      <input v-model="boundaries" placeholder="например 100-250" />
    </label>
    <button class="btn primary" :disabled="busy || !file" @click="upload">{{ busy ? 'Разбор…' : 'Разобрать' }}</button>
    <p v-if="error" style="color: var(--danger)">{{ error }}</p>
  </div>

  <div v-if="preview" class="card">
    <h3>2. Превью</h3>
    <div class="row mt">
      <span class="badge">разобрано: {{ preview.parsed }}</span>
      <span class="badge ok">новых: {{ preview.fresh }}</span>
      <span class="badge warn">дубликатов: {{ preview.duplicate }}</span>
      <span class="badge">надёжно в «Событиях»: {{ preview.in_topic }}</span>
    </div>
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
      Сообщения вне зарегистрированной темы не смешиваются автоматически: их нужно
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
