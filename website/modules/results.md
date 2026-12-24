# 看结果、导出和回退

在项目目录执行，编号替换成你要看的那一轮。省略编号通常会选择最新实验，多轮并行时请明确指定。

```sh
hb-host results --list
hb-host results 000001
hb-host --json results 000001
```

## 这次值得换版本吗？

假设原版把重复扣款派给了物流团队，但优先级选对了，得 0.3 分。新版改派给支付团队，优先级也对，得 1 分。多出来的 0.7 分正是你想解决的问题。

再看看其他工单。原来分对的那些还对吗？每张工单用了多少次模型请求？

- `baseline` 只统计显式预跑或导入的原版记录。开发时按需试跑的 `v0` 计入 `development_runs`，同样可以参与比较。
- `practice.common` 是同条件下原版和候选版可配对的题数。没有可配对的题时，`common` 为 0，`delta` 为 `null`，不能据此判断是否提分。
- `outcome` 为 `passed` 时，`output` 指向交付目录。
- 想看看换一批工单表现如何，可以让两版参加同一场[盲考](../reference/architecture.md)。

## 核对记录，保存交付

```sh
hb-host verify --experiment 000001
hb-host report --experiment 000001
hb-host view --experiment 000001 --out review.html
hb-host export ./out --experiment 000001
```

`verify` 核对记录和文件，`report` 生成报告。打开 `review.html` 查看案例和版本差异。`export` 把交付文件写到新目录或空目录。

## 先试用，再切换

阅读导出目录的 `README.md`。工单项目可把原调用中的提示词路径换成 `out/harness/prompt.txt`，多文件项目则指向整个 `out/harness/`。先用公开案例试跑，不覆盖原文件。发现回归时把路径改回原值。
