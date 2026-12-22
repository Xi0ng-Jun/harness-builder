# 教程 1：跑通示例项目

[安装 `hb-host`](/guide/installation) 后，在空目录里使用 `tickets-native`。它用内置 Agent 对工单分类，`weights.score.json` 直接由 Go 评分。建项目和验题不调用模型。

## 创建和接入

将 `YOUR_MODEL` 替换为模型服务支持的名称。只演练验题时可以填 `offline`。

```sh
hb-host new demo --example tickets-native
cd demo
hb-host prepare --local --apply --model YOUR_MODEL
hb-host connect --agent portable --apply
```

核对模型和错例文件 `wrong.json`，接受默认值可按回车。示例的正确、错误、缺交预期分数依次是 `1 0 0`。确认练习题 `D01`、`D02` 和预留题 `H01`、`H02` 后输入 `yes` 创建 `project.toml`。自己的项目必须按实际规则填写分数。

## 核对评分

```sh
HB_TRUSTED_NATIVE=1 hb-host plan --test
```

四道题都应完成验证。没有配置模型服务时会提示地址或密钥缺失，但不影响本示例验题。只想检查安装，到这里即可结束。

## 运行优化

配置好[模型服务](/guide/installation)后预览计划：

```sh
hb-host --json optimize --time-limit 30m
```

核对 `launch_ready`、模型、分组和预算。下面的命令会调用模型，可能产生费用。确认后将 `PLAN_ID` 替换为预览返回的 `plan_id`：

```sh
HB_TRUSTED_NATIVE=1 hb-host optimize --time-limit 30m --accept-plan PLAN_ID --foreground
```

省略 `--foreground` 可在后台运行。用 `hb-host status` 查看进度，`hb-host stop` 请求停止。中断后用 `hb-host --json optimize --resume 000001` 预览恢复计划，换成实际实验编号。恢复不刷新预算和截止时间。

## 查看交付

```sh
hb-host results
hb-host verify
hb-host report
hb-host view --out review.html
```

交付成功后，可用 `hb-host export ./out` 导出到新目录。示例在同一个账号里运行，不能用来证明盲考效果。更多输入格式见[接入已有程序](/tutorials/connect)。
