<script setup lang="ts">
import { computed, onBeforeUnmount, ref, useId, watch } from 'vue'

export type WorkflowStageId = 'all' | 'prepare' | 'setup' | 'loop' | 'exam' | 'export'

interface StageMeta {
  id: WorkflowStageId
  label: string
  heading: string
  summary: string
  command: string
  activeNodes: string[]
  activeFlows: string[]
}

const VALID_STAGES = new Set<WorkflowStageId>(['all', 'prepare', 'setup', 'loop', 'exam', 'export'])

const STAGE_ALIASES: Record<string, WorkflowStageId> = {
  input: 'prepare',
  develop: 'loop',
}

function normalizeStage(value?: string): WorkflowStageId {
  if (!value) return 'all'
  const mapped = STAGE_ALIASES[value] ?? value
  return VALID_STAGES.has(mapped as WorkflowStageId) ? (mapped as WorkflowStageId) : 'all'
}

const props = withDefaults(
  defineProps<{
    initialStage?: string
  }>(),
  {
    initialStage: 'all',
  }
)

const activeStage = ref<WorkflowStageId>(normalizeStage(props.initialStage))

watch(
  () => props.initialStage,
  (next) => {
    activeStage.value = normalizeStage(next)
  }
)

const markerId = `hb-arrow-${useId()}`
const markerActiveId = `hb-arrow-active-${useId()}`

const STAGES: StageMeta[] = [
  {
    id: 'all',
    label: '全部',
    heading: '从题目和程序，到报告和外挂',
    summary:
      '你准备要优化的程序、练习题和考试题。开发 agent 在断网沙盒里用练习题反复修改外挂；交付的版本再和原版一起做考试题；最后得到对比报告和导出的外挂。',
    command: 'hb-host new demo --example tiny && cd demo && hb-host setup && hb-host go --exam --detach',
    activeNodes: [
      'input-product',
      'input-tasks',
      'input-materials',
      'loop-setup',
      'loop-dev',
      'loop-harness',
      'loop-container',
      'loop-exam',
      'guardrail',
      'out-report',
      'out-export',
    ],
    activeFlows: ['in-to-loop', 'loop-cycle', 'loop-to-report', 'loop-to-export'],
  },
  {
    id: 'prepare',
    label: '① 准备',
    heading: '准备程序、题目和参考材料',
    summary:
      '做题产品用内置的 dsh、claude-code、codex，或接入自己的程序。题目分成练习题和考试题两组。有文档、规范或经验笔记的话放进 materials/，没有可以不放。',
    command: 'hb-host new my-proj && cd my-proj && hb-host tasks new case-01 && hb-host tasks check --run',
    activeNodes: ['input-product', 'input-tasks', 'input-materials'],
    activeFlows: ['in-to-loop'],
  },
  {
    id: 'setup',
    label: '② 检查和组装',
    heading: '检查环境，锁定划分，生成场景',
    summary:
      'doctor 检查 Docker、Harbor、密钥和模型服务是否可用。setup 把配置和题目组装成场景，并锁定哪些是练习题、哪些是考试题。原始外挂记为 v0。',
    command: 'hb-host doctor --model && hb-host setup',
    activeNodes: ['input-product', 'input-tasks', 'loop-setup', 'loop-harness', 'guardrail'],
    activeFlows: ['in-to-loop'],
  },
  {
    id: 'loop',
    label: '③ 开发',
    heading: '开发 agent 读日志、改外挂、试跑，直到交付',
    summary:
      'go 先做接入检查和基线，然后启动开发 agent。它在断网沙盒里只能看到练习题和运行日志，每次试跑存下一个外挂版本。它交付的版本要在干净环境里再试跑一次，通过才算数。',
    command: 'hb-host go --detach && hb-host status',
    activeNodes: ['input-materials', 'loop-dev', 'loop-harness', 'loop-container', 'guardrail'],
    activeFlows: ['loop-cycle'],
  },
  {
    id: 'exam',
    label: '④ 考试',
    heading: '交付版和原版做同一批考试题',
    summary:
      '考试题从未进过开发沙盒。交付的版本和原版 v0 用同样的模型、设置和预算各做一遍，报告并排列出两者的分数和花费。',
    command: 'hb-host go --exam --detach',
    activeNodes: ['input-tasks', 'loop-harness', 'loop-container', 'loop-exam', 'guardrail', 'out-report'],
    activeFlows: ['loop-to-report'],
  },
  {
    id: 'export',
    label: '⑤ 导出',
    heading: '把交付的外挂导出成一个文件夹',
    summary:
      'export 核对记录后，把交付的外挂复制成一个普通文件夹，附一份说明。可以直接用在生产环境，也可以作为下一轮优化的起点。',
    command: 'hb-host export ./out',
    activeNodes: ['loop-harness', 'out-export'],
    activeFlows: ['loop-to-export'],
  },
]

