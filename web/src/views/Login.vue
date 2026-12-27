<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { api } from '../lib/api'

const login = ref('')
const password = ref('')
const busy = ref(false)
const error = ref('')
const router = useRouter()

async function submit() {
  busy.value = true
  error.value = ''
  try {
    await api.login(login.value, password.value)
    router.push('/')
  } catch (e) {
    error.value = e instanceof Error ? e.message : 'ошибка входа'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="center-screen">
    <form class="card login-card" @submit.prevent="submit">
      <h1>1936 · штаб</h1>
      <p>Панель ведущего. Вход по логину и паролю из config.yml.</p>
      <label class="field"><span>Логин</span>
        <input v-model="login" autocomplete="username" required />
      </label>
      <label class="field"><span>Пароль</span>
        <input v-model="password" type="password" autocomplete="current-password" required />
      </label>
      <button class="btn primary" :disabled="busy" type="submit">{{ busy ? 'Вход…' : 'Войти' }}</button>
      <p v-if="error" class="mt" style="color: var(--danger)">{{ error }}</p>
    </form>
  </div>
</template>
