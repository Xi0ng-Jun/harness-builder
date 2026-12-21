# harness-builder 产品化设计（2026-12-03 定稿）

> 历史设计，保留当时的技术取舍。项目现在的想法以 [core.md](../core.md) 为准。用户要先确定评分标准，配置和案例可以委托 Agent 准备。当前流程见[业务接入](../website/tutorials/connect.md)和[操作 Agent 手册](../skills/hb-operator/SKILL.md)。下面的早期命令不作为操作指南。

## 1. 背景和目标

现在的框架已经能无人值守地跑完一轮优化（ALW × Claude Code、ALW × DSH 两轮），但接入一个场景要手写约 3000 行代码，查看结果要手写脚本筛账本。目标是把它做成同事能自己用的命令行工具：

- 同事只写一份配置：考什么题、优化哪个 agent 产品、用哪个开发 agent 和模型、给什么材料、预算多少。
- 工具自动完成：检查题目、检查环境、跑基线、开发、交付、考试、出报告。
- 同事能随时看进度、每一版改了什么、分数和花费。

已定的三个选择（2026-12-03）：题目格式和跑题层用 Harbor；第一版由同事自己在命令行操作，不做网页服务和账号；用 Analog Design Bench（下称 ADB）验收“换场景不写代码”。

**验收标准**：接入 ADB 时，除一份题集数据文件和一份项目配置外，不新写任何代码，就能走通题目检查、接入检查和基线。写了多少代码，就是量出来的缺口。

## 2. 同事怎么用（完成后的样子）

```
hb-host doctor                 # 检查这台服务器：Docker、Harbor、产品运行包、模型网关
hb-host new my-project         # 生成一个项目目录和配置模板
（编辑 my-project/project.toml）
cd my-project
hb-host tasks check            # 逐题检验：参考答案得高分，空答案得低分
hb-host setup                  # 由配置生成场景目录，打印预计的运行次数和时长上限
hb-host check                  # 接入检查（已有）
hb-host baseline               # 基线（已有）
hb-host develop                # 开发（已有）
hb-host view                   # 生成一个网页文件：进度、版本、差异、分数、花费
hb-host deliver / exam / report   # 已有
```

配置文件 `project.toml` 的样子：

```toml
name  = "adb-dsh"
state = "/localdata/<用户>/hb/adb-dsh"      # 状态目录

[tasks]
taskset  = "analog-design-bench"            # 题库里的名字，或 path = "<题目目录>"
practice = "practice"                       # 题集里定义好的一组题，或题号列表
exam     = "exam"

[solver]                                    # 被优化的做题 agent
product = "dsh"
model   = "deepseek-v4-1-flash"
hours_per_task = 2
settings = { reasoning_effort = "max" }

[developer]                                 # 开发 agent
product  = "claude-code"
model    = "deepseek-v4-1-flash"
hours    = 48
requests = 12000

[materials]
paths = ["./materials"]

[exam]
repeats = 1
```

服务器的事实（Harbor 路径、产品运行包目录、题库目录、网关地址和密钥的环境变量名）放在单独的 `site.toml`，一台服务器写一次，`doctor` 负责检查。

## 3. 结构：四块东西

| 块 | 是什么 | 现状 | 这次做什么 |
|---|---|---|---|
| 核心 | 规则：考题隔离、账本、版本快照、模型出口、沙盒、交付、考试、报告 | 已有，`src/harness_builder/`，约 4100 行 | 基本不动，只加命令 |
| 通用 Harbor 接入 | 做题、判卷、进环境、无效判定四条命令的通用实现 | 没有；现有两套是 ALW 专用 | 新写，以 DSH 那套为底 |
| 产品适配 | 每个 agent 产品怎么启动、怎么让固定设置生效 | 混在两套接入里 | 拆成 `claude-code` 和 `dsh` 两个 |
| 题集 | 一批 Harbor 格式的题目加一份数据文件 | 只有 ALW，写死在代码里 | ALW 和 ADB 各一份数据文件 |

**自己写与用现成的**：核心和模型出口自己写（调研确认没有等价物）；起环境、启动 agent、收卷、判卷交给 Harbor 0.24.0；轨迹浏览用 Harbor 自带的查看器；进度和版本历史的网页自己写。

### 3.1 通用 Harbor 接入

四条命令对任何 Harbor 格式的题集都相同，题集只提供数据。

- **做题（run）**：沿用 DSH 那套做法并去掉 ALW 和 DSH 的写死项。
  - 用一个自定义的 Harbor agent 在题目容器里直接执行外挂的 `start`。
  - 容器断网；模型调用经 Unix socket 转到主机上的模型出口；启动前用 `docker inspect` 核对隔离。
  - 工作目录、CPU、内存、agent 时限读 `task.toml`；交卷位置读 `task.toml` 的 `artifacts`。
  - 这一步不判卷，产物放进 `HB_OUT/artifacts/`。
