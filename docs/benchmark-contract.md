# 通用 Agent Benchmark 契约 (`mode = "benchmark"`)

本文定义 Harness Builder（HB）通用 Benchmark 运行时的外部适配包协议、封存锁文件、执行隔离与信任模型、判分等价性等级、同期配对排程、零模型重判以及离线统计契约。无需重新编译 `hb-host`，第三方只需提供符合本契约的普通目录即可接入新题集，并复用开发（`optimize`/`go`）、跨包经验迁移（`study`）、独立盲考（`exam-server`）、冻结版本复测（`compare`）和零模型重判（`bench rescore`）。

## 1. 架构边界与不支持的能力

### 1.1 职责划分

- **外部 Adapter 目录**：仅拥有题目转换（可选 `prepare`）、单次提交判分（`score`）与独立官方路径等价核验（可选 `oracle`）。Adapter 是无状态外部进程，**不感知实验臂（arm）、重试、模型密钥、并发池或账本**。
- **`hb-host` 核心**：唯一拥有项目身份锁定、容器/进程组隔离、按运行签发的 Unix Socket 模型网关租约、C1 崩溃恢复状态机、确定性配对排程、公私投影与审计归档。

### 1.2 明确拒绝与不支持的能力

为保证每次 Trial 可重放、无跨题污染且可离线复核，以下能力在准备或验题阶段明确拒绝（Fail-Closed）：

| 不支持项 | 拒绝原因与行为 |
| --- | --- |
| **实时公共互联网访问** | Docker 角色强制 `--network none`；需要联网下载依赖、`allow_internet = true`、外部 MCP 服务或在线 API 的任务在准备/检查阶段直接拒绝（如 `HARBOR_REFUSED_INTERNET`）。 |
| **跨题共享外部状态 / 在线不可快照裁判** | 每个 Trial 从干净基线副本启动，结束后销毁临时目录与容器；声明 `replayable = false`、`external_state`、`live_judge` 或宿主可变卷挂载的任务拒绝接入。 |
| **通用 Docker Compose 解释器** | HB 核心不解析 `docker-compose.yml` 或编排 sidecar 拓扑（`HARBOR_REFUSED_COMPOSE`）。多服务复合评分如需运行，只能封装在判卷方显式批准的 `official-runner` 外部官方判分程序内。 |
| **特权拓扑与宿主 Docker Socket 暴露** | 严禁向 Solver 或被评提交授予 `--privileged`、`cap_add`、`devices`、`pid=host` 或挂载 `/var/run/docker.sock`（`HARBOR_REFUSED_PRIVILEGED`）。 |
| **未锁定可变镜像标签与隐式构建/拉取** | 未绑定 `image_id = "sha256:<64hex>"` 的可变标签在规划、对拍、判卷与运行期统一拒绝（`IMAGE_UNLOCKED`）；须通过 `hb-host bench lock-images [--project DIR \| --pack DIR] [--lockfile FILE] --apply` 显式锁定 `image_id` 与 `platform`（`image_ref` 仅保留作来源溯源，运行期只执行锁定的 `image_id` 并强制 `--pull=never`，绝不重新解析可变标签）。 |

---

## 2. 信任模型与判分可信度等级

### 2.1 角色执行后端与 `HB_TRUSTED_NATIVE`

项目在 `project.toml` 中按角色（`[runtime.solver]`、`[runtime.developer]`、`[runtime.verifier]`）独立声明执行后端：

