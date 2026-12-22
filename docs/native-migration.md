# 原生迁移验收

以 `core.md` 和迁移前的行为测试为准。原分支保留；迁移分支未通过对应工作流验证时不替换用户安装。最终交付是单个静态 Linux x86_64 可执行文件。自备程序可以有独立运行时，核心、内置开发和做题 Agent、示例和核心 CLI 不能依赖 Python 解释器。不要把过渡期的 Python 进程计入已原生化范围。

## 不改变的规则

- 固定用户评分标准、分组、缺交分、无效重试次数、聚合方式。正确、错误、空交和重放样例在模型调用前验题。不能根据实测分数重写标准。
- 授权绑定输入、预算、模型及方法。原始文件只读。练习、基线、开发、交付和考试独立记账。恢复不能重复消费已完成的任务，也不能刷新预算。
- 开发 Agent 能读公开练习和轨迹、设计实验、提交可复用版本。做题 Agent 的输入、工具权限与开发 Agent 的修改范围分开。交付检查不以练习高分作为接受条件。
- 真正的盲考须由独立权限域保存未发布的题目和答案，冻结基线与候选后按相同条件判卷；保留次数、断点、无效重试、无模型对照及研究轮次约束。同一用户本地留出集不宣称隔离。不得仅去除本地拒绝检查。
- 保留可审计记录、版本和回滚、研究经验复用及对照实验。CLI 兼容现有命令、退出码和结构化输出，自动化调用不得扩大授权。

## 迁移状态

