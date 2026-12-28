<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type LLMCallRow, type LLMCallFull } from '../lib/api'

const rows = ref<LLMCallRow[]>([])
const detail = ref<LLMCallFull | null>(null)
const loading = ref(false)
const error = ref('')
const stage = ref('')
const task = ref('')
const status = ref('')
const from = ref('')
const to = ref('')
const offset = ref(0)
const limit = 50

onMounted(load)

async function load() {
  loading.value = true
  try {
    const out = await api.llmCalls({
      stage: stage.value, task: task.value, status: status.value,
      from: from.value ? new Date(from.value).toISOString() : '',
      to: to.value ? new Date(to.value).toISOString() : '',
      limit, offset: offset.value,
    })
    rows.value = out.calls
    error.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    loading.value = false
  }
}

async function open(id: string) {
  try {
    detail.value = await api.llmCall(id)
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}

async function page(delta: number) {
  offset.value = Math.max(0, offset.value + delta * limit)
  await load()
}

function statusBadge(s: string) {
  if (s === 'ok') return 'ok'
  if (s === 'incomplete') return 'warn'
  return 'danger'
}
</script>

<template>
  <h1 class="page-title">Запросы к ИИ</h1>
  <p class="page-sub">
    Каждая фактическая HTTP-попытка провайдера: полные тела запроса и ответа, включая инструменты,
    повторы и песочницу. Ключи и заголовки авторизации не сохраняются. Доступ только для ведущих;
    открытие записи фиксируется в аудите без текстов.
  </p>

  <div class="card">
    <div class="filters">
      <select v-model="stage" @change="load">
        <option value="">Все стадии</option>
        <option value="extract">extract</option>
        <option value="npc_plan">npc_plan</option>
        <option value="npc_select">npc_select</option>
        <option value="npc_write">npc_write</option>
        <option value="battle">battle</option>
        <option value="answer">answer</option>
        <option value="review">review</option>
        <option value="tagsuggest">tagsuggest</option>
      </select>
      <select v-model="task" @change="load">
        <option value="">Все задачи</option>
        <option value="extract">extract</option>
        <option value="npc">npc</option>
        <option value="battle">battle</option>
        <option value="answer">answer</option>
        <option value="review">review</option>
        <option value="sandbox">sandbox</option>
        <option value="other">other</option>
      </select>
      <select v-model="status" @change="load">
        <option value="">Все результаты</option>
        <option value="ok">ok</option>
        <option value="error">error</option>
        <option value="timeout">timeout</option>
        <option value="incomplete">незавершённые</option>
      </select>
      <input type="datetime-local" v-model="from" @change="load" />
      <input type="datetime-local" v-model="to" @change="load" />
      <button class="btn" @click="load">Обновить</button>
    </div>
    <p v-if="error" style="color: var(--danger)">{{ error }}</p>
    <table class="tbl" v-if="rows.length">
      <thead>
        <tr><th>Время</th><th>Модель</th><th>Стадия</th><th>Статус</th><th>HTTP</th><th>Длит.</th><th>Токены</th><th>Стоимость</th></tr>
      </thead>
      <tbody>
        <tr v-for="r in rows" :key="r.attempt_id" style="cursor: pointer" @click="open(r.attempt_id)">
          <td class="mono">{{ new Date(r.started_at).toLocaleString('ru') }}</td>
          <td>{{ r.model }}</td>
          <td>{{ r.stage }}</td>
          <td><span class="badge" :class="statusBadge(r.status)">{{ r.status }}</span></td>
          <td>{{ r.http_status || '—' }}</td>
          <td>{{ r.duration_ms }} мс</td>
          <td>{{ r.tokens_in || 0 }}/{{ r.tokens_out || 0 }}</td>
          <td>{{ r.cost_usd != null ? '$' + r.cost_usd.toFixed(4) : '—' }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else-if="!loading" class="dim">Записей нет. Журнал начинается с обновления процесса.</p>
    <div class="row mt">
      <button class="btn small" :disabled="offset === 0" @click="page(-1)">Назад</button>
      <button class="btn small" :disabled="rows.length < limit" @click="page(1)">Далее</button>
    </div>
  </div>

  <div v-if="detail" class="card">
    <h3>Попытка {{ detail.attempt_id }}</h3>
    <p class="dim mono">
      {{ new Date(detail.started_at).toLocaleString('ru') }} →
      {{ detail.finished_at ? new Date(detail.finished_at).toLocaleTimeString('ru') : 'незавершена' }}
      · {{ detail.model }} · {{ detail.stage }} · {{ detail.status }}
      · токены {{ detail.tokens_in }}/{{ detail.tokens_out }}
      · {{ detail.duration_ms }} мс
    </p>
    <p v-if="detail.error" style="color: var(--danger)">{{ detail.error }}</p>
    <h3>Запрос</h3>
    <pre class="mono" style="white-space: pre-wrap; max-height: 400px; overflow: auto">{{ detail.request_body || '(пусто)' }}</pre>
    <h3>Ответ</h3>
    <pre class="mono" style="white-space: pre-wrap; max-height: 400px; overflow: auto">{{ detail.response_body || '(нет ответа)' }}</pre>
    <button class="btn small" @click="detail = null">Закрыть</button>
  </div>
</template>
