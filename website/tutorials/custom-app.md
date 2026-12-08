# 实战三：芯片签核多轮工具实战（自研程序 + 自制业务题）

::: tip 第一次接入自研脚本？可以先看更轻量的实战二
如果你只想先用 **1 个 ~35 行的 Python 脚本 + 内置 `tiny` 题** 5 步跑通自研程序接入与 `0 分 → 1 分` 自动优化，推荐先看[实战二：5 步接入最简自研脚本（helloworld）](./hello-world)，再回到本篇学习多轮工具与自制业务题。
:::

很多团队并不只是调 `claude-code` 或 `dsh` 这类通用编程 Agent，而是手头已经有一套**自研大模型业务脚本**。本篇以一个真实的芯片签核（IC Signoff）自研脚本 `signoff-bot` 为例，带你从零走完：

1. 理解自研程序为什么初始版 `v0` 只拿 0 分；
2. 用 3 个小文件（`product.json`、`launch.py`、`harness/`）写好适配器并注册到 `site.toml`；
3. 用 `hb-host tasks new` 与 `tasks check --run --wrong` 制作并校验 5 道签核业务题；
4. 用 `hb-host go --exam --detach` 自动把 `harness/` 进化提分、查看盲测对比并导出投产。

## 场景介绍：560 行纯标准库 `signoff-bot` 为何初版拿 0 分

`signoff-bot` 是一个轻量级纯 Python 3.12 标准库命令行程序（13 行入口脚本 `bin/signoff-bot` + 566 行核心模块 `lib/signoff_bot.py`，零第三方依赖）。它的工作方式贴近真实工程脚本：

- 从标准输入读取任务描述，调用 Anthropic `/v1/messages` 接口（内建绕过环境变量代理的 `urllib` 请求与 SSE 流式解析）；
- 解析模型输出中的 `<write_file path="...">...</write_file>` 代码块并安全写入 `--workdir`（禁止绝对路径与 `..` 逃逸）；
- 支持通过 `--config-dir` 加载外挂目录，包含 `system_prompt.txt`、`config.json` 以及可选扩展插件 `plugin.py`（提供 `build_context`、`get_tools`、`post_check` 三个钩子）。

然而直接拿初版外挂 `v0` 去跑芯片签核任务，**得分是 0 分**。从源码可以定位到两个致命短板：

1. **`scan_recursive = false` 看不到子目录报表**
   `v0` 的 `config.json` 里写着 `"scan_recursive": false`。当工作目录按芯片工程规范组织时，顶层只有 `spec.json` 或 `release.json`，真正的时序、功耗和 DRC 数据全在子目录里（如 `corners/*.rpt`、`blocks/*.csv`、`reports/drc_raw.log`）。`scan_workspace_files()` 在未开启递归时只扫顶层普通文件，模型甚至不知道这些报表存在。
2. **缺少 `plugin.py` 导致退化为单轮盲猜**
   虽然 `v0` 的 `config.json` 写着 `"max_turns": 8`，但 `signoff_bot.py` 的轮次控制逻辑是：
   `effective_max_turns = int(config["max_turns"]) if (has_tools or has_post_check) else 1`。
   由于 `v0` 没有提供 `plugin.py`，既没有 `run_python` 等工具来做精确的单位换算（`ns`↔`ps`、`uW`↔`mW`、`V`↔`mV`）和温漂折算，也没有 `post_check` 在落盘后校验 JSON Schema、字段类型和枚举值触发自修复，整个流程被折叠成 **1 轮硬写**，必然算错或格式不合要求。

好消息是：这两个短板**全都在外挂层（`config.json` 和 `plugin.py`）**，根本不需要修改产品主程序 `signoff_bot.py` 的一行代码！

## Step 1：用 3 样东西写好 `adapter` 并注册进 `site.toml`

把自研程序打包成一个只读运行时目录 `signoff-bot-runtime/`，再新建一个轻量的适配器目录 `signoff-bot-adapter/`：

