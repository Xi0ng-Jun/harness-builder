# 运行优化

> **Python 旧版资料**。Go 版的计划、授权和恢复命令见[运行优化](/tutorials/quickstart#运行优化)。

题目和产品都准备好之后，剩下的是运行。这一页讲：用一条命令跑完、中途怎么看和怎么干预、怎么给开发 agent 参考资料、预算怎么定、想一步步手动执行时怎么做。

## 文件程序：编号实验

首次在业务目录用 `hb-host start`，已有配置用 `hb-host optimize --time-limit 30m`。核对判卷与预算，确认正式计划后才开始计时，默认后台运行到交付。`hb-host results` 查看最新结果。中断后用 `hb-host optimize --resume 000001` 继续相应编号，不重置用量。详见[业务接入](/tutorials/connect)。

下文是 Harbor 项目以及需要分阶段操作、从接入开始限时或另行考试的原有 `plan`、`go` 流程。它与编号实验使用不同的状态目录和授权编号。

## 开发 Agent 也可以改进自己 {#research-v2}

普通项目默认用 `default`。希望开发 Agent 也能改进自己的研究方式时，新项目给 `hb-host init` 加 `--method research-v2`，已有项目在新一轮开始前把 `project.toml` 的 `[developer]` 下的 `method` 设为 `"research-v2"`。

例如，它可以写一个帮自己查看练习记录的工具，或请其他 Agent 分别验证两个想法。也可以只用一个会话。子任务共享工作区和开发预算。保存的做题版本叫 `v0`、`v1` 等，开发 Agent 自己的版本叫 `r0`、`r1` 等。交付和考试只用做题版本。

`go` 在开发时间用完时优先检查正式提名；没有待检查的提名时，可以使用开发 Agent 明确选好的保底版。没有可用选择就停止，不会拿最后保存的版本去考试。手动停止不触发保底交付。

## 启动与交付

文件程序可先用 `hb-host plan --test-one 公开题号` 检查评分和启动，再用 `hb-host plan --test` 完成验题。单题检查不调用做题模型，不能代替完整验题；需要实际运行一道题时用 `hb-host try 公开题号` 单独确认。检查分组、实测和模型预算，确认允许调用模型后再运行：

```sh
hb-host go --detach
```

```text
go:     started in background (pid 31042, target=deliver)
log:    /home/you/proj/state/go.log
```

`go` 按顺序做这些事，前一步成功才做下一步：

<WorkflowHeroDiagram initialStage="loop" />

| 写法 | 做到哪里停 |
|---|---|
| `hb-host go` | 交付检查通过后停，不考试 |
| `hb-host go --exam` | 考试并写出报告 |
| `hb-host go --until baseline` | 跑完基线后停 |
| `hb-host go --until develop` | 开发 agent 提名了一个交付版本后停，不做交付检查 |
| `hb-host go --until deliver` | 同不带参数 |

加 `--detach` 就在后台运行，输出写到 `state/go.log`；不加则在前台运行，结束时打印每一步的结果。

**考试单独确认。** 先用 `hb-host results` 查看进度和交付物。考试默认只能进行一次，考过之后这个状态文件夹里不能再开发。只有核对 `hb-host plan --exam` 并另行批准后才执行 `hb-host go --exam`。

**中断后继续。** 确认前一进程已停止、输入和授权未变且预算足够，再运行相同范围的 `go`。已完成的阶段和有效运行会跳过。文件程序在 `connect --apply` 时可加 `--time-limit 30m`，包括验题、等待授权和运行，到期需停下复核，不会自动续时。

**开发 agent 没交付怎么办。** 一次开发会话可能没来得及交付就结束了，或者交付的版本没通过交付检查。只要开发时间和请求预算还有剩余，`go` 会自动再开一个会话；开发 agent 靠它留在工作区里的笔记和运行记录接着做。预算用完还没有通过检查的版本，`go` 就停下并说明原因。

## 运行中看什么、能做什么

```sh
hb-host status
```

```text
in use:      development session (pid 31050)
go:          running (pid 31042)
development: 1 session(s), time 12m / 1h 0m, requests 61 / 300
             4 run(s) (1 baseline), 3 version(s) saved, last designated: none
delivery:    none
exams:       none
```

| 行 | 含义 |
|---|---|
| `in use` | 当前正在进行的操作；`no` 表示空闲 |
| `go` | 后台的 `go` 是否还在运行 |
| `development` | 开了几次开发会话，时间和请求用了多少、上限多少；试跑了几次，存了几个外挂版本，最后提名交付的是哪个 |
| `live` | 当前会话、实际使用的研究版本、已运行时间、预计剩余开发时间和请求数 |
| `researcher` | `research-v2` 下选中的研究版本、保存数量和做题保底版。刚选中的研究版本可能还没启动 |
| `delivery` | 交付检查的结果；`accepted` 是正式交付的版本 |
| `exam ...` | 已完成数、总数和尝试次数；结束后显示各对象汇总分 |

其他能做的事：

| 想做什么 | 命令 |
|---|---|
| 看后台日志 | `tail -f state/go.log` |
| 看每个版本和每次试跑的详情 | `hb-host view`，随时可以生成，见[看结果和导出](/modules/results) |
| 停下来 | `hb-host stop`。正在进行的运行会收尾并记录，之后可以用同一条 `go` 命令继续 |
| 看开发用量和剩余额度 | `hb-host status` |

计划冻结后，不能用 `hb-host limits` 直接改预算。普通 Harbor 项目在考试开始前需要追加开发额度时，先确认进程已停止，只调高 `project.toml` 中已有的开发上限，重新预览并批准计划。编号实验续跑不能追加额度。

## 给开发 agent 参考资料

开发 Agent 在沙盒里不能上网。可以在确认计划前把工具手册、文件格式说明、团队的排障笔记等列在 `project.toml` 里，供它只读查阅：

```toml
# project.toml
[materials]
paths = ["materials", "/data/docs/signoff-rules"]
```

两条限制：

- **计划冻结后不能再加材料。** 这样才能说清楚结果是在哪些材料下得到的。
- **不能包含考试题的任何信息。** 材料文件夹不能和题目文件夹、共享题库、`scenario/`、`state/`、`task-check/` 重叠，这一点工具会检查。工具检查不了的是内容：写材料的人不应该看过考试题和考试结果。

放什么最有用：

- 输入输出文件的字段说明、单位、常见的坑；
- 你的程序或工具的用法、报错的含义、扩展接口；
- 这类任务里人会怎么做的经验。

练习题的参考答案默认不给开发 agent；要不要作为材料提供由你决定。考试题的任何内容都不能放。

## 预算和时限

所有限额都在 `project.toml` 里：

| 设置 | 限制的是什么 |
|---|---|
| `[solver] hours_per_task` | 一次做题从启动容器到收卷的总时间。第一次构建题目镜像的时间也算在内 |
| `[limits] run_budget` | 一次做题的模型用量，例如 `{ requests = 200 }` 或 `{ requests = 200, total_tokens = 5000000 }` |
| `[developer] hours` | 整个开发阶段的总时间 |
| `[developer] requests` | 整个开发阶段的模型请求总数。开发 agent 自己的请求和它发起的试跑里的请求都算；接入检查、基线、交付检查和考试不算 |
| `[limits] score_seconds` | 一次判卷的时间 |
| `[limits] parallel_runs` | 同时进行几个运行 |

怎么定：

- **先预热镜像。** 正式运行前先跑一次 `hb-host tasks check --run`，题目镜像就构建并缓存好了，不会占用做题的时限。
- **看 `setup` 的输出。** 它会打印每次做题实际能用多少秒、考试最多要跑多少次、按时限算最长多少小时。
- **请求数不等于费用。** 每次请求的 token 数可能相差很大。`research-v2` 要只按时间限制开发，保留 `hours` 并删除模板中的 `requests`。单次做题另看 `run_budget`，设为 `{}` 才不限制单次用量。用 `hb-host plan` 分别核对。
- **第一次用新题集先设小一点。** 看过这次的记录和花费，再决定下一轮给多少时间和请求。

预算用完时，新的模型请求和新的运行会被拒绝，已有的记录不受影响。

## 一步步手动执行

`go` 做的每一步都有对应的命令。排查问题或想在某一步之后停下来检查时可以单独用：

```sh
hb-host check --task <一道练习题>     # 接入检查
hb-host baseline                      # 原始外挂做一遍练习题
hb-host develop                       # 开一次开发会话，前台运行到会话结束
hb-host deliver                       # 对最后提名的版本做交付检查
hb-host exam                          # 考试
hb-host report                        # 报告
```

各步的说明：

- **`check`** 真的启动一次做题并判卷，会花少量模型额度。它逐项打印 `ok` 或 `FAILED`，最后给出记录所在的文件夹。失败就先解决，不要跳过。
- **`baseline`** 可以用 `--task` 只跑某几道题，用 `--repeats N` 每题跑多次。
- **`develop`** 一次调用是一次会话。会话结束时没交付的话，再运行一次就接着做。想放后台：`nohup hb-host develop > develop.log 2>&1 &`。
- **`deliver`** 默认把提名的版本放进全新的环境，在一道练习题上试跑一次。原生场景也可以事先指定只检查交付文件。选择 `research-v2` 本身不会跳过试跑。两种检查都不要求提分。
- **`exam`** 开始之后，这个状态文件夹不能再开发和交付。考试中断了可以重新运行 `hb-host exam` 接着考；`hb-host exam --close` 是按现状结束考试。

## 在上一轮的结果上再做一轮 {#next-round}

想换一个模型、加新的材料或新的题再优化一次，用上一轮导出的外挂作为起点：

```sh
hb-host export ../round1-export          # 在上一轮的项目里
```

```toml
# 新项目的 project.toml
[solver]
harness = "../round1-export/harness"
```

新的一轮要用新的项目文件夹。上一轮的考试题已经用过了，不要把它们的内容或考试结果放进新一轮的材料里；理想情况下新一轮换一批考试题。
