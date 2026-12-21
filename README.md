# harness-builder

**先读 [core.md](core.md)**。它记录了我们为什么做这个项目。其他文档与它冲突时，以它为准。

我们想把「让通用 Agent 更擅长一个领域」这件事也交给 Agent。你定好评分标准，开发 Agent 研究做题 Agent 在练习中遇到的问题，尝试把领域经验变成它下次也能用的能力。

同一个模型，配上不同的说明、工具和脚本，做同一件事的表现可以差很多。我们把模型之外决定 Agent 怎样做事的这些东西叫作**外挂**（harness）。`hb-host` 是操作这个工具的命令。

开发 Agent 能否在研究一个领域的过程中，也改进自己的工作方式？这是我们在 [research-v2](docs/research-v2.md) 里探索的问题。它可以改自己的工具，也可以找其他 Agent 分工。是否需要这样做，由它自己判断。

## 从自己的业务开始

**你必须确定什么算好。** 可以只有一份固定评分规则，其他材料由操作 Agent 协助整理。它可以按规则实现判卷，不能替你定指标、权重或失败分。正式运行仍需可执行的评分、案例和独立分组。只有一条公开案例也能先验题或单独试跑。

### 委托现有 Agent（推荐）

把仓库地址和这句话交给能操作你机器的 Agent：

> 用 Harness Builder 帮我接入当前项目。按仓库 `skills/hb-operator/SKILL.md` 处理安装、配置和适配，保持评分标准、分组和原件不变。只做接入和隔离验题，缺业务决定再问我。联网安装、调用模型或正式运行前先停下来。

**先决定能交给它什么。** 如果 Agent 不能看到答案或留出数据，不要在原目录给它主机权限。用 `hb-host connect --handoff ../review --include rules.md` 在项目外生成草稿，仅把交接目录交给无权访问原件的 Agent。自己在原环境检查返回的映射并验题。[受限委托与非标准目录](website/tutorials/connect.md)。

| 已经有的东西 | 接入入口 |
|---|---|
| 固定规则，还没写判卷 | 由 Agent 按原规则补齐，核对正确、错误和缺交的预期分数 |
| 程序、判卷和已有分组 | `hb-host connect`，不需要先重排目录 |
| 已分组的文件或逐行表格、有判卷但没有程序 | `hb-host connect --agent claude-code`，也可以选已登记的 `dsh`，不需要手写 Harbor 题 |
| 已有 Harbor 题库 | 直接沿用原题、判卷与分组。需要已知参考产物时，`plan` 会列出缺项 |

### 没有操作 Agent，或想自己操作