```text
signoff-bot-runtime/          # 自研程序运行包（挂载到容器 /opt/hb/product）
├── bin/signoff-bot           # 0755 可执行入口
└── lib/signoff_bot.py        # ~560 行纯标准库实现

signoff-bot-adapter/          # 3 个核心适配项
├── product.json              # 产品契约（入口、API 协议、固定参数）
├── launch.py                 # 启动包装器（强执 /opt/hb/fixed.json 固定参数）
└── harness/                  # 初始外挂 v0
    ├── start                 # 0755 可执行入口：exec python3 -B /opt/hb/launch.py
    ├── MANIFEST.md           # 给开发教练看的外挂说明书（钩子与可改文件）
    ├── config.json           # {"scan_recursive": false, "max_file_chars": 1500, "max_turns": 8}
    └── system_prompt.txt     # 初始提示词
```

### 1. `product.json`：声明接口协议与固定参数

`signoff-bot` 仅作为**做题选手（Solver）**使用，不提供 `developer` 字段（开发教练直接复用内置的 `claude-code`、`dsh` 或 `codex`）：

```json
{
  "name": "signoff-bot",
  "launcher": "launch.py",
  "harness": "harness",
  "api": "messages",
  "version_command": ["/opt/hb/product/bin/signoff-bot", "--version"],
  "settings": {
    "max_output_tokens": {
      "type": "positive_integer",
      "request_path": "max_tokens"
    }
  }
}
```

### 2. `launch.py`：防篡改的启动桥接器

`hb-host setup` 会把 `launch.py` 以只读方式挂载到容器 `/opt/hb/launch.py`。它必须严格从 `/opt/hb/fixed.json` 读取 `model` 与 `settings`，忽略任何来自 `harness/start` 的 CLI 参数，并从环境变量 `HB_MODEL_URL` / `HB_MODEL_KEY` 读取本地网关凭据，最后用 `os.execve` 拉起 `/opt/hb/product/bin/signoff-bot`：

```python
fixed = json.loads(Path("/opt/hb/fixed.json").read_bytes())
model = fixed["model"]
max_tokens = validate_settings(fixed.get("settings", {}))  # 默认 4096，严格校验正整数
base_url = os.environ["HB_MODEL_URL"].strip()
api_key = os.environ["HB_MODEL_KEY"].strip()
harness = Path(os.environ.get("HB_HARNESS", "/opt/hb-harness")).resolve(strict=True)
log_dir = Path(os.environ.get("HB_LOGS", "/logs/agent/hb")) / "signoff-bot"
log_dir.mkdir(parents=True, exist_ok=True)
os.execve("/opt/hb/product/bin/signoff-bot", [
    "/opt/hb/product/bin/signoff-bot",
    "--model", model, "--base-url", base_url, "--api-key", api_key,
    "--max-tokens", str(max_tokens), "--config-dir", str(harness),
    "--workdir", os.getcwd(), "--log-dir", str(log_dir),
], dict(os.environ))
```

### 3. `harness/start` 与 `MANIFEST.md`

`harness/start`（`chmod +x`）只需两行，而 `MANIFEST.md` 用纯文本向开发教练交代清 `config.json`、`system_prompt.txt` 以及可选 `plugin.py`（`build_context`、`get_tools`、`post_check`）的精确签名与不可篡改契约：

```sh
#!/bin/sh
exec python3 -B /opt/hb/launch.py
```

最后在 `~/.config/harness-builder/site.toml` 中注册这个自研产品：

```toml
[products.signoff-bot]
path    = "/path/to/signoff-bot-runtime"
adapter = "/path/to/signoff-bot-adapter"
```

## Step 2：用 `hb-host tasks new` 与 `--wrong` 制作并校验签核题目

在业务项目目录 `~/hb-signoff-demo` 下准备 `project.toml`，把 5 道芯片签核任务拆成 3 道公开练习题 + 2 道隔离盲测考题（同时开启 `without_model = true`，检验脱离模型仅靠外挂硬脚本能拿几分）：

