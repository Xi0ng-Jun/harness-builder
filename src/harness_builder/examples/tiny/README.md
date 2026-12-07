# 第一次运行：从两道教学题到一份基线结果

这个项目有一道练习题（`example-practice`）和一道考试题（`example-exam`）；它们只用于走通流程，不能作为正式评测题。不要把 `tasks/` 放进 `materials/`。以下命令都在本项目目录运行，无需写 Python 或编辑生成的 `scenario/`。

如果没有安装软件包，把下面的 `hb-host` 换成 `PYTHONPATH=<克隆目录>/src python3 -m harness_builder`。全局选项（如 `--site`、`--json`）都放在**子命令前**。

**现在就能离线做：**

```sh
hb-host tasks check
```

预期两道题各一行 `ok`，最后一行 `2 tasks, 0 with problems`。它只读题目，不运行题目、不访问模型、不表示判卷已通过。

**在配置好站点的机器上继续：** 先用 `hb-host product install claude-code <目录>`、`hb-host product install dsh <目录>`（以及按需 `hb-host product install codex <目录>`）准备内置运行包。如果 `hb-host new` 写了 `site.toml` 模板，把 `<...>` 换成这台机器的实际值（开发沙盒默认公开镜像 `python:3.12-bookworm`，`[models]` 可用 `auth = "x-api-key"` 或 `"bearer"`），或者删掉它、改用管理员准备的站点文件（`--site 路径`、环境变量 `HB_SITE` 或 `~/.config/harness-builder/site.toml`）。本机需要 x86_64 Linux 或 WSL2 环境、Docker、Harbor 0.24.0、题目基础镜像 `python:3.12-bookworm` 以及产品运行包文件夹（不承诺支持无 `python3` 或非 glibc 的题目镜像）。密钥只通过站点指定的环境变量提供，不要写进配置文件。在 `project.toml` 中把两个 `<...模型名>` 改为站点可用的模型；确认预算和时限适合本次练习。

```sh
hb-host doctor
hb-host setup
hb-host tasks check --run
hb-host check --task example-practice
hb-host baseline --task example-practice
hb-host status
hb-host view --out first-baseline.html
```

- `doctor` 是静态检查。`tasks check --run` 在 Harbor 里跑参考解、空答案、重判和产品启动，不调用模型。改了配置就再运行 `setup`，它会重建 `scenario/`；改动会记进状态目录的记录里，只有题目的划分不能再改。
- `check` 会真正启动任务并花少量做题模型额度。每一步打印一行 `ok` 或 `FAILED`（带分数和模型请求数等），最后给出记录目录 `<state>/check/cNNNN/`（本项目默认在 `state/check/cNNNN/`），失败时会指出先看哪个文件。遇到 `check` 失败先排障，不要跳过它去跑基线。
- `baseline` 用初始原版跑练习题（也可省略 `--task` 直接运行 `hb-host baseline` 跑全部练习题），花单独的基线额度，不会开始考试。它按题列出运行是否有效、还有几道题没有有效运行，以及记录目录 `<state>/dev/runs/`（本项目默认在 `state/dev/runs/`）。
- `status` 用一屏摘要列出当前进度、运行、预算与考试情况（给脚本读取时用 `hb-host --json status`）。

用浏览器打开 `first-baseline.html`，在练习题结果中找 `example-practice` 的 `v0` 基线记录。答案严格正确得 1，其他情况得 0；无效运行或缺分不是零分。网页是本地只读快照，可重新生成；它可能包含私有信息，不要直接公开。首次上手到此为止，不需要运行 `exam`。
