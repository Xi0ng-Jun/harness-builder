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
    label: '全部总览',
    heading: '从准备输入到盲测导出的完整闭环',
    summary:
      '只需准备好待优化程序与业务题目，hb-host 会自动拆分练习题与隔离考题，在断网沙盒里持续试错打磨外挂（v0→vN），再在独立考官环境盲测对比并导出可投产目录。',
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
    label: '① 准备输入',
    heading: '准备待优化程序、业务题目与可选专家经验',
    summary:
      '选择内置 Agent（dsh / claude-code / codex）或自研程序适配器，划分公开练习题与上锁保留考题 🔒（或用 tasks new 无代码制题），再按需把规范手册与排障笔记放进 materials/。',
    command: 'hb-host new my-proj && cd my-proj && hb-host tasks new case-01 && hb-host tasks check --run',
    activeNodes: ['input-product', 'input-tasks', 'input-materials'],
    activeFlows: ['in-to-loop'],
  },
  {
    id: 'setup',
    label: '② 体检与组装',
    heading: '环境连通体检、锁定题集划分与装配 v0',
    summary:
      '先运行 doctor 检查 Docker、Harbor、上游密钥与模型服务连通性；再运行 setup 锁定练习题与隔离考题划分（开发沙盒永不接触考题答案与判卷脚本），并将初始外挂 v0 装入工作区。',
    command: 'hb-host doctor --model && hb-host setup',
    activeNodes: ['input-product', 'input-tasks', 'loop-setup', 'loop-harness', 'guardrail'],
    activeFlows: ['in-to-loop'],
  },
  {
    id: 'loop',
    label: '③ 自动打磨循环',
    heading: '断网沙盒教练读日志改外挂，容器试跑并冻结交付',
    summary:
      'hb-host go 先执行访问检查（check）与基线跑分（baseline），随后启动断网开发教练沙盒（--network none），只看练习题日志迭代 harness/（v0→v1→vN），并通过本地计量网关与 deliver 试跑冻结版本。',
    command: 'hb-host go --detach && hb-host status',
    activeNodes: ['input-materials', 'loop-dev', 'loop-harness', 'loop-container', 'guardrail'],
    activeFlows: ['loop-cycle'],
  },
  {
    id: 'exam',
    label: '④ 盲测对比考试',
    heading: '独立考官在隔离考题上干净重判，生成中文对比表',
    summary:
      '考官容器仅在保留考题 🔒 上同条件运行基线 v0 与交付版本，防止过拟合或作弊。考后自动生成带账本序号的中文提分对比汇总表（report）与单文件交互网页快照（hb-view.html）。',
    command: 'hb-host go --exam --detach && hb-host report && hb-host view --out hb-view.html',
    activeNodes: ['input-tasks', 'loop-harness', 'loop-container', 'loop-exam', 'guardrail', 'out-report'],
    activeFlows: ['loop-to-report'],
  },
  {
    id: 'export',
    label: '⑤ 导出投入使用',
    heading: '校验哈希账本，导出可投产外挂或开启多轮接力',
    summary:
      'hb-host export 会校验账本链路与目录树哈希，将最终外挂复制为可读写目录（含可执行 start 与使用说明 README.md），可直接接入生产或作为下一轮 [solver] harness 继续优化。',
    command: 'hb-host export ./prod-harness',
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
  <section class="hb-wf" aria-label="harness-builder 工作流程交互总览">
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
          <span class="hb-wf__col-title">你准备的输入</span>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('input-product') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">待优化程序 / Agent</span>
          </div>
          <p class="hb-node__meta">内置 dsh / claude-code / codex 或自研程序适配器</p>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('input-tasks') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">公开练习题 vs 隔离上锁考题 🔒</span>
          </div>
          <p class="hb-node__meta">practice/ 供沙盒试错，exam 考题物理隔离防泄题</p>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('input-materials') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">可选专家经验 materials/</span>
          </div>
          <p class="hb-node__meta">规范文档、排障经验与领域技巧（只读投喂教练）</p>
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
          <span class="hb-wf__col-title">hb-host go 断网打磨循环</span>
        </div>

        <div :class="['hb-setup-pill', 'hb-node', { 'is-active': isNodeActive('loop-setup') }]">
          <span class="hb-node__dot" aria-hidden="true" />
          <span class="hb-setup-pill__text">doctor 体检连通 + setup 锁定题集并装配 v0</span>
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
                <span class="hb-node__title">开发教练沙盒</span>
              </div>
              <p class="hb-node__meta">develop（--network none），读练习日志改策略</p>
            </div>

            <div :class="['hb-node', { 'is-active': isNodeActive('loop-harness') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">外挂演进 v0 → v1 → vN</span>
              </div>
              <p class="hb-node__meta">harness/ 版本演进与 MANIFEST.md 账本记录</p>
            </div>

            <div :class="['hb-node', { 'is-active': isNodeActive('loop-container') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">断网做题容器 + 本地计量网关</span>
              </div>
              <p class="hb-node__meta">Harbor 隔离运行 + Gateway 限流与 Token 计量</p>
            </div>

            <div :class="['hb-node', { 'is-active': isNodeActive('loop-exam') }]">
              <div class="hb-node__head">
                <span class="hb-node__dot" aria-hidden="true" />
                <span class="hb-node__title">独立考官干净重判</span>
              </div>
              <p class="hb-node__meta">deliver 冻结验收 / exam 考题盲测同条件对比</p>
            </div>
          </div>
        </div>

        <div :class="['hb-guardrail', 'hb-node', { 'is-active': isNodeActive('guardrail') }]">
          <span class="hb-guardrail__icon" aria-hidden="true">🔒</span>
          <span class="hb-guardrail__text">
            安全护栏：隔离考题永不挂载进开发沙盒，零外网访问，账本 SHA-256 防篡改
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
          <span class="hb-wf__col-title">你拿到的成果</span>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('out-report') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">中文盲测提分对比表 &amp; hb-view.html</span>
          </div>
          <p class="hb-node__meta">清晰对比基线 v0 与交付版本的均分、耗时、请求与 Token</p>
        </div>

        <div :class="['hb-node', { 'is-active': isNodeActive('out-export') }]">
          <div class="hb-node__head">
            <span class="hb-node__dot" aria-hidden="true" />
            <span class="hb-node__title">hb-host export 成品外挂目录</span>
          </div>
          <p class="hb-node__meta">通过哈希校验的可读写目录与 start 入口，支持生产部署与接力</p>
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
          <span class="hb-wf__cmd-label">对应命令行</span>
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