| 后端 | 适用角色 | 隔离属性与 `HB_TRUSTED_NATIVE=1` 要求 |
| --- | --- | --- |
| `docker` | `solver`, `developer`, `verifier` | 本地 Docker CLI、`--pull=never`、`--network none`、非 root 用户（支持具名非 root 用户如 `"agent"` 或数字 `uid:gid`，严禁空值/`root`/`0`）、CPU/内存/PIDs 限额、按任务 `profile.WorkDir` 挂载工作区（绝不硬编码 `/work`）、只读基础挂载、独占模型租约 Socket。**纯 `docker` 角色运行无需设置 `HB_TRUSTED_NATIVE=1`**。 |
| `trusted-native` | `solver`, `developer`, `verifier` | 以当前 OS 用户启动受控进程组（超时连同子进程组 `SIGKILL`），不承诺防止同账号读取宿主可读文件。**任何角色使用或默认落入 `trusted-native` 时，执行命令必须显式设置 `HB_TRUSTED_NATIVE=1`**，否则立即拒绝（`TRUSTED_NATIVE_REQUIRED`）。 |
| `official-runner` | 仅 `verifier` | 由判卷方显式批准的外部官方判卷编排程序执行，不向 Solver 开放。在宿主执行时同样要求 `HB_TRUSTED_NATIVE=1`。 |

此外，动态准备脚本（`commands.prepare`）和宿主机等价性对拍（`bench check --conformance all` 调用 `commands.oracle`）在宿主直接执行外部程序时，也必须显式传入 `--allow-dynamic`（针对 `prepare`）并设置 `HB_TRUSTED_NATIVE=1`。

**Docker Solver 启动预检**：准备好本地站点与镜像后，运行 `hb-host bench check --project . --probe-solver portable`（将 `portable` 换成实际产品 ID）。每个任务环境只启动一次，使用矩阵解析后的镜像、用户、工作目录、环境变量、挂载和容器入口。入口必须将参数传递给 `_bridge`。探针检查非 root 身份、工作区和临时目录写入、子进程启动标记及到本地 Unix socket 的回环请求。它使用空白工作区、模拟输入，不加载真实产品配置、不运行 Agent、不调用模型。命令会实际运行镜像入口和项目声明的挂载，仅对已审查配置显式启用；`plan` 不启动容器。

`SOLVER_PROBE_FAILED` 会按环境列出失败。私有 `0700` 挂载要求容器用户能够访问宿主文件；脚本入口需要该用户可读且可执行。预检不重写镜像或授权，不替代正式运行和判分等价性证明。可追加 `--conformance all`，预检失败时不会开始判分。

### 2.2 判分来源（`source`）× 等价性证明（`conformance`）

HB 将“判分器来源声明”与“实测等价性证据”严格分离，构成 `3 × 4` 证据矩阵：

- **`source`（声明于 `adapter.toml`）**：
  - `official`：直接调用官方判卷程序或官方测试套件。
  - `adapted`：对官方评分流程做了打包或结构化适配（**默认强制要求 `conformance = verified` 才允许启动正式实验或比较**）。
  - `custom`：用户自定义评分标准（默认值，绝不自动冒充 `official`）。
- **`conformance`（由 `hb-host bench check` 实测并写入内容寻址证明 `proofs/<proof_key>.json` 与 `conformance.json`）**：
  - `verified`：覆盖全部有效任务目录与声明环境；每个包含 `checks` 的任务在 `reference`、`wrong`、`nop`（空交）、`replay`（同提交重放）及附加 `--sample` 上与独立 `oracle` 双路对拍全部一致（不仅比对分数，还比对归一化后的最终 `cwd`、`services` 序列、`argv`、入口、环境、挂载语义、镜像 ID、退出码与失败分类）。
  - `mismatch`：`score` 与 `oracle` 在分数、失败分类或任一执行字段（如工作目录、服务启动顺序）上出现分歧；**直接阻断启动（`CONFORMANCE_MISMATCH`）**。
  - `unverified`：未运行 `--conformance all`、缺少 `oracle` 或存在未覆盖任务/环境；若项目配置 `require_conformance = true` 或 `source = "adapted"`，拒绝启动（`CONFORMANCE_REQUIRED`）。
  - `not_applicable`：无外部官方基准的纯自定义规则本地探索，报告中如实标注，不声称官方等价。

