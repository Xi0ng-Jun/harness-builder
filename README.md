# harness-builder

同一个模型，配上不同的提示词、工具、配置和脚本，做同一件事的成功率可以差很多。这些“模型以外、决定 agent 怎么做事”的文件，这里统称**外挂**（harness）。

`harness-builder`（命令 `hb-host`）让一个 agent 在断网沙盒里替你改进外挂，再用它没见过的题目检验改进是否真实：

- 你提供：要优化的程序（内置的 `dsh`、`claude-code`、`codex`，或你自己调用模型的脚本）、分成练习和考试两组的题目、一个模型服务。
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

机器配置好之后，一次完整的运行是这几条命令：

```sh
hb-host new demo --example tiny && cd demo     # 新建项目，带两道示例题
#   编辑 project.toml：填两个模型名
hb-host doctor --model                          # 检查环境和模型服务
hb-host setup                                   # 组装场景，锁定练习题和考试题的划分
hb-host go --exam --detach                      # 后台：基线、开发、交付检查、考试、报告
hb-host status                                  # 随时看进度
hb-host report                                  # 对比表
hb-host view                                    # 网页：每个版本改了什么、每次试跑的分数
hb-host export ./out                            # 导出交付的外挂
```

报告开头的对比表：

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
