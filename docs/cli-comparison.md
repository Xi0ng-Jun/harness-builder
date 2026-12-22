# CLI 与行为对照表（原版 `8b9c05f` vs 原生静态 Go）

对照基准：原版只读仓库 `/home/wabiwabi/silicon-notebook/harness-builder`（提交 `8b9c05f`，`src/harness_builder/cli.py`）与原生 Go 分支 `codex/portable-native`（单个静态 `hb-host`，`linux/amd64`，`CGO_ENABLED=0`，`GOAMD64=v1`）。

> 本分支已彻底移除 Docker/容器运行模式与 `hb_compat` Python 桥接分支。核心命令、内置开发 Agent、内置做题 Agent、加权评分器和原生示例不依赖 Python、Node.js、Go 或 root。

## 1. 宿主 CLI 命令对照表

| 命令 / 子命令 | 主要参数（默认值） | 退出码 | 结构化字段（`--json`） | 主要写入位置 | Go 实现 | 测试证据 |
| --- | --- | --- | --- | --- | --- | --- |
| `system` | 无 | `0` | `os`, `arch`, `version`, `glibc_target`, `standalone`, `isolation` | 无（只读） | `main.go` | `verify_static.py`, `target_acceptance.sh` |
| `--version` | 无 | `0` | 纯文本版本（`--json` 支持） | 无（只读） | `main.go` | `bench_compare.py` |
| `help` / `--help` | 无 | `0` | 帮助文本 | 无（只读） | `main.go` | `verify_static.py` |
| `guide` | 无 | `0` | 内嵌操作指南 | 无（只读） | `guide.go` | `verify_static.py`, `bench_compare.py` |
| `new NAME` | `--example tiny\|tickets\|tickets-native`（默认 `tickets`） | `0/1/2` | `stage`, `ready`, `path`, `example` | `./NAME/` | `main.go`, `tasks.go` | `TestExample`, `verify_static.py`, `target_acceptance.sh` |
| `prepare` | `--local`, `--apply`, `--install`, `--product NAME`, `--runtime-dir DIR`, `--from-dir DIR`, `--model MODEL`（拒绝 `--pull-image`） | `0/1/2` | `site`, `products`, `models`, `issues` | `~/.config/harness-builder/site.toml` 或 `./site.toml` | `main.go`, `internal/site` | `verify_native.py`, `product_test.go`, `target_acceptance.sh` |
| `product install NAME` | `claude-code\|codex\|dsh`, `--dest DIR`, `--from-dir DIR`（或 `HB_PRODUCT_SOURCE_DIR`） | `0/1/2` | `product`, `dest`, `version` | `DEST` | `product.go`, `internal/productinstall` | `product_test.go`, `internal/productinstall/install_test.go` |
| `doctor` | `[--model MODEL]`（仅显式 `--model` 时发探测请求） | `0/1/2` | `checks`, `ok`, `issues` | 无（只读） | `doctor.go` | `doctor_test.go`, `verify_static.py` |
| `start` | `[--discover]`, `[--inspect-script FILE]`, `[--inspect-table FILE]`, `[--prepare-only]`, `[--interactive]`, `[--brief FILE]`, `[REQUEST]` | `0/1/2` | `candidates`, `site`, `ready`, `issues` | 确认写入后创建 `project.toml` | `start.go`, `guided.go`, `intake_interactive.go`, `internal/intake` | `TestInspectBoundaries`, `TestDecodeProposal`, `verify_static.py` |
| `init` | `[--rule FILE]`, `[--taskset NAME]`, `[--tasks DIR]`, `[--practice A]`, `[--exam B]`, `[--agent PRODUCT]`, `[--model NAME]` | `0/1/2` | `stage`, `draft`, `diff`, `issues` | 不存在时创建 `project.toml` | `init.go`, `internal/project` | `verify_static.py`, `tasks_test.go` |
| `tasks list` | 无 | `0/1/2` | 站点题库共享分组与使用计数 | 无（只读） | `tasks.go`, `internal/taskbank` | `tasks_test.go` |
| `tasks new TASK_ID` | `[--tasks DIR]` | `0/1/2` | `task`, `path` | `DIR/TASK_ID/{instruction.md,input/,private/}`（`0600`） | `tasks.go`, `internal/project` | `tasks_test.go`, `verify_static.py` |
| `tasks check [TASK...]` | `[--run]`, `[--out DIR]`, `[--reference DIR]`, `[--score N]`, `[--wrong DIR]`（拒绝容器任务） | `0/1/2` | `tasks`, `problems`, `results`, `out_dir` | 仅 `--run` 写入 `task-check/<UTC>/` 或 `--out` | `tasks.go`, `tasks_check.go`, `internal/taskcheck` | `taskcheck_test.go`（10 项全过） |
| `setup` | `[--materials PATH]`（拒绝容器 `Dockerfile`/`docker-compose.yaml`） | `0/1/2` | `scenario`, `generated_by`, `tasks` | `scenario/`（带 `generated_by = "hb-host setup"`） | `tasks.go`, `internal/taskcheck/setup.go`, `internal/plan/setup_export.go` | `taskcheck_test.go`（4 项全过） |
| `connect` | `[--agent portable\|PRODUCT]`, `[--handoff DIR]`, `[--inputs DIR]`, `[--labels DIR]`, `[--table FILE]`, `[--reserved-table FILE]`, `[--per-case]`, `[--id-field/--input-field/--label-field/--split-field]`, `[--practice-value/--exam-value]`, `[--check]`, `[--apply]`, `[--time-limit DUR]` | `0/1/2` | `draft`, `checks`, `issues`, `ready`, `launch_ready` | `--apply` 写入 `project.toml`；`--handoff` 导出受限草稿 | `connect.go`, `connect_text.go`, `internal/project` | `connect_text_test.go`, `internal/project/table_test.go`, `verify_static.py`, `verify_parity.py` |
| `plan` | `[--test \| --test-one TASK]`, `[--until STAGE]`, `[--time-limit DUR]`, `[--development-time DUR]` | `0/1/2/124` | `plan_id`, `ready`, `launch_ready`, `budget`, `evaluation`, `issues`, `next_command` | 仅 `--test`/`--test-one` 写入验题会话记录 | `standalone.go`, `internal/plan`, `internal/qualification` | `standalone_test.go`, `staged_test.go`, `verify_static.py`, `verify_parity.py` |
| `try TASK` | `[--accept-plan ID]` | `0/1/2/124` | `plan_id`, `task`, `score`, `usage`, `exposures` | 披露前原子写入 `.hb/exposures.jsonl` | `trial.go`, `internal/experiment/trial.go` | `trial_deadline_test.go`, `timed_trial_loop.py`（20/20）, `verify_static.py` |
| `optimize` | `[--test]`, `[--time-limit DUR]`, `[--development-time DUR]`, `[--until baseline\|develop\|deliver]`, `[--accept-plan ID]`, `[--foreground]`, `[--resume NUMBER]`, `[--exam]` | `0/1/2/124/130` | `experiment`, `stage`, `status`, `outcome`, `budget`, `scores`, `delivery` | `.hb/experiments/NNNNNN/state/` | `standalone.go`, `launch.go`, `internal/experiment` | `standalone_test.go`, `staged_test.go`, `verify_static.py`, `verify_parity.py` |
| `go` | `[--until baseline\|develop\|deliver]`, `[--detach]`, `[--accept-plan ID]`, `[--resume NUMBER]`, `[--exam]`（拒绝 `--sandbox`/`--materials`） | `0/1/2/124/130` | 同 `optimize`（默认前台，`--detach` 转后台） | 同 `optimize` | `standalone.go` (`goArgs`) | `staged_test.go`, `verify_static.py` |
| `status [NUMBER]` | 可选实验编号（默认最新） | `0/1/2` | `experiment`, `stage`, `status`, `running`, `delivery`, `budget`, `nominated` | 无（只读） | `history.go`, `standalone.go` | `verify_static.py`, `legacy_delivery_test.go` |
| `results [NUMBER]` | `[--list]` | `0/1/2` | 实验列表或成绩/费用/交付详情 | 无（只读） | `history.go`, `standalone.go` | `history_test.go`, `bench_history.py`, `verify_parity.py` |
| `events ID` | `[--from N]`, `[--limit 1..1000]` | `0/1/2` | `events`, `next_seq`, `has_more`, `ready` | 无（只读，全链校验） | `main.go`, `history.go` | `history_test.go`, `verify_native.py` |
| `stop [NUMBER]` | 可选实验编号 | `0/1/2` | `stopped`, `experiment` | 经抽象 Unix 套接字持久化停止请求 | `standalone.go`, `internal/experiment/process.go` | `standalone_test.go`, `verify_static.py` |
| `report` | `[--experiment NUMBER]` | `0/1/2` | `report_json`, `report_md`, `summary` | 实验 `state/report.{json,md}`（或只读输出） | `standalone.go`, `internal/experiment/report.go` | `verify_static.py`, `verify_parity.py` |
| `verify` | `[--experiment NUMBER]` | `0/1/2` | `ok`, `checked`, `issues` | 无（只读） | `standalone.go`, `internal/experiment/verify.go` | `verify_static.py`, `verify_parity.py` |
| `export DIR` | `[--experiment NUMBER]`（拒绝非空/重叠目录） | `0/1/2` | `dir`, `version`, `hash` | `DIR/`（仅空/新目录） | `standalone.go`, `internal/experiment/results.go` | `legacy_delivery_test.go`, `verify_static.py`, `verify_parity.py` |
| `view` | `[--experiment NUMBER]`, `[--out FILE]` | `0/1/2` | `out`, `bytes` | `FILE`（只读离线 HTML） | `view.go` | `view_test.go`, `verify_static.py` |
| `archive-baseline NUMBER` | 必填实验编号 | `0/1/2` | `baseline_sha256`, `dir` | `private/baseline/` | `standalone.go`, `internal/experiment/import.go` | `internal/experiment/import_test.go`, `verify_static.py --baseline-only` |
| `experience [eN]` | `[--experiment NUMBER]` | `0/1/2` | 经验版本列表或指定版本元数据/内容校验 | 无（只读） | `experience.go` | `verify_static.py` |
| `study plan\|run\|status\|seal\|results\|exam` | `[--state DIR]`, `--pairs N`, `--experience DIR`, `--researcher DIR`, `--compare-tool TOOL`, `--accept-plan ID` | `0/1/2` | 配对轮次、封存清单、统计差值、交付/考试汇总 | `.hb/studies/default/` 或 `--state` | `study.go`, `internal/experiment/study*.go` | `study_test.go`, `tool_ablation_test.go`, `verify_static.py --study-only` |
| `exam` | `[--close]`, `[--server SPEC]`, `[--grant ID]`, `[--token-env VAR]` | `0/1/2` | 考试编号、状态、分数、对比差值 | 实验 `state/exam/` 与账本 | `exam.go`, `internal/experiment/exam_*.go` | `exam_e2e_test.go`, `exam_recovery_test.go`, `exam_refusal_test.go` |
| `exam-server` | `init \| pack \| grant \| approve \| serve \| status \| export` | `0/1/2` | 题包摘要、授权令牌、审批、服务端汇总 | 独立判卷存储（`0700`） | `exam.go`, `internal/examserver`, `internal/examproto` | `exam_e2e_test.go`, `exam_leak_test.go`, `exam_os_isolation_test.go`, `internal/examserver/validate_test.go` |

