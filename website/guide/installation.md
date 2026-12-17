# 安装和配置

## 快速安装：优化自己的程序

在 Linux 或 WSL2 上先运行仓库中的 `./install.sh --check`。只输出 JSON，不创建目录、联网、调用模型或启动 Docker。`installed`、`managed`、`site` 是已有安装和站点的线索，`runtimes` 只核对入口是否存在，`unchecked` 列出还需检查的项目。已有安装先在业务目录执行 `hb-host --json start` 和 `hb-host doctor`，不要重复安装。检查只认当前 PATH、指定目录和约定的默认位置，不扫描主目录。

新站点从 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN` 读取服务，默认使用 `x-api-key`。如用户明确指定其他变量和协议，安装时可附加 `--url-env LAB_URL --key-env LAB_TOKEN --auth bearer`。只传变量名，不传值。`--check` 的 `new_site_defaults` 仅表示这些变量非空，不表示已有站点使用它们，也不证明服务可用。

```sh
git clone --depth 1 https://github.com/Xi0ng-Jun/harness-builder.git
./harness-builder/install.sh --program
export PATH="$HOME/.local/bin:$PATH"
```

此选项允许联网下载。脚本安装 `hb-host`，找不到 Harbor 时在工具环境安装 0.24.0，复用或准备固定 Python 镜像和 Claude Code 运行包，最后执行 `doctor`。只检查配置，不向模型发请求。站点已存在时不覆盖。提示缺少密钥或地址时，配置终端环境后运行 `hb-host doctor` 即可。接下来[接入程序](../tutorials/connect)，或让受托 Agent 执行 `hb-host guide`。

## 谁来配模型服务

已有自己的操作 Agent？让它先运行 `hb-host --json start` 和 `hb-host guide`。它能检查两端服务的变量名和配置状态、登记运行包、映射程序里的模型变量。密钥由你在原终端或站点环境中配置，不交给聊天，不写进项目。`doctor` 不会探测模型；`doctor --model MODEL` 会发送真实请求，需要另行同意。

没有现成操作 Agent？新站点可用 `./install.sh --program --model MODEL` 记住模型名，有现成运行包再加 `--runtime-dir /path/to/runtimes`（其中包含 `claude-code/`）。已有站点不必重装；配置不同时工具拒绝覆盖。进入可信业务目录运行 `hb-host start`。接入使用开发侧 Messages 服务，按 `--model`、`HB_INTAKE_MODEL`、`ANTHROPIC_MODEL`、站点 `default_model` 的顺序选模型，均无则询问。新项目可用 `--developer-model`、`--solver-model` 分别指定开发和做题模型，默认与接入模型同名。

默认接入只请求结构化配置建议，不启动 Claude Code 终端。授权前检查服务主机名、模型、文件名和将要发送的说明。可用 `--brief 业务说明.md` 指定一份不含凭据和答案的说明，或用 `connect` 完全手动接入。开发阶段仍需要 Claude Code 运行包。只有显式 `start --interactive` 才打开原来的主机交互会话，需要现场处理工具授权，仅在可信目录使用。

## 分步准备：内置产品或已有站点

一台机器通常只准备一次。确认环境并安装当前版本的 `hb-host` 后，优先用下面的命令自动准备站点。第 3、4 节是需要定制时的手动路径。

```sh
hb-host prepare            # 只读预览站点路径、运行包和将用到的镜像
hb-host prepare --install  # 仅同意下载后执行；已安装的包会复用
hb-host doctor             # 不带 --model，不访问模型服务
```

运行包是挂进容器的 Agent 可执行文件及依赖。默认目录 `~/.local/share/harness-builder/runtimes/`，每个产品一个子目录。Node 镜像只用于安装，Python 3.12 Bookworm 的固定摘要用于开发沙盒和教学题。首次安装可能需要较长时间；中断后重试同一命令即可复用已完成的包。默认站点写到 `~/.config/harness-builder/site.toml`，已有文件只检查，不改写。

默认使用环境变量 `ANTHROPIC_BASE_URL`、`ANTHROPIC_AUTH_TOKEN` 和 `x-api-key`。创建时可用 `--url-env NAME --key-env NAME --auth bearer` 改成服务要求的变量名和认证方式，不能传密钥值。若只想复用现有运行包，在新项目目录运行 `hb-host prepare --local --runtime-dir /path/to/runtimes --apply`，不下载，只写当前目录的 `site.toml`。`--local` 与 `HB_SITE`、`--site` 冲突时会停止。

## 1. 确认环境

| 你要做的事 | 需要 |
|---|---|
| 出题、静态查题、看报告、导出 | Python 3.12 以上，Mac 或 Linux 都行 |
| 真正运行（`setup` 之后的所有步骤） | x86_64 Linux 或 WSL2，Docker，Harbor 0.24.x |

在要运行的机器上检查这三样：

```sh
python3 --version          # 3.12 或更高
docker ps                  # 能列出容器，不报 permission denied
harbor --version           # 0.24.x
```

- `docker ps` 报 `permission denied`：当前用户不在 `docker` 组，或者加了组但还没重新登录。先试 `newgrp docker`，不行就请管理员执行 `sudo usermod -aG docker "$USER"` 后重新登录。
- 没有 `harbor`：它是一个 Python 包，装固定版本即可。

```sh
uv tool install harbor==0.24.0      # 或：pipx install harbor==0.24.0
```

## 2. 安装 hb-host

从 GitHub 一键安装：

```sh
curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/main/install.sh | sh
```

从公司内部 Git 仓或本地克隆一键安装：

```sh
git clone <仓库地址> harness-builder && cd harness-builder && ./install.sh
# 或用 uv / pipx：
uv tool install git+<仓库地址>
pipx install git+<仓库地址>
```

脚本会建一个独立的虚拟环境（`~/.local/share/harness-builder/venv`），并把命令链接到 `~/.local/bin/hb-host`。结束时如果提示 `~/.local/bin` 不在 `PATH` 里，按提示加上。然后确认：

```sh
hb-host --help
```

卸载用同一个脚本加 `--uninstall`，只清理对应的工具环境和命令链接，保留站点和运行包。使用独立安装目录时，卸载也要指定原来的 `HB_HOME` 和 `HB_BIN_DIR`。

```sh
curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/main/install.sh | sh -s -- --uninstall
```

::: details 其他安装方式（uv、pipx、离线 wheel、源码）
用 `uv` 或 `pipx`：

```sh
uv tool install git+https://github.com/Xi0ng-Jun/harness-builder@main
pipx install git+https://github.com/Xi0ng-Jun/harness-builder.git@main
```

机器不能访问 GitHub 时，先在别处从 GitHub Releases 下载 `.whl` 和 `SHA256SUMS.txt`，拷过去后：

```sh
sha256sum -c SHA256SUMS.txt
./install.sh --wheel ./harness_builder-0.5.0rc1-py3-none-any.whl
```

要改代码时用源码安装：

```sh
git clone -b main https://github.com/Xi0ng-Jun/harness-builder.git
cd harness-builder
python3 -m venv .venv && . .venv/bin/activate
python3 -m pip install -e .
```

`install.sh` 的选项：`--local [目录]` 从指定本地源码目录非可编辑安装（默认：当前脚本所在仓库或当前目录），`--remote` 即使在本地仓库目录内运行也强制从远端下载，`--ref <分支或标签>` 换版本，`--wheel <路径或 URL>` 从 wheel 安装，`--uninstall` 卸载；环境变量 `HB_HOME`、`HB_BIN_DIR`、`HB_PYTHON` 分别改安装目录、命令所在目录和使用的 Python。
:::

## 3. 安装产品运行包

题目容器和开发沙盒都不能上网，所以 agent 产品要提前在主机上准备成一个自带运行环境的文件夹，运行时只读挂进容器。

::: tip 本机已经装过 claude，还需要执行 product install 吗？
需要。`hb-host` 在运行题目和开发时，会把产品运行包以只读方式挂进完全断网的容器里；宿主机直接安装的 `claude` 往往依赖宿主机 Node 环境或软链接，在隔离容器里无法运行，而且自动更新会改变锁定后的目录哈希。`hb-host product install` 会把自带运行时的独立目录装到你指定的目标路径，不会改动或覆盖本机原有的 `claude`。
:::

装哪些取决于你打算用什么：

- 跟着[教程 1](/tutorials/quickstart) 走：装 `dsh`（做题）和 `claude-code`（开发）。
- 只优化自己的程序（[教程 2](/tutorials/hello-world)、[教程 3](/tutorials/custom-app)）：只装 `claude-code`，用它做开发 agent。

```sh
hb-host product install claude-code ~/.local/share/hb-products/claude-code
hb-host product install dsh ~/.local/share/hb-products/dsh
hb-host product install codex ~/.local/share/hb-products/codex     # 需要时再装
```

每条命令结束时会打印一段可以直接贴进站点文件的配置：

```text
installed claude-code (2.1.302) to /home/you/.local/share/hb-products/claude-code

