# harness-builder

同一个模型，配上不同的提示词、工具、配置和脚本，做同一件事的成功率可以差很多。这些“模型以外、决定 agent 怎么做事”的文件，这里统称**外挂**（harness）。

`harness-builder`（命令 `hb-host`）让一个 agent 在隔离沙盒里替你改进外挂。你提供固定的评分标准，工具保留原版，交付新版本和运行记录。是否在留出集上考试由你单独决定。

## 从自己的业务开始

**你必须确定什么算好。** 可以只有一份固定评分规则，其他材料由操作 Agent 协助整理。它可以按规则实现判卷，不能替你定指标、权重或失败分。正式运行仍需可执行的评分、案例和独立分组。只有一条公开案例也能先验题或单独试跑。

### 已有自己的 Agent

把仓库地址和这句话交给能操作你机器的 Agent：

> 请用 https://github.com/Xi0ng-Jun/harness-builder 帮我优化当前目录里的程序。先读 `skills/hb-operator/SKILL.md`，已安装就用 `hb-host guide` 和 `hb-host --json start`。请处理安装、模型服务配置和适配，保留原评分、分组和原件。只问我缺失的决定。联网安装、模型调用和开考分别等我批准。

### 没有操作 Agent，或想自己操作

需要 Linux x86_64（或 WSL2）、Python 3.12+、可用的 Docker 和 Compose。默认模型服务从 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN` 读取。请在终端安全配置，不要把密钥写进项目或聊天。以下安装选项允许下载 Harbor、固定镜像和 Claude Code 开发运行包，不调用模型。

```sh
git clone --depth 1 https://github.com/Xi0ng-Jun/harness-builder.git
./harness-builder/install.sh --program
export PATH="$HOME/.local/bin:$PATH"
```

进入可信的业务目录。没有现成数据时，用 `hb-host new support --example tickets` 和 `cd support` 创建四道模拟工单。共享服务器已有旧实验时，先看[隔离验收](docs/server-acceptance.md)，无需升级原安装。

**让工具带你接入**：使用已登记的 Claude Code 与兼容 Messages 的开发模型服务。确认目录、服务和预算后才调用接入模型。

```sh
hb-host start --model MODEL --time-limit 30m '按现有评分和分组帮我接入，先验一道公开题。'
```

接入 Agent 在主机上工作，不是沙盒，会将必要上下文发给模型服务。`start` 默认最多 40 次接入请求，新建的文件项目共用同一截止时间。接入会话不授权正式实验。退出后在原终端用 `hb-host plan` 核对，按提示补齐验题再决定是否启动。

**自己接入**：对于成对文件或逐条独立评分的 CSV、JSONL，可以不启动接入 Agent。以下为成对文件流程：

```sh
hb-host connect                     # 只读检查程序、评分、分组和材料
hb-host connect --apply --time-limit 30m
hb-host plan --test-one D01         # 可选，换成自己的公开题号；后续可续验
hb-host plan --test                 # 隔离验题，不调用做题和开发模型
hb-host go --detach                 # 验题通过后，核对并确认当前计划
hb-host results                     # 查看进度、实际分数和交付目录
```

工单示例填模型、回车选择已有的 `wrong.json`、输入预期分数 `1 0 0`，核对后输入 `yes`。真实项目用自己的同格式错误样例和预期分数。手动流程的 30 分钟从 `connect --apply` 开始，包含验题、等待授权和运行；到期停止，不保证一定交付。**交付并不代表提分**。其他参数、表格和恢复流程见[接入业务程序](website/tutorials/connect.md)。

## 工作方式

- 你决定：什么结果更好。可以采用已有基准的固定判卷，也可以给出业务评分规则。没有固定标准，不启动优化。没有自己的 Agent，可以从 `dsh`、`claude-code` 或 `codex` 开始。
- 它去做：开发 agent 读练习题的运行日志、修改外挂、试跑，直到交付或预算用尽。另行授权考试后，交付版和原版在相同设置下比较。
- 你得到：交付后的外挂文件夹、运行记录和回退方式。另行考试后才会得到留出集的并排分数和花费报告。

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
| 已有 `project.toml` | `hb-host plan` 只读检查原项目。不要再次建项目或把私有验题资料给开发 Agent。 |

准备完成后用 `hb-host plan --test` 验题。先核对样例实测、未覆盖项及预算，再决定是否授权 `go`。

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

- `website/`：文档站的源文件。本地预览：`cd website && npm install && npm run docs:dev`。
- `docs/`：设计文档（`method-design.md`、`product-design.md`）和接口说明（`scenario-interface.md`、`harbor-adapter.md`），写给要改这个工具的人。
- `tools/offline_demo.py`：不需要 Docker 和模型服务的全流程自测，`python3 tools/offline_demo.py <wheel 文件>`。
- [首次使用评估](docs/assessments/first-use/README.md)：非工单场景的本地复现方法、测试结果和适用边界。
- 测试：`PYTHONPATH=src python3 -m pytest -q tests`。
