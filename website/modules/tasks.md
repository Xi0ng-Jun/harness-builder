# 模块 1：题目准备与无代码制题

在 `harness-builder` 中，所有评测对象都以 **Harbor 格式**组织。不管你是把团队自有的业务案例做成题目、直接接入现成的开源 Harbor 题集，还是结合站点管理员托管的共享盲测题库，都可以用 `hb-host tasks` 系列命令完成脚手架生成、静态检查、无模型真容器验题与防泄题锁定。

## 一、先搞懂：在 `hb-host` 里“一套题”长什么样、怎么划分？

### 1. 项目目录与 `project.toml` 中的 `[tasks]`

一个自建题目项目在磁盘上通常长这样：

```text
my-project/
├── project.toml                 # 声明练习题与考试题的划分（[tasks]）
├── materials/                   # 只读专家经验材料（开发教练可见，绝不能放考题或答案）
├── samples/                     # 验题用的反例目录（必须放在 tasks/ 和 materials/ 之外）
│   └── my-case-01-wrong/
│       └── artifacts/
│           └── work/
│               └── result.json
└── tasks/                       # 题目总目录（每个子目录是一道题）
    ├── defaults.toml            # 可选：所有题目共用的默认 task.toml 字段
    ├── my-case-01/              # 练习题目录
    ├── my-case-02/              # 练习题目录
    └── my-exam-01/              # 保留考试题目录
```

在 `project.toml` 里，通过 `[tasks]` 把 `tasks/` 下的文件夹分成 **`practice`（练习侧）** 和 **`exam`（考试侧）** 两组（两侧都不能为空，且同一道题不能同时出现在两侧）：

```toml
[tasks]
path = "tasks"
practice = ["my-case-01", "my-case-02"]
exam = ["my-exam-01"]

# 可选：同源变体分组，强制同组题目只能全在练习侧或全在考试侧
groups = { my-case-01 = "ota", my-case-02 = "ota" }
```

### 2. 题量准备建议

- **最小跑通闭环**：只需要 **1 道练习题 + 1 道考试题** 就能走完 `setup` → `baseline` → `develop` → `exam` 全流程。
- **真实业务调优推荐**：准备 **5～15 道练习题**（刻意覆盖常见边界条件、输入格式变化与高频易错点）+ **5～10 道保留考题**（用于开发交付后的最终盲测验收，防止外挂只对练习题过拟合）。

### 3. 练习题 vs 考试题的可见性边界（防泄题核心）

`harness-builder` 通过物理隔离与锁定机制保证“提分真实有效”：

| 对比项 | 练习题（`practice`） | 考试题（`exam`） |
|---|---|---|
| **开发教练能否看到题面与输入** | **能看到**：`hb-host setup` 将剥离后的练习题复制到只读 `/tasks/<题号>/`（包含 `instruction.md`、`task.toml` 和 `environment/`），教练也可用 `hb enter` / `hb run` 进容器调试。 | **完全不可见**：不会挂进开发沙盒，沙盒里的任务简报 `BRIEF.md` 和 `/tasks` 均不含任何考题题号、题面、输入或运行日志，仅在最终 `exam` 阶段于沙盒外运行。 |
| **标准解与判卷源码** | `hb-host setup` **自动剥离 `solution/` 和 `tests/`**，开发沙盒完全看不到参考答案与判卷脚本。 | 同样完全不可见，且在沙盒外独立运行。 |
| **判卷得分与日志** | **默认私有**：Harbor 判卷目录存入宿主机的 `HB_PRIVATE_SCORE`，沙盒内默认只能看到 `score.json` 的最终得分数字，看不到判卷详细日志（除非 `[tasks]` 显式配置 `public_verifier_files`）。 | 仅在考试阶段运行，默认 `uses = 1`，考完即在账本中永久封禁继续开发。 |

此外，系统还有三道防泄题硬保险：

