# 准备题目

> **Python 旧版资料**。Go 版请看[文件和表格接入](/tutorials/connect)，旧版镜像任务不能直接使用。

题目决定了优化的方向和结论的可信度。这一页讲三件事：怎么把一个真实案例做成题、怎么划分练习题和考试题、怎么接入现成的题集。

题目用 Harbor 的格式，每道题是一个文件夹。来源有三种：

| 来源 | 什么时候用 | 看哪一节 |
|---|---|---|
| 自己出题 | 把团队的业务案例做成题，最常见 | [出一道题](#author) |
| 现成的 Harbor 题集 | 已有 `alw` 或 `analog-design-bench` | [用现成的题集](#taskset) |
| 自己的练习题加共享考试题 | 考试题由管理员统一保管 | [共享考试题库](#task-bank) |

## 一道题长什么样

```text
tasks/stock-count/
├── instruction.md           题面
├── task.toml                交卷路径、工作目录、时限
├── environment/
│   ├── Dockerfile           做题的容器环境
│   └── counts.txt           公开给做题者的输入
├── solution/
│   └── solve.sh             出题人的参考解
└── tests/
    └── test.sh              判卷脚本
```

| 文件 | 谁能看到 | 什么时候用到 |
|---|---|---|
| `instruction.md` | 做题程序；练习题的还给开发 agent | 做题开始时从标准输入传给做题程序 |
| `task.toml` | `hb-host` 和 Harbor；练习题的还给开发 agent | 建容器、限时、收卷时读取 |
| `environment/` | 做题程序；练习题的还给开发 agent | 构建做题容器 |
| `solution/` | 只有出题人 | 只在 `tasks check --run` 验题时运行，正式做题从不运行 |
| `tests/` | 只有判卷容器 | 做题结束后判卷 |

练习题交给开发 agent 之前，`setup` 会去掉 `solution/` 和 `tests/`。考试题整个都不进开发沙盒。

## 出一道题：完整例子 {#author}

先向出题的人要四样东西：

1. 做题者要完成什么，结果写成什么格式；
2. 可以公开的输入文件；
3. 一份正确的结果；
4. 一份格式正确但内容错误的结果。

第 4 样容易被忽略，但它是检验判卷脚本的唯一办法：只检查“文件存在、格式合法”的判卷会给它满分。

下面的例子是一道点货题：两排货架分别有 17 件和 8 件，求总数。正确答案 `25`，容易少数一件写成 `24`。所有命令都可以直接复制执行。

### 第 1 步：生成骨架

```sh
hb-host new stock-demo --example tiny
cd stock-demo
hb-host tasks new stock-count
```

```text
task stock-count: /home/you/stock-demo/tasks/stock-count
files:
  instruction.md          task prompt (empty: fill before tasks check)
  task.toml               schema_version, artifacts, workdir
  environment/Dockerfile  container image & public inputs
  solution/solve.sh       reference solution (mode 0755)
  tests/test.sh           verifier writing /logs/verifier/reward.txt (mode 0755)
next:    add "stock-count" to project.toml [tasks], fill the files, then run hb-host tasks check,
         hb-host setup, and hb-host tasks check --run stock-count --wrong DIR
```

`--example tiny` 带来的 `example-exam` 在这里充当考试题，因为练习和考试两侧都不能为空。然后把新题登记为练习题，打开 `project.toml` 改成：

```toml
[tasks]
path = "tasks"
practice = ["stock-count"]
exam = ["example-exam"]
```

骨架是故意填不完整的：题面是空的，参考解直接失败，判卷固定给 0 分。没填完的题过不了检查。

### 第 2 步：填五个文件

```sh
task=tasks/stock-count

cat > "$task/instruction.md" <<'EOF'
读取 /work/counts.txt。每行是一个货架上的件数（非负整数）。
求总件数，写入 /work/answer：十进制整数一行，以换行符结尾，不要附加说明。
EOF

printf '17\n8\n' > "$task/environment/counts.txt"

cat > "$task/environment/Dockerfile" <<'EOF'
FROM python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7
WORKDIR /work
COPY counts.txt /work/counts.txt
EOF

cat > "$task/solution/solve.sh" <<'EOF'
#!/usr/bin/env bash
set -eu
awk '{sum += $1} END {print sum}' /work/counts.txt > /work/answer
EOF

cat > "$task/tests/test.sh" <<'EOF'
#!/usr/bin/env bash
set -eu
mkdir -p /logs/verifier
reward=0
if printf '%s\n' '25' | cmp -s - /work/answer; then reward=1; fi
printf '%s\n' "$reward" > /logs/verifier/reward.txt
EOF
```

`task.toml` 用骨架生成的就行，里面已经写了 `artifacts = ["/work/answer"]`，和题面里的交卷路径一致。

### 第 3 步：准备错误答案

```sh
mkdir -p samples/stock-wrong/artifacts/work
printf '24\n' > samples/stock-wrong/artifacts/work/answer
```

路径的规则：容器里的交卷路径去掉开头的 `/`，接在 `<文件夹>/artifacts/` 后面。`/work/answer` 对应 `samples/stock-wrong/artifacts/work/answer`。

错误答案要放在 `tasks/` 和 `materials/` 之外。`materials/` 里的东西开发 agent 都能看到。

### 第 4 步：静态检查

```sh
hb-host tasks check
```

```text
ok       practice  stock-count
ok       exam      example-exam
2 tasks, 0 with problems
```

这一步只读文件，不需要 Docker，几秒钟。它检查结构、交卷路径、禁止的联网设置、两侧有没有相同的题面。

### 第 5 步：在容器里验证

需要 Docker、Harbor 和配置好的站点文件，不调用模型。先在 `project.toml` 里填好模型名（见[教程 1](/tutorials/quickstart) 第 2 步），然后：

```sh
hb-host setup
hb-host tasks check --run stock-count --wrong samples/stock-wrong
```

```text
ok       practice  stock-count  reference 1  nop 0  replay 1  wrong 0  product ok
1 tasks, 0 with problems; details in /home/you/stock-demo/task-check/<时间>
```

五项全部符合预期，这道题就可以用了。

## 检查失败时 {#check-failed}

`tasks check --run` 依次做五件事，哪一项不符合预期，那一行就以 `PROBLEM` 开头并写明 `failed at ...`。

| 项 | 应该是 | 不是的话，通常因为 |
|---|---|---|
| `reference` | 参考解跑通并得到分数 | `Dockerfile` 构建失败；`solve.sh` 出错或没有执行权限；参考解没有在 `artifacts` 声明的每个路径都写出文件 |
| `nop` | 低于 `reference` | 判卷把“文件不存在”也算了分；或者参考解自己分数就很低 |
| `replay` | 等于 `reference` | 判卷读了没列在 `artifacts` 里的文件。重判时容器是全新的，只有交卷文件 |
| `wrong` | 低于 `reference` | 判卷只检查了格式，没检查内容；或者错误答案文件夹里缺了某个交卷文件 |
| `product` | `ok` | 题目镜像里没有 `python3`，或不是 glibc 系统；做题产品在这个镜像里启动不了 |

每次运行的日志在 `task-check/<时间>/<题号>/` 下：

| 文件 | 内容 |
|---|---|
| `result.json`、`traceback.txt` | 这道题的结果和出错时的堆栈 |
| `oracle/harbor.log` | `reference` 一步 |
| `nop/harbor.log` | `nop` 一步 |
| `replay/score.log`、`wrong/score.log` | 两次重判 |
| `version/harbor.log` | `product` 一步 |

## 每个文件怎么写

### instruction.md

做题程序只能看到题面，看不到 `task.toml`。所以题面里要写全三样：

- 输入文件在容器里的绝对路径，例如 `/work/counts.txt`；
- 结果写到哪个绝对路径，要和 `task.toml` 的 `artifacts` 一字不差；
- 格式要求：字段名、单位、小数位数、是否以换行结尾。

### task.toml

```toml
schema_version = "1.4"
artifacts = ["/work/result.json"]     # 交卷路径，判卷只能看到这里列出的东西

[environment]
workdir = "/work"                     # 做题程序和参考解从这里启动
cpus = 2                              # 可选
memory_mb = 4096                      # 可选
build_timeout_sec = 600               # 可选

[agent]
timeout_sec = 1800                    # 可选：这道题自己的做题时限（秒）
```

`artifacts` 可以是一个文件、多个文件，或整个文件夹（`["/work/out"]`）。规则：

- 必须是容器里的绝对路径，不能在 `/logs/` 下，路径之间不能重复或互相包含。
- 判卷时容器是全新的：先清空这些路径，再放入做题时收集到的文件。没列进来的临时文件，判卷时都不存在。
- 只收普通文件和文件夹，符号链接不收。

时限：每次做题实际能用的时间，是这道题的 `timeout_sec` 和项目的 `hours_per_task × 3600 − 站点的 reserve_seconds` 中较小的那个。`setup` 会打印哪些题用的是自己更短的时限。

题目容器不能联网。`task.toml` 里不能出现 `allow_internet`、`allowed_hosts`、`mcp_servers`，`network_mode` 只能是 `"no-network"`。

### environment/

这个文件夹是构建做题镜像的上下文。把公开的输入放进来，用 `COPY` 放到题面里写的路径。

```dockerfile
FROM python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7
WORKDIR /work
COPY input.csv /work/input.csv
```

两条限制：

- 镜像里要有 `python3`，并且是 glibc 系统。Alpine 这类 musl 镜像不支持。
- 不要把 `solution/` 或 `tests/` 的内容放进镜像，这个镜像就是做题环境。

题目需要较重的工具链（仿真器、EDA 工具、大量 Python 包）时，先单独构建一个团队共用的基础镜像，每道题的 `Dockerfile` 只写 `FROM` 和 `COPY`。否则每道题都要重装一遍，验题和正式运行都会很慢。

```dockerfile
FROM my-team/eda-tools:v1
WORKDIR /work
COPY netlist.sp /work/netlist.sp
```

### solution/solve.sh

它只在 `tasks check --run` 的 `reference` 一步运行，作用是证明题目按题面给的条件确实做得出来。运行时 `solution/` 挂在容器的 `/solution/`。

手里已经有正确结果文件时，不用重写求解过程，复制过去即可：

```sh
#!/usr/bin/env bash
set -eu
cp /solution/golden.json /work/result.json
```

### tests/test.sh

判卷脚本读交卷文件，把一个数字写到 `/logs/verifier/reward.txt`。也可以写 JSON 到 `/logs/verifier/reward.json`，形如 `{"reward": 0.75}`。分数必须是有限的数，不能是布尔值或 `NaN`。

**按用户确定的标准判卷。** 如果要求全部正确才通过，就保留 0 和 1 两种结果。若原规则允许分项给分，按确认过的权重计算。不要为了让练习成绩看起来有变化而改评分。

下面的模板检查四项指标，每项 0.25 分，任何意外情况都稳定地给 0 分：

```sh
#!/usr/bin/env bash
set -euo pipefail
mkdir -p /logs/verifier
trap 'printf "0\n" > /logs/verifier/reward.txt' ERR

python3 - <<'PY' > /logs/verifier/reward.txt
import json, math, pathlib

def is_num(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)

try:
    data = json.loads(pathlib.Path("/work/result.json").read_text(encoding="utf-8"))
    assert isinstance(data, dict)
except Exception:
    print("0")
    raise SystemExit(0)

checks = [
    data.get("status") == "ok",
    is_num(data.get("gain_db")) and data["gain_db"] >= 60.0,
    is_num(data.get("bandwidth_mhz")) and data["bandwidth_mhz"] >= 10.0,
    is_num(data.get("power_mw")) and 0 < data["power_mw"] <= 2.5,
]
print(f"{sum(checks) / len(checks):.4f}")
PY
```

判卷需要不能给做题者看的东西（保密的测试激励、专用的校验工具）时，让判卷在单独的镜像里运行：在 `task.toml` 里加上下面两行，并在 `tests/` 下放一个 `Dockerfile`。

```toml
[verifier]
environment_mode = "separate"
```

## 划分练习题和考试题

在 `project.toml` 的 `[tasks]` 里把题号分到两侧，两侧都不能为空，一道题不能同时在两侧。

```toml
[tasks]
path = "tasks"
practice = ["case-01", "case-02", "case-03"]
exam = ["case-04", "case-05"]
```

**要多少题。** 走通流程一侧一道就够。真要得出结论，建议 5 到 15 道练习题、5 到 10 道考试题：练习题覆盖常见的输入变化和容易出错的地方，考试题用来确认改进不是只对练习题有效。

**防止考试题泄露，工具强制三件事：**

- 划分一旦使用就锁定。第一次运行会用到状态文件夹的命令时，划分被记下来；之后再改 `practice` 或 `exam`，命令会拒绝。要换划分就新建项目。
- 两侧不能有内容相同的题面。
- 相关的题必须在同一侧。几道题如果是同一个案例改了参数得来的，给它们写同一个组名：

```toml
groups = { ota-cap1 = "ota", ota-cap2 = "ota" }
```

工具检查不了的要靠你自己：考试题和练习题不应该是同一个真实案例的改写；`materials/` 里不能有考试题的内容或答案。

## 让编程 agent 帮你出题

手里有那四样原材料，但不想自己写 Dockerfile 和脚本，可以把下面这段话连同文件一起交给 Claude Code、Codex 之类的编程 agent：

```text
请在当前 harness-builder 项目里，把下面的案例做成一道 Harbor 格式的题，并验证通过。

材料：
1. 题号：<例如 amp-gain-01>，放在 <practice 或 exam> 一侧
2. 基础镜像：<使用已核实的 image@sha256:摘要>
3. 公开的输入文件：<路径>
4. 任务和格式要求：<做题者要做什么；输入在容器的哪个路径；结果写到哪个绝对路径；字段和格式>
5. 正确结果文件：<路径>
6. 格式正确但内容错误的结果文件：<路径>
7. 固定评分标准：<指标、计算方式、缺交和错误如何计分，附样例和预期分数>

步骤：
1. 运行 hb-host tasks new <题号>，并把题号加进 project.toml 的 [tasks]。
2. 写 instruction.md：输入文件的容器路径、交卷文件的绝对路径、格式要求都要写明。
3. 核对 task.toml 的 artifacts 与题面的交卷路径完全一致；不加任何联网设置。
4. 把公开输入放进 environment/，写 Dockerfile；镜像保留 python3，不要 COPY solution/ 或 tests/。
5. 写 solution/solve.sh，产出全部交卷文件。
6. 写 tests/test.sh，按固定标准把分数写到 /logs/verifier/reward.txt。遇到规则没说清楚的情况先问我，不要自行定分。
7. 把错误结果放到 samples/<题号>-wrong/artifacts/ 下，路径是容器路径去掉开头的 /。不要放进 tasks/ 或 materials/。
8. 依次运行 hb-host tasks check、hb-host setup、
   hb-host tasks check --run <题号> --wrong samples/<题号>-wrong。
   有失败就看 task-check/<时间>/<题号>/ 下的日志，核对实现。不要根据实测结果改规则或预期分数。
```

## 用现成的题集 {#taskset}

工具内置了两个题集的题号清单和划分。在 `project.toml` 里写题集名和题目所在的文件夹：

```toml
[tasks]
taskset = "analog-design-bench"      # 或 "alw"
path = "/path/to/taskset/tasks"
practice = "practice"                # 用清单里的全部练习题；也可以写其中一部分题号
exam = "exam"
```

| 题集 | 划分 | 注意 |
|---|---|---|
| `analog-design-bench` | 36 道练习，14 道考试 | 划分目前是提议状态，`setup` 会打印一行提醒。题目内容的许可是 CC BY-NC 4.0，仅限非商业使用。 |
| `alw` | 12 道练习，14 道考试，另有 14 道备用 | 题目没有 `solve.sh`。验单题时要自己提供一份已知分数的交卷：`hb-host tasks check --run <题号> --reference <文件夹> --score <分数>`。 |

使用题集时不能改它的分组，也不能混入清单以外的题。

**共用的 `defaults.toml`。** 有的题集在题目文件夹的上一级放一份 `defaults.toml`，写所有题共用的设置。`tasks check` 和 `setup` 会把它合并进每道题的 `task.toml`，单题自己写了的键优先。自己的题集也可以这样用。

## 共享考试题库 {#task-bank}

团队希望考试题集中保管、出题的人和做优化的人分开时，管理员在站点文件里指定一个题库文件夹：

```toml
task_bank = "/data/hb-task-bank"
```

查看有哪些题组可用：

```sh
hb-host tasks list
```

```text
alw/reserve  14 tasks, used by 0 project(s)
```

项目里用自己的练习题，考试题写题组名：

```toml
[tasks]
path = "tasks"
practice = ["my-practice-01", "my-practice-02"]
exam_group = "alw/reserve"
```

每个项目第一次 `setup` 时，题库里会记一行使用记录，`tasks list` 显示的“被几个项目用过”就来自这里。一组考试题被用的次数越多，越有可能已经间接影响过外挂的设计，这个数字帮你判断它还适不适合当考试题。
