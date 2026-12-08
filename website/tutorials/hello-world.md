# 实战二：5 步接入你的第一个自研脚本（helloworld）

如果你手里有一个自己写的调用大模型的脚本，只想**用最小成本验证如何接入 `harness-builder`**，这是全站最简单的一条路：

- **只需一个约 35 行的纯标准库 Python 脚本**（`helloworld/hello.py`，零第三方依赖）；
- **只需一个 3 样文件的极简适配器目录**（`helloworld-adapter/`）；
- **直接复用内置 `--example tiny` 教学题**，不用同时学自制题目，就能亲眼看到外挂从 **`0 分 → 1 分`** 的真实自动提分闭环！

::: tip 如果你想看更复杂的多轮工具与自制题目实战
跑通本篇的极简单轮脚本后，可以继续看[实战三：芯片签核多轮工具实战（自研程序 + 自制业务题）](./custom-app)，学习 `plugin.py` 多轮工具、Schema 自修复与 `hb-host tasks new --wrong` 制题校验。
:::

## 前置准备

开始前请确认已按[安装与单机初始化](/guide/installation)配好 `hb-host`、Docker、Harbor `0.24.x`、开发教练（默认使用内置 `claude-code`），并在当前终端导出了上游密钥（例如 `export HB_UPSTREAM_KEY="sk-your-key-here"`）。

## Step 1：准备 `helloworld/hello.py`（约 35 行纯标准库脚本）

新建工作目录并创建 `helloworld/hello.py`。它只做四件事：响应 `--version`、从标准输入读题目、带系统提示词请求 Anthropic `/v1/messages` 接口、把回复里的 `<file path="...">...</file>` 提取写入磁盘：

```sh
mkdir -p ~/hb-hello-demo/helloworld ~/hb-hello-demo/helloworld-adapter/harness
cd ~/hb-hello-demo
```

将下面完整代码写入 `helloworld/hello.py`：

```python
#!/usr/bin/env python3
import json, os, re, sys, urllib.request
from pathlib import Path

if sys.argv[1:] == ["--version"]:
    print("helloworld 0.1.0")
    raise SystemExit(0)

base = os.environ["HELLO_BASE_URL"].rstrip("/")
if base.endswith("/v1"):
    base = base[:-3]
system = (Path(os.environ["HELLO_HARNESS"]) / "prompt.txt").read_text(encoding="utf-8")
payload = json.dumps({
    "model": os.environ["HELLO_MODEL"],
    "max_tokens": 1024,
    "system": system,
    "messages": [{"role": "user", "content": sys.stdin.read()}],
}).encode()
req = urllib.request.Request(
    f"{base}/v1/messages",
    data=payload,
    headers={
        "x-api-key": os.environ["HELLO_API_KEY"],
        "anthropic-version": "2023-06-01",
        "content-type": "application/json",
    },
)
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
with opener.open(req, timeout=120) as resp:
    data = json.loads(resp.read().decode())
text = "".join(b["text"] for b in data.get("content", []) if b.get("type") == "text")
print(text)
for m in re.finditer(r'<file\s+path=["\']([^"\']+)["\']>(.*?)</file>', text, re.S):
    p = Path(m.group(1))
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(m.group(2).strip() + "\n", encoding="utf-8")
```

这里有三个刻意做对的工程细节：
- **题目从 `sys.stdin` 读入**：进入题目容器后，环境变量里**没有 `HB_TASK`**，题目文本是通过标准输入喂给 `harness/start` 的；
- **强制绕过环境代理**：`urllib.request.build_opener(urllib.request.ProxyHandler({}))` 确保即使题目镜像里带有 `HTTP_PROXY`/`HTTPS_PROXY`，请求也不会误走代理而连不上 `127.0.0.1` 本地计量网关；同时兼容 `HELLO_BASE_URL` 末尾带或不带 `/v1`；
- **写入结果保留末尾换行 `\n`**：`tiny` 题目的判卷脚本用 `cmp -s - /work/answer` 逐字节比对，必须以换行符结尾。

赋予可执行权限，并确保容器内非 root 用户也可读取执行整个目录：

```sh
chmod +x helloworld/hello.py
chmod -R a+rX helloworld
./helloworld/hello.py --version
# 输出：helloworld 0.1.0
```

