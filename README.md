# Harness Builder

`main` 现在以 Go 版为开发主线。Python 旧版已归档在标签 `archive/python-final`（`8b9c05f`），仓库中的 Python 实现保留用于行为对照。已有实验请保留原目录和对应版本。参阅[迁移说明](docs/cli-comparison.md)和[验收范围](docs/native-acceptance-report.md)。

从源码构建（Go 1.24+，在仓库根目录执行）：

```sh
mkdir -p dist-release
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -trimpath -o dist-release/hb-host .
export PATH="$PWD/dist-release:$PATH"
hb-host system
```

用固定评分规则和练习案例优化程序的提示词或配置，保留原始文件、预算、实验记录和交付版本。支持已有 Python 程序、原生可执行文件以及内置的 Messages 客户端。

**适用环境**：Linux x86_64，目标 glibc 2.17 及以上。无需 Docker、root、用户命名空间、系统 Python、Node.js 或在线装包。需要常规 Linux 命令、可执行的用户目录和临时目录、文件锁、可用的本机回环网络。模型推理需要可达的 Messages 服务；离线部署不等于自带模型。自备程序的第三方库、系统命令和证书需另行准备。

**只运行可信项目**：程序、评分脚本和开发进程使用当前账号，可访问该账号的文件和网络。独立工作目录、最小环境和模型网关不能防止恶意程序读取文件或绕过计费。建议使用专用低权限账号和非敏感数据。本机文件项目不支持盲考；预留案例不等同于保密测试。旧版站点和镜像任务不自动迁移，请保留旧版本和记录，在新目录重新接入。旧版网站和历史研究文档中的容器步骤不适用于本分支。

## 离线安装

在发行目录执行以下命令。先通过可信渠道核对校验文件；校验和不能替代来源验证。配对项目可使用单文件版，压缩包内只有静态 `hb-host` 和两份许可证：

```sh
sha256sum -c hb-0.6.0a4-linux-amd64-static.tar.gz.sha256
tar -xzf hb-0.6.0a4-linux-amd64-static.tar.gz
export PATH="$PWD/hb-0.6.0a4-linux-amd64-static:$PATH"
hb-host system
```

默认发行的单文件版应显示 `Standalone Go host`，不会调用同目录下的 `runtime/`。已彻底移除 Python 兼容桥接分支；内置示例支持 `tiny` 和 `tickets-native`（以及带自备 Python 的 `tickets`）。普通文件项目、内置研究方法、成组对照（含 `--compare-tool`）、外部做题及开发产品（`claude-code`、`codex`、`dsh`）、`product install`、`start --interactive`、`connect --handoff`/`--agent`、`setup`、`tasks list/check --run`（含 `--out`/`--reference`/`--score`/`--wrong`）、独立 `exam-server` 盲考权限域以及旧版 `--scenario`/`--state` 工作流（统一复用核心引擎，含 `plan_id`/`--accept-plan`）均已由单个静态 `hb-host` 原生实现；项目自带的 Python 代码仍需项目解释器。

也可以执行 `sh install.sh --archive hb-0.6.0a4-linux-amd64-static.tar.gz`，将命令安装到 `~/.local/bin`。安装程序不会替换已有安装，校验失败不污染环境。卸载使用 `sh install.sh --uninstall`。新版将原生程序摘要纳入验题身份；已授权的旧实验保持只读复核，新版在新目录重新预览和授权。

`hb-host doctor` 检查本机、站点和项目配置，不发模型请求。只有显式指定 `--model MODEL` 才探测模型服务。`hb-host view --experiment 000001 --out review.html` 在状态目录外生成只读离线快照，可能包含公开练习、版本差异及成本，分享前请审阅。核对证据请用 `hb-host verify`。

要复用基线，先用 `hb-host archive-baseline 000001` 导出原始练习运行到 `private/baseline`。审阅后在 `project.toml` 的 `[evaluation]` 中设置命令返回的 `baseline_sha256`，再用 `hb-host --json optimize` 核对 `budget.baseline.reused`。目录存在但未批准、摘要或运行条件不符时拒绝启动；不打算复用时将归档移出项目并移除该配置。复用不再请求模型或计入本次基线用量。