```toml
name = "signoff-proj"
state = "state"

[tasks]
path = "tasks"
practice = ["timing-slack-audit", "power-rail-budget", "drc-waiver-triage"]
exam = ["ir-drop-hotspot-exam", "clock-skew-matrix-exam"]

[materials]
paths = ["materials"]

[solver]
product = "signoff-bot"
model = "<你的模型名>"
hours_per_task = 0.25
settings = { max_output_tokens = 4096 }

[developer]
product = "claude-code"
model = "<你的模型名>"
hours = 0.75
requests = 200

[limits]
score_seconds = 180
enter_seconds = 180
parallel_runs = 1
run_budget = { requests = 10 }

[exam]
repeats = 1
aggregate = "mean"
failure_score = 0
invalid_reruns = 1
uses = 1
without_model = true
```

先用 `hb-host tasks new` 生成题型骨架（这里先演示一个未写完的草稿题目 `scratch-case`），并按命令最后一行 `next:` 的提示把 `"scratch-case"` 临时加入 `project.toml` 的 `[tasks] practice` 列表，运行 `hb-host tasks check scratch-case` 可以看到它会第一时间揪出空的 `instruction.md`（演示后记得从 `practice` 和 `tasks/` 中清理掉这个草稿目录）：

<TerminalBlock
  title="hb-host tasks new"
  badge="Step 2 · 脚手架"
  command="hb-host tasks new scratch-case"
  output='task scratch-case: /path/to/hb-signoff-demo/tasks/scratch-case\nfiles:\n  instruction.md          task prompt (empty: fill before tasks check)\n  task.toml               schema_version, artifacts, workdir\n  environment/Dockerfile  container image & public inputs\n  solution/solve.sh       reference solution (mode 0755)\n  tests/test.sh           verifier writing /logs/verifier/reward.txt (mode 0755)\nnext:    add "scratch-case" to project.toml [tasks], fill the files, then run hb-host tasks check,\n         hb-host setup, and hb-host tasks check --run scratch-case --wrong DIR'
/>

<TerminalBlock
  title="hb-host tasks check scratch-case（临时加入 practice 后）"
  badge="Step 2 · 静态拦错"
  command="hb-host tasks check scratch-case"
  output="PROBLEM  practice  scratch-case  instruction.md is empty\n1 tasks, 1 with problems"
/>

填好 5 道正式签核任务（每道题均将输入放在 `/work` 子目录、要求输出合法 `/work/signoff.json`）：

| 划分 | 题目 ID | 核心考察内容与数据目录 |
|---|---|---|
| 练习题 | `timing-slack-audit` | `/work/spec.json` + `/work/corners/{ff_m40c,ss_125c,tt_25c}.rpt`（`ns`/`ps` 混排，15 条路径） |
| 练习题 | `power-rail-budget` | `/work/spec.json`（含 `leakage_temp_derate = 1.25`）+ `/work/blocks/*.csv`（`mW`/`uW` 单位换算） |
| 练习题 | `drc-waiver-triage` | `/work/release.json` + `/work/reports/drc_raw.log` + `/work/waivers/approved.json`（豁免过期分拣） |
| 隔离考题 🔒 | `ir-drop-hotspot-exam` | `/work/spec.json` + `/work/domains/{vdd_ana,vdd_core}.csv`（`V`/`mV` 压降百分比审计） |
| 隔离考题 🔒 | `clock-skew-matrix-exam` | `/work/spec.json` + `/work/modes/{func,scan}.rpt`（多模式时钟偏斜检查） |

写完题目并准备好一份典型算错的对照产物 `samples/timing-slack-audit-wrong/artifacts/work/signoff.json`（例如只读了 1 个 corner、把负裕量算成正值），先后运行 `hb-host doctor --model`、`hb-host setup` 锁定场景，再运行五步真容器校验 `hb-host tasks check --run`：

<TerminalBlock
  title="hb-host tasks check --run --wrong"
  badge="Step 2 · 五步验题"
  command="hb-host tasks check --run timing-slack-audit --wrong samples/timing-slack-audit-wrong"
  output="results: /path/to/hb-signoff-demo/task-check/20261208T035500Z\nok       practice  timing-slack-audit  reference 1  nop 0  replay 1  wrong 0  product ok\n1 tasks, 0 with problems; details in /path/to/hb-signoff-demo/task-check/20261208T035500Z"
