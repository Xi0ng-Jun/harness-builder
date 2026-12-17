# 服务器验收

## 0.5.0rc1：只验接入

先在本地运行[七场景检查](assessments/first-use/README.md)。只为验证真实容器中的现成产品入口时，在已装 Harbor 0.24.x、Docker、固定 Python 镜像和 Claude Code 运行包的服务器执行：

```sh
lab=$(mktemp -d "$HOME/hb-intake05.XXXXXXXX")
git clone --depth 1 --single-branch -b codex/hb-onboarding-05 \
  https://github.com/Xi0ng-Jun/harness-builder.git "$lab/hb"
python3 -B "$lab/hb/tools/verify_program.py" --no-program --runtime-dir /path/to/runtimes
```

`--runtime-dir` 指向包含 `claude-code/` 的目录。无需升级已有安装或修改站点。独立测试目录会保留，测试原始工单和原判卷、移出示例程序、复用已安装产品，先单题再续验全部。成功标志为 `PASS: 4/4`。它不传上游凭据，不发模型请求，不执行开发、试跑或考试。`launch_ready=false` 是预期结果。验证的是题目接入和容器中的版本入口，不是 Agent 实际解题。

在另一个空目录接入 ALW（站点已登记 DSH 和 Claude Code），不修改题库，不手填题号：

```sh
hb-host init --taskset alw --tasks /path/to/AnalogLayoutWorld/tasks --agent dsh --model MODEL
hb-host --json plan
```

通用 `plan` 检查两份 Dockerfile 的固定摘要、无构建覆盖的全局 `ARG` 和已识别的单服务独立判卷 Compose 声明，不接受任意 Compose 文件。`REFERENCE_REQUIRED` 时按 `required_references` 中的题号逐项提供已知产物目录及原分数，格式为 `[evaluation.checks.题号]` 下的 `reference`、`score`。保留原目录层次 `artifacts/alb-workspace/submission`。没有已知产物或分数时停在此处，不能把静态通过当作验题通过。

## 0.4.0：已有项目只读复核

在共享服务器用独立目录从 GitHub 取工具。原来的站点、模型环境、运行包、业务目录都不必重建。将下面的 `old` 改为旧站点所在目录，在同一终端执行。安装不带 `--program`，不触碰旧站点和全局安装。后两条 `--json` 只预览，不执行容器或调用模型。

```sh
old="$HOME/path-to-previous-lab"
lab=$(mktemp -d "$HOME/hb-v04.XXXXXXXX")
git clone --depth 1 -b main https://github.com/Xi0ng-Jun/harness-builder.git "$lab/repo"
export HB_HOME="$lab/tool" HB_BIN_DIR="$lab/bin" HB_SITE="$old/site.toml"
export PATH="$HB_BIN_DIR:$PATH"
"$lab/repo/install.sh" --local
cd "$old/warehouse-run"
hb-host --state state results
hb-host --json results --list
hb-host --json optimize --time-limit 30m
```

旧轮仍应显示两条基线、开发超时、无交付。新计划使用独立编号，不延长旧项目的截止时间。需要验题时会返回 1，获准后可执行 `hb-host --json optimize --test --time-limit 30m` 补验。仅在明确决定开新一轮时运行 `hb-host optimize --time-limit 30m`，确认前核对有效开发时间上限、请求上限与单题限制。`hb-host results` 之后默认查看最新编号。原版在所有开发题上已达已知上限时，先讨论案例是否有区分度，不据此自动改题或开考。

## 独立验题（无需模型）

从单独的 Git 克隆运行。已有 Python 3.12+、Docker、Compose、Harbor 0.24.x、固定 Python 镜像和 Claude Code 运行包时，可直接验收新版源码：

```sh
python3 tools/verify_program.py --runtime-dir /path/to/runtimes
```

路径指向 `claude-code/` 的上级目录，使用默认运行包路径时可省略参数。脚本不安装、升级或调用模型，不继承旧站点和模型变量。它在 `~/hb-accept.*` 创建单独站点和工单项目，从接入起限时 30 分钟。先报告第一题检查耗时，再验其余三题，确认复用了第一题记录后输出 `PASS: 4/4` 和总耗时。目录仅供核查，不能直接用于正式实验。这个检查不能代替真实业务验收。

