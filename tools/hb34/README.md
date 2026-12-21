# HB34 跨领域迁移实验

这是配合已有 HWE 预检目录使用的专用控制器。新项目做成对比较，请先读 [research-v2](../../docs/research-v2.md)。

从仓库根目录执行 `python tools/hb34/pack.py /tmp/hb34.sh`，只打包当前 Git 提交中的引擎和控制器，不含实验数据、站点配置或密钥。打包不会启动实验。

运行前确认 Linux 主机已有以下条件：

- `HB34_ROOT` 指向预检目录，内含 `.venv/bin/python`（Python 3.12 或更高）、`projects/hwe-source-auto/{site.toml,project.toml}`，以及项目配置引用的已适配 Ibex 题目。该项目不能已启动。
- Docker、Harbor、uv、Git、curl 和 `python:3.12-bookworm` 镜像可用，站点配置已登记 DSH 和模型服务，密钥通过站点指定的环境变量提供。
- `HB34_MODEL` 为开发与做题共用的模型名。不要把密钥写入这个变量。

**在确认允许联网、构建镜像和付费调用后**，设置并导出上述变量，执行 `bash /tmp/hb34.sh`。控制器会在后台预检，随后自动开始实验。34 小时从预检后的正式启动算起，不包括准备时间。

默认源任务为 Ibex，目标为 VerilogEval 和 CircuitRubric。源任务不可用时可能改用 VerilogEval 组合逻辑子集；只有一个目标通过预检时也可能继续。分析前检查 `hb34/source.json` 和 `hb34/launch.log`，不要把备用源当成 Ibex。查看 `hb34/status`、`hb34/RESULTS.md` 和 `hb34/summary.csv` 确认完成情况和配对结果。