Add to site.toml:
[products.claude-code]
path = "/home/you/.local/share/hb-products/claude-code"
```

需要知道的几点：

- 这一步要联网，并且会用 Docker 拉取 `node:24.20.0-bookworm-slim`。机器走代理时，照常设置好 `http_proxy` / `https_proxy` 再运行，命令会把它们传进安装用的容器。
- 目标文件夹必须不存在或为空，路径里不能有 `:` 和 `$`。
- `dsh` 的运行包约 1.2 GB，其中带一份源码（`<目录>/source`）。

## 4. 写站点文件

把下面的内容存成 `~/.config/harness-builder/site.toml`，改三处：模型服务地址、认证方式、第 3 步装好的运行包路径。

```toml
harbor = "harbor"            # Harbor 的命令名或完整路径
reserve_seconds = 20         # 每次做题的时限里留给准备环境和收卷的秒数
stop_grace_seconds = 10      # 时间用完后再等几秒才强行停止

[models]
upstream_url = "https://llm.example.com"   # 模型服务地址，末尾带不带 /v1 都可以
upstream_key_env = "HB_UPSTREAM_KEY"       # 存放密钥的环境变量名，不是密钥本身
auth = "x-api-key"                         # Anthropic 式接口用 "x-api-key"，OpenAI 式用 "bearer"

