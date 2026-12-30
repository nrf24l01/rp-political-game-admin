<script setup lang="ts">
import { ref } from 'vue'

const props = defineProps<{ text: string; label?: string }>()
const done = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined

async function copy() {
  try {
    await navigator.clipboard.writeText(props.text)
  } catch {
    // Fallback без буфера обмена (старые браузеры, http).
    const ta = document.createElement('textarea')
    ta.value = props.text
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    document.execCommand('copy')
    ta.remove()
  }
  done.value = true
  if (timer) clearTimeout(timer)
  timer = setTimeout(() => (done.value = false), 1400)
}
</script>

<template>
  <button class="altl-copy" type="button" @click="copy">{{ done ? 'Скопировано' : (label ?? 'Копировать') }}</button>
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
</style>