- **判卷（score）**：起一个 Harbor 任务，自定义 agent 只把产物放回题目声明的交卷位置就退出，然后由 Harbor 自己的判卷器判。这样用的就是基准原生的判卷路径。
  - Harbor 的整个任务目录放进不给开发 agent 看的 `HB_PRIVATE_SCORE`。
  - 默认只把分数公开；题集可以列出另外可公开的判卷输出（ALW 现有的那份清单）。
- **进环境（enter）**：同样起一个 Harbor 任务，agent 只执行给定命令，判卷关闭。这样镜像、环境变量、资源与做题时完全一致。
- **无效判定（invalid）**：通用条件是 agent 没启动、环境没起来、没有模型请求、等模型的时间占比过高；产品提供“固定设置应当产生的请求参数”；题集可加一个脚本判断判卷器自身出错。

**准入条件**：题目必须声明交卷位置（`artifacts`），或由题集数据给出。判卷器要检查容器内部状态而没有交卷文件的题目，本版不接。

**题集数据文件**的内容：题目目录、分组、预先定义的几组题（练习、考试、备用）、镜像构建参数、可公开的判卷输出清单、可选的判卷替换脚本。ALW 先保留 `alw verify` 作为替换脚本，等证实原生判卷给出相同分数后去掉。

### 3.2 产品适配

每个产品一个目录，提供：

- `product.json`：启动器位置、接受哪些固定设置、每个设置应当产生的请求参数、查版本的命令、可选的可编辑源码清单。
- 启动器：把模型地址、密钥、模型名和固定设置写成产品自己的配置，再启动产品。它是只读的，外挂改不了。
- 初始外挂（`start` 和说明）。
- 开发 agent 角色的启动命令（先只有 Claude Code）。

**产品怎么进题目容器**：把产品做成一个自带运行时的目录，只读挂进容器，不为每个产品重建每道题的镜像。`hb-host product install <名字>` 在服务器上准备一次这个目录（需要联网，校验哈希）。开发沙盒用同样的办法挂入开发产品。

**Claude Code 从现有做法迁到直接启动**。现有做法依赖 ALW 镜像里预置的转发程序，换基准就不能用；Harbor 内置的 Claude Code 适配在断网时会尝试联网安装。代价是新旧 ALW × Claude Code 的运行不能直接比较，旧接入保留到新路径验证完。

Codex 等更多产品放在后面：加一个产品目录，并让模型出口能读 OpenAI Responses 格式的用量。

### 3.3 题目检查 `tasks check`

对每道题依次做，结果记入一份检查记录：

1. 读 `task.toml`：单步、Linux、有交卷位置、判卷模式。
2. 用 Harbor 的 `oracle`（执行题目自带的参考答案）跑一次，记分数。
3. 用 Harbor 的 `nop`（什么都不做）跑一次，记分数。
4. 把第 2 步的产物交给我们的判卷命令，分数应与第 2 步相同。
5. 在题目镜像里试产品能否启动（`python3`、产品的查版本命令，按题目指定的用户）。

通过的条件：空答案有数值分数，参考答案分数高于空答案，第 4 步与第 2 步一致，第 5 步成功。没有参考答案的题集（ALW）用一份已有的产物代替第 2 步。

### 3.4 查看 `view`

只读状态目录里的文件，**不写入状态目录**，所以可以对正在进行的开发使用。输出一个不依赖网络的 HTML 文件：

- 现在在做什么、已用时间和请求数、离上限多远。
- 版本时间线：保存时间、说明、是否被提名。
- 相邻版本的文件差异（标准库 `difflib`）。
- 每个版本在各练习题上的实跑分数；单独判卷的分数另列。
- 考试结果表和各项花费。
- 每次运行的目录位置，以及用 Harbor 查看器看轨迹的命令。

### 3.5 内置考题和自带开发题

- 题库是服务器上的一个目录，每个题集一个子目录。仓库里带 ALW 和 ADB 的题集数据文件；题目内容不进仓库。
- 一个项目可以从题库取考题、从自己的目录取练习题，`setup` 把它们合成一个场景。核心现有的划分规则（同组的题不能跨两边）照常生效。
- `setup` 按题面内容查重，拒绝与考题相同的练习题。
- 题库记录每组考题被哪个项目在什么时候用过，`tasks list` 显示使用次数。

### 3.6 把自己的 case 变成题目

第一版不做新的运行时。提供一份说明文档，同事把它交给自己的编码 agent，由 agent 按模板把“题面、输入文件、怎么判对错”包成 Harbor 题目；同事必须给一份正确答案和一份错误答案，用 `tasks check` 验收。接过几个真实 case 之后，再决定要不要做成命令。

## 4. 代码放哪

```
src/harness_builder/
  project.py            读 project.toml 和 site.toml（tomllib）
  setup.py              由配置生成场景目录
  tasks_check.py        题目检查
  view.py               生成网页
  doctor.py             服务器检查
  harbor/files/         run.py score.py enter.py invalid.py common.py
                        hb_agents.py isolation.py container/{entry,forward}.py
  products/claude_code/ product.json 启动器 harness/
  products/dsh/         product.json 启动器 harness/
tasksets/alw.toml  tasksets/alw_score.py  tasksets/analog-design-bench.toml
```