## 手动验收并准备后续实验

不要在已有实验目录中升级工具或重建环境。以下示例使用独立的工具和站点目录，允许下载，要求已有 Docker、Compose、Harbor 和模型环境变量。

```sh
lab=$(mktemp -d "$HOME/hb-accept.XXXXXXXX")
export HB_HOME="$lab/tool" HB_BIN_DIR="$lab/bin"
export PATH="$HB_BIN_DIR:$PATH"
unset HB_SITE
repo=$PWD
cd "$lab"
"$repo/install.sh" --local "$repo"
hb-host prepare --local --product claude-code --runtime-dir "$lab/runtimes" --install --pull-image
export HB_SITE="$lab/site.toml"
hb-host doctor
hb-host new support --example tickets
cd support
hb-host connect --apply
time hb-host plan --test-one D01
time hb-host --json optimize --test --time-limit 30m
```

此分步验收需要预装 Harbor 0.24.x。使用已有运行包时，可将上面的 `prepare` 换成 `hb-host prepare --local --product claude-code --runtime-dir DIR --apply`。确认模型名，错例回车，输入 `1 0 0` 并确认。四题均应有空提交、正确重放、错误和启动记录。记录实际耗时；中断时先用 `hb-host --json optimize` 读进度。检查原始文件未改动、无编号实验、无模型调用。不要复制验题记录。委托测试另开独立目录和时钟，向 Agent 提供相同目标与权限，先读 `hb-host guide`，由它自行操作。

正式运行前另行取得用户批准的当前计划 ID。允许后 `hb-host optimize --time-limit 30m --accept-plan ID`，再用 `hb-host results` 检查版本、导出提示词和回退路径；不自动开考。

## 非示例业务与委托接入

选择未参与实现的业务，保留原文件命名和原来的两条调用命令。至少包含一种变化：命名参数、单份经验文档、两份 JSONL、非默认分数字段或只有一个公开案例。用独立目录和独立时钟分别测试，不共享 `project.toml`、时限或验题记录。部署前可先看[本地评估](assessments/first-use/README.md)。

- 手动：`hb-host connect`，用自己的错例、分组、模型和时限创建配置。核对第一条公开题的得分和原业务是否相同。
- 外部委托：只给仓库、原始目录、评分标准、授权范围和时限。要求从 `hb-host guide` 与 `hb-host --json start` 自行开始，不提供适配答案。不要让它使用或回显上游密钥值。
- 内置接入：确认开发侧服务支持 Messages。在可信业务目录运行 `hb-host start --model MODEL --prepare-only`。检查发送的说明和文件名，确认后会**调用接入模型**。核对两条原始命令、分组、字段与可改范围。验题完成后检查没有创建正式实验，再次执行不应增加接入请求或重复有效验题。

仅在单独测试旧入口 `start --interactive` 时需要现场处理 Claude Code 权限，等待期间也计时。超时后应能正常输入和滚动。旧版若出现乱码或鼠标滚动被识别成命令，先另开 SSH 终端，恢复原 `HB_SITE` 和工具路径，进入原业务目录。先看 `git status --short`，如已有 `project.toml`，运行 `hb-host plan`（不加 `--test`）检查进度。不要重置已有时限或直接重跑。

记录安装时间、首次有效验题耗时、用户补答次数、适配代码量、未验证项和中断恢复情况。验题不代表原程序已成功调用模型。需要实际跑一题时，单独批准 `hb-host try 公开题号`，该题不再有盲测资格。不得以旧版耗时承诺新版本性能。

## 内置产品验收

目的：在普通同事的 Linux x86_64（或 WSL2）+ Docker + Harbor 0.24.0 环境下，使用公开镜像与内置安装命令从零走通 `tiny` 示例项目与真实开发/做题通路。

约定：

- 由用户在评测服务器执行，文件只通过 Git 传递。每条命令单行、不超过 580 字节；遇到失败先查对应日志。不要打印凭据或代理变量。
- 不将任何密钥写入文件，模型服务地址和密钥只通过环境变量（`${ANTHROPIC_BASE_URL}`、`ANTHROPIC_AUTH_TOKEN`）提供。
- 默认只到私有验题，不请求真实模型。实际运行必须另行授权，默认只到交付，不发起正式考试。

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

