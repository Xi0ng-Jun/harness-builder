# 教程 2：接入自己的程序

你有一个自己写的、会调用大模型的脚本，想让 `hb-host` 来优化它的外挂。这一篇用一个 35 行的脚本做例子，题目直接用[教程 1](/tutorials/quickstart) 里的两道示例题，所以只需要关心“怎么接入”这一件事。

- **前提**：已完成[安装和配置](/guide/installation)，装了 `claude-code` 运行包（用它做开发 agent），当前终端里有模型密钥的环境变量。模型服务要支持 Anthropic 的 `/v1/messages` 接口。
- **你会写的东西**：一个脚本、一个三样东西的接入文件夹、站点文件里的两行。

```text
~/hb-hello-demo/
├── helloworld/
│   └── hello.py              你的程序（第 1 步）
└── helloworld-adapter/       接入文件夹（第 2 步）
    ├── product.json          说明这个产品怎么启动、有哪些固定设置
    ├── launch.py             启动器：把 hb-host 给的模型地址和密钥交给你的程序
    └── harness/              初始外挂，开发 agent 要改的就是它
        ├── start
        ├── prompt.txt
        └── MANIFEST.md
```

这个例子是故意设计成“原始版本得 0 分”的：`hello.py` 只有在模型回答里出现 `<file path="...">` 标记时才会写文件，而初始提示词没有告诉模型这件事。开发 agent 要做的，就是从日志里发现这一点并改提示词。

## 1. 写程序

```sh
mkdir -p ~/hb-hello-demo/helloworld ~/hb-hello-demo/helloworld-adapter/harness
cd ~/hb-hello-demo
```

把下面的内容存成 `helloworld/hello.py`：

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

它做四件事：响应 `--version`；从标准输入读题面；把外挂里的 `prompt.txt` 作为系统提示词去请求模型；把回答里 `<file path="...">...</file>` 的内容写成文件。

接入任何程序都要满足的三点，这个脚本里都有：

- **题面从标准输入来**，不是从参数或环境变量。
- **请求模型时不走代理**（`ProxyHandler({})`）。模型地址是本机上的一个出口，题目镜像里如果带了 `HTTP_PROXY`，走代理就连不上。
- **支持 `--version`**，退出码为 0 并有输出。`hb-host` 用它确认程序能在题目容器里启动。

设好权限并试一下：

```sh
chmod +x helloworld/hello.py
chmod -R a+rX helloworld
./helloworld/hello.py --version
```

```text
helloworld 0.1.0
```

`chmod -R a+rX` 是因为题目容器里做题的用户不一定是你，它也要能读和执行这个文件夹。

## 2. 写接入文件夹

### product.json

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

`helloworld/` 会被只读挂到容器的 `/opt/hb/product`，所以 `version_command` 的第一项写容器里的路径，并且必须是程序本身，前面不能加 `python3`。`settings` 是允许在 `project.toml` 里固定的设置，这个程序没有，写空对象。

### launch.py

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

启动器把 `hb-host` 提供的东西翻译成你的程序认识的形式。模型名要从 `/opt/hb/fixed.json` 读，不要从环境变量读：外挂的 `start` 在启动器之前运行，能改环境变量，但改不了这个只读文件。这样外挂就换不了模型。

### harness/start

```sh
#!/bin/sh
exec python3 -B /opt/hb/launch.py
```

```sh
chmod +x helloworld-adapter/harness/start
```

### harness/prompt.txt

```text
You are a helpful assistant. Solve the user's task carefully.
```

### harness/MANIFEST.md

这是写给开发 agent 看的说明：外挂里每个文件是干什么的、哪些可以改、哪些不能动。写得越清楚，它走的弯路越少。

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

## 3. 登记到站点文件

在 `~/.config/harness-builder/site.toml` 末尾加一节，路径写绝对路径：

```toml
[products.helloworld]
path    = "/home/you/hb-hello-demo/helloworld"
adapter = "/home/you/hb-hello-demo/helloworld-adapter"
```

在 `~/hb-hello-demo` 里（不要在某个项目文件夹里）检查：

```sh
hb-host doctor
```

输出里应该多出这一行：

```text
ok  product helloworld (/home/you/hb-hello-demo/helloworld; adapter /home/you/hb-hello-demo/helloworld-adapter)
```

在项目文件夹里运行 `doctor` 时，它只检查那个项目用到的产品，所以这一步要在项目外面做。

## 4. 建项目

```sh
hb-host new try-hello --example tiny
cd try-hello
```

打开 `project.toml`，改这几行：