| 模块 | 当前状态 | 验收证据或待办 |
| --- | --- | --- |
| 静态发行 | 唯一发行物为纯静态单文件 `hb-host`（`linux/amd64`、`CGO_ENABLED=0`、`GOAMD64=v1`），已彻底移除 `hb_compat` Python 桥接与兼容包构建入口。`doctor` 默认只检查配置，`view` 可在不锁定运行的情况下生成离线页面 | `tools/build_native.py --static`、`doctor_test.go`、`view_test.go`、`tools/verify_static.py`、`tools/target_acceptance.sh` |
| 练习基线复用 | 文件项目可导出并显式批准基线，按冻结条件验证后复用，费用与历史来源分开记录 | `tools/verify_static.py BINARY --baseline-only` 对照旧版目录摘要、报告与成本。`internal/experiment/import_test.go` 覆盖中断恢复、重复记录和篡改拒绝 |
| 考试历史 | 单文件版读取已有考试记录，按逐次尝试复算分数、统计费用和差值，考试开始后禁止继续开发。此能力不授予本机盲考权限 | `internal/exam`、`internal/experiment/exam_report_test.go` 及基线专项中的合成账本对照，不代表独立判卷已实现 |
| 入口、示例创建、实验列表和事件 | 已接入 Go | `go test ./...`、`tools/verify_native.py` 脱离运行目录查询、`tools/bench_history.py` 对比旧结果 |
| 模型转发与计量 | 完全由静态 Go 宿主与网关进程执行，经私有管道交接配置，无 Python 调度桥接 | 原网关测试、`tests/test_gateway_migration.py` 双向恢复、流式与非流式计量、并发和断连 |
| 内置开发与做题 Agent、工具调用 | 单文件版由 Go 宿主通过标准输入输出提供 `status`、`run`、`deliver` 以及 `research-v2` 的显式 `fallback`，独立进程运行内置开发与做题 Agent | `internal/portable` 和发行包测试覆盖可编辑文件范围、练习反馈、提名、交付、外部 Python 程序和内置做题两条路径 |
| 研究方法 | 内嵌三套原始方法资源，计划绑定方法标识。两种研究方法生成练习快照并保留交接笔记；`research-v2` 支持只限时、逐版本练习摘要和显式到期备用版本。内置编辑器不提供 shell | `internal/plan/method_test.go` 验证方法标识与错误资源，`internal/experiment/practice_review_test.go` 验证配对、冲突与缺口。`tools/verify_static.py` 对照原版冻结资源，验证会话间交接、练习范围、限时预算、指定和未指定备用版本时的交付行为 |
| 研究者版本与委派 | 内置 `research-v2` 可保存、列举、比较、恢复研究者快照，切换下一次会话的指南，失败时按原条件退回 `r0`。支持单项和并行只读分析；`HB_TRUSTED_NATIVE=1` 下支持常规可执行 `start` 入口与外部开发产品（`claude-code`、`codex`、`dsh`）经 `opsserver` + `hbclient` 运行 | `internal/experiment/external_dev_test.go` 验证可执行 `start` 校验、环境隔离与工具禁用；`tools/verify_static.py` 在模拟模型服务上验证并行任务、指南切换与回退 |
| 外部产品安装与接入 | 单文件版内置 `product install claude-code|codex|dsh`（支持 `--from-dir` / `HB_PRODUCT_SOURCE_DIR` 离线安装与凭证遮蔽）、`prepare --install/--product/--runtime-dir/--from-dir`（拒绝 `--pull-image`）、`start --interactive`、`connect --handoff/--agent`、`setup`、`tasks list/check`（含多题 `--run` 及 `--out`/`--reference`/`--score`/`--wrong`）与 `new --example tiny`；外部产品支持同时作为做题与开发 Agent | `external_solver_test.go`、`internal/productinstall/install_test.go`、`product_test.go`、`internal/intake`、`connect_text_test.go`、`tasks_test.go`、`taskcheck_test.go` 及 `tools/verify_static.py` |
| 显式 `--scenario`/`--state` 工作流 | 已退役旧 `internal/legacy*` 分叉包，统一复用 `internal/plan`、`internal/experiment`、`internal/workflow`、`internal/gateway`、`internal/ledger`。支持严格 `evaluation.toml` 验题、阶段/选题/轮次授权绑定、静态交付与独立 `"delivery"` 预算试跑、`invalid_reruns` 重试、未提名拒绝、独立开发/做题模型与预算、`(task, repeat)` 基线补缺、`hb enter` 及历史旧账本只读复核（写操作拒绝 `LEGACY_READ_ONLY`） | `legacy_test.go`、`legacy_delivery_test.go`、`legacy_budget_test.go`、`tools/verify_parity.py`、`tools/target_acceptance.sh`、`tools/verify_static.py` |
| 预测和练习历史 | 研究方法支持 `history` 和独立文本产物 `score`，`research-v2` 支持 `expect`、替代区间、修订和 `predictions` 分页。交接简报不包含预测理由，提名时记录仍未复测的任务 | `tools/verify_static.py` 串联试评分、修订和真实练习，使用同一账本对照原版结果和报告。`internal/experiment/predictions_test.go` 验证并发重叠、无效测量、未完成预测、跨任务和方法权限 |
| 保存版本和批量练习 | 内置研究编辑器可试跑和提名已保存版本、缩短单次试跑、比较任意两版、查看差异、恢复到新路径，以及同步或异步批量练习。`research-v2` 另可单独保存。恢复中断批次只补回执，不自动重跑状态不明的题目 | `tools/verify_static.py` 对照原版差异、练习证据和报告，验证重复等待和指定旧版交付。`internal/experiment` 测试路径拒绝、并发停止、回执恢复与重放 |
| 文件任务执行、验题与评分 | 五个工作进程入口已接入 Go；配对项目可使用显式加权规则或原 Python 评分器 | `internal/worker` 覆盖非正常提交、分数格式、回执、私有日志、直接执行程序及评分器；发行包测试检查参考、缺交、重放和错误样例。独立二进制在无工具 PATH 下验题，七组结果与原示例对照 |
| 站点配置 | `prepare` 已接入 Go，新站点以 `builtin = true` 引用内置产品；旧路径仍可读 | `internal/site` 验证优先级、严格解析、冲突及并发发布；`tools/verify_native.py` 在新旧站点间交叉读取并检查受限会话、脱离解释器创建 |
| 接入向导 | 单文件版内嵌 `guide`，`--json start` 只读列举候选和接口。终端 `start` 支持已有 Python 程序和评分器的配对项目，分开确认接入请求、创建并验题、正式优化。`--prepare-only` 不启动实验。`--interactive` 外部代理会话仍由兼容版运行 | `TestInspectBoundaries`、`TestRejectInvalidHeaders` 和 `TestDecodeProposal` 覆盖受限读取及歧义拒绝。`tools/verify_static.py` 逐字段对照原版清单与指南，并用伪终端验证拒绝授权、错误重试、表格澄清、保密、已验题项目复用和无自动启动 |
| 计划和快照校验 | 发行包在启动、恢复及阶段切换时由 Go 重算批准的计划、评分规则、开发方法及目录摘要 | `internal/identity` 和发行包对照验证数值和 Unicode 编码、目录摘要及修改后的拒绝行为；发行包的授权决策及快照构建仍由 Python 完成 |
| 单文件计划与验题 | 内置配对项目的 `plan`、单题及全量验题、`optimize` 预算预览均由 Go 负责，不需要解释器；保留独立引擎身份，拒绝跨引擎复用授权 | `tools/verify_static.py` 在空工具路径下验证验题复用、损坏记录、错误分数、实验编号与时间上限；`tools/verify_native.py` 对照原引擎的评分、划分、方法、样例、模型和预算。预览不写实验目录、不启动模型 |
| 单文件冻结与恢复 | `optimize --resume NUMBER` 先只读预览，确认后在独占锁下绑定原截止时间、冻结评分与开发资料、保存划分和 `v0`，仅正确授权后恢复中断账本 | `standalone_test.go` 检查开发目录不含留出题和答案、初始版本独立、篡改拒绝、互斥、抢号、已结算请求丢失及预算耗尽；`tools/verify_static.py` 检查无授权不修复、过期拒绝、部分写入和连通性失败后恢复至交付 |
| 单文件执行与交付 | 内置双 Agent、默认方法、显式加权规则的配对项目支持后台及前台 `optimize --accept-plan ID`。访问检查、并发基线、开发练习、保存版本、提名、独立副本试跑与交付不需要解释器。`status`、`results`、`report`、`verify`、`export` 已接入 | `tools/verify_static.py` 以本机模拟服务核对七次请求的归属，对同一账本比较原实现的报告、摘要、预算与成绩，验证交付副本损坏时可从历史重新导出、版本元数据损坏时拒绝导出。`internal/experiment/evidence_test.go` 检查缺交分、退步和歧义排除。待补实时会话详情、完整文本展示及其他项目类型 |
| 验题会话及记录 | 发行包中的 Go 会话管理互斥锁、逐题检查、断点复用、原子发布和只读复核；Python 仍负责组装运行场景、启动工作进程和发布前的输入复查 | `tools/test_native_qualification.py` 对照同一份历史，`internal/qualification` 检查争锁、断连、损坏记录、进度及数值精度。发行包验证单题检查不授权启动，完整验题只复用已核实的题目 |
| 任务和样例暂存 | 已保存的内置双 Agent 配对项目（默认方法、显式加权规则、无截止时间）可由 Go 预览并按摘要复制任务和私有样例；加权任务不再生成 Python 和 shell 判卷脚本 | `internal/project` 验证输入修改后拒绝暂存并清理；`tools/verify_native.py` 对照独立程序预览、Python 参考清单和实际落盘的任务、评分器和样例摘要。规则或引擎内容变化需要重新验题和授权 |
| 项目接入、冻结和审批 | Go 支持配对目录的 `--json connect --agent portable` 只读发现，内置双 Agent 和加权规则的 `--check` 与 `--apply` | `internal/project` 检查分组、曝光记录、样例和并发独占创建；发行包对照预算、分组、评分、单题试跑限制和 TOML。外部资料及其他项目的冻结与审批仍待迁移 |
| 表格接入 | 单文件版支持 `--table`、`--reserved-table` 和显式列与分组映射。须确认 `--per-case`，不把整批指标改成逐题评分。仅投影所需字段，不复制原表 | `internal/project/table_test.go` 检查重复键、编码、嵌套 JSON、精确数值、换行和曝光冲突；`tools/verify_static.py` 对照原版草稿、分组、样例和历史，验证中文 ID、评分变化需重新授权、公开资料不能包含原表、试跑及交付时模型未收到留出输入、标签或未映射字段 |
| 配对项目自备评分器 | 单文件版将用户 `.py`、参数、取分字段及外部 Python 可执行文件的路径、解析目标和摘要绑定到验题身份，判分前重新检查解释器。Go 核心和内置规则不使用 Python | `tools/verify_static.py` 检查自定义评分（正确 7、错误 2、缺交 -3）、重放、试跑和交付，脚本与解释器路径变更拒绝复用授权。`TestPythonBinding` 检查原路径替换。外部 Python 库不在快照内，不承诺其 glibc 兼容性 |
| 配对项目自备做题程序 | 单文件版通过项目解释器读取 Python 语法信息。Go 直接执行固定入口，处理参数、标准流、模型别名、依赖目录与多文件编辑，不生成启动脚本。固定程序和可编辑版本分开冻结 | `tools/verify_static.py` 使用原版 `tickets` 和多文件变体，核对草稿、接入、验题、试跑、交付、导出与原版报告。检查未声明依赖、路径重叠和变更后旧授权被拒；验题不执行做题程序 |
| 限时接入与终端审批 | 单文件版按接入和项目期限的较早值限制验题、读取草稿和试跑。受限会话不得批准模型调用。`optimize` 在终端分开确认验题和模型授权，单独计时；恢复沿用原期限 | `internal/window` 和 `internal/project` 检查时间格式、范围、写入和读取。`tools/verify_static.py` 验证管道阻塞、请求超时后保留曝光、限时计划身份、受限命令和伪终端批准、取消、恢复。接入限制不替代操作系统权限隔离 |
| 停止与结算 | 单文件版 `stop [NUMBER]` 通过 Linux 抽象 Unix 套接字向同一用户的持锁进程请求停止，不直接向锁文件中的 PID 发送信号。成功确认表示已持久化请求，仍需等待正在运行的做题任务结算 | `TestStopOrdersAdmission` 检查并发停止与新任务准入的账本顺序；`tools/verify_static.py` 检查重复请求、基线中断后只补未完成题、最后一次交付检查通过后仍发布 |
| 单题试跑 | 内置配对项目的 `try TASK` 只读预览，确认后只暂存所选公开题和初始做题版本，使用独立的一次性授权。持有曝光锁时复查输入，披露前同步记录，不增加正式实验 | `tools/verify_static.py` 对照原预览字段、读取曝光记录，检查抢锁、重复授权、请求失败、重命名、单题预算和零分；`TestCancelledTrialKeepsDisclosure` 验证取消不撤回曝光，`TestTrialSplitLocks` 检查历史留出题和同组冲突 |
| 历史写入与恢复 | 发行包由 Go 批量追加兼容 JSONL，Python 调度器经私有管道调用；查询不修复磁盘 | `internal/ledger` 覆盖并发、部分写入、索引更新、拒绝损坏记录；`HB_TEST_BINARY=/绝对路径/hb-host pytest tests/test_ledger_migration.py` 对照旧历史、断连和基线请求数 |
| 工作流调度和报告 | 发行包由 Go 读取历史，选择阶段、重试、回退、续考及停止条件；阶段执行、锁、超时和报告仍由 Python 管理 | `internal/workflow`、`tools/test_native_workflow.py` 对照原流程，包括已导入基线、重试耗尽、研究回退及考试续跑；发行包验证后台调度和交付 |
| 分阶段运行与授权 | 单文件版 `optimize --until baseline/develop/deliver` 及 `go` 别名。阶段授权 ID 由实验计划 ID 和目标阶段派生，`deliver` 仍使用实验计划 ID。每次续跑在账本记录 `workflow_authorized`（目标、授权 ID、计划 ID）；`workflow_finished.target` 为中间阶段时不计为交付 | `staged_test.go` 检查阶段 ID 互不通用、拒绝时不建实验、预览不泄露完整 ID、阶段结果、实验列表、续跑沿用截止时间且不重复检查和基线。`tools/verify_static.py BINARY --staged-only` 实跑后台基线阶段、`go` 前台开发阶段和恢复交付，用 Python 复读同一账本对照报告 |
| 评分优先的草稿与建题 | 单文件版支持 `init`、缺项诊断和 `tasks new`。命名题集从内嵌清单读取，只有已确认的划分可用于建稿；这不代表已支持对应运行环境 | `tools/verify_static.py` 对照原版 JSON、TOML、退出码、旧配置保留及题集拒绝条件。`internal/project` 检查目录链接、默认配置、文件权限及重复创建 |
| 经验写入与复用 | `research-v2` 可提交带练习来源的独立笔记，按内容去重。`experience` 审阅指定版本；显式 `materials.paths` 引用会把内容哈希、版本和来源账本记录绑定到新授权。开发 Agent 可评审冻结副本。 | `tools/verify_static.py` 对照旧版快照并实跑两次实验，检查授权、篡改拒绝、交付和理由保密。`internal/experiment` 测试独立目录快照、链接拒绝、引用去重和证据范围 |
| 成组对照 | Go 文件项目支持 `study plan/run/status/seal/results/exam`，比较开发方法、继承经验或研究者指南，以及 `--compare-tool TOOL` 工具消融（配对 `without`/`with` 轮换、`disabled_tool` 校验）。无隔离时拒绝 `study exam`。 | `tools/verify_static.py BINARY --study-only` 与 `internal/experiment/tool_ablation_test.go`、`study_test.go` 覆盖工具消融、配对统计、缺失和异常记录 |
| 独立判卷与研究 | 单文件版已实现独立 `exam-server` 权限域（`init`/`pack`/`grant`/`approve`/`serve`/`status`/`export`、`internal/examproto` ed25519 + nonce/HMAC 认证、Unix `SO_PEERCRED` / `ssh` 传输）、冻结题包全量校验（含 `60`/`60.0` 等价数值规范化）、确定性编号与断点续考、`optimize --exam` 组合运行和 `study exam`。默认拒绝同用户运行；显式测试模式持续标注“未隔离（同用户测试，非盲考）” | `exam_e2e_test.go`、`exam_leak_test.go`、`exam_recovery_test.go`、`exam_refusal_test.go`、`exam_os_isolation_test.go`、`internal/examserver/validate_test.go`、`tools/verify_static.py --exam-only`；真实跨账号 OS 隔离需在双账号主机执行 `tools/cross_account_exam.sh` |
| 限时试跑与截止结算 | `internal/window` 提供跟随墙钟的截止上下文（兼容 WSL2 时钟跳变），`internal/experiment/trial.go` 统一仲裁 `124/TIME_LIMIT`、`130/STOPPED` 与上游错误 | `internal/window/window_test.go`、`internal/experiment/trial_test.go`、`trial_deadline_test.go`、`tools/timed_trial_loop.py`（边界 20/20 确定性 `124`） |
| 普通文件项目 | Go 直接启动 `runtime/` 中的固定程序，传入可编辑目录，支持 `grading/` 内可执行文件及项目自备 Python 评分器。固定判题内容相同的任务可共用验题样本 | `internal/project` 测试链接、重叠路径、分组、空目录、曝光和嵌套目录。`tools/verify_static.py` 对照原版发现、预算与样本，验证私有判题内容变化、试跑、交付、校验和导出 |
| 单文件发行 | 已移除 `hb_compat` Python 桥接分支与兼容包构建入口，`distribution.Python()` 恒为空；`tools/build_native.py --static` 构建纯静态 Go 二进制。本机已完成零 glibc `chroot` 与 `el7` glibc 2.17 用户程序互操作验证 | 仍需在真实 `glibc 2.17` 物理机/虚拟机（普通用户）及真实双账号 `sudo` 环境执行 `tools/target_acceptance.sh` 与 `tools/cross_account_exam.sh` 完成最终实机签收 |

## 对照办法

`pending.jsonl` 存在时，先验证完整历史前缀、待提交批次、磁盘后缀和前后索引。`results`、`events` 和预览只读；原计划通过 `optimize --resume` 再授权后才补写缺失的字节。不要删除临时文件或用旧程序强行续写。`run_finished` 与对应 `baseline_run`、`delivery_checked` 或 `exam_run` 成批提交，防止在两条记录间中断后重复执行。此保证从批次持久化开始，不覆盖上游模型已接单但尚未产生运行记录的中断。哈希链用于一致性校验，不能抵御拥有相同文件权限的恶意篡改。

`tools/test_native_gateway.py` 接收编译好的 `hb-host` 路径以及 pytest 参数。它替换测试进程中启动的网关；单独启动的源码 Python 子进程仍使用参考实现。发行包的 `tools/verify_native.py` 另行确认实际选择的网关和后台交付。普通单测、对照测试和完整发行包验证互不替代。所有模拟服务只绑定本机回环地址，不调用付费模型。
