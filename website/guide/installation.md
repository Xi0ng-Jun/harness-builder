# 安装与单机初始化

`harness-builder` 运行时完全基于 **Python 3.12+ 标准库**（`pyproject.toml` 零第三方 Python 依赖），在一台新机器上只需要完成三件事：安装 `hb-host`、预装需要用到的内置 Agent 运行包（可选，每台机器一次）、以及配置全局 `site.toml`。

## 环境前置要求

| 用途 | 必需环境 | 说明 |
|---|---|---|
| 纯制题与静态检查（`new`、`tasks new`、`tasks check`、`report`、`view`、`export`） | **Python >= 3.12** | 无需 Docker 或 Harbor，Mac / Linux 均可直接运行。 |
| 跑沙盒优化与真容器判卷（`setup`、`check`、`baseline`、`develop`、`exam`、`go`） | **Linux x86_64（或 WSL2）+ Docker + Harbor 0.24.x** | 当前用户需具备 `/var/run/docker.sock` 读写权限（已加入 `docker` 组）。 |
| 题目基础镜像要求 | **glibc + `python3`** | 题目容器内需要可执行 `python3`（不支持 musl / Alpine 或无 `python3` 的镜像）。 |

## 四种安装方式

### 方式一：一键脚本安装（推荐）

无需手动克隆仓库或管理虚拟环境，脚本会自动检测 Python >= 3.12，创建隔离虚拟环境 `~/.local/share/harness-builder/venv` 并将 `hb-host` 软链到 `~/.local/bin/hb-host`：

<TerminalBlock
  title="install.sh 一键安装"
  badge="推荐"
  command="curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/feat/hb-product/install.sh | sh"
  output='安装完成！hb-host 已安装到：~/.local/bin/hb-host\n虚拟环境位置：~/.local/share/harness-builder/venv\n提示：~/.local/bin 当前不在 PATH 中，可运行以下命令将其加入 PATH：\n  export PATH="~/.local/bin:$PATH"\n卸载命令：curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/feat/hb-product/install.sh | sh -s -- --uninstall'
/>

`install.sh` 还支持常用环境变量与参数：

- `--ref <GIT_REF>`（或 `HB_REF`）：指定安装分支或标签（默认 `feat/hb-product`）；脚本优先下载 GitHub 源码压缩包（无需本机装 `git`），失败时自动回退到 `git+https`。
- `--wheel <PATH_OR_URL>`（或 `HB_WHEEL`）：直接从本地 `.whl` 文件或远程 URL 安装（内网离线环境可用）。
- `--uninstall`：干净卸载 `hb-host` 软链与 `~/.local/share/harness-builder` 安装目录。
- `HB_HOME` / `HB_BIN_DIR` / `HB_PYTHON`：自定义安装根目录、软链目录或指定 Python 3.12+ 解释器路径。

### 方式二：使用 `uv tool` 或 `pipx`

如果你习惯使用现代 Python CLI 包管理器，也可以一行安装到全局工具目录：

```sh
# 使用 uv
uv tool install git+https://github.com/Xi0ng-Jun/harness-builder@feat/hb-product

# 或使用 pipx
pipx install git+https://github.com/Xi0ng-Jun/harness-builder.git@feat/hb-product
```

### 方式三：GitHub Release 离线 `.whl` 安装

针对无公网或生产隔离服务器，可从 GitHub Releases 下载发布包（`harness_builder-*.whl` 或 `harness-builder-<rev7>-offline.zip` 中的 `.whl`）及校验文件 `SHA256SUMS.txt`：

```sh
# 1. 校验压缩包或 wheel 哈希
sha256sum -c SHA256SUMS.txt

# 2. 用 install.sh 离线安装（不访问任何 PyPI 或 GitHub）
./install.sh --wheel ./harness_builder-0.1.0-py3-none-any.whl
```

### 方式四：源码可编辑安装（适合二次开发）

```sh
git clone -b feat/hb-product https://github.com/Xi0ng-Jun/harness-builder.git
cd harness-builder
python3 -m venv .venv && . .venv/bin/activate
python3 -m pip install -e .
```

## 单机预装内置 Agent 产品（每台机器只需做一次）

容器运行全程断网（`--network none`），因此需要提前在宿主机准备好内置产品的自包含离线运行包。`hb-host product install` 会拉取 `node:24.20.0-bookworm-slim` 容器，在隔离环境中下载固定版本、完成校验并在断网下验证 `--version` 后再落盘到你指定的空目录：