1. **划分锁文件（`state/split.lock.json`）**：首次运行会创建 `state/` 的命令（如 `check`、`baseline`、`develop`、`go`、`status`、`add-material`、`exam` 等）时，当前 `practice`、`exam` 与 `groups` 会写入 `state/split.lock.json` 锁定；之后哪怕重新运行 `hb-host setup` 或继续命令，一旦 `[tasks]` 划分与锁文件不一致都会直接报错拒绝。
2. **题面字节级跨侧去重**：`hb-host tasks check` 与 `hb-host setup` 会对比所有题目的 `instruction.md` 原始字节（SHA-256），自动拦截内容完全相同的题目同时出现在练习侧和考试侧。
3. **同源变体分组（`groups`）**：如果多道题由同一个母电路或母案例改参数得来（例如 `ota-cap1`、`ota-cap2`），务必在 `[tasks]` 配置 `groups = { ota-cap1 = "ota", ota-cap2 = "ota" }`（未列出的题目默认以自身题号为组名）。系统会强制同组题目必须全在同一侧，避免“拿变体 A 练手、拿变体 B 当考题”造成虚假提分。

### 4. 三种题目来源速览

| 来源方式 | 适用场景 | 核心配置 |
|---|---|---|
| **① 自建业务题（最常用）** | 把团队自有业务案例、网表、脚本任务做成 Harbor 题 | `hb-host tasks new` + 本地 `[tasks] path` |
| **② 接入现成开源 Harbor 题集** | 直接复用标准评测集（如 `alw`、`analog-design-bench`） | `[tasks] taskset = "..."` + `path` |
| **③ 本地练习题 + 共享盲测题库** | 团队内部练习，考题集中由站点管理员托管防本地泄露 | 本地 `practice` + `exam_group` + `site.toml` `task_bank` |

---

## 二、解剖一道题：5 个核心文件各自写什么、谁能看、在容器哪里跑？

每道 Harbor 题目目录下有 5 个核心部分。先把全局关系看清，再逐个拆开写：

| 文件/目录 | 核心职责 | 谁能看到？ | 容器内路径与运行时机 |
|---|---|---|---|
| **`instruction.md`** | 给做题程序的任务说明 | 做题程序（通过 `stdin` 收到）；开发教练（仅限练习题 `/tasks/<题号>/instruction.md`） | 做题容器启动时作为标准输入 `stdin` 传入（本身不要求挂载进工作区） |
| **`task.toml`** | 声明 `artifacts` 交卷路径、工作目录、资源与超时 | 宿主机 `hb-host` 与 Harbor；开发教练仅能读练习题的 `/tasks/<题号>/task.toml`（做题程序运行时看不到它） | 由宿主机读取以控制容器建置、超时与交卷采集 |
| **`environment/` + `Dockerfile`** | 定义断网做题镜像并打包公开输入文件 | 做题程序与开发教练（仅限练习题 `/tasks/<题号>/environment/`） | `environment/` 是镜像构建上下文；`COPY` 进镜像的文件在容器内（如 `/work/`）供做题读写 |
| **`solution/solve.sh`** | 出题人的标准参考解 | **仅出题人与 `tasks check --run`**（`setup` 会对练习题剥离，开发与正式做题均不可见） | **正式做题绝不运行**；仅在 `tasks check --run` 第 1 步由 Harbor `oracle` 挂载到 `/solution/solve.sh`（在 `workdir` 下执行） |
| **`tests/test.sh`**（+ 可选 `tests/Dockerfile`） | 读取交卷产物并计算评分写入 `/logs/verifier/` | **仅判卷阶段容器**（`setup` 会剥离；默认私有，不向开发教练暴露源码与细节） | 做题结束（或独立 `score.py` 重判）后在容器内执行，结果写入 `/logs/verifier/reward.txt` 或 `reward.json` |

### 1. `instruction.md`（题面）

做题开始时，启动器会把 `instruction.md` 的全文通过**标准输入（`stdin`）**传给做题程序（例如 `claude-code`、`dsh`、`codex` 或你的自研产品）。

