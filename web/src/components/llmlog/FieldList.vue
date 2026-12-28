<script setup lang="ts">
import type { FieldNode } from '../../lib/llmlog'

defineProps<{ nodes: FieldNode[] }>()
</script>

<!-- Рекурсивное читаемое дерево: подписи, списки, сворачиваемые справочники.
     Сырой JSON нигде не показывается по умолчанию. -->
<template>
  <div class="fld-list">
    <template v-for="n in nodes" :key="n.key + n.label">
      <div v-if="n.kind === 'text'" class="fld-item" :class="{ 'fld-strong': n.strong }">
        <div class="fld-label">{{ n.label }}</div>
        <p class="fld-text">{{ n.text || '—' }}</p>
      </div>

      <details v-else-if="n.kind === 'group' && n.collapsible" class="fld-item fld-fold">
        <summary>{{ n.label }}</summary>
        <div class="fld-fold-body">
          <FieldList :nodes="n.children" />
        </div>
      </details>

      <div v-else-if="n.kind === 'group'" class="fld-item">
        <div class="fld-label">{{ n.label }}</div>
        <div class="fld-summary dim">{{ n.summary }}</div>
        <FieldList :nodes="n.children" />
      </div>

      <div v-else class="fld-item">
        <div class="fld-label">{{ n.label }}</div>
        <ul v-if="n.items.length" class="fld-ul">
          <li v-for="(item, i) in n.items" :key="i">
            <template v-if="item.kind === 'text'">{{ item.text || '—' }}</template>
            <template v-else>
              <div class="fld-li-label">{{ item.label }}</div>
              <FieldList v-if="item.kind === 'group'" :nodes="item.children" />
              <FieldList v-else :nodes="[item]" />
            </template>
          </li>
        </ul>
        <p v-else class="fld-text dim">пусто</p>
      </div>
    </template>
  </div>
</template>

<!-- Стили без scoped: сборка SFC не применяет scoped-атрибуты. -->
<style>
.fld-list { display: flex; flex-direction: column; gap: 12px; }
.fld-item {
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--bg);
  padding: 10px 12px;
}
.fld-label {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-dim);
  margin-bottom: 6px;
}
.fld-strong { border-color: var(--accent); }
.fld-strong .fld-text { color: var(--accent); font-size: 15px; }
.fld-text {
  margin: 0;
  white-space: pre-wrap;
  word-break: break-word;
  font-size: 14px;
}
.fld-summary { font-size: 13px; margin-bottom: 8px; }
.fld-fold summary {
  cursor: pointer;
  font-size: 13px;
  font-weight: 600;
  color: var(--text-dim);
  user-select: none;
}
.fld-fold summary:hover { color: var(--text); }
.fld-fold-body { margin-top: 10px; }
.fld-ul { margin: 0; padding-left: 20px; font-size: 14px; }
.fld-ul > li { margin-bottom: 8px; }
.fld-ul > li:last-child { margin-bottom: 0; }
.fld-li-label { font-weight: 600; font-size: 13px; margin-bottom: 4px; }
</style>
