# 实战一：10 分钟跑通内置 Agent

本教程带你完全**零代码**走通一次完整闭环：用内置的 `tiny` 示例项目，体验如何创建项目、体检模型连通性、启动后台自动打磨、在独立考题上盲测对比，并导出成品外挂。

## 前置准备

开始前，请先完成[安装与单机初始化](/guide/installation)，确认以下四件事已就绪：

- 本机已安装 `hb-host`，且运行在配备 Docker（当前用户可读写 `/var/run/docker.sock`）和 Harbor `0.24.x` 的 Linux / WSL2 环境。
- 至少预装了 `dsh` 和 `claude-code`（示例默认由 `dsh` 做题、`claude-code` 做开发教练）。
- 全局 `~/.config/harness-builder/site.toml` 已配置好上游服务地址和产品路径。
- 当前终端已导出模型密钥，例如 `export HB_UPSTREAM_KEY="sk-your-key-here"`。

## Step 1：创建示例项目

运行 `hb-host new demo --example tiny` 创建一个自包含的入门工作区：

<TerminalBlock
  title="hb-host new"
  badge="Step 1"
  command="hb-host new demo --example tiny"
  output="project: /path/to/demo\nsite:    ~/.config/harness-builder/site.toml (found; the project uses it)\nnext:    cd demo; fill in project.toml, then run hb-host doctor and hb-host setup"
/>

命令会在当前目录下生成干净的 `demo/` 目录（如果机器上尚未配置全局 `site.toml`，命令还会贴心额外生成一份 `demo/site.toml` 模板）：

```text
demo/
├── project.toml               # 项目配置（预设 tiny 示例划分与默认预算）
├── materials/                 # 专家经验材料空目录
├── README.md                  # tiny 示例说明
└── tasks/
    ├── example-practice/      # 公开练习题：把 17 和 8 相加并写入 /work/answer
    └── example-exam/          # 隔离考题：将 cherry, apple, banana 按字母排序写入 /work/answer
```

## Step 2：填写 `project.toml` 中的模型名

进入 `demo/` 目录打开 `project.toml`。除了两个带 `<...>` 尖括号的占位符外，其余字段都已配好可直接沿用（`hb-host doctor` 与 `hb-host setup` 会拦截未替换的 `<...>` 占位符）：

```toml
[solver]
product = "dsh"
model = "claude-sonnet-4-5"    # 把默认占位符替换为你的做题模型名
hours_per_task = 2
settings = { reasoning_effort = "high" }

[developer]
product = "claude-code"
model = "claude-sonnet-4-5"    # 替换为你的开发教练模型名（可与做题模型相同或不同）
hours = 24
requests = 6000
```

::: tip 关于单题时限的小细节
示例自带两道小练习题的 `task.toml` 里都写了 `[agent] timeout_sec = 120`。虽然项目配置写了 `hours_per_task = 2`（7200 秒），实际单次做题时限会取 `min(task_timeout, run_seconds - reserve_seconds)`，即每道题最多跑 120 秒，因此 `setup` 时会主动打印提醒，不用担心真等两小时。
:::

## Step 3：离线查题、真请求体检与组装场景

先用秒级离线检查确认两道示例题本身没有格式问题，再跑一次带 `--model` 的真实连通体检（会发一次极小探测请求校验上游和密钥）：

<TerminalBlock
  title="hb-host tasks check"
  badge="Step 3 · 离线查题"
  command="cd demo && hb-host tasks check"
  output="ok       practice  example-practice\nok       exam      example-exam\n2 tasks, 0 with problems"
/>

<TerminalBlock
  title="hb-host doctor --model"
  badge="Step 3 · 连通体检"
  command="hb-host doctor --model"
  output="site file: ~/.config/harness-builder/site.toml\nok  docker\nok  docker socket (/var/run/docker.sock)\nok  harbor (harbor, 0.24.0)\nok  model key $HB_UPSTREAM_KEY\nok  model service address\nok  project.toml\nok  product dsh (~/.local/share/hb-products/dsh)\nok  product claude-code (~/.local/share/hb-products/claude-code)\nok  model claude-sonnet-4-5 (solver, developer)"
/>

接着执行 `hb-host setup`，锁定练习题与考题划分、把 `tasks/` 组装进隔离目录 `scenario/` 并输出时间预算估算：

<TerminalBlock
  title="hb-host setup"
  badge="Step 3 · 组装场景"
  command="hb-host setup"
  output="site:     ~/.config/harness-builder/site.toml\nscenario: /path/to/demo/scenario (new)\nstate:    /path/to/demo/state\ntasks:    1 practice, 1 exam\ntime:     each run gives the solver at most 7180 s (7200 s - 20 s reserve); 2 of 2 tasks set a shorter limit of their own (task.toml [agent] timeout_sec): example-exam 120 s, example-practice 120 s\nexam:     2 objects (delivered, baseline) x 1 exam tasks x 1 repeats = 2 runs\n          with up to 1 reruns of each invalid run: at most 4 runs,\n          at most 12.0 hours by the time limits one run at a time (7200 s run + 1800 s score + 1800 s invalid check each;\n          parallel_runs = 1); the exam may be held 1 time(s)\nnext:     hb-host check"
