import { defineConfig } from 'vitepress'

export default defineConfig({
  lang: 'zh-CN',
  title: 'harness-builder',
  description: '自动打磨与盲测验证大模型 Agent 外挂的工程化工具',
  base: process.env.VITEPRESS_BASE || '/harness-builder/',
  head: [
    ['meta', { name: 'theme-color', content: '#00b48a' }]
  ],
  themeConfig: {
    siteTitle: 'harness-builder',
    nav: [
      { text: '总览', link: '/guide/overview', activeMatch: '^/guide/' },
      { text: '实战教程', link: '/tutorials/quickstart', activeMatch: '^/tutorials/' },
      { text: '核心模块', link: '/modules/tasks', activeMatch: '^/modules/' },
      { text: '命令参考', link: '/reference/cli', activeMatch: '^/reference/' }
    ],
    sidebar: [
      {
        text: '快速开始',
        collapsed: false,
        items: [
          { text: '核心概念与总览', link: '/guide/overview' },
          { text: '安装与单机初始化', link: '/guide/installation' }
        ]
      },
      {
        text: '实战教程',
        collapsed: false,
        items: [
          { text: '实战一：10 分钟跑通内置 Agent', link: '/tutorials/quickstart' },
          { text: '实战二：5 步接入最简自研脚本', link: '/tutorials/hello-world' },
          { text: '实战三：芯片签核多轮工具实战', link: '/tutorials/custom-app' }
        ]
      },
      {
        text: '核心模块',
        collapsed: false,
        items: [
          { text: '模块 1：题目准备与无代码制题', link: '/modules/tasks' },
          { text: '模块 2：做题与开发产品接入', link: '/modules/products' },
          { text: '模块 3：无人值守优化与专家经验', link: '/modules/optimization' },
          { text: '模块 4：对比报告、网页快照与导出', link: '/modules/results' }
        ]
      },
      {
        text: '命令与原理',
        collapsed: false,
        items: [
          { text: 'CLI 与配置全集速查', link: '/reference/cli' },
          { text: '常见报错与排障手册', link: '/reference/troubleshooting' },
          { text: '安全沙盒与六条核心规则', link: '/reference/architecture' }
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
      message: '基于本地沙盒与隔离盲测构建可复现的大模型外挂优化闭环',
      copyright: 'harness-builder Documentation'
    }
  }
})
