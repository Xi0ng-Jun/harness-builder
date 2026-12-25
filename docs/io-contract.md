# 输入/输出契约设计

本文定义 Harness Builder（HB）接受什么输入、产出什么输出，以及这些输出如何归档、验证和交接给下一个消费者。它不改变现有命令语义，只在其上补充契约。

## 0. 设计依据

从已有项目里直接借用的机制：

| 来源 | 借用的做法 |
| --- | --- |
| Harbor | 单次 trial 是完整证据单元：`config.json`、`lock.json`（实际解析后的输入）、`artifacts/manifest.json`、agent/verifier 日志分目录 |
| MLflow | 元数据与实际文件分开：ledger/report 记事实，harness/工具/产物按内容寻址存储；版本不可变，别名可变 |
| AutoContext | 实验档案 `runs/` 与长期知识分开；可复用配置是带内容哈希和父版本的不可变包；候选晋升与拒绝都有独立记录；`active` 只是指针 |
| GEPA | 候选 DAG（parent、分数、逐题最好候选、评估消耗）；专门的 Agent 可读档案（`candidates.json`、`iterations/<id>/meta.json`，被拒绝的尝试也保留目录） |
| Hermes Self-Evolution | 交付同时保存原版、新版、差异、机器可读指标；只有满足条件才应用；未验证候选单独存放，不冒充已验证成果 |
| DSPy | 区分“状态快照”和“完整可运行程序”，并记录依赖版本 |
| Agent Skills | 技能用 `SKILL.md + scripts/ + references/ + assets/` 组织，HB 不另发明格式 |
| 外部记忆服务 | HB 只生产 L0 `MemoryRecord` 及其证据引用，L1/L2 归并归纳由记忆服务负责 |

三条不变量：

1. **一次实验是证据单元，所有资产从证据单向派生。** 资产可以引用实验记录，实验记录不反向依赖资产。
2. **输入冻结，输出可验证。** 输入在运行前解析并写入 lock；输出目录带 manifest 和内容哈希。
3. **生产不等于生效。** HB 只产出候选和证据；晋升（candidate → validated → active）是独立记录的动作。

## 1. 输入

### 1.1 三层输入

| 层 | 来源 | 内容 | 何时确定 |
| --- | --- | --- | --- |
| 项目输入 | 人 | 任务集与切分、评分规则、做题 Agent、开发 Agent、材料、限制 | `plan` 冻结，整个实验不变 |
| 实验输入 | 操作者 / 计划 | 目标（deliver/baseline/try）、预算、模型 | 每次 `plan --accept` 冻结 |
| 继承资产输入 | 上一次实验或外部服务 | researcher rN、经验 eN / 记忆注入包、技能/工具、已归档 baseline | 每次实验开始时解析并冻结 |

现有代码已经实现了前两层的大部分：`project.toml` → `frozen/scenario`、`split.lock.json`、`evaluation_frozen`、`plan_accepted`（见 `internal/experiment/initialize.go`）。第三层目前只有 researcher（`HB_RESEARCHERS`）和 study 里的 experience 材料（`internal/plan/study.go:41`），需要补成正式输入。

### 1.2 运行输入清单：`lock.json`

每次实验开始时解析并写入只读的 `lock.json`，格式参考 Harbor 的 `lock.json`：

```json
{
  "schema_version": 1,
  "kind": "run_lock",
  "experiment": "20261225-120000-example",
  "plan_id": "sha256:...",
  "inputs": {
    "scenario":   {"hash": "sha256:..."},
    "split":      {"hash": "sha256:..."},
    "evaluation": {"id": "sha256:..."},
    "harness":    {"version": "v0", "hash": "sha256:..."},
    "researcher": {"version": "r0", "hash": "sha256:..."},
    "models":     {"solver": "...", "developer": "..."},
    "limits":     {"dev_seconds": 0, "requests": 0, "parallel_runs": 0},
    "assets": {
      "experience": [
        {"version": "e1", "hash": "sha256:...", "source_experiment": "..."}
      ],
      "skills": [
        {"name": "analog-failure-diagnosis", "hash": "sha256:...", "origin": "..."}
      ],
      "memory_pack": {
        "pack_id": "...",
        "hash": "sha256:...",
        "items": [{"record_id": "mem_...", "content_hash": "sha256:..."}]
      }
    }
  }
}
```