> [!IMPORTANT]
> `bench check --project DIR [--pack DIR] --conformance all` 与 `plan`、`optimize`/`go`、`compare`、`bench rescore` 共享同一套 Verifier 环境派生逻辑（`ResolveVerifierConformanceEnv`）：任何输入或执行环境变更（`adapter.toml`、判分脚本一字节、任务目录、Verifier `backend`/`image_id`/`platform`/`workdir`/`user`/`entrypoint`/`env`、`[benchmark.environments.*]`、任务抽样 `--sample` 或归一化规则）都会改变 `proof_key`，使旧证明自动失效并触发 `CONFORMANCE_REQUIRED`。

### 2.3 不可变环境矩阵（`[benchmark.environments.*]` / `[benchmark.matrix.*.*]`）与 `0700` 判卷暂存隔离

- **环境画像与兼容性矩阵**：任务包 `catalog.json` 的 `environments.<env>` 可结合 `project.toml` 中的 `[benchmark.environments.<env>]` 与 `[benchmark.matrix.<env>.<product>]`（及可选 `.solver` / `.developer` / `.verifier` 子表）解析为不可变 `ExecutionProfile`（`image_id`、`platform`、`workdir`、`user`、`entrypoint`、`env`、`mounts`）。任一冲突（如未显式覆盖的镜像或平台不匹配、缺失绑定或 root 用户）立即拒绝（`ENVIRONMENT_INCOMPATIBLE` / `ENVIRONMENT_INVALID`）；解析后的环境摘要纳入 `condition_id`、`evaluation_id`、`plan_id`、`exam-binding` 与 `rescore` 计划哈希。
- **`0700` 判卷专属暂存与零全局可读泄露**：所有判卷暂存根目录（`HB_GRADER_SCRATCH` / `/tmp/hbharbor-uid<uid>`、`hb-grade-*`）及运行期暂存树强制使用 `0700` 目录与 `0600` 文件（冻结快照紧缩为 `0500`/`0400`），严禁 `0755`/`0777`/`0666`/`0644` 组或其他用户可读位；容器判卷（含 `DockerVerifierRunner` 与 Harbor）通过受控暂存或 `docker create` + `docker cp` + `docker start -a` + `docker inspect` + `docker rm -f` 隔离执行，不向同机非判卷账号暴露题目或提交。

---

## 3. 费用边界与零模型调用保证

| 命令阶段 | 模型调用 | Adapter 进程执行 | 账本与状态写盘 |
| --- | --- | --- | --- |
| `hb-host plan`（不含 `--test`） | **0（严格禁止）** | **0（严格禁止）** | 纯只读预览 |
| `hb-host bench prepare` | **0（严格禁止）** | 静态目录为 0；声明 `prepare` 时需 `--allow-dynamic` | 仅原子写入新 `--out` 目录 |
| `hb-host bench lock-images` | **0（严格禁止）** | **0（严格禁止）** | 预览只读；`--apply` 写入锁定的 `image_id` 与 `platform` |
| `hb-host bench check` | **0（严格禁止）** | 默认检查已有证明；`--conformance all` 双路运行 `score` + `oracle`，`--probe-solver PRODUCT` 显式试启动 Docker 容器 | `0700` `proofs/`、可选 `--out`、临时探针目录 |
| `hb-host plan --test` / `optimize --test` | **0（严格禁止）** | 仅通过正式 Verifier 路径校验样本（`reference`/`wrong`/`nop`/`replay`） | 写 `task-check/` 验题缓存 |
| `hb-host compare plan` | **0（严格禁止）** | **0（严格禁止）** | 纯只读计算确定性 `schedule.json` 摘要与总预算上限 |
| `hb-host bench rescore` | **0（不启动网关/Solver/Developer）** | 预览为 0；`--accept-plan` 后仅对已封存提交幂等调用 `score` | 源状态 100% 只读，新审计账本写入 `--out` |
| `optimize` / `go` / `study run` / `compare run` | **受批复上限约束** | 按运行调用 | 必须携带精确匹配的 `--accept-plan ID` |

网关按每次运行签发独立 Unix Socket 租约（`LeaseUnix`），只向容器/子进程注入本次临时令牌，绝不传入上游真实 API Key；运行结束先停止接纳、结算在途请求并写入 `usage.json` 收据，重启绝不重置已消耗配额。

