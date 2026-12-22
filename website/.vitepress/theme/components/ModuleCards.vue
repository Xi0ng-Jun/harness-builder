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
    title: '教程 1：跑通示例项目',
    badge: '第一次用',
    description: '用内置工单示例核对评分，再选择是否运行优化。',
    href: '/tutorials/quickstart',
    command: 'hb-host new demo --example tickets-native',
  },
  {
    title: '教程 2：接入自己的程序',
    badge: '旧版',
    description: '一个 35 行的脚本加三个接入文件，看它的提示词怎样被自动改好。',
    href: '/tutorials/hello-world',
    command: 'hb-host new try-hello --example tiny',
  },
  {
    title: '教程 3：完整案例 signoff-bot',
    badge: '旧版',
    description: '一个带工具扩展的程序，加 5 道自己出的签核题，从拉取材料到导出。',
    href: '/tutorials/custom-app',
    command: 'hb-host tasks check --run timing-slack-audit --wrong ...',
  },
]

const MODULE_CARDS: ModuleCardItem[] = [
  {
    title: '准备题目',
    badge: '题目',
    description: '把一个案例做成题、检验判卷、划分练习题和考试题、用现成的题集。',
    href: '/modules/tasks',
    command: 'hb-host tasks check --run',
  },
  {
    title: '接入产品',
    badge: '产品',
    description: '内置三个产品的差别、接入自己程序的约定、开发 agent 用另一套模型服务。',
    href: '/modules/products',
    command: 'hb-host doctor',
  },
  {
    title: '运行优化',
    badge: '运行',
    description: '一条命令跑完、中途查看和干预、给参考材料、定预算、手动分步执行。',
    href: '/modules/optimization',
    command: 'hb-host go --exam --detach',
  },
  {
    title: '看结果和导出',
    badge: '结果',
    description: '怎么读对比表、网页里有什么、版本号的含义、导出外挂。',
    href: '/modules/results',
    command: 'hb-host report',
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
