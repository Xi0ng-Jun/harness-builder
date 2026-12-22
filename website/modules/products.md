# 接入产品

> **Python 旧版资料**。Go 版使用内置 `portable` 或另行安装的外部产品，见[安装和配置](/guide/installation)。

“产品”指参与运行的两个程序：**做题产品**（被优化的对象）和**开发 agent**（修改外挂的那个）。两者在 `project.toml` 里分别指定：

```toml
[solver]
product = "dsh"            # 做题产品
model = "你的做题模型"

[developer]
product = "claude-code"    # 开发 agent
model = "你的开发模型"
```

产品名来自站点文件里的 `[products.<名字>]`。这一页讲内置的三个产品、怎么接入自己的程序、怎么让开发 agent 用另一套模型服务。

## 内置的三个产品

三个都既能做题也能做开发 agent。用之前先装运行包并登记到站点文件，见[安装和配置](/guide/installation)第 3、4 步。

| | `dsh` | `claude-code` | `codex` |
|---|---|---|---|
| 模型接口 | Anthropic Messages（`/v1/messages`） | Anthropic Messages（`/v1/messages`） | OpenAI Responses（`/v1/responses`），站点文件通常要写 `auth = "bearer"` |
| 可固定的做题设置 | `reasoning_effort`：`"high"`、`"max"` | `reasoning_effort`：`"low"`、`"medium"`、`"high"`、`"max"`；`max_output_tokens`：正整数 | `reasoning_effort`：`"low"`、`"medium"`、`"high"`、`"xhigh"` |
| 外挂里能改什么 | 插件（`plugins/`）；要改 DSH 源码的话还有整份 `product/` | `CLAUDE.md`、`settings.json`、`bin/` 下的脚本、启动参数 | `codex-home/` 下的 `AGENTS.md`、`config.toml`、`skills/`、`prompts/`；`bin/` 下的脚本 |
| 作开发 agent 时可传的参数 | `[]` 或 `["--effort", "high"]`、`"max"` | 例如 `["--effort", "max"]` | `[]` 或 `["--effort", "low"]` 到 `"xhigh"` |

**固定设置**写在 `project.toml` 的 `[solver] settings` 里：

```toml
[solver]
product = "claude-code"
settings = { reasoning_effort = "high", max_output_tokens = 16000 }
```

这些值由你决定，外挂改不了：启动器只从一个只读文件里读它们，模型出口还会核对每个请求里是否带着同样的值，不一致的运行判为无效。这样可以确定分数的变化来自外挂，而不是外挂悄悄调高了推理强度。

**开发 agent 的参数**写在站点文件里：

```toml
[developer]
image = "python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7"
args = ["--effort", "max"]
```

::: tip 让开发 agent 改 DSH 的源码
`hb-host product install dsh <目录>` 会同时导出一份源码到 `<目录>/source`。把这个路径加进 `project.toml` 的 `[materials] paths`，开发 agent 就能读到 DSH 的内部结构。
:::

## 接入自己的程序

任何从标准输入读任务、通过 HTTP 调用模型的程序都可以接入，不用改 `hb-host`。准备两个文件夹，在站点文件里登记：

```toml
[products.my-agent]
path    = "/data/runtimes/my-agent"      # 运行包：程序本身和它需要的一切
adapter = "/data/hb-products/my-agent"   # 接入文件夹：下面三样东西
```

从零开始的完整例子见[教程 2](/tutorials/hello-world)（35 行脚本）和[教程 3](/tutorials/custom-app)（带工具扩展的程序）。下面是约定的完整说明。

### 程序要满足的条件

- 任务文本从标准输入读；结果写到题目规定的文件路径，别的输出不计分。
- 模型请求只发到 `hb-host` 给的那一个地址，只用那一个模型，接口是 Anthropic Messages、OpenAI Chat 或 OpenAI Responses 之一。
- 题目容器不能联网，程序需要的东西都要在运行包里，或已经在题目镜像里。
- 请求模型时不走环境里的代理。模型地址是本机的出口。

### 运行包文件夹（`path`）

运行时只读挂到容器的 `/opt/hb/product`。里面的文件要让题目容器里的用户（通常不是 root）能读、能执行：`chmod -R a+rX <文件夹>`。

### 接入文件夹（`adapter`）

```text
my-agent-adapter/
├── product.json     产品说明
├── launch.py        做题启动器
└── harness/         初始外挂，至少有可执行的 start
    ├── start
    └── MANIFEST.md
```

**`product.json`**

```json
{
  "name": "my-agent",
  "launcher": "launch.py",
  "harness": "harness",
  "api": "messages",
  "version_command": ["/opt/hb/product/bin/my-agent", "--version"],
  "settings": {
    "reasoning_effort": {"values": ["high", "max"], "request_path": "reasoning_effort"},
    "max_output_tokens": {"type": "positive_integer", "request_path": "max_tokens"}
  }
}
```

