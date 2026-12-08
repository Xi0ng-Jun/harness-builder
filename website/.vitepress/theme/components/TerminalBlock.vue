<script setup lang="ts">
import { computed, onBeforeUnmount, ref } from 'vue'

const props = withDefaults(
  defineProps<{
    title?: string
    command?: string
    output?: string
    badge?: string
    prompt?: string
  }>(),
  {
    title: 'Terminal',
    prompt: '$',
  }
)

const copied = ref(false)
let copyTimer: ReturnType<typeof setTimeout> | undefined

const normalizedOutput = computed(() =>
  props.output ? props.output.replace(/\\n/g, '\n') : ''
)

const copyText = computed(() => (props.command || normalizedOutput.value || '').trim())

async function handleCopy() {
  const text = copyText.value
  if (!text) return
  let ok = false
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      ok = true
    } catch {
      ok = false
    }
  }
  if (!ok && typeof document !== 'undefined') {
    const ta = document.createElement('textarea')
    ta.value = text
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    try {
      ok = document.execCommand('copy')
    } finally {
      document.body.removeChild(ta)
    }
  }
  if (ok) {
    copied.value = true
    if (copyTimer) clearTimeout(copyTimer)
    copyTimer = setTimeout(() => {
      copied.value = false
    }, 1800)
  }
}

onBeforeUnmount(() => {
  if (copyTimer) clearTimeout(copyTimer)
})
</script>

<template>
  <div class="hb-terminal">
    <div class="hb-terminal__header">
      <div class="hb-terminal__meta">
        <span class="hb-terminal__dots" aria-hidden="true">
          <span class="hb-terminal__dot hb-terminal__dot--red" />
          <span class="hb-terminal__dot hb-terminal__dot--amber" />
          <span class="hb-terminal__dot hb-terminal__dot--green" />
        </span>
        <span class="hb-terminal__title">{{ title }}</span>
        <span v-if="badge" class="hb-terminal__badge">{{ badge }}</span>
      </div>
      <button
        v-if="copyText"
        type="button"
        class="hb-terminal__copy"
        :aria-label="copied ? '已复制命令' : '复制命令'"
        @click="handleCopy"
      >
        {{ copied ? '已复制' : '复制' }}
      </button>
    </div>

    <div class="hb-terminal__body">
      <div v-if="command" class="hb-terminal__cmd-row">
        <span class="hb-terminal__prompt" aria-hidden="true">{{ prompt }}</span>
        <code class="hb-terminal__cmd">{{ command }}</code>
      </div>
      <pre v-if="normalizedOutput" class="hb-terminal__output"><code>{{ normalizedOutput }}</code></pre>
      <div v-else-if="$slots.default" class="hb-terminal__slot">
        <slot />
      </div>
    </div>
  </div>
</template>

<style scoped>
.hb-terminal {
  margin: 20px 0;
  border-radius: 12px;
  border: 1px solid #2b2b2f;
  background: #1c1c1e;
  overflow: hidden;
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.12);
}

.hb-terminal__header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 10px 14px;
  background: #141416;
  border-bottom: 1px solid #2a2a2e;
}

.hb-terminal__meta {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}

.hb-terminal__dots {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.hb-terminal__dot {
  width: 9px;
  height: 9px;
  border-radius: 9999px;
}

.hb-terminal__dot--red {
  background: #d45656;
}

.hb-terminal__dot--amber {
  background: #c37d0d;
}

.hb-terminal__dot--green {
  background: #00d4a4;
}

.hb-terminal__title {
  font-family: var(--vp-font-family-mono);
  font-size: 12px;
  color: #b3b3b3;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.hb-terminal__badge {
  display: inline-flex;
  align-items: center;
  padding: 2px 8px;
  border-radius: 9999px;
  font-size: 11px;
  font-weight: 600;
  color: #00d4a4;
  background: rgba(0, 212, 164, 0.14);
  white-space: nowrap;
}

.hb-terminal__copy {
  padding: 4px 10px;
  border-radius: 9999px;
  border: 1px solid #333338;
  background: transparent;
  color: #d4d4d8;
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
  transition: border-color 180ms ease, color 180ms ease, background-color 180ms ease;
}

.hb-terminal__copy:hover,
.hb-terminal__copy:focus-visible {
  border-color: #00d4a4;
  color: #00d4a4;
  background: rgba(0, 212, 164, 0.08);
  outline: none;
}

.hb-terminal__body {
  padding: 14px 16px;
  font-family: var(--vp-font-family-mono);
  font-size: 13px;
  line-height: 1.55;
  color: #f4f4f5;
  overflow-x: auto;
}

.hb-terminal__cmd-row {
  display: flex;
  align-items: flex-start;
  gap: 8px;
}

.hb-terminal__prompt {
  color: #00d4a4;
  font-weight: 600;
  user-select: none;
  flex-shrink: 0;
}

.hb-terminal__cmd {
  font-family: inherit;
  font-size: inherit;
  color: #ffffff;
  background: transparent !important;
  border: none !important;
  padding: 0 !important;
  white-space: pre-wrap;
  word-break: break-word;
}

.hb-terminal__output {
  margin: 10px 0 0 !important;
  padding: 10px 0 0 !important;
  border-top: 1px dashed #2e2e34;
  background: transparent !important;
  font-family: inherit;
  font-size: 12.5px;
  line-height: 1.55;
  color: #d4d4d8;
  white-space: pre;
  overflow-x: auto;
}

.hb-terminal__output code {
  font-family: inherit;
  color: inherit;
  background: transparent !important;
  border: none !important;
  padding: 0 !important;
}

.hb-terminal__slot :deep(pre) {
  margin: 10px 0 0;
  padding: 10px 0 0;
  border-top: 1px dashed #2e2e34;
  background: transparent;
  font-family: var(--vp-font-family-mono);
  font-size: 12.5px;
  line-height: 1.55;
  color: #d4d4d8;
  white-space: pre;
  overflow-x: auto;
}

@media (prefers-reduced-motion: reduce) {
  .hb-terminal__copy {
    transition: none;
  }
}
</style>