| 产品名 | 安装命令示例 | 内置版本与产物亮点 |
|---|---|---|
| **`dsh`** | `hb-host product install dsh ~/.local/share/hb-products/dsh` | 固定 `@deepseek-ai/dsh@0.2.2-rc.3`（带 SHA-512 SRI 校验），额外导出 `<dest>/source/` 源码与 `bin/dsh-from-snapshot`（约 1.2 GB），可供开发教练深入改写 DSH 插件或源码。 |
| **`claude-code`** | `hb-host product install claude-code ~/.local/share/hb-products/claude-code` | 固定 `@anthropic-ai/claude-code@2.1.302`，既可作做题选手，也是默认的开发教练产品。 |
| **`codex`** | `hb-host product install codex ~/.local/share/hb-products/codex` | 固定 `@openai/codex@0.169.0`，仅提取静态 MUSL ELF `bin/codex`（及可选 `bin/rg`），运行时无需 Node。 |

<TerminalBlock
  title="预装 claude-code 运行包"
  badge="单机一次"
  command="hb-host product install claude-code ~/.local/share/hb-products/claude-code"
  output='installed claude-code (2.1.302) to ~/.local/share/hb-products/claude-code\n\nAdd to site.toml:\n[products.claude-code]\npath = "~/.local/share/hb-products/claude-code"'
/>

::: tip 提示：目标目录要求
`<dest>` 必须是不存在或空目录，且路径中**不能包含冒号 `:` 或美元符 `$`**（Docker Compose 挂载语法限制）。安装完成后若使用 `dsh`，命令还会提示可将 `<dest>/source` 加入项目的 `[materials] paths`，让开发教练读懂 DSH 内部结构。
:::

## 配置全局 `site.toml`

`site.toml` 保存**机器级共享配置**（Harbor 路径、模型网关上游、产品运行包位置），建议放到全局默认位置 `~/.config/harness-builder/site.toml`，这样以后新建任何项目都能自动复用，无需每个项目重复填一遍。

`hb-host` 查找 `site.toml` 的优先级顺序为：

1. 命令行全局选项 `--site <PATH>`（必须写在子命令之前）
2. 环境变量 `HB_SITE`
3. 当前项目目录下的 `./site.toml`
4. 用户全局默认路径 `~/.config/harness-builder/site.toml`

下面是一份完整的 `~/.config/harness-builder/site.toml` 配置示例（`[models]` 只写环境变量名，**绝不把真实 API Key 写进配置文件**）：

```toml
harbor = "harbor"
reserve_seconds = 20
stop_grace_seconds = 5
# 若站点配置了共享盲测题库，可打开下一行：
# task_bank = "/path/to/task-bank"

[models]
# 上游服务地址支持 ${VAR} 或 ${VAR:-default} 展开
upstream_url = "${HB_UPSTREAM_URL:-https://api.anthropic.com}"
# 仅填环境变量名；hb-host 会从所有容器环境中隐藏真实密钥
upstream_key_env = "HB_UPSTREAM_KEY"
# 可选："x-api-key"（Anthropic Messages 默认）或 "bearer"（OpenAI / Responses 常见）
auth = "x-api-key"

# 若开发教练与做题选手使用不同上游服务或密钥，可取消下面注释：
# developer_upstream_url = "https://api.openai.com"
# developer_upstream_key_env = "HB_DEV_KEY"
# developer_auth = "bearer"

[developer]
image = "python:3.12-bookworm"
args = []

[products.dsh]
path = "~/.local/share/hb-products/dsh"

[products.claude-code]
path = "~/.local/share/hb-products/claude-code"

[products.codex]
path = "~/.local/share/hb-products/codex"
```

## 导出密钥并运行 `hb-host doctor --model` 体检

配置好 `site.toml` 后，在当前 Shell 导出上游密钥环境变量，然后执行带 `--model` 的体检命令（支持直接传入测试模型名，或在项目目录下读取 `project.toml`）：

<TerminalBlock
  title="hb-host doctor --model"
  badge="环境自检"
  command='export HB_UPSTREAM_KEY="sk-your-key-here" && hb-host doctor --model claude-sonnet-4-5'
  output="site file: ~/.config/harness-builder/site.toml\nok  docker\nok  docker socket (/var/run/docker.sock)\nok  harbor (harbor, 0.24.0)\nok  model key $HB_UPSTREAM_KEY\nok  model service address\nok  model claude-sonnet-4-5"
/>

看到全部项均为 `ok`（若当前在项目目录下，还会额外检查 `project.toml`、所用产品目录及 `[solver] harness` 合法性），说明单机环境已经完全就绪，可以进入[实战一：10 分钟跑通内置 Agent](/tutorials/quickstart)！
