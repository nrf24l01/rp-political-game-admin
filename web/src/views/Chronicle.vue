<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, ApiError, type Country, type EventRow } from '../lib/api'

// Chronicle: stored events in chronological order with per-country filters.
// Each row exposes edit / reprocess / delete; reprocessing and parsing status
// are polled until the backend reports the operation finished.
const route = useRoute()
const router = useRouter()

const country = ref('')
const from = ref('')
const to = ref('')
const events = ref<EventRow[]>([])
const error = ref('')
const notice = ref('')
const loading = ref(false)
// msg_id filter: when set, only this message's latest revision is shown.
const onlyMsg = ref<number | null>(null)
const countries = ref<Country[]>([])

// Per-row in-flight operations (msg_id); guards double clicks.
const busy = ref<number[]>([])
const rowBusy = (e: EventRow) => busy.value.includes(e.msg_id)
const anyBusy = computed(() => busy.value.length > 0)

let pollTimer: number | undefined
onMounted(async () => {
  try {
    countries.value = (await api.countries()).countries
  } catch { /* filter stays empty if the request fails */ }
  // Deep link from the AI journal: /chronicle?msg_id=N
  const m = Number(route.query.msg_id)
  if (Number.isFinite(m) && m > 0) onlyMsg.value = m
  await load()
})
onBeforeUnmount(() => window.clearInterval(pollTimer))

async function load(keepQuiet = false) {
  if (!keepQuiet) loading.value = true
  try {
    const out = await api.events({
      country: country.value, from: from.value, to: to.value,
      limit: 500, ...(onlyMsg.value ? { msg_id: onlyMsg.value } : {}),
    })
    events.value = out.events.slice().reverse()
    error.value = ''
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : 'Не удалось загрузить хронику'
  } finally {
    loading.value = false
  }
  schedulePoll()
}

// While any row is parsing, refresh statuses periodically; stop when done.
function schedulePoll() {
  window.clearInterval(pollTimer)
  if (events.value.some((e) => e.processing) || anyBusy.value) {
    pollTimer = window.setInterval(() => { if (anyBusy.value) return; load(true) }, 3000)
  }
}

function clearMsg() {
  onlyMsg.value = null
  router.replace({ query: {} })
  load()
}

// --- reprocess ---

// Available always, including after a successful or empty parse: the current
// revision is re-extracted with the saved game day and war binding.
async function reprocess(e: EventRow) {
  if (rowBusy(e)) return
  busy.value = [...busy.value, e.msg_id]
  error.value = ''; notice.value = ''
  try {
    await api.eventAction({ action: 'reprocess', msg_id: e.msg_id, rev: e.rev, version: e.version })
    notice.value = 'Разбор запущен. Статус обновится автоматически.'
    await load()
  } catch (err) {
    error.value = err instanceof ApiError ? err.message : 'Не удалось запустить обработку'
  } finally {
    busy.value = busy.value.filter((m) => m !== e.msg_id)
    schedulePoll()
  }
}

// --- edit ---

const editRow = ref<EventRow | null>(null)
const editDay = ref('')
const editBody = ref('')
const editError = ref('')
const saving = ref(false)

function startEdit(e: EventRow) {
  editRow.value = e
  editDay.value = e.day
  editBody.value = e.body
  editError.value = ''
}

async function saveEdit() {
  const e = editRow.value
  if (!e || saving.value) return
  if (!editBody.value.trim()) { editError.value = 'Текст не может быть пустым'; return }
  if (!editDay.value) { editError.value = 'Укажите игровую дату'; return }
  saving.value = true
  editError.value = ''
  try {
    await api.eventAction({
      action: 'edit', msg_id: e.msg_id, rev: e.rev, version: e.version,
      day: editDay.value, body: editBody.value,
    })
    editRow.value = null
    notice.value = 'Правка сохранена: создана новая редакция.'
    await load()
  } catch (err) {
    editError.value = err instanceof ApiError ? err.message : 'Не удалось сохранить правку'
  } finally {
    saving.value = false
  }
}

