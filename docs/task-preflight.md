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

## 在可信评测机上做动态检查

`static_ok: true` 不等于判卷正确。默认静态模式的 `qualified`、`oracle`、`nop`、`native_score_replay`、`product_launch` 均为 `not_run`。填好站点的运行包文件夹并运行 `setup` 后，可显式运行：

```sh
hb-host tasks check --dynamic --task "$PRACTICE_ID" \
  --timeout "$SECONDS_PER_TASK" --audit /private/audits/qualification-001
```

程序会执行题目代码，只对已审查的本地题包运行。逐题用 Harbor 运行参考解和 nop，要求两者都有有效分数且参考分更高；再将参考交付物恢复到新环境，用原生判卷器重判，要求分数一致。最后以题目用户运行 Python 和产品版本命令。全程不调用模型、不初始化实验状态。ALW 每次只验一道题，另传 `--reference-product`（含 `artifacts/` 的产品根目录）及 `--expected-score`（已有记录的分数）代替参考解，不跳过 nop、重判或版本检查。

可重复 `--task`，也可选 `--all-practice`；逐题遇到第一个失败即停止。单独选择考题需要 `--include-exam`，`--all-selected` 明确包括考题。请对所有输出保密。`--timeout` 是**单题所有阶段**的总秒数。`--audit` 必须是新目录，位于项目、状态、题库和材料之外；查看其 `summary.json` 和每道题 `out/qualification.json` 的 `failed_at`，容器日志不要对外发送。返回 0 表示**本次所选**全部通过；缺失证据、超时和运行错误都不计作零分或通过。此检查不取代 ALW 旧新判卷对分，也不取代真实模型接入检查。混合私有题库的静态检查需要站点配置，详见[本地题库](task-bank.md)。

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

首次验收建议在上例末尾追加 `--expected-score "$ARCHIVED_SCORE" --check-empty`。`ARCHIVED_SCORE` 取自这份交付物已有的判卷记录，不要用本次重判的结果回填。这两个开关可以分别使用：

- `--expected-score` 不增加判卷次数，要求新旧分数都与指定的历史分数相等，按十进制数值精确比较。
- `--check-empty` 多运行一次原生判卷，不提供任何交卷文件。归档交付物的原生分数必须**严格高于实测的空交付分数**；不假设空交付得零分。这不是在 Harbor 里运行 `nop` agent。

启用任一开关后，报告的 `checks` 分项记录所选条件。`0` 表示全部成立；分数齐全但任一条件不成立返回 `1`；任何必需分数缺失则返回 `2`，相应检查标为 `null`。不加开关时仍只比较新旧两次判卷。即使所有检查都通过，也只验证这一道题的这一份交付物，不代表整个 ALW 题集已经验收。
