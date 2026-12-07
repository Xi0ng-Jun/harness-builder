# harness-builder 下一阶段推进方案

## 背景

`hb-host` 的接入部分（安装、配置、查题、接入检查）已在真实服务器走通。优化主流程（`develop` → `deliver` → `exam` → `report`）在新路径上还没有真实跑过，离"方便、通用"还差四块：无人值守、结果导出与对比、可选的开发 agent、无代码制题。

这四块看起来远，实际多数是薄层：规则、隔离、Harbor 接入、运行包安装这些难的部分已经做完，下面每一步都是在现有模块上加一个命令或放开一处写死。真正不确定的只有制题，所以把它放在后面，等有真实案例再定形。

## 我替你定的几点（不同意请直接改）

1. 彩排用 `tiny` 教学项目，不用 ADB：两道题、公开镜像、几十分钟，只验证管道，不看分数。
2. 顺序：彩排 → 修会让结果出错的问题 → 无人值守 → 结果导出与对比 → 开发 agent 可选 → 制题 → Codex。
3. 开发 agent 可选时，一并允许开发侧用单独的模型服务地址和密钥。
4. 制题先做脚手架和"重放一份错误答案"，电路类判卷模板等第一个真实案例出现再做。

## 阶段 0：彩排（你在服务器上粘贴命令，我不改代码）

用现在已推送的版本即可。前提：验收时的站点文件、两个运行包、模型环境变量都还在，虚拟环境已激活。

```sh
hb-host new hb-rehearsal --example tiny && cd hb-rehearsal
sed -i 's/<做题模型名>/你的做题模型/; s/<开发模型名>/你的开发模型/' project.toml
sed -i 's/^requests = 100/requests = 300/; s/^without_model = false/without_model = true/' project.toml
hb-host doctor && hb-host setup
```

```sh
hb-host check --task example-practice --fail-fast && hb-host baseline
nohup hb-host develop > develop.log 2>&1 &
```

开发最多 1 小时，多半更早结束；期间可用 `hb-host status` 看进度。结束后：

```sh
hb-host deliver && hb-host exam
hb-host report > report.txt; hb-host view --out rehearsal.html
```

```sh
hb-host --json status > status.json
find state -not -user "$USER" | head -20 > foreign-files.txt
docker ps -a --filter name=hb- --format '{{.Names}} {{.Status}}' > leftover.txt
tail -c 3000 state/sessions/s0001/agent.stderr > agent-tail.txt
```

请贴回：`develop.log`、`report.txt`、`status.json`、`foreign-files.txt`、`leftover.txt`、`agent-tail.txt`，以及 `state/exam/x0001/runs/r0001/usage.json`。

我从中要看的：

- 真实的 Claude Code 能否在公开镜像的断网沙盒里启动并调用 `hb run`。
- 开发 agent 是否自己交付；没交付时 `hb-host deliver` 会报"no version has been delivered"，这本身就是无人值守要解决的情况。
- 做题请求的参数分组里，是否每个请求都带固定设置（决定无效判定要不要放宽）。
- 有没有不属于当前用户的文件、有没有残留容器。
- 交付试跑、三个对象的考试、报告是否都走通。

任一步失败就停在那里把输出贴回来，不绕过。

## 阶段 1：修会让结果出错的问题

不依赖彩排、可以立刻做的：

- 改了配置没重跑 `setup` 时，`check`、`baseline`、`develop`、`deliver`、`exam` 当场拒绝。复用 `tasks_check._prepare` 里对 `project_sha256` 和 `site_sha256` 的比较，放到 `cli.main` 解析项目之后。
- `setup` 打印哪些题的 `timeout_sec` 比 `hours_per_task` 短（实际时限的算法在 `harbor/files/run.py: agent_seconds`）。
- `doctor`：查 Harbor 版本；在项目目录里时指出 `project.toml` 里还没填的 `<...>`；没用到的产品占位不算问题；加 `--model` 选项发一次真实的最小请求。
- 模板时限改成适合真实题集的值，并在注释里说明首次构建镜像也计时。
- 三个容器测试（`tests/test_develop.py`、`test_check.py`、`test_rules.py`）默认镜像改为 `python:3.12-bookworm`，不再依赖私有镜像。

等彩排数据再定的：

- 上游故障：一次成功响应都没有的运行判为无效（`harbor/files/invalid.py: issue`，需要模型出口在 `usage.json` 里多记一个成功响应数），考试表里列出每次运行的上游错误数。
- "每个请求都带固定设置"是否改为只要求主对话请求。
- 容器里 root 写出的文件怎么处理。

## 阶段 2：无人值守

