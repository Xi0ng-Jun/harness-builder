# CLI 与配置全集速查

本页汇总 `hb-host` 全部命令行参数、`site.toml` 机器级配置字典以及 `project.toml` 项目级配置字典。

## 全局选项与退出码

::: warning 全局选项必须放在子命令之前
`hb-host` 采用前置全局参数解析：`--site`、`--scenario`、`--state`、`--json` **必须写在子命令名称前面**（例如 `hb-host --site ./site.toml status`）。写在子命令后面会报错 `unrecognized arguments`。
:::

| 全局选项 | 说明 | 查找优先级 / 默认值 |
|---|---|---|
| `--site PATH` | 指定机器级 `site.toml` | `--site` > 环境变量 `HB_SITE` > `./site.toml` > `~/.config/harness-builder/site.toml` |
| `--scenario DIR` | 指定场景目录 | 默认当前项目 `./scenario` |
| `--state DIR` | 指定状态目录 | 默认读取 `project.toml` 的 `state` |
| `--json` | 以原始 JSON 格式输出 | 适合自动化脚本解析（无此参数时输出人类可读格式） |

**进程退出码约定**：`0` 表示完成；`1` 表示业务拒绝、校验不通过或运行失败；`2` 表示命令行用法错误。

## 全部 `hb-host` 子命令速查表

按日常使用阶段分组：

### 初始化、制题与自检

| 命令与参数 | 作用与关键说明 |
|---|---|
| `hb-host new NAME [--example tiny]` | 创建项目骨架；加 `--example tiny` 生成带 2 道内置示例题的入门项目。仅当机器找不到 `site.toml` 时才生成本地 `site.toml` 模板。 |
| `hb-host product install {claude-code,dsh,codex} DEST` | 单机一次预装内置产品离线运行包到空目录 `DEST`（支持透传代理 env，生成后自动断网自检 `--version`）。 |
| `hb-host doctor [--model [NAME]]` | 检查 Docker、`/var/run/docker.sock`、Harbor `0.24.x`、密钥环境变量、`project.toml` 与产品目录；加 `--model` 发送最小真请求测通上游。 |
| `hb-host tasks list` | 读取 `site.toml` 的 `task_bank`，列出站点共享考题组（如 `alw/reserve`）的题目数与被项目使用次数。 |
| `hb-host tasks new TASK_ID [--tasks DIR]` | 在 `[tasks] path`（或 `--tasks DIR`）下生成五文件制题骨架（`instruction.md` 留空防误用）。 |
| `hb-host tasks check [TASK]... [--run [--out DIR] [--reference DIR --score N] [--wrong DIR]]` | 不带 `--run` 做秒级离线静态查题；加 `--run`（须先 `setup`）跑无模型真容器 5 步检查（`reference` / `nop` / `replay` / `wrong` / `product`）。 |
| `hb-host setup` | 锁定练习/考题划分、合并 `defaults.toml`、生成隔离 `scenario/` 并输出时间与最坏考试耗时估算。 |

### 阶段运行与无人值守控制

以下命令在启动前都会自动执行场景校验，若改过 `project.toml`、`site.toml`、题目、`adapter` 或 `[solver] harness`，必须先重跑 `hb-host setup`：

| 命令与参数 | 作用与关键说明 |
|---|---|
| `hb-host check [--task TASK] [--seconds N] [--sandbox container\|none] [--fail-fast] [--enter-command ARG...]` | 在隔离条件与本地网关下做一次完整端到端联调检查（做题入口 + 判卷 + 开发沙盒探测）。 |
| `hb-host add-material PATH [--note TEXT]` | 将专家经验目录按树哈希去重只读导入 `state/materials/`（**仅限首次 `dev_session_started` 之前**）。 |
| `hb-host baseline [--task TASK]... [--repeats N]` | 在练习题上运行初始外挂 `v0` 建立基线跑分（写入 `state/dev/runs/`）。 |
| `hb-host develop [--sandbox container\|local] [--materials DIR]...` | 启动一次开发教练会话，让教练在断网沙盒里读练习日志迭代 `harness/`。 |
| `hb-host limits [KEY=JSON]...` | 查看或在线修改后续运行的配额（合法键：`run_seconds`、`score_seconds`、`enter_seconds`、`run_budget`、`dev_budget`、`dev_seconds`、`parallel_runs`）。 |
| `hb-host status` | 查看当前锁状态、后台 `go` 进程 PID、开发耗时/请求消耗、交付记录与考试统计。 |
| `hb-host stop` | 向运行中的后台 `go` 或会话发送 `SIGTERM` 优雅停机。 |
| `hb-host deliver [--task TASK]` | 对当前指定（或最近指定）的外挂版本执行干净交付试跑并冻结记录。 |
| `hb-host exam [--close]` | 在隔离考题上对交付版、基线及对比对象执行盲测；加 `--close` 显式关闭本状态目录的考试入口。 |
| `hb-host go [--until {baseline,develop,deliver} \| --exam] [--sandbox container\|local] [--materials DIR]... [--detach]` | 自动串联 `check → baseline → develop ↔ deliver`（加 `--exam` 后自动 `exam → report`）；支持账本断点续跑与 `--detach` 写 `state/go.log` 后台运行。 |

### 成果查看、审计与导出（只读，不要求 `scenario/`）