---

## 4. 核心文件格式与 JSON 契约（与实现逐字段对齐）

所有 JSON 解码均拒绝重复键、非有限浮点数（`NaN`/`Inf`）、未知顶层字段与尾随内容。

### 4.1 `adapter.toml` 与进程通信协议

```toml
schema = 1
id = "repo-repair"
revision = "v1"
source = "official"                              # official | adapted | custom
capabilities = ["workspace", "offline", "replayable"]

[submission]
kind = "patch"                                   # file | tree | patch
paths = ["bin", "src", "tests"]                  # patch 可省略表示全工作区；file/tree 必填相对路径
max_bytes = 16777216
max_files = 2000
symlink_policy = "refuse"                        # refuse | local

[score]
direction = "higher"                             # higher | lower
min = 0.0
max = 1.0
failure = 0.0
pass_at = 1.0                                    # first_attempt_success 必填
tolerance = 0.000001                             # 可选预注册对拍分数容差

[commands]
prepare = ["./prepare"]                          # 可选；无此项则直接校验静态 catalog.json
score = ["./score"]                              # 必填
oracle = ["./official"]                          # 可选；用于 bench check --conformance all

[conformance]
temp_prefixes = ["/tmp/hbreporepair_"]           # 仅允许预声明的窄前缀归一化
container_prefixes = ["hb-harbor-"]
timestamps = true
required_env = ["APP_ENV"]
```

- **`commands.prepare` 请求 / 响应**（`op = "prepare"`）：
  - stdin：`{"schema":1,"op":"prepare","source":"/abs/raw","dest":"/abs/stage/data"}`
  - stdout：`{"schema":1,"catalog":"catalog.json"}`
- **`commands.score` 与 `commands.oracle` 请求 / 响应**（**注意 `op` 字段区分调用路径**：调用 `commands.score` 时传入 `"op": "score"`，调用 `commands.oracle` 做等价性对拍时传入 `"op": "oracle"`；若脚本复用同一实现，须同时接受 `"score"` 与 `"oracle"`）：
  - `score` stdin：`{"schema":1,"op":"score","task_id":"csv-ledger-cli","base":"/tmp/.../base","submission":"/tmp/.../submission","private":"/abs/pack/data/private/csv-ledger-cli","output":"/tmp/.../score/output","empty":false}`
  - `oracle` stdin：`{"schema":1,"op":"oracle","task_id":"csv-ledger-cli","base":"/tmp/.../base","submission":"/tmp/.../submission","private":"/abs/pack/data/private/csv-ledger-cli","output":"/tmp/.../score/output","empty":false}`
  - stdout（两者格式一致）：`{"schema":1,"status":"scored","score":0.75,"metrics":{"passed":3,"total":4},"evidence":["verdict.json"],"execution":{"cwd":"/work","services":[{"name":"pytest","argv":["python3","-m","unittest"],"exit_code":0}]}}`
  - 注：Adapter **不得**自行声明 `infra_ok`（返回未知键即判协议错误）。进程非零退出、超时、输出超限或证据路径越界均由宿主标记 `infra_ok = false, grade_status = "infra_error"`，绝不静默记为 `0` 分。

### 4.2 `catalog.json`（数据集任务目录）

```json
{
  "schema": 1,
  "dataset_id": "repo-repair-suite",
  "revision": "v1",
  "require_disjoint_groups": true,
  "environments": {
    "local-python-cli": { "kind": "local", "runtime": "python3", "network": "none" }
  },
  "tasks": [
    {
      "id": "csv-ledger-cli",
      "split": "practice",
      "group": "ledger-cli-family",
      "source_id": "rr-ledger-01",
      "public": {
        "instruction": "tasks/csv-ledger-cli/instruction.md",
        "workspace": "tasks/csv-ledger-cli/workspace"
      },
      "private": "private/csv-ledger-cli",
      "environment": "local-python-cli",
      "checks": {
        "reference": "checks/csv-ledger-cli/reference",
        "wrong": "checks/csv-ledger-cli/wrong",
        "expected": { "reference": 1.0, "wrong": 0.5, "nop": 0.25 }
      }
    }
  ]
}
```

