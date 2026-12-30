<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from './lib/api'

const route = useRoute()
const router = useRouter()
const login = ref('')
const toast = ref<{ text: string; error?: boolean } | null>(null)

// One shared SSE feed: import and sandbox progress land as toasts here;
// dedicated views also subscribe for their own panels.
let es: EventSource | null = null
// SSE feed only for an authenticated host: a guest session gets 401 on
// /api/stream, so opening it is pointless noise.
async function openSSE() {
  const me = await api.me().catch(() => ({ login: '' }))
  login.value = me.login
  if (!me.login) {
    closeSSE()
    return
  }
  connect()
}
function closeSSE() {
  if (es) {
    es.close()
    es = null
  }
}

function connect() {
  closeSSE()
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
// Re-evaluate the SSE subscription on navigation: a route behind the guard
// means an authenticated host; /login means a guest.
onMounted(openSSE)
watch(() => route.name, (to) => {
  if (to === 'login') {
    closeSSE()
    login.value = ''
  } else {
    openSSE()
  }
})
onBeforeUnmount(() => closeSSE())

function showToast(text: string, error = false) {
  toast.value = { text, error }
  setTimeout(() => (toast.value = null), 5000)
}

async function logout() {
  try {
    await api.logout()
  } catch (e) {
    // Surface the failure and stay: the session may still be alive on the
    // server, so silently leaving to /login would mask a failed logout.
    showToast(e instanceof Error ? e.message : 'выход не удался', true)
    return
  }
  closeSSE()
  router.push('/login')
}
</script>

<template>
  <div class="app-shell" v-if="route.name !== 'login'">
    <nav class="sidebar">
      <div class="brand">1936<span> · штаб</span></div>
      <router-link class="nav-item" to="/">Обзор</router-link>
      <router-link class="nav-item" to="/chronicle">Хроника</router-link>
      <router-link class="nav-item" to="/wars">Войны</router-link>
      <router-link class="nav-item" to="/players">Игроки и теги</router-link>
      <router-link class="nav-item" to="/battle">Тестовый бой</router-link>
      <router-link class="nav-item" to="/import">Импорт</router-link>
      <router-link class="nav-item" to="/journal">Журнал</router-link>
      <router-link class="nav-item" to="/llmlog">Запросы к ИИ</router-link>
      <router-link class="nav-item" to="/knowledge">Знания ИИ</router-link>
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