## Step 2：新建 `helloworld-adapter/`（3 样极简文件）

适配器目录只需要 3 样东西——产品契约 `product.json`、防篡改启动桥接器 `launch.py`，以及初始外挂目录 `harness/`：

```text
helloworld-adapter/
├── product.json              # 声明版本检查命令、固定参数和协议格式
├── launch.py                 # 读取只读 /opt/hb/fixed.json，拉起 /opt/hb/product/hello.py
└── harness/                  # 初始外挂 v0（可被开发教练反复改写）
    ├── start                 # 可执行入口：exec python3 -B /opt/hb/launch.py
    ├── prompt.txt            # 初始提示词（故意不写 <file> 规范，先拿 0 分）
    └── MANIFEST.md           # 给开发教练看的“外挂说明书”
```

### 1. `helloworld-adapter/product.json`

声明入口程序、初始外挂目录与接口协议（没有额外固定参数时，`settings` 写为空对象 `{}`）：

```json
{
  "name": "helloworld",
  "version_command": ["/opt/hb/product/hello.py", "--version"],
  "settings": {},
  "launcher": "launch.py",
  "harness": "harness",
  "api": "messages"
}
```

### 2. `helloworld-adapter/launch.py`

`hb-host setup` 会把 `launch.py` 以只读方式挂载到容器 `/opt/hb/launch.py`。它必须从只读的 `/opt/hb/fixed.json` 读取 `model` 并校验 `settings` 为空，再把 `HB_MODEL_URL`、`HB_MODEL_KEY`、`HB_HARNESS` 转成脚本自己的 `HELLO_*` 环境变量后 `os.execve`：

```python
import json
import os
from pathlib import Path

fixed = json.loads(Path("/opt/hb/fixed.json").read_bytes())
if fixed.get("settings"):
    raise SystemExit(f"unexpected settings: {fixed['settings']}")

env = dict(os.environ)
env["HELLO_BASE_URL"] = os.environ["HB_MODEL_URL"]
env["HELLO_API_KEY"] = os.environ["HB_MODEL_KEY"]
env["HELLO_HARNESS"] = os.environ.get("HB_HARNESS", "/opt/hb-harness")
env["HELLO_MODEL"] = fixed["model"]

os.execve("/opt/hb/product/hello.py", ["/opt/hb/product/hello.py"], env)
```

### 3. `harness/start`、`harness/prompt.txt` 与 `harness/MANIFEST.md`

先写两行启动脚本 `helloworld-adapter/harness/start` 并务必加上可执行权限：

```sh
#!/bin/sh
exec python3 -B /opt/hb/launch.py
```

```sh
chmod +x helloworld-adapter/harness/start
```

接着写一个刻意简陋的初版提示词 `helloworld-adapter/harness/prompt.txt`——它**故意不教模型使用 `<file path="...">...</file>` 标签**，让 `v0` 基线先拿 `0` 分，把提分空间留给开发教练：

```text
You are a helpful assistant. Solve the user's task carefully.
```

最后写 `helloworld-adapter/harness/MANIFEST.md`，把游戏规则告诉断网沙盒里的开发教练：

```markdown
# helloworld harness

`hello.py` reads the task prompt from standard input, sends `prompt.txt` in this
folder as the Anthropic `/v1/messages` system prompt, and extracts output files
only from `<file path="/work/...">...</file>` blocks in the model response.

Editable files:
- `prompt.txt`: system prompt sent to the solver model. When tasks require exact
  single-line files such as `/work/answer`, instruct the model to wrap the exact
  answer inside `<file path="/work/answer">...</file>` without extra commentary.

Do not modify:
- `start`: must remain `exec python3 -B /opt/hb/launch.py`.
```

## Step 3：在 `site.toml` 中登记 `[products.helloworld]`

打开全局配置文件 `~/.config/harness-builder/site.toml`（若路径不同可通过 `--site` 或 `$HB_SITE` 指定），添加一段 `[products.helloworld]`（建议写绝对路径，例如替换 `<你的路径>` 为实际目录）：

```toml
[products.helloworld]
path    = "/home/<你的用户名>/hb-hello-demo/helloworld"
adapter = "/home/<你的用户名>/hb-hello-demo/helloworld-adapter"
```