### 4.3 `pack.lock.json`（封存包锁文件与公私投影）

`bench prepare` 生成只读封存目录（`adapter/`、`data/`、`pack.lock.json`）：

```json
{
  "schema": 1,
  "pack_id": "96810a85d4b6637c1d9a8db758846989b438a4d62272430d5aa7b4a898b0d752",
  "public_pack_id": "f729b6eb8d068f3d93bab868815916001c403a24258f736de107c24bd5d252af",
  "scope": "local",
  "blind": false,
  "previously_used": false,
  "dataset_id": "repo-repair-suite",
  "revision": "v1",
  "adapter_digest": "2b86882d...",
  "catalog_digest": "41ac9012...",
  "data_digest": "88f104ca...",
  "require_disjoint_groups": true,
  "tasks": [
    {
      "id": "csv-ledger-cli",
      "split": "practice",
      "group": "ledger-cli-family",
      "source_id": "rr-ledger-01",
      "environment": "local-python-cli",
      "instruction": "c01a...",
      "workspace": "7a9b...",
      "private": "e41d...",
      "checks": { "expected": "19af...", "reference": "55bc...", "wrong": "82de..." }
    }
  ],
  "split": { "practice": ["csv-ledger-cli"], "reserved": ["reserved-log-rollup"] },
  "groups": { "ledger-cli-family": ["csv-ledger-cli"], "reserved-rollup-family": ["reserved-log-rollup"] },
  "environments": { "local-python-cli": "3b77..." },
  "group_overlap": [],
  "reserved": { "count": 1, "commitment": "d4e5f6..." },
  "provenance": []
}
```

- `scope` 取值：`local`（数据所有者完整包）、`public`（导出给开发侧的公开包，仅含 `practice` 任务与 `reserved` 数量及不可逆 HMAC 承诺，`public_pack_id` 与原包严格相等）、`replay`（历史题公开复测衍生包，强制 `blind = false, previously_used = true` 并保留 `provenance` 链）。

### 4.4 `score/evidence.json`（宿主核验的统一 `Grade` 记录）

```json
{
  "schema": 1,
  "task_id": "csv-ledger-cli",
  "pack_id": "96810a85d4b6637c1d9a8db758846989b438a4d62272430d5aa7b4a898b0d752",
  "execution_status": "completed",
  "validity": "valid",
  "grade_status": "graded",
  "raw_score": 1.0,
  "reason": "",
  "infra_ok": true,
  "metrics": { "passed": 4, "total": 4 },
  "evidence": ["verdict.json"],
  "judge_hash": "78fd0e3b5ccce2877ad0b1679b1695b9c4f55d3e8675e4c0f42f195e439e540b",
  "submission_hash": "3fba7081f395f6cbafc8b629ed83ee8e63eb240e01d919acd8e78f5760bde01c",
  "execution": {
    "cwd": "/work",
    "services": [{ "name": "unittest", "argv": ["python3", "-m", "unittest"], "exit_code": 0 }]
  },
  "started": "2026-12-28T12:00:05Z",
  "ended": "2026-12-28T12:00:06Z"
}
```

### 4.5 `conformance.json` 与 `observations.jsonl`

`bench check --conformance all` 产出的 `conformance.json`：

```json
{
  "schema": 1,
  "status": "verified",
  "infra_ok": true,
  "source": "official",
  "pack_id": "96810a85...",
  "public_pack_id": "f729b6eb...",
  "scope": "local",
  "adapter_digest": "2b86882d...",
  "oracle_digest": "91ce4410...",
  "environment": {},
  "rules": { "temp_prefixes": ["/tmp/hbreporepair_"] },
  "tolerance": 0,
  "proof_key": "7cdc098f4f906a5512ad1977c1ab7ba116627cc6c01808f808024ef9be4d2b22",
  "coverage": { "total": 2, "covered": 2, "environments": 1, "covered_environments": 1 },
  "uncovered": [],
  "samples": [
    { "task": "csv-ledger-cli", "kind": "reference", "status": "match", "submission_hash": "55bc...", "score": 1.0, "oracle_score": 1.0 }
  ]
}
```

