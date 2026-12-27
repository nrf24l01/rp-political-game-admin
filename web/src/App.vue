<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from './lib/api'

const route = useRoute()
const router = useRouter()
const login = ref('')
const toast = ref<{ text: string; error?: boolean } | null>(null)

// One shared SSE feed: import and sandbox progress land as toasts here;
// dedicated views also subscribe for their own panels.
let es: EventSource | null = null
onMounted(async () => {
  try {
    const me = await api.me()
    login.value = me.login
  } catch { /* guest */ }
  connect()
})
function connect() {
  if (es) es.close()
  es = new EventSource('/api/stream')
  es.onmessage = (m) => {
    try {
      const ev = JSON.parse(m.data)
      if (ev.kind === 'import_progress') showToast(`Импорт: ${ev.data?.done ?? 0}/${ev.data?.total ?? 0}`)
      else if (ev.kind === 'import_done') showToast('Импорт завершён')
      else if (ev.kind === 'import_error') showToast('Импорт остановлен: ' + (ev.data?.error ?? ''), true)
      else if (ev.kind === 'sandbox_started') showToast('Тестовый бой запущен')
      else if (ev.kind === 'sandbox_done') showToast('Тестовый бой завершён')
      else if (ev.kind === 'sandbox_error') showToast('Ошибка боя: ' + (ev.data?.error ?? ''), true)
    } catch { /* ignore */ }
  }
}
onBeforeUnmount(() => es?.close())

function showToast(text: string, error = false) {
  toast.value = { text, error }
  setTimeout(() => (toast.value = null), 5000)
}

async function logout() {
  await api.logout().catch(() => {})
  router.push('/login')
}
</script>

<template>
  <div class="app-shell" v-if="route.name !== 'login'">
    <nav class="sidebar">
      <div class="brand">1936<span> · штаб</span></div>
      <router-link class="nav-item" to="/">Обзор</router-link>
      <router-link class="nav-item" to="/chronicle">Хроника</router-link>
      <router-link class="nav-item" to="/players">Игроки и теги</router-link>
      <router-link class="nav-item" to="/battle">Тестовый бой</router-link>
      <router-link class="nav-item" to="/import">Импорт</router-link>
      <router-link class="nav-item" to="/journal">Журнал</router-link>
      <div class="footer">
        <div class="dim">{{ login }}</div>
        <button class="btn small mt" @click="logout">Выйти</button>
      </div>
    </nav>
    <main class="main">
      <router-view />
    </main>
    <div v-if="toast" class="toast" :class="{ error: toast.error }">{{ toast.text }}</div>
  </div>
  <router-view v-else />
</template>
