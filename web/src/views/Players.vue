<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, type Players as PL, type Suggestion } from '../lib/api'

const data = ref<PL | null>(null)
const busy = ref(false)
const error = ref('')
const suggestions = ref<Suggestion[]>([])
const newTags = ref<Record<number, string>>({})

onMounted(load)
async function load() {
  data.value = await api.players()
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
  try {
    await api.setTag(tag || '@', country, author)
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
    не даёт прав: страна закрепляется только вручную.
  </p>
  <p v-if="error" style="color: var(--danger)">{{ error }}</p>

  <div class="card">
    <div class="row">
      <h3>Страны и владельцы</h3>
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
          </td>
        </tr>
      </tbody>
    </table>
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
      <thead><tr><th>Автор</th><th>Тег в событиях</th><th>Сообщений</th><th>Последняя активность</th><th>Исправить тег</th></tr></thead>
      <tbody>
        <tr v-for="a in data.authors" :key="a.author">
          <td class="mono">{{ a.author }}</td>
          <td>
            {{ a.tag || '—' }}
            <span v-if="a.tag && !a.tag.startsWith('@')" class="badge warn">текущая подсказка</span>
            <span v-if="a.bound" class="badge ok">привязан</span>
          </td>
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