`compare results --format jsonl` 导出的逐位置 `observations.jsonl`（单行示例）：

```json
{"block_id":"effect-solver-a/r1/rates-01","comparison":"effect-solver-a","task":"rates-01","repeat":1,"arm":"candidate","task_group":"rates-family","run_uid":"compare-r0002","attempt":1,"started_at":"2026-12-28T12:00:00Z","ended_at":"2026-12-28T12:00:10Z","start_order":2,"execution_status":"completed","validity":"valid","grade_status":"scored","raw_score":1.0,"infra_ok":true,"reason":"","requests":5,"tokens_in":1100,"tokens_out":400,"seconds":10.5,"start_skew_ms":85}
```

---

## 5. 配对排程、故障恢复、零模型重判与离线整簇分析

### 5.1 确定性块排程与 `status` 故障/暂停语义

1. **整块原子容量与四态启动确认**：每个 `(comparison_id, repeat, task_alias)` 构成一个 `Block`，多臂按确定性轮转平衡先发位。调度器在单把互斥锁下原子扣减整块宽度容量（`available >= width && !poolBusy && !paused`），各臂完成 `Prepare` 后在唤起 `_bridge` 前先落盘 `launch_intent`，再由 `_bridge` 在真实角色子进程（`child_pid != bridge_pid`）创建结果确定瞬间写入单调时钟启动事实（`StartFact`，宿主按单调时钟偏移换算，绝不轻信容器墙钟），严格区分四种启动状态：`launch_intent`（已发车待确认）、`agent_started`（真实 Agent 子进程已启动并记录单调时间戳）、`agent_start_failed`（子进程启动失败，确证未执行）、`start_unconfirmed`（`launch_intent` 后崩溃且缺失终态标记，启动状态不明）；严禁按分数早停。
2. **C1 崩溃恢复边界**：
   - `launch_intent` 前中断，或块内各位置均确证未启动（含 `agent_start_failed` 且 0 模型用量） → 整块安全回队，沿用原位置与预算。
   - `launch_intent` 后处于 `start_unconfirmed`，或单侧已 `agent_started` 另一侧未启动/崩溃 → 标为 `INCOMPLETE`，持有轮次屏障，**严禁自动补跑替换**。
   - `submission_saved` 与收据已落盘但缺判分 → 恢复时**零模型权限**仅对原封存提交补跑同版本 Verifier。
   - 判分与 `record.json` 已落盘仅缺完成批次 → 校验哈希后幂等补写账本，不重复计费或重判。
3. **五类标准状态 / 错误码**：
   - `PLAN_CHANGED`：输入、配置、排程或对象树哈希与冻结计划不一致，必须重新 `plan`。
   - `INSUFFICIENT_CAPACITY`：`parallel_runs` 小于最大比较块宽度，拒绝静默串行。
   - `INFRA_PAUSED`：真实启动差超过软阈值 `max_start_skew_ms`，全局暂停新块派发；须通过 `compare run --ack-skew BLOCK_ID [--operator NAME]` 显式确认后继续（原违例永久保留在账本中）。
   - `PROTOCOL_FAILED`：单次启动差超过硬阈值 `stop_skew_ms` 或单池违例超出 `max_skew_breaches_per_pool`；不可解除，永久禁止确认性结论。
   - `INCOMPLETE`：存在未完成或 `infra_ok = false` 位置；仅输出带计划分母的诊断统计，绝不把未发车当 `0` 分或静默剔除失败样本。

### 5.2 零模型重判（`bench rescore`）与因果边界

当评分规则修订并重新封存为 `packs/v2` 后，可对历史状态目录、授权私有归档或受控导入清单执行只读重判：