const currentStage = computed(
  () => STAGES.find((stage) => stage.id === activeStage.value) ?? STAGES[0]
)

function isNodeActive(nodeId: string): boolean {
  return currentStage.value.activeNodes.includes(nodeId)
}

function isFlowActive(flowId: string): boolean {
  return currentStage.value.activeFlows.includes(flowId)
}

const copied = ref(false)
let copyTimer: ReturnType<typeof setTimeout> | undefined

async function copyCommand() {
  const text = currentStage.value.command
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
  <section class="hb-wf" aria-label="harness-builder 工作流程">
    <div class="hb-wf__tabs" role="tablist" aria-label="流程阶段切换">
      <button
        v-for="stage in STAGES"
        :key="stage.id"
        type="button"
        role="tab"
        :aria-selected="activeStage === stage.id"
        :class="['hb-wf__tab', { 'is-selected': activeStage === stage.id }]"
        @click="activeStage = stage.id"
      >
        {{ stage.label }}
      </button>
    </div>

    <div class="hb-wf__board">
      <div class="hb-wf__col hb-wf__col--input">
        <div class="hb-wf__col-head">
          <span class="hb-wf__col-tag">INPUT</span>
          <span class="hb-wf__col-title">你准备的</span>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('input-product') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">要优化的程序</span>
          </div>
          <p class="hb-node__meta">内置的 dsh、claude-code、codex，或你自己的程序</p>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('input-tasks') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">练习题和考试题</span>
          </div>
          <p class="hb-node__meta">练习题给开发 agent 反复试；考试题它看不到</p>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('input-materials') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">参考材料（可选）</span>
          </div>
          <p class="hb-node__meta">文档、规范、经验笔记，开发 agent 只读</p>
        </div>
      </div>

      <div class="hb-wf__bridge hb-wf__bridge--desktop" aria-hidden="true">
        <svg viewBox="0 0 48 240" class="hb-bridge-svg">
          <defs>
            <marker :id="markerId" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">
              <path d="M 0 1 L 8 5 L 0 9 z" fill="var(--hb-line-muted)" />
            </marker>
            <marker :id="markerActiveId" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">
              <path d="M 0 1 L 8 5 L 0 9 z" fill="var(--hb-mint)" />
            </marker>
          </defs>
          <path
            d="M 2 52 C 20 52, 24 108, 44 108"
            :class="['hb-flow-path', { 'is-active': isFlowActive('in-to-loop') }]"
            :marker-end="`url(#${isFlowActive('in-to-loop') ? markerActiveId : markerId})`"
          />
          <path
            d="M 2 120 L 44 120"
            :class="['hb-flow-path', { 'is-active': isFlowActive('in-to-loop') }]"
            :marker-end="`url(#${isFlowActive('in-to-loop') ? markerActiveId : markerId})`"
          />
          <path
            d="M 2 188 C 20 188, 24 132, 44 132"
            :class="['hb-flow-path', { 'is-active': isFlowActive('in-to-loop') }]"
            :marker-end="`url(#${isFlowActive('in-to-loop') ? markerActiveId : markerId})`"
          />
        </svg>
      </div>

      <div class="hb-wf__bridge hb-wf__bridge--mobile" aria-hidden="true">
        <svg viewBox="0 0 24 28" class="hb-bridge-mobile-svg">
          <path
            d="M 12 2 L 12 22"
            :class="['hb-flow-path', { 'is-active': isFlowActive('in-to-loop') }]"
          />
          <path
            d="M 7 17 L 12 23 L 17 17"
            fill="none"
            :stroke="isFlowActive('in-to-loop') ? 'var(--hb-mint)' : 'var(--hb-line-muted)'"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
        </svg>
      </div>

      <div class="hb-wf__col hb-wf__col--loop">
        <div class="hb-wf__col-head">
          <span class="hb-wf__col-tag">SANDBOX LOOP</span>
          <span class="hb-wf__col-title">hb-host go 自动完成</span>
        </div>

        <div :class="['hb-setup-pill', 'hb-node', { 'is-active': isNodeActive('loop-setup') }]">
          <span class="hb-node__dot" aria-hidden="true" />
          <span class="hb-setup-pill__text">doctor 检查环境，setup 锁定划分</span>
        </div>

        <div class="hb-loop-stage">
          <svg viewBox="0 0 420 210" preserveAspectRatio="none" class="hb-loop-svg" aria-hidden="true">
            <rect
              x="76"
              y="38"
              width="268"
              height="134"
              rx="22"
              :class="['hb-flow-path', 'hb-loop-ring', { 'is-active': isFlowActive('loop-cycle') }]"
            />
          </svg>

          <div class="hb-loop-grid">
            <div :class="['hb-node', { 'is-active': isNodeActive('loop-dev') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">开发 agent（断网沙盒）</span>
              </div>
              <p class="hb-node__meta">读练习题的运行日志，修改外挂</p>
            </div>

            <div :class="['hb-node', { 'is-active': isNodeActive('loop-harness') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">外挂版本 v0、v1、…</span>
              </div>
              <p class="hb-node__meta">每次试跑存下一个版本，v0 是原版</p>
            </div>

            <div :class="['hb-node', { 'is-active': isNodeActive('loop-container') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">题目容器（断网）</span>
              </div>
              <p class="hb-node__meta">做题并判卷；模型请求经本机出口计数和限额</p>
            </div>

            <div :class="['hb-node', { 'is-active': isNodeActive('loop-exam') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">交付检查和考试</span>
              </div>
              <p class="hb-node__meta">交付版先试跑一次，再和原版做考试题</p>
            </div>
          </div>
        </div>

        <div :class="['hb-guardrail', 'hb-node', { 'is-active': isNodeActive('guardrail') }]">
          <span class="hb-guardrail__icon" aria-hidden="true">🔒</span>
          <span class="hb-guardrail__text">
            考试题不进开发沙盒；沙盒和题目容器都不能上网；每一步都记进账本
          </span>
        </div>
      </div>

      <div class="hb-wf__bridge hb-wf__bridge--desktop" aria-hidden="true">
        <svg viewBox="0 0 48 240" class="hb-bridge-svg">
          <path
            d="M 2 96 C 22 96, 24 72, 44 72"
            :class="['hb-flow-path', { 'is-active': isFlowActive('loop-to-report') }]"
            :marker-end="`url(#${isFlowActive('loop-to-report') ? markerActiveId : markerId})`"
          />
          <path
            d="M 2 146 C 22 146, 24 168, 44 168"
            :class="['hb-flow-path', { 'is-active': isFlowActive('loop-to-export') }]"
            :marker-end="`url(#${isFlowActive('loop-to-export') ? markerActiveId : markerId})`"
          />
        </svg>
      </div>

      <div class="hb-wf__bridge hb-wf__bridge--mobile" aria-hidden="true">
        <svg viewBox="0 0 24 28" class="hb-bridge-mobile-svg">
          <path
            d="M 12 2 L 12 22"
            :class="['hb-flow-path', { 'is-active': isFlowActive('loop-to-report') || isFlowActive('loop-to-export') }]"
          />
          <path
            d="M 7 17 L 12 23 L 17 17"
            fill="none"
            :stroke="isFlowActive('loop-to-report') || isFlowActive('loop-to-export') ? 'var(--hb-mint)' : 'var(--hb-line-muted)'"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
        </svg>
      </div>

      <div class="hb-wf__col hb-wf__col--output">
        <div class="hb-wf__col-head">
          <span class="hb-wf__col-tag">OUTPUT</span>
          <span class="hb-wf__col-title">你得到的</span>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('out-report') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">对比报告和网页</span>
          </div>
          <p class="hb-node__meta">交付版和原版在考试题上的分数、耗时和花费</p>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('out-export') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">导出的外挂</span>
          </div>
          <p class="hb-node__meta">一个普通文件夹，可直接使用或作为下一轮起点</p>
        </div>
      </div>
    </div>

    <div class="hb-wf__detail">
      <div class="hb-wf__explain">
        <div class="hb-wf__explain-label">这一步在做什么</div>
        <div class="hb-wf__explain-title">{{ currentStage.heading }}</div>
        <p class="hb-wf__explain-text">{{ currentStage.summary }}</p>
      </div>

      <div class="hb-wf__cmd-card">
        <div class="hb-wf__cmd-top">
          <span class="hb-wf__cmd-label">对应的命令</span>
          <button
            type="button"
            class="hb-wf__copy-btn"
            :aria-label="copied ? '已复制命令' : '复制当前步骤命令'"
            @click="copyCommand"
          >
            {{ copied ? '已复制' : '复制命令' }}
          </button>
        </div>
        <div class="hb-wf__cmd-line">
          <span class="hb-wf__cmd-prompt" aria-hidden="true">$</span>
          <code>{{ currentStage.command }}</code>
        </div>
      </div>
    </div>
  </section>
</template>

<style scoped>
.hb-wf {
  margin: 24px 0 32px;
  padding: 20px;
  border-radius: 12px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface-soft, #fafafa);
}

.hb-wf__tabs {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 18px;
}

.hb-wf__tab {
  padding: 7px 14px;
  border-radius: 9999px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface, #ffffff);
  color: var(--hb-steel, #5a5a5c);
  font-size: 13px;
  font-weight: 500;
  line-height: 1.3;
  cursor: pointer;
  transition: border-color 180ms ease, background-color 180ms ease, color 180ms ease;
}

.hb-wf__tab:hover,
.hb-wf__tab:focus-visible {
  border-color: var(--hb-mint, #00b48a);
  color: var(--hb-ink, #0a0a0a);
  outline: none;
}

.hb-wf__tab.is-selected {
  background: var(--hb-mint, #00b48a);
  border-color: var(--hb-mint, #00b48a);
  color: #ffffff;
  font-weight: 600;
}

.dark .hb-wf__tab.is-selected {
  color: #0a0a0a;
}

.hb-wf__board {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 10px;
  align-items: stretch;
}

@media (min-width: 960px) {
  .hb-wf__board {
    grid-template-columns: minmax(0, 1fr) 44px minmax(0, 1.55fr) 44px minmax(0, 1fr);
    gap: 0;
  }
}

.hb-wf__col {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 14px;
  border-radius: 12px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface, #ffffff);
}

.hb-wf__col-head {
  display: flex;
  align-items: center;
  gap: 8px;
  padding-bottom: 4px;
}

.hb-wf__col-tag {
  padding: 2px 8px;
  border-radius: 9999px;
  font-family: var(--vp-font-family-mono);
  font-size: 10.5px;
  font-weight: 600;
  letter-spacing: 0.4px;
  color: var(--hb-mint, #00b48a);
  background: var(--hb-mint-soft, rgba(0, 180, 138, 0.1));
}

.hb-wf__col-title {
  font-size: 14px;
  font-weight: 600;
  color: var(--hb-ink, #0a0a0a);
}

.hb-wf__bridge--desktop {
  display: none;
}

.hb-wf__bridge--mobile {
  display: flex;
  justify-content: center;
  padding: 2px 0;
}

.hb-bridge-mobile-svg {
  width: 24px;
  height: 28px;
}

@media (min-width: 960px) {
  .hb-wf__bridge--desktop {
    display: flex;
    align-items: center;
    justify-content: center;
  }

  .hb-wf__bridge--mobile {
    display: none;
  }

  .hb-bridge-svg {
    width: 44px;
    height: 220px;
  }
}

.hb-setup-pill {
  flex-direction: row !important;
  align-items: center;
  gap: 8px !important;
  padding: 8px 12px !important;
  border-radius: 9999px !important;
  background: var(--hb-surface-muted, #f7f7f7) !important;
}

.hb-setup-pill__text {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--hb-ink, #0a0a0a);
}

.hb-loop-stage {
  position: relative;
}

.hb-loop-svg {
  display: none;
}

@media (min-width: 640px) {
  .hb-loop-svg {
    display: block;
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    pointer-events: none;
  }
}

.hb-loop-grid {
  position: relative;
  z-index: 1;
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 10px;
}

@media (min-width: 640px) {
  .hb-loop-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

.hb-node {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 11px 12px;
  border-radius: 10px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface, #ffffff);
  opacity: 0.45;
  transition: opacity 180ms ease, border-color 180ms ease, box-shadow 180ms ease;
}

.hb-node.is-active {
  opacity: 1;
  border-color: var(--hb-mint, #00b48a);
  box-shadow: 0 6px 18px rgba(0, 212, 164, 0.08);
}

.hb-node__head {
  display: flex;
  align-items: center;
  gap: 8px;
}

.hb-node__dot {
  position: relative;
  width: 8px;
  height: 8px;
  border-radius: 9999px;
  flex-shrink: 0;
  background: var(--hb-line-muted, #d4d4d8);
}

.hb-node.is-active .hb-node__dot {
  background: var(--hb-mint, #00b48a);
}

.hb-node.is-active .hb-node__dot::after {
  content: '';
  position: absolute;
  inset: -2px;
  border-radius: 9999px;
  border: 1.5px solid var(--hb-mint, #00b48a);
  animation: hb-pulse-ring 2s cubic-bezier(0.24, 0, 0.38, 1) infinite;
}

.hb-node__title {
  font-size: 13px;
  font-weight: 600;
  line-height: 1.35;
  color: var(--hb-ink, #0a0a0a);
}

.hb-node__meta {
  margin: 0 !important;
  font-size: 12px;
  line-height: 1.45;
  color: var(--hb-steel, #5a5a5c);
}

.hb-guardrail {
  flex-direction: row !important;
  align-items: center;
  gap: 8px !important;
  padding: 9px 12px !important;
  border-color: var(--hb-warn-border, rgba(195, 125, 13, 0.35)) !important;
  background: var(--hb-warn-soft, rgba(195, 125, 13, 0.1)) !important;
}

.hb-guardrail__icon {
  font-size: 14px;
  flex-shrink: 0;
}

.hb-guardrail__text {
  font-size: 12px;
  font-weight: 500;
  line-height: 1.4;
  color: var(--hb-ink, #0a0a0a);
}

.hb-flow-path {
  fill: none;
  stroke: var(--hb-line-muted, #d4d4d8);
  stroke-width: 2;
}

.hb-flow-path.is-active {
  stroke: var(--hb-mint, #00b48a);
  stroke-dasharray: 6 6;
  animation: hb-flow-dash 1.2s linear infinite;
}

.hb-wf__detail {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 14px;
  margin-top: 16px;
}

@media (min-width: 860px) {
  .hb-wf__detail {
    grid-template-columns: minmax(0, 1.3fr) minmax(0, 1fr);
  }
}

.hb-wf__explain,
.hb-wf__cmd-card {
  padding: 16px;
  border-radius: 12px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface, #ffffff);
}

.hb-wf__cmd-card {
  background: #1c1c1e;
  border-color: #2b2b2f;
}

.hb-wf__explain-label {
  display: inline-block;
  margin-bottom: 6px;
  padding: 2px 9px;
  border-radius: 9999px;
  font-size: 11.5px;
  font-weight: 600;
  color: var(--hb-mint, #00b48a);
  background: var(--hb-mint-soft, rgba(0, 180, 138, 0.1));
}

.hb-wf__explain-title {
  font-size: 15px;
  font-weight: 600;
  color: var(--hb-ink, #0a0a0a);
  margin-bottom: 4px;
}

.hb-wf__explain-text {
  margin: 0 !important;
  font-size: 13.5px;
  line-height: 1.6;
  color: var(--hb-steel, #5a5a5c);
}

.hb-wf__cmd-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 10px;
}

.hb-wf__cmd-label {
  font-size: 12px;
  font-weight: 500;
  color: #b3b3b3;
}

.hb-wf__copy-btn {
  padding: 3px 10px;
  border-radius: 9999px;
  border: 1px solid #333338;
  background: transparent;
  color: #d4d4d8;
  font-size: 12px;
  cursor: pointer;
  transition: border-color 180ms ease, color 180ms ease;
}

.hb-wf__copy-btn:hover,
.hb-wf__copy-btn:focus-visible {
  border-color: #00d4a4;
  color: #00d4a4;
  outline: none;
}

.hb-wf__cmd-line {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  font-family: var(--vp-font-family-mono);
  font-size: 13px;
  line-height: 1.5;
  overflow-x: auto;
}

.hb-wf__cmd-prompt {
  color: #00d4a4;
  font-weight: 600;
  user-select: none;
}

.hb-wf__cmd-line code {
  color: #ffffff;
  background: transparent !important;
  border: none !important;
  padding: 0 !important;
  font-family: inherit;
  white-space: pre-wrap;
  word-break: break-word;
}

@keyframes hb-flow-dash {
  to {
    stroke-dashoffset: -24;
  }
}

@keyframes hb-pulse-ring {
  0% {
    transform: scale(1);
    opacity: 0.65;
  }
  70%,
  100% {
    transform: scale(2.1);
    opacity: 0;
  }
}

@media (prefers-reduced-motion: reduce) {
  .hb-flow-path.is-active {
    animation: none;
    stroke-dasharray: none;
  }

  .hb-node.is-active .hb-node__dot::after {
    animation: none;
    opacity: 0;
  }

  .hb-node,
  .hb-wf__tab,
  .hb-wf__copy-btn {
    transition: none;
  }
}
</style>
