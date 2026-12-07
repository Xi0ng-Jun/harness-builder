# 加一个产品

这一页写给要把一个新的 agent 产品接进 `hb-host` 的人，可以直接交给你的编程 agent。“产品”是做题或开发的那个程序：另一个编程 agent，或你自己写的、会调用模型的 agent 或应用。不用改软件包，准备两个文件夹，在站点文件里写一节：

```toml
[products.my-agent]
path    = "/data/runtimes/my-agent"      # 运行包文件夹
adapter = "/data/hb-products/my-agent"   # 产品描述文件夹
```

然后在 `project.toml` 里写 `[solver] product = "my-agent"`。如果 `product.json` 里还给出了可选的 `developer` 启动器文件名，也可以在 `[developer] product = "my-agent"` 把它选作开发 agent。名字以站点文件里的为准。内置的三个产品在软件包的 `src/harness_builder/products/claude_code/`、`products/dsh/` 和 `products/codex/` 里，三者都既能做题也能做开发 agent，是最好的例子。

## 现在的限制

- 所有模型请求都发到 `HB_MODEL_URL` 这一个地址，只能用这次运行的那一个模型，请求格式是 Anthropic Messages（`/v1/messages`）、OpenAI chat（`/v1/chat/completions`）或 OpenAI Responses（`/v1/responses`）（取决于站点的模型服务）。不能换模型，不能连别的服务。
- 题目容器断网。产品运行需要的一切都要在运行包里，或已在题目镜像里。
- 题面以文本从标准输入给出；答案是写到题目声明的交卷路径（题目 `task.toml` 的 `artifacts`）上的文件，别的输出不判分。

## 产品描述文件夹（`adapter`）

里面三样东西（若兼作开发 agent，再多一个开发启动器）：

**`product.json`**