::: warning 写题面最容易踩的坑：路径与格式必须自包含
做题程序在容器内运行时**看不到 `task.toml` 里的 `artifacts` 列表**！因此，`instruction.md` 必须明确写清以下三件事：
1. **输入文件在哪**：容器内的精确绝对路径（如 `/work/input.csv`）；
2. **交卷文件写到哪**：与 `task.toml` `artifacts` 完全一致的精确绝对路径（如 `/work/result.json`）；
3. **格式要求**：字段名、单位、编码、小数位数或换行要求。
:::

### 2. `task.toml`（题目配置与交卷清单）

下面是推荐的单题 `task.toml` 带注释模板：

```toml
schema_version = "1.4"

# 交卷产物清单：系统只在做题结束后提取这里声明的路径用于判卷
artifacts = ["/work/result.json"]

[environment]
workdir = "/work"          # 容器内工作目录，solve.sh 与做题程序默认从这里启动
cpus = 2                   # 可选：分配 CPU 核数
memory_mb = 4096           # 可选：内存上限（MB）
build_timeout_sec = 600    # 可选：镜像构建超时（秒）

[agent]
timeout_sec = 1800         # 可选：单题做题超时上限（秒）

# [verifier]
# environment_mode = "separate"   # 可选：需要独立判卷镜像（tests/Dockerfile）时打开
```

编写 `task.toml` 时需要注意三条关键规则：

- **实际做题超时计算公式**：单题实际给到做题选手的超时秒数为 `min(task [agent] timeout_sec, project [solver] hours_per_task * 3600 - site reserve_seconds)`（注意是先从项目 `hours_per_task * 3600` 减去站点预留收卷秒数 `reserve_seconds`，再和单题 `timeout_sec` 取最小值）。如果某道题设的 `timeout_sec` 比剩余项目预算更短，`hb-host setup` 会在终端打印提示提醒你。
- **严禁联网配置**：所有做题容器都以 `--network none` 严格断网运行。`[environment]`、`[agent]`、`[verifier]`、`[verifier.environment]` 中严禁出现 `allow_internet`、`allowed_hosts`、`mcp_servers`，或除 `"no-network"` 之外的 `network_mode`。
- **`artifacts` 契约与“干净重判”机制（极其重要）**：
  - **支持的形式**：可写单个文件（`["/work/answer"]`）、多个文件（`["/work/a.json", "/work/b.csv"]`）、整个输出目录（`["/work/out"]`），或 Harbor 字典写法 `[{"source": "/work/out", "exclude": ["*.tmp"]}]`（`service` 仅支持省略或 `"main"`）。
  - **路径合法性要求**：必须是容器内规范 POSIX 绝对路径——以 `/` 开头、不能是 `/` 本身、不能放在 `/logs/...` 之下、不能包含 `..` 或末尾多余 `/` 与 `//`、且多条路径之间不能重复或互相嵌套（例如不能同时写 `/work/out` 和 `/work/out/report.json`）。
  - **文件类型限制**：收集与交卷校验时只接受**普通文件和普通目录**，符号链接、硬链接（`st_nlink != 1`）和特殊文件会被忽略或直接拒收。
  - **干净重判机制**：做题结束后，系统只从做题容器提取 `artifacts` 中声明的路径；进入全新判卷容器重跑 `tests/test.sh` 前，判卷代理会先在容器内执行 `rm -rf` **清空所有 `artifacts` 声明的路径**（防止基础镜像里原有的同名文件冒充作答），再把收集到的产物上传进去。因此，**所有未列入 `artifacts` 的临时文件、中间脚本或草稿，在正式判卷时一律不存在！**

### 3. `environment/` 与 `Dockerfile`（做题环境与公开输入）

`environment/` 目录就是构建做题镜像时的 Docker 构建上下文，把允许求解者看到的输入数据放进去，再用 `COPY` 放进容器即可：

```dockerfile
FROM python:3.12-bookworm
WORKDIR /work
COPY input.csv /work/input.csv
```

