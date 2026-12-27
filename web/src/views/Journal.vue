<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type EventRow } from '../lib/api'

const stats = ref<Record<string, number> | null>(null)
const events = ref<EventRow[]>([])

onMounted(async () => {
  stats.value = await api.stats()
  events.value = (await api.journal()).events
})
</script>

<template>
  <h1 class="page-title">Журнал</h1>
  <p class="page-sub">Статистика проекта и последние записи.</p>
  <div class="card" v-if="stats">
    <h3>Статистика</h3>
    <pre class="mono">{{ stats }}</pre>
  </div>
  <div class="card">
    <h3>Последние события</h3>
    <table class="tbl">
      <thead><tr><th>Дата</th><th>Тип</th><th>Текст</th></tr></thead>
      <tbody>
        <tr v-for="e in events" :key="e.msg_id + '.' + e.rev">
          <td class="mono">{{ e.day }}</td>
          <td><span class="badge">{{ e.origin }}</span></td>
          <td>{{ e.body.length > 100 ? e.body.slice(0, 100) + '…' : e.body }}</td>
        </tr>
      </tbody>
    </table>
  </div>
</template>