/>

看到 `reference 1  nop 0  replay 1  wrong 0  product ok`，就能百分之百确定：标准答案满分、空跑零分、仅靠产物重判也能得满分、错解被精准拦成零分，且容器里 `signoff-bot --version` 正常运行。

## Step 3：无人值守打磨 `v0 → vN`、查看盲测对比与导出复用

> **说明**：前面 `signoff-bot` 源码机制、5 道签核题目及 `tasks check --run --wrong` 校验均对应真实套件与实测通过的本地校验；下方 `go` / `status` / `report` / `export` 终端回显为基于 `hb-host` 格式的**预期示例输出（Illustrative Example）**，展示联网跑真实大模型时的完整反馈形态。

启动后台闭环：

<TerminalBlock
  title="hb-host go --exam --detach"
  badge="预期示例输出"
  command="hb-host go --exam --detach"
  output="go:     started in background (pid 24108, target=exam)\nlog:    /path/to/hb-signoff-demo/state/go.log"
/>

在断网开发沙盒里，`claude-code` 会读取 `MANIFEST.md` 和 `v0` 在 3 道练习题上的失败日志，很快发现两个根因并自己动手迭代外挂：
- 把 `config.json` 的 `"scan_recursive"` 改为 `true`；
- 编写 `plugin.py` 注册 `run_python` 工具做精确单位换算与 CSV/日志解析，同时实现 `post_check` 在落盘后校验 `/work/signoff.json` 字段与类型，不合格就打回让模型原地修正；
- 通过 `hb run` / `hb score` 在练习题上试跑确认稳定满分后，调用 `hb deliver` 冻结版本（如 `v3`）。

随后 `hb-host` 自动在两道从未见过的隔离考题（`ir-drop-hotspot-exam`、`clock-skew-matrix-exam`）上同条件运行基线 `v0`、交付版 `v3` 以及无模型对照 `delivered-without-model`：

<TerminalBlock
  title="hb-host report"
  badge="预期示例输出"
  command="hb-host report"
  output="# 报告\n\n生成时间（UTC）：2026-12-08T04:10:00+00:00。各项数字后的 `[#序号]` 表示它在总账本中的记录序号。\n\n## 对比汇总\n\n| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | ir-drop-hotspot-exam | clock-skew-matrix-exam | 耗时 | 请求数 | Token |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n| delivered | v3 | 允许 | 1.0 | +1.0 | 1.0 | 1.0 | 26.2s | 6 | 14820 |\n| baseline | v0 | 允许 | 0 | — | 0 | 0 | 7.4s | 2 | 3190 |\n| delivered-without-model | v3 | 禁用 | 0 | 0 | 0 | 0 | 2.1s | 0 | 0 |\n\nhb-host: written to /path/to/hb-signoff-demo/state/report/report.md and /path/to/hb-signoff-demo/state/report/report.json"
/>

注意第三行 `delivered-without-model` 为 `0` 分——这证明提分不是因为外挂把考题答案硬编码进脚本，而是模型结合外挂提供的递归扫描、Python 计算工具和自检闭环真正学会了解决新签核任务！

最后导出成品外挂并带回生产环境：

<TerminalBlock
  title="hb-host export"
  badge="预期示例输出"
  command="hb-host export ./exported-signoff-harness"
  output="exported v3 (hash 8c4e19b02f11, 5 file(s))\nharness: /path/to/hb-signoff-demo/exported-signoff-harness/harness\nreadme:  /path/to/hb-signoff-demo/exported-signoff-harness/README.md\nnext:    set [solver] harness in the next project's project.toml, or see README.md"
/>

::: tip 如何把导出的外挂接回生产脚本？
你不需要改动生产调用入口，只需在生产环境把 `signoff-bot` 的 `--config-dir` 参数指向导出的 `./exported-signoff-harness/harness`（或在后续优化项目的 `project.toml` 中设置 `[solver] harness = "../exported-signoff-harness/harness"`），即可立即享受经过隔离盲测验证的进化版外挂。
:::
