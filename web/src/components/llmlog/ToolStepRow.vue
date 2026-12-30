<script setup lang="ts">
import { computed, ref } from 'vue'
import type { ToolStep } from '../../lib/agentTimeline'
import { buildToolNodes, argsPreview } from '../../lib/llmlog'
import FieldList from './FieldList.vue'
import RawJson from './RawJson.vue'
import CopyBtn from './CopyBtn.vue'

const props = defineProps<{ step: ToolStep; open: boolean; bodyError?: string }>()
const emit = defineEmits<{ toggle: []; retry: [] }>()

const STATUS: Record<ToolStep['status'], { text: string; cls: string }> = {
  ok: { text: 'Готово', cls: 'altl-dot-ok' },
  running: { text: 'Выполняется', cls: 'altl-dot-run' },
  missing: { text: 'Результат не записан', cls: 'altl-dot-miss' },
  error: { text: 'Ошибка', cls: 'altl-dot-err' },
}

const st = computed(() => STATUS[props.step.status])
const preview = computed(() => argsPreview(props.step.argsJson))
const argsNodes = computed(() => {
  const j = props.step.argsJson
  return j && typeof j === 'object' ? buildToolNodes(j) : []
})
const resultNodes = computed(() => {
  const j = props.step.resultJson
  return j && typeof j === 'object' ? buildToolNodes(j) : []
})

function toggle() {
  emit('toggle')
}
</script>

<template>
  <div class="altl-tool" :class="{ 'altl-tool-open': open }">
    <button class="altl-tool-head" type="button" :aria-expanded="open" @click="toggle">
      <span class="altl-chevron" aria-hidden="true">›</span>
      <span class="altl-dot" :class="st.cls" aria-hidden="true"></span>
      <span class="altl-tool-name">{{ step.name || 'инструмент' }}</span>
      <span v-if="preview" class="altl-tool-preview">{{ preview }}</span>
      <span class="altl-tool-status" :class="st.cls.replace('dot', 'st')">{{ st.text }}</span>
      <span v-if="step.durationMs != null" class="altl-tool-time">{{ step.durationMs }} мс</span>
    </button>

    <div v-if="open" class="altl-tool-body">
      <section class="altl-io">
        <div class="altl-io-head">
          <span class="altl-io-title">Вход</span>
          <CopyBtn v-if="step.argsText || step.loaded" :text="step.argsText" />
        </div>
        <FieldList v-if="argsNodes.length" :nodes="argsNodes" />
        <p v-else-if="step.argsText" class="altl-plain mono">{{ step.argsText }}</p>
        <p v-else-if="step.loaded" class="altl-dim">Без аргументов.</p>
        <p v-else class="altl-dim">Тело запроса ещё не загружено.</p>
        <RawJson v-if="step.argsText || step.loaded" title="Вход — сырые данные" :json="step.argsText" />
      </section>

      <section class="altl-io">
        <div class="altl-io-head">
          <span class="altl-io-title">Выход</span>
          <CopyBtn
            v-if="step.resultText || step.error || (step.loaded && step.status === 'ok')"
            :text="step.resultText || step.error"
          />
        </div>
        <p v-if="step.status === 'missing'" class="altl-dim altl-missing">Результат не записан.</p>
        <p v-else-if="step.status === 'running' && !bodyError" class="altl-dim">Выполняется…</p>
        <p v-else-if="bodyError && !step.loaded" class="altl-error">
          Не удалось загрузить тело: {{ bodyError }}
          <button class="btn small" type="button" @click="emit('retry')">Повторить</button>
        </p>
        <p v-else-if="step.error && !step.resultText.trim()" class="altl-plain mono altl-tool-error">
          Ошибка: {{ step.error }}
        </p>
        <FieldList v-else-if="resultNodes.length" :nodes="resultNodes" />
        <p v-else-if="step.resultText" class="altl-plain mono">{{ step.resultText }}</p>
        <p v-else-if="step.loaded && step.status === 'ok'" class="altl-dim">Пустой ответ.</p>
        <p v-else-if="!step.loaded" class="altl-dim">Тело ответа ещё не загружено.</p>
        <RawJson
          v-if="step.resultText"
          title="Выход — сырые данные" :json="step.resultText"
        />
        <RawJson v-else-if="step.error" title="Ошибка — значение" :json="step.error" />
        <RawJson
          v-else-if="step.loaded && step.status === 'ok'"
          title="Выход — сырые данные" :json="step.resultText"
        />
      </section>
    </div>
  </div>
</template>

<style>
.altl-tool { border-left: 1px solid var(--border); }
.altl-tool-head {
  display: flex; align-items: center; gap: 4px 8px; flex-wrap: wrap;
  width: 100%; text-align: left;
  background: none; border: none; color: var(--text);
  padding: 7px 8px; cursor: pointer; font-size: 13px;
  border-radius: 6px; min-width: 0;
}
.altl-tool-head:hover { background: var(--bg-hover); }
.altl-chevron {
  color: var(--text-dim); font-size: 14px; line-height: 1;
  transition: transform 0.15s ease; flex: none;
}
.altl-tool-open .altl-chevron { transform: rotate(90deg); }
.altl-tool-name {
  font-family: ui-monospace, 'Cascadia Mono', Menlo, monospace; font-size: 13px; flex: none;
  max-width: 240px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.altl-tool-preview {
  color: var(--text-dim); font-size: 12px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  min-width: 0; flex: 1 1 160px;
}
.altl-tool-status { flex: none; font-size: 12px; color: var(--text-dim); overflow-wrap: anywhere; }
.altl-tool-time { flex: none; font-size: 12px; color: var(--text-dim); }
.altl-tool-status.altl-st-ok { color: var(--ok); }
.altl-tool-status.altl-st-err { color: var(--danger); }
.altl-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; }
.altl-dot-ok { background: var(--ok); }
.altl-dot-run { background: var(--accent); }
.altl-dot-miss { background: var(--text-dim); opacity: 0.5; }
.altl-dot-err { background: var(--danger); }
.altl-tool-body { padding: 4px 8px 10px 24px; display: grid; grid-template-columns: minmax(0, 1fr); gap: 10px; min-width: 0; }
.altl-tool-body > * { min-width: 0; overflow-wrap: anywhere; }
.altl-tool-error { color: var(--danger); font-size: 13px; }
.altl-io {
  border: 1px solid var(--border); border-radius: var(--radius);
  background: var(--bg); padding: 8px 10px; min-width: 0;
  grid-template-columns: minmax(0, 1fr);
}
.altl-io-head { display: flex; justify-content: space-between; align-items: center; gap: 8px; margin-bottom: 6px; flex-wrap: wrap; }
.altl-io-title {
  font-size: 11px; text-transform: uppercase; letter-spacing: 0.06em;
  color: var(--text-dim);
}
.altl-plain { margin: 0; white-space: pre-wrap; word-break: break-word; overflow-wrap: anywhere; min-width: 0; }
.altl-dim { color: var(--text-dim); font-size: 13px; margin: 2px 0; overflow-wrap: anywhere; min-width: 0; }
.altl-missing { font-style: italic; }
</style>
