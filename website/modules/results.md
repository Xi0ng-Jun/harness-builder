# 模块 4：对比报告、网页快照与外挂导出复用

当 `hb-host go --exam` 跑完（或即使还在优化途中），你可以通过三个只读命令把所有过程数据变成可读的结论和可投产的成果：`report`、`view` 和 `export`。

## 解读中文盲测对比汇总表（`hb-host report`）

`hb-host report` 会汇总总账本与考试记录，在终端打印中文报告，并把完整版写入 `state/report/report.md` 与 `state/report/report.json`。报告中每个数字后面的 `[#序号]` 都可以直接在 `state/ledger/ledger.jsonl` 中找到原始条目：

<TerminalBlock
  title="hb-host report 典型输出结构"
  badge="盲测结果"
  command="hb-host report"
  output="# 报告\n\n生成时间（UTC）：2026-12-08T04:10:00+00:00。各项数字后的 `[#序号]` 表示它在总账本中的记录序号。\n\n## 对比汇总\n\n| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | exam-01 | exam-02 | 耗时 | 请求数 | Token |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n| delivered | v2 | 允许 | 0.9 | +0.5 | 1.0 | 0.8 | 42.5s | 12 | 28400 |\n| baseline | v0 | 允许 | 0.4 | — | 0.4 | 0.4 | 31.0s | 9 | 19200 |\n| delivered-without-model | v2 | 禁用 | 0 | -0.4 | 0 | 0 | 3.2s | 0 | 0 |\n\nhb-host: written to /path/to/proj/state/report/report.md and /path/to/proj/state/report/report.json"
/>

表内每一列与标记都有明确含义：

- **对象顺序**：默认优先展示 `delivered`（交付版）→ `baseline`（或初始 `harness`）→ `delivered-without-model`（若开启 `[exam] without_model = true`）→ 其余配置在 `exam.compare` 中的对比对象。
- **模型列（`允许` / `禁用`）**：若配置了 `without_model = true`，考官还会用同一份交付外挂在“禁用一切模型请求”的情况下再考一次，帮你一眼验证外挂提分是不是靠离线硬脚本拼凑出来的。
- **相对基线与星号 `*`**：显示相对基线汇总分（`mean` / `median` / `min` / `max` / `sum`）的增减值；如果某行或基线出现 `no_score`（按 `exam.failure_score` 计分）或 `without_valid_run`（无效运行重跑耗尽仍无效），差值后会标上 `*` 号并在下方附注提醒。

### 零成功响应与上游错误保护

如果做题期间上游 API 出现 429 限流、5xx 故障或网络抖动，导致整次运行 **`successful_responses == 0` 且 `upstream_errors > 0`**，`hb-host` **绝对不会把上游故障误判成 `0` 分（`no_score`）**：

- 系统自动把该次运行判为 `invalid`（原因记录为 `upstream errors and no successful model response`），并按 `[exam] invalid_reruns` 配额干净重跑；
- 若用尽重跑仍全遇到上游故障，该题在明细列标注 `without_valid_run` 且不拉低最终均分；
- `hb-host report` 还会汇总全流程 `upstream_errors` 次数并在 `request_params` 小节核对发往模型的固定参数是否原样到达上游。

## 交互式单文件网页快照（`hb-host view`）

如果觉得终端看文本不够直观，可以随时执行 `hb-host view`（默认输出当前目录 `./hb-view.html`，也可以 `--out /path/to/snapshot.html` 指定路径，输出路径不能放在 `state/` 内部）：

<TerminalBlock
  title="hb-host view"
  badge="单文件 HTML"
  command="hb-host view --out hb-view.html"
  output="/path/to/proj/hb-view.html"
/>

`hb-host view` **只读 `state/` 目录、不抢锁、也不写任何状态文件**，因此即使 `hb-host go --detach` 正在后台猛跑，你也可以随时刷新生成 `hb-view.html` 放到浏览器查看六大模块：

1. **现在**：实时占用锁状态（`busy.lock`）与阶段进展；
2. **版本**：外挂从 `v0` 到 `vN` 的演进时间线、每个版本的 `MANIFEST.md` 以及相邻版本间的逐文件 Diff；
3. **练习题**：开发教练发起的每次 `hb run` 实跑分数与 `hb score` 单独判卷分；
4. **考试**：隔离考题各轮明细分与统计汇总；
5. **花费**：开发与各池子的耗时、请求数、Token 消耗及被限额拦截次数；
6. **去哪里看**：直接给出对应日志目录与 Harbor 轨迹回放路径。

## 导出成品外挂与多轮接力优化（`hb-host export`）

当交付验收通过后，用 `hb-host export <导出目录>` 把成品外挂安全提取出来（目标目录必须是新目录或空目录、非符号链接且不与 `state/` 重叠）：

<TerminalBlock
  title="hb-host export"
  badge="导出投产"
  command="hb-host export ./prod-harness"
  output="exported v2 (hash c4d8e910a23b, 4 file(s))\nharness: /path/to/proj/prod-harness/harness\nreadme:  /path/to/proj/prod-harness/README.md\nnext:    set [solver] harness in the next project's project.toml, or see README.md"
/>

导出过程会自动执行三重一致性校验：
1. 校验 `state/ledger/ledger.jsonl` 整条哈希链无篡改；
2. 确认账本存在通过验收的 `delivery_checked (passed)` 记录，且对应版本仓库树哈希与之一致；
3. 将外挂复制到 `<导出目录>/harness/`（恢复用户可写与 `start` 可执行权限），再次复核树哈希完全相等，并生成详尽的中文使用说明书 `<导出目录>/README.md`（包含版本哈希、来源模型/产品以及脱离 `hb-host` 单跑所需的 `HB_TASK`、`HB_HARNESS`、`HB_OUT`、`HB_MODEL_URL`、`HB_MODEL_KEY`、`HB_MODEL` 环境变量说明）。

### 多轮接力优化

如果你想在第一轮成果基础上更换更强模型或补充新材料开启第二轮打磨，只需在新项目的 `project.toml` 中指定：

```toml
[solver]
product = "dsh"
model = "claude-sonnet-4-5"
harness = "../round1-export/harness"   # 以第 1 轮导出外挂作为本轮 v0 起点
```

然后像新项目一样运行 `hb-host setup`（如果手动微调过导出目录里的文件，必须重跑 `setup` 刷新树哈希）。注意**第二轮必须使用全新的 `state` 目录**，并且严禁把第一轮考题的内容或考试结果带入第二轮材料中。