::: danger 制作题目镜像时的两条铁律
1. **镜像里必须保留 `python3` 且基于 glibc**：沙盒启动器通过 `python3` 拉起做题程序，且挂载进去的内置/自研运行包依赖 glibc（**不支持无 `python3` 的镜像或 Alpine/musl 镜像**）。
2. **严禁把 `solution/` 或 `tests/` 复制进 `environment/Dockerfile`**：`environment/` 构建出的镜像会在练习、基线、开发和考试时作为做题环境启动，一旦把答案或判卷脚本打进镜像就会造成彻底泄题。
:::

::: tip 实用提速技巧：重型工具链一定要抽成共用离线基础镜像
如果业务需要 `ngspice`、开源/商业 EDA 工具或大量科学计算 Python 包，**千万不要在每道题的 `environment/Dockerfile` 里重复写 `apt-get` 或 `pip install`**。正确做法是先在宿主机预先 build 一个团队共用基础镜像（例如 `my-team/eda-tools:v1`），然后每道题的 `environment/Dockerfile` 只写三行：

```dockerfile
FROM my-team/eda-tools:v1
WORKDIR /work
COPY netlist.sp /work/netlist.sp
```

这样每道题的镜像构建不到 1 秒，也不会因为 Docker 缓存失效拖慢 `tasks check --run` 和正式优化。
:::

### 4. `solution/solve.sh`（标准参考解）

很多新手会误以为“开发或做题时会跑 `solve.sh`”。实际上：**正式做题（`baseline`、`hb run`、`deliver`、`exam`）和开发优化全程绝不会运行 `solution/solve.sh`**！

它的唯一作用，是在你制题后跑 `hb-host tasks check --run` 第 1 步（`reference`）时，由 Harbor 的 `oracle` 模式把 `solution/` 挂载到容器 `/solution/`，在 `workdir` 下执行一次 `/solution/solve.sh`：
- 一方面生成一份标准满分交卷产物；
- 另一方面向自己和团队证明“只靠题面给的公开条件，这道题确实闭环可解”。

如果出题人手头已经有一份手工验证过的标准结果文件（比如 `solution/golden.spi`），不需要重写整套求解逻辑，`solve.sh` 只需一行复制即可（记得保留 `0755` 可执行权限，`hb-host tasks new` 已默认设好）：

```sh
#!/usr/bin/env bash
set -eu
cp /solution/golden.spi /work/circuit.spi
```

### 5. `tests/test.sh`（判卷考官：二值分 vs 连续部分分 + 独立判卷容器）

`tests/test.sh` 负责读取容器里 `artifacts` 交付物并产出数字分数。`harness-builder` 要求判卷结果必须为有限数值（`int` 或 `float`，不能是布尔值、`NaN` 或 `inf`），Harbor 支持两种写入方式：

- **写法 A（最简推荐）**：向 `/logs/verifier/reward.txt` 写入单个数字（如 `1`、`0` 或 `0.75`）；
- **写法 B（结构化）**：向 `/logs/verifier/reward.json` 写入 JSON 对象（如 `{"reward": 0.75}`；若你在 `project.toml` `[tasks]` 配了自定义 `reward_key`，也可写入对应键名）。

#### 二值分（`0 / 1`）vs 连续部分分（`0.0 ~ 1.0`）

在只验证单一答案对错的简单题里，写 `0` 或 `1` 即可；但在包含多项工程指标（例如格式合法、增益达标、带宽达标、功耗达标）的复杂任务上，**强烈建议写成连续部分分（`0.0 ~ 1.0`）**。因为全有全无的 `0 / 1` 判分会让开发教练在初期频繁拿到一堆 `0` 分而看不出改进方向；而部分分能把“每改对一项指标就从 `0.25` 涨到 `0.75`”的细粒度梯度信号喂给开发教练，通常能大幅加快自动调优的收敛速度。

下面是一份可直接复制使用的 **Bash + 内嵌 Python 连续部分分 `tests/test.sh` 模板**（自带 `trap` 异常兜底，保证任何意外报错或缺失文件都会稳定输出 `0` 而非让 Harbor 判卷异常中断）：

