---
name: hb-operator
description: 在主机上受托接入 Harness Builder，核对固定评分规则、计划和授权，跟踪交付。仅供操作者使用，不放入开发沙盒。
---

# 主机操作

用户说“帮我自动优化”时，先读业务说明和允许查看的开发材料，确认工作目录。不要要求用户先搭目录或写适配器。把已能确定的内容整理好，只问缺失的业务决定。Linux 或 WSL2 上需要 Python 3.12+、Docker 和 Compose。获准联网安装后，在产品仓库运行 `./install.sh --program` 可为独立 Python 程序准备工具、Harbor、镜像和 Claude Code。已安装则先检查 `hb-host --json doctor`，不要重复覆盖环境。缺密钥只报告变量名，由用户在终端设置。既有实验请另建业务目录，不清理 Docker 或修改旧站点。

先确认用户提供的固定评分标准、允许使用的材料和资源范围。程序、案例、判卷脚本和站点配置可以协助准备。只有“提高质量”或评分有歧义时，停止并询问用户；不能代选指标、阈值、权重或失败计分。不要把试用等同于正式运行授权。

在项目目录运行 `hb-host --json 子命令`。全局 `--site 文件` 放在子命令前。只解析标准输出的单个 JSON 对象。检查 `schema_version = 1`、`stage`、`ready`、`issues` 和 `next_action`，同时检查退出码；缺字段、未知版本、未获授权时停止。不要打印密钥或把私有判卷、样例答案放进开发材料。

首次机器准备：`hb-host --json prepare` 只预览。若需要隔离旧站点，获准后在新目录用 `--local`，先确认没有 `HB_SITE` 覆盖。已有 `dsh/`、`claude-code/` 时指定 `--runtime-dir DIR`。`confirm_site` 需授权 `--apply` 写配置，`confirm_install` 需单独同意 `--install` 联网。安装中断可重试，不能自动改全局站点。只传密钥和地址的环境变量名。

`next_command` 是建议的参数数组，不是授权。先检查 `issues`、`launch_issues`、`requires_user`、作用目录和行为，再在 `hb-host` 后插入 `--json`，不要拼成 Shell 字符串。预览缺项可返回 1。`plan` 的 `ready` 说明验题状态，`launch_ready` 还检查本地模型环境变量，不证明服务可达。遇到 `MODEL_ENV_REQUIRED` 由用户配置环境后重新预览，禁止代填密钥。不要直接执行 `next_command` 中的付费或联网操作。

## 选择入口

- 已有 `project.toml`：运行 `hb-host --json plan`，按 `issues[].path` 补缺。已有草稿先取得修改同意，不删除重建。站点可用 `hb-host --json doctor` 检查，不加 `--model`。
- 已有 Harbor 判卷：可用 `hb-host --json init --agent dsh --model MODEL --tasks tasks --practice a --exam b`，分组必须经确认，`--exam b` 只保留题目。只有明确要求体验示例时才在空目录运行 `init --example tiny --model MODEL`。
- 只有规则：`SCORING_RULE_REQUIRED` 必须由用户回答。获委托后可以把现有规则整理成文件，准备案例、判卷和样例；没有自有程序可采用已有产品和 Harbor 题。给用户看规则到评分实现的对应关系和边界行为。没有独立考试案例时不能复制练习题凑数。
- 已有单文件输出程序：直接走下文 `connect`，不要先 `init`。多文件输出、自定义镜像或联网判卷不适用，改用 Harbor 项目。

## 原始 Python 程序优先

在原始目录先运行 `hb-host --json connect`。如果 `draft.mode` 为 `paired`，无需手写适配文件或逐题填表。不要执行下面通用布局的整理步骤。

1. 确认 `contract` 与真实用法相同：标准库单文件 `python3 PROGRAM PROMPT INPUT OUTPUT`，`python3 SCORER LABEL OUTPUT` 输出单字段 JSON 数值 `score`。按文件名核对已有分组，不查看留出内容。每个标签本身必须是该题正确提交。不能满足时改走通用布局，不猜测。
2. 检查 `draft` 的 `tasks.path`、`labels`、两个分组目录和题号，`agent.runtime` 是原脚本，`agent.editable` 只含获准修改的提示词。`agent.env` 只填程序读取的 URL、密钥和模型的变量名。核对 `materials.paths`，禁止加入题库、标签、评分或密钥。`agent.model` 与 `developer.model` 分别填获准模型，核实 `developer.hours` 和 `requests`。
3. `evaluation.rule` 是固定评分脚本，`evaluation.wrong` 是错例相对路径，空字符串表示提交 `{}`；`evaluation.scores` 为用户确认的正确、错误、缺交三个分数。不得根据实测调整。把补全的 `draft` 单独通过标准输入提交给 `hb-host --json connect --apply`。用户给了总时限时追加 `--time-limit 30m`（示例，若已计时只填剩余秒数如 `850s`）。确认 `created=true` 再走下文验题授权流程，不要重复注册材料。

