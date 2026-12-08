---
layout: home
hero:
  name: harness-builder
  text: 自动改进外挂<br>用没见过的题验证
  tagline: 你提供题目和要优化的程序。它在断网沙盒里反复修改外挂并试跑，最后在保留的考试题上与原版对比，给出报告和可以直接使用的外挂文件夹。
  actions:
    - theme: brand
      text: 教程 1：跑通示例项目
      link: /tutorials/quickstart
    - theme: alt
      text: 它是什么、怎么工作
      link: /guide/overview
features:
  - title: 自动改，不用人盯
    details: 一个开发 agent 在断网沙盒里读练习题的运行日志、修改外挂、再试跑，直到交付一个版本。一条命令后台跑完，中断后重跑同一条命令即可继续。
  - title: 用没见过的题验证
    details: 考试题从不进入开发沙盒。交付的版本和原版在同样的模型、设置和预算下各做一遍考试题，报告里并排列出分数和花费。
  - title: 结果能带走
    details: 导出的是一个普通文件夹，可以直接用在生产环境，也可以作为下一轮优化的起点。
---

## 外挂是什么

同一个模型，配上不同的提示词、工具、配置和脚本，做同一件事的成功率可以差很多。这些“模型以外、决定 agent 怎么做事”的文件，这里统称**外挂**（harness）。

手工调外挂有两个麻烦：一轮“看日志、改、重跑”很费时间；改着改着容易只对手头几个例子有效，换一批任务又不行。`harness-builder`（命令是 `hb-host`）把修改交给 agent 去做，把验证放在它看不到的题目上。

## 一次运行的过程

<WorkflowHeroDiagram initialStage="all" />

## 安装

需要 Python 3.12 以上。真正运行还需要 Linux（或 WSL2）、Docker 和 Harbor 0.24，见[安装和配置](/guide/installation)。

```sh
curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/feat/hb-product/install.sh | sh
```

## 从哪里开始

<ModuleCards group="tutorials" />

## 使用指南

<ModuleCards group="modules" />
