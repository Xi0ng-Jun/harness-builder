# 接入通用 Agent Benchmark

本教程演示在**不修改、不重新编译 `hb-host`** 的前提下，从一个空目录开始接入外部 Benchmark 题集，完成准备封存、双路等价性校验、自主开发导出、跨包经验迁移、独立判卷盲考、多产品同期配对复测、零模型重判与离线整簇重采样统计分析。

完整协议字段与安全约束见 [通用 Benchmark 契约](https://github.com/Xi0ng-Jun/harness-builder/blob/main/docs/benchmark-contract.md)。日常命令见 [命令速查](/reference/cli)，预留题隔离原则见 [预留题和盲考的区别](/reference/architecture)。

## 0. 内置可运行参考样例

仓库随附三个可直接参考或运行的真实接入包：

| 路径 | 形态与提交类型 | 特点与用途 |
| --- | --- | --- |
| `examples/benchmark/file-answer/` | 无 Docker 本地运行，`submission.kind = "file"` (`answer.json`) | `[0.0, 1.0]` 连续分（`pass_at = 1.0`），3 道练习题 + 2 道预留题，含精确 `Decimal`/`Fraction` 独立 `official` oracle，适合零容器环境快速走通全链路。 |
| `examples/benchmark/repo-repair/` | 多轮仓库修复，`submission.kind = "patch"` | Python + Shell 小型代码仓，覆盖多文件补丁采集与干净基线回放、`bin/*` 可执行位（`0755`）保留、隐藏测试集按通过比例连续计分，以及带 `temp_prefixes` 窄归一化的独立进程 `official` oracle。 |
| `adapters/harbor/` | 独立外部进程 Harbor 容器适配包（`source = "adapted"`） | 通过 `images.lock.json` 与 `hb-host bench lock-images` 锁定预构建本地 Docker 镜像 `sha256:<64hex>`、`platform` 与 `dockerfile_sha256`；`./official` 通过 `HARBOR_PYTHON` 调用锁定的真实 `harbor==0.24.0` 对原始 `raw_task/` 做双路对拍（缺失或版本不符时返回 `HARBOR_OFFICIAL_UNAVAILABLE`），全程在 `0700` 判卷专属暂存目录（`HB_GRADER_SCRATCH`）内通过 `docker create`/`cp`/`start -a`/`inspect` 隔离运行；随附真实上游 Apache-2.0 任务集 `adapters/harbor/testdata/upstream/`（`testdata/hello-container` 仅作合成单测夹具）。 |

---

## 1. 从空目录到封存任务包与等价性证明

### 1.1 创建目录与站点配置

```sh
mkdir my-bench && cd my-bench
hb-host prepare --local --apply --model YOUR_MODEL
```

需要对比多个内置编程 Agent（如 `claude-code`、`codex`、`dsh`）时，先通过 `hb-host product install claude-code` 安装产品运行时写入 `site.toml`。

### 1.2 编写 Adapter（`adapters/my-task/`）与原始数据（`raw-data/`）

Adapter 只需一个 `adapter.toml` 和可执行脚本（命令均为 `argv` 数组，不拼 shell；stdin 读入单行 JSON，stdout 输出有界单行 JSON；其中 `commands.prepare` 收到 `"op": "prepare"`，`commands.score` 收到 `"op": "score"`，`commands.oracle` 收到 `"op": "oracle"`）：

```toml
# adapters/my-task/adapter.toml
schema = 1
id = "my-task"
revision = "v1"
source = "official"
capabilities = ["workspace", "offline", "replayable"]

[submission]
kind = "patch"
max_bytes = 16777216
max_files = 1000
symlink_policy = "refuse"

[score]
direction = "higher"
min = 0.0
max = 1.0
failure = 0.0
pass_at = 1.0

[commands]
prepare = ["./prepare"]
score = ["./score"]
oracle = ["./official"]
```

### 1.3 锁定不可变镜像、封存任务包并运行项目级双路等价性校验

容器角色与任务环境严禁在运行期解析可变镜像标签（未锁定 `image_id = "sha256:<64hex>"` 会直接报 `IMAGE_UNLOCKED`）。若数据集或 `project.toml` 带有镜像引用，先用 `bench lock-images` 固化本机镜像摘要与 `platform`：

```sh
# 0. （容器题集可选）锁定源数据集与 project.toml 中的不可变 image_id / platform
hb-host bench lock-images --pack raw-data --apply

# 1. 准备并原子封存只读任务包（零模型调用）
HB_TRUSTED_NATIVE=1 hb-host bench prepare \
  --adapter adapters/my-task \
  --source raw-data \
  --out packs/v1 \
  --allow-dynamic \
  --require-disjoint-groups

# 2. 结合项目 Verifier 环境运行 score + oracle 双路对拍（Harbor 适配包需指定装有 harbor==0.24.0 的 HARBOR_PYTHON）
HB_TRUSTED_NATIVE=1 hb-host bench check \
  --project . \
  --pack packs/v1 \
  --conformance all \
  --out proofs/conformance.json
```

检查输出中 `conformance` 为 `verified` 且 `infra_ok` 为 `true`。传入 `--project .` 会将项目的 `[runtime.verifier]` 与 `[benchmark.environments.*]` 一并纳入 `proof_key`（与 `plan`、`optimize`、`compare`、`bench rescore` 共享同一校验键；后续若修改 Verifier 镜像、工作目录、入口或环境变量，旧证明自动失效并阻断启动 `CONFORMANCE_REQUIRED`）。若项目已有静态 `catalog.json` 而无需 `commands.prepare`，可省略 `--allow-dynamic` 与 `HB_TRUSTED_NATIVE=1` 直接封存。

---

## 2. 配置 `project.toml`、只读预览与自主开发导出

在项目根目录创建 `protocols/comparison.toml` 与 `project.toml`（注意：`mode = "benchmark"` 项目的任务和评分均来自 `pack`，不得同时声明冲突的 `[tasks]` 或 `[evaluation]`）：

```toml
# protocols/comparison.toml
schedule = "paired"
seed = 41
repeats = 2
parallel_runs = 4
max_start_skew_ms = 5000
stop_skew_ms = 30000
max_skew_breaches_per_pool = 5
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
```

```toml
# project.toml
format = 2
name = "my-bench-project"
mode = "benchmark"

[benchmark]
adapter = "adapters/my-task"
pack = "packs/v1"
protocol = "protocols/comparison.toml"
require_conformance = true

[benchmark.products.solver-portable]
product = "portable"

[benchmark.products.solver-claude]
product = "claude-code"

# 可选：按任务环境与产品声明不可变执行画像及兼容性矩阵（工作区自动挂载至解析后的 workdir，支持具名非 root user 如 "agent"）
[benchmark.environments.py312-repo]
image_ref = "local/bench-py312:1.0"
image_id = "sha256:9f8e7d6c5b4a392817161514131211100f0e0d0c0b0a09080706050403020100"
platform = "linux/amd64"
workdir = "/workspace/repo"
user = "agent"

[benchmark.matrix.py312-repo.solver-claude]
env = { PYTHONUTF8 = "1" }

[runtime.solver]
backend = "docker"
image_ref = "local/bench-py312:1.0"
image_id = "sha256:9f8e7d6c5b4a392817161514131211100f0e0d0c0b0a09080706050403020100"
platform = "linux/amd64"
user = "agent"
cpus = 2
memory_mib = 2048
pids = 256
network = "none"

[runtime.developer]
backend = "trusted-native"

[runtime.verifier]
backend = "docker"
image_id = "sha256:9f8e7d6c5b4a392817161514131211100f0e0d0c0b0a09080706050403020100"
platform = "linux/amd64"
user = "agent"
network = "none"

[agent]
product = "solver-portable"
model = "YOUR_MODEL"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.25

[developer]
product = "claude-code"
model = "YOUR_MODEL"
hours = 1.0
requests = 120

[limits]
parallel_runs = 4
score_seconds = 120
enter_seconds = 60

[limits.run_budget]
requests = 40
```

执行零模型验题、自主开发优化与交付物导出：

```sh
# 纯只读预览（不调 Adapter、不调 Docker、不调模型）
hb-host plan

# 离线验题（通过正式 Verifier 校验 reference / wrong / nop / replay，零模型调用）
hb-host plan --test

# 预览并批准一次自主开发优化（或使用前台简写 hb-host go）
PLAN_ID=$(hb-host --json optimize --time-limit 1h | jq -r .plan_id)
HB_TRUSTED_NATIVE=1 hb-host optimize --time-limit 1h --foreground --accept-plan "$PLAN_ID"
# 等价前台命令：HB_TRUSTED_NATIVE=1 hb-host go --time-limit 1h --accept-plan "$PLAN_ID"

# 导出通过交付校验的冻结 Harness 包与经审阅的经验快照
hb-host export deliveries/v1
hb-host experience export reviewed/experience --format jsonl
```

---

## 3. 跨包经验迁移（`study`）与独立判卷盲考（`exam-server`）

### 3.1 独立判卷域建包、授权与公开投影

判卷账号在 `0700` 判卷目录封存完整包，向开发账号仅导出不含预留题与隐藏测试的公开项目与签名授权：

```sh
# [判卷账号] 1. 在含 reserved 题的数据所有者项目目录先完成零模型离线验题
(cd /srv/hb-exam/owner-project && HB_TRUSTED_NATIVE=1 hb-host plan --test)

# 2. 初始化 0700 独立判卷存储域并封存完整考试包（若验证器为 trusted-native 需带 HB_TRUSTED_NATIVE=1）
hb-host exam-server init --store /srv/hb-exam/domain
EXAM_PACK_ID=$(HB_TRUSTED_NATIVE=1 hb-host --json exam-server pack --store /srv/hb-exam/domain --project /srv/hb-exam/owner-project | jq -r .pack)

# 3. 签发单次配对盲考授权并将一次性令牌写入受控文件（0600）
GRANT_JSON=$(hb-host --json exam-server grant --store /srv/hb-exam/domain --pack "$EXAM_PACK_ID" --uses 1)
GRANT_ID=$(printf '%s' "$GRANT_JSON" | jq -r .grant)
printf '%s\n' "$(printf '%s' "$GRANT_JSON" | jq -r .token)" > /srv/shared/exam.token
chmod 0600 /srv/shared/exam.token

# 4. 导出不含预留题与隐藏测试的公开项目（自动写入签名 exam-binding）
hb-host exam-server export-public \
  --store /srv/hb-exam/domain \
  --pack "$EXAM_PACK_ID" \
  --out /srv/shared/public-project \
  --backend unix:/srv/shared/exam.sock \
  --grant "$GRANT_ID" \
  --token-file /srv/shared/exam.token

# 5. 启动本地 Unix Socket 独立判卷服务（也可用 stdio 模式配合受控通道）
HB_TRUSTED_NATIVE=1 hb-host exam-server serve --store /srv/hb-exam/domain --socket /srv/shared/exam.sock
```

> [!NOTE]
> 正式盲考必须由独立判卷 OS 账号运行 `exam-server`（此时 `blind = true`）；若在同一 OS 账号下做本机联调测试，需显式设置 `HB_EXAM_SAME_USER_TEST=1`，账本与结果会如实标注 `isolation = "same-user-test"` 且 `blind = false`，绝不冒充跨账号盲考。

### 3.2 跨包成对迁移实验（`fresh` vs `inherited`）

在新的目标任务包（公开项目目录）中，将上一包导出的经审阅经验 `reviewed/experience` 注入 `inherited` 臂，与无经验 `fresh` 臂进行独立成对开发（`--pairs N` 表示独立开发对数，每对各自拥有隔离工作区与相同开发预算；未交付的一侧如实保留在总表分母中，绝不以 `v0` 顶替）：

```sh
cd /srv/shared/public-project

# 0. 初始化本机 site.toml，为导出的公开包生成等价性证明（当 require_conformance = true 时必做），并完成零模型离线验题
hb-host prepare --local --apply --model YOUR_MODEL
HB_TRUSTED_NATIVE=1 hb-host bench check --project . --pack packs/v1 --conformance all
HB_TRUSTED_NATIVE=1 hb-host plan --test

# 1. 预览并执行 3 对独立开发轮次（可选加 --include-baseline 同时纳管 stock 基线臂）
STUDY_ID=$(hb-host --json --state .hb/studies/transfer study plan \
  --pairs 3 --experience ../my-bench/reviewed/experience | jq -r .plan_id)
HB_TRUSTED_NATIVE=1 hb-host --state .hb/studies/transfer study run \
  --pairs 3 --experience ../my-bench/reviewed/experience --accept-plan "$STUDY_ID"

# 2. 封存各对交付物并生成盲考排程计划 ID（若步骤 1 启用了基线臂则同步加 --include-baseline）
SEALED_EXAM_ID=$(hb-host --json --state .hb/studies/transfer study seal | jq -r .plan_id)

# 3. 凭封存产出的 plan_id 提交至独立 exam-server 执行同期配对盲考（本机单账号联调时额外加 HB_EXAM_SAME_USER_TEST=1）
HB_TRUSTED_NATIVE=1 hb-host --state .hb/studies/transfer study exam --accept-plan "$SEALED_EXAM_ID"

# 4. 查看从账本重算的完整交付率与配对盲考结果
hb-host --state .hb/studies/transfer study results
```

---

## 4. 多产品冻结复测（`compare`）与状态恢复

无需启动任何 Developer，直接对比多个 Solver 产品与多个冻结 Harness 快照（或 `hb-host export` 导出的交付包目录）。同一 `[[comparisons]]` 组内必须同产品、同环境、同模型与预算（仅 Harness 不同）；跨产品矩阵由各自合法的同产品比较组组成：

```toml
# comparisons.toml
split = "practice"

[[arms]]
id = "portable-stock"
product = "solver-portable"
harness = "versions/stock"

[[arms]]
id = "portable-delivered"
product = "solver-portable"
harness = "deliveries/v1"

[[arms]]
id = "claude-stock"
product = "solver-claude"
harness = "versions/stock"

[[arms]]
id = "claude-delivered"
product = "solver-claude"
harness = "deliveries/v1"

[[comparisons]]
id = "effect-portable"
arms = ["portable-stock", "portable-delivered"]
pool = "pool-a"

[[comparisons]]
id = "effect-claude"
arms = ["claude-stock", "claude-delivered"]
pool = "pool-b"
```

执行配对评测、查看进度、确认启动时差暂停与导出逐位置 JSONL：

```sh
# 1. 预览确定性块排程（总位置数、所需并发容量、最大请求/时长预算）
COMPARE_ID=$(hb-host --json --state comparisons/ab compare plan --spec comparisons.toml | jq -r .plan_id)

# 2. 执行（中断后重复同一条命令即按持久化账本边界幂等恢复）
hb-host --state comparisons/ab compare run --spec comparisons.toml --accept-plan "$COMPARE_ID"

# 3. 查看实时位置进度、剩余预算或暂停原因
hb-host --json --state comparisons/ab compare status

# 4. 若触发软时差阈值暂停（stage="paused" / INFRA_PAUSED），由操作者显式确认后继续派发新块
hb-host --state comparisons/ab compare run \
  --spec comparisons.toml --accept-plan "$COMPARE_ID" \
  --ack-skew "effect-portable/r1/task-01" --operator "$USER"

# 5. 查看汇总结果并导出逐位置 JSONL
hb-host --state comparisons/ab compare results
hb-host --state comparisons/ab compare results --format jsonl > observations.jsonl
```

### `status` / `compare` 错误码、暂停状态与恢复动作速查

| 状态或错误码 | 触发原因 | 允许的唯一恢复 / 下一步动作 |
| --- | --- | --- |
| `PLAN_CHANGED` | `project.toml`、任务包、镜像 ID、`comparisons.toml` 或协议在审批后发生改动，或复用了其他范围的 `--accept-plan`。 | 重新运行 `compare plan --spec comparisons.toml`（或新建 `--state` 目录），审查新 `plan_id` 后批准。 |
| `INSUFFICIENT_CAPACITY` | `parallel_runs` 小于任一比较块的臂数宽度（例如 3 臂配对块但 `parallel_runs = 2`）；系统拒绝静默退化为串行。 | 调大 `project.toml` 与 `protocols/comparison.toml` 的 `parallel_runs`（或改用显式 `schedule = "independent"`）后重做 `plan`。 |
| `INFRA_PAUSED` (`stage = "paused"`) | 块内最晚与最早真实启动时间差超过软阈值 `max_start_skew_ms`；全局立即暂停派发新块，保留在途任务与原始配对。 | 检查宿主负载与模型网关延迟后，执行 `compare run --accept-plan "$COMPARE_ID" --ack-skew BLOCK_ID` 记录操作者确认并恢复。 |
| `PROTOCOL_FAILED` (`stage = "protocol_failed"`) | 单块启动差超过硬阈值 `stop_skew_ms`（含实时看门狗检测到单侧迟迟未启动），或单池累计违例超过 `max_skew_breaches_per_pool`。 | **不可通过 `--ack-skew` 解除**。只能运行 `compare results` 导出有分母的诊断数据；报告自动禁止给出确认性结论（`confirmatory_allowed = false`）。 |
| `INCOMPLETE` (`stage = "incomplete"`) | `_bridge` 四态启动确认（`launch_intent` → `agent_started` / `agent_start_failed` / `start_unconfirmed`）中，崩溃发生在 `launch_intent` 之后且处于 `start_unconfirmed`，或单侧已 `agent_started` 另一侧未启动/崩溃（C1 规则严禁自动补跑顶替；仅当整块均在 `launch_intent` 前或确证 `agent_start_failed` 时才安全回队）；已落盘提交仅缺评分的位置会在重跑 `compare run` 时零模型自动补判。 | 先重跑原 `compare run --accept-plan "$COMPARE_ID"` 让可恢复块自动补记/补判；对确属 `start_unconfirmed` 或单侧失步的块运行 `compare results` 作非确认性诊断。 |

---

## 5. 零模型重判（`bench rescore`）与离线任务族统计分析

### 5.1 判分规则升级后的零模型重判

修改评分器并重新 `bench prepare` 生成新包 `packs/v2` 后，可在**不启动任何模型网关、不启动 Solver 或 Developer、不改动原实验账本**的前提下重判全部已封存提交：

```sh
# 1. 只读预览：检查提交完整性、新旧 judge_hash 差异与 0 模型费用承诺
AUDIT_ID=$(hb-host --json bench rescore --source-state comparisons/ab --pack packs/v2 --out audits/v2 | jq -r .audit_id)

# 2. 批准执行重判（也可改用 --external-manifest FILE 导入受控提交清单）
HB_TRUSTED_NATIVE=1 hb-host bench rescore \
  --source-state comparisons/ab \
  --pack packs/v2 \
  --out audits/v2 \
  --accept-plan "$AUDIT_ID"
```

输出 `audits/v2/rescore.json` 列出逐次新旧分数、翻转类别（`pass_to_fail`、`fail_to_pass`、`score_changed`、`unchanged`、`indeterminable`）、按 `split`/`arm` 汇总均值以及受影响的开发期练习反馈（`affected_practice_feedback`）。**注意**：重判只能修正冻结版本成绩，不能还原开发 Agent 当时若收到新反馈会采取的不同开发决策。

### 5.2 按任务族整簇重采样（`examples/benchmark/offline_analyze.py`）

将第 4 步导出的 `observations.jsonl` 交给随附离线分析器，按 `task_group` 整簇 Bootstrap 计算区间并执行 Bonferroni 多重比较校正：

```sh
python3 -B examples/benchmark/offline_analyze.py observations.jsonl \
  --metric first_attempt_success \
  --pass-at 1.0 \
  --seed 20261228 \
  --resamples 10000 \
  --multiple-comparison bonferroni \
  --out analysis.json
```

只有当所有计划位置均已结算且全部 `infra_ok = true`、无协议硬停止时，`confirmatory_allowed` 才为 `true`；否则自动输出 `refused_non_confirmatory`。

---

## 6. 信任边界、不支持的能力与费用核对清单

上线或交接前请逐项核对：

1. **不支持的能力（准备或检查阶段直接拒绝）**：
   - 需要实时公共互联网访问、在线 MCP 或外部 API 的任务（容器强制 `--network none`）。
   - 跨题共享外部可变状态、不可快照的在线裁判或非重放多阶段外部环境。
   - `docker-compose.yml` 多容器编排（HB 不内置 Compose 解释器；复合判卷须由判卷侧批准的 `official-runner` 独立承载）。
   - `--privileged`、宿主 Docker Socket 挂载、`cap_add`、`pid=host`、`root`/`0` 容器用户或未锁定 `sha256:<64hex>` 的可变镜像标签（`IMAGE_UNLOCKED`，需先运行 `hb-host bench lock-images --apply`）。
2. **信任、隔离与证据等级**：
   - 纯 `docker` 角色运行无需 `HB_TRUSTED_NATIVE=1`，所有判卷暂存（`HB_GRADER_SCRATCH`、`hb-grade-*`）与运行暂存强制 `0700` 目录 / `0600` 文件权限，零组/全局可读位；任何角色使用 `trusted-native` / `official-runner` 或在宿主运行动态 `prepare` / `oracle` 脚本时，必须审阅代码后显式设置 `HB_TRUSTED_NATIVE=1`。
   - `source = "official" | "adapted" | "custom"` 与 `conformance = "verified" | "mismatch" | "unverified" | "not_applicable"` 分开记录；`adapted`（如 `adapters/harbor`，其 `./official` 强制校验锁定的 `harbor==0.24.0`，缺失时返回 `HARBOR_OFFICIAL_UNAVAILABLE`）或 `require_conformance = true` 必须通过 `bench check --project . --conformance all` 取得匹配的 `verified` 证明方可启动。
3. **费用与公开归档边界**：
   - `plan`、`bench prepare`、`bench check`、`plan --test`、`compare plan`、`bench rescore` 全程 **0 模型调用**。
   - 所有会产生模型费用的命令（`optimize`、`go`、`try`、`study run`、`study exam`、`compare run`）均须先预览预算上限，再以精确匹配的 `--accept-plan ID` 显式授权。
   - 公开归档（`hb-host archive DIR`）自动剔除隐藏测试、预留题路径与原始 ID 及所有密钥；仅授权私有归档保留冻结提交实体用于离线 `bench rescore`。