| 键 | 含义 |
|---|---|
| `launcher` | 做题启动器的文件名 |
| `harness` | 初始外挂的文件夹名 |
| `version_command` | 在题目容器里查版本的命令。第一项必须是 `/opt/hb/product/` 下的程序本身，要能以退出码 0 结束并有输出 |
| `settings` | 允许在 `[solver] settings` 里固定的设置。每项写允许的值（`values`）或 `"type": "positive_integer"`，再写它在模型请求 JSON 里的位置（`request_path`，多层用 `.` 分隔）。没有就写 `{}` |
| `api` | 可选，`"messages"`（默认）或 `"responses"`。`doctor --model` 按它决定用哪种格式试探模型服务 |
| `developer` | 可选，开发启动器的文件名。有这一项的产品才能用作 `[developer] product` |
| `name` | 只作说明；实际用的名字是站点文件里的 |

**做题启动器**

一次做题时，容器里的情况：

| 位置 | 内容 |
|---|---|
| `/opt/hb/product` | 运行包，只读 |
| `/opt/hb-harness`（环境变量 `HB_HARNESS`） | 这次用的外挂，只读。它的 `start` 被执行，题面在标准输入 |
| `/opt/hb/launch.py` | 你的启动器，只读 |
| `/opt/hb/fixed.json` | 只读。这次运行固定的东西：`model`、`settings`、`agent_seconds`、`workdir` |
| 环境变量 `HB_MODEL_URL`、`HB_MODEL_KEY` | 模型地址和这次运行专用的密钥 |
| 环境变量 `HB_LOGS`、`TMPDIR` | 可以写日志和临时文件的地方 |

启动器要做四件事：

1. 从 `/opt/hb/fixed.json` 读模型名和固定设置，不从环境变量读。外挂的 `start` 先于启动器运行，能改环境变量，改不了这个文件。
2. 把模型地址、密钥、模型名和固定设置交给你的程序（参数、配置文件或环境变量都行），然后启动它，标准输入原样传下去。
3. 外挂通过 `start` 传来的参数里如果有会改变模型或固定设置的，丢掉。
4. 程序自己的日志写到 `$HB_LOGS` 下，才会随这次运行保留下来。

一个要注意的地方：一次运行里的**每个**模型请求都要用同一个模型、带同样的固定设置。程序如果有附带的请求（起标题、做摘要、子 agent），要么关掉，要么让它们也用同样的模型和设置，否则这次运行会被判无效。

**初始外挂**

至少有一个可执行的 `start`，通常就两行：

```sh
#!/bin/sh
exec python3 -B /opt/hb/launch.py
```

再写一份 `MANIFEST.md`，说明外挂里每个文件的作用、哪些可以改、启动器怎么读它们。开发 agent 对你的程序的了解主要来自这份文件；交付时这份文件也必须存在。

### 逐级检查

按这个顺序，每一步通过再做下一步：

| 命令 | 检查什么 |
|---|---|
| `hb-host doctor` | 接入文件夹是否完整、`product.json` 是否正确、`start` 是否可执行、运行包里有没有那个程序 |
| `hb-host setup` | `[solver] settings` 是否符合 `product.json` 的声明 |
| `hb-host tasks check --run` | 在每道题的镜像里、以题目的用户执行 `version_command`，不调用模型 |
| `hb-host check` | 在一道练习题上真跑一次并判卷，并核对模型请求里的模型和固定设置 |

`check` 失败时，看 `state/check/cNNNN/runs/rNNNN/` 下的 `run.stdout`、`run.stderr`。

### 让自己的程序也能当开发 agent

多数情况不需要：用内置的 `claude-code` 当开发 agent 就行。确实需要时，在 `product.json` 里加 `"developer": "developer.py"`，并提供这个文件。开发启动器的约定：

- 从环境变量 `HB_BRIEF` 指向的文件读任务书，不交互地运行到结束。
- 只通过 `HB_MODEL_URL`、`HB_MODEL_KEY`、`HB_MODEL` 访问模型。
- 当前目录是工作区（`HB_WORKSPACE`），`HOME` 在工作区里；会话和状态文件写在 `HOME` 下，中断后才能接着做。
- 站点文件 `[developer] args` 里的参数会原样传来，不认识的应该报错退出。

内置三个产品的开发启动器在软件包的 `products/<名字>/developer.py`，可以参考。

## 开发 agent 用另一套模型服务

常见的需求是：做题用要部署的那个模型，开发用一个更强的模型，两者不在同一个服务上。在站点文件的 `[models]` 里给开发一侧单独写：

```toml
[models]
upstream_url = "https://llm-a.example.com"
upstream_key_env = "HB_SOLVER_KEY"
auth = "x-api-key"

developer_upstream_url = "https://llm-b.example.com"
developer_upstream_key_env = "HB_DEV_KEY"
developer_auth = "bearer"
```

没写的 `developer_*` 项沿用做题一侧的值。配置之后，`hb-host doctor --model` 会对两边各发一次试探请求。

认证头不是标准的两种时，改用成对的 `upstream_auth_header` 和 `upstream_auth_prefix`（开发一侧是 `developer_upstream_auth_header` 和 `developer_upstream_auth_prefix`），不能和 `auth` 同时写。
