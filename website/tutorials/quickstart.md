# 用四张工单检查评分

先按[安装说明](../guide/installation.md)构建 `hb-host`，在同一个终端里进入空目录。这个示例可以离线完成。

## 1. 看一道练习题

```sh
hb-host new demo --example tickets-native
cd demo
cat tickets/dev/D01.txt
cat answers/dev/D01.json
cat weights.score.json
```

客户提到快递，但真正的问题是重复扣款。标准答案是 `{"queue":"PAY","priority":"P1"}`。队列占 7 份，优先级占 3 份。只答对队列得 0.7 分；漏掉优先级字段属于格式错误，整题得 0 分。

## 2. 确认可以修改什么

```sh
hb-host prepare --local --apply --model offline
hb-host connect --agent portable --apply
```

| 终端提示 | 本例怎么填 |
| --- | --- |
| `Model for both roles` | 回车使用占位名 `offline` |
| `Wrong submission` | 回车选择 `wrong.json` |
| `Expected scores` | 输入 `1 0 0`，分别是正确、错误、缺交的预期分数 |
| `Create project.toml only?` | 确认练习 `D01 D02`、预留 `H01 H02`，只改 `prompt.txt`，输入 `yes` |

`portable` 是内置做题 Agent。打开 `project.toml` 就能看到刚选好的模型、题目和评分规则。

## 3. 检查实际分数

`HB_TRUSTED_NATIVE=1` 允许这次检查以当前账号运行本机程序。

```sh
HB_TRUSTED_NATIVE=1 hb-host plan --test
```

看到 `Validating 4/4 H02` 和 `Ready: true` 就跑通了。想看每张工单的分数，运行 `hb-host --json plan`，在 `validation.tasks` 里找 `D01`。

## 4. 要让 Agent 真正试着改吗？

在 `demo` 旁边新建另一个示例，把 `offline` 换成真实模型名，按[模型配置](../guide/installation.md)设置服务，再[预览预算并运行](../modules/optimization.md)。试试看，改过的提示词能把重复扣款的工单分对吗？