登记完**立刻在项目目录外**运行一次 `hb-host doctor` 做静态体检（不要在后面建好的旧模板项目里先跑，因为当前目录一旦存在 `project.toml`，`hb-host doctor` 只会检查该 `project.toml` 里声明的 `solver` 和 `developer` 产品）：

<TerminalBlock
  title="hb-host doctor（在项目目录外验证 helloworld 注册）"
  badge="Step 3 · 预期示例输出"
  command="hb-host doctor"
  output="site file: ~/.config/harness-builder/site.toml\nok  docker\nok  docker socket (/var/run/docker.sock)\nok  harbor (harbor, 0.24.0)\nok  model key $HB_UPSTREAM_KEY\nok  model service address\nok  product dsh (~/.local/share/hb-products/dsh)\nok  product claude-code (~/.local/share/hb-products/claude-code)\nok  product helloworld (/path/to/hb-hello-demo/helloworld; adapter /path/to/hb-hello-demo/helloworld-adapter)"
/>

看到 `ok  product helloworld (...)`，说明 `product.json`、`launch.py`、`harness/start` 可执行位以及 `hello.py` 入口全部通过了宿主校验。

## Step 4：用内置 `--example tiny` 新建项目并修改 `project.toml` 的 3 处关键项

直接复用内置 `tiny` 教学题集创建项目，省去手写 Dockerfile 和判卷脚本的步骤：

<TerminalBlock
  title="hb-host new try-hello --example tiny"
  badge="Step 4 · 创建项目"
  command="hb-host new try-hello --example tiny && cd try-hello"
  output="project: /path/to/hb-hello-demo/try-hello\nsite:    ~/.config/harness-builder/site.toml (found; the project uses it)\nnext:    cd try-hello; fill in project.toml, then run hb-host doctor and hb-host setup"
/>

打开 `try-hello/project.toml`，默认模板是为内置 `dsh` 生成的。你需要精准修改下面 **3 处**（外加 1 处强烈推荐开启的防作弊对照项）：

```toml
[solver]
product = "helloworld"                  # ① 从 "dsh" 改成你注册的产品名
model = "claude-sonnet-4-5"             # ③ 把 "<做题模型名>" 改成你的真实模型名
hours_per_task = 2
settings = {}                           # ② 必须改成 {}！删掉默认的 { reasoning_effort = "high" }

[developer]
product = "claude-code"
model = "claude-sonnet-4-5"             # ③ 把 "<开发模型名>" 改成你的开发教练模型名
hours = 24
requests = 6000

[exam]
without_model = true                    # （可选推荐）加跑一组禁模型对照，确认提分不是硬编码答案
```

::: warning 为什么必须把 `settings` 改成 `{}`？
`--example tiny` 默认模板针对 `dsh` 写了 `settings = { reasoning_effort = "high" }`。但 `helloworld-adapter/product.json` 声明了 `"settings": {}`。如果不改这一行，`hb-host doctor` 会直接报错拦截：
`ConfigError: project.toml [solver] settings: reasoning_effort is not a setting of helloworld; helloworld accepts no settings`
:::

## Step 5：体检、组装与一键自动提分（`0 分 → 1 分`）

> **输出说明**：下方终端预览的命令格式与表格结构均与 `hb-host` 源码输出一致；其中的路径、PID、耗时、Token 数、版本哈希及具体分数均为完整联网运行时的**预期示例输出（Illustrative Example）**。

依次执行带真请求的模型体检、场景组装与五步容器验题：

<TerminalBlock
  title="hb-host doctor --model"
  badge="Step 5 · 模型连通体检"
  command="hb-host doctor --model"
  output="site file: ~/.config/harness-builder/site.toml\nok  docker\nok  docker socket (/var/run/docker.sock)\nok  harbor (harbor, 0.24.0)\nok  model key $HB_UPSTREAM_KEY\nok  model service address\nok  project.toml\nok  product helloworld (/path/to/hb-hello-demo/helloworld; adapter /path/to/hb-hello-demo/helloworld-adapter)\nok  product claude-code (~/.local/share/hb-products/claude-code)\nok  model claude-sonnet-4-5 (solver, developer)"
/>

