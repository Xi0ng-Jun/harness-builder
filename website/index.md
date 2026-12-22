---
layout: home
hero:
  name: Harness Builder
  text: 让一个 Agent 帮另一个<br>学会你的业务
  tagline: 你给出案例和评分规则。开发 Agent 研究做题过程，试着改进提示词、工具和程序。你可以对照原版，决定是否采用新版本。
  actions:
    - theme: brand
      text: 试跑工单示例
      link: /tutorials/quickstart
    - theme: alt
      text: 接入自己的项目
      link: /tutorials/connect
---

## 从一张工单说起

客户说「快递收到了，但同一个订单扣了两笔钱」。该交给物流还是支付团队？有多紧急？在示例里，你给出标准答案，队列判对得 0.7 分，优先级判对得 0.3 分。

做题 Agent 负责分派，开发 Agent 负责研究为什么分错、修改允许改动的文件，再看其他工单是否也能分对。你收到的是下次还能用的版本，以及判断要不要用它的实验记录。

<ModuleCards />

## 想了解背后的设计？

读[一次实验怎样进行](guide/overview.md)，或直接看[我们想验证的两个问题](https://github.com/Xi0ng-Jun/harness-builder/blob/main/core.md)。要改 Go 代码，从[开发指南](https://github.com/Xi0ng-Jun/harness-builder/blob/main/CONTRIBUTING.md)开始。
