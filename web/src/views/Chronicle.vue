<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type EventRow } from '../lib/api'

// Chronicle: stored events in chronological order with per-country filters.
const country = ref('')
const from = ref('')
const to = ref('')
const events = ref<EventRow[]>([])
const error = ref('')

onMounted(load)
async function load() {
  try {
    const out = await api.events({ country: country.value, from: from.value, to: to.value, limit: 500 })
    events.value = out.events.slice().reverse()
    error.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}
</script>

<template>
  <h1 class="page-title">Хроника</h1>
  <p class="page-sub">История событий по датам, с источниками и видимостью для стран.</p>
  <div class="card">
    <div class="filters">
      <select v-model="country" @change="load">
        <option value="">Все страны</option>
      </select>
      <input type="date" v-model="from" @change="load" />
      <input type="date" v-model="to" @change="load" />
    </div>
    <p v-if="error" style="color: var(--danger)">{{ error }}</p>
    <table class="tbl" v-if="events.length">
      <thead><tr><th>Игровой день</th><th>Опубликовано</th><th>Страна</th><th>Автор</th><th>Текст</th></tr></thead>
      <tbody>
        <tr v-for="e in events" :key="e.msg_id + '.' + e.rev">
          <td class="mono">{{ e.day }}</td>
          <td class="dim">{{ new Date(e.posted_at).toLocaleDateString('ru') }}</td>
          <td>{{ e.country || '—' }}</td>
          <td>{{ e.sender_tag || e.author_id }}</td>
          <td style="max-width: 480px">{{ e.body }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else class="dim">Нет записей за выбранный период.</p>
  </div>
</template>