`setup` 把 `harbor/files/`、产品启动器和题目目录**复制**进场景目录，所以场景目录自包含，核心照旧对它算哈希并记录。产品运行包体积大（DSH 约 1.2 GB），放在场景目录之外，以内容哈希命名并记进场景配置。

要改的现有文件：`cli.py`（`--scenario`、`--state` 改为可省略，默认取当前项目；加新命令）、`scenario.py` 和 `sandbox.py`（开发沙盒多一个只读的产品挂载）、`pyproject.toml`（把 `harbor/files/` 和 `products/` 打进安装包）。

复用的现有代码：

- `experiments/alw-dsh/transport/{run.py,dsh_agent.py,isolation.py,container/}`：通用做题命令的底。
- `experiments/alw-dsh/route/launch.py`、`v0/`、`product/stage-image.sh`：DSH 产品适配。
- `scenarios/alw/container/claude_guard.py`、`harness/`：Claude Code 产品适配。
- `scenarios/alw/score.py` 的公开清单和私有目录处理、`invalid.py`、`common.py` 的清理逻辑。
- `scenario.score_value`、`harness_repo.tree_hash`、`report.build`：`view` 和 `setup` 直接调用。

`scenarios/alw/`、`experiments/alw-dsh/` 和它们的测试在新路径验证完之前原样保留。

## 5. 实施顺序

新分支 `feat/hb-product`，从 `hb-dsh-alw`（`974f8e6`）分出。每步一个提交；第一次推送前问用户。服务器上另开一份代码副本，**不碰正在进行的 DSH 开发的状态目录和场景目录**。

| 步 | 内容 | 怎么算完成 |
|---|---|---|
| 0 | 把本设计存为 `docs/product-design.md` | 入库 |
| 1 | `view` | 本机用桩场景的状态目录生成网页；服务器上对正在跑的 DSH 开发生成一次，状态目录无任何改动 |
| 2 | 通用做题命令和 Claude Code、DSH 两个产品适配 | 本机测试通过（假 Harbor，真实的两段 socket 转接） |
| 3 | 通用判卷、进环境、无效判定 | 本机测试通过 |
| 4 | `project.toml`、`site.toml`、`doctor`、`new`、`setup`、`product install` | 本机由配置生成的场景目录能被核心加载 |
| 5 | `tasks check` 和两份题集数据文件 | 本机测试通过 |
| 6 | 服务器：ALW × DSH 走新路径 | 一道练习题的 `check` 全部走通；判卷分数与旧路径对同一份产物的分数相同 |
| 7 | 服务器：ADB 验收 | `tasks check`、`check`、3 道题的 `baseline` 走通；统计为 ADB 新写的代码行数 |
| 8 | 题库、内置考题、使用记录、查重 | 本机测试；用 ALW 备用的 14 道题建一组内置考题 |
| 9 | “把 case 变成题目”的说明文档 | 用一个编造的小 case 走通 |
| 之后 | Codex 产品适配；其余可机械转换的芯片基准 | 另行安排 |

第 1 步先做，是因为它不依赖其余各步，而且 DSH 开发正在进行，马上用得上。

### 5.1 谁来写代码（用户 2026-12-03 指定）

具体开发派给本机 WSL 上 DSH 里的 `gpt-6.2-astra`；本会话负责写任务书、审查、测试、提交和向用户汇报。

- **工作树**：`git worktree add <主仓库>/.worktrees/hb-product -b feat/hb-product 974f8e6`。DSH 只在这个工作树里写。
- **怎么调用**：`dsh headless`，一次一个任务，后台运行，输出存日志。
  - 无头模式的默认模型是 `deepseek-flash`。用 `--patch` 叠加一个小配置文件，内容取自网页模式现有配置里的两项：`codeyizhan` 提供方（含 `gpt-6.2-astra`）和默认模型（`gpt-6.2-astra`，推理强度 `high`）。文件只含密钥的环境变量名，不含密钥，放在本工作树未入库的 `var/dsh-dev/` 下。不改用户的 DSH 配置。
  - 权限用 `--permission-mode workspace-write --approval-policy never`：只能写工作树。
  - 修改意见用 `--session-id` 接着同一个会话发。
- **先做一次连通测试**：让它回答一句话，从输出确认实际响应的模型是 `gpt-6.2-astra`。不通就停下来告诉用户，不换别的模型顶替。
- **每步的任务书**包含：目标和完成标准、设计文档里对应的小节、要读的现有文件、不许动的东西（`scenarios/alw/`、`experiments/alw-dsh/`、核心的规则逻辑）、本机限制（只用标准库、不跑 Docker、不联网、`pytest` 单进程且只跑相关文件）、结束时要报告什么。
- **每步收尾由本会话做**：读完整差异，自己重跑测试，通过后提交；不通过就把具体问题发回同一个 DSH 会话。DSH 不提交、不推送。
- **内存**：同一时间只跑一个 DSH 任务（本机 7.8 GB）。
- 第 0 步（存设计文档）由本会话直接做；第 1 步起派给 DSH。服务器上的第 6、7 步仍由用户转贴命令。