```sh
#!/usr/bin/env bash
set -euo pipefail
mkdir -p /logs/verifier

write_zero() {
  printf '0\n' > /logs/verifier/reward.txt
}
trap 'write_zero' ERR

python3 - <<'PY' > /logs/verifier/reward.txt
import json, math, pathlib

sub = pathlib.Path("/work/result.json")
if not sub.is_file():
    print("0")
    raise SystemExit(0)

try:
    data = json.loads(sub.read_text(encoding="utf-8"))
except Exception:
    print("0")
    raise SystemExit(0)

if not isinstance(data, dict):
    print("0")
    raise SystemExit(0)

def is_num(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)

gain_db = data.get("gain_db")
bw_mhz = data.get("bandwidth_mhz")
power_mw = data.get("power_mw")

# 按 4 项工程指标分别打分，每项通过得 0.25 分（满分 1.0）
checks = [
    data.get("status") == "ok",
    is_num(gain_db) and gain_db >= 60.0,
    is_num(bw_mhz) and bw_mhz >= 10.0,
    is_num(power_mw) and 0 < power_mw <= 2.5,
]
score = sum(1 for ok in checks if ok) / len(checks)
print(f"{score:.4f}")
PY
```

#### 何时需要独立判卷镜像（`[verifier] environment_mode = "separate"` + `tests/Dockerfile`）？

默认情况下，判卷脚本会在题目自带的环境镜像里执行。但如果你的判卷器需要加载**保密测试激励（如 `tests/benches/`）、专用仿真校验库或不想装进做题镜像的重型工具**，可以在 `task.toml` 启用独立判卷模式：

```toml
[verifier]
environment_mode = "separate"
```

同时在 `tests/` 下提供 `tests/Dockerfile`（或 `tests/docker-compose.yaml` / `[verifier.environment] docker_image`）来打包判卷专属依赖。这样做题镜像保持轻量且完全不接触判卷激励，只有最终判卷容器才会使用独立镜像核对交付物。

---

## 三、手把手完整制题流程（从出题人“四样原材料”到 `--wrong` 五步验题通过）

在动手建题前，先让懂业务但不一定要写代码的出题人准备好**四样原材料**（外加判分标准）：

1. **任务目标**：求解者要完成什么任务、输出什么格式、依据什么标准算对或部分得分；
2. **公开输入**：允许做题程序看到的原始输入文件（如网表、日志、CSV、配置文件）；
3. **一份正确交付**：人工或标准流程跑出来的满分结果文件；
4. **一份格式合法但内容算错的反例交付**：格式完全符合要求（例如 JSON 字段齐全、文件非空），但关键数值或结论算错了的错误结果文件。

### 第 1 步：生成五文件骨架并登记到 `project.toml`

在项目目录下执行 `hb-host tasks new`（若需指定目录可加 `--tasks DIR`；题号不能命名为 `defaults.toml`）：

```sh
hb-host tasks new my-case-01
```

命令会立即生成 `tasks/my-case-01/`，其中 `instruction.md` 故意留空、`solution/solve.sh` 默认 `exit 1`、`tests/test.sh` 默认写 `0`（两个脚本都已自动设好 `0755` 可执行权限），防止未填完的空骨架误过检查。接着打开 `project.toml`，把 `my-case-01` 加入 `[tasks]` 的 `practice`（或 `exam`）列表中（注意 `practice` 与 `exam` 两侧均须非空）。

### 第 2 步：填写 5 个文件的内容

按第二节的说明依次填入：
1. `instruction.md`：写明输入文件路径、输出 `artifacts` 的精确容器绝对路径与格式；
2. `task.toml`：核对 `artifacts` 与题面输出路径逐字一致，按需调整 `workdir`、`timeout_sec` 或 `[verifier] environment_mode = "separate"`；
3. `environment/` 与 `environment/Dockerfile`：放入公开输入并 `COPY` 到容器目标路径，严禁 `COPY` `solution/` 或 `tests/`，保留 `python3` 与 glibc；
4. `solution/solve.sh`：生成或复制标准满分产物到 `artifacts` 路径；
5. `tests/test.sh`：验证 `artifacts` 内容并向 `/logs/verifier/reward.txt`（或 `reward.json`）写入合法得分。

