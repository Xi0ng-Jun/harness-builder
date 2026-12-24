# 运行一次优化

前提是已[接入项目](../tutorials/connect.md)、通过验题，并配置了真实模型。以下命令在包含 `project.toml` 的目录执行。`offline` 只是示例占位名。

## 只看计划，不调用模型

```sh
hb-host --json optimize --time-limit 30m --development-time 10m
```

检查 `launch_ready`、`issues`、`plan_id` 和 `budget`。没有准备好时先解决[提示的问题](../reference/troubleshooting.md)。确认练习题、可编辑文件和发给模型的数据范围。

整轮实验最多 30 分钟，其中开发阶段最多 10 分钟。`budget.developer.requests` 是开发请求上限。估算费用时，另计接入检查、显式预跑和交付检查的模型用量。

默认 `budget.baseline.runs` 为 0。接入检查仍会调用做题模型，但不计入练习比较。开发 Agent 可以用 `hb run D01 --version v0` 试跑原版，和其他试跑一样占用开发预算。

## 批准后才执行

**下一条命令会运行本机代码并请求模型，可能产生费用。** 把 `PLAN_ID` 替换成本次预览的 `plan_id`，保留相同的预算选项。改变范围需要重新预览。

```sh
HB_TRUSTED_NATIVE=1 hb-host optimize --time-limit 30m --development-time 10m \
  --accept-plan PLAN_ID --foreground
```

省略 `--foreground` 时默认在后台运行。需要完整练习基线时，在预览和批准时都加 `--until baseline`，不能沿用默认计划的批准编号。完成后用下方的 `--resume` 重新预览并批准开发，暂停期间时钟仍在走。若预跑中断，恢复时保留 `--until baseline` 才会补齐缺题，否则直接进入开发。

## 查看、停止和恢复

```sh
hb-host results --list
hb-host status 000001
```

编号换成自己的实验。`hb-host stop 000001` 请求停止派发新任务，已开始的任务可能继续结算。用 `status` 确认进程是否结束。

中断或分阶段完成时，用 `hb-host --json optimize --resume 000001` 预览剩余计划。确认后在相同命令上加 `--accept-plan PLAN_ID` 并在命令前设置 `HB_TRUSTED_NATIVE=1`。恢复不刷新原截止时间和预算。另开实验会产生新的用量。

运行结束后[查看结果与导出](results.md)。