## 6. 只能在服务器上确认的事（便宜的先做）

1. ADB 的 50 个 `task.toml` 能否被 Harbor 读取，是否声明了交卷位置和判卷模式。Harbor 不读 `tasks/defaults.toml`，写在那里的字段会丢。
2. 在 ADB 和 ALW 的题目镜像里，挂入的 node、`python3`、Claude Code 能否由题目指定的用户执行。musl 系统的镜像跑不了 glibc 的 node。
3. `oracle` 和 `nop` 在两道 ADB 题上能否跑通，断网时镜像能否重建。
4. ALW 原生判卷与 `alw verify` 对同一份产物的分数是否相同。
5. 非 root 用户在断网容器里能否使用 Unix socket 和密钥文件。
6. 多个 Harbor 进程同时构建同一个镜像是否冲突。
7. Claude Code 直接启动后，模型出口记录到的请求参数是否与旧路径相同。
8. 现有镜像里的 Claude Code 2.1.302 能否原样取出作为运行包。

任何一项不成立都先停下来改设计，不绕过去。

## 7. 验证

- **本机**：主检出的 `.venv/bin/python`，`PYTHONPATH=src`，单进程 `pytest`，不跑 Docker。现有 295 项测试保持通过；新增 `tests/test_harbor_adapter.py`（由 `experiments/alw-dsh/transport/tests/test_transport.py` 移植）、`test_setup.py`、`test_tasks_check.py`、`test_view.py`、`test_project.py`。
- **端到端（本机）**：用桩场景走 `new → setup → check → baseline → develop → view → deliver → exam → report`。
- **服务器**：第 6、7 步和第 6 节的各项，命令由用户转贴，每段不超过 600 字节，只读查询和新目录里的运行，输出存文件。

## 8. 这一版不做的

- 网页服务、账号、任务排队。
- 判卷器检查容器内部状态而没有交卷文件的题目。
- 需要商业 EDA 工具或许可证服务器的题目（题目容器断网，办法未定）。
- 只给汇总分数的第三个划分、开发工作区自动 git 提交（VeRO 的做法，等实际需要再加）。
- 在模型出口强制固定设置（现在只记录并在无效判定里核对）。

## 9. 要用户知道的两点

- **ADB 的题目内容许可是 CC BY-NC 4.0（仅限非商业使用）**。内部研究验收可以用；把它作为对同事开放的内置题库之前要确认用途合规。
- **ADB 的练习题和考题怎么划分要先定**，而且要在看到任何结果之前定。我会按电路族分组提一个方案交用户确认。

## 10. 修订记录（2026-12-07）

正文是 12 月 3 日的定稿，保持原样。下面是实施中与正文不同的地方，以这一节为准。命令的现行用法见 `project-setup.md`、`task-preflight.md` 和 `server-acceptance.md`。

**保留一项检查的标准。** 使用者是自己服务器上的同事，题集是他们自己的。要防的只有沙盒里的开发 agent，它会走捷径，但不是攻击者。一项检查只有在保护下面四条之一时才保留：

1. 考题、答案和考试结果不到开发 agent 手里；
2. 做题模型、固定设置和预算由研究员定，外挂改不了；
3. 分数来自基准自己的判卷器，判的是交上来的东西；
4. 记录如实。

主机一侧的报错把文件、键、值和原因说全；只有进开发沙盒的输出才裁剪。

**与正文不同的地方：**