### 1.1 显式 `--scenario/--state` 入口（统一复用到核心引擎）

| 命令 | 主要参数 | 退出码 | 说明 | Go 实现 | 测试证据 |
| --- | --- | --- | --- | --- | --- |
| `--scenario DIR --state DIR plan` | `[--test]`, `[--until STAGE]`, `[--task ID...]`, `[--repeats N]`, `[--materials DIR...]` | `0/1/2` | 只读预览（不创建 `state`）；`--test` 离线校验 `evaluation.toml` 与 `private/` 样例 | `legacy.go`, `legacy_cli.go`, `internal/plan/scenario*.go` | `legacy_test.go`, `legacy_delivery_test.go`, `legacy_budget_test.go`, `verify_static.py` |
| `--scenario DIR --state DIR check` | `[--task ID]`, `[--seconds N]`, `[--fail-fast]`（拒绝 `--sandbox container`） | `0/1/2` | 仅接受公开练习；缩短时限不放宽原上限 | `legacy_check.go`, `internal/experiment/scenario_stages.go` | `verify_static.py`, `target_acceptance.sh` |
| `--scenario DIR --state DIR limits` | `[KEY=JSON...]` | `0/1/2` | 只读查看或修改并记录上限；运行中会话沿用启动上限 | `legacy_cli.go` | `legacy_budget_test.go` |
| `--scenario DIR --state DIR add-material PATH` | `[--note TEXT]` | `0/1/2` | 仅首次开发会话开始前接受材料 | `legacy_materials.go` | `legacy_test.go` |
| `--scenario DIR --state DIR baseline` | `[--task ID...]`, `[--repeats N]`, `--accept-plan ID` | `0/1/2` | 按 `(task, repeat)` 槽位补差额、不重复；开发开始后拒绝 | `legacy_stage.go`, `internal/experiment/scenario_stages.go` | `legacy_budget_test.go` |
| `--scenario DIR --state DIR develop` | `--accept-plan ID` | `0/1/2` | 独立 `models.developer` 与 `dev_budget`/`dev_seconds`；恢复不重置计时 | `legacy_stage.go`, `internal/experiment/scenario_stages.go` | `legacy_budget_test.go` |
| `--scenario DIR --state DIR deliver` | `--accept-plan ID` | `0/1/2` | 拒绝未提名 `v0`；支持静态交付（0 运行）与独立 `"delivery"` 预算副本试跑、`invalid_reruns` 重试 | `legacy_stage.go`, `internal/experiment/scenario_stages.go` | `legacy_delivery_test.go` |
| `--scenario DIR --state DIR go` | `[--until baseline\|develop\|deliver]`, `[--detach]`, `--accept-plan ID` | `0/1/2` | 自动串行执行到目标阶段；交付失败即停止并返回 `1` | `legacy_run.go`, `legacy_stage.go` | `legacy_budget_test.go`, `verify_static.py`, `verify_parity.py` |
| `--state DIR status\|results\|report\|verify\|export DEST\|stop` | 无 | `0/1/2` | 支持历史 Python 旧账本只读复核（无 `experiment_started`）；写操作对旧账本返回 `LEGACY_READ_ONLY` | `legacy_cli.go`, `internal/experiment/results.go` | `legacy_budget_test.go`, `legacy_delivery_test.go` |