### 第 3 步：准备 `--wrong` 错解反例目录（路径映射规则）

把出题人提供的“格式合法但内容算错”的反例交付放进独立的 `samples/` 目录。**路径映射规则非常简单：把 `task.toml` `artifacts` 里的容器绝对路径去掉最前面的 `/`，直接拼在 `<反例目录>/artifacts/` 之下**：

```text
容器内 artifacts 声明                        宿主机 --wrong 目录里的对应路径
──────────────────────────────────────────   ───────────────────────────────────────────────────────
/work/answer                             ──▶ samples/my-case-01-wrong/artifacts/work/answer
/work/out/report.json                    ──▶ samples/my-case-01-wrong/artifacts/work/out/report.json
/work/out（整个输出目录）                  ──▶ samples/my-case-01-wrong/artifacts/work/out/...
```

如果 `artifacts` 声明了多个路径，`<反例目录>/artifacts/` 下必须把**每一个**声明的产物都准备齐全。

::: warning 反例目录必须放在 `tasks/`、`materials/` 和 `--out` 之外
- 不能放进 `tasks/`：避免混入题目目录引发误扫描或打包污染；
- 不能放进 `materials/`：否则 `materials/` 会被挂载进开发沙盒，把错解反例（甚至答案结构提示）泄漏给开发教练；
- 不能与 `--out` 输出目录重叠：`tasks check --run` 会主动拦截路径重叠。
:::

### 第 4 步：先静态排错，再 `setup` + 无模型五步动态验题

静态检查零 Docker 依赖、秒级出结果；通过后再 `hb-host setup` 组装场景，并执行带 `--wrong` 的五步真容器验题（全程无需消耗大模型 Token）：

<TerminalBlock
  title="静态检查与真容器五步校验"
  badge="无模型验题"
  command="hb-host tasks check my-case-01 && hb-host setup && hb-host tasks check --run my-case-01 --wrong samples/my-case-01-wrong"
  output="ok       practice  my-case-01\n1 tasks, 0 with problems\n...\nresults: /path/to/proj/task-check/20261208T035500Z\nok       practice  my-case-01  reference 1  nop 0  replay 1  wrong 0  product ok\n1 tasks, 0 with problems; details in /path/to/proj/task-check/20261208T035500Z"
/>

### 第 5 步：五步动态验题失败含义与排障速查表

只要上面输出出现 `PROBLEM`（`failed at ...`）（而非 5 步全 `ok`），请按以下对照表直接定位根因：

| 验证步骤 | 正常预期 | 常见失败含义与排查方向 |
|---|---|---|
| **`reference`** | 跑通并拿到参考满分 | `environment/Dockerfile` 构建失败；`solution/solve.sh` 非零退出或无可执行权限；或参考解未在 `artifacts` 声明的所有路径写出普通文件/目录。 |
| **`nop`** | 得分严格低于 `reference`（`reference > nop`） | 什么都不做的空容器得分不低于参考解（说明 `tests/test.sh` 把文件缺失/默认状态误判成了高分，或 `reference` 自身分太低）。 |
| **`replay`** | 干净重判得分严格等于 `reference` | 把收集到的 `artifacts` 放进全新容器用 `score.py` 重判时分数变了。**最常见原因**：`tests/test.sh` 偷读了未列入 `artifacts` 的容器临时文件或中间目录。 |
| **`wrong`** | 错解得分严格低于 `reference`（`wrong < reference`） | `<反例目录>/artifacts/<rel>` 缺少某项声明产物；或 `wrong >= reference`，说明 `tests/test.sh` 只检查了“文件存在/JSON 合法”，没有真正核对业务内容对错！ |
| **`product`** | 探针退出码 `0` 且输出版本号 | 题目镜像缺少 `python3`；缺少 `task.toml` `[agent] user` 指定的容器用户；或产品运行时因缺 glibc / 权限问题无法在题目镜像内执行 `version_command`。 |

