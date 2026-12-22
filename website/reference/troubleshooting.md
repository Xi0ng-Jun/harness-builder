# 排障

> **Python 旧版参考**。Go 版无需 Docker 或 Harbor。运行 `hb-host doctor` 检查配置，详见[安装和配置](/guide/installation)。

按现象查。找不到对应的现象时，先看[日志在哪](#logs)，多数问题的原因都写在对应的日志文件里。

## 环境和安装

### `doctor` 报 `PROBLEM docker socket (/var/run/docker.sock)`，或运行时报 `permission denied`

当前用户没有使用 Docker 的权限。

```sh
newgrp docker                        # 已经在 docker 组里，只是这个终端还没生效
test -w /var/run/docker.sock && echo OK
```

不在 `docker` 组里的话，请管理员执行 `sudo usermod -aG docker "$USER"`，然后重新登录。每次新开 SSH 会话如果又不行，说明登录时组没生效，先运行 `newgrp docker`。

### `doctor` 报 `PROBLEM harbor`

没装 Harbor，或版本不是 0.24.x。

```sh
uv tool install harbor==0.24.0       # 或：pipx install harbor==0.24.0
harbor --version
```

装在了别的位置时，把站点文件里的 `harbor = "harbor"` 改成完整路径。

### `doctor --model` 那一行是 `PROBLEM`

原因里带着模型服务返回的状态码：

| 状态码 | 通常是 |
|---|---|
| 401、403 | 密钥不对，或认证方式不对。Anthropic 式接口用 `auth = "x-api-key"`，OpenAI 式用 `auth = "bearer"` |
| 404 | 地址不对，或模型名不对 |
| 连接失败、超时 | 地址不可达。主机访问模型服务需要代理时，确认当前终端里设了代理 |

### `product install` 失败

这一步要联网下载，并用 Docker 拉取 `node:24.20.0-bookworm-slim`。机器走代理时，先设好 `http_proxy` 和 `https_proxy` 再运行。镜像拉不下来的话，先单独 `docker pull node:24.20.0-bookworm-slim` 看报什么错。

目标文件夹必须不存在或为空。

### 构建 `harbor-docker-egress-control-sidecar` 失败

出现在题目用了独立判卷容器并声明断网的题集上（例如 `analog-design-bench`），而且机器只给 Docker 守护进程配了代理、构建过程不能直接访问 Docker Hub。提前把它需要的基础镜像拉下来并打上标签：

```sh
docker pull gogost/gost:3.2.7-nightly.20260602@sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196
docker tag gogost/gost@sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196 gogost/gost:3.2.7-nightly.20260602
```

## 命令被拒绝

### `unrecognized arguments: --site ...`

`--site`、`--scenario`、`--state`、`--json` 要写在子命令前面：

```sh
hb-host --json status          # 对
hb-host status --json          # 错
```

### `... changed since the last setup; run hb-host setup again`

上次 `setup` 之后改了 `project.toml`、`site.toml`、题目、接入文件夹或 `[solver] harness` 指向的外挂。重新运行 `hb-host setup` 即可，已有的运行记录不受影响。

后台有 `go` 或 `develop` 在运行时 `setup` 会拒绝，等它结束或先 `hb-host stop`。

### `setup` 说划分变了

练习题和考试题的划分在第一次使用后就锁定了。把 `[tasks]` 改回原样；确实要换划分就新建一个项目。

### `the state directory is in use`

同一个状态文件夹里已经有操作在进行。`hb-host status` 第一行会说是什么。等它结束，或 `hb-host stop`。

如果确认没有任何 `hb-host` 进程在运行（例如机器刚重启过），再运行一次命令通常就能继续。

### 路径里有 `:` 或 `$`

状态文件夹、题目文件夹和运行包的路径里不能有这两个字符，这是 Docker 挂载写法的限制。换个路径。

### `add-material` 被拒绝

开发开始之后不能再加材料。材料文件夹也不能和题目、题库、`scenario/`、`state/`、`task-check/` 重叠。

### `export` 被拒绝

还没有通过交付检查的版本。先 `hb-host status` 看 `delivery` 一段；目标文件夹也必须不存在或为空。

## 运行结果不对

### 题目没做完就结束了

`setup` 输出的 `time` 一行会列出哪些题用了自己更短的时限：

```text
time:     each run gives the solver at most 7180 s (7200 s - 20 s reserve); 2 of 2 tasks set a
          shorter limit of their own (task.toml [agent] timeout_sec): ...
```

每次做题的时限取“题目自己的 `[agent] timeout_sec`”和“项目的 `hours_per_task` 换算的秒数减去预留”中较小的。调大或删掉题目的 `timeout_sec`，或调大 `hours_per_task`，然后重新 `setup`。

另外，第一次构建题目镜像的时间也算在时限里。先跑一次 `hb-host tasks check --run` 把镜像缓存好。

### 运行被判为 `invalid`

`hb-host status` 的 `development` 一段会显示无效运行的数量，`hb-host report` 的详细记录里有每一次的原因。

| 原因 | 怎么办 |
|---|---|
| `no model requests recorded` | 做题程序一次模型请求都没发出去。看这次运行的 `run.stderr`：常见的是外挂的 `start` 启动失败，或程序请求模型时走了代理 |
| `upstream errors and no successful model response` | 模型服务出错（限流、5xx）。等服务恢复后重跑 |
| 请求里的模型或固定设置不一致 | 做题程序发了带别的模型或别的设置的请求（例如附带的摘要请求）。关掉这类请求，或让它们用相同的设置 |
| 隔离检查没通过 | 容器的网络或挂载和预期不符。看这次运行的 `invalid.stdout` |

开发阶段偶尔出现无效运行是正常的：开发 agent 改坏了外挂，试跑自然会失败，它会从记录里看到并修正。

### 开发 agent 一直没交付

`hb-host status` 里 `last designated: none`，而时间或请求快用完了。

- 看开发 agent 在做什么：`state/sessions/sNNNN/agent.stdout`，以及它在 `state/workspace/` 里留的笔记。
- 使用 `research-v2` 时，再看 `researcher` 行的 `solver fallback`。保底版不是正式提名，`none` 表示尚未选定。确认剩余时间和请求额度，不要擅自加额或重开实验。
- 练习题一直是 0：先看是否交出了预期文件、判卷是否正常结束，再对照执行记录找原因。怀疑判卷有误时保留样例，交给用户核实。不要因为低分改变本轮标准。

### 交付检查没通过

先看 `hb-host status` 的 `delivery`，核对提名版本、可执行的 `start` 和非空的 `MANIFEST.md`。只做静态检查时没有试跑记录。若已经试跑，查 `state/dev/trial/runs/rNNNN/`，看外挂是否依赖只在开发沙盒里才有的文件或工具。还有开发预算时，`go` 可以让开发 Agent 接着改。

### 强行终止后留下了容器或属主不对的文件

尽量用 `hb-host stop` 停止。进程被强杀之后：

```sh
docker ps -a --filter label=hb.run --format '{{.ID}} {{.Names}}'     # 看有没有残留的容器
docker rm -f <容器 ID>                                                # 确认后删除
```

状态文件夹里出现属于 root 的文件时（Docker 以 root 运行的机器上可能发生），用一个容器把属主改回来，不需要 `sudo`：

```sh
docker run --rm -v "$PWD/state:/s" python:3.12-bookworm chown -R "$(id -u):$(id -g)" /s
```

## 日志在哪 {#logs}

路径都相对于项目文件夹。`NNNN` 是四位序号。

| 想看什么 | 位置 |
|---|---|
| 后台 `go` 的进度和报错 | `state/go.log` |
| 接入检查 | `state/check/cNNNN/`，其中 `runs/rNNNN/` 是那次试跑 |
| 基线和开发阶段的试跑 | `state/dev/runs/rNNNN/` |
| 交付检查的试跑 | `state/dev/trial/runs/rNNNN/` |
| 考试的运行 | `state/exam/xNNNN/runs/rNNNN/` |
| 开发 agent 自己的输出 | `state/sessions/sNNNN/agent.stdout`、`agent.stderr` |
| 开发 agent 的工作区和笔记 | `state/workspace/` |
| `research-v2` 研究版本和子任务 | `state/researcher/versions/` 和 `state/workspace/research/workers/`；没有委派时可能没有子任务目录 |
| 外挂的各个版本 | `state/harness/versions/vN/` |
| 每个模型请求的记录 | `state/model-requests.jsonl` |
| 验题（`tasks check --run`） | `task-check/<时间>/<题号>/` |
| 报告 | `state/report/report.md`、`report.json` |

一次运行的文件夹（`runs/rNNNN/`）里：

| 文件 | 内容 |
|---|---|
| `out/` | 做题的全部产出，包括交卷文件 |
| `score/` | 判卷的输出 |
| `run.stdout`、`run.stderr` | 做题过程的输出 |
| `score.stdout`、`score.stderr` | 判卷过程的输出 |
| `invalid.stdout`、`invalid.stderr` | 无效判定的输出 |
| `usage.json` | 这次运行的模型用量和请求参数 |
| `record.json` | 这次运行的记录：题目、版本、分数、是否有效 |

不知道某次运行在哪个文件夹时，`hb-host view` 生成的网页里“运行记录”一节列出了每次运行的路径。