[developer]
image = "python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7"
args = []

[products.claude-code]
path = "/home/you/.local/share/hb-products/claude-code"

[products.dsh]
path = "/home/you/.local/share/hb-products/dsh"
```

密钥不写进任何文件，只通过环境变量提供：

```sh
export HB_UPSTREAM_KEY="你的密钥"
```

`hb-host` 按这个顺序找站点文件，用第一个找到的：`--site <路径>`（写在子命令前面）、环境变量 `HB_SITE`、项目文件夹里的 `site.toml`、`~/.config/harness-builder/site.toml`。

开发 agent 想用另一套模型服务，或者要接入自己的程序，见[接入产品](/modules/products)；站点文件的全部字段见[命令和配置](/reference/cli)。

## 5. 检查 {#doctor}

```sh
hb-host doctor
```

默认只检查配置。只有同意调用模型时才运行 `hb-host doctor --model 模型名` 发送一次真实请求，下面最后一行仅在该模式下出现：

```text
site file: /home/you/.config/harness-builder/site.toml
ok  docker
ok  docker socket (/var/run/docker.sock)
ok  harbor (harbor, 0.24.0)
ok  model key $HB_UPSTREAM_KEY
ok  model service address
ok  product claude-code (/home/you/.local/share/hb-products/claude-code)
ok  product dsh (/home/you/.local/share/hb-products/dsh)
ok  model <你的模型名>
```

有问题的那一行以 `PROBLEM` 开头，冒号后面是原因。常见的几种：

| 哪一行有问题 | 怎么办 |
|---|---|
| `docker socket` | 回到第 1 步处理 `docker` 组权限。 |
| `harbor` | 没装，或者版本不是 0.24.x。 |
| `model key` | 当前终端没有 `export` 站点文件里写的那个环境变量。 |
| `product ...` | 路径写错，或者那个文件夹不是 `product install` 装出来的。 |
| `model ...` | 地址、密钥、认证方式或模型名有一样不对；原因里带着模型服务返回的状态码。 |

全部是 `ok` 之后，去[教程 1：跑通示例项目](/tutorials/quickstart)。