```sh
# 1. 预览重判摘要、判分器哈希差异、缺失提交列表与零模型费用范围
hb-host bench rescore --source-state comparisons/ab --pack packs/v2 --out audits/v2

# 2. 批准执行（按 (source_run_uid, submission_hash, judge_hash) 三元组幂等结算，0 模型调用）
HB_TRUSTED_NATIVE=1 hb-host bench rescore \
  --source-state comparisons/ab --pack packs/v2 --out audits/v2 --accept-plan "$AUDIT_ID"

# 也可通过授权私有归档导出的受控外部清单重判：
HB_TRUSTED_NATIVE=1 hb-host bench rescore \
  --external-manifest private-archive/rescore/manifest.json --pack packs/v2 --out audits/from-archive --accept-plan "$EXT_AUDIT_ID"
```

> [!WARNING]
> **强制因果声明**：`Rescoring revises frozen-version grades only and cannot reconstruct what a developer agent would have decided had it received different feedback during development.`（重判只能修正已冻结提交在新判分器下的成绩，无法复原开发 Agent 若在开发期收到不同练习反馈会做出的决策；受影响的开发期练习反馈会在 `affected_practice_feedback` 中单独列出。）

### 5.3 离线任务族整簇重采样分析器（`examples/benchmark/offline_analyze.py`）

同题重复（`repeat`）不是独立题目。HB 核心不内置特定论文的置信水平或簇数，而是通过 `compare results --format jsonl` 导出规范观测行，交由可审计的离线分析器按 `task_group` 整簇 Bootstrap 重采样并默认执行 Bonferroni 多重比较校正：

```sh
# 自检确定性单元测试与已知输入输出（examples/benchmark/testdata/）
python3 -B examples/benchmark/offline_analyze.py --self-test

# 对导出的 observations.jsonl 按任务族整簇重采样
python3 -B examples/benchmark/offline_analyze.py observations.jsonl \
  --seed 20261228 \
  --resamples 10000 \
  --alpha 0.05 \
  --multiple-comparison bonferroni \
  --metric first_attempt_score \
  --direction higher \
  --failure 0.0 \
  --out analysis.json
```

输出 `analysis.json` 自动记录 `analyzer_sha256`、`input_sha256`、`seed`、`effective_alpha`、簇列表与置信区间；一旦存在未完成位置、`infra_ok = false` 或 `--protocol-failed`，自动将 `confirmatory_allowed` 置为 `false` 并返回 `"claim": "refused_non_confirmatory"`。

### 5.4 归档公私边界与内置样例说明

- **公开归档（`hb-host archive DIR` / `experiment.Archive`）**：白名单导出公开练习运行（含 `execution.json`、`submission/manifest.json`、脱敏 `score/evidence.json` 与 `usage.json` 收据链接），**严格排除**私有判分脚本输入、隐藏测试输出、预留题路径与原始题号以及一切模型/考试密钥。公开归档不承诺可独自重判私有对象。
- **授权私有归档（`experiment.ArchiveWithOptions(..., ArchiveOptions{AuthorizedPrivate: true})`）**：完整保留不可变 `submission/content/`（含可执行位）与账本链，可在原状态移除后直接通过 `bench rescore` 离线重判。
- **参考样例**：
  - `examples/benchmark/file-answer/`：无 Docker 本地 JSON 连续分基准与独立精确算术 `official` oracle。
  - `examples/benchmark/repo-repair/`：`kind = "patch"` 多轮代码仓修复、CLI `+x` 权限位回放与隐藏测试集。
  - `adapters/harbor/`：单容器离线 Linux Harbor 外部进程适配包（`adapter.toml` 如实声明 `source = "adapted"`，强制要求 `conformance = verified`）。`./official` 通过 `HARBOR_PYTHON` 直接调用锁定的真实上游 `harbor==0.24.0` 评测未经修改的 `raw_task/` 与 `image_pin.json`（缺失或版本不符时以 `HARBOR_OFFICIAL_UNAVAILABLE` 失败关闭）；真实上游 Apache-2.0 任务集位于 `adapters/harbor/testdata/upstream/`（`testdata/hello-container` 仅作合成单测夹具，不用于验收证明）。
