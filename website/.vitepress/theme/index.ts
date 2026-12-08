import type { Theme } from 'vitepress'
import DefaultTheme from 'vitepress/theme'
import WorkflowHeroDiagram from './components/WorkflowHeroDiagram.vue'
import ModuleCards from './components/ModuleCards.vue'
import TerminalBlock from './components/TerminalBlock.vue'
import './custom.css'

export default {
  extends: DefaultTheme,
  enhanceApp({ app }) {
    app.component('WorkflowHeroDiagram', WorkflowHeroDiagram)
    app.component('ModuleCards', ModuleCards)
    app.component('TerminalBlock', TerminalBlock)
  }
} satisfies Theme
