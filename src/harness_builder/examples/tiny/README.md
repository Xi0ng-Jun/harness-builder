# 第一次运行：从两道教学题到一份基线结果

这个项目有一道练习题（`example-practice`）和一道考试题（`example-exam`）；它们只用于走通流程，不能作为正式评测题。不要把 `tasks/` 放进 `materials/`。以下命令都在本项目目录运行，无需写 Python 或编辑生成的 `scenario/`。

如果没有安装软件包，把下面的 `hb-host` 换成 `PYTHONPATH=<克隆目录>/src python3 -m harness_builder`。全局选项（如 `--site`、`--json`）都放在**子命令前**。

**用 `init --example tiny --model NAME` 创建的项目：**

1. `hb-host prepare` 查看站点。没有站点时，经授权用 `hb-host prepare --install` 安装缺失运行包并登记；已有包可用 `hb-host prepare --runtime-dir /path/to/runtimes --apply`。默认模型地址和密钥从 `ANTHROPIC_BASE_URL`、`ANTHROPIC_AUTH_TOKEN` 读取。
2. `hb-host plan --test` 实际验题，不访问模型；只想检查程序就停在这里。
3. 确认后 `hb-host go --detach`，用 `hb-host status` 看进度，`hb-host results` 看候选和交付路径。默认不考试。开发上限 5 分钟、40 次请求，接入、基线、交付另计。

**只读检查题目结构：**

```sh
hb-host tasks check
```

预期两道题各一行 `ok`，最后一行 `2 tasks, 0 with problems`。它只读题目，不运行题目、不访问模型、不表示判卷已通过。

**可选的分步操作，不能接在正式开发之后：** `new` 创建的旧模板需要先补全 `site.toml`、固定开发镜像摘要、在 `project.toml` 指定模型并核对预算。可以使用管理员提供的 `--site 路径` 或 `HB_SITE`。不要把密钥写进配置。下面的 `check` 和 `baseline` 都会使用模型。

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