## 试用工单示例

```sh
hb-host new demo --example tickets-native
cd demo
hb-host prepare --local --apply --model YOUR_MODEL
hb-host connect --agent portable --apply
```

将 `YOUR_MODEL` 换成服务支持的模型名。交互确认示例的正确、错误、缺交分数为 `1 0 0`。真实项目必须按自己的评分规则确认。没有自备做题程序时，可以用 `hb-host connect --agent portable --apply`。在当前终端设置 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN`，不要写入项目文件。`prepare` 仅记录变量名，不联网。

`tickets-native` 使用内置做题 Agent 和 `weights.score.json`，不需要 Python。要测试自备 Python 程序的接入，可以改用 `--example tickets` 并执行 `hb-host connect --apply`。

只读检查用 `hb-host --json start`。默认只列顶层候选名称和本机配置状态，不请求模型。`--discover` 有限递归发现目录；`--inspect-script route.py` 和 `--inspect-table cases.csv` 可分别查看 Python 参数与模型变量名、表格列名。`hb-host guide` 直接读取内嵌说明。

已有 Python 做题程序和固定 Python 评分器的配对项目，可在终端运行 `HB_TRUSTED_NATIVE=1 hb-host start --prepare-only '沿用现有评分和划分'`。首次接入需先确认允许向开发模型服务发送目标、回复、顶层名称和说明文档（默认取存在的 `README.md`，可用 `--brief` 选择），默认最多两次请求。核对参数、分数和划分后再确认写入与验题。`--prepare-only` 不启动正式优化，但首次接入可能产生模型费用。已有 `project.toml` 时跳过接入，不覆盖配置。省略 `--prepare-only` 后仍须单独批准实验。也可使用 `hb-host start --interactive` 启动受限预算（默认 40 次请求）的原生交互接入会话。

自动接入时，独立二进制用 `hb-host --json connect` 发现配对目录中的自备 Python 程序（如 `tickets`），或用 `hb-host --json connect --agent portable` 选择内置做题 Agent。取返回的 `draft` 对象，确认模型和 `evaluation.scores` 后，通过标准输入交给 `hb-host --json connect --check` 核对预算、分组与评分，再将同一份草稿交给 `hb-host --json connect --apply`。检查不写文件，创建不会覆盖 `project.toml`，两者都不会调用模型。仅一道公开题时只提示确认试跑，不授权正式实验。

若目录名称不符合默认约定，发现时可显式指定，例如 `hb-host --json connect --inputs raw --labels expected-files --practice-value tune --exam-value sealed`。输入和标签目录须各含这两个分组。映射已包含在草稿内，`--check` 和 `--apply` 无需重复传入。

对于能逐行独立评分、最后等权平均的数据，单文件版可直接读取 UTF-8 CSV 或 JSONL：

```sh
hb-host --json connect --agent portable --table cases.csv --per-case
hb-host --json connect --agent portable --table dev.jsonl --reserved-table eval.jsonl --per-case --input-field question --label-field answer
```

单表默认列名为 `id`、`input`、`label`、`split`，分组值为 `dev`、`test`。列名可用 `--id-field`、`--input-field`、`--label-field`、`--split-field` 指定，分组值可用 `--practice-value`、`--exam-value` 指定。双表按文件分组，不读分组列。只把选定的输入放进做题目录，标签和错例用于判分，不要把原表加入公开资料。案例 ID 或分组变化时需要重新核对映射。整批评分的项目不能用 `--per-case` 代替原有指标。

审阅程序和评分脚本后再授权执行：

```sh
HB_TRUSTED_NATIVE=1 hb-host --json optimize --test
HB_TRUSTED_NATIVE=1 hb-host optimize --accept-plan PLAN_ID
hb-host results --list
hb-host results
```

第一条命令只验题，不调用模型。核对范围、模型、预算和 `launch_ready` 后，将 `PLAN_ID` 替换为返回的 `plan_id`。第二条开始付费模型调用，默认后台运行；终端任务不能驻留的服务器可加 `--foreground`。交付文件位于结果的 `output` 目录，回退时继续使用原始提示词。`hb-host guide` 提供接入细节。

## 从评分标准起步

尚未准备好完整项目时，使用 `hb-host --json init --rule grading/rules.md` 建立草稿。没有有效评分标准时不会创建文件；已有 `project.toml` 时只列出选项差异，不覆盖配置。`hb-host --json plan` 会列出缺项。创建草稿不等于验题或授权执行。

`hb-host tasks new a --tasks cases` 创建 `instruction.md`、`input/input.txt` 和权限为 `0600` 的 `private/label`。省略 `--tasks` 时读取当前项目的 `[tasks].path`；外部目录需显式指定。不会覆盖同名题目。`init --practice a --exam b` 只用于声明划分，不会启动盲考。

## Agent 读取进度

在文件项目根目录，`hb-host --json results --list` 按新到旧列出实验。用返回的六位 `id` 查询，例如：

```sh
hb-host --json events 000001 --from 0 --limit 100
```

检查退出码及 `ready`。`events` 只返回 `seq`、`time`、`kind`，不返回事件正文。下一次将同一实验的 `next_seq` 原样传给 `--from`。`has_more=false` 表示读完当前快照，不表示实验成功；最终以 `results` 为准。每页默认 100 条，最多 1000 条。每次都会流式核对整份标准格式的记录及其末尾摘要，分页限制输出大小，不减少校验量。校验仅检查一致性，不能证明记录未被有写权限的人整体改写。

## 构建和验证

发行包中，模型网关、连通性检查、内置做题和开发 Agent、文件任务执行、验题、评分和运行回执检查由同一份静态 `hb-host` 执行。调度引擎通过私有管道向网关交接配置，不通过命令行传递上游密钥。源码下保留 Python 实现作为行为对照。迁移验收规则和剩余工作见 [原生迁移](docs/native-migration.md)。

普通文件项目的 `[evaluation]` 可设置 `command = ["./judge"]`，在 `grading/` 下直接执行自备评分器，无需 Python 包装。评分器从 `HB_CASE_DIR` 和 `HB_SUBMISSION_DIR` 读取副本，缺交时提交目录为空，标准输出只能是 `{"score": 数值}`，非零退出表示评分失败。原有 `command = ["python3", "grade.py"]` 继续可用。

配对目录可保留原 Python 脚本，也可以在 `evaluation.rule` 显式选择 `*.score.json`，如 `{"type":"weighted-strings-v1","weights":{"queue":7,"priority":3}}`。标签必须恰好包含声明的字符串字段。权重是正整数，总和不超过十亿。得分为匹配字段的权重之和除以总权重。缺交、非 JSON、重复键、字段多余或缺失得零分；标签或规则错误则验题失败。不会从样例倒推权重。

静态程序独立支持环境信息、`--help`、版本、示例创建、`prepare` 和普通会话的 `results --list`、`events`。新站点以 `builtin = true` 标记内置产品，兼容读取原有的路径配置。受限接入会话禁止 `prepare`、`events`，列表沿用原引擎的截止时间检查。

不带 `runtime/` 的单文件程序可在 `tickets-native` 这类内置双 Agent、默认方法的配对项目中运行。`plan --test-one D02` 只检查公开练习，`plan --test` 和 `--json optimize --test` 可完成全量验题；要求显式设置 `HB_TRUSTED_NATIVE=1`，验题不调用模型。

内置做题 Agent 配合 `.score.json` 规则不需要 Python。使用项目自备的 `.py` 程序或评分器时，可设置 `HB_PROJECT_PYTHON=/绝对路径/python3`，未设置时从 `PATH` 查找 `python3`。自备做题程序的接入检查通过此解释器解析源码，不导入或执行入口。脚本、声明的依赖、参数、模型变量映射、评分字段、解释器路径或二进制变化都需要重新验题和授权。外部解释器及第三方库不随单文件程序打包，依赖版本和目标系统兼容性由项目维护。

`agent.runtime` 指向项目内的 `.py` 入口，`agent.files` 声明入口所在目录下的本地依赖（填写项目相对路径，目录以 `/` 结尾）。`agent.args` 默认为 `['{prompt}', '{input}', '{output}']`。多文件或目录编辑时使用 `{harness}` 代替 `{prompt}`；可分别用 `{stdin}`、`{stdout}` 代替输入、输出文件参数。`agent.env` 只填写 `url`、`key`、`model` 对应的变量名，留空时尝试从源码识别。运行时注入本次网关的地址、临时凭据和模型名。交付只导出可编辑内容和清单，恢复原参数即可回退。

`evaluation.rule` 指向 `.py` 评分器时，默认参数为 `['{label}', '{submission}']`，允许在 `evaluation.args` 中调整顺序或添加选项，两个占位符都必须是独立参数。默认输出为 `{"score": 数值}`；`evaluation.field` 可指定其他字段，`$` 表示直接输出数值。缺交时提交路径不存在。

`hb-host --json optimize --time-limit 30m --development-time 10m` 仅预览实验，不创建实验、不开始计时。授权时保留相同的时间参数，追加 `--accept-plan ID`。交互终端中的 `optimize` 会先询问是否验题（尚未验题且未指定 `--test` 时），再单独展示评分、分组、模型和预算并请求授权。回车默认拒绝，管道输入 `yes` 不算授权。默认后台执行，`--foreground` 等待结束。不得跨引擎复用计划 ID。

可用 `hb-host --json connect --apply --time-limit 30m` 为项目验题和试跑设定截止时间，读取草稿也计时。若同时设有 `HB_INTAKE_DEADLINE`（Unix 秒），取两者较早值。受限接入会话可以接入、验题、预览单题试跑和查询进度，不能授权模型调用。项目到期后，`plan` 仍能查看记录，验题和试跑返回 `124`。回到原终端另行批准的 `optimize` 使用独立的实验预算，不修改项目期限，恢复不会续时。接入限制是 CLI 审批规则，不是系统权限隔离。

`status NUMBER` 查看进度，`results NUMBER` 查看成绩、成本和交付目录。`stop NUMBER` 请求正在运行的优化停止派发新任务，已开始的做题运行仍在原时限内结算，若最后的交付检查通过，仍会发布结果。收到停止确认后可用 `status` 查看是否已经退出。`--json optimize --resume NUMBER` 只读预览，确认后追加 `--accept-plan ID`，沿用原截止时间、预算和已完成基线。

分阶段运行：`--json optimize --until baseline` 或 `--until develop` 预览时返回只对该阶段有效的授权 ID，与完整交付的计划 ID 不同，较小范围的授权不能启动或续跑更大范围，反之亦然。阶段完成后 `results` 显示 `STAGE_REACHED`，实验列表显示 `baseline_reached` 或 `develop_reached`，不发布交付目录，也不算已交付。继续时用 `optimize --resume NUMBER [--until STAGE]` 重新预览并另行授权；时钟从首次授权起计算，恢复不续时、不刷新预算，已完成的访问检查和基线不会重跑。`go [--until STAGE] [--detach]` 等同于前台运行的 `optimize`，`--detach` 改为后台；原容器模式的 `--sandbox` 和 `--materials` 不再接受，资料须在 `project.toml` 中声明。

`report --experiment NUMBER` 生成 JSON 和 Markdown；`verify --experiment NUMBER` 复核账本、冻结输入、划分和已存版本。交付副本丢失或被改动后，可用 `export DIR --experiment NUMBER` 从验收版本恢复到空目录，无需重新调用模型。查询、停止、报告与导出省略编号时选最新实验。

只想试一道公开题时，用 `hb-host --json try D01` 获取一次性授权 ID（等待确认时退出码为 1），再用 `HB_TRUSTED_NATIVE=1 hb-host --json try D01 --accept-plan ID` 执行。它只跑一次初始做题版本，不创建正式实验。做题时间最多 180 秒，模型请求最多 3 次，用户设置更低时沿用更低的上限。调用前写入 `.hb/exposures.jsonl`；失败或中断仍保留记录，不能把已公开的题目及关联题改作盲考题。仅一道公开题时可试跑，不可正式优化。

单文件版也支持普通文件项目（`format = 2`，不设 `mode`，开发产品为 `portable`）。用 `hb-host --json connect` 只读发现 `runtime/`、`grading/`、`cases/` 和 `private/` 中的候选。`agent.command` 例如 `["bin/agent", "--config={harness}"]`，入口须支持 `--version`。做题程序从标准输入读取 `instruction.md`，工作目录来自该题的 `input/`。多个任务的评分程序和私有判题数据完全相同时可共用验题样本；不同判题内容必须分别验题。

`hb-host --json experience` 列出账本中的经验版本，`hb-host --json experience e0 --experiment 000001` 只读核对指定版本的元数据、内容、文件权限和引用。旧实验可用 `hb-host --json --state DIR experience e0`。查看不会执行快照内的程序，也不会把经验自动加入后续实验。

单文件版的 `[developer]` 可选 `method = "default"`、`"research-v1"` 或 `"research-v2"`。切换方法须重新确认计划。两种研究方法在新会话开始时汇总练习证据、版本与剩余预算，并保留 `workspace/research/progress.md`。仅 `research-v2` 允许省略 `requests`，此时仍受开发时限和实验总时限约束；显式写 `0` 无效。内置编辑器可在提交练习测试时用 `fallback` 指定已保存的备用版本。开发预算耗尽且还有交付时间时，只有明确指定、未被后续提名取代的备用版本才会进入交付检查。

`research-v2` 的内置编辑器可用 `share` 提交有适用范围、复查条件和练习引用的笔记。核对 `hb-host --json experience e0 --experiment 000001` 的 `directory` 和正文后，操作者可在下一次实验的 `[materials].paths` 中明确列出这个目录，例如 `paths = [".hb/experiments/000001/state/knowledge/versions/e0"]`。跨项目可用指定版本的绝对目录。重新预览并授权计划后，开发 Agent 才能收到该快照的文件，并可用 `review` 记录是否采纳。引用记录和评审理由不随经验文件传递。请在授权前检查正文是否包含敏感内容。

两种研究方法的内置编辑器都能查询 `history`，也能通过 `score` 直接试评一份文本产物。直接评分不执行做题 Agent，不计入候选版本的练习成绩。`research-v2` 可在练习或试评前用 `expect` 登记预测，之后查询 `predictions` 并修订。评分失败、运行无效或指标缺失时，预测记为 `unknown`。报告只列出测量和证据，不带预测理由。

内置编辑器可按版本号试跑或交付，`compare` 对照两版的同条件练习，`diff` 查看文件差异，`restore` 创建独立可写副本，不覆盖当前工作区。`research-v2` 的 `save` 可单独保存版本。`run` 的 `seconds` 若低于批准时限，该次试跑不参与正式比较。`run-many` 只接受同一已保存版本和互不重复的练习题，与单题试跑共用并发和预算限制。指定 `no_wait: true` 后可用 `wait` 查询批次；重复查询不会重跑。这些是内置编辑器的操作，不是宿主 CLI 子命令。

`research-v2` 内置编辑器另有独立的研究者版本。`researcher save` 保存草稿及可选的 `GUIDE.md`，`list`、`diff`、`restore` 用于核对内容。`use` 结束本次会话，下次才启用指定版本，不重置预算、不覆盖草稿。非原始版本在未超时、没有改选其他版本的情况下，退出失败或没有模型请求时会回退到 `r0`。`worker` 支持并行委派只读分析，使用同一模型和开发预算，每个任务有独立目录、回执和可选超时。研究者文件不随做题版本交付。`HB_TRUSTED_NATIVE=1` 下支持常规可执行研究者 `start` 入口与外部开发产品（`claude-code`、`codex`、`dsh`），但只读操作范围不等于操作系统隔离。

单文件版可在 `plan --test` 通过后运行成组对照。默认比较 `default` 和 `research-v1`；加 `--experience DIR` 或 `--researcher DIR` 则比较 `research-v2` 的全新组和继承组。只使用审阅过的经验目录，或已登记且只含不可执行 `GUIDE.md` 的非 `r0` 研究者版本。多对实验会交替安排全新组和继承组的先后顺序。

```sh
hb-host --json study plan --pairs 2
HB_TRUSTED_NATIVE=1 hb-host --json study run --pairs 2 --accept-plan ID
hb-host study status
hb-host --json study seal
hb-host --json study results
```

默认目录是 `.hb/studies/default`。另起对照时，在 `study` 前加 `--state .hb/studies/NAME`，每条命令使用同一路径。首次 `run` 要带上预览时的参数；中断后用原授权继续，可省略已经冻结的迁移材料路径。每轮有自己的预算和截止时间，不能超过项目期限。封存会复核各轮记录、交付和清单，封存后不可追加开发。

成组对照支持 `--compare-tool TOOL` 工具消融（配对 `without`/`with` 轮换、`disabled_tool` 校验）。盲考与 `study exam` 通过独立 `exam-server` 权限域（`init`/`pack`/`grant`/`approve`/`serve`/`status`/`export`）执行；当前用户同账号测试默认拒绝，仅显式设置 `HB_EXAM_SAME_USER_TEST=1` 时运行并在报告中持续标注“未隔离（同用户测试，非盲考）”。没有独立考试时，结果只统计交付情况，分差为空。

默认 `go build` 构建纯静态单文件版，只需 Go 1.24+（CI 使用 Go 1.26）和 `go.sum` 锁定的 TOML 解析库。已彻底移除 `hb_compat` Python 桥接分支和兼容包打包路径。下方打包、对照与基准脚本另用 Python 3.12+、GNU tar、`readelf`；安装、启动、内置 Agent 和内置评分不依赖 Python。

```sh
go mod download
CGO_ENABLED=0 GOAMD64=v1 go test -count=1 ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 GOAMD64=v1 go build -o /tmp/hb-host .
python3 -B tools/build_native.py --static --output dist-release/static
python3 -B -u tools/verify_static.py /tmp/hb-host
python3 -B -u tools/timed_trial_loop.py /tmp/hb-host 20
python3 -B -u tools/verify_parity.py /tmp/hb-host
sh tools/target_acceptance.sh --archive dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz
python3 -B tools/test_native_gateway.py /tmp/hb-host -q tests/test_gateway.py tests/test_gateway_migration.py tests/test_batches.py tests/test_report.py tests/test_exam.py tests/test_develop.py tests/test_delivery.py
python3 -B tools/test_native_qualification.py /tmp/hb-host -q tests/test_evaluation.py tests/test_assisted_program.py tests/test_paired.py
python3 -B tools/test_native_workflow.py /tmp/hb-host -q tests/test_go.py
python3 -B tools/bench_history.py /tmp/hb-host
python3 -B tools/bench_compare.py /tmp/hb-host
```

构建时限制 `GOAMD64=v1`、`CGO_ENABLED=0` 并检查单个静态 ELF 无 `INTERP`、无 `NEEDED`、无 `GLIBC_` 符号要求。完整命令对照表、旧配置/账本兼容说明与外部产品依赖见 [CLI 对照表](docs/cli-comparison.md)，离线部署与目标机验收见 [服务器验收](docs/server-acceptance.md)，迁移状态见 [原生迁移](docs/native-migration.md)。

`bench_history.py` 与 `bench_compare.py` 在同一本机模拟响应下交替运行原版 Python `8b9c05f` 与静态 Go `hb-host`，核对结果一致并报告样本数、中位数、p95、峰值 RSS 与 CPU 时间。