<TerminalBlock
  title="hb-host setup"
  badge="Step 5 · 组装隔离场景"
  command="hb-host setup"
  output="site:     ~/.config/harness-builder/site.toml\nscenario: /path/to/hb-hello-demo/try-hello/scenario (new)\nstate:    /path/to/hb-hello-demo/try-hello/state\ntasks:    1 practice, 1 exam\ntime:     each run gives the solver at most 7180 s (7200 s - 20 s reserve); 2 of 2 tasks set a shorter limit of their own (task.toml [agent] timeout_sec): example-exam 120 s, example-practice 120 s\nexam:     3 objects (delivered, baseline, delivered-without-model) x 1 exam tasks x 1 repeats = 3 runs\n          with up to 1 reruns of each invalid run: at most 6 runs,\n          at most 18.0 hours by the time limits one run at a time (7200 s run + 1800 s score + 1800 s invalid check each;\n          parallel_runs = 1); the exam may be held 1 time(s)\nnext:     hb-host check"
/>

（若未开启 `without_model = true`，`exam:` 行会显示 `2 objects (delivered, baseline) ...`。）接着在真容器内跑一次 `tasks check --run`，顺便验证 `/opt/hb/product/hello.py --version` 能在题目容器的用户权限下正常执行：

<TerminalBlock
  title="hb-host tasks check --run"
  badge="Step 5 · 容器验题"
  command="hb-host tasks check --run"
  output="results: /path/to/hb-hello-demo/try-hello/task-check/20261208T050000Z\nok       practice  example-practice  reference 1  nop 0  replay 1  product ok\nok       exam      example-exam      reference 1  nop 0  replay 1  product ok\n2 tasks, 0 with problems; details in /path/to/hb-hello-demo/try-hello/task-check/20261208T050000Z"
/>

看到 `product ok`，就能直接一条命令后台启动自动优化与盲测闭环：

<TerminalBlock
  title="hb-host go --exam --detach"
  badge="Step 5 · 一键闭环"
  command="hb-host go --exam --detach"
  output="go:     started in background (pid 31042, target=exam)\nlog:    /path/to/hb-hello-demo/try-hello/state/go.log"
/>

后台到底发生了什么，让分数从 **`0` 涨到 `1`**？

1. **基线摸底（`v0` → `0 分`）**：在公开练习题 `example-practice`（*Add 17 and 8. Write the decimal result on one line in /work/answer.*）上，`v0` 的 `prompt.txt` 只说了“认真解题”。模型在 `run.stdout` 里直接回答了纯文本 `25`，没有包裹 `<file path="/work/answer">25</file>`。`hello.py` 没匹配到标签，根本没有写出 `/work/answer`，于是 `tests/test.sh` 判 **0 分**；
2. **沙盒内自我进化（`v0 → v1`）**：开发教练（`claude-code`）在断网沙盒里读完 `$HB_WORKSPACE/harness/MANIFEST.md` 和基线日志 `$HB_RECORDS/runs/r0001/`，立刻明白只要改写 `$HB_WORKSPACE/harness/prompt.txt`，要求模型必须用 `<file path="/work/answer">...</file>` 输出结果即可。改完后它调用 `hb run example-practice` 实测拿到 `1.0` 分，随即执行 `hb deliver` 交付 `v1`；
3. **隔离考题盲测（`0 分 → 1 分`）**：独立考官在教练从未见过的 `example-exam`（*Sort the words cherry, apple and banana alphabetically...*）上同条件评测 `v0` 与 `v1`。`v1` 稳定写出 `/work/answer`（内容 `apple,banana,cherry\n`），拿到满分 **`1.0`**！

闭环结束后用 `status`、`report` 和 `export` 验收与导出：

<TerminalBlock
  title="hb-host status"
  badge="Step 5 · 预期示例输出"
  command="hb-host status"
  output="in use:      no\ndevelopment: 1 session(s), time 1m / 24h 0m, requests 8 / 6000\n             2 run(s) (1 baseline), 2 version(s) saved, last designated: v1\ndelivery:    1 check(s)\n  v1: passed\n  accepted: v1 (a1b2c3d4e5f6)\nexam x0001 (finished):\n  delivered: agg=1, counted=1, no_score=0, empty=0\n  baseline: agg=0, counted=1, no_score=0, empty=0\n  delivered-without-model: agg=0, counted=1, no_score=0, empty=0"
/>