需要 Linux x86_64（或 WSL2）、Python 3.12+、可用的 Docker 和 Compose。默认模型服务从 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN` 读取。请在终端安全配置，不要把密钥写进项目或聊天。以下安装选项允许下载 Harbor、固定镜像和 Claude Code 开发运行包，不调用模型。

```sh
git clone --depth 1 https://github.com/Xi0ng-Jun/harness-builder.git
./harness-builder/install.sh --check     # 只读；已有安装先在业务目录运行 hb-host --json start
./harness-builder/install.sh --program   # 仅在确需安装且允许下载时执行
export PATH="$HOME/.local/bin:$PATH"
```

进入可信的业务目录。没有现成数据时，用 `hb-host new support --example tickets` 和 `cd support` 创建四道模拟工单。共享服务器已有旧实验时，先看[隔离验收](docs/server-acceptance.md)，无需升级原安装。

**让工具带你接入**：在业务目录运行下面的命令。可以在安装时用 `--program --model MODEL` 记住模型名，或在首次接入时输入。

```sh
hb-host start --time-limit 30m '沿用现有评分和分组，只改提示词。'
hb-host results
```

1. 确认发送范围。接入模型只收到需求、补答、列出的文件名和选定说明（默认 `README.md`），默认最多 2 次请求。请先确认说明中没有答案和凭据。它只建议如何接线，不操作终端。已有 `project.toml` 会跳过接入模型。
2. 核对程序、可改文件、评分和分组。确认后才创建配置并在隔离容器中验题。只想准备项目，加 `--prepare-only`。
3. 单独确认正式计划，才开始计时并在后台运行。30 分钟包含准备运行环境、接入检查、基线、开发和交付，不含上面的接入、验题和等待确认。超时可能没有交付，不自动开考。

**自己接入**：对于成对文件或逐条独立评分的 CSV、JSONL，可以不启动接入 Agent。以下为成对文件流程：

```sh
hb-host connect                     # 只读检查程序、评分、分组和材料
hb-host connect --apply             # 核对后创建可复用配置
hb-host plan --test                 # 仅接入验题到这里停止，不调用模型
hb-host optimize --time-limit 30m   # 缺验题时先询问，正式运行再单独确认
hb-host results                     # 查看原版分数、开发试跑、停止原因和交付目录
```

工单示例填模型、回车选择 `wrong.json`、输入预期分数 `1 0 0`，核对后输入 `yes`。真实项目用自己的同格式错误样例和预期分数。**交付并不代表提分**。

**已有文件项目？** 直接运行 `hb-host optimize`。每次新授权产生独立编号，不修改原配置和旧时限。`hb-host results --list` 列出各轮；`hb-host results 000001` 查指定轮；`hb-host optimize --resume 000001` 只用剩余预算继续。想看原有 `go` 实验用 `hb-host --state state results`。更多布局、预算与恢复见[业务接入教程](website/tutorials/connect.md)。

## 工作方式

- 你决定：什么结果更好。可以采用已有基准的固定判卷，也可以给出业务评分规则。没有固定标准，不启动优化。没有自己的 Agent，可以从 `dsh`、`claude-code` 或 `codex` 开始。
- 它去做：开发 Agent 可以查看练习记录、修改做题外挂、试跑和比较结果，直到交付或预算用尽。它看不到考试题。
- 你得到：运行记录，以及成功交付时的外挂和回退说明。考试需要你明确授权。要判断有没有进步，得看原版和交付版在同一批新题、相同条件下的成绩。

![工作流程](docs/assets/overview-flow.svg)

**文档：<https://xi0ng-jun.github.io/harness-builder/>**

## 只装工具或使用 Harbor 题库

```sh
curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/main/install.sh | sh
```

```sh
# 从公司内部 Git 仓（或任意镜像仓）克隆安装：
git clone <仓库地址> harness-builder && cd harness-builder && ./install.sh
```

`hb-host` 本身只需要 Python 3.12 以上，没有第三方依赖。真正运行还需要 x86_64 Linux 或 WSL2、Docker（当前用户能直接用）和 Harbor 0.24.x。只出题和静态查题不需要 Docker。

其他安装方式（`uv`、`pipx`、离线 wheel）和每台机器一次的配置，见[安装和配置](https://xi0ng-jun.github.io/harness-builder/guide/installation.html)。

## 内置 Agent 示例

下列命令对应当前源码。先用 `hb-host prepare --help` 确认安装的版本支持新入口。新机器运行 `hb-host prepare` 只预览；同意联网安装缺少的 DSH 和 Claude Code 运行包后执行 `hb-host prepare --install`。默认从 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN` 取服务地址和密钥，站点文件只保存变量名。已有站点不会被覆盖。

在空目录用内置固定判卷走一遍。将 `MODEL` 换成服务里的模型名：

```sh
hb-host init --example tiny --model MODEL
hb-host plan --test        # 验证评分，不调用模型；只想检查接入就停在这里
hb-host go --detach        # 核对后确认，开始使用模型，默认只到交付
hb-host results            # 随时查看进度、用量、候选与交付路径
```

示例开发最多 5 分钟或 40 次请求，先到为止。接入检查、基线、交付验收另计，**不是整轮 5 分钟**。已交付不等于已提分。另行确认 `hb-host plan --exam` 后才用 `hb-host go --exam --detach` 开考。

## 接入已有业务

