---
layout: home
hero:
  name: harness-builder
  text: 自动打磨与盲测验证大模型 Agent 外挂
  tagline: 在断网沙盒里自动试错演进外挂、在隔离考题上公平盲测出分，告别盲人摸象式手调。
  actions:
    - theme: brand
      text: 10 分钟快速上手
      link: /tutorials/quickstart
    - theme: alt
      text: 核心概念总览
      link: /guide/overview
features:
  - title: 断网沙盒自动打磨
    details: 开发教练仅能查看公开练习题日志，在隔离容器中反复改写 harness/ 并由 deliver 试跑冻结版本。
  - title: 物理隔离公平盲测
    details: 保留考题全程不挂载进开发沙盒，独立考官在考题上同条件对比基线与交付版。
  - title: 一键导出投产与接力
    details: 通过哈希账本校验后，用 hb-host export 导出可读写外挂目录，直接投入生产或开启下一轮优化。
---

## 为什么需要 harness-builder？

大模型的能力底座之外，决定业务最终稳定性和通过率的往往是**外挂装备（Harness）**：系统提示词、工具封装、上下文扫描策略、结果自检脚本以及调用编排。过去手调外挂常遇到三个痛点：

- **试错成本高**：手动看日志、改提示词、重跑验证，一轮下来耗费大量精力。
- **容易过拟合**：调着调着就把特定用例的答案或技巧写死了，换一批新任务照样丢分。
- **对比不可靠**：模型参数、工具权限或判卷条件前后不一致，看不清究竟是外挂提了分还是换了测试条件。

`harness-builder`（命令行工具 `hb-host`）把**“自动打磨”**和**“盲测出分”**拆成严格隔离的两个阶段，让工具在断网沙盒里替你试错演进外挂，再用独立考官给你一份可追溯、可复现的真实提分账本。

## 全流程交互总览

<WorkflowHeroDiagram initialStage="all" />

## 一行命令安装

基于 Python 3.12+ 标准库零依赖构建，安装后即可获得 `hb-host` 命令（详见[安装与单机初始化](/guide/installation)）：

<TerminalBlock
  title="一键安装 hb-host"
  badge="Python 3.12+ 零依赖"
  command="curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/feat/hb-product/install.sh | sh"
  output="安装完成！hb-host 已安装到：~/.local/bin/hb-host\n虚拟环境位置：~/.local/share/harness-builder/venv\n现在可以直接运行：hb-host --help"
/>

## 10 分钟跑通示例项目

<TerminalBlock
  title="hb-host quickstart"
  badge="CLI 示例"
  command="hb-host new demo --example tiny"
  output="project: /path/to/demo\nsite:    ~/.config/harness-builder/site.toml (found; the project uses it)\nnext:    cd demo; fill in project.toml, then run hb-host doctor and hb-host setup"
/>

## 实战教程

<ModuleCards group="tutorials" />

## 核心模块

<ModuleCards group="modules" />