**日志位置**：每次 `--run` 都会在 `task-check/<UTC时间戳>/` 下生成总览 `summary.json`，并在 `task-check/<UTC时间戳>/<题号>/` 下保存排障所需的全部原始日志：
- `result.json` 与 `traceback.txt`（单题结果与异常堆栈）
- `oracle/harbor.log`（`reference` 步骤日志）
- `nop/harbor.log`（`nop` 空跑日志）
- `replay/score.log` 与 `wrong/score.log`（干净重判与错解重判日志）
- `version/harbor.log`（产品探针校验日志）

---

## 四、不会写 Dockerfile / Shell？直接让 AI 编程助手帮你批量制题

如果你是芯片、仿真、算法或其他垂直领域的业务工程师，手里已经有“四样原材料”，可以直接把下面这段提示词连同你的原始案例文件一起发给 Claude Code、Antigravity 或 Codex，让编程助手全自动建题并验到全绿：

```text
请帮我在当前 harness-builder 项目中把手头的业务案例做成一道规范的 Harbor 题目，并完成全链路验题。

【我提供的原材料】
1. 题号：<例如 amp-gain-01>（归入练习侧 practice / 考试侧 exam）
2. 基础镜像：<例如 python:3.12-bookworm 或团队共用镜像 my-team/eda-tools:v1>
3. 公开输入文件：<给出本地文件或目录路径>
4. 任务目标与格式要求：<描述求解者要做什么，输入在容器哪、最终交卷文件写到容器哪个绝对路径、具体字段和格式>
5. 标准正确交付文件：<给出 golden 文件路径>
6. 格式合法但内容算错的反例文件：<给出 wrong 文件路径>
7. 判分标准：<写明如何打分；如果有多项指标，请写成 0.0~1.0 连续部分分>

【请你严格按以下步骤执行】
1. 运行 `hb-host tasks new <题号>` 创建五文件骨架，并在 `project.toml` 的 `[tasks]` 中加入该题号。
2. 编写 `tasks/<题号>/instruction.md`（必须写清所有输入文件的容器路径、输出交卷文件的精确绝对路径及格式要求）。
3. 编写 `tasks/<题号>/task.toml`（核对 `artifacts` 与题面输出路径完全一致，不添加任何联网配置）。
4. 把公开输入放进 `tasks/<题号>/environment/` 并编写 `Dockerfile`（基于我指定的基础镜像，保留 python3 与 glibc，严禁 COPY solution/ 或 tests/）。
5. 编写 `tasks/<题号>/solution/solve.sh`（0755 权限）生成或复制标准正确交付，确保能独立产出全部 `artifacts`。
6. 编写 `tasks/<题号>/tests/test.sh`（0755 权限，带 `trap` 兜底写 `0`），按我的判分标准把 0.0~1.0 分数写入 `/logs/verifier/reward.txt`。
7. 在 `samples/<题号>-wrong/artifacts/...` 下按容器路径去掉开头 `/` 的映射规则放好错误反例（绝对不要放进 `tasks/` 或 `materials/`）。
8. 依次运行 `hb-host tasks check`、`hb-host setup` 和 `hb-host tasks check --run <题号> --wrong samples/<题号>-wrong`。如果任何一步失败，请根据 `task-check/<UTC时间戳>/<题号>/` 下的日志自动修复，直到 5 步全部显示 `ok`。
```

---

## 五、接入现成开源 Harbor 题集（含 `defaults.toml` 自动合并）与站点共享考题库（`task_bank`）

如果你不需要从零出题，也可以直接接入现成的开源 Harbor 题集，或用团队共享盲测题库搭配本地练习题。

### 1. 接入内置清单的开源 Harbor 题集（`taskset`）