要点：

- 继承资产按**内容**冻结，不只记录 ID。`memory_pack` 必须记录实际注入的每条内容及其哈希，这样“有经验”和“无经验”两组实验可以严格对照，事后也能还原当时到底给了开发 Agent 什么。
- `lock.json` 参与哈希校验；运行中若资产被替换，`verify` 应报错。
- 不存在的继承层用空数组或省略，不填默认值。

### 1.3 继承资产的输入形式

| 资产 | 输入方式 | 说明 |
| --- | --- | --- |
| Researcher | `--researcher rN` 或目录 | 现有 rN 快照；目录形式需先经 HB 校验入库 |
| 经验 | `--experience eN` | 现有 `knowledge/versions/eN` 快照 |
| 记忆注入包 | `--memory-pack FILE` | 记忆服务 `POST /v1/memories:inject` 生成的 ContextPack，冻结正文 |
| 技能/工具 | `--skills DIR` | Agent Skills 目录，可多个 |
| Baseline | 现有 `archive-baseline` | 避免重复运行昂贵基线 |

## 2. 输出总览

| 输出 | 回答的问题 | 主要消费者 | 现有状态 |
| --- | --- | --- | --- |
| Experiment Archive | 这次做了什么，为什么相信 | 下一个开发 Agent、研究者 | 仅有 state 内部目录 |
| Delivery | 这次开发出了什么，怎么用、怎么回退 | 用户、做题 Agent | 已有 `export`，内容不全 |
| Researcher Package | 开发 Agent 自己获得了什么能力 | 下一次开发 | 仅有 `researcher/versions/rN` |
| Skill / Tool Package | 哪些工具和流程可以独立复用 | 其他项目、其他 Agent | 无独立导出 |
| Experience Records | 发现了什么值得记住的东西 | 外部记忆服务 | 仅有 `experience eN` 列表/校验 |
| State | 如何恢复和验证 | HB 自身 | 已有，不对外导出 |

## 3. 各输出的目录与格式

### 3.1 Experiment Archive

与实验是否成功交付无关。失败实验同样导出。参考 Harbor 的 trial 目录和 GEPA 的 Agent 可读档案。

```
archive/<experiment_id>/
├── manifest.json
├── config.json              # 脱敏后的项目定义（任务、评分规则、Agent 配置）
├── lock.json                # 1.2 的运行输入清单
├── plan.json                # 已批准的计划：目标、预算、授权范围
├── versions/
│   ├── index.json           # 候选 DAG
│   ├── v0/
│   └── vN/
├── iterations/
│   └── <seq>/
│       ├── meta.json        # parent、accepted、candidate、reason
│       ├── score.json
│       └── notes.md         # 开发 Agent 提交的说明（可选）
├── runs/
│   └── <run_id>/
│       ├── config.json
│       ├── lock.json
│       ├── result.json      # 分数、状态、成本、用量
│       ├── trace.jsonl      # 归一化轨迹（见 3.1.1）
│       ├── raw/             # 产品原始会话记录，默认 external 分级
│       ├── agent/
│       ├── verifier/
│       └── artifacts/manifest.json
├── sessions/
│   └── <sN>/
│       ├── record.json
│       ├── trace.jsonl      # 开发会话轨迹
│       └── raw/
├── evaluations/
│   ├── practice.json
│   ├── reserved.json
│   └── exam.json            # 只含盲考汇总与哈希引用
├── experience/
│   └── records.jsonl        # 本次产出的经验记录副本
├── report.json
├── report.md
└── ledger/
    └── events.jsonl         # 可验证的事件日志副本
```

`versions/index.json`（GEPA 风格，但只保留 HB 用得到的字段）：

```json
{
  "schema_version": 1,
  "reference": "v0",
  "candidates": [
    {"version": "v0", "hash": "sha256:...", "parent": null, "status": "reference"},
    {"version": "v1", "hash": "sha256:...", "parent": "v0", "status": "rejected",
     "reason": "practice improved, reserved regressed",
     "scores": {"practice": {"mean": 0.82, "n": 20}, "reserved": {"mean": 0.61, "n": 20}}},
    {"version": "v2", "hash": "sha256:...", "parent": "v1", "status": "accepted",
     "scores": {"practice": {"mean": 0.90, "n": 20}, "reserved": {"mean": 0.75, "n": 20}}}
  ]
}
```

