# 命令和配置

> **Python 旧版参考**。请使用 `hb-host --help` 或查阅 [Go 版命令和迁移对照表](https://github.com/Xi0ng-Jun/harness-builder/blob/main/docs/cli-comparison.md)。

查阅用。按步骤学习请看[教程](/tutorials/quickstart)。

## 通用约定

所有命令都在项目文件夹里运行（`hb-host new`、`product install` 和项目外的 `doctor` 除外）。

四个全局选项要写在子命令**前面**，例如 `hb-host --json status`：

| 选项 | 作用 | 默认 |
|---|---|---|
| `--site <文件>` | 指定站点文件 | 依次找环境变量 `HB_SITE`、`./site.toml`、`~/.config/harness-builder/site.toml` |
| `--scenario <文件夹>` | 指定场景文件夹 | `./scenario` |
| `--state <文件夹>` | 指定状态文件夹 | `project.toml` 里的 `state` |
| `--json` | 输出 JSON，给脚本用 | 输出给人看的文字 |

退出码：`0` 命令成功（不一定可启动）；`1` 需补充输入、被拒绝或运行失败；`2` 命令写法错误；`124` 到期；`130` 中断。

## 命令

### 日常流程

| 命令 | 作用 |
|---|---|
| `hb-host guide` | 输出受托操作手册；`--json guide` 读取 `guide` 字段 |
| `hb-host start [说明]` | 接入向导，确认发送范围后请求映射建议，默认最多 2 次。`--brief FILE`、`--model NAME`、`--requests N`、`--developer-model NAME`、`--solver-model NAME`。`--prepare-only` 止于验题；已有配置跳过接入模型 |
| `hb-host start --interactive` | 旧版主机 Claude Code 会话，默认 40 次接入请求。`--time-limit 30m` 由会话和新建文件项目共享 |
| `hb-host optimize [--time-limit 30m]` | 文件程序独立编号实验，批准后计时，默认后台运行到交付。开发时间上限默认等于本轮总时间，`--development-time 10m` 可缩短；`--foreground` 在前台运行 |
| `hb-host --json optimize [--test]` | 默认仅预览，`--test` 可补验。`launch_ready=true` 且获得批准后，保持预算参数并加 `--accept-plan ID` 启动 |
| `hb-host optimize --resume 000001` | 原计划、原截止时间和剩余额度，不接受新时限。JSON 仍需明确批准 |
| `hb-host --json start` | 返回安装版本、顶层候选、站点运行包、模型服务配置状态和建议操作；不会打开会话或调用模型 |
| `hb-host --json start --discover` | 扩展浅层文件清单。对获准文件可指定 `--inspect-script FILE` 查看静态参数名、`--inspect-table FILE` 查看 CSV 表头或 JSONL 首条对象的字段名。不要指定无表头 CSV 或敏感字段名的数据 |
| `hb-host connect --agent claude-code` | 没有业务程序时接入普通配对或逐行表格，也支持 `dsh`；不执行产品 |
| `hb-host connect --inputs DIR --labels DIR` | 明确指定配对树，使用 `--practice-value` 和 `--exam-value` 指定分组目录，默认 `dev` 和 `test` |
| `hb-host connect --handoff DIR` | 新建项目外的受限交接目录。可重复 `--include FILE` 添加经审核的公开脚本或说明。须由主机隔离原件权限 |
| `hb-host new support --example tickets` | 创建模拟业务原件，不生成项目或启动实验 |
| `hb-host connect` | 只读发现现成程序和分组。`--apply` 交互确认或由 `--json` 从标准输入读取完整 `draft`；可选 `--time-limit 30m` 从接入起计时，覆盖验题、等待和执行，到期退出 124 |
| `hb-host --json connect --check` | 从标准输入检查完整草稿，不写盘，也可用于已有配置的修订预览 |
| `hb-host connect --table FILE --per-case` | 逐行独立计分的 CSV 或 JSONL；两份表加 `--reserved-table FILE`。[列映射示例](/tutorials/connect) |
| `hb-host prepare` | 只读预览。`--apply` 只登记已有运行包，`--install` 允许安装缺失的包；已有站点不覆盖。`--local` 使用项目目录，`--runtime-dir DIR` 指定产品目录的父文件夹，`--model NAME` 在新站点记住模型名 |
| `hb-host init --example tiny --model NAME` | 当前空目录生成两道固定评分教学题。开发上限 5 分钟、40 请求；另有接入、基线和交付开销 |
| `hb-host init --rule grading/rules.md` | 从用户的固定评分标准生成草稿。已有完整 Harbor 判卷可用 `init --agent dsh --tasks tasks`，不会覆盖已有项目 |
| `hb-host init --taskset alw --tasks DIR --agent dsh --model MODEL` | 使用内置已确定分组，`DIR` 指向 ALW 的 `tasks/`。仅创建项目；用 `plan` 复核已知参考产物及分数缺项 |
| `hb-host plan` | 只读检查缺项，预览评分、划分、方法、范围、资源上限和计划编号 |
| `hb-host plan --test-one 题号` | 只验文件程序的一道公开题，不调用模型。查看 `sample.passed`；不发布全量通过记录 |
| `hb-host plan --test` | 执行私有验题，不消耗模型额度。检查已知交卷、空交卷、重判及产品启动，核对错误样例 |
| `hb-host try 题号` | 单次试用公开案例，另行确认。文件程序最多 180 秒、3 次请求，原预算更低则从低。执行前登记曝光，关联案例不能再用于盲测 |
| `hb-host go --detach` | 确认计划后自动准备和运行，默认停在交付。已批准的非交互执行用 `--accept-plan ID` |
| `hb-host results [编号]` | 查看原版实测、开发试跑、单独判卷、停止原因、用量和交付。`results --list` 列出编号实验 |

`results`、`status`、`stop` 可以加六位编号；`export`、`view`、`verify`、`report` 用 `--experiment 编号`。默认选最新编号，没有时使用原有状态。用 `hb-host --state state results` 指定旧实验。`optimize` 不接收 `--state` 或 `--exam`，不能用 `go`、`check` 等单独阶段操作编号实验。需要考试的工作请使用原有 `plan` 和 `go` 流程。

`init` 可用 `--model` 同时指定两端模型，`--developer-model` 单独指定开发模型，`--developer` 选择开发产品，`--method` 选择开发方法。`--hours` 和 `--requests` 只限开发阶段。对已有 Harbor 题集，重复 `--practice ID` 和 `--exam ID` 登记确认过的划分，不会自动开考。

`--json` 放在子命令前。以上命令及 `status` 的业务响应都包含 `schema_version`、`stage`、`ready`、`issues`、`next_action`。`next_command` 是可选的参数数组，不带 `--json`，不能视作执行授权。计划的 `launch_issues` 列出缺失的本地模型环境，`launch_ready` 不代表服务已经实测。`PLAN_CHANGED` 不能沿用旧批准，`SCORING_RULE_REQUIRED` 要向用户询问，`BUDGET_EXHAUSTED` 不自动追加额度。`plan --exam` 和默认 `plan` 的编号不同，必须分别确认。改变沙盒、材料、目标阶段等选项时也要按相同选项预览。

`[developer] method` 默认是 `"default"`。`"research-v1"` 提供练习历史、版本比较、还原、批量试跑和跨会话研究快照。[`"research-v2"`](/modules/optimization#research-v2) 还允许开发 Agent 独立保存研究工具版本、分派子任务和指定保底交付版。切换方法不会移除已有预算，冻结后换方法需新实验。离线发行包里的 `skills/hb-operator/SKILL.md` 只供主机操作者使用。

### 准备

| 命令 | 作用 |
|---|---|
| `hb-host new <名字> [--example tiny]` | 新建项目文件夹。`--example tiny` 带两道示例题。找不到站点文件时，在项目里另写一份模板 |
| `hb-host product install <dsh\|claude-code\|codex> <文件夹>` | 把内置产品的运行包装到一个空文件夹，并打印要贴进站点文件的配置 |
| `hb-host doctor [--model [模型名]]` | 检查 Docker、Harbor、密钥环境变量、产品运行包；在项目里还检查 `project.toml`。`--model` 向模型服务发一次真实请求，不写模型名时用项目里的 |
| `hb-host setup` | 把配置和题目组装成 `scenario/`，打印时限和考试规模。改了配置或题目后要重新运行 |

### 题目

| 命令 | 作用 |
|---|---|
| `hb-host tasks new <题号> [--tasks <文件夹>]` | 生成一道题的骨架（五个文件） |
| `hb-host tasks check [题号...]` | 只读检查题目的结构和划分，不需要 Docker |
| `hb-host tasks check --run [题号...]` | 在容器里验证每道题：参考解、空交卷、重判、产品启动。不调用模型，需要先 `setup` |
| `... --run <题号> --wrong <文件夹>` | 再判一份错误答案，要求分数低于参考解。只能用于单题 |
| `... --run <题号> --reference <文件夹> --score <分数>` | 题目没有参考解时，用一份已知分数的交卷代替 |
| `... --run --out <文件夹>` | 指定结果文件夹，默认 `task-check/<时间>/` |
| `hb-host tasks list` | 列出共享题库里的考试题组，以及各被多少个项目用过 |

### 运行

独立阶段命令在首次冻结前要求 `setup`；日常入口 `go` 自行准备。冻结后会复核输入和快照，不允许在同一实验内替换判卷。

| 命令 | 作用 |
|---|---|
| `hb-host go [--until baseline\|develop\|deliver] [--exam] [--detach]` | 依次做接入检查、基线、开发、交付检查；加 `--exam` 再做考试和报告。`--detach` 在后台运行，输出写到 `state/go.log`。重跑同一条命令会从断点继续 |
| `hb-host check [--task <题号>] [--fail-fast]` | 接入检查：在一道练习题上真跑一次并判卷，再检查开发沙盒的隔离 |
| `hb-host baseline [--task <题号>]... [--repeats N]` | 用原始外挂做练习题 |
| `hb-host add-material <文件夹> [--note <说明>]` | 加入一份参考材料。只能在第一次开发开始之前 |
| `hb-host develop [--materials <文件夹>]...` | 开一次开发会话，前台运行到会话结束 |
| `hb-host deliver [--task <题号>]` | 对最后提名的版本做交付检查 |
| `hb-host exam [--close]` | 考试。`--close` 按现状结束一场没考完的考试 |
| `hb-host status` | 当前在做什么、开发用量、交付和考试的结果 |
| `hb-host stop` | 让正在进行的操作收尾并停止 |
| `hb-host limits [键=值]...` | 不带参数时列出限额。仅未冻结的场景允许用 JSON 值修改；已冻结计划不能直接改，用 `status` 查看实际用量 |

`go` 和 `develop` 还接受 `--sandbox container|local`（默认 `container`；`local` 不用容器，只用于本机测试，没有隔离）和 `--materials <文件夹>`。

### 结果

这几个命令只读状态文件夹，不需要 `scenario/`，运行过程中也可以用。

| 命令 | 作用 |
|---|---|
| `hb-host report` | 打印报告，并写出 `state/report/report.md` 和 `report.json` |
| `hb-host view [--out <文件>]` | 生成网页，默认 `./hb-view.html`。输出不能在状态文件夹里 |
| `hb-host export <文件夹>` | 导出通过交付检查的外挂和一份说明。目标文件夹必须不存在或为空 |
| `hb-host verify` | 核对账本、材料和外挂版本是否与记录一致 |

## site.toml

描述这台机器，一台机器写一次。相对路径从这个文件所在的文件夹算起。

```toml
harbor = "harbor"
reserve_seconds = 20
stop_grace_seconds = 10

[models]
upstream_url = "https://llm.example.com"
upstream_key_env = "HB_UPSTREAM_KEY"
auth = "x-api-key"

[developer]
image = "python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7"
args = []

[products.claude-code]
path = "/data/hb-products/claude-code"
```

| 字段 | 必填 | 含义 |
|---|---|---|
| `harbor` | 是 | Harbor 的命令名或完整路径 |
| `reserve_seconds` | 是 | 每次做题的时限里留给准备环境和收卷的秒数 |
| `stop_grace_seconds` | 是 | 做题时间用完后再等几秒才强行停止 |
| `task_bank` | 否 | 共享考试题库的文件夹 |
| `gateway_wait_share_max` | 否 | 0 到 1 之间。一次运行超时了，且等模型服务的时间超过做题时间的这个比例时，这次运行判为无效 |
| `[models] upstream_url` | 是 | 模型服务地址。可以写 `${变量名}` 或 `${变量名:-默认值}` 从环境变量取 |
| `[models] upstream_key_env` | 是 | 存放密钥的环境变量名。不要写密钥本身 |
| `[models] auth` | 否 | `"x-api-key"`（默认）或 `"bearer"`。认证头不是这两种时，改写成对的 `upstream_auth_header` 和 `upstream_auth_prefix` |
| `[models] developer_upstream_url`、`developer_upstream_key_env`、`developer_auth` | 否 | 开发 agent 用另一套模型服务时填。没填的项沿用做题一侧 |
| `[models] listen_host`、`listen_port`、`url_host` | 否 | 本机模型出口的监听地址、端口，以及容器访问它用的主机名 |
| `[developer] image` | 是 | 开发沙盒的 Docker 镜像，里面要有 `python3` |
| `[developer] args` | 否 | 传给开发 agent 的参数，例如 `["--effort", "max"]` |
| `[developer] python`、`memory`、`cpus`、`pids_limit` | 否 | 沙盒里 Python 的路径和资源上限 |
| `[products.<名字>] path` | 是 | 这个产品的运行包文件夹 |
| `[products.<名字>] adapter` | 自己的产品必填 | 接入文件夹。给内置产品写这一项，会用它代替内置的启动器和初始外挂 |

## project.toml

描述一次实验。`hb-host new` 生成的模板里每一项上面都有说明。

```toml
name = "my-project"
state = "state"

[tasks]
path = "tasks"
practice = ["case-01", "case-02"]
exam = ["case-03"]

[materials]
paths = ["materials"]

[solver]
product = "dsh"
model = "你的做题模型"
hours_per_task = 2
settings = { reasoning_effort = "high" }

[developer]
product = "claude-code"
model = "你的开发模型"
hours = 24
requests = 6000

[limits]
score_seconds = 1800
enter_seconds = 600
parallel_runs = 1
run_budget = { requests = 1000 }

[exam]
repeats = 1
aggregate = "mean"
failure_score = 0
invalid_reruns = 1
uses = 1
```

| 字段 | 含义 |
|---|---|
| `name` | 项目名，只能用字母、数字、`.`、`_`、`-` |
| `state` | 状态文件夹。路径里不能有 `:` 和 `$` |
| `[tasks] path` | 题目所在的文件夹，每道题一个子文件夹 |
| `[tasks] practice`、`exam` | 练习题和考试题的题号列表，都不能为空 |
| `[tasks] groups` | 可选。相关的题写同一个组名，同组的题必须在同一侧 |
| `[tasks] taskset` | 可选。用内置题集的清单：`"alw"` 或 `"analog-design-bench"`。这时 `practice`、`exam` 可以写 `"practice"`、`"exam"` 表示清单里的全部 |
| `[tasks] exam_group` | 可选，代替 `exam`。用共享题库里的一组考试题，例如 `"alw/reserve"` |
| `[materials] paths` | 给开发 agent 的参考材料，可以是 `[]` |
| `[solver] product` | 做题产品，站点文件里登记的名字 |
| `[solver] model` | 做题模型 |
| `[solver] hours_per_task` | 一次做题的总时限（小时），包含容器启动、首次构建镜像和收卷 |
| `[solver] settings` | 固定的做题设置，外挂改不了。可用的项取决于产品，没有就写 `{}` |
| `[solver] harness` | 可选。用一个已有的外挂文件夹作为起点，代替产品自带的初始外挂 |
| `[developer] product`、`model` | 开发 agent 和它用的模型 |
| `[developer] method` | `default`（默认）、`research-v1` 或 `research-v2` |
| `[developer] hours` | 整个开发阶段最多几小时 |
| `[developer] requests` | 开发 Agent、子任务和开发试跑合计的请求上限。仅 `research-v2` 可省略，省略后不限制开发总请求数 |
| `[limits] score_seconds` | 一次判卷最多几秒 |
| `[limits] enter_seconds` | 开发 agent 进题目环境执行一条命令最多几秒 |
| `[limits] parallel_runs` | 同时进行几个运行 |
| `[limits] run_budget` | 一次做题的模型用量上限。可用 `requests`、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`、`total_tokens`。`{}` 表示不设单次用量上限，时间限制仍生效 |
| `[exam] repeats` | 每道考试题、每个对比对象做几次 |
| `[exam] aggregate` | 多个分数怎么合成一个：`mean`、`median`、`min`、`max`、`sum` |
| `[exam] failure_score` | 一次运行没得到分数时记几分 |
| `[exam] invalid_reruns` | 无效的运行最多重做几次 |
| `[exam] uses` | 这批考试题最多考几次 |
