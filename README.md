# harness-builder

`harness-builder`（命令行工具 `hb-host`）专为不想靠人工试错反复微调提示词与工作流的工程师打造：只需提供待优化的 Agent 或自研脚本，以及划分好的练习题与保留考题，它就能在断网沙盒中自动打磨外挂（`harness/`）。全流程在物理隔离的考题上做盲测验证，最终产出带对比汇总的中文验收报告，并导出可直接投入生产的成品外挂目录。

![工作流程总览](docs/assets/overview-flow.svg)

> **完整交互式产品文档**：**[https://xi0ng-jun.github.io/harness-builder/](https://xi0ng-jun.github.io/harness-builder/)**（含动画工作流图解、10 分钟零代码上手、自研程序接入实战与排障手册）。
>
> 本地预览文档站点：`cd website && npm install && npm run docs:dev`

## 一键安装

推荐使用单行安装脚本（纯 Python 3.12+ 标准库零第三方依赖，默认安装到 `~/.local/share/harness-builder` 并链接 `~/.local/bin/hb-host`）：

```sh
curl -fsSL https://raw.githubusercontent.com/Xi0ng-Jun/harness-builder/feat/hb-product/install.sh | sh
```

也可通过 `uv`、`pipx` 或离线 `.whl` 包安装（支持 `--uninstall` 干净卸载）：

```sh
# 使用 uv / pipx 安装
uv tool install git+https://github.com/Xi0ng-Jun/harness-builder@feat/hb-product
pipx install git+https://github.com/Xi0ng-Jun/harness-builder.git@feat/hb-product

# 从 GitHub Releases 下载 .whl 后完全离线安装
./install.sh --wheel harness_builder-0.1.0-py3-none-any.whl
```

运行完整容器实验需 **Python 3.12+**、x86_64 Linux / WSL2、Docker（用户在 `docker` 组且对 `/var/run/docker.sock` 可写）与 **Harbor 0.24.0**；仅做静态查题（`hb-host tasks check`）无需 Docker。

## 4 步极速体验

> **单机首次初始化（每台机器只需一次）**：先运行 `hb-host product install claude-code /data/hb-runtimes/claude-code`（内置支持 `claude-code` / `dsh` / `codex`）准备运行包，并按输出提示填写全局 `~/.config/harness-builder/site.toml`（模型地址、密钥环境变量名与运行包路径）。

```sh
# 1. 创建示例项目（内置 tiny 教学题）并在 project.toml 中填写模型名
hb-host new my-project --example tiny && cd my-project

# 2. 连通性自检、组装隔离场景并做静态查题
hb-host doctor --model && hb-host setup && hb-host tasks check

# 3. 后台无人值守打磨（如需在隔离考题上一次性盲测，加上 --exam）
hb-host go --detach
hb-host status                      # 另开终端随时查看进度、预算与结果

# 4. 生成中文对比报告、HTML 视图并导出成品外挂
hb-host report && hb-host view && hb-host export ./out-harness
```

注意事项：
- 全局选项（`--site`、`--scenario`、`--state`、`--json`）须放在子命令**之前**（如 `hb-host --site /srv/hb/site.toml setup`）。
- 启用 `--detach` 时后台日志位于 `state/go.log`，可随时用 `hb-host stop` 优雅停止；执行 `hb-host verify` 可校验账本与版本哈希。
- `hb-host report` 生成带中文对比汇总的 `report.md` 与 `report.json`；`hb-host view` 产出单文件 HTML 视图 `hb-view.html`。
- `hb-host export ./out-harness` 导出的成品外挂可直接用于生产，或在下一轮 `project.toml` 的 `[solver] harness` 中继续迭代。
- 无 Docker 服务器时，可运行 `python3 tools/offline_demo.py <WHEEL>` 在本地离线体验完整两轮流程。

## 文档导航

| 主题 | 文档链接 |
|---|---|
| 核心概念、四角色与标准流程 | [总览与核心概念](https://xi0ng-jun.github.io/harness-builder/guide/overview.html) |
| 一键安装、单机初始化与 `site.toml` | [安装与单机初始化](https://xi0ng-jun.github.io/harness-builder/guide/installation.html) |
| 10 分钟零代码跑通内置 Agent | [实战一：内置 Agent 快速上手](https://xi0ng-jun.github.io/harness-builder/tutorials/quickstart.html) |
| 35 行 Python 脚本 + 内置 `tiny` 题极简接入 | [实战二：5 步接入最简自研脚本](https://xi0ng-jun.github.io/harness-builder/tutorials/hello-world.html) |
| `adapter` 多轮工具与自制业务题完整实战 | [实战三：芯片签核多轮工具实战](https://xi0ng-jun.github.io/harness-builder/tutorials/custom-app.html) |
| 无代码制题与 `--wrong` 判卷校验 | [模块 1：题目准备与制题](https://xi0ng-jun.github.io/harness-builder/modules/tasks.html) |
| 内置产品、自研 `adapter` 与开发侧独立上游 | [模块 2：做题与开发产品](https://xi0ng-jun.github.io/harness-builder/modules/products.html) |
| 断点续跑、交付回流与投喂 `materials/` | [模块 3：无人值守优化](https://xi0ng-jun.github.io/harness-builder/modules/optimization.html) |
| 中文对比报告、网页快照与外挂接力复用 | [模块 4：结果分析与导出](https://xi0ng-jun.github.io/harness-builder/modules/results.html) |
| 子命令、配置字段、报错排查与防泄题机制 | [CLI 速查](https://xi0ng-jun.github.io/harness-builder/reference/cli.html) · [常见排障](https://xi0ng-jun.github.io/harness-builder/reference/troubleshooting.html) · [安全架构](https://xi0ng-jun.github.io/harness-builder/reference/architecture.html) |

仓库内同时保留离线文档（`docs/project-setup.md`、`docs/task-preflight.md`、`docs/author-a-task.md`、`docs/add-a-product.md`、`docs/product-design.md` 等）与开发者内部设计说明（`docs/method-design.md`）。