// --- delete ---

const delRow = ref<EventRow | null>(null)
const deleting = ref(false)
const delError = ref('')

function startDelete(e: EventRow) {
  delRow.value = e
  delError.value = ''
}

async function confirmDelete() {
  const e = delRow.value
  if (!e || deleting.value) return
  deleting.value = true
  delError.value = ''
  try {
    await api.eventAction({ action: 'delete', msg_id: e.msg_id, rev: e.rev, version: e.version })
    delRow.value = null
    notice.value = 'Событие удалено из действующей хроники; последствия будут пересчитаны.'
    await load()
  } catch (err) {
    delError.value = err instanceof ApiError ? err.message : 'Не удалось удалить событие'
  } finally {
    deleting.value = false
  }
}

const statusBadge = (e: EventRow) =>
  e.processing ? 'warn' : e.extract_failed ? 'danger' : 'ok'
const statusText = (e: EventRow) =>
  e.processing ? 'разбор…' : e.extract_failed ? 'ошибка разбора' : 'разобрано'
</script>

<template>
  <h1 class="page-title">Хроника</h1>
  <p class="page-sub">История событий по датам, с источниками и видимостью для стран.</p>
  <div class="card chron-card">
    <div class="filters">
      <select v-model="country" @change="load">
        <option value="">Все страны</option>
        <option v-for="c in countries" :key="c.code" :value="c.code">
          {{ c.title || c.code }}
        </option>
      </select>
      <input type="date" v-model="from" @change="load" />
      <input type="date" v-model="to" @change="load" />
      <button class="btn small" :disabled="loading" @click="load">Обновить</button>
    </div>

    <div v-if="onlyMsg !== null" class="chron-msgfilter">
      Показано только сообщение №{{ onlyMsg }}.
      <button class="btn small" @click="clearMsg">Все события</button>
    </div>

    <p v-if="notice" class="chron-notice">{{ notice }}</p>
    <p v-if="error" class="chron-error">{{ error }}</p>
    <p v-if="loading" class="dim">Загрузка…</p>

    <div v-if="!loading && !events.length" class="dim">Нет записей за выбранный период.</div>

    <div v-for="e in events" :key="e.msg_id + '.' + e.rev" class="chron-rec">
      <div class="chron-rec-head">
        <span class="mono chron-day">{{ e.day }}</span>
        <span class="chron-country">{{ e.country || '—' }}</span>
        <span class="dim chron-author">{{ e.sender_tag || e.author_id }}</span>
        <span class="dim mono chron-posted">{{ new Date(e.posted_at).toLocaleDateString('ru') }}</span>
        <span class="badge" :class="statusBadge(e)">{{ statusText(e) }}</span>
      </div>

      <p v-if="e.extract_error" class="chron-err-text">{{ e.extract_error }}</p>
      <p class="chron-body">{{ e.body }}</p>

      <div class="row chron-actions">
        <button class="btn small" :disabled="rowBusy(e) || anyBusy" @click="startEdit(e)">Редактировать</button>
        <button class="btn small" :disabled="rowBusy(e) || anyBusy || e.processing" @click="reprocess(e)">
          {{ e.processing || (rowBusy(e) && busy[busy.length - 1] === e.msg_id) ? 'Обработка…' : 'Обработать заново' }}
        </button>
        <button class="btn small danger" :disabled="rowBusy(e) || anyBusy" @click="startDelete(e)">Удалить</button>
      </div>
    </div>
  </div>

  <!-- Edit dialog: text and game day of the current revision -->
  <div v-if="editRow" class="chron-modal-bg" @click.self="editRow = null">
    <div class="card chron-modal">
      <h3>Редактировать событие</h3>
      <p class="dim mono chron-modal-meta">
        сообщение {{ editRow.msg_id }} · редакция {{ editRow.rev }} · {{ editRow.country || '—' }}
      </p>
      <label class="chron-label">Игровая дата</label>
      <input type="date" v-model="editDay" />
      <label class="chron-label">Текст</label>
      <textarea v-model="editBody" rows="6"></textarea>
      <p class="chron-warn">
        Правка создаёт новую редакцию; сообщения в Telegram не изменяются и не публикуются.
      </p>
      <p v-if="editError" class="chron-error">{{ editError }}</p>
      <div class="row">
        <button class="btn primary" :disabled="saving" @click="saveEdit">
          {{ saving ? 'Сохранение…' : 'Сохранить' }}
        </button>
        <button class="btn" :disabled="saving" @click="editRow = null">Отмена</button>
      </div>
    </div>
  </div>

  <!-- Delete confirmation -->
  <div v-if="delRow" class="chron-modal-bg" @click.self="delRow = null">
    <div class="card chron-modal">
      <h3>Удалить событие?</h3>
      <p class="mono chron-modal-meta">
        сообщение {{ delRow.msg_id }} · {{ delRow.day }} · {{ delRow.country || '—' }}
      </p>
      <p class="chron-del-text">{{ delRow.body }}</p>
      <p class="chron-warn">
        Событие исчезнет из действующей хроники, последствия будут пересчитаны.
        История сохранится, а сообщение в Telegram не удаляется.
      </p>
      <p v-if="delError" class="chron-error">{{ delError }}</p>
      <div class="row">
        <button class="btn danger" :disabled="deleting" @click="confirmDelete">
          {{ deleting ? 'Удаление…' : 'Удалить' }}
        </button>
        <button class="btn" :disabled="deleting" @click="delRow = null">Отмена</button>
      </div>
    </div>
  </div>