> 容器专用开关（如 `--sandbox container`、`--pull-image`、Docker/Compose 文件）在原生版中被显式拒绝，不提供 Docker 回退。

### 1.2 开发者 `hb` 客户端操作对照（`internal/hbclient` <-> `internal/experiment`）

| `hb` 子命令 | 主要参数 | 服务端操作 / 限制 | 实现位置 |
| --- | --- | --- | --- |
| `hb status` | 无 | 只读预算、时间、版本、材料、基线与交付状态 | `operations.go` (`status`) |
| `hb run` | `TASK [--version V \| --harness DIR] [--seconds N] [--expect JSON] [--no-wait]` | 仅公开练习；`--seconds` 只能缩短 | `operations.go` (`run`) |
| `hb run-many` | `--tasks T1,T2 --version V [--no-wait]` | `research-v1`/`research-v2` 批量同版练习 | `practice_ops.go` (`queueBatch`) |
| `hb wait` | `REQUEST_ID [--timeout S]` | 轮询异步回执，不重跑 | `practice_ops.go` (`waitBatch`) |
| `hb score` | `TASK PRODUCT_DIR [--expect JSON] [--no-wait]` | 直接试评产物，不调做题 Agent | `practice_ops.go` (`probe`) |
| `hb history` | `--task TASK [--version V] [--limit N] [--offset N]` | 分页读取公开练习历史 | `practice_ops.go` (`historyPage`) |
| `hb predictions` | `[--task TASK] [--limit N] [--offset N]` | `research-v2` 预测与观测分页 | `practice_ops.go` (`historyPage`) |
| `hb save` | `[--harness DIR]` | `research-v2` 单独保存版本 | `operations.go` (`save`) |
| `hb deliver` | `[--version V \| --harness DIR]` | 提名待交付版本 | `operations.go` (`deliver`) |
| `hb fallback` | `--version V` | `research-v2` 指定到期备用版本 | `operations.go` (`fallback`) |
| `hb compare` / `diff` / `restore` | `LEFT RIGHT` / `VERSION --to DIR` | `research-v1`/`research-v2` 比较、差异、独立恢复 | `practice_ops.go` (`inspectVersions`) |
| `hb enter` | `[--work DIR] TASK -- CMD...` | 在公开练习副本内执行命令 | `practice_ops.go` (`enterOp`) |
| `hb researcher list\|save\|use\|diff\|restore\|share\|review` | 按子命令 | `research-v2` 研究者版本与经验笔记管理（worker 禁止 `use`/`share`/`deliver`/`fallback`） | `research.go` (`researchAction`) |
| `hb worker` | `--brief TEXT [--researcher R] [--timeout S]` | `research-v2` 只读并行委派（共享开发预算） | `delegate.go` (`delegate`) |

