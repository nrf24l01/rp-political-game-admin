<script setup lang="ts">
defineProps<{ title: string; json: unknown | string }>()
</script>

<template>
  <details class="llmraw-box">
    <summary class="llmraw-summary">{{ title }}</summary>
    <pre class="mono llmraw-pre">{{ typeof json === 'string' ? (json.trim() || '(пусто)') : JSON.stringify(json, null, 2) }}</pre>
  </details>
</template>

<!-- Стили без scoped: сборка SFC в build.ts не прогоняет compileStyle,
     поэтому scoped-атрибуты не применяются. Уникальные классы вместо этого. -->
<style>
.llmraw-box {
  margin: 8px 0 0;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--bg);
}
.llmraw-box summary {
  cursor: pointer;
  padding: 8px 12px;
  font-size: 13px;
  color: var(--text-dim);
  user-select: none;
}
.llmraw-box summary:hover { color: var(--text); }
.llmraw-pre {
  margin: 0;
  padding: 10px 12px;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 400px;
  overflow: auto;
  border-top: 1px solid var(--border);
}
</style>
