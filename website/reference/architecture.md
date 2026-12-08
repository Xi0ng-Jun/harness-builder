# 安全沙盒与六条核心规则

为什么说 `harness-builder` 给出的盲测对比成绩**可信、可复现且不会“考试作弊”**？因为整套工程围绕**六条核心规则**构建，并由划分锁、断网容器沙盒、本地计量网关和 SHA-256 哈希链账本在代码层强制执行。

## 六条核心规则

| 规则 | 机制说明 | 工程落点 |
|---|---|---|
| **规则 1：题目隔离** | 练习题与考题一经确立即锁定；考题与标准答案不进入开发沙盒和材料；开发容器与做题容器均 `--network none`。 | `state/split.lock.json` 与 `docker inspect` 隔离校验。 |
| **规则 2：打分不可改** | 官方判卷仅由沙盒外调度器调用 Harbor 执行；私有目录 `HB_PRIVATE_SCORE` 不挂载进沙盒，仅把 `score.json` 与声明的公开文件写入公开目录；外部不做主观解读。 | `hb_private_score` 隔离及 `replay` 一致性检查。 |
| **规则 3：全部留痕** | Append-only 账本记录每次运行、判分、预算、材料与限额变更；失败、中断和无效运行照常记账；非无效的零分/出错运行按 `failure_score` 计入，绝不挑选性剔除。 | `state/ledger/ledger.jsonl` 与 `head.json`。 |
| **规则 4：预算和模型由外部强制** | 所有模型调用必须经过本地 `Gateway`，每次运行/会话签发独立凭据绑定单一模型与预算池，超限即在网关侧拒绝。 | `Gateway` 凭据绑定、`model` 强校与限流计数。 |
| **规则 5：材料开发前给定且不可变** | 材料以只读编号子目录和内容树哈希入账，首次开发会话开始后永久锁定；提供材料的人或模型绝不接触考题或考分。 | `state/materials/NNNN-*` 与 `dev_session_started` 锁。 |
| **规则 6：交付冻结与考试定量** | `deliver` 冻结版本树哈希与 `MANIFEST.md` 哈希并做干净试跑；`exam` 同条件盲测，受 `exam.uses` 次数限制，开考后同状态目录禁止继续开发。 | `delivery_checked` 与 `exam_started` 单向门禁。 |

## 划分锁与双重沙盒隔离

### 1. 划分锁定（`split.lock.json`）

首次打开 `state/` 时，系统会对 `{groups, practice, exam}` 计算 SHA-256 写入 `state/split.lock.json` 并把 `split_locked` 事件写进账本。此后任何试图调换练习/考题或篡改分组标签的操作，都会被 `hb-host setup` 或运行指令直接拦截。

### 2. 开发沙盒与做题容器的双重隔离

- **开发教练沙盒（`ContainerSandbox`）**：以 `docker run --rm --init --network none --user uid:gid` 启动；**只读**挂载 `/hb/bin`、`/hb/BRIEF.md`、`/materials`、`/tasks`（仅包含去除 `tests/` 和 `solution/` 后的练习题面）、`/records`（`state/dev`）、`/versions`、`/hb-ops/responses` 和 `/opt/hb/product`；仅 `/workspace` 与 `/hb-ops/requests` 可写，并屏蔽所有上游密钥环境变量。模型请求通过挂载的 `/hb-sock/model.sock` Unix 域套接字由宿主机转发给网关。
- **做题容器隔离核验**：每次做题容器启动前，调度器通过 `docker inspect` 核对四项不变量：`network_none`（无外网）、`not_privileged`（非特权）、`required_mounts_readonly`（外挂与产品只读）和 `only_expected_mounts`（无多余宿主机挂载）。任何一项未通过即标记 `isolation_passed = false`，直接判为 `invalid`。

## 账本哈希链与 `hb-host verify`

`state/ledger/ledger.jsonl` 采用防篡改哈希链结构存储每一次状态跃迁：每行 JSON 包含递增序号 `seq`、UTC 时间 `time`、事件类型 `kind`、载荷 `data`、前一条记录哈希 `prev` 以及本条摘要 `hash = sha256(canonical(entry_without_hash))`；最新状态原子更新至 `head.json`（配合 `fcntl.flock`、`fsync` 与 `os.replace`）。

随时可以运行 `hb-host verify` 对当前项目状态进行一次性完整审计：

<TerminalBlock
  title="hb-host verify"
  badge="完整性核验"
  command="hb-host verify"
  output="ok: ledger, materials, and harness versions verified"
/>

`hb-host verify` 会依次核验三件事（任何一项不匹配均以退出码 `1` 报错退出）：
1. `ledger.jsonl` 从第 1 条到 `head.json` 的整条哈希链严格连续；
2. `state/materials/` 中所有编号目录的内容树哈希与账本一致，且不存在未入账的幽灵目录；
3. `state/harness/versions/` 中每一个版本目录的树哈希与账本记录完全一致。

## 本地计量网关与模型绑定

所有做题与开发会话的模型通信都由宿主机上的本地 `Gateway` 统一代理与记账，容器内拿不到真实的上游 API Key：

- **单次凭据绑定**：每次做题运行或开发会话启动时，网关会签发一个临时的随机 `HB_MODEL_KEY`，严格绑定**单一目标模型 `model`**、**单一配额池 `pool`**（`check` / `baseline` / `dev` / `delivery` / `exam` 彼此独立结算）和**单一上游角色**（`solver` 或 `developer`）。
- **模型强校验与配额拦截**：非 GET 请求必须是合法 JSON，且请求体内的 `model` 字段必须严格等于该凭据绑定的模型名，否则网关直接返回 HTTP `403`（记入 `refused.model`）；一旦超出 `run_budget` 或 `dev_budget` 限额，网关同样拒绝转发（记入 `refused.budget`）。
- **流式/非流式全格式计量**：支持 Anthropic Messages、OpenAI Chat、OpenAI Responses 三种协议格式，在响应完成前提取全部 token 统计写入 `state/model-requests.jsonl`（进程重启可从日志恢复池累计消耗）。
- **固定参数审计**：网关还会摘录请求体中除对话内容外的顶层参数（`request_params`）及 `anthropic-beta` 头写入 `usage.json`。判别逻辑会复核每次转发请求是否真带有配置指定的 `model` 与 `[solver] settings` 对应 `request_path` 字段，彻底杜绝外挂绕过固定参数。
