<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type Players as PL, type Suggestion, type CountryTitle } from '../lib/api'

const data = ref<PL | null>(null)
const busy = ref(false)
const error = ref('')
const suggestions = ref<Suggestion[]>([])
const newTags = ref<Record<number, string>>({})
// NPC list textarea (one name per line).
const npcList = ref('')
const npcSaved = ref(false)
const npcError = ref('')
// Editable country catalog: add by title, rename, delete host entries.
const titles = ref<CountryTitle[]>([])
const newTitle = ref('')
const renameCode = ref('')
const renameText = ref('')
const titlesError = ref('')

const playersError = ref('')

onMounted(() => { Promise.allSettled([load(), loadNpcList()]) })

// Independent blocks: a failing block shows its own error without hiding
// the others.
async function load() {
  try {
    data.value = await api.players()
    playersError.value = ''
  } catch (e) {
    playersError.value = e instanceof Error ? e.message : 'ошибка'
  }
  await loadTitles()
}
async function loadNpcList() {
  try {
    npcList.value = (await api.npcList()).list
  } catch (e) {
    npcError.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function saveNpcList() {
  try {
    await api.setNPCList(npcList.value)
    npcSaved.value = true
    setTimeout(() => (npcSaved.value = false), 3000)
    await load()
  } catch (e) {
    npcError.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function loadTitles() {
  try {
    titles.value = (await api.countryTitles()).titles
    titlesError.value = ''
  } catch (e) {
    titlesError.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function addTitle() {
  if (!newTitle.value.trim()) return
  try {
    await api.addCountryTitle(newTitle.value.trim())
    newTitle.value = ''
    await loadTitles()
    await load()
  } catch (e) {
    titlesError.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function renameTitle() {
  if (!renameCode.value || !renameText.value.trim()) return
  try {
    await api.renameCountryTitle(renameCode.value, renameText.value.trim())
    renameCode.value = ''
    renameText.value = ''
    await loadTitles()
    await load()
  } catch (e) {
    titlesError.value = e instanceof Error ? e.message : 'ошибка'
  }
}
// Frees a country from its player: bindings deactivate, NPC slots cancel,
// the country can be re-assigned or enabled as NPC afterwards.
async function releaseCountry(code: string) {
  try {
    await api.releaseCountry(code)
    await load()
    await loadTitles()
  } catch (e) {
    titlesError.value = e instanceof Error ? e.message : 'ошибка'
  }
}

async function removeTitle(code: string) {
  try {
    await api.deleteCountryTitle(code)
    await loadTitles()
    await load()
  } catch (e) {
    titlesError.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function assign(code: string, event: Event) {
  const select = event.target as HTMLSelectElement
  try {
    await api.assignCountry(code, Number(select.value))
    await load()
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function toggleNPC(code: string, enabled: boolean) {
  await api.setNPC(code, enabled)
  await load()
}
async function setTag(author: number, tag: string, country: string) {
  const clean = (tag || '').trim()
  if (!clean || clean === '@') {
    error.value = 'введите тег автора, например @никнейм'
    return
  }
  try {
    await api.setTag(clean, country, author)
    newTags.value[author] = ''
    await load()
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}
async function suggest() {
  busy.value = true
  try {
    const out = await api.suggestTags()
    suggestions.value = out.suggestions
    error.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    busy.value = false
  }
}
// Model recognition for a tag outside the dictionary and the catalog: the
// proposal is advisory, binding still needs a manual confirmation.
const unknownTag = ref('')
const unknownAuthor = ref<number | null>(null)
const unknownResult = ref<{ tag: string; code?: string; known?: boolean; pending?: boolean; reason?: string } | null>(null)

async function resolveTag() {
  if (!unknownTag.value.trim()) return
  try {
    unknownResult.value = await api.resolveUnknownTag(
      unknownTag.value.trim(), unknownAuthor.value ?? 0)
    unknownTag.value = ''
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  }
}

// Confirming a model suggestion records the binding by tag; the author id
// is unknown until the tag posts again, so it is stored without an owner —
// no rights are granted until a real assignment.
async function confirmSuggestion(s: Suggestion) {
  await api.setTag(s.tag, s.country, 0)
  await load()
  suggestions.value = suggestions.value.filter((x) => x !== s)
}
function countryTitle(code: string) {
  return data.value?.countries.find((c) => c.code === code)?.title ?? code
}
async function fetchHints() {
  busy.value = true
  try {
    await api.fetchTagHints([])
    await load()
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <h1 class="page-title">Игроки и теги</h1>
  <p class="page-sub">
    Исторический тег автора хранится вместе с событием и передаётся модели, но сам по себе
    не даёт прав: распознанная по тегу страна закрепляется за автором автоматически,
    а ручная привязка и назначенный через игру владелец всегда приоритетнее.
  </p>
  <p v-if="error" style="color: var(--danger)">{{ error }}</p>

  <div class="card">
    <h3>Страны: названия</h3>
    <p class="dim">
      Код назначает система по названию; сценарий не ограничивает список и не включает NPC автоматически.
      Удалить можно только добавленную вручную страну.
    </p>
    <div class="row">
      <input v-model="newTitle" placeholder="Название страны, например Латвия" style="width: 260px" @keyup.enter="addTitle" />
      <button class="btn primary" @click="addTitle">Добавить</button>
    </div>
    <table class="tbl mt" v-if="titles.length">
      <thead><tr><th>Код</th><th>Название</th><th>Источник</th><th>Действия</th></tr></thead>
      <tbody>
        <tr v-for="t in titles" :key="t.code">
          <td class="mono">{{ t.code }}</td>
          <td>{{ t.title }}</td>
          <td><span class="badge">{{ t.legacy ? 'добавлена ведущим' : 'сценарий' }}</span></td>
          <td>
            <div class="row">
              <template v-if="renameCode === t.code">
                <input v-model="renameText" style="width: 160px" @keyup.enter="renameTitle" />
                <button class="btn small primary" @click="renameTitle">Сохранить</button>
                <button class="btn small" @click="renameCode = ''">Отмена</button>
              </template>
              <template v-else>
                <button class="btn small" @click="renameCode = t.code; renameText = t.title">Переименовать</button>
                <button v-if="t.legacy" class="btn small danger" @click="removeTitle(t.code)">Удалить</button>
              </template>
            </div>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-if="titlesError" style="color: var(--danger)">{{ titlesError }}</p>
  </div>

  <div class="card">
    <h3>Список NPC-стран</h3>
    <p class="dim">По одному названию в строке. Страны из списка включаются (создаются при необходимости), остальные выключаются; владельцы не меняются.</p>
    <textarea v-model="npcList" rows="6" style="font-family: inherit" />
    <div class="row mt">
      <button class="btn primary" @click="saveNpcList">Заменить список</button>
      <span v-if="npcSaved" class="badge ok">сохранено</span>
      <span v-if="npcError" style="color: var(--danger)">{{ npcError }}</span>
    </div>
  </div>

  <div class="card">
    <div class="row">
      <h3>Страны и владельцы</h3>
      <span v-if="playersError" style="color: var(--danger)">{{ playersError }}</span>
      <span style="flex: 1"></span>
      <button class="btn" :disabled="busy" @click="suggest">{{ busy ? 'Запрос…' : 'Предложить теги (модель)' }}</button>
    </div>
    <table class="tbl" v-if="data">
      <thead><tr><th>Код</th><th>Страна</th><th>Владелец (ID)</th><th>NPC</th></tr></thead>
      <tbody>
        <tr v-for="c in data.countries" :key="c.code">
          <td class="mono">{{ c.code }}</td>
          <td>{{ c.title }}</td>
          <td>
            <select :value="c.player_id" @change="assign(c.code, $event)">
              <option :value="0">— без владельца —</option>
              <option v-for="a in data?.authors ?? []" :key="a.author" :value="a.author">
                {{ a.tag || a.author }} {{ a.bound ? '✓' : '' }}
              </option>
            </select>
          </td>
          <td>
            <button class="btn small" :class="{ primary: c.npc_enabled }" @click="toggleNPC(c.code, !c.npc_enabled)">
              {{ c.npc_enabled ? 'вкл' : 'выкл' }}
            </button>
            <button v-if="c.player_id > 0" class="btn small danger" @click="releaseCountry(c.code)">
              Освободить
            </button>
          </td>
        </tr>
      </tbody>
    </table>
  </div>

  <div class="card">
    <h3>Распознать неизвестный тег (модель)</h3>
    <p class="dim">
      Для тега вне словаря и каталога модель предложит страну по текстам постов.
      Предложение ни к чему не привязывает и прав не даёт — привязка только вручную.
    </p>
    <div class="row">
      <input v-model="unknownTag" placeholder="@тег" style="width: 160px" />
      <input v-model.number="unknownAuthor" type="number" placeholder="Telegram ID автора" style="width: 180px" />
      <button class="btn" :disabled="busy" @click="resolveTag">Распознать</button>
    </div>
    <p v-if="unknownResult" class="mt">
      <span class="mono">{{ unknownResult.tag }}</span> →
      <span v-if="unknownResult.known" class="badge ok">известна: {{ unknownResult.code }}</span>
      <span v-else-if="unknownResult.code" class="badge warn">предложение: {{ unknownResult.code }} — подтвердите вручную выше</span>
      <span v-else class="badge">страна не распознана{{ unknownResult.reason ? ' (' + unknownResult.reason + ')' : '' }}</span>
    </p>
  </div>

  <div v-if="suggestions.length" class="card">
    <h3>Предложения модели (требуют подтверждения)</h3>
    <table class="tbl">
      <thead><tr><th>Тег</th><th>Страна</th><th>Уверенность</th><th>Причина</th><th></th></tr></thead>
      <tbody>
        <tr v-for="s in suggestions" :key="s.tag">
          <td>{{ s.tag }}</td>
          <td class="mono">{{ s.country }} — {{ countryTitle(s.country) }}</td>
          <td>{{ Math.round(s.confidence * 100) }}%</td>
          <td class="dim">{{ s.reason }}</td>
          <td><button class="btn small primary" @click="confirmSuggestion(s)">Принять</button></td>
        </tr>
      </tbody>
    </table>
  </div>

  <div class="card" v-if="data">
    <div class="row">
      <h3>Известные авторы</h3>
      <span style="flex:1"></span>
      <button class="btn small" :disabled="busy" @click="fetchHints">
        Обновить текущие теги через Telegram
      </button>
    </div>
    <p class="dim">
      Тег в событиях — исторический: тот, что Telegram сообщил в момент сообщения (sender_tag), и он никогда
      не перезаписывается. Кнопка «Обновить текущие теги» запрашивает getChatMember и сохраняет результат
      только как актуальную подсказку (виден в контексте модели с пометкой текущего значения).
    </p>
    <table class="tbl">
      <thead><tr><th>Пользователь</th><th>Telegram ID</th><th>Тег (история/подсказка)</th><th>Страна</th><th>Сообщений</th><th>Активность</th><th>Корректировка</th></tr></thead>
      <tbody>
        <tr v-for="a in data.authors" :key="a.author">
          <td>{{ a.name || '—' }}</td>
          <td class="mono">{{ a.author }}</td>
          <td>
            {{ a.tag || '—' }}
            <span v-if="a.manual" class="badge ok">ручная</span>
            <span v-else-if="a.bound" class="badge">авто</span>
          </td>
          <td class="mono">{{ a.country || '—' }}</td>
          <td>{{ a.posts }}</td>
          <td class="dim">{{ new Date(a.last_seen).toLocaleString('ru') }}</td>
          <td>
            <div class="row">
              <input v-model="newTags[a.author]" placeholder="@тег" style="width: 120px" />
              <select @change="setTag(a.author, newTags[a.author] || a.tag, ($event.target as HTMLSelectElement).value)">
                <option value="">в страну…</option>
                <option v-for="c in data?.countries ?? []" :key="c.code" :value="c.code">{{ c.code }}</option>
              </select>
            </div>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-if="data.conflicts.length" class="mt" style="color: var(--danger)">
      Конфликты: тег привязан к нескольким странам —
      <span v-for="c in data.conflicts" :key="c.tag">{{ c.tag }} ({{ c.country }}) </span>
    </p>
  </div>
</template>
