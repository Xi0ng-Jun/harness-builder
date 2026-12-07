# 题目检查 `hb-host tasks check`

在花模型额度之前，逐题查一遍：这道题能不能用。在含 `project.toml` 的项目目录运行：

```sh
hb-host tasks new opamp-01             # 生成题目骨架（可加 --tasks DIR 另指目录）
hb-host tasks check                   # 只读题目，不用 Docker，几秒钟
hb-host tasks check opamp-01 opamp-03 # 只查这几道
hb-host tasks check --run             # 另外在 Harbor 里把每道题跑一遍，不调用模型
hb-host tasks check --run opamp-01 --wrong samples/opamp-wrong  # 同上，并校验错误样例得分低于参考分
```

不写题号就查练习、考试两侧的全部题目。考试题也照查：这是研究员自己的命令，结果留在主机上，不进开发沙盒。每道题一行，最后一行是总数；全部没有问题时退出码为 0，否则为 1。

```
ok       practice  opamp-01
PROBLEM  exam      opamp-03  task.toml: no artifacts declared; add artifacts = ["/path/of/the/answer"], ...
2 tasks, 1 with problems
```

## 只读题目

每道题只看决定它能否接入的几项，问题照原样说出来（包括 TOML 解析器给出的行号和列号）：

- 题目文件夹存在，`instruction.md` 不为空，`task.toml` 能解析；
- 单步题（没有 `steps`），Linux；
- 声明了交卷位置 `artifacts`（在题目里，或在命名题集的选项里）；
- 有环境定义：`environment/Dockerfile`、`environment/docker-compose.yaml` 或 `task.toml` 里的 `[environment] docker_image`；
- 有判卷脚本 `tests/test.sh`；判卷用单独环境、且该环境自带脚本时除外；
- 题集用题目自带的参考解时，有 `solution/solve.sh`；
- 不要求联网或外部服务（`allow_internet`、`allowed_hosts`、`mcp_servers`、`network_mode`）：题目容器一律断网运行；
- 两侧没有字节相同的 `instruction.md`。

若题目文件夹的父目录存在 `defaults.toml`，`tasks check` 和 `setup` 会先把它里面的公共表项合并进每道题的 `task.toml`（不计 `defaults.toml` 自身的 `schema_version`，单题 `task.toml` 已写的键优先）。

文件照常读取，符号链接没有问题。资源数、环境变量、用户、时限等由 Harbor 自己检查，出错时在 `--run` 里看到 Harbor 的原话。改写过的题面或未声明的亲缘关系仍需人工检查。

## 在 Harbor 里跑一遍（`--run`）

先 `hb-host setup`。`setup` 之后改过 `project.toml`、站点文件或题目文件，命令会让你再运行一次 `setup`。每道题依次做四步，不调用模型：

1. 参考：用 Harbor 的 `oracle` 执行题目自带的参考解，记下分数；
2. 用 Harbor 的 `nop`（什么都不做）跑一次，记下分数；
3. 把参考的交卷交给我们的判卷命令 `score.py`，记下分数；
4. 可选（单题 `--wrong DIR`）：把错误答案文件夹（交卷在 `DIR/artifacts/` 下，须放在 `tasks/`、`materials/` 和 `--out` 之外）交给 `score.py`，要求分数严格低于参考分数；
5. 在题目镜像里以题目指定的用户启动 `python3` 和产品的查版本命令。

通过的条件：`nop` 有数值分数，参考分数高于 `nop`，第 3 步与参考分数相同，若传 `--wrong` 则第 4 步存在且严格低于参考分数，产品启动那一步成功。每一步的时限取场景自己的时限。一道题失败不影响其余各题照常进行。

结果写进 `task-check/<UTC 时间>/`（在项目文件夹里），可用 `--out DIR` 另指一个新的或空的文件夹。每道题一个子文件夹，里面是 Harbor 的作业文件夹和日志；失败的题另有 `traceback.txt`。整次检查的 `summary.json` 记着每道题的各步分数、产品那一步，以及失败在哪一步、原因和日志位置。屏幕上每道题一行：

```
ok       practice  opamp-01  reference 1  nop 0  replay 1  wrong 0  product ok
PROBLEM  practice  opamp-02  reference 1  nop 1  failed at nop: the reference score 1 is not above the nop score 1 (see opamp-02/nop/harbor.log)
```

这个文件夹里有考试题参考解的交卷，所以参考资料不能放在它里面，它也不能放在参考资料里面。

**没有参考解的题集**（参考方式为 `saved_artifact`，例如 ALW）：一次查一道题，给一份已有的产品文件夹（交卷在其 `artifacts/` 下）和它已知的分数，代替第 1 步：

```sh
hb-host tasks check --run "$PRACTICE_ID" --reference /path/to/saved/product --score 0.83
```

不给 `--reference` 时，这类题记为没有运行。

## 选用命名题集

把 `project.toml` 的 `[tasks]` 换成下面这样，`path` 指向各题文件夹所在的文件夹。一侧可以写该侧题号的非空子集；不能改写题集的分组，也不能把别的题混进来。

```toml
[tasks]
taskset = "alw"
path = "/path/to/alw/tasks"
practice = "practice"
exam = "exam"
```

- **ALW**：[清单](../src/harness_builder/tasksets/alw.toml)沿用既有划分：12 练习、14 考试、14 备用。备用题不进默认场景。没有参考解，`--run` 用上面的 `--reference` 写法。
- **Analog Design Bench**：[清单](../src/harness_builder/tasksets/analog-design-bench.toml)只有公开目录里的 50 个题号和一份分组提案（36 练习、14 考试），不含题目、答案或成绩。清单标为 `status = "proposed"`：可以直接使用，`setup` 和 `tasks check` 会打印一行，说明这个划分是尚未确认的提案。正式使用前请在看成绩之前审查分组。上游软件为 Apache-2.0，题目内容为 CC BY-NC 4.0；商业使用须另取书面许可。

## ALW：同一份交卷，新旧判卷对分

在有完整题包、ALW、Harbor 和所需镜像的评测机上，选一份**已知历史得分**的练习题交卷。准备好旧 ALW 场景和 `hb-host setup` 生成的新场景，两侧都把该题列为练习题。下面的命令只运行两个场景的 `score`，不启动模型：

```sh
python -m harness_builder.alw_parity \
  --legacy /path/to/prepared/scenarios/alw \
  --native /path/to/generated/scenario \
  --task "$PRACTICE_ID" \
  --submission /path/to/archive/product/submission \
  --audit /private/audits/alw-parity-001 \
  --expected-score "$ARCHIVED_SCORE" --check-empty
```

`--submission` 指向交卷文件所在的文件夹，不是整个产品文件夹。`--audit` 的父文件夹须已存在，目标不能已存在。`--expected-score` 要求新旧两次分数都等于历史分数；`--check-empty` 另判一次空交卷，要求历史交卷的分数高于它。结果在审计文件夹的 `comparison.json`：退出码 `0` 表示全部成立，`1` 表示分数不符，`2` 表示没拿到两份有效分数。这只验证这一道题的这一份交卷。