`iterations/<seq>/meta.json` 保证被拒绝的尝试也有记录：

```json
{
  "iteration_id": "3",
  "accepted": false,
  "parent": "v1",
  "candidate": null,
  "reason": "no measurable improvement on practice",
  "cost": {"seconds": 420, "solver_runs": 24}
}
```

`artifacts/manifest.json` 采用分级，不默认打包大文件：

```json
{
  "schema_version": 1,
  "artifacts": [
    {"path": "waveforms/op_27c.json", "sha256": "sha256:...", "bytes": 1048576,
     "tier": "external", "producer": "run:...", "media_type": "application/json"},
    {"path": "netlist.sp", "sha256": "sha256:...", "bytes": 4096,
     "tier": "inline", "producer": "run:...", "media_type": "text/plain"}
  ]
}
```

- `tier: inline` 随归档导出；`external` 只留清单，按需 `--with-artifacts` 取回；`private`（盲考私有材料）永远不进入归档导出。
- `manifest.json` 列出归档内每个文件的路径、sha256 和字节数，以及被排除的项和原因：

```json
{
  "schema_version": 1,
  "kind": "experiment_archive",
  "experiment": "20261225-120000-example",
  "created": "2026-12-25T12:00:00Z",
  "files": [{"path": "lock.json", "sha256": "sha256:...", "bytes": 1024}],
  "excluded": [{"pattern": "artifacts/external/**", "reason": "large_artifact"},
               {"pattern": "exam/**", "reason": "private_exam"}]
}
```

### 3.1.1 轨迹

借鉴 AutoContext 的做法：每次运行（做题 run、开发 session）都产出一份归一化的 `trace.jsonl`，一行一个事件，按 `step` 递增，只追加。轨迹是证据的一部分，不是知识；从轨迹提炼经验仍然是单独的步骤。

为什么需要归一化轨迹：

- 现在 HB 只保留了产品原生的会话记录（`out/claude-config/`、`out/codex-home/`、`out/dsh-home/`、`sessions/<sN>/home/`）和网关的 `model-requests.jsonl`，格式随产品变化，且混有产品配置，下一个开发 Agent 无法直接读。
- 经验记录、失败分析和 study 都需要按步骤引用证据（“在第 17 步做了什么，为什么导致增益不足”）。
- 跨产品比较（claude-code vs codex vs dsh）需要同一套事件词汇。

事件 schema（最小集合，够用即可，不追求覆盖产品全部事件）：

```json
{"schema_version": 1, "event": "run_start", "step": 0, "time": "...", "task": "amp_07", "version": "v2", "harness_hash": "sha256:...", "model": "..."}
{"event": "message", "step": 1, "role": "user", "content": "..."}
{"event": "tool_call", "step": 2, "id": "t1", "name": "bash", "args": {"command": "..."}}
{"event": "tool_result", "step": 3, "id": "t1", "ok": true, "output": "...", "truncated": true, "ref": "raw/tool/t1.txt"}
{"event": "usage", "step": 4, "tokens_in": 0, "tokens_out": 0}
{"event": "score", "step": 5, "value": 0.5}
{"event": "run_end", "step": 6, "status": "finished", "seconds": 12.3}
```

规则：

- **原始记录是事实源，轨迹是派生投影。** 产品原始会话保存在 `raw/`（`tier: external`），`trace.jsonl` 可以从 `raw/` 重新生成，因此 schema 升级不需要重跑实验。对暂时没有适配器的产品，只保留 `raw/` 并在 `trace.jsonl` 首行写 `{"event":"trace_meta","format":"raw-only","source":"..."}`，不猜格式。
- **长输出截断 + 引用。** `tool_result` 只保留前若干 KB，完整内容放 `raw/`，通过 `ref` 指向；这样轨迹可读、体积可控，和 Harbor 的产物清单一致。
- **脱敏。** 产品 home 里可能有认证配置，归档前清除密钥、token 和环境变量；轨迹中不出现密钥。
- **写入时机。** 第一版在导出归档时从 `raw/` 归一化生成，不改运行流程；之后如需在超时或崩溃后保留部分轨迹，再改成运行中边写边追加。
- **两种轨迹。** 做题 run 的轨迹回答“做题 Agent 怎么做的、错在哪”；开发 session 的轨迹回答“开发 Agent 怎么调查、改了什么、为什么放弃”。后者对改进 researcher 和下一个开发 Agent 更有价值。
- **证据引用可定位到步骤**：`{"experiment": "...", "record": 12, "run": "r3", "step": 17}`。