| 手上已有 | 在业务目录从这里开始 |
|---|---|
| 只有固定评分规则 | 让操作 Agent 按[主机操作手册](skills/hb-operator/SKILL.md)整理案例和实现判卷。先确认规则和样例，不必提前建项目。 |
| 读题后输出一个文件的程序 | `hb-host connect` 只读检查，[按提示接入](website/tutorials/connect.md)用 `hb-host connect --apply`，无需手写 TOML 或 Harbor 适配器。 |
| Harbor 题库与判卷 | `hb-host init --agent dsh --model MODEL --tasks ./tasks --practice a --exam b`，可重复指定题号。 |
| 已有 `project.toml` | 文件程序用 `hb-host optimize` 开新一轮；Harbor 项目用 `hb-host plan` 检查原计划。无需重建项目。 |

下方考试报告示例适用于原有 `plan`、`go` 流程。编号实验 `optimize` 只到交付，不支持在该编号上开考。

考试后报告开头的对比表：

```text
| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | exam-01 | exam-02 | 耗时 | 请求数 | Token |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| delivered | v7 | 允许 | 0.9 | +0.5 | 1.0 | 0.8 | 42.5s | 12 | 28400 |
| baseline | v0 | 允许 | 0.4 | — | 0.4 | 0.4 | 31s | 9 | 19200 |
```

逐步的说明和每一步应该看到的输出，见[教程 1：跑通示例项目](https://xi0ng-jun.github.io/harness-builder/tutorials/quickstart.html)。

## 文档

| 想做什么 | 看哪里 |
|---|---|
| 了解它是什么、一次运行分哪几步 | [它是什么、怎么工作](https://xi0ng-jun.github.io/harness-builder/guide/overview.html) |
| 在一台新机器上装好 | [安装和配置](https://xi0ng-jun.github.io/harness-builder/guide/installation.html) |
| 先跑一遍看看 | [教程 1：跑通示例项目](https://xi0ng-jun.github.io/harness-builder/tutorials/quickstart.html) |
| 优化自己写的程序 | [教程 2：接入自己的程序](https://xi0ng-jun.github.io/harness-builder/tutorials/hello-world.html)、[教程 3：完整案例 signoff-bot](https://xi0ng-jun.github.io/harness-builder/tutorials/custom-app.html) |
| 把业务案例做成题 | [准备题目](https://xi0ng-jun.github.io/harness-builder/modules/tasks.html) |
| 调预算、加参考材料、分步执行 | [运行优化](https://xi0ng-jun.github.io/harness-builder/modules/optimization.html) |
| 读懂报告和网页 | [看结果和导出](https://xi0ng-jun.github.io/harness-builder/modules/results.html) |
| 查命令和配置项、排查报错 | [命令和配置](https://xi0ng-jun.github.io/harness-builder/reference/cli.html)、[排障](https://xi0ng-jun.github.io/harness-builder/reference/troubleshooting.html) |
| 弄清楚结果为什么可信 | [规则和隔离](https://xi0ng-jun.github.io/harness-builder/reference/architecture.html) |

## 仓库里的其他东西

`main` 是安装和开发的共同主干。新功能从最新 `main` 分支开发，测试通过后合回。`research-v2` 是主干内可选的开发方法，无需切换 Git 分支。复现实验时请记录 `git rev-parse HEAD` 的完整提交号，避免跟随移动的分支。

- `website/`：文档站的源文件。本地预览：`cd website && npm install && npm run docs:dev`。
- `docs/`：[当前研究实验](docs/research-v2.md)、[场景接口](docs/scenario-interface.md)和 [Harbor 接入](docs/harbor-adapter.md)。[早期方法设计](docs/method-design.md)和[早期产品设计](docs/product-design.md)保留当时的想法和取舍。
- `tools/offline_demo.py`：不需要 Docker 和模型服务的全流程自测，`python3 tools/offline_demo.py <wheel 文件>`。
- [首次使用评估](docs/assessments/first-use/README.md)：非工单场景的本地复现方法、测试结果和适用边界。
- 测试：`PYTHONPATH=src python3 -m pytest -q tests`。