/>

## Step 4：一条命令后台跑通闭环并监控进度

不需要依次手动敲 `check`、`baseline`、`develop`、`deliver`、`exam`、`report`。直接用 `hb-host go --exam --detach` 在后台拉起全流程调度器（`--exam` 表示交付通过后自动进行一次隔离盲测考试；`--detach` 表示脱离终端后台运行）：

<TerminalBlock
  title="hb-host go --exam --detach"
  badge="Step 4 · 后台运行"
  command="hb-host go --exam --detach"
  output="go:     started in background (pid 12345, target=exam)\nlog:    /path/to/demo/state/go.log"
/>

你可以随时用 `tail -f state/go.log` 看实时日志，或用 `hb-host status` 查看当前阶段、时间和请求消耗。以下为运行中与运行结束后的典型输出格式：

<TerminalBlock
  title="hb-host status（运行中示例）"
  badge="实时监控"
  command="hb-host status"
  output="in use:      development session (pid 12346)\ngo:          running (pid 12345)\ndevelopment: 1 session(s), time 2m / 24h 0m, requests 18 / 6000\n             2 run(s) (1 baseline), 2 version(s) saved, last designated: none\ndelivery:    none\nexams:       none"
/>

当 `go --exam` 完成全部阶段后，`hb-host status` 的 `in use` 会变为 `no`，并展示交付版本与最终考试统计：

<TerminalBlock
  title="hb-host status（完成态示例）"
  badge="闭环完成"
  command="hb-host status"
  output="in use:      no\ndevelopment: 1 session(s), time 4m / 24h 0m, requests 24 / 6000\n             3 run(s) (1 baseline), 2 version(s) saved, last designated: v1\ndelivery:    1 check(s)\n  v1: passed\n  accepted: v1 (a1b2c3d4e5f6)\nexam x0001 (finished):\n  delivered: agg=1, counted=1, no_score=0, empty=0\n  baseline: agg=1, counted=1, no_score=0, empty=0"
/>

## Step 5：查看中文对比汇总表与网页快照

运行 `hb-host report` 生成并打印中文盲测报告（同时写入 `state/report/report.md` 和 `state/report/report.json`）。报告下方 `## 详细记录` 各小节中数字后的 `[#序号]` 都对应总账本 `state/ledger/ledger.jsonl` 中的可追溯记录（顶部的 `## 对比汇总` 表格本身保持简洁数字，不带 `[#序号]`）：

<TerminalBlock
  title="hb-host report（示例输出）"
  badge="Step 5 · 盲测对比"
  command="hb-host report"
  output="# 报告\n\n生成时间（UTC）：2026-12-08T03:20:00+00:00。各项数字后的 `[#序号]` 表示它在总账本中的记录序号。\n\n## 对比汇总\n\n| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | example-exam | 耗时 | 请求数 | Token |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n| delivered | v1 | 允许 | 1.0 | 0 | 1.0 | 18.4s | 2 | 3420 |\n| baseline | v0 | 允许 | 1.0 | — | 1.0 | 21.6s | 3 | 4180 |\n\nhb-host: written to /path/to/demo/state/report/report.md and /path/to/demo/state/report/report.json"
/>

如果你想更直观地翻看每版外挂改了哪些文件（带相邻版本 Diff 对比）、查看开发教练每轮做了什么，运行 `hb-host view` 生成单文件交互网页快照（只读操作，运行过程中也能随时生成）：

<TerminalBlock
  title="hb-host view"
  badge="网页快照"
  command="hb-host view"
  output="/path/to/demo/hb-view.html"
/>

在浏览器里打开 `hb-view.html`，可以一站式浏览 **现在**、**版本**（含 `MANIFEST.md` 与版本 Diff）、**练习题**、**考试**、**花费** 和 **去哪里看** 六大板块。

## Step 6：导出成品外挂用于生产或下一轮接力

最后用 `hb-host export` 校验账本哈希链并把通过验收的外挂复制到一个全新可写目录：

<TerminalBlock
  title="hb-host export"
  badge="Step 6 · 导出投产"
  command="hb-host export ./exported-harness"
  output="exported v1 (hash a1b2c3d4e5f6, 3 file(s))\nharness: /path/to/demo/exported-harness/harness\nreadme:  /path/to/demo/exported-harness/README.md\nnext:    set [solver] harness in the next project's project.toml, or see README.md"
/>

导出的 `./exported-harness/README.md` 会完整记录版本哈希、来源模型/产品以及单跑测试所需的环境变量说明；如果想继续优化，只需在下一个新项目的 `project.toml` 里添上 `[solver] harness = "../demo/exported-harness/harness"` 即可接力起跑。

恭喜！你已经完整跑通了 `harness-builder`。接下来可以继续看[实战二：5 步接入最简自研脚本（helloworld）](/tutorials/hello-world)，用 35 行 Python 脚本快速上手自研程序接入；需要多轮工具扩展和自制业务题时，再进阶阅读[实战三：芯片签核多轮工具实战](/tutorials/custom-app)。