### 3.2 Delivery Package

在现有 `export` 基础上扩充。现在 `export` 只写 `harness/` 和 `README.md`，内部发布目录才有 `delivery.json` 和 `report.json`（`internal/experiment/results.go:466`）。

```
delivery/
├── harness/
├── README.md                # 怎么用、怎么回退
├── delivery.json            # 身份与回退信息
├── evaluation.json          # 验证条件与结果
├── provenance.json          # 来源与变更
└── changes.patch            # 相对父版本的差异（可选）
```

`delivery.json`：

```json
{
  "schema_version": 1,
  "kind": "harness_delivery",
  "experiment": "...",
  "version": "v3",
  "hash": "sha256:...",
  "entry": "start",
  "usage": "...",
  "rollback": "restore_original_arguments",
  "delivery_check": {"passed": true, "checks": ["folder_matches_hash", "manifest_matches_hash"]}
}
```

`evaluation.json` 必须区分“通过交付检查”和“证明有提升”：

```json
{
  "schema_version": 1,
  "kind": "evaluation",
  "baseline": {"version": "v0", "hash": "sha256:..."},
  "candidate": {"version": "v3", "hash": "sha256:..."},
  "results": {
    "practice": {"n": 20, "mean": 0.90, "delta": 0.15},
    "reserved": {"n": 20, "mean": 0.75, "delta": 0.10},
    "exam": {"n": 30, "mean": 0.71, "delta": 0.08, "blind": true}
  },
  "regressions": [{"task": "amp_07", "baseline": 1.0, "candidate": 0.5}],
  "cost": {"developer_seconds": 3600, "solver_runs": 240, "tokens": 0},
  "verification": {
    "status": "improvement_verified",
    "conditions": ["reserved split", "same model", "same budget"]
  }
}
```

`verification.status` 取值：`delivery_checked`（只过交付检查）、`improvement_verified`（有对照证据）、`inconclusive`（证据不足）。没有 reserved/exam 对照时不得写成 `improvement_verified`。

`provenance.json`：

```json
{
  "schema_version": 1,
  "experiment": "...",
  "record": 42,
  "version": "v3",
  "parents": ["v0", "v1", "v2"],
  "researcher": {"version": "r1", "hash": "sha256:..."},
  "inputs": {"experience": ["e1"], "skills": ["analog-failure-diagnosis"]},
  "diff": {"added": ["check.py"], "changed": ["prompt.txt"], "removed": []},
  "harness_hash": "sha256:..."
}
```

### 3.3 Researcher Package

开发 Agent 自身的工作方式、提示词、脚本。沿用现有 `researcher/versions/rN` 的内容，导出时加 manifest：

```
researcher-export/rN/
├── ...                      # 开发 Agent 的文件（含 skills/ 等）
└── manifest.json
```

```json
{
  "schema_version": 1,
  "kind": "researcher_package",
  "version": "r1",
  "hash": "sha256:...",
  "parent": "r0",
  "source_experiment": "...",
  "record": 17,
  "note": "...",
  "diff": {"added": [], "changed": ["instructions.md"], "removed": []}
}
```

### 3.4 Skill / Tool Package

技能目录本身严格遵循 Agent Skills 格式，HB 的元数据放在旁边的 registry 条目里，不污染技能目录：

```
skills/<name>/
├── SKILL.md
├── scripts/
├── references/
└── assets/
```

registry 条目（`assets/skills/<name>.json` 或 `skill.json`）：

