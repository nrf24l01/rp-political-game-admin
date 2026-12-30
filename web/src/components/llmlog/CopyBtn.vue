<script setup lang="ts">
import { ref } from 'vue'

const props = defineProps<{ text: string; label?: string }>()
const done = ref(false)
const failed = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined

function show(state: 'done' | 'failed') {
  done.value = state === 'done'
  failed.value = state === 'failed'
  if (timer) clearTimeout(timer)
  timer = setTimeout(() => {
    done.value = false
    failed.value = false
  }, state === 'done' ? 1400 : 2200)
}

async function copy() {
  let ok = false
  try {
    await navigator.clipboard.writeText(props.text)
    ok = true
  } catch { // http или запрет доступа — резервный путь ниже
  }
  if (!ok) {
    const ta = document.createElement('textarea')
    ta.value = props.text
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    try {
      ok = document.execCommand('copy')
    } catch {
      ok = false
    } finally {
      ta.remove()
    }
  }
  show(ok ? 'done' : 'failed')
}
</script>

<template>
  <button class="altl-copy" type="button" :class="{ 'altl-copy-fail': failed }" @click="copy">
    {{ done ? 'Скопировано' : failed ? 'Не удалось скопировать' : (label ?? 'Копировать') }}
  </button>
</template>

<style>
.altl-copy {
  border: 1px solid var(--border);
  border-radius: 6px;
  background: transparent;
  color: var(--text-dim);
  font-size: 12px;
  padding: 2px 8px;
  cursor: pointer;
}
.altl-copy:hover { color: var(--text); border-color: var(--text-dim); }
.altl-copy-fail { color: var(--danger); border-color: var(--danger); }
</style>