| 正文 | 现在 | 原因 |
|---|---|---|
| §2 `hb-host product install <名字>` 联网准备运行包并校验哈希 | 已实现 `hb-host product install <name> <dest>`（内置 `claude-code`、`dsh`）：基于 `node:24.20.0-bookworm-slim` 容器安装、透传代理 `-e VAR`（不落盘、不进 argv）、校验 DSH SHA-512 与 `source-lock.json`、断网去 Node 自检后原子替换；支持 `--json` | 同事在普通环境无需依赖私有镜像或手工组装运行包 |
| §2 `site.toml` 一台服务器写一次 | 依次找 `--site`、环境变量 `HB_SITE`、项目文件夹、`~/.config/harness-builder/site.toml`；`[models]` 新增可选 `auth = "x-api-key" \| "bearer"` 简化认证头；`gateway_wait_share_max` 设为可选 | 让“写一次”成立并降低常见网关配置出错率 |
| §3.1 无效判定：等模型的时间占比过高 | `invalid.py` 仅在 `meta.timed_out is True` 且配置了 `gateway_wait_share_max` 时才判等待占比超时 | 避免正常提前结束的运行因模型耗时比例高被误判为 `invalid` |
| §3.1 给开发 agent 看的练习题文件（未写明范围） | 练习题的整个文件夹，去掉 `tests/` 和 `solution/` | 开发 agent 本来就能进入练习题的环境，环境定义不必藏 |
| §3.3 `tasks check` 一条命令做五步 | `tasks check` 只读题目；`tasks check --run` 在 Harbor 里跑参考解、空答案、重判和产品启动 | 读题几秒钟、不要 Docker，值得单独先做 |
| §3.5 `setup` 按题面内容查重 | 相同：两侧有字节相同的 `instruction.md` 时拒绝 | — |
| §3.5 题库记录使用情况 | 题库文件夹里一份 `usage.jsonl`，每个项目每个题组一行 | — |
| §4 `doctor.py` 单独一个模块 | `doctor` 在 `project.py` 里；另有 `product_install.py`（内置运行包安装）、`runtime.py`（产品描述）、`task_toml.py`（父目录 `defaults.toml` 自动合并继承）、`bank.py`、`task_catalog.py`；`doctor` 同时无子进程检查本地 Docker socket 写权限 | 都很短；提前暴露 `docker` 组权限未生效问题 |
| §4 `setup` 不覆盖已有场景（未写明） | `setup` 可以反复运行，只替换自己生成的场景；划分已锁定而被改动、或状态目录正在使用时当场拒绝 | 改一个模型名不应当新建项目 |
| §5 第 6、7 步在第 8、9 步之前 | 第 8、9 步已先在本机做完；第 6 步（`tiny` 与无私有镜像的干净同事路径）与第 7 步（`analog-design-bench` 50 题静态 `tasks check` 与单题 Harbor 动态 `tasks check --run`）真实服务器验收已于 2026-12-07 完成；ALW 等价性复跑与内置 Codex 产品支持延后 | 见下 |
| §5.1 开发派给 DSH 里的 `gpt-6.2-astra` | 12 月 4 日起由子代理写代码，主会话写任务书、审查、测试、提交 | 用户指定 |
| §9 ADB 的划分要先确认 | 清单标为 `status = "proposed"`，可以使用，`setup` 和 `tasks check` 打印一行提醒 | 确认是人的决定，不用抄哈希来表达 |
| §4 阶段 1 不依赖彩排的 6 项修复（接管后首轮） | `cli.main` 对 `check`/`baseline`/`develop`/`deliver`/`exam` 强制校验 `setup.require_current`（豁免 `exam --close` 与显式 `--scenario`/`--state`），`setup` 拒绝模型占位符并打印 `solver_time` 与短于 `hours_per_task` 的题；`doctor` 查 Harbor `0.24.*`、`project.toml` 未填 `<...>`（忽略未用产品）并支持 `--model [NAME]` 发 1 次最小请求；`PROJECT_EXAMPLE` 时限调为 `hours_per_task=2`、`developer.hours=24`/`requests=6000`、`score_seconds=1800`、`enter_seconds=600`、`run_budget.requests=1000` 并注明首次镜像构建计入时限；容器测试默认镜像改为 `python:3.12-bookworm`；修复 `README.md` 断链与 §10 描述 | 在彩排前消除会静默跑错配置/超时的已知缺陷，并去掉对私有镜像和断链文档的依赖 |
| §4 阶段 2 无人值守串联（`hb-host go`） | 新增 `go.py` 与 `hb-host go [--until baseline\|develop\|deliver \| --exam] [--sandbox container\|local] [--materials DIR]... [--detach]`，复用 `check.run`/`baseline.run`/`DevSession.run`/`delivery.check`/`exam.run`/`report.write` 与单一 `Gateway`；使用独立 `go.lock` 配合各步 `busy.lock`，按账本跳过已完成阶段并支持中断续跑；开发未交付且时间/预算有余时自动续开会话，交付试跑失败回流开发（按 `designation` 序号避免重复试跑旧版，防 `requests == 0`/超时/无上限空转）；默认停在考试前，显式 `--exam` 仅允许一次考试；`--detach` 写入 `<state>/go.log`，`status` 与 `stop` 全程兼容 | 减少长时任务下的人工值守切换，同时保持账本可恢复与考试一次性边界 |
| §4 阶段 3 结果导出、外挂复用、对比表与中文化 | 新增只读 `hb-host export DIR`（`cli.py`/`delivery.py`/`display.py`，豁免 `NEEDS_CURRENT_SCENARIO` 与 `--scenario`，校验账本与版本哈希后导出用户可写且保留可执行位的 `DIR/harness/` 与中文 `DIR/README.md`，支持 `--json`）；`project.toml` `[solver]` 新增可选 `harness = "<dir>"`（`project.py`、`setup.py`、`doctor` 与 `setup.require_current` 覆盖并追踪自定义初始外挂哈希）；`report.md` 置顶 `## 对比汇总` 并将全文中文化（`report.json` 保持向后兼容并增补 `exams[i].comparison`），`view.py` 考试表同步加入 `相对基线` 与 `耗时`/`请求数`/`Token` 列；`docs/task-bank.md` 译为中文并扩展 `tools/offline_demo.py`（Round 1 `export` + Round 2 `[solver] harness` + `go --until baseline`） | 支持多轮迭代复用已交付外挂、直观对比各对象成绩与花费，并统一用户可见报告与文档语言 |
| §3.1 / §4 阶段 1 彩排后 3 项收口（M3R） | 基于真实服务器 `tiny` 彩排证据，经 Claude Fable 5.2 只读复核拍板：（1）`gateway.py` `Usage` 新增 `successful_responses`（完整读完 2xx 响应体才计 1）并修复 `429`/`5xx` 兼读失败时 `upstream_errors` 双计；`harbor/files/invalid.py` 仅在 `successful_responses == 0` 且 `upstream_errors > 0` 时判无效（非 429 的 4xx 错仍计有效 0 分）；`check.py` 与 `docs/scenario-interface.md` 同步；`report.py` 与 `view.py` 在不改 `COUNTERS` 和表头列结构的前提下展示 `upstream_errors`；（2）彩排 100% 请求落入单一固定参数组，保持 `invalid.py` 逐请求严格检查不变；（3）保持 `harness_repo.py` 与 `entry.py` 不变，在 `docs/server-acceptance.md` §7 增补 `--filter label=hb.run` 与一次性 `python:3.12-bookworm` `chown -R` 排障命令；另在 `display.py: status_text` 显示非零 `invalid` 计数，并在 `products/dsh/harness/MANIFEST.md` 补全 `stdin`-only 无参启动与 `cordis.patch.json` 字段约定 | 在不误伤外挂自身 4xx 错误的前提下识别上游故障并重跑，保留严格设置防线，同时降低新会话踩空探测损耗 |
| §4 阶段 4 开发 agent 可选与独立上游（M4） | （1）产品描述文件夹（`runtime.py`）新增可选 `"developer"` 键（校验同级文件名与存在性），抽出 `program()` / `runtime_problem()` / `developer_products()`；内置 `claude-code`（修正 `developer.py` 为同级 `from launch`）与 `dsh`（抽出 `launch.route()` / `environment()`，新增无固定设置、只接空参或 `--effort high\|max` 的 `dsh/developer.py`）均声明 `"developer": "developer.py"`；（2）放开 `project.py`、`setup.py`（将描述文件夹顶层文件落盘至 `scenario/developer/`，在 `site.json` 记 `developer_product` / `developer_adapter` / `developer_adapter_sha256` 并纳入 `require_current` 过期校验）、`develop.py`（去除 `hb-claude` 改写，读 `scenario/developer/product.json`）和 `sandbox.py: install_bin(developer=...)` 的四处 `claude-code` 写死，并在 `scenario.py` 增加 `developer.product` / `developer.adapter` 校验；（3）`site.toml` `[models]` 支持扁平可选的 `developer_upstream_url` / `developer_upstream_key_env` / `developer_auth` / `developer_upstream_auth_header` / `developer_upstream_auth_prefix`（`url` 与 `key_env` 各自回退，认证头/前缀成对回退且显式 `developer_auth = "x-api-key"` 可覆盖做题侧 `bearer`）；`gateway.py` 按凭据 `upstream` 角色（`"solver"` / `"developer"`）分别路由与脱敏，日志与 `close()` 仅在 `"developer"` 角色时记 `"upstream": "developer"`；`doctor --model` 在配置独立上游时分别探测做题与开发上游；`scenario.py`、`develop.py`、`check.py` 与 `alw_parity.py` 使用 `secret_envs()` 隐藏全部密钥环境变量；同步更新 `docs/{add-a-product,project-setup,scenario-interface,harbor-adapter}.md` 与 `README.md` | 让 `dsh` 及任意带 `developer` 启动器的自定义 `adapter` 均可用于开发阶段，并支持开发侧与做题侧分离计费、认证或更换服务商 |
| §4 阶段 5 制题脚手架与错误样例重放（M5） | （1）`project.py` 新增不校验非空划分的原始 `[tasks] path` 读取辅助函数 `tasks_root_of()`（拒绝 `taskset`，允许 `exam_group`）；新增 `tasks_new.py`、`display.py: tasks_new_text()` 与 `hb-host tasks new TASK_ID [--tasks DIR]`（支持 `--json`），拒绝非法/保留题号 `defaults.toml` 与既有文件/目录/符号链接，若父目录有 `defaults.toml` 则校验并提示；生成留空 `instruction.md`（使未填骨架即被 `tasks check` 标出）、带 `schema_version = "1.4"` / `artifacts = ["/work/answer"]` / `[environment] workdir = "/work"` 且注释 `[agent] timeout_sec` 的 `task.toml`、`environment/Dockerfile`、`0o755` `solution/solve.sh`（`exit 1`）与 `0o755` `tests/test.sh`（初始化 `/logs/verifier/reward.txt` 为 `0`）；（2）`tasks_check.py` 与 `cli.py` 新增 `hb-host tasks check --run TASK --wrong DIR`（校验单题、`DIR/artifacts/`、声明交卷存在性、与 `--out`/`tasks/`/`materials/` 不重叠，允许与 `--reference`/`--score` 联用，并写入 `summary.json`）；`harbor/files/qualify.py` 将 `replay()` 参数化为 `phase='replay'`，在 `HB_WRONG_PRODUCT` 存在时于 `replay` 后、`product` 前执行 `phase='wrong'` 并在 `wrong < reference` 不成立时判错；（3）重写 `docs/author-a-task.md`（从 `hb-host new stock-demo --example tiny` 出发，用 `tasks new`、`samples/stock-wrong` 与 `tasks check --run --wrong` 替换旧 `sed` 重放流程，给出步骤失败对照表并延后电路判卷模板），同步更新 `tests/test_author_case.py`、`tests/test_tasks_check*.py`、新增 `tests/test_tasks_new.py` 及 `docs/task-preflight.md`、`README.md` | 让新题作者直接从标准骨架出发并用真实 Harbor `score.py` 链路验证判卷能区分错误答案 |
| §4 阶段 6 Codex 与 OpenAI Responses 用量（M6） | （1）模型出口（`gateway.py`）：`_UsageReader._object()` 展开 `object == "response"` 与 `response.*` SSE 事件封装（覆盖 `response.created` / `in_progress` / `completed` / `incomplete` / `failed`），`_usage()` 识别 Responses 用量并从 `input_tokens` 减去 `input_tokens_details.cached_tokens`（下限 0）写入 `cache_read_tokens`、保持 `output_tokens` 原值不重复计入推理 token；`PARAM_SKIP` 增补 `input`、`instructions`、`previous_response_id`、`conversation`、`prompt_cache_key`、`client_metadata` 防止多轮/元数据差异触发 `other` 溢出；`Gateway.ask()` 新增 `api="messages"|"responses"` 参数（`responses` 发往 `/v1/responses`，不带 `anthropic-version`）；（2）产品描述符与安装（`runtime.py` / `project.py` / `product_install.py` / `cli.py`）：`runtime.BUILT_IN` 新增 `codex`，`descriptor()` 校验可选 `"api"`（`"messages"` 或 `"responses"`，默认 `"messages"`），`doctor --model` 按做题与开发产品的 `api` 协议分别探测（仅在同模型、同上游且同协议时合并一次）；`product_install.py` 固定 `@openai/codex@0.169.0`，提取静态原生 ELF `bin/codex` 与 `bin/rg`（兼容 `vendor/$triple/bin/codex` + `codex-path/rg` 与旧路径，不含 Node）并执行断网去 Node `--version` 自检；`PROJECT_EXAMPLE` / `SITE_EXAMPLE`（注释保留 `[products.codex]`）与 `cli.py` 同步；（3）内置 `products/codex/`：`product.json` 声明 `"api": "responses"` 与 `reasoning_effort`（`low`/`medium`/`high`/`xhigh` -> `reasoning.effort`）；`launch.py` 为 `stdin`-only 无参启动器，剥离继承 `CODEX_*`/`OPENAI_*`，合并 `$HB_HARNESS/codex-home`（拒绝符号链接与 `auth.json`）至 `$HB_LOGS/codex-home`，通过 `-c` 锁定自定义 `hb` Responses provider（`HB_MODEL_KEY`、`supports_websockets=false`、`web_search="disabled"`、`analytics.enabled=false`、`otel.exporter="none"`）并省略已废弃的 `model_supports_reasoning_summaries`；`developer.py` 完全自包含、读 `$HB_BRIEF` 到 `stdin`、写 `$HOME/.codex` 并支持 `[]` 或 `--effort`；同步更新 `README.md`、`docs/{add-a-product,project-setup,harbor-adapter,scenario-interface,server-acceptance}.md` 与 `examples/tiny/README.md` | 支持以 Codex 作为做题与开发 agent，并在不依赖容器内 Node 运行时、不误触严格参数组检查的前提下准确计量 OpenAI Responses 用量 |

