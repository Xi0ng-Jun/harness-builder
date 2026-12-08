# 模块 1：题目准备与无代码制题

`harness-builder` 采用 **Harbor 格式**组织业务题目。无论你是接入现成的开源 Harbor 题集、团队自建新题，还是复用站点管理员维护的共享盲测题库，都可以用 `hb-host tasks` 系列命令完成校验、自动合并配置与留存审计。

## 方式一：接入开源 Harbor 题集

如果你手头有开源 Harbor 格式题集，在 `project.toml` 的 `[tasks]` 中声明 `taskset` 与本地题集路径 `path` 即可（不得私自改写 `groups` 或混入清单外题目）：

```toml
[tasks]
taskset = "alw"                    # 或 "analog-design-bench"
path = "/path/to/taskset/tasks"
practice = "practice"              # 也可写该组下非空题号列表
exam = "exam"                      # 也可写该组下非空题号列表
```

目前内置支持两个开源硬件/算法题集元数据：

| 题集名 | 状态与参考类型 | 题目划分 | 注意事项 |
|---|---|---|---|
| **`alw`** | `established` / `saved_artifact` | 12 练习、14 考试、14 备用（`reserve`） | 无 `solution/solve.sh`，固定交卷路径 `/alb-workspace/submission`；用 `tasks check --run` 验单题时需搭配 `--reference <DIR> --score <N>`。 |
| **`analog-design-bench`** | `proposed` / `oracle` | 共 50 题（36 练习、14 考试） | `setup` 与 `tasks check` 会提示该分组为提案（`status = "proposed"`）；代码采用 Apache-2.0，题目内容采用 **CC BY-NC 4.0**（非商业使用）。 |

### `defaults.toml` 自动合并机制

部分开源题集（如 `analog-design-bench`）会在题集根目录放一份 `tasks/defaults.toml` 来统一设置 `environment_mode = "separate"`、`network_mode = "no-network"` 等公共字段。**Harbor 0.24 本身并不直接读取 `defaults.toml`**，而是由 `hb-host tasks check` 与 `hb-host setup` 在校验和组装场景时自动合并写入每道题的 `scenario/tasks/<id>/task.toml`：

- `defaults.toml` 顶层的 `schema_version` 会被忽略（不覆盖单题版本声明）。
- 同名嵌套表递归合并；单题 `task.toml` 明确声明的标量或列表键优先覆盖 `defaults.toml`。

## 方式二：无代码制题（`hb-host tasks new` 五文件脚手架）

如果没有现成题集，只需在项目目录下执行 `hb-host tasks new <TASK_ID>`（也可加 `--tasks DIR` 指定目录，`TASK_ID` 不能命名为 `defaults.toml`），命令会立刻生成一套规范的五文件骨架：

```text
tasks/my-case-01/
├── instruction.md            # 题面（故意留空；未填写时 tasks check 直接拦截）
├── task.toml                 # schema_version="1.4", artifacts=["/work/answer"], workdir="/work"
├── environment/
│   └── Dockerfile            # FROM python:3.12-bookworm, WORKDIR /work（严禁 COPY 答案与判卷脚本）
├── solution/
│   └── solve.sh              # 0755，默认 exit 1（防止空骨架误过 --run）
└── tests/
    └── test.sh               # 0755，默认向 /logs/verifier/reward.txt 写入 0
```

::: warning 制作题目镜像时的两条铁律
1. **必须带 `python3` 且基于 glibc**：不要使用无 `python3` 的基础镜像或 musl / Alpine 镜像。
2. **严禁把 `solution/` 或 `tests/` 复制进 `environment/Dockerfile`**：题目镜像在练习、基线、开发和考试时都会作为做题环境启动，一旦打进镜像就会造成严重泄题。
:::

## 静态检查与真容器五步校验（`tasks check`）

填好题面、标准解和判卷脚本后，先跑零 Docker 依赖的秒级静态检查，再在 `setup` 后跑无模型真容器五步校验：

