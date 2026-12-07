# 服务器验收

目的：在普通同事的 Linux x86_64（或 WSL2）+ Docker + Harbor 0.24.0 环境下，使用公开镜像与内置安装命令从零走通 `tiny` 示例项目与真实开发/做题通路。

约定：

- 每段命令不超过 600 字节；遇到某一步失败就停下来查看对应日志，不绕过去。
- 不将任何密钥写入文件，模型服务地址和密钥只通过环境变量（`${ANTHROPIC_BASE_URL}`、`ANTHROPIC_AUTH_TOKEN`）提供。
- 不发起正式考试（仅走到 `baseline` / `develop` / `view` 验证通路）。

## 1. 环境预检与 Docker 权限

确认 Python 3.12+、Docker、Compose 与 Harbor 0.24.0 已就绪，并确保当前用户对本地 Docker socket 有写权限：

```sh
command -v docker harbor python3
python3 --version
harbor --version
docker --version && docker compose version
```

若 `docker ps` 报权限不足（`permission denied`）：若管理员尚未将你加入 `docker` 组，请其执行 `sudo usermod -aG docker "$USER"`；若已在组内但当前 shell 未生效，执行：

```sh
newgrp docker
test -w /var/run/docker.sock && echo "docker socket writable"
```

确认所需公开基础镜像（不存在时提前拉取）：

```sh
docker pull python:3.12-bookworm
docker pull node:24.20.0-bookworm-slim
```

在仅 `dockerd` 走代理而 `docker buildx` 无法直连 Docker Hub 的服务器上，若接入声明了 `network_mode = "no-network"` 且使用独立判卷容器（`environment_mode = "separate"`）的题集，会触发 Harbor 0.24.0 构建 `harbor-docker-egress-control-sidecar`；先一次性拉取并标记其基础镜像：

```sh
docker pull gogost/gost:3.2.7-nightly.20260602@sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196
docker tag gogost/gost@sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196 gogost/gost:3.2.7-nightly.20260602
```

## 2. 克隆与安装

通过 HTTPS 克隆仓库并安装 `hb-host`：

```sh
git clone -b feat/hb-product https://github.com/Xi0ng-Jun/harness-builder.git
cd harness-builder
python3 -m venv .venv
. .venv/bin/activate
python3 -m pip install -e .
```

## 3. 准备内置产品运行包

在持久化数据目录（如 `/data/$USER/hb-runtimes` 或 `~/hb-runtimes`，路径中不要含 `:` 或 `$`）安装内置产品（若需使用 Codex，可一并安装 `codex`）：

```sh
mkdir -p ~/hb-runtimes
hb-host product install claude-code ~/hb-runtimes/claude-code
hb-host product install dsh ~/hb-runtimes/dsh
# 可选：hb-host product install codex ~/hb-runtimes/codex
```

命令会自动校验 Node `v24.20.0` 与 SHA-512（DSH），并在断网且去掉系统 Node 的容器中执行 `--version` 自检（含 DSH 的 `dsh-from-snapshot --version`；`codex` 仅复制静态 ELF 与 `rg`，不含 Node），通过后才原子落盘。

## 4. 配置站点文件

将全局站点文件写到 `~/.config/harness-builder/site.toml`（按你的模型服务认证方式选 `auth = "x-api-key"` 或 `auth = "bearer"`）：

```toml
harbor = "harbor"
reserve_seconds = 60
stop_grace_seconds = 15

[models]
upstream_url = "${ANTHROPIC_BASE_URL}"
upstream_key_env = "ANTHROPIC_AUTH_TOKEN"
auth = "x-api-key"

[developer]
image = "python:3.12-bookworm"
args = []

[products.dsh]
path = "~/hb-runtimes/dsh"

[products.claude-code]
path = "~/hb-runtimes/claude-code"
```

在当前终端导出模型服务环境变量（仅驻留进程环境，不落盘）：

```sh
export ANTHROPIC_BASE_URL="https://your-model-gateway.example.com"
export ANTHROPIC_AUTH_TOKEN="<你的密钥>"
```

## 5. 跑通 `tiny` 教学项目

创建 `tiny` 项目，把 `project.toml` 中的 `<做题模型名>` 和 `<开发模型名>` 替换为你的可用模型名：