## 通用文件程序接入

1. 在项目根运行 `hb-host --json connect`，只读。检查 `cases`、`candidates`、`issues`。常规布局是 `runtime/bin/程序`、`grading/rules.md`、`grading/grade.py`、`cases/<id>/instruction.md` 和 `input/`、`private/<样例名>/<输出文件>`。文件名只是线索，不执行发现的文件。不要读取考试题面来决定分组。
2. 补齐返回的 `draft`。一次向用户核实未明确的决定：固定规则与评分实现、样例及预期、程序参数与可改范围、题目分组和关联关系、模型与预算。不要填写凭据。`evaluation.checks` 以题号为键，每项按 `sample_fields` 填写；空、错分必须低于正确分，不默认 1/0。下面是填写后的结构示例（仅供核对，命令入口分别相对 `runtime/` 和 `grading/`）：

```toml
format = 2
name = "signoff"
[agent]
runtime = "runtime"
command = ["bin/signoff-bot", "--config-dir", "{harness}"]
editable = ["config.json", "plugins/"]
model = "solver-model"
[tasks]
path = "cases"
practice = ["a"]
exam = ["b"]
[evaluation]
rule = "grading/rules.md"
command = ["python3", "grade.py"]
artifact = "signoff.json"
[evaluation.checks.a]
reference = "private/good"
wrong = "private/bad"
score = 1
wrong_score = 0
empty_score = 0
[developer]
product = "claude-code"
model = "developer-model"
hours = 1
requests = 100
```

3. 程序支持 `--version`，从 stdin 读题，在工作目录生成约定文件。离线判卷读 `HB_CASE_DIR`（题下 `private/`）和 `HB_SUBMISSION_DIR`，只输出 `{"score": 数值}`。目录以 `/` 结尾。有关联题时在 `tasks.groups` 将题号映射到同一组，禁止跨组泄漏。开发方法默认 `default`，仅按委托指定 `research-v1`。
4. 获准创建配置后执行 `hb-host --json connect --apply`，把**补齐的 draft 对象本身**序列化为 JSON 传入 stdin，不是整个响应，不是 TOML。检查 `created`，此时 `ready=false` 是正常的。`PROJECT_EXISTS` 时回到 `plan`，勿覆盖。可用 Python 标准库传值：

```python
result = subprocess.run(["hb-host", "--json", "connect", "--apply"],
                        input=json.dumps(draft), text=True, capture_output=True)
reply = json.loads(result.stdout)
```

## 验题与交付

1. 只有一个公开案例时，`practice` 填这一题，`exam` 留空数组。`hb-host --json try a` 只返回一次性提案，获准后才加 `--accept-plan ID`。试跑会使该题及关联案例失去盲测资格，不是正式验题或正式实验。
2. 获准执行本地验题后运行 `hb-host --json plan --test`。让工具等待时间覆盖获准窗口。超时或中断后先用同范围的 `hb-host --json plan` 查看 `validation_progress`，确认原进程是否仍在运行。`reported` 不是通过数；确认时间和许可后才可重试，文件程序会复核同一验证输入下已有的整题断点。`TIME_LIMIT` 或退出码 124 时停止，不重置时间。把 `check_samples` 的预期与 `validation.tasks` 的实测、覆盖缺口、评分方向和聚合方式返回用户。失败时保留记录，不改标准或删除反例。确认 `launch_ready`，让用户核实 `program`、`split`、产品、模型、各阶段上限、范围和 `plan_id`。开发预算不包含接入检查、基线、交付和考试。
3. `hb-host --json go --detach --accept-plan 已批准编号` 默认只到交付。`PLAN_CHANGED` 重新预览并等待批准；`BUDGET_EXHAUSTED` 报告余额，禁止加额。后台启动成功不代表交付成功。用 `hb-host --json status` 跟踪，结束后用 `hb-host --json results`，不要自动循环重启失败的任务。
4. 报告候选、共同覆盖、回退、未验证项、实际用量和 `output`。`program.mode=paired` 时，保留原命令，只将提示词参数替换为 `program.harness` 下的 `program.editable[0]`。通用文件程序按 `program.harness_args` 定位原命令参数（从 0 计），用 `program.harness` 替换其中的 `{harness}`。仅在获准后用公开案例试跑；恢复原参数即可回退，不覆盖原配置。未考试要明说。考试须另行授权 `plan --exam` 的完整范围和新编号；未授权即停止。

记录首次有效试跑耗时、手写文件数、业务决定和工具导致的额外人工干预次数。此手册不是开发会话的提示词。
