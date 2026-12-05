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

## ALW 单道练习题：同一交付物，新旧判卷对分

在有完整题包、ALW、Harbor 和所需镜像的评测机上，选一份**已知历史得分**的非空练习题交付物。用同一版题包准备好可信的旧 ALW 场景与 `hb-host setup` 生成的新场景；两侧都要把该题列为练习题。不要用正在写入的实验目录。以下命令只运行两个场景的 `score`，不启动求解模型，不初始化实验状态：

```sh
python -m harness_builder.alw_parity \
  --legacy /path/to/prepared/scenarios/alw \
  --native /path/to/generated/scenario \
  --task "$PRACTICE_ID" \
  --submission /path/to/archive/product/submission \
  --audit /private/audits/alw-parity-001
```

`--submission` 指向交卷文件所在目录，不是整个产品目录。`--audit` 的父目录须已存在，目标不能已存在，也不能与输入重叠。程序核对两侧选中题的文件树，确认新版只判 `/alb-workspace/submission`，再从归档制作快照、为两侧各建一份独立副本。文件树哈希覆盖相对路径、文件内容和文件是否可执行；不接受符号链接、硬链接文件或特殊文件。这些检查不锁定容器镜像或外部工具版本，应另行记录评测环境。

查看审计目录的 `comparison.json`：`0` / `match` 表示两次都成功且分数数值完全相等；`1` / `mismatch` 表示分数不同；`2` 表示输入无效或未取得两份有效分数，不把失败当作零分。若报告尚未生成，先看命令的标准错误；若某一侧失败，查该侧的 `logs/` 和 `private/`。审计目录含交付物和私有判卷信息，不要提交、公开或挂载给开发代理。

对分相等仅说明**这一份交付物**的新旧结果一致；请再核对历史得分，防止两边都得到同一个错误的分数。该工具不判定整个 ALW 题集已经验收。
