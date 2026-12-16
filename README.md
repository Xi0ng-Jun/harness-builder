# harness-builder

同一个模型，配上不同的提示词、工具、配置和脚本，做同一件事的成功率可以差很多。这些“模型以外、决定 agent 怎么做事”的文件，这里统称**外挂**（harness）。

`harness-builder`（命令 `hb-host`）让一个 agent 在断网沙盒里替你改进外挂，再用它没见过的题目检验改进是否真实：

- 你决定：什么结果更好。可以采用已有基准的固定判卷，也可以给出业务评分规则。没有固定标准，不启动优化。没有自己的 Agent，可以从 `dsh`、`claude-code` 或 `codex` 开始。
- 它去做：开发 agent 读练习题的运行日志、修改外挂、试跑，直到交付一个版本；交付的版本和原版在考试题上用同样的模型、设置和预算各做一遍。
- 你得到：一份并排对比分数和花费的报告，以及导出的外挂文件夹。

![工作流程](docs/assets/overview-flow.svg)

**文档：<https://xi0ng-jun.github.io/harness-builder/>**

## 安装

```sh
curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/main/install.sh | sh
```

```sh
# 从公司内部 Git 仓（或任意镜像仓）克隆安装：
git clone <仓库地址> harness-builder && cd harness-builder && ./install.sh
```

`hb-host` 本身只需要 Python 3.12 以上，没有第三方依赖。真正运行还需要 x86_64 Linux 或 WSL2、Docker（当前用户能直接用）和 Harbor 0.24.x。只出题和静态查题不需要 Docker。

其他安装方式（`uv`、`pipx`、离线 wheel）和每台机器一次的配置，见[安装和配置](https://xi0ng-jun.github.io/harness-builder/guide/installation.html)。

## 用起来是什么样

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
- 测试：`PYTHONPATH=src python3 -m pytest -q tests`。
