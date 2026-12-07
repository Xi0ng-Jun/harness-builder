# harness-builder

## 它做什么

输入分成练习和考试两侧的 Harbor 题目、做题与开发产品（`dsh`、`claude-code`、`codex` 或站点 `adapter` 接入的产品）、做题与开发模型、参考资料，以及时间和模型请求预算。开发 agent 在断网沙盒里只修改外挂（`harness`），**能看到**练习题（不含 `tests/` 和 `solution/`）、参考资料和练习/基线运行记录。开发 agent **看不到**考试题、参考解和考试记录，也改不了做题模型、研究员固定的设置和判卷程序。开发结束后冻结交付版并在新环境试跑一道练习题，再在保留的考试题上对比交付版、初始原版以及（可选的）不许调用模型的对照。最后输出带对比汇总表的只读网页快照（`view`）、带对比汇总表与账本序号的中文报告（`report`），并可通过 `export` 导出通过验收的外挂供下一轮（`[solver] harness = "..."`）或单独复用。

## 安装与环境

```sh
git clone -b feat/hb-product https://github.com/Xi0ng-Jun/harness-builder.git
cd harness-builder
python3 -m venv .venv
. .venv/bin/activate
python3 -m pip install -e .
```

不安装也能直接运行：把下面的 `hb-host` 换成 `PYTHONPATH=<克隆目录>/src python3 -m harness_builder`。

本机需要 **Python 3.12+**。适用环境分三档：

1. **共享 Linux x86_64 服务器**：完整支持，需 Docker（用户在 `docker` 组且当前 shell 对 `/var/run/docker.sock` 可写）、**Harbor 0.24.0**、可访问的**模型服务**（密钥只通过环境变量提供，不写进任何文件）。
2. **个人 x86_64 Linux / WSL2**：按同样步骤配置好 Docker 与 Harbor 后可完整运行；只读题目检查（`tasks check`）不依赖容器。
3. **不支持的题目镜像**：不承诺支持镜像内缺少 `python3` 或非 glibc（例如 musl / Alpine）的题目镜像。

安装后用内置命令准备做题/开发运行包文件夹（基于公开镜像 `node:24.20.0-bookworm-slim`，并在断网、去掉系统 Node 的环境下自检）：

```sh
hb-host product install claude-code /data/hb-runtimes/claude-code
hb-host product install dsh /data/hb-runtimes/dsh
hb-host product install codex /data/hb-runtimes/codex
```

`site.toml` 中默认开发沙盒镜像可用公开镜像 `python:3.12-bookworm`，`[models]` 可用 `auth = "x-api-key"` 或 `"bearer"`（OpenAI Responses / Codex 常用 `"bearer"`）简化认证头配置，也支持用 `developer_upstream_url` / `developer_upstream_key_env` / `developer_auth` 为开发侧单独配置上游服务（详见[站点与项目配置](docs/project-setup.md)）。

## 完整流程

全局选项 `--site`、`--scenario`、`--state`、`--json` 都放在**子命令前**（例如 `hb-host --site /srv/hb/site.toml setup`）。第一次上手可先用 `hb-host new my-project --example tiny`，跟着项目里的 `README.md` 跑通练习基线。选用命名题集（如 ALW / ADB）见[题目检查](docs/task-preflight.md)，接入自建做题产品见[加一个做题产品](docs/add-a-product.md)。

```sh
hb-host product install claude-code <目录>  # 准备 claude-code 运行包；可按需再装 dsh 或 codex
hb-host new my-project      # 建项目并生成 project.toml（无站点文件时也生成 site.toml）；不花额度
cd my-project               # 填好配置，把题目放进 tasks/<题号>/、参考资料放进 materials/
hb-host tasks new <题号>    # 可选：生成 Harbor 题目骨架（可加 --tasks DIR）；不花额度
hb-host doctor              # 检查 docker、harbor、project.toml、密钥与运行包（加 --model 实测模型）；不花额度
hb-host setup               # 生成场景目录 scenario/，改了配置可重跑；不花额度
hb-host tasks check         # 只读检查两侧题目能否接入，几秒钟；不花额度
hb-host tasks check --run   # 在 Harbor 里试跑参考解、空答案、重判和产品启动（单题可加 --wrong DIR 检错样例）；不花模型额度
# 无人值守串联执行（也可逐条手动运行下面的单步命令）：
hb-host go                  # 依次执行 check -> baseline -> develop（可自动续开）-> deliver -> report；默认停在 exam 前
hb-host go --until baseline # 或 --until develop / --until deliver；停在指定阶段前/后并写报告
hb-host go --exam           # 包含一次性最终考试（同一状态目录仅考一次；不可与 --until 同时使用）
hb-host go --detach         # 后台运行，输出写入 <state>/go.log；可用 status 查看、stop 叫停
# 或手动单步执行：
hb-host check               # 试跑 1 道练习题和沙盒探针；花少量做题模型额度
hb-host baseline            # 用初始原版跑练习题基线（须在 develop 前）；花单独额度，题多时可跑较久
hb-host develop             # 启动或继续开发会话；花开发预算，可跑数小时
# 运行进行中，在另一个终端查看或控制：
hb-host status              # 一屏查看 go 与当前持有者、预算、运行（含无效数）、交付和考试结果
hb-host view                # 生成只读网页快照 hb-view.html（含考试对比汇总、差值、花费列与行内上游错误提示）
hb-host stop                # 叫停正在进行的 go 或开发会话（在跑的任务先收尾）
hb-host deliver             # 冻结最后交付版并在新环境试跑 1 道练习题；花 1 次做题额度
hb-host exam                # 在保留的考试题上对比各对象；花考试额度，可跑数小时
hb-host report              # 生成并打印中文 report.md（置顶对比汇总表与上游错误）和 report.json（带账本序号）
hb-host export DIR          # 只读导出通过验收的外挂到 DIR/harness/ 并生成 DIR/README.md（可在下一轮 project.toml [solver] harness 复用）
```