<TerminalBlock
  title="hb-host report"
  badge="Step 5 · 预期示例输出"
  command="hb-host report"
  output="# 报告\n\n生成时间（UTC）：2026-12-08T05:12:00+00:00。各项数字后的 `[#序号]` 表示它在总账本中的记录序号。\n\n## 对比汇总\n\n| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | example-exam | 耗时 | 请求数 | Token |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n| delivered | v1 | 允许 | 1.0 | +1.0 | 1.0 | 4.8s | 1 | 312 |\n| baseline | v0 | 允许 | 0 | — | 0 | 3.9s | 1 | 240 |\n| delivered-without-model | v1 | 禁用 | 0 | 0 | 0 | 1.2s | 0 | 0 |\n\nhb-host: written to /path/to/hb-hello-demo/try-hello/state/report/report.md and /path/to/hb-hello-demo/try-hello/state/report/report.json"
/>

<TerminalBlock
  title="hb-host export"
  badge="Step 5 · 预期示例输出"
  command="hb-host export ./my-hello-harness"
  output="exported v1 (hash a1b2c3d4e5f6, 3 file(s))\nharness: /path/to/hb-hello-demo/try-hello/my-hello-harness/harness\nreadme:  /path/to/hb-hello-demo/try-hello/my-hello-harness/README.md\nnext:    set [solver] harness in the next project's project.toml, or see README.md"
/>

## 避坑清单（6 条必看注意事项）

第一次写自研适配器，90% 的报错都集中在这 6 个细节。动手前逐条对照核查：

| 序号 | 常见坑点 | 正确做法与底层原因 |
|---|---|---|
| **1** | 忘了 `#!/usr/bin/env python3` 或漏了全局读执行权限 | `hello.py` 首行必须带 `#!/usr/bin/env python3` 且 `chmod +x`；同时对整个目录执行 `chmod -R a+rX helloworld`，确保挂载进 `/opt/hb/product` 后容器内的非 root 题目用户也能读取和直接执行。 |
| **2** | 把 `version_command` 写成 `["python3", "/opt/hb/product/hello.py", "--version"]` | **禁止加 `python3` 前缀！** `runtime.py` 强制校验 `version_command` 第一项必须是 `/opt/hb/product/...` 下的可执行文件本身（如 `["/opt/hb/product/hello.py", "--version"]`），且必须退出码为 `0` 并有非空输出。 |
| **3** | 写完 `harness/start` 忘了 `chmod +x` | `hb-host doctor` 和 `hb-host setup` 会立即检查 `os.access(start, os.X_OK)`，没有可执行权限会当场拒绝，必须执行 `chmod +x helloworld-adapter/harness/start`。 |
| **4** | 容器内连本地网关 `HB_MODEL_URL` 超时或拼出 `/v1/v1/messages` | 容器只清理 `HB_*` 并保留镜像自带的 `HTTP_PROXY`/`HTTPS_PROXY`。HTTP 客户端务必显式绕过环境代理（如 `urllib.request.ProxyHandler({})`），并且去掉 `HELLO_BASE_URL` 末尾可能自带的 `/` 或 `/v1` 再拼接 `/v1/messages`。 |
| **5** | `launch.py` 从环境变量读 `HB_MODEL`，或单局内改动顶层请求参数 | `harness/start` 运行在 `launch.py` 之前、可篡改环境变量。`launch.py` 必须只从只读挂载的 `/opt/hb/fixed.json` 读取 `model` 与 `settings`；且同一次运行内所有请求必须包含一致的 `model`/固定参数，并保持相同顶层参数桶（最多 32 组），否则会被 `invalid.py` 判为无效局。 |
| **6** | 从 `hb-host new` 切换 `[solver] product` 后忘了改 `settings` | `hb-host new --example tiny` 默认模板为 `dsh` 写了 `settings = { reasoning_effort = "high" }`。切换为 `helloworld`（或你自己的产品）时，必须把 `project.toml` 里的 `[solver] settings` 同步改成与 `product.json` 匹配的设置（此处为 `settings = {}`）。 |

::: tip 下一步
已经掌握极简脚本接入？前往[实战三：芯片签核多轮工具实战](./custom-app)，看看如何给自研程序加上 `plugin.py` 多轮计算工具与 `post_check` 自修复，并用 `hb-host tasks new` 制作带 `--wrong` 负样本校验的真实业务题。
:::