| 命令与参数 | 作用与关键说明 |
|---|---|
| `hb-host report` | 生成中文对比汇总报告到终端，并写出 `state/report/report.md` 与 `state/report/report.json`。 |
| `hb-host view [--out FILE]` | 不加锁生成只读交互式单文件网页快照（默认 `hb-view.html`，须在 `state/` 之外）。 |
| `hb-host export DIR` | 校验账本链与交付版本树哈希后，导出可读写成品外挂 `<DIR>/harness/` 及 `<DIR>/README.md`。 |
| `hb-host verify` | 校验 `ledger.jsonl` 哈希链、`state/materials/` 与 `state/harness/versions/` 树哈希完整性。 |

<TerminalBlock
  title="全局选项写法示例"
  badge="CLI 规范"
  command="hb-host --site ~/.config/harness-builder/site.toml --state ./state --json status"
  output='{"in_use": null, "development": {...}}'
/>

## `site.toml` 字段全字典（机器级共享配置）

| 位置与字段 | 必填 | 类型与说明 |
|---|---|---|
| 顶层 `harbor` | 必填 | 字符串，Harbor CLI 命令名或可执行路径（如 `"harbor"`）。 |
| 顶层 `reserve_seconds` | 必填 | 正数，每轮做题预留给容器收尾/保存的缓冲秒数（如 `20`）。 |
| 顶层 `stop_grace_seconds` | 必填 | 正数，超时强停前的优雅等待秒数（如 `5`）。 |
| 顶层 `task_bank` | 可选 | 字符串，站点共享盲测题库目录路径（`hb-host tasks list` 读取此路径）。 |
| 顶层 `gateway_wait_share_max` | 可选 | `0~1` 浮点数，网关等待占比上限保护阈值。 |
| `[models] upstream_url` | 必填 | 上游大模型服务地址，支持 `${VAR}` / `${VAR:-default}` 展开。 |
| `[models] upstream_key_env` | 必填 | 存放 API Key 的**环境变量名**（如 `"HB_UPSTREAM_KEY"`），禁止写明文密钥。 |
| `[models] auth` | 可选 | `"x-api-key"` 或 `"bearer"`（简写鉴权方案）；也可用成对底层键 `upstream_auth_header` / `upstream_auth_prefix`。 |
| `[models] developer_*` | 可选 | 开发侧独立上游：`developer_upstream_url`、`developer_upstream_key_env`、`developer_auth`（或成对 `developer_upstream_auth_header` / `developer_upstream_auth_prefix`，不可与 `developer_auth` 混用）。未填时自动回退到做题侧配置。 |
| `[models] listen_host` / `listen_port` / `url_host` | 可选 | 自定义宿主机本地计量网关监听地址、端口及容器访问网关的主机名。 |
| `[developer] image` | 必填 | 开发沙盒容器镜像名（默认推荐 `"python:3.12-bookworm"`）。 |
| `[developer] args` / `python` / `memory` / `cpus` / `pids_limit` | 可选 | 传给开发产品的参数列表（默认 `[]`）、沙盒内 Python 路径及 Docker 资源上限。 |
| `[products.<name>] path` | 必填 | 该产品的只读运行包目录路径。 |
| `[products.<name>] adapter` | 条件必填 | 自研产品必填 `adapter` 目录路径；内置产品填写则会覆盖内置启动器与初始外挂。 |

## `project.toml` 字段全字典（项目级配置）

| 位置与字段 | 必填 | 类型与说明 |
|---|---|---|
| 顶层 `name` | 必填 | 项目标识符（仅允许 `[A-Za-z0-9][A-Za-z0-9._-]*`）。 |
| 顶层 `state` | 必填 | 状态目录路径（不可含 `:` / `$`，也不能放在 `scenario/` 内）。 |
| `[tasks]`（模式 1：本地自定） | 三选一 | `path`、`practice`（题号列表）、`exam`（题号列表）；可选 `groups`、`artifacts`、`build_args`、`reward_key`、`public_verifier_files`。 |
| `[tasks]`（模式 2：命名题集） | 三选一 | `taskset`（`"alw"` \| `"analog-design-bench"`）、`path`、`practice`（`"practice"` \| 题号列表）、`exam`（`"exam"` \| 题号列表）。 |
| `[tasks]`（模式 3：共享考题） | 三选一 | `path`、`practice`（题号列表）、`exam_group`（如 `"alw/reserve"`）；可选 `groups`（仅限给 `practice` 题写分组）。 |
| `[materials] paths` | 必填 | 只读专家经验目录路径列表（可为空数组 `[]`）。 |
| `[solver] product` / `model` / `hours_per_task` / `settings` | 必填 | 做题产品名、模型名、单题最大小时数（正数）、产品固定参数字典（如 `{ reasoning_effort = "high" }`）。 |
| `[solver] harness` | 可选 | 接力优化的初始外挂目录路径（由 `hb-host export` 导出的 `harness/` 目录）。 |
| `[developer] product` / `model` / `hours` / `requests` | 必填 | 开发教练产品名、模型名、开发总小时数（正数）、开发池总请求上限（正整数）。 |
| `[limits] score_seconds` / `enter_seconds` / `parallel_runs` / `run_budget` | 必填 | 判卷超时秒数、进入检查超时秒数、最大并发容器数、单次做题预算字典（支持 `requests`、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`、`total_tokens`）。 |
| `[exam] repeats` / `aggregate` / `failure_score` / `invalid_reruns` / `uses` / `without_model` | 必填 | 考试重复次数（正整数）、聚合方式（`mean`\|`median`\|`min`\|`max`\|`sum`）、无分占位值、`invalid` 最大重跑次数（`>= 0`）、允许开考次数（默认 `1`）、是否加跑禁用模型对照（布尔值）。 |