新命令 `hb-host go`：依次做 `check`、`baseline`、`develop`、`deliver`、`exam`、`report`，每步复用现有函数（`check.run`、`baseline.run`、`DevSession.run`、`delivery.check`、`exam.run`、`report.write`），已完成的步骤从账本判断后跳过，所以中断后重跑同一条命令就是续跑。

- 开发会话结束时若还没交付、且时间和预算都有剩余，自动再开一个会话；交付试跑失败也回到开发。
- `--until baseline|develop|deliver` 可以停在考试之前，考试只能考一次，默认要显式写 `--exam` 才进行。
- `--detach` 后台运行并把输出写到项目里的日志文件；`status` 和 `stop` 照常可用。

涉及：`cli.py`、新文件 `go.py`、`display.py`、README。

## 阶段 3：结果导出与对比

- `hb-host export DIR`：把通过交付检查的版本复制出来，附一页说明（版本、哈希、怎么在 `project.toml` 里把它作为起点或单独使用）。来源是 `delivery.accepted` 和 `state.repo.path`。
- `[solver] harness = "<文件夹>"`：用一个已有的外挂作为起点，代替产品自带的初始外挂（`setup.py` 里复制 `harness` 的那一处）。导出加这一项，就能在上一轮结果上继续。
- `report.md` 开头加一张对比表：每个对象的汇总分、与原版的差值、每题分数、花费；逐条流水留在后面。`view` 的考试表加同样的差值和花费列。数据都已在 `report.build` 的结果里。
- 报告和 `task-bank.md` 改成中文，与其他用户文档一致。

## 阶段 4：开发 agent 可选

- 产品描述文件夹加可选项 `developer`（开发启动器文件名）。约定：从 `HB_BRIEF` 读任务书，不交互地运行到结束，只用 `HB_MODEL_URL` 和 `HB_MODEL`，会话文件写在工作区。
- 放开四处写死：`project.py` 对 `[developer] product` 的限制、`setup.py` 固定取内置描述、`develop.py` 的运行包检查与启动命令、`sandbox.py: install_bin` 固定复制的两个文件。
- 内置两个：`claude-code`（已有）和 `dsh`（在现有做题启动器基础上去掉固定设置）。其他产品按 `docs/add-a-product.md` 的方式由用户自己加，文档补一节。
- `site.toml` 的 `[models]` 允许给开发侧单独写上游地址、密钥变量和认证方式；模型出口按凭据所属的角色选上游（`gateway.py: _forward`、`Gateway.from_scenario`）。

## 阶段 5：制题

- `hb-host tasks new 题号`：生成一个 Harbor 题目骨架（题面、环境、参考解、判卷脚本、交卷位置），每个文件里写明要填什么。
- `hb-host tasks check --run 题号 --wrong DIR`：再重放一份错误答案，要求它的分数低于参考解。复用 `qualify.py: replay`，代替文档里用 `sed` 改路径的做法。
- `docs/author-a-task.md` 按这两个命令重写，保留"可以直接交给你的编程 agent"的写法。
- 电路类判卷模板（跑仿真、比指标）等第一个真实案例再做。

## 阶段 6：Codex

- 模型出口读取 OpenAI Responses 格式的用量（`gateway.py: _UsageReader`）。
- 内置 `codex` 产品：描述文件夹、做题启动器、开发启动器，`product install codex`。

## 工作方式

- 每个阶段拆成几步，每步一个提交并推送到 `hb`。代码由 Opus 子代理写，我写任务书、读完整差异、重跑测试、提交。
- 每步之后跑全量测试：`PYTHONPATH=src <主检出>/.venv/bin/python -m pytest -q tests`，单进程；现在是 560 通过、3 跳过。
- 每个阶段结束时在 `docs/product-design.md` §10 追加修订记录，README 同步。
- 阶段 1 中不依赖彩排的部分，在你跑彩排的同时就开始。

## 验证

- 阶段 1：新增测试覆盖"配置改了没 setup 就拒绝"、时限提示、`doctor` 各项；三个容器测试在有 Docker 的机器上不再跳过。
- 阶段 2、3：`tools/offline_demo.py` 改为用 `hb-host go` 走完全程并检查导出的文件夹和对比表；服务器上用 `tiny` 再跑一次 `hb-host go --exam`。
- 阶段 4：本机用桩开发 agent 的描述文件夹走一次会话；服务器上用 `dsh` 作开发 agent 跑一次 `tiny`。
- 阶段 5：用新命令把 `author-a-task.md` 里的点货例子从头做一遍。
- 阶段 6：模型出口的 Responses 用量解析有单元测试；服务器上用 Codex 做题跑一次 `check`。
