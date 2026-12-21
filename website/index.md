---
layout: home
hero:
  name: harness-builder
  text: 让通用 Agent<br>更擅长你的领域
  tagline: 你确定评分标准，开发 Agent 研究做题 Agent 遇到的问题，尝试让它下次做得更好。没有自己的 Agent，也可以从内置产品开始。
  actions:
    - theme: brand
      text: 接入我的程序
      link: /tutorials/connect
    - theme: alt
      text: 我们为什么做这个项目
      link: /guide/core
features:
  - title: 让 Agent 自己找办法
    details: 开发 Agent 可以研究练习记录、查阅领域资料、编写工具，再试试做题 Agent 能否用上这些改进。
  - title: 用没见过的题验证
    details: 开发 Agent 看不到考试题。你可以授权考试，把交付版和原版放在同样的条件下比较，看新题上是否也有进步。
  - title: 结果能带走
    details: 导出的是一个普通文件夹。保留原件，按交付说明切换、试用或回退。
---

## 外挂是什么

同一个模型，配上不同的提示词、工具、配置和脚本，做同一件事的成功率可以差很多。这些“模型以外、决定 agent 怎么做事”的文件，这里统称**外挂**（harness）。

手工调外挂有两个麻烦：一轮“看日志、改、重跑”很费时间；改着改着容易只对手头几个例子有效，换一批任务又不行。`harness-builder`（命令是 `hb-host`）把修改交给 agent 去做，把验证放在它看不到的题目上。

## 一次运行的过程

<WorkflowHeroDiagram initialStage="all" />

## 交给自己的 Agent

> 请用 https://github.com/Xi0ng-Jun/harness-builder 优化当前目录的程序。先读 `skills/hb-operator/SKILL.md`，已安装可运行 `hb-host guide` 和 `hb-host --json start`。请处理环境配置和业务适配，保留现有评分、分组和原件，一次列出缺少的决定。联网安装、模型调用和考试分别等我批准。

## 自己安装

已有 Python 程序时，在 Linux（或 WSL2）上准备 Python 3.12+、Docker、Compose 和模型环境变量，见[安装和配置](/guide/installation)。以下命令允许联网下载，不调用模型。

```sh
git clone --depth 1 https://github.com/Xi0ng-Jun/harness-builder.git
./harness-builder/install.sh --program
export PATH="$HOME/.local/bin:$PATH"
```

有操作 Agent 时，让它先读 `hb-host guide`，按[你确认的固定评分规则](/tutorials/connect)接入。也可以用 `hb-host start --prepare-only` 让工具带你验题，或用 `hb-host connect` 手动接入。没有业务程序可选 `hb-host connect --agent claude-code`。正式优化单独授权。

## 从哪里开始

<ModuleCards group="tutorials" />

## 使用指南

<ModuleCards group="modules" />