**现状（2026-12-07）。** 本机全量单进程 pytest（`560 passed, 3 skipped`）与全新安装 wheel 的 `tools/offline_demo.py`（`PASS`）全部通过。真实评测服务器上，不依赖任何私有 `ssap-alw` 镜像与 `SSAP_*` 环境变量的干净同事路径已端到端走通：（1）`hb-host product install claude-code`（自动识别原生 ELF 二进制）与 `hb-host product install dsh`（SHA-512 SRI 校验与 `source/` 导出）在代理环境下安装成功，并均通过 `--network none` 去 Node 离线自检；（2）`tiny` 教学项目使用 `python:3.12-bookworm` 开发沙盒及 `${ANTHROPIC_BASE_URL}` / `ANTHROPIC_AUTH_TOKEN`（`auth = "x-api-key"`），`doctor`（7/7 `ok`）、`setup` 与 `check --task example-practice --fail-fast`（`enter`、`score_empty`、`run_initial` `score=1 invalid=valid`、`score_again`、`sandbox` 5/5 隔离探针）全部 `ok`；（3）外部公开题集 `analog-design-bench`（50 道 SKY130 模拟电路设计题）通过 `taskset = "analog-design-bench"` 与 `<task_root>/defaults.toml` 自动合并继承（`environment_mode = "separate"`、`network_mode = "no-network"`）实现零代码接入，静态 `tasks check` 50 题全部通过（`50 tasks, 0 with problems`），单题 Harbor 动态校验 `tasks check --run sky130-ota-5t-gain40-pm60-noise50uv-pvt` 通过（`reference 1.0`、`nop 0`、`replay 1.0`、`product ok`）。阶段 1 不依赖彩排的 6 项修复及对应单元测试已在本轮完成并归档 `docs/next-phase-plan.md`（全量单进程 pytest 提升至 `570 passed, 3 skipped`，working-tree wheel `tools/offline_demo.py` 通过）；阶段 2（无人值守 `hb-host go`、`--until`/`--exam`、自动续开与交付回流、`--detach`、`status`/`stop` 及对应单元测试）已完成；阶段 3（`hb-host export DIR`、`[solver] harness` 覆盖与新鲜度校验、`report.md` / `view.py` 对比表与中文化、`docs/task-bank.md` 中文化、`tools/offline_demo.py` 两轮联调及单元测试）已完成并合入当前工作区；阶段 0 真实服务器 `tiny` 完整彩排已完成（`var/server/rehearsal.txt`），并据此完成 M3R 阶段 1 彩排后 3 项修复；阶段 4（产品描述可选 `developer` 启动器、放开四处 `claude-code` 写死、内置 `dsh/developer.py`、以及开发侧独立上游与凭据角色路由）与阶段 5（`hb-host tasks new` 题目骨架、`hb-host tasks check --run --wrong` 错答案重放校验、`docs/author-a-task.md` 重写及对应单元测试）均已完成；阶段 6（OpenAI Responses 用量解析与 `PARAM_SKIP`/`Gateway.ask`、`codex` 内置产品与 `@openai/codex@0.169.0` 断网无 Node 安装、按产品 `api` 协议探测及对应单元测试）已完成（全量单进程 pytest 提升至 `677 passed, 3 skipped`，working-tree wheel `tools/offline_demo.py` 通过），待推送与真实服务器 Docker/Codex 实机验收。