<TerminalBlock
  title="hb-host tasks check --run --wrong"
  badge="无模型验题"
  command="hb-host tasks check && hb-host setup && hb-host tasks check --run my-case-01 --wrong samples/my-case-01-wrong"
  output="ok       practice  my-case-01\n1 tasks, 0 with problems\n...\nresults: /path/to/proj/task-check/20261208T035500Z\nok       practice  my-case-01  reference 1  nop 0  replay 1  wrong 0  product ok\n1 tasks, 0 with problems; details in /path/to/proj/task-check/20261208T035500Z"
/>

`hb-host tasks check` 与 `--run` 分别帮你守住两道关：

1. **静态检查（秒级、无需 Docker）**：
   - 核对 `instruction.md` 非空、`task.toml` 可解析、单步任务（无 `steps`）、Linux 环境、声明了 `artifacts`、定义了环境镜像与 `tests/test.sh`（或独立判卷镜像）、`oracle` 模式下存在 `solution/solve.sh`；
   - 拦截题目中禁止出现的联网字段（`allow_internet`、`allowed_hosts`、`mcp_servers`、`network_mode`）；
   - 确保不同题目之间没有字节完全相同的 `instruction.md`。
2. **真容器五步检查（`--run`，无需大模型）**：
   - `reference`：运行 `solution/solve.sh`（或 `saved_artifact` 模式下单题传入 `--reference DIR --score N`）；
   - `nop`：空跑题目确认基础分存在且满足 `reference > nop`；
   - `replay`：只把收集到的 `artifacts/` 交给 `score.py` 干净重判，要求分数等于 `reference`（防止判卷脚本偷读容器内部临时文件）；
   - `wrong`（可选，单题配合 `--wrong DIR`，错误产物放在 `DIR/artifacts/...` 且 `DIR` 须位于 `tasks/`、`materials/` 和 `--out` 之外）：确认声明的产物都存在且 `wrong < reference`；
   - `product`：以题目配置的用户在题目镜像里校验 `python3` 与产品的 `version_command`。

全部报告与单题 Harbor 日志（`harbor.log`、`traceback.txt`、`replay/score.log`、`wrong/score.log`）会自动存入 `task-check/<UTC时间戳>/`。

## 共享考试题组：`hb-host tasks list` 与 `task_bank`

如果团队希望把一部分高价值考题集中由管理员托管在共享题库目录（防止业务开发者在本地直接看到考题源码），可在 `site.toml` 顶层配置 `task_bank = "/path/to/task-bank"`。

`hb-host tasks list` 读取 `site.toml` 中的 `task_bank` 路径（**它不读取当前项目的练习/考题划分，也不会打开具体题目内容**），列出站点可用的共享考试题组、题组内题目数量以及已被多少个不同项目 `setup` 使用过：

<TerminalBlock
  title="hb-host tasks list"
  badge="共享题库"
  command="hb-host tasks list"
  output="alw/reserve  14 tasks, used by 0 project(s)"
/>

目前内置发布的共享考题组规范是 `alw/reserve`（14 道备用题；仓库仅随包附带题号清单与电路族分组标签，不含题目正文，需由管理员把授权题目放到 `<task_bank>/alw/<task-id>/` 下）。

在自己的项目中复用共享考题组时，只需在 `project.toml` 里用本地练习题搭配 `exam_group`：

```toml
[tasks]
path = "tasks"
practice = ["my-practice-01", "my-practice-02"]
exam_group = "alw/reserve"
# 可选：为自建练习题标注分组族名（已知题库题号保持原有组名不可改）
groups = { my-practice-01 = "analog", my-practice-02 = "digital" }
```

每次有新项目运行 `hb-host setup` 时，系统会往 `<task_bank>/usage.jsonl` 记录一次使用（同一项目重复跑 `setup` 不会重复累加计数）。