```json
{
  "name": "my-agent",
  "launcher": "launch.py",
  "developer": "developer.py",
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
| `name` | 只作说明 |
| `launcher` | 做题启动器的文件名，在这个文件夹里 |
| `developer` | 可选。开发启动器的文件名（只写这一级文件名，在描述文件夹里）。有这一键的产品才可以用作 `[developer] product` |
| `harness` | 初始外挂的文件夹名，在这个文件夹里 |
| `api` | 可选，默认 `"messages"`；填 `"messages"` 或 `"responses"`，供 `hb-host doctor --model` 按对应线格式探测上游 |
| `version_command` | 在题目容器里查版本的命令；第一项是产品的程序，必须在 `/opt/hb/product` 之下。要能退出码为 0 并输出一点东西 |
| `settings` | 研究员可以在 `[solver] settings` 里固定的设置。每项给出允许的值 `values`（文本列表）或 `"type": "positive_integer"`，以及这个值在模型请求 JSON 里的位置 `request_path`（用 `.` 分层）。没有就写 `{}` |

**做题启动器**（`launcher` 指定的文件）：`setup` 把它复制成场景里的 `launch.py`，在题目容器里位于 `/opt/hb/launch.py`，只读。

**开发启动器**（`developer` 指定的文件，可选）：`setup` 把描述文件夹顶层的全部文件复制到场景里的 `developer/`；每次开发会话开始前放进沙盒的 `$HB_BIN/developer/`，按 `exec "$HB_PYTHON" -B "$HB_BIN/developer/<developer>" <站点 [developer] args>` 启动，当前目录是 `$HB_WORKSPACE`。因此开发启动器可以导入同一级目录下的同级 `.py` 文件（例如 `from launch import ...`）。

**初始外挂**（`harness` 指定的文件夹）：至少有一个可执行的 `start`，建议再有一个 `MANIFEST.md`，写明外挂里哪些地方以后可以改、启动器怎样读它们。开发 agent 会读它、改外挂。最简单的 `start`：

```sh
#!/bin/sh
exec python3 -B /opt/hb/launch.py
```

## 启动器的约定

一次做题时，题目容器里的情况：

- 以题目指定的用户运行，工作目录是题目的 `workdir`。容器断网，非特权。
- `/opt/hb/product`：运行包文件夹，只读。
- `/opt/hb-harness`：这次用的外挂（环境变量 `HB_HARNESS`）。它的 `start` 被启动，题面在标准输入；`start` 再调用启动器，把标准输入交给它。
- `/opt/hb/fixed.json`：只读，这次运行固定下来的东西：`model`（模型名）、`settings`（研究员的固定设置，值都是文本）、`agent_seconds`、`workdir`。
- 环境变量：`HB_MODEL_URL`（模型地址，容器内的回环地址）、`HB_MODEL_KEY`（这次运行的密钥）、`HB_MODEL`、`HB_HARNESS`、`HB_LOGS`、`HB_AGENT_SECONDS`、`TMPDIR`，以及 `HB_SETTING_<名称>`。

启动器要做的：

1. 从 `/opt/hb/fixed.json` 读模型名和固定设置，不从环境变量读：环境变量经过 `start`，外挂能改它们。核对设置只有 `product.json` 列出的那些、值是允许的值，不对就报错退出。
2. 把模型地址、密钥、模型名和固定设置写成产品自己的配置（命令行参数、配置文件或环境变量），然后启动 `/opt/hb/product` 里的程序（内置的两个用 `os.execve`）。题面照原样从标准输入交给产品。
3. 产品自己的记录（会话、日志）写到 `$HB_LOGS` 下的子文件夹，才会随运行留下来。产品的标准输出和标准错误已经存成 `product.stdout`、`product.stderr`。运行包是只读的，产品要写的东西放到 `$HB_LOGS` 或 `$TMPDIR`。
4. 外挂改不了的：模型、模型地址和密钥、固定设置。外挂通过 `start` 传来的参数里如果有决定这些的，启动器丢掉它们，最后用自己的值（见 Claude Code 启动器的 `arguments`）。外挂可以改的地方（提示词、插件、配置文件……）由启动器从 `$HB_HARNESS` 里读，在 `MANIFEST.md` 里说明。

模型出口记下每个请求的参数。一次运行的**每个**请求里，`model` 都必须是这次的模型，每个固定设置都必须在 `request_path` 处、值相同（`positive_integer` 是数，其余是文本）；不然这次运行算无效。所以产品的附带请求（起标题、摘要、子 agent）要么关掉，要么也用同样的模型和设置。

做题时间是 `HB_AGENT_SECONDS` 秒，到时整个进程树被终止。退出码不决定分数，交卷才决定。

## 开发启动器的约定

如果产品也作开发 agent，开发沙盒启动时有以下环境：

- 当前目录：`HB_WORKSPACE`（可写，里面已有 `harness/` 和 `.home/`）；`HOME` 设为 `$HB_WORKSPACE/.home`。
- 运行包位置：容器沙盒挂在 `/opt/hb/product`（只读）；本地测试沙盒设了 `HB_DEVELOPER_RUNTIME`，启动器可用 `os.environ.get('HB_DEVELOPER_RUNTIME', '/opt/hb/product')` 找到它。
- 任务书文件：`HB_BRIEF`（只读文件路径）。
- 模型出口环境变量：`HB_MODEL_URL`、`HB_MODEL_KEY`、`HB_MODEL`（只能通过这三项连模型出口，不得绕过网关或改用其他模型）。
- 沙盒内其他只读目录和工具：`HB_MATERIALS`、`HB_TASKS`、`HB_RECORDS`、`HB_VERSIONS`、`HB_OPS`、`HB_BIN`，以及在 `PATH` 上的 `hb` 命令。

开发启动器要做的：

1. 从 `$HB_BRIEF` 读入任务书（可重定向到产品标准输入或作为非交互 prompt），不交互地运行到结束（退出即本次开发会话结束）。
2. 只用 `HB_MODEL_URL`、`HB_MODEL_KEY` 和 `HB_MODEL` 配置产品，关掉会绕过模型或发送额外字段的辅助插件/调用（例如内置 DSH 开发启动器 `products/dsh/developer.py` 禁用 `session-title-llm`、`session-log-deepseek`、`plugin-package-inventory-deepseek`，不带研究员固定做题设置，只接受空参数或 `--effort high|max`；内置 Codex 开发启动器 `products/codex/developer.py` 使用自定义 `hb` Responses provider、关闭 `web_search`/`analytics.enabled`/`otel.exporter`，不写 `auth.json`，只接受空参数或 `--effort low|medium|high|xhigh`）。
3. 把产品自己的会话与状态文件写到 `$HOME` 下（位于 `$HB_WORKSPACE/.home`），以便中断续跑时不丢，且不污染受只读限制的目录。
4. 接收或校验站点 `[developer] args` 传来的参数；不支持的参数应直接报错退出。

## 运行包文件夹（`path`）

产品在题目容器里运行所需的一切：程序本身、它的解释器或运行时、依赖。它被只读挂到 `/opt/hb/product`，所以里面的路径要按这个位置写，或用相对路径找自己。

- `version_command` 的第一项去掉 `/opt/hb/product/` 后，就是文件夹里的程序，必须存在、可执行。
- 题目用户（常常不是 root）要能读和执行这些文件。
- 程序要能在题目镜像的系统上运行（Linux，镜像里的 C 库）。启动器本身用镜像里的 `python3`。

`setup` 计算文件夹的树哈希写进记录，换了运行包要再 `setup`。

## 检查

按顺序：

1. `hb-host doctor`：`product my-agent (...; adapter ...)` 一行是 `ok`。描述文件夹缺东西、`product.json` 不能解析或缺键、`version_command` 不在 `/opt/hb/product` 之下、外挂没有可执行的 `start`、运行包里没有程序，都会在这里说出来。
2. `hb-host setup`：`[solver] settings` 按这个 `product.json` 检查。
3. `hb-host tasks check --run`：在每道题的镜像里，以题目的用户启动 `python3` 和 `version_command`，不调用模型。
4. `hb-host check`：在一道练习题上真正跑一次初始外挂并判卷，再按无效判定看模型请求里的模型和固定设置。看状态目录 `check/` 下这次运行的 `product.stdout`、`product.stderr` 和 `$HB_LOGS` 里产品自己的记录。