- **产品化封装与文档站点（2026-12-08）**：新增零依赖一键安装脚本 `install.sh`（支持 `--wheel`/`--ref`/`--uninstall` 及 Python 3.12+ 检查）、GitHub Releases 自动打包工作流 `.github/workflows/release.yml` 与安装脚本单测 `tests/test_install_script.py`；精简根目录 `README.md` 并新增工作流程总览图 `docs/assets/overview-flow.svg`；在 `website/` 搭建基于 VitePress 的中文产品文档站点（含交互式流程图、内置与自研实战教程、核心模块与排障手册）并配置 `.github/workflows/docs.yml` 部署至 GitHub Pages，原有 `docs/*.md` 与 §§1–9 保持原位不变。
- **文档重写与网页重做（2026-12-08）**：`website/` 全部页面、`README.md` 和 `docs/assets/overview-flow.svg` 按“读者照着做”重写：统一用“外挂、做题产品、开发 agent、练习题、考试题、材料”这一组词，每一步给出可复制的命令和应看到的输出，示例输出取自真实服务器彩排或标明为示意；导航改为“开始 / 教程 / 使用指南 / 参考”。`hb-host view` 的页面重做（`view.py`）：顶部先给结论（考试结果、交付版本、开发用量、版本数），再分“概览 / 版本 / 练习题 / 考试 / 花费 / 运行记录”六个分区，新增练习分数走势图、题目 × 版本分数格、考试对象对比卡和深浅色；原有信息和读取安全措施全部保留。版本差异不再固定与上一编号比较，改为与按文件内容推断的最接近的早期版本比较，因为系统不记录版本之间的派生关系（`HarnessRepo.save` 只按首次保存顺序编号）。新增 `tools/view_sample.py` 生成样例页。全量单进程 pytest `686 passed, 3 skipped`，working-tree wheel `tools/offline_demo.py` 通过。

- **发布前仓库精简与本地安装加固（2026-12-09）**：先将 `fb5f283` 归档至 `hb/archive/pre-slim`，随后移除早期实验与草稿文件（`experiments/`、`scenarios/`、`scripts/`、`alw_parity.py`、9 个旧测试及 4 份过程草稿），使 `tests/test_task_catalog.py` 自包含并清理 `docs/task-preflight.md` 对 `alw_parity` 的引用；加固 `install.sh`（默认 `HB_REF=main`、新增 `--local [DIR]` / `--remote` 与互斥校验、基于 `$0` 的防管道误触发本地源码自动检测、只读友好的 `$TMP_DIR/src-pkg` 非可编辑暂存及 `setuptools` 桥接）并扩展 `tests/test_install_script.py`；同步将 `README.md`、`website/` 与 `docs/server-acceptance.md` 安装引用切换至 `main` 并补充公司内部 Git 仓安装与 `product install` 说明，为推送 `main` 与 `v0.1.0` 做准备。