通过 HTTPS 克隆仓库。先确认维护者已推送待验收的提交，在当前终端把 `HB_REVISION` 设为获准的完整提交号。不要用其他分支的安装结果替代验收：

```sh
git clone https://github.com/Xi0ng-Jun/harness-builder.git
cd harness-builder
git switch --detach "${HB_REVISION:?missing revision}"
test "$(git rev-parse HEAD)" = "$HB_REVISION"
python3 -m venv .venv
. .venv/bin/activate
python3 -m pip install setuptools wheel
python3 tools/build_release.py dist-accept
python3 -m zipfile -e dist-accept/*-offline.zip dist-accept/unpacked
(cd dist-accept/unpacked && test "$(cat REVISION.txt)" = "$HB_REVISION" && sha256sum -c SHA256SUMS)
python3 -m pip install --no-index --no-deps dist-accept/unpacked/*.whl
hb-host --help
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
image = "python@sha256:<已核实的实际摘要>"
args = []

[products.dsh]
path = "~/hb-runtimes/dsh"

[products.claude-code]
path = "~/hb-runtimes/claude-code"
```

确认本机拉取的镜像引用，并将实际值填入站点 `developer.image`。模型服务环境变量由站点私下提供，不贴到聊天或终端历史中。

```sh
docker image inspect python:3.12-bookworm --format '{{index .RepoDigests 0}}'
```

## 5. 跑通 `tiny` 教学项目

创建 `tiny` 项目，把 `project.toml` 中的 `<做题模型名>` 和 `<开发模型名>` 替换为你的可用模型名。设置获准的开发时间、开发请求数和单次上限。新版示例已经使用固定镜像摘要，无需替换 Dockerfile：

```sh
hb-host new hb-tiny --example tiny
cd hb-tiny
hb-host doctor
hb-host init
hb-host plan
hb-host plan
test ! -e state
```

两次计划编号须相同。明确允许执行判卷代码后，再做私有 Harbor 验题，核对参考、空交卷、重判及产品启动记录：

```sh
hb-host plan --test
test ! -e state
```

**没有正式模型授权时停在这里。** 获批后核对计划编号、划分、判卷样例与上限，交互确认。只有 `status` 显示已结束才判断交付结果：

```sh
hb-host go --detach
hb-host status
hb-host results
hb-host verify
```

检查交付目录、哈希和未考试状态。再分开验收下列项目，每项都要单独授权并新建状态：

- 通过 Git 取得 `demo/signoff-dogfood` 的 `3875487`，核对三道练习、两道保留题。先验已有适配器，再独立按 `skills/hb-operator/SKILL.md` 验普通程序生成入口。把 `--config-dir` 换成交付目录做公开案例，切回原目录，核对源程序与判卷未变。
- 操作 Agent 只拿发行包、固定标准、案例与授权范围。记录首次有效试跑耗时、手写文件数、业务决定和工具引起的额外干预，不以脚本测试代替真实试用。
- 单独选择 `[developer] method = "research-v1"`，中途 `hb-host stop`，等待退出后以相同计划接续。检查已完成记录、剩余用量、未保存候选和私有材料隔离。出现重复计费、泄露、未授权运行或源文件变化就停下排查。

每次记录提交、ZIP 摘要、计划与评测编号、实验编号、方法、各阶段消耗、停止原因、交付哈希及接回与回退结果。未获批准的项目写「未验收」。`tiny` 不验证方法效果。

成组比较不属于上述流程。另行批准后，在完成 `plan --test` 的项目中使用独立 `--state study-state`，依次调用 `study plan`、`study run --accept-plan 登记编号`、`study seal`。登记和运行使用相同的 `--pairs`、`--min-delta`、`--max-requests` 参数；后两者为事先约定的决策阈值，不替代项目硬上限。审阅封存清单后另行授权 `study exam --accept-plan 封存编号`，用 `study results` 查看报告。零交付不得开考。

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
