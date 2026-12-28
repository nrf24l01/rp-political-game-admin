<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { api, type LLMCallRow, type LLMCallFull } from '../lib/api'
import { parseRequest, parseResponse, buildInputNodes, buildOutputNodes, buildToolNodes, type FieldNode } from '../lib/llmlog'
import RawJson from '../components/llmlog/RawJson.vue'
import FieldList from '../components/llmlog/FieldList.vue'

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
      offset: offset.value, limit,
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

// Понятная задача стадии: что модель делала в этом вызове.
const STAGE_TASKS: Record<string, string> = {
  extract: 'Извлечение событий из сообщения игрока: модель читает источник и контекст, возвращает effects и unresolved.',
  npc_plan: 'Планирование действий НПС: модель выбирает, что делает страна на игровую дату.',
  npc_select: 'Выбор варианта поведения НПС из ограниченного списка.',
  npc_write: 'Написание приказа НПС выбранным вариантом.',
  battle: 'Арбитраж боя: модель сопоставляет заявки сторон A и B с подтверждённой историей и выносит исход.',
  answer: 'Ответ на вопрос ведущего по публичной истории игры.',
  review: 'Проверка черновика на противоречия истории перед публикацией.',
  tagsuggest: 'Подсказка привязки тега игрока к стране.',
}
// Короткое имя стадии для таблицы.
const STAGE_SHORT: Record<string, string> = {
  extract: 'Извлечение', npc_plan: 'План НПС', npc_select: 'Выбор НПС', npc_write: 'Приказ НПС',
  battle: 'Бой', answer: 'Ответ', review: 'Проверка', tagsuggest: 'Тег',
}

const parsedReq = computed(() => parseRequest(detail.value?.request_body ?? ''))
const parsedResp = computed(() => parseResponse(detail.value?.response_body ?? ''))
// Задача стадии: первое user-сообщение с вложенным input.
const inputNodes = computed<FieldNode[]>(() => {
  const task = parsedReq.value.messages.find((m) => m.role === 'user' && m.input)
  return task?.input ? buildInputNodes(task.input) : []
})
// Дополнительные user-сообщения без input (повторы, текстовые задачи).
const extraUserMsgs = computed(() =>
  parsedReq.value.messages.filter((m) => m.role === 'user' && !m.input))
// Результаты инструментов (role=tool) в читабельном виде.
const toolResults = computed(() =>
  parsedReq.value.messages
    .map((m, i) => ({ m, i }))
    .filter(({ m }) => m.role === 'tool')
    .map(({ m, i }) => ({
      name: m.name || `результат ${i + 1}`,
      nodes: buildToolNodes(m.resultJson),
      text: m.resultJson == null ? m.text : '',
    })))
const outputNodes = computed<FieldNode[]>(() => {
  const j = parsedResp.value.contentJson
  return j && typeof j === 'object' && !Array.isArray(j) ? buildOutputNodes(j as Record<string, unknown>) : []
})
const taskTitle = computed(() => {
  const d = detail.value
  if (!d) return ''
  return STAGE_TASKS[d.stage] ?? `Стадия «${d.stage}»`
})

function fmtTokens(u: { prompt: number; completion: number; total: number } | null) {
  return u ? `${u.total} (вход ${u.prompt}, выход ${u.completion})` : 'нет в ответе'
}

function toolName(i: number, name: string) {
  return `Вызов ${i + 1}: ${name || '(без имени)'}`
}
</script>

