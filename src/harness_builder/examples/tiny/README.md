# 第一次运行：从两道教学题到一份基线结果

这个项目有一道练习题和一道保留题；它们只用于走通流程，不能作为正式评测题。不要把 `tasks/` 放进 `materials/`。以下命令都在本项目目录运行，无需写 Python 或编辑生成的 `scenario/`。

**现在就能离线做：**

```sh
hb-host tasks check
```

预期两道题各一行 `ok`，最后一行 `2 tasks, 0 with problems`。它只读题目，不运行题目、不访问模型、不表示判卷已通过。

**在配置好站点的机器上继续：** 如果 `hb-host new` 写了 `site.toml` 模板，把 `<...>` 换成这台机器的实际值，或者删掉它、改用管理员准备的站点文件（`--site`、环境变量 `HB_SITE` 或 `~/.config/harness-builder/site.toml`）。本机需要 Docker、Harbor 0.24.0、题目基础镜像 `python:3.12-bookworm`、开发镜像以及两个产品运行包文件夹。密钥只通过站点指定的环境变量提供，不要写进配置文件。在 `project.toml` 中把两个 `<...模型名>` 改为站点可用的模型；确认预算和时限适合本次练习。

```sh
hb-host doctor
hb-host setup
hb-host tasks check --run
hb-host check --task example-practice
hb-host baseline --task example-practice
hb-host view --out first-baseline.html
```

`doctor` 是静态检查。`tasks check --run` 在 Harbor 里跑参考解、空答案、重判和产品启动，不调用模型。`check` 和 `baseline` 会真正启动任务并可能消耗模型额度；不会开始考试。改了配置就再运行 `setup`，它会重建 `scenario/`；改动会记进状态目录的记录里，只有题目的划分不能再改。遇到 `check` 失败，先看输出中哪一步没通过，不要跳过该步来生成基线。

用浏览器打开 `first-baseline.html`，在练习题结果中找 `example-practice` 的 `v0` 基线记录。答案严格正确得 1，其他情况得 0；无效运行或缺分不是零分。网页是本地只读快照，可重新生成；它可能包含私有信息，不要直接公开。首次上手到此为止，不需要运行 `exam`。