## 2. 旧配置、题库与历史账本兼容性

| 对象 | 读取 / 兼容策略 | 写操作与转换方式 | 回退说明 |
| --- | --- | --- | --- |
| `site.toml` | 原有路径配置兼容读取；新站点以 `builtin = true` 标记内置产品 | 新目录使用 `hb-host prepare --local --apply` 生成，不覆盖旧站点 | 恢复原 `HB_SITE` 路径即可回退 |
| `project.toml` | 支持配对目录（`format = 2`）、CSV/JSONL 表格（`--per-case`）与普通文件项目 | 原生版不修改现有 `project.toml`；更改评分、划分、模型或资料须重新 `plan --test` 与授权 | 保留原 `project.toml` 副本或 Git 版本 |
| `scenario.json` | 统一映射到核心 `internal/plan` 与 `internal/experiment` 引擎；要求提供 `evaluation.toml` 与 `private/` 样例 | 非破坏性新增 `evaluation.toml`（声明 `rule` 及 `[checks.<task>]` 的 `reference`/`score`/`wrong`）后运行 `plan --test`；拒绝把旧 `HB_TRUSTED_NATIVE=1` 当作费用批准 | 删除新增的 `evaluation.toml` 与新 `state/` 目录，保留原 `scenario.json` 不变 |
| `hb-host setup` | 从不含 Docker 文件的 `project.toml` 构建 `scenario/` 并写入 `generated_by = "hb-host setup"` | 若原目录含 `Dockerfile` 或 `docker-compose.yaml`，拒绝构建并明确报错 | 若需重来，移走 `scenario/` 目录重新运行 `setup` |
| 历史 Python 账本（无 `experiment_started`） | `--state DIR status/results/report/verify/view` 只读复核，零字节修改 | 任何写操作（`baseline`/`develop`/`deliver`/`go`/`export`）均拒绝并返回 `LEGACY_READ_ONLY`；禁止跨引擎复用 `plan_id` 或延续失效预算 | 历史目录始终只读，原版仓库仍可读取 |
| 已有版本与导出物 | `verify` 校验 `tree_hash`、`ledger` 哈希链和签名；`export` 仅写入新建或空目录 | 不覆盖现有输出目录；拒绝以旧检查结果导出新提名或被篡改的版本 | 原输出目录不受影响 |

