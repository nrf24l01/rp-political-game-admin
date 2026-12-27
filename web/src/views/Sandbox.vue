<script setup lang="ts">
import { ref } from 'vue'
import { api, type SandboxResult } from '../lib/api'

// Sandbox battle: fully isolated. Inputs are hand-entered, the real engine
// runs over a direct request channel, nothing touches the live game.
const form = ref({
  party_a: '', party_b: '', brief_a: '', brief_b: '',
  pools_a: '', pools_b: '', use_current_day: false, manual_state: '',
})
const busy = ref(false)
const error = ref('')
const result = ref<SandboxResult | null>(null)
const pretty = ref('')

async function run() {
  busy.value = true
  error.value = ''
  result.value = null
  try {
    const out = await api.sandboxBattle(form.value)
    if (out.error) {
      error.value = 'Движок отклонил расчёт: ' + out.error
    } else {
      result.value = out
      pretty.value = JSON.stringify(out.result, null, 2)
    }
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <h1 class="page-title">Тестовый бой</h1>
  <p class="page-sub">
    Изолированная песочница: настоящий расчёт движка по вашим вводным. Игра не затрагивается,
    публикации в Telegram не отправляются, результат виден только вам.
  </p>

  <div class="grid cols-2">
    <div class="card">
      <h3>Сторона A</h3>
      <label class="field"><span>Сторона (страна)</span><input v-model="form.party_a" placeholder="DE" /></label>
      <label class="field"><span>Вводные</span><textarea v-model="form.brief_a" rows="5" placeholder="Силы, позиции, план…" /></label>
      <label class="field"><span>Пулы ресурсов (unit: max)</span><textarea v-model="form.pools_a" rows="2" placeholder="inf: 12&#10;tank: 4" /></label>
    </div>
    <div class="card">
      <h3>Сторона B</h3>
      <label class="field"><span>Сторона (страна)</span><input v-model="form.party_b" placeholder="PL" /></label>
      <label class="field"><span>Вводные</span><textarea v-model="form.brief_b" rows="5" /></label>
      <label class="field"><span>Пулы ресурсов (unit: max)</span><textarea v-model="form.pools_b" rows="2" /></label>
    </div>
  </div>

  <div class="card">
    <h3>Состояние мира</h3>
    <div class="row">
      <label class="field" style="flex:1; margin: 0">
        <span>Текущее состояние игры (без затрат модели)</span>
        <label style="display:flex; gap:8px; align-items:center; color: var(--text)">
          <input type="checkbox" style="width:auto" v-model="form.use_current_day" /> использовать текущий день
        </label>
      </label>
    </div>
    <label class="field mt"><span>Или ручное состояние (текст)</span><textarea v-model="form.manual_state" rows="3" /></label>
    <button class="btn primary" :disabled="busy" @click="run">{{ busy ? 'Расчёт идёт…' : 'Запустить расчёт' }}</button>
    <p v-if="busy" class="dim mt">Расчёт может занять несколько минут. Прогресс появится в уведомлениях.</p>
    <p v-if="error" class="mt" style="color: var(--danger)">{{ error }}</p>
  </div>

  <div v-if="result" class="card">
    <h3>Результат</h3>
    <p class="dim">Стоимость: {{ result.cost != null ? '$' + result.cost.toFixed(4) : 'провайдер не сообщил' }}</p>
    <pre class="mono" style="white-space: pre-wrap">{{ pretty }}</pre>
    <button class="btn" @click="run">Повторить</button>
  </div>
</template>