<template>
  <h1 class="page-title">Запросы к ИИ</h1>
  <p class="page-sub">
    Журнал вызовов модели в читаемом виде: задача, входные данные, вызовы инструментов и ответ.
    Полный JSON провайдера — в сворачиваемых деталях. Ключи и заголовки авторизации не сохраняются;
    доступ только для ведущих, открытие записи фиксируется в аудите.
  </p>

  <div class="card">
    <div class="filters">
      <select v-model="stage" @change="load">
        <option value="">Все стадии</option>
        <option value="extract">Извлечение событий</option>
        <option value="npc_plan">План НПС</option>
        <option value="npc_select">Выбор НПС</option>
        <option value="npc_write">Приказ НПС</option>
        <option value="battle">Бой</option>
        <option value="answer">Ответ на вопрос</option>
        <option value="review">Проверка</option>
        <option value="tagsuggest">Подсказка тега</option>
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
    <div class="llm-tablewrap" v-if="rows.length">
      <table class="tbl">
        <thead>
          <tr><th>Время</th><th>Модель</th><th>Стадия</th><th>Статус</th><th>HTTP</th><th>Длит.</th><th>Токены</th><th>Стоимость</th></tr>
        </thead>
        <tbody>
          <tr v-for="r in rows" :key="r.attempt_id" style="cursor: pointer" @click="open(r.attempt_id)">
            <td class="mono">{{ new Date(r.started_at).toLocaleString('ru') }}</td>
            <td>{{ r.model }}</td>
            <td>{{ STAGE_SHORT[r.stage] ?? r.stage }}</td>
            <td><span class="badge" :class="statusBadge(r.status)">{{ r.status }}</span></td>
            <td>{{ r.http_status || '—' }}</td>
            <td>{{ r.duration_ms }} мс</td>
            <td>{{ r.tokens_in || 0 }}/{{ r.tokens_out || 0 }}</td>
            <td>{{ r.cost_usd != null ? '$' + r.cost_usd.toFixed(4) : '—' }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <p v-else-if="!loading" class="dim">Записей нет. Журнал начинается с обновления процесса.</p>
    <div class="row mt">
      <button class="btn small" :disabled="offset === 0" @click="page(-1)">Назад</button>
      <button class="btn small" :disabled="rows.length < limit" @click="page(1)">Далее</button>
    </div>
  </div>

  <div v-if="detail" class="card">
    <div class="llm-head">
      <h3>{{ taskTitle }}</h3>
      <button class="btn small" @click="detail = null">Закрыть</button>
    </div>
    <p class="dim mono llm-meta">
      Попытка {{ detail.attempt_id }} · {{ new Date(detail.started_at).toLocaleString('ru') }}
      → {{ detail.finished_at ? new Date(detail.finished_at).toLocaleTimeString('ru') : 'незавершена' }}
      · модель {{ detail.model }} · статус {{ detail.status }} · HTTP {{ detail.http_status || '—' }}
      · {{ detail.duration_ms }} мс
    </p>

    <div class="llm-stats">
      <span>Токены по журналу: {{ detail.tokens_in || 0 }} вход / {{ detail.tokens_out || 0 }} выход</span>
      <span>Токены по ответу: {{ fmtTokens(parsedResp.usage) }}</span>
      <span>Стоимость: {{ detail.cost_usd != null ? '$' + detail.cost_usd.toFixed(4) : '—' }}</span>
      <span v-if="parsedResp.finishReason">Причина завершения: {{ parsedResp.finishReason }}</span>
    </div>

    <p v-if="detail.error" class="llm-error">Ошибка: {{ detail.error }}</p>

    <template v-if="parsedReq.parsed">
      <h3 class="llm-sec">Задача</h3>
      <p class="dim">{{ taskTitle }}</p>

      <template v-if="inputNodes.length">
        <h3 class="llm-sec">Входные данные</h3>
        <FieldList :nodes="inputNodes" />
      </template>

      <template v-if="extraUserMsgs.length">
        <h3 class="llm-sec">Дополнительные сообщения</h3>
        <pre v-for="(m, i) in extraUserMsgs" :key="i" class="mono llm-block">{{ m.text }}</pre>
      </template>

      <template v-if="toolResults.length">
        <h3 class="llm-sec">Результаты инструментов</h3>
        <div v-for="(tr, i) in toolResults" :key="i" class="llm-toolcall">
          <div class="fld-label">{{ tr.name }}</div>
          <FieldList v-if="tr.nodes.length" :nodes="tr.nodes" />
          <pre v-else class="mono llm-block">{{ tr.text || '(пусто)' }}</pre>
        </div>
      </template>

      <h3 class="llm-sec">Инструкции модели</h3>
      <details class="llm-instr">
        <summary>Системные инструкции {{ parsedReq.tools.length ? `и ${parsedReq.tools.length} инструментов` : '' }}</summary>
        <pre class="mono llm-block llm-instr-text">{{ parsedReq.system || '(нет)' }}</pre>
        <ul v-if="parsedReq.tools.length" class="llm-tools">
          <li v-for="t in parsedReq.tools" :key="t.name">
            <span class="mono">{{ t.name }}</span>
            <span v-if="t.description" class="dim"> — {{ t.description }}</span>
          </li>
        </ul>
      </details>
    </template>

    <template v-if="parsedResp.toolCalls.length">
      <h3 class="llm-sec">Вызовы инструментов</h3>
      <div v-for="(tc, i) in parsedResp.toolCalls" :key="i" class="llm-toolcall">
        <div class="fld-label">{{ toolName(i, tc.name) }}</div>
        <FieldList v-if="tc.argsJson && typeof tc.argsJson === 'object'" :nodes="buildToolNodes(tc.argsJson)" />
        <pre v-else class="mono llm-block">{{ tc.args.trim() === '{}' ? 'без аргументов' : tc.args }}</pre>
      </div>
    </template>

    <h3 class="llm-sec">Ответ модели</h3>
    <FieldList v-if="outputNodes.length" :nodes="outputNodes" />
    <p v-else-if="parsedResp.content" class="llm-plain">{{ parsedResp.content }}</p>
    <p v-else class="dim">Нет текстового ответа.</p>

    <RawJson title="Полный JSON запроса (сырой)" :json="detail.request_body" />
    <RawJson title="Полный JSON ответа (сырой)" :json="detail.response_body" />
  </div>
</template>

<style>
.llm-tablewrap { overflow-x: auto; }
.llm-head { display: flex; justify-content: space-between; align-items: center; gap: 10px; flex-wrap: wrap; }
.llm-meta { font-size: 12px; }
.llm-stats {
  display: flex; flex-wrap: wrap; gap: 8px 18px;
  font-size: 13px; color: var(--text-dim);
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--bg); padding: 8px 12px; margin-bottom: 12px;
}
.llm-error { color: var(--danger); }
.llm-sec { margin: 18px 0 8px; }
.llm-block {
  margin: 0; white-space: pre-wrap; word-break: break-word;
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--bg); padding: 10px 12px; max-height: 320px; overflow: auto;
}
.llm-instr { border: 1px solid var(--border); border-radius: var(--radius); background: var(--bg); }
.llm-instr summary { cursor: pointer; padding: 8px 12px; font-size: 13px; color: var(--text-dim); }
.llm-instr summary:hover { color: var(--text); }
.llm-instr-text { border: none; border-top: 1px solid var(--border); border-radius: 0; max-height: 260px; }
.llm-tools { margin: 8px 12px 10px; padding-left: 20px; font-size: 13px; }
.llm-toolcall { border: 1px solid var(--border); border-radius: var(--radius); background: var(--bg); padding: 10px 12px; margin-bottom: 8px; }
.llm-plain { white-space: pre-wrap; word-break: break-word; }
@media (max-width: 720px) {
  .llm-stats { flex-direction: column; gap: 4px; }
}
</style>