在 `project.toml` 的 `[tasks]` 中声明 `taskset` 与本地题集路径 `path` 即可（**不得私自覆盖 `groups` 或混入清单外题号**；`practice` / `exam` 可直接写 `"practice"` / `"exam"` 全选该侧，也可写该侧下的非空题号子集）：

```toml
[tasks]
taskset = "alw"                    # 或 "analog-design-bench"
path = "/path/to/taskset/tasks"
practice = "practice"              # 也可写该侧非空题号列表，例如 ["task-01", "task-02"]
exam = "exam"                      # 也可写该侧非空题号列表
```

目前内置支持两个开源硬件/算法题集元数据清单：

| 题集名 | 状态与参考类型 | 题目划分 | 注意事项 |
|---|---|---|---|
| **`alw`** | `established` / `saved_artifact` | 12 练习、14 考试、14 备用（`reserve`） | 无 `solution/solve.sh`，固定交卷路径 `/alb-workspace/submission`（并预设公开判卷文件清单）；用 `hb-host tasks check --run <题号>` 验单题时需搭配 `--reference <DIR> --score <N>`（`<DIR>` 下须含 `artifacts/`）。 |
| **`analog-design-bench`** | `proposed` / `oracle` | 共 50 题（36 练习、14 考试） | `setup` 与 `tasks check` 会提示该分组为提案（`status = "proposed"`）；代码采用 Apache-2.0，题目内容采用 **CC BY-NC 4.0**（非商业使用）。 |

### 2. `<task_root>/defaults.toml` 自动递归合并机制

部分开源题集（如 `analog-design-bench`）会在题集根目录放一份 `tasks/defaults.toml` 来统一设置 `environment_mode = "separate"`、`network_mode = "no-network"` 等公共字段。**Harbor 0.24 本身并不直接读取 `defaults.toml`**，而是由 `hb-host tasks check` 与 `hb-host setup` 在校验和组装场景时自动合并写入每道题的 `scenario/tasks/<题号>/task.toml`：

1. `defaults.toml` 顶层的 `schema_version` 会被自动忽略（不覆盖单题版本声明）；
2. 同名嵌套表（`dict`）会进行**递归合并**；
3. 单题 `task.toml` 明确声明的标量或列表键优先覆盖 `defaults.toml` 中的同名键。

### 3. 站点共享盲测考题库（`task_bank` + `exam_group`）

如果团队希望把一批高价值考题集中由站点管理员托管在共享题库目录（避免业务开发者在本地直接接触考题源码），可在 `site.toml` 顶层配置：

```toml
task_bank = "/path/to/task-bank"
```

管理员将授权题目放到 `<task_bank>/alw/<task-id>/` 后，任何成员都可以运行 `hb-host tasks list` 查看当前站点可用的共享考题组、题量以及已被多少个不同项目使用过（**该命令只读 `site.toml` 与 `<task_bank>/usage.jsonl`，不读取任何 `project.toml` 或具体题目正文**）：

<TerminalBlock
  title="查看站点共享考试题组"
  badge="共享题库"
  command="hb-host tasks list"
  output="alw/reserve  14 tasks, used by 0 project(s)"
/>

目前内置发布的共享考题组规范是 `alw/reserve`（14 道备用题；软件包仅附带题号清单与电路族分组标签，不含题目正文，且以 `saved_artifact` 模式参与考试，默认交卷路径为 `/alb-workspace/submission`）。在自己的项目中接入时，只需用本地练习题搭配 `exam_group`：

```toml
[tasks]
path = "tasks"
practice = ["my-practice-01", "my-practice-02"]
exam_group = "alw/reserve"

# 可选：仅允许为自建练习题标注分组族名（已知题库题号保持原有组名不可修改）
groups = { my-practice-01 = "analog", my-practice-02 = "digital" }
```

每次有新项目运行 `hb-host setup` 时，系统会自动向 `<task_bank>/usage.jsonl` 追加一条使用记录（同一项目在同一 `exam_group` 下重复跑 `setup` 不会重复累加计数）。注意 `[materials] paths` 同样禁止与 `task_bank` 目录重叠。