```sh
hb-host new hb-tiny --example tiny
cd hb-tiny
sed -i 's/<做题模型名>/your-solver-model/; s/<开发模型名>/your-dev-model/' project.toml
hb-host doctor
hb-host setup
```

执行静态检查与无模型 Harbor 试跑：

```sh
hb-host tasks check
hb-host tasks check --run
```

执行单题接入检查（调用一次真实做题模型并运行开发沙盒探针）：

```sh
hb-host --json check --task example-practice --fail-fast > check.json
echo "rc=$?"
```

执行一次基线并生成只读网页快照：

```sh
hb-host baseline --task example-practice
hb-host view --out tiny.html
```

## 6. 接入外部公开题集（以 Analog Design Bench 为例）

克隆 `analog-design-bench` 并提前拉取其固定摘要的 SKY130 工具镜像：

```sh
git clone https://github.com/Arcadia-1/analog-design-bench.git
docker pull ghcr.io/arcadia-1/analog-arena-sky130-tools@sha256:668783dd8cbcd5ebce5264785803ce73a9466e79dbe4c98cdf4566348a33437a
```

创建项目目录并初始化配置：

```sh
hb-host new hb-adb
cd hb-adb
```

编辑 `project.toml`，将 `[tasks]` 设为内置题集清单（`path` 按实际克隆位置填写，以下假设与 `hb-adb` 同父目录）：

```toml
[tasks]
taskset = "analog-design-bench"
path = "../analog-design-bench/tasks"
practice = "practice"
exam = "exam"
```

同时更新 `project.toml` 中的 `[solver]`、`[developer]` 与 `[limits]`（保留必需的 `parallel_runs` 与 `run_budget` 键，模型名替换为你的可用模型名）：

```toml
[solver]
product = "dsh"
model = "<做题模型名>"
hours_per_task = 2.0
settings = { reasoning_effort = "high" }

[developer]
product = "claude-code"
model = "<开发模型名>"
hours = 1
requests = 100

[limits]
score_seconds = 1800
enter_seconds = 600
parallel_runs = 1
run_budget = { requests = 10 }
```

无需修改上游题集仓库，`hb-host` 会自动合并 `<task_root>/defaults.toml`（继承 `environment_mode = "separate"` 与 `network_mode = "no-network"`）。依次运行全量静态检查、`setup` 与单题 Harbor 动态验收：

```sh
hb-host tasks check
hb-host setup
hb-host tasks check --run sky130-ota-5t-gain40-pm60-noise50uv-pvt
```

预期：`tasks check` 打印 `status = "proposed"` 提示并汇总 `50 tasks, 0 with problems`；单题 `tasks check --run` 输出 `ok       practice  sky130-ota-5t-gain40-pm60-noise50uv-pvt  reference 1.0  nop 0  replay 1.0  product ok`。

## 7. 排障与记录位置

- `hb-host doctor` 报 `PROBLEM`：先按提示处理 `docker socket` 权限（`newgrp docker` / `usermod`）、`ANTHROPIC_AUTH_TOKEN` 或运行包路径。
- `tasks check --run` 失败：查看项目内 `task-check/<UTC时间>/` 下对应题目的 `harbor.log` 和 `traceback.txt`。
- `check` 失败：先看 `check.json` 失败步骤，再查 `state/check/c0001/runs/r0001/` 下的 `run.stderr`、`score.stderr`、`usage.json` 与 `state/private-scoring/check/c0001/`。
- `baseline` 失败：查看 `state/dev/runs/r0001/` 下运行日志与 `usage.json`。注意切勿粘贴或上传 `ANTHROPIC_AUTH_TOKEN` 的值。
- 检查残留容器（同时覆盖开发沙盒 `name=hb-` 与 Harbor 试跑/考试 `label=hb.run`）：
  `docker ps -a --filter label=hb.run --format '{{.Names}} {{.Status}}'` 与 `docker ps -a --filter name=hb- --format '{{.Names}} {{.Status}}'`。
- 若在 rootful Docker 主机上因中途强杀导致 `state/` 下残留 `root` 属主文件（例如 `trial/agent/hb/`）而无法清理项目目录，可用一次性 `python:3.12-bookworm` 容器归还当前用户属主（单行、零密钥）：
  `docker run --rm -v "$PWD/state:/s" python:3.12-bookworm chown -R "$(id -u):$(id -g)" /s`
