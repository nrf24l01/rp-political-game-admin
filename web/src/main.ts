import { createApp } from 'vue'
import { createRouter, createWebHistory } from 'vue-router'
import App from './App.vue'
import { api } from './lib/api'
import './style.css'

const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', name: 'overview', component: () => import('./views/Overview.vue') },
    { path: '/chronicle', name: 'chronicle', component: () => import('./views/Chronicle.vue') },
    { path: '/wars', name: 'wars', component: () => import('./views/Wars.vue') },
    { path: '/players', name: 'players', component: () => import('./views/Players.vue') },
    { path: '/battle', name: 'battle', component: () => import('./views/Sandbox.vue') },
    { path: '/import', name: 'import', component: () => import('./views/Import.vue') },
    { path: '/journal', name: 'journal', component: () => import('./views/Journal.vue') },
    { path: '/llmlog', name: 'llmlog', component: () => import('./views/LLMLog.vue') },
    { path: '/knowledge', name: 'knowledge', component: () => import('./views/Knowledge.vue') },
    { path: '/login', name: 'login', component: () => import('./views/Login.vue') },
  ],
})

// Session guard: every protected route first checks /api/me.
router.beforeEach(async (to) => {
  if (to.name === 'login') return true
  try {
    const me = await api.me()
    if (!me.login) return { name: 'login' }
    return true
  } catch {
    return { name: 'login' }
  }
})

createApp(App).use(router).mount('#app')
