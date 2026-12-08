# 模块 2：做题与开发产品接入

在 `harness-builder` 中，“产品（Product）”分为**做题选手（Solver）**和**开发教练（Developer）**两条线。你可以直接组合内置的三个通用编码 Agent，也可以用标准适配器接进自己的垂直领域大模型程序。

## 三款内置产品横向对比

通过 `hb-host product install {dsh,claude-code,codex} <dest>` 即可在单机准备好下面三款内置产品的离线运行包：

| 对比维度 | `dsh` | `claude-code` | `codex` |
|---|---|---|---|
| **请求协议（`api`）** | `messages`（`/v1/messages`） | `messages`（`/v1/messages`） | `responses`（`/v1/responses`，通常 `auth = "bearer"`） |
| **运行包结构要求** | `bin/dsh`；改源码还需 `bin/dsh-from-snapshot` 与 `source/` | `bin/claude` | `bin/codex`（纯静态 ELF，无需 Node）及可选 `bin/rg` |
| **`[solver] settings` 固定参数** | `reasoning_effort`（`"high"` / `"max"`，映射 `output_config.effort`） | `reasoning_effort`（`"low"` / `"medium"` / `"high"` / `"max"` → `output_config.effort`）、`max_output_tokens`（正整数 → `max_tokens`） | `reasoning_effort`（`"low"` / `"medium"` / `"high"` / `"xhigh"` → `reasoning.effort`） |
| **外挂允许修改的部位** | `plugins/cordis.patch.json`（仅允许 `insert` `hb-local-*` 插件 `./*.mjs`，禁符号链接）、`product/`（复制完整 `source/` 全量加载 8 个包） | `CLAUDE.md`、`settings.json`、`bin/`，以及 `start` 传给 `launch.py` 的其余 CLI 参数 | `codex-home/`（复制到 `$CODEX_HOME`，可含 `AGENTS.md`、`config.toml`、`skills/`、`prompts/`，禁符号链接与 `auth.json`）与 `bin/` |
| **可否作为开发教练** | 支持（`args` 仅支持 `[]` 或 `["--effort", "high"\|"max"]`） | 支持（支持如 `["--effort", "max"]`） | 支持（`args` 仅支持 `[]` 或 `["--effort", "low"\|"medium"\|"high"\|"xhigh"]`） |

::: tip 固定参数为什么不可从外挂修改？
无论用内置产品还是自研适配器，做题启动器都会自动剥离或忽略外挂传入的 `--model`、`--effort`、`--permission-mode` 等敏感参数，强制以 `/opt/hb/fixed.json` 覆盖，并由本地网关核验请求体是否真正带有这些固定参数。这能保证提分只来自外挂本身，而不是外挂暗中把小模型换成了大模型。
:::

## 自研 `adapter` 目录完整规范

任何通过标准输入读题目、通过本地 HTTP 接口调模型的程序，都可以写一个轻量的 `adapter` 目录接入 `hb-host`（也可为内置产品提供 `adapter` 覆盖内置启动器或初始外挂）。

::: tip 上手示例推荐
- 想先看最小可运行模板：前往[实战二：5 步接入最简自研脚本（helloworld）](/tutorials/hello-world)（35 行 `hello.py` + 3 样 `adapter` 文件 + 6 条避坑清单）。
- 想看带 `plugin.py` 多轮工具与 `post_check` 自修复的完整工程：前往[实战三：芯片签核多轮工具实战](/tutorials/custom-app)。
:::

### 1. 在 `site.toml` 注册

```toml
[products.my-agent]
path    = "/path/to/my-agent-runtime"   # 只读挂载到做题容器 /opt/hb/product
adapter = "/path/to/my-agent-adapter"   # 包含下面 3~4 个文件
```

### 2. `adapter` 目录必需结构

| 文件 | 是否必需 | 核心契约与注意点 |
|---|---|---|
| **`product.json`** | **必需** | 必须声明 `launcher`、`harness`、`version_command`（首项必须位于 `/opt/hb/product/...` 之下，如 `["/opt/hb/product/bin/my-agent", "--version"]`）和 `settings`（可为空对象 `{}`，或枚举/正整数约束映射 `request_path`）。可选 `name`、`api`（默认 `"messages"`，可选 `"responses"`）以及 `developer`（开发启动器文件名）。 |
| **`launch.py`** | **必需**（由 `launcher` 指定） | `setup` 会以只读方式复制到 `/opt/hb/launch.py`。必须从 `/opt/hb/fixed.json` 读取 `model` 与 `settings`（**不得信任来自 `harness/start` 的 CLI 参数或环境变量**），从 `HB_MODEL_URL` 和 `HB_MODEL_KEY` 读取网关地址和密钥，透传 `stdin` 题目内容并拉起 `/opt/hb/product/...`，日志写入 `$HB_LOGS` 或 `$TMPDIR`。 |
| **`harness/`** | **必需**（由 `harness` 指定） | 初始外挂 `v0`。必须包含可执行文件 `start`（`chmod +x`，通常只需 `exec python3 -B /opt/hb/launch.py`），强烈建议附带 `MANIFEST.md` 写明目录内各文件的作用、可调整参数和不可触碰的契约。 |
| **`developer.py`** | **可选**（由 `developer` 指定） | 仅当希望这个自研产品也能担任 `[developer]` 开发教练时才需要。`setup` 会把 `adapter` 顶层文件复制到 `scenario/developer/`，进沙盒 `$HB_BIN/developer/` 后执行 `exec "$HB_PYTHON" -B "$HB_BIN/developer/<developer>" <site [developer] args>`；开发期间从 `$HB_BRIEF` 读任务，仅走 `HB_MODEL_URL`/`HB_MODEL_KEY`/`HB_MODEL`，运行状态写 `$HOME`（即 `$HB_WORKSPACE/.home`）。 |

<TerminalBlock
  title="校验自定义 adapter 与产品连通性"
  badge="产品体检"
  command="hb-host doctor --model"
  output="site file: ~/.config/harness-builder/site.toml\n...\nok  project.toml\nok  product my-agent (/path/to/my-agent-runtime; adapter /path/to/my-agent-adapter)\nok  product claude-code (~/.local/share/hb-products/claude-code)\nok  model claude-sonnet-4-5 (solver, developer)"
/>

## 开发侧可选 Agent 与独立模型服务配置

在很多业务里，你希望**做题选手用目标业务模型**（如轻量低延迟模型或特定私有部署），而**开发教练用推理能力更强的模型**（如另一套 API 服务或不同鉴权协议）。

`site.toml` 的 `[models]` 提供了完整的开发侧独立上游配置，未填写的字段会自动回退到做题侧配置：

```toml
[models]
# 做题选手侧默认上游
upstream_url = "https://api.anthropic.com"
upstream_key_env = "HB_SOLVER_KEY"
auth = "x-api-key"

# 开发教练侧独立上游（可选）
developer_upstream_url = "https://api.openai.com"
developer_upstream_key_env = "HB_DEV_KEY"
developer_auth = "bearer"
```

需要注意两条校验规则：
- 支持使用简写 `developer_auth`（`"x-api-key"` 或 `"bearer"`），或成对使用底层头键 `developer_upstream_auth_header` 与 `developer_upstream_auth_prefix`，但**不能把 `developer_auth` 和底层头键混写**。
- 当你在 `site.toml` 显式配置了 `developer_upstream_url` 时，`hb-host doctor --model` 会分别向做题侧上游和开发侧上游各发一次最小探测请求，确保两边同时畅通。
