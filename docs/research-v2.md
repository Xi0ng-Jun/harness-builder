# research-v2

开发 Agent 的工作是把领域知识变成做题 Agent 在新题上也能用的能力。评分标准由用户固定。HB 不指定先改提示词还是先改工具，也不强制拆分子任务、切换会话或修改源码。

## 两套版本

| 目录（开发沙盒中） | 用途 | 选择方式 |
|---|---|---|
| `$HB_WORKSPACE/harness` | 做题 Agent 的交付内容，原版 `v0` | `hb save` 保存；`hb fallback --version vN` 选超时保底；`hb deliver --version vN` 后退出即交付 |
| `$HB_WORKSPACE/researcher` | 开发 Agent 自身，原版 `r0` | `hb researcher save` 保存；`hb researcher use rN` 后退出，不提名交付，下一会话切换到 `rN` |

`r0` 表示使用原始开发产品，不是做题基线。`researcher/` 可以有 `GUIDE.md`、工具、自定义可执行入口 `start`，在 DSH 上还可以有 `product/` 源码和 `plugins/cordis.patch.json`。`hb-base` 调用原适配器。修改不会热替换当前进程。改版启动失败或未发起模型请求且未选择其他版本时，主控可回到 `r0`；切换、回退都不重置开发预算。研究草稿不会自动进入交付物。

`hb worker --brief FILE --researcher draft` 可以先试草稿。每次调用等一个独立进程返回，开发 Agent 可以自己编程控制并行度、分工和合并。每个子任务有自己的工作目录、HOME、说明、输出和回执，但共享开发沙盒、模型出口、时间和工作区，**不是相互隔离的权限边界**。可以只用一个会话。

初始说明见 [brief.md](../src/harness_builder/methods/research-v2/brief.md)，另有可选的[工程判断示例](../src/harness_builder/methods/research-v2/engineering.md)和[研究工具手册](../src/harness_builder/methods/research-v2/researcher.md)。启动时冻结方法，后续会话接收账本摘要和当前研究版本的指南。`research/progress.md` 是开发 Agent 自己维护的交接记录，不代表已验证事实。

普通 Harbor 项目在 `project.toml` 的 `[developer]` 选择 `method = "research-v2"`。保留 `hours`；省略 `requests` 表示不限制开发总请求数。单次做题 limits 另设，`[limits]` 的 `run_budget = {}` 表示不设用量上限。选择方法本身不会改变题目、考试对象或交付检查方式。

## 原 ALW 实验专用入口

在独立 Git 检出里运行。仅适用于保有原始 ALW checkout、DSH 镜像、Harbor、原实验和模型服务环境变量 `ANTHROPIC_BASE_URL`、`ANTHROPIC_AUTH_TOKEN` 的 Linux 服务器。使用 `HB_LAB/.venv/bin/python`，不改全局安装和站点配置。

```bash
export HB_LAB="$HOME/hb-trial-e25f997.Lub55f"
v2=(bash "$PWD/tools/alw_v2.sh")
"${v2[@]}" start
```

默认从 `/localdata/$(id -un)/hb-alw-dsh-formal-01` 校验并导入 12 题的原始 DSH v0 有效记录。路径不同时设置 `HB_V2_BASELINE`。默认新目录为 `/localdata/$(id -un)/hb-alw-research-<10位提交号>`，可用 `HB_V2_RUN` 指定另一个空缺路径。准备程序校验历史账本、评分回执、任务划分、模型和镜像，不继承以前的开发工作区。已有目录不会覆盖。

请用有 Docker 权限的普通用户启动。旧做题镜像里的 DSH 文件可能只有镜像内的 root 能读。`start` 从本地固定镜像离线派生一个 `hb-alw-dev` 开发镜像，只补齐 `/opt/hb-dsh` 必需的读取和执行权限，不改原镜像、标签或宿主文件。预检和正式开发使用同一新镜像 ID 和当前 UID:GID；做题仍用原镜像。实验和续跑期间保留开发镜像。

看到 `Developer: DSH 0.2.2-rc.3 headless OK` 表示版本和 headless 入口已通过离线检查，尚未调用模型或开始计时。若此阶段报 `Cannot prepare ALW` 且目标目录尚未创建，修正后再次 `start`；已有实验目录时先查 `status`。

启动时确认一次 `go --exam --detach` 的计划。先复核固定判分样例，再在后台做接入检查（含一次实际练习题运行），不重跑整组基线。确认后无需再次批准开考。

- 开发和做题均为 DSH、原 DeepSeek V4.1 Flash 部署、`max`。开发共 20 小时，可提前结束。HB 不设请求数或 token 用量上限，模型服务自身限制仍生效。单题运行上限 11700 秒，最多 4 个并行做题运行。接入、交付、考试不计入 20 小时。
- 交付只核对所选版本哈希、可执行的 `start` 和非空的 `MANIFEST.md`，不试跑、不设分数线。开发超时优先使用已提交的正式提名，否则使用开发 Agent 明确选择的保底版。没有可用选择就停止，不猜测最新版。手动停止不视为超时交付。
- 只把冻结的做题版本用于剩余 28 题（原考试 14 题和预留 14 题），每题一次。按原规则，仅无效运行可重试一次。考试开始后不能再开发。

```bash
"${v2[@]}" status    # 当前会话、剩余时间、研究版本、保底版、考试进度
"${v2[@]}" log       # 主流程最近日志
"${v2[@]}" results   # 成绩与交付路径
"${v2[@]}" verify    # 账本、版本和导入记录
```

中断后在同一检出和相同路径使用 `resume`，不要再次 `start`。主会话记录在 `state/sessions/`，研究快照在 `state/researcher/versions/`，子任务的 `request.json`、`receipt.json` 和可选 `result.md` 在 `state/workspace/research/workers/`。检查 `state/ledger/ledger.jsonl` 的 `researcher_selected` 和 `dev_session_started` 可以区分“选过”和“实际启动过”。仅有草稿或快照不代表被采用。交付目录在 `output/`，最终逐题报告在 `state/report/report.md`。