</template>

<!-- All class names are chron- prefixed: this CSS is injected globally. -->
<style>
.chron-card { max-width: 100%; overflow-x: hidden; }
.chron-msgfilter {
  display: flex; gap: 10px; align-items: center; flex-wrap: wrap;
  margin-bottom: 12px; padding: 8px 12px;
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--bg-hover); font-size: 13px;
}
.chron-notice {
  color: var(--ok); border: 1px solid var(--border); border-radius: var(--radius);
  padding: 8px 12px; margin-bottom: 12px; font-size: 13px;
}
.chron-error { color: var(--danger); }
.chron-err-text {
  margin: 0 0 6px; color: var(--danger); font-size: 13px; word-break: break-word;
}
.chron-rec {
  border: 1px solid var(--border); border-radius: var(--radius);
  padding: 10px 12px; margin-bottom: 10px;
}
.chron-rec-head { display: flex; gap: 10px; flex-wrap: wrap; align-items: baseline; margin-bottom: 6px; }
.chron-day { font-weight: 600; }
.chron-country { font-weight: 600; }
.chron-author { font-size: 13px; }
.chron-posted { font-size: 12px; margin-left: auto; }
.chron-body { margin: 0; white-space: pre-wrap; word-break: break-word; }
.chron-actions { margin-top: 8px; }
.chron-modal-bg {
  position: fixed; inset: 0; background: rgba(0,0,0,0.5);
  display: flex; align-items: flex-start; justify-content: center;
  padding: 40px 16px; overflow: auto; z-index: 10;
}
.chron-modal { width: 100%; max-width: 560px; }
.chron-modal input, .chron-modal textarea { width: 100%; }
.chron-label { display: block; margin: 12px 0 4px; font-weight: 600; font-size: 13px; }
.chron-modal-meta { font-size: 12px; margin: 0 0 6px; }
.chron-warn { color: var(--danger); font-size: 13px; }
.chron-del-text {
  margin: 6px 0; padding: 4px 10px; border-left: 3px solid var(--border);
  color: var(--text-dim); font-size: 13px; white-space: pre-wrap; word-break: break-word;
}
@media (max-width: 720px) {
  .chron-posted { margin-left: 0; width: 100%; }
  .chron-modal-bg { padding: 16px 8px; }
}
</style>