**旧 `scenario.json` 非破坏性迁移示例（差异）**：

- 迁移前：仅 `scenario.json`，无离线验题样例。
- 迁移后：保留 `scenario.json` 不变，新增 `evaluation.toml` 与 `private/{reference,wrong}/`：
  ```toml
  rule = "Exact fraction of correct fields per task"
  [checks.p1]
  reference = "private/reference"
  score = 1
  empty_score = 0
  wrong = "private/wrong"
  wrong_score = 0
  ```
- 授权差异：预览 `plan` 返回绑定阶段、选题、轮次、材料、模型与预算的 `plan_id`；`baseline`/`develop`/`deliver`/`go` 必须显式传入 `--accept-plan ID`。

## 3. 原容器任务本机非容器运行要求（ALW 与 Analog Design Bench）

| 题集 | 划分与题量 | 本机非容器所需二进制 / 工具 | 所需 PDK、数据与环境变量 | 产物路径与许可条件 | 本机验收状态 |
| --- | --- | --- | --- | --- | --- |
| `alw`（`AnalogLayoutWorld`） | `established`：12 practice / 14 exam / 14 reserve（共 40 题） | `magic`、`netgen`、`ngspice`、`klayout`、Python 3.12（含 `numpy`/`scipy` 等版图脚本依赖） | `SKY130A` PDK、`PDK_ROOT`、`KLAYOUT_PATH`、题库网表/DRC/LVS/PEX 规则与参考产物 `saved_artifact` | 产物 `/alb-workspace/submission`；公开判卷文件 `summary.json`, `verifier/evaluation/{metrics,drc/result,lvs/result,area/result}.json`；需遵循 Apache-2.0（SKY130 PDK）及各 EDA 工具开源/商用许可 | **阻塞（未实测）**：本机未安装 SKY130 PDK、`magic`/`netgen`/`ngspice`/`klayout` 及 ALW 题库数据；绝不使用简化评分替代 |
| `analog-design-bench` | `proposed`（未确认）：36 practice / 14 exam（共 50 题） | `ngspice`、Python 3.12（含仿真评估脚本依赖） | `SKY130A` PDK、`PDK_ROOT`、上游题库 `tasks/` 与 `defaults.toml`、已知参考产物与分数 | 按题提供 `reference`；需遵循 Apache-2.0（SKY130 PDK）与题目仓库许可 | **阻塞（未实测）**：本机未安装 SKY130 PDK、`ngspice` 及上游题库；且内置划分为 `proposed` 须用户确认 |
| `tickets-native` | 原生内置：4 dev / 2 holdout（无 Python） | **仅需静态 `hb-host`** | 无额外工具或 PDK | `weights.score.json`（`weighted-strings-v1`） | **已通过**（`verify_static.py`, `target_acceptance.sh`） |
| `tickets` | 配对目录：4 dev / 2 holdout | 静态 `hb-host` + 用户自备 `python3`（`route.py`/`score.py`） | `HB_PROJECT_PYTHON`（或 `PATH` 中的 `python3`） | 正确 1 / 错误 0 / 缺交 0 | **已通过**（`verify_static.py`, `verify_parity.py`） |
| 非容器 `tiny` / 自定义文件任务 | 自定义 | 静态 `hb-host` + 用户自备脚本/可执行评分器 | 无容器依赖 | 自定义 `score.json` / `{"score": N}` | **已通过**（`taskcheck_test.go`, `verify_parity.py`） |