```json
{
  "schema_version": 1,
  "name": "analog-failure-diagnosis",
  "version": 1,
  "hash": "sha256:...",
  "status": "candidate",
  "origin": {"experiment": "...", "record": 12, "run": "..."},
  "dependencies": ["python3", "ngspice"],
  "scope": {"task_type": ["analog.amplifier"]},
  "evidence": [{"experiment": "...", "record": 12, "hash": "sha256:..."}]
}
```

- 工具可以作为技能的 `scripts/` 存在，不单独发明工具格式。
- 开发 Agent 在实验里写出的临时脚本默认不进 registry；只有被提名并通过校验（普通文件、无链接、无密钥、依赖可说明）才成为 `candidate`。
- 晋升到 `validated` / `active` 需要独立评估证据，由 HB 或人记录，不由文件存在与否推断（Hermes 的做法）。

### 3.5 Experience Records

面向外部记忆服务的 L0 导出，字段与《外部记忆系统说明》的 `MemoryRecord` 对齐：

```
experience-export/
├── manifest.json
└── records.jsonl
```

每行：

```json
{
  "record_id": "hb-<experiment>-<seq>",
  "project": "<project name>",
  "experience_type": "pitfall",
  "task_type": ["analog.amplifier"],
  "granularity": "task",
  "title": "...",
  "content": "...",
  "tags": [],
  "trigger": "...",
  "steps": [],
  "error_signature": "...",
  "resolution": "...",
  "evidence": [
    {"experiment": "...", "record": 12, "hash": "sha256:...", "kind": "run"}
  ],
  "confidence": 0.6,
  "verified": false,
  "run_id": "...",
  "source_experiment": "...",
  "created_at": "2026-12-25T12:00:00Z"
}
```

约束：

- HB 只负责产出 L0 记录、证据引用和 `run_id`；L1 TaskCase 与 L2 PrincipleRecord 由记忆服务派生。
- `evidence` 中的引用必须能回到实验记录（experiment + record + hash），没有证据的经验不导出或明确标 `confidence` 低。
- `applies_when` 不是 HB 的必填项；如果开发 Agent 能写出可机械求值的范围，可以作为可选字段传递，但晋升为强约束由记忆服务决定。
- `manifest.json` 记录 experiment、导出对应的 eN 版本、内容哈希和记录数，便于幂等导入。

### 3.6 State（内部）

保持现有布局不动：`ledger/`、`frozen/`、`harness/versions/`、`researcher/versions/`、`knowledge/versions/`、`split.lock.json`、`rounds/`。State 不是对外导出物，归档和交付都从它派生。

## 4. 提交边界：自动收集 vs 开发 Agent 提名

| 内容 | 谁负责 | 时机 |
| --- | --- | --- |
| ledger 事件、运行记录、评分、成本、用量 | HB 自动 | 运行中持续 |
| 冻结输入、split、评估配置 | HB 自动 | 实验开始 |
| harness 版本快照、父版本关系、diff | HB 自动 | 每次保存版本 |
| 候选 DAG、被拒绝尝试及原因 | HB 自动 | 每次评估结束 |
| 报告、baseline、盲考汇总 | HB 自动 | 阶段结束 |
| 产物清单（路径、哈希、分级） | HB 自动 | 运行结束 |
| 做题 / 开发会话的归一化轨迹 `trace.jsonl` | HB 自动（从产品原始记录派生） | 导出归档时 |
| 最终 harness 提名 | 开发 Agent 提交，HB 校验 | 会话结束 |
| researcher 改动 | 开发 Agent 提交，HB 校验 | 会话结束 |
| skill / tool 候选 | 开发 Agent 提名，HB 校验入库 | 会话结束或中途 |
| 经验记录 | 开发 Agent 提名，HB 校验并补证据 | 会话结束或中途 |
| 失败假设、放弃的方向、未验证候选 | 开发 Agent 提交，HB 原样归档 | 会话结束 |

开发 Agent 在会话结束时向工作区写一份 `proposal.json`，HB 读取后校验并写入 ledger，未通过校验的项保留为 `refused` 记录而不是静默丢弃：

