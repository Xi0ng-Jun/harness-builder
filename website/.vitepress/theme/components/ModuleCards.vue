<script setup lang="ts">
import { computed } from 'vue'
import { useData, withBase } from 'vitepress'

export interface ModuleCardItem {
  title: string
  badge?: string
  description: string
  href: string
  command?: string
}

const props = defineProps<{
  cards?: ModuleCardItem[]
  group?: 'all' | 'tutorials' | 'modules'
}>()

const { site } = useData()

const TUTORIAL_CARDS: ModuleCardItem[] = [
  {
    title: '实战一：10 分钟跑通内置 Agent',
    badge: '零代码入门',
    description: '从 tiny 示例出发，走通 new → doctor → setup → go --exam → report → export 完整闭环。',
    href: '/tutorials/quickstart',
    command: 'hb-host new demo --example tiny',
  },
  {
    title: '实战二：5 步接入最简自研脚本',
    badge: '极简自研',
    description: '只写 1 个 35 行 hello.py + 3 样 adapter 文件，复用 tiny 题亲眼看到 0 分 → 1 分提分。',
    href: '/tutorials/hello-world',
    command: 'hb-host new try-hello --example tiny',
  },
  {
    title: '实战三：芯片签核多轮工具实战',
    badge: '业务进阶',
    description: '以 signoff-bot 为例，用 plugin.py 多轮工具和 tasks new --wrong 接入完整业务。',
    href: '/tutorials/custom-app',
    command: 'hb-host go --exam --detach',
  },
]

const MODULE_CARDS: ModuleCardItem[] = [
  {
    title: '模块 1：题目准备与无代码制题',
    badge: '题目管理',
    description: '接入 Harbor 题集、tasks new 五文件脚手架、--wrong 校验与共享考题库。',
    href: '/modules/tasks',
    command: 'hb-host tasks check --run',
  },
  {
    title: '模块 2：做题与开发产品接入',
    badge: '产品适配',
    description: '内置 dsh / claude-code / codex 对比、固定参数与自研 adapter 目录规范。',
    href: '/modules/products',
    command: 'hb-host product install dsh ~/.local/share/hb-products/dsh',
  },
  {
    title: '模块 3：无人值守优化与经验投喂',
    badge: '自动打磨',
    description: 'go 断点续跑、--detach 后台运行、materials/ 投喂专家文档与预算规划。',
    href: '/modules/optimization',
    command: 'hb-host add-material ./materials',
  },
  {
    title: '模块 4：对比报告、视图与导出复用',
    badge: '成果交付',
    description: '解读中文提分汇总表、导出单文件 HTML 快照，以及多轮外挂接力优化。',
    href: '/modules/results',
    command: 'hb-host export ./prod-harness',
  },
]

const DEFAULT_CARDS: ModuleCardItem[] = [...TUTORIAL_CARDS, ...MODULE_CARDS]

const resolvedCards = computed(() => {
  if (props.cards && props.cards.length > 0) {
    return props.cards
  }
  if (props.group === 'tutorials') {
    return TUTORIAL_CARDS
  }
  if (props.group === 'modules') {
    return MODULE_CARDS
  }
  return DEFAULT_CARDS
})

const gridClass = computed(() =>
  resolvedCards.value.length === 2 || resolvedCards.value.length === 4
    ? 'hb-module-grid hb-module-grid--two'
    : 'hb-module-grid'
)

function resolveHref(raw: string): string {
  if (!raw || raw.startsWith('#') || /^(?:https?:|mailto:|tel:)/i.test(raw)) {
    return raw
  }
  const match = /^([^?#]*)(.*)$/.exec(raw)
  const pathPart = match ? match[1] : raw
  const suffix = match ? match[2] : ''
  let normalized = pathPart.startsWith('/') ? pathPart : `/${pathPart}`
  const isCleanUrls = Boolean(site.value?.cleanUrls)
  if (normalized !== '/' && !normalized.endsWith('/')) {
    if (isCleanUrls && normalized.endsWith('.html')) {
      normalized = normalized.slice(0, -5)
    } else if (!isCleanUrls && !normalized.endsWith('.html')) {
      normalized = `${normalized}.html`
    }
  }
  return withBase(`${normalized}${suffix}`)
}
</script>

<template>
  <div :class="gridClass">
    <a
      v-for="card in resolvedCards"
      :key="card.href + card.title"
      :href="resolveHref(card.href)"
      class="hb-module-card"
    >
      <div class="hb-module-card__top">
        <span v-if="card.badge" class="hb-module-card__badge">{{ card.badge }}</span>
        <span class="hb-module-card__arrow" aria-hidden="true">→</span>
      </div>
      <h3 class="hb-module-card__title">{{ card.title }}</h3>
      <p class="hb-module-card__desc">{{ card.description }}</p>
      <code v-if="card.command" class="hb-module-card__cmd">{{ card.command }}</code>
    </a>
  </div>
</template>

<style scoped>
.hb-module-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 16px;
  margin: 20px 0;
}

@media (min-width: 640px) {
  .hb-module-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (min-width: 960px) {
  .hb-module-grid:not(.hb-module-grid--two) {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
}

.hb-module-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 20px;
  border-radius: 12px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface, #ffffff);
  text-decoration: none !important;
  color: inherit;
  transition: border-color 180ms ease, box-shadow 180ms ease, transform 180ms ease;
}

.hb-module-card:hover,
.hb-module-card:focus-visible {
  border-color: var(--hb-mint, #00b48a);
  box-shadow: 0 8px 24px rgba(0, 212, 164, 0.08);
  transform: translateY(-2px);
  outline: none;
}

.hb-module-card__top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.hb-module-card__badge {
  display: inline-flex;
  align-items: center;
  padding: 2px 10px;
  border-radius: 9999px;
  font-size: 12px;
  font-weight: 600;
  color: var(--hb-mint, #00b48a);
  background: var(--hb-mint-soft, rgba(0, 180, 138, 0.1));
}

.hb-module-card__arrow {
  font-size: 14px;
  color: var(--hb-muted, #888888);
  transition: transform 180ms ease, color 180ms ease;
}

.hb-module-card:hover .hb-module-card__arrow {
  color: var(--hb-mint, #00b48a);
  transform: translateX(3px);
}

.hb-module-card__title {
  margin: 0 !important;
  padding: 0 !important;
  border: none !important;
  font-size: 16px;
  font-weight: 600;
  line-height: 1.4;
  color: var(--hb-ink, #0a0a0a);
}

.hb-module-card__desc {
  margin: 0 !important;
  flex: 1;
  font-size: 14px;
  line-height: 1.6;
  color: var(--hb-steel, #5a5a5c);
}

.hb-module-card__cmd {
  display: block;
  margin-top: 4px;
  padding: 6px 10px;
  border-radius: 8px;
  border: 1px solid var(--hb-hairline, #e5e5e5);
  background: var(--hb-surface-muted, #f7f7f7);
  font-family: var(--vp-font-family-mono);
  font-size: 12px;
  line-height: 1.4;
  color: var(--hb-ink, #0a0a0a);
  overflow-x: auto;
  white-space: nowrap;
}

@media (prefers-reduced-motion: reduce) {
  .hb-module-card,
  .hb-module-card__arrow {
    transition: none;
  }

  .hb-module-card:hover,
  .hb-module-card:focus-visible {
    transform: none;
  }

  .hb-module-card:hover .hb-module-card__arrow {
    transform: none;
  }
}
</style>