## 4. 内置能力与可选外部产品 / 自备运行时说明

| 组件 | 类型 | 运行时依赖 | 目标 glibc 要求 | 测试验证层级 |
| --- | --- | --- | --- | --- |
| `hb-host` 核心 CLI、网关、账本、计划、验题、报告、`view`、`exam-server` | 内置 | 无（单文件静态 ELF） | 内核支持静态 Linux x86_64 即可（目标 glibc 2.17+） | 静态 ELF 检查 + 零 libc `chroot` + `verify_static.py` + `target_acceptance.sh` |
| `portable` 内置做题 Agent / 内置开发 Agent（`default`/`research-v1`/`research-v2`） | 内置 | 无（由 `hb-host` 子命令执行） | 同上 | `verify_static.py` + `verify_parity.py` + `target_acceptance.sh` |
| `.score.json` 加权评分器 | 内置 | 无 | 同上 | `verify_static.py` + `target_acceptance.sh` |
| `codex` | 可选外部产品 | 静态 Linux ELF + `rg`（ripgrep） | 取决于所安装发行版（静态版无 glibc 依赖） | `productinstall` 离线安装与模拟适配器测试；**未接真实模型实测** |
| `claude-code` | 可选外部产品 | Node.js `v24.20.0`（及其运行包） | Node `v24.20.0` 官方构建要求 **glibc ≥ 2.28**（**不兼容 glibc 2.17**） | `productinstall` 离线安装与模拟适配器测试；**未接真实模型实测** |
| `dsh` | 可选外部产品 | Node.js `v24.20.0`（SHA-512 校验） | Node `v24.20.0` 官方构建要求 **glibc ≥ 2.28**（**不兼容 glibc 2.17**） | `productinstall` 离线安装与模拟适配器测试；**未接真实模型实测** |
| 自定义研究者 `start` / 插件 / 用户 `.py` 或二进制评分器 | 用户自备 | 用户自行提供解释器、动态库与证书（`HB_TRUSTED_NATIVE=1`） | 取决于用户自身程序；核心静态化不改变第三方二进制的 glibc 要求 | `external_dev_test.go`、`el7_interop_check.py`（验证静态 `hb-host` 调起 `el7` glibc 2.17 动态程序） |

> 重要提示：静态 `hb-host` 不代表 Node.js `v24.20.0`、用户 Python 解释器或 EDA 工具兼容 `glibc 2.17`。在 CentOS 7 / `glibc 2.17` 主机上若需零依赖运行，请使用内置 `portable` 双 Agent 与 `.score.json`（或用户自行编译的静态/el7 程序）。