```json
{
  "schema_version": 1,
  "nominated_harness": "v3",
  "researcher_change": {"note": "改用先做参数扫描再改拓扑的顺序"},
  "skills": [
    {"path": "tools/analog-debug", "name": "analog-failure-diagnosis",
     "description": "比较两次仿真结果定位指标恶化原因", "dependencies": ["python3"]}
  ],
  "experience": [
    {"experience_type": "pitfall", "title": "...", "content": "...",
     "trigger": "...", "error_signature": "...", "resolution": "...",
     "task_type": ["analog.amplifier"],
     "evidence": [{"experiment": "...", "record": 12, "hash": "sha256:..."}]}
  ],
  "negative_results": [
    {"hypothesis": "只优化典型工作角", "outcome": "rejected", "reason": "其他工作角退化"}
  ]
}
```

不进入任何导出物的内容：盲考私有材料、密钥和环境变量、`__pycache__`/`.git`、符号链接和硬链接。

## 5. 标识、哈希与引用

- 实验标识沿用现有 experiment id，一次实验内稳定。
- 版本命名空间：`vN`（harness）、`rN`（researcher）、`eN`（experience）、`sN`（skill registry 版本）。
- 所有内容哈希用现有 `identity.Tree` 的树哈希；单个文件或记录用 sha256。
- 跨系统引用统一为 `{"experiment": "...", "record": <ledger seq>, "hash": "sha256:..."}`，记忆服务和其他 Agent 都能据此回溯到原始证据。
- 每个导出目录带 `manifest.json`，接收方可独立校验完整性。
- 父版本关系：harness 候选在 `versions/index.json`，researcher 在 manifest 的 `parent`，skill 在 registry 的 `origin`。

## 6. 生命周期

资产状态：`candidate → validated → active → superseded / deprecated`，另有 `rejected`（保留记录，不删除）。

- HB 产出 `candidate` 及证据。
- 校验（文件卫生、哈希、依赖说明）通过后仍是 `candidate`，不会自动生效。
- 晋升写独立记录（`promotion.json`：对象、从哪个版本到哪个版本、依据的证据、时间），`active` 只是指针，与 AutoContext 的 `active.json` 同构。
- 被替代或拒绝的版本及其原因始终可查。

## 7. CLI 契约

所有 `--json` 输出沿用现有信封：`schema_version`、`stage`、`ready`、`issues`、`next_action`，加上命令自己的字段。

| 方向 | 命令 | 说明 |
| --- | --- | --- |
| 输入 | `optimize/go --researcher rN --experience eN --skills DIR --memory-pack FILE` | 解析并冻结进 `lock.json` |
| 输出 | `export DIR [--experiment N]` | Delivery Package（扩充现有命令） |
| 输出 | `archive DIR [--experiment N] [--with-artifacts]` | Experiment Archive |
| 输出 | `researcher export DIR --version rN` | Researcher Package |
| 输出 | `skill list` / `skill export NAME DIR` / `skill import DIR` | Skill registry |
| 输出 | `experience export DIR --format jsonl` | Experience Records（现有 `experience` 保留列表/校验） |
| 输出 | `assets list` | 汇总当前可导出的全部资产 |

原则：导出只读、不修改 state；目标目录必须为空或不存在；失败时不留下半成品。

## 8. 与现有实现的差距和落地顺序

1. **扩充 `export`**：加 `evaluation.json`、`provenance.json`、`changes.patch`，并把 `delivery.json` 放进所有导出路径（现在只在内部发布目录）。
2. **`archive` 导出**：从 state 组装 Experiment Archive，补 `versions/index.json`、`iterations/`、产物分级清单和 manifest；先做只读导出，不动 ledger。轨迹归一化可以先只做已有产品的适配器（claude-code、codex、dsh、portable），其余产品保留 `raw/` 并标 `raw-only`。
3. **继承资产输入**：把 `--researcher`、`--experience`、`--skills`、`--memory-pack` 写进 `lock.json` 并参与校验。
4. **`proposal.json` 摄入**：开发 Agent 会话结束时提交，HB 校验后写 ledger，未通过项记 `refused`。
5. **researcher / skill 导出**：researcher 直接打包 rN；skill 引入 Agent Skills 目录和 registry 条目。
6. **experience JSONL 导出与记忆服务对接**：只做 L0 与证据引用，不实现 L1/L2。

前两步不需要改实验执行逻辑，可以先用现有实验数据验证格式；后两步会触及 `develop` 会话结束流程，建议等 1、2 的输出格式稳定后再做。