```toml
[solver]
product = "helloworld"       # 模板里是 "dsh"
model = "<做题模型名>"       # 改成你的模型名
settings = {}                # 模板里是 { reasoning_effort = "high" }，必须改成空

[developer]
model = "<开发模型名>"       # 改成你的模型名
hours = 1                    # 模板里是 24
requests = 300               # 模板里是 6000

[exam]
without_model = true         # 模板里是 false
```

- `settings` 要和 `product.json` 里声明的一致。不改的话 `doctor` 会报 `reasoning_effort is not a setting of helloworld; helloworld accepts no settings`。
- `without_model = true` 会在考试时多加一组对照：用交付的外挂，但不许它调用模型。如果这组对照也能得分，说明外挂是把答案写死了，而不是让模型做得更好。

## 5. 运行

本例使用现有适配器和 `tiny` 判卷。先按[示例项目](/tutorials/quickstart)固定开发及题目镜像摘要。`hb-host plan --test` 验题通过后，核对样例和开销，执行 `hb-host go --detach`，通过 `hb-host results` 取回交付物。下面包含考试的例子须先单独预览 `hb-host plan --exam` 并确认。

```sh
hb-host doctor --model
hb-host setup
hb-host tasks check --run
```

前两条和教程 1 一样。第三条在容器里把每道题跑一遍，不调用模型，其中最后一项会在题目容器里执行 `hello.py --version`：

```text
ok       practice  example-practice  reference 1  nop 0  replay 1  product ok
ok       exam      example-exam      reference 1  nop 0  replay 1  product ok
2 tasks, 0 with problems; details in /home/you/hb-hello-demo/try-hello/task-check/<时间>
```

看到 `product ok` 就可以开始：

```sh
hb-host go --exam --detach
hb-host status
```

后台发生的事，按设计应该是这样：

1. **基线**：原始提示词只说“认真解题”，模型直接回答 `25`，没有 `<file>` 标记，`hello.py` 什么也没写，判卷得 0 分。
2. **开发**：开发 agent 读了 `MANIFEST.md` 和这次运行的日志，改 `prompt.txt` 让模型用 `<file path="/work/answer">` 输出，试跑得到 1 分，然后交付。
3. **考试**：在它没见过的排序题上，交付版能写出 `/work/answer`，原版不能；不许调用模型的对照组得 0 分。

结束后（`hb-host status` 第一行变成 `in use: no`）：

```sh
hb-host report
hb-host export ./my-hello-harness
```

报告开头的对比表形如下面这样，数字会因模型而不同：

```text
| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | example-exam | 耗时 | 请求数 | Token |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| delivered | v1 | 允许 | 1.0 | +1.0 | 1.0 | 4.8s | 1 | 312 |
| baseline | v0 | 允许 | 0.0 | — | 0.0 | 3.9s | 1 | 240 |
| delivered-without-model | v1 | 禁用 | 0.0 | 0 | 0.0 | 1.2s | 0 | 0 |
```

`my-hello-harness/harness/prompt.txt` 就是改好的提示词，可以直接拿回去用。

## 出了问题

| 现象 | 原因和处理 |
|---|---|
| `doctor` 说 `start` 不可执行 | `chmod +x helloworld-adapter/harness/start`。 |
| `doctor` 对 `version_command` 报错 | 第一项必须是 `/opt/hb/product/` 下的程序本身，不能写成 `["python3", "/opt/hb/product/hello.py", ...]`；脚本第一行要有 `#!/usr/bin/env python3` 并且 `chmod +x`。 |
| `doctor` 报 `... is not a setting of helloworld` | `project.toml` 的 `[solver] settings` 没改成 `{}`。 |
| `tasks check --run` 里 `product` 一项失败 | 题目容器里的用户读不了你的程序：`chmod -R a+rX helloworld`；或者题目镜像里没有 `python3`。 |
| 试跑里请求模型超时，或地址变成 `/v1/v1/messages` | 程序请求模型时走了代理，或者没处理地址末尾的 `/v1`。照 `hello.py` 里那两处写。 |
| 运行被判为 `invalid` | 最常见的是一次请求都没成功发到模型（看这次运行文件夹里的 `run.stderr`）；也可能是请求里的模型名和 `project.toml` 写的不一致。 |
| 命令提示 `changed since the last setup` | 改了配置、题目或接入文件夹之后要重新运行 `hb-host setup`。 |

每个阶段的日志在哪，见[排障](/reference/troubleshooting#logs)。

## 接下来

- 这个例子的程序只有一轮对话。带工具、多轮、自己出题的完整例子见[教程 3：完整案例 signoff-bot](/tutorials/custom-app)。
- 接入文件夹的全部约定见[接入产品](/modules/products)。