## 出问题看哪里

状态目录 `<state>` 默认是项目里的 `state/`：

- `tasks check --run`：项目内的 `task-check/<UTC时间>/`（`summary.json`、每题子目录里的 `harbor.log`，失败时看 `traceback.txt`）。
- `check`：`<state>/check/cNNNN/`（先看输出提示的失败步骤；运行在 `runs/rNNNN/` 下的 `run.stderr`、`score.stderr`、`usage.json`，沙盒探针在 `sandbox/logs/`，判卷私有输出在 `<state>/private-scoring/check/cNNNN/`）。
- `baseline` 与 `develop`：会话日志在 `<state>/sessions/sNNNN/`；运行记录在 `<state>/dev/runs/rNNNN/`（`out/`、`score/`、`run.stderr`、`score.stderr`、`usage.json`）。
- `deliver`：试跑记录在 `<state>/dev/trial/runs/rNNNN/`（未通过时看 `deliver` 或 `hb-host status` 给出的原因）。
- `exam`：`<state>/exam/xNNNN/runs/rNNNN/`（中断后重跑 `hb-host exam` 或 `hb-host go --exam` 续考，或 `hb-host exam --close` 按现状结束）。
- `go --detach`：`<state>/go.log`（后台运行的标准输出与错误日志；`go.lock` 记录当前 `go` 进程 PID，可由 `hb-host status` 查看或 `hb-host stop` 停止）。
- 模型请求与总账本：`<state>/model-requests.jsonl` 和 `<state>/ledger/ledger.jsonl`（可用 `hb-host verify` 核对账本、材料与版本哈希）。

## 其他文档与工具

| 文件 | 回答什么问题 |
|---|---|
| [tiny 快速上手](src/harness_builder/examples/tiny/README.md) | 用自带两道教学题怎么从零跑到第一次 `baseline` 和 `view` |
| [站点与项目配置](docs/project-setup.md) | 怎么写 `project.toml` 和 `site.toml`，以及 `setup` 做什么 |
| [题目检查](docs/task-preflight.md) | 怎么静态查题、`--run` 跑什么、怎么用命名题集和 ALW 新旧对分 |
| [本地题库](docs/task-bank.md) | 怎么把共用考试题组（`exam_group`）和自己的练习题拼成一个项目 |
| [制题指南](docs/author-a-task.md) | 怎么用 `tasks new` 和 `tasks check --run --wrong` 把案例做成 Harbor 练习题 |
| [加一个做题产品](docs/add-a-product.md) | 怎么不改工具代码，用 `adapter` 接入新的做题产品 |
| [服务器验收手册](docs/server-acceptance.md) | 怎么在真实的 Docker + Harbor 服务器上逐步验收（含残留容器与 root 文件排查） |
| [本地离线演示](tools/offline_demo.py) | 没有服务器时，用从本克隆打出的 wheel 在本地离线走通一次完整流程（本地脚本代替 Docker、Harbor 和模型服务）；运行 `python3 tools/offline_demo.py WHEEL [--output-dir NEW_DIRECTORY]` |

下面几份是给**改工具或查内部设计的人**看的背景资料，普通使用者不必先读：

| 文件 | 内容 |
|---|---|
| [method-design.md](docs/method-design.md) | 方法设计：四个角色、六条规则、边界与取舍 |
| [scenario-interface.md](docs/scenario-interface.md) | 核心程序与场景目录 `scenario/` 之间的接口约定 |
| [harbor-adapter.md](docs/harbor-adapter.md) | `setup` 生成的 Harbor 场景内部结构与适配实现 |
| [dev-plan.md](docs/dev-plan.md) | 初始核心实现计划 |
| [dev-plan-boundary-onboarding.md](docs/dev-plan-boundary-onboarding.md) | 材料锁定、去问答、无模型对照和接入检查的设计记录 |
| [handoff.md](docs/handoff.md) | 核心初版工程交接笔记 |

另：[product-design.md](docs/product-design.md) 为产品化初始设计（§§1–9 保留原稿，§10 记录各阶段修订与现状）。
