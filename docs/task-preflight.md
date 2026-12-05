# 离线检查 Harbor 题集

在含 `project.toml` 的项目目录运行 `hb-host tasks check > task-check.json`。退出码 `0` 表示所有选中题通过静态检查，`1` 表示配置或题目有问题，`2` 表示命令用法错误。查看顶层 `issues` 和每道题的 `issues`；无需 `site.toml`、运行包、Docker 或模型密钥。报告含所选题号与划分，应留在研究员侧，不要放进公开材料。

检查器读取题面和 `task.toml`，检查单步 Linux 布局、交卷位置、判卷模式、环境定义及参考解入口，不执行脚本或读取答案正文。它拒绝跨侧的重复题号、已声明的同组题和字节相同的题面；`setup` 也在发布前检查跨侧重复题面。改写过的题面或未声明的亲缘关系仍需人工检查。只有单题或项目显式声明的交卷位置生效，不自动继承题库的 `defaults.toml`。

## 在项目里选用命名题集

用下面的表替换项目模板中的 `[tasks]`，路径指向实际包含各题目录的父目录。也可以把一侧的字符串换成该侧题号的非空子集；不能改写内置题组或把备用题混入考试。未使用命名题集的项目继续用两个题号数组。

```toml
[tasks]
taskset = "alw"
path = "/path/to/alw/tasks"
practice = "practice"
exam = "exam"
```

- **ALW**：[清单](../src/harness_builder/tasksets/alw.toml)沿用既有划分：12 练习、14 考试、14 备用；来源文件的摘要列在清单开头。备用题不进入默认场景。动态验收需要一份有记录分数的已知交付物，不要求 ALW 自带 `solution/solve.sh`。
- **Analog Design Bench**：[清单](../src/harness_builder/tasksets/analog-design-bench.toml)仅含公开目录索引中的 50 个题号及分组提案（36 练习、14 考试），不含题目、答案或成绩。使用 `taskset = "analog-design-bench"` 前，研究员必须在看成绩之前审查题族边界、确认用途，并保存批准记录。上游 `Arcadia-1/analog-design-bench` 的软件为 Apache-2.0，题库内容为 CC BY-NC 4.0；商业使用题库须另取书面许可，个别文件声明优先。认可当前提案后，才将所审清单原始字节的 SHA-256 写入 `[tasks].accepted_manifest_sha256`；不要自动填写此值。未批准或清单发生变动均不能沿用该划分。

## 哪些工作没有做

`static_ok: true` 不是“题目能判对”。`qualified`、`oracle`、`nop`、`native_score_replay`、`product_launch` 在静态模式都为 `not_run`。本版命令不含动态执行器。拿到完整题包后，先静态检查；再在独立评测环境中验证参考交付物的分数高于空交付、同一份产物重新判卷分数一致、产品能以指定用户启动。ALW 还需对比新旧判卷器对同一份产物的结果。这些验证不应通过运行正式考试来代替。
