import { defineConfig } from 'vitepress'

export default defineConfig({
  lang: 'zh-CN',
  title: 'harness-builder',
  description: '让开发 Agent 帮做题 Agent 适应一个领域，用没见过的题验证效果',
  base: process.env.VITEPRESS_BASE || '/harness-builder/',
  head: [
    ['meta', { name: 'theme-color', content: '#00b48a' }]
  ],
  themeConfig: {
    siteTitle: 'harness-builder',
    nav: [
      { text: '快速上手', link: '/tutorials/quickstart' },
      { text: '接入项目', link: '/tutorials/connect' },
      { text: '接入 Benchmark', link: '/tutorials/benchmark' },
      { text: '命令速查', link: '/reference/cli' },
      { text: '参与开发', link: 'https://github.com/Xi0ng-Jun/harness-builder/blob/main/CONTRIBUTING.md' }
    ],
    sidebar: [
      {
        text: '开始',
        collapsed: false,
        items: [
          { text: '一次实验怎样进行', link: '/guide/overview' },
          { text: '安装和配置', link: '/guide/installation' },
          { text: '用四张工单检查评分', link: '/tutorials/quickstart' }
        ]
      },
      {
        text: '使用自己的项目',
        collapsed: false,
        items: [
          { text: '准备案例和评分规则', link: '/modules/tasks' },
          { text: '接入文件或表格', link: '/tutorials/connect' },
          { text: '接入已有程序', link: '/modules/products' },
          { text: '接入通用 Benchmark', link: '/tutorials/benchmark' },
          { text: '运行一次优化', link: '/modules/optimization' },
          { text: '看结果、导出和回退', link: '/modules/results' }
        ]
      },
      {
        text: '查问题',
        collapsed: false,
        items: [
          { text: '命令速查', link: '/reference/cli' },
          { text: '常见问题', link: '/reference/troubleshooting' },
          { text: '预留题和盲考的区别', link: '/reference/architecture' }
        ]
      },
      {
        text: '研究与开发',
        collapsed: false,
        items: [
          { text: '我们为什么做这个项目', link: '/guide/core' },
          { text: '进阶指南', link: 'https://github.com/Xi0ng-Jun/harness-builder/blob/main/docs/README.md' },
          { text: '贡献者指南', link: 'https://github.com/Xi0ng-Jun/harness-builder/blob/main/CONTRIBUTING.md' }
        ]
      }
    ],
    outline: {
      level: [2, 3],
      label: '本页目录'
    },
    search: {
      provider: 'local',
      options: {
        translations: {
          button: {
            buttonText: '搜索文档',
            buttonAriaLabel: '搜索文档'
          },
          modal: {
            displayDetails: '显示详细列表',
            resetButtonTitle: '清除搜索条件',
            backButtonTitle: '关闭搜索',
            noResultsText: '没有找到相关结果',
            footer: {
              selectText: '选择',
              selectKeyAriaLabel: '回车键',
              navigateText: '切换',
              navigateUpKeyAriaLabel: '向上箭头',
              navigateDownKeyAriaLabel: '向下箭头',
              closeText: '关闭',
              closeKeyAriaLabel: 'Esc 键'
            }
          }
        }
      }
    },
    docFooter: {
      prev: '上一页',
      next: '下一页'
    },
    darkModeSwitchLabel: '外观主题',
    lightModeSwitchTitle: '切换到浅色模式',
    darkModeSwitchTitle: '切换到深色模式',
    sidebarMenuLabel: '目录菜单',
    returnToTopLabel: '回到顶部',
    langMenuLabel: '切换语言',
    skipToContentLabel: '跳到正文',
    notFound: {
      code: '404',
      title: '页面未找到',
      quote: '当前路径没有对应文档，请检查链接或返回首页浏览完整教程。',
      linkLabel: '返回首页',
      linkText: '返回首页'
    },
    socialLinks: [
      { icon: 'github', link: 'https://github.com/Xi0ng-Jun/harness-builder' }
    ],
    footer: {
      message: 'harness-builder 文档',
      copyright: 'Go 单文件版 · Linux x86_64'
    }
  }
})
