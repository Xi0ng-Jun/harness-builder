# 独立判卷域设计

本文是 native 盲考与 `study exam` 的实现依据，服从 `core.md` 与 `docs/native-migration.md`。

## 目标与威胁模型

- 未发布的留出题、答案、私有判卷数据、留出题上的做题过程、模型请求与输出只存在于判卷域。开发侧只得到分数、结果、用量与签名记录。
- 判卷域是**另一个权限主体**：同机另一个 Unix 账户（套接字 + `SO_PEERCRED`），或另一台主机（`ssh` 强制命令，走标准输入输出）。不需要 root，不依赖容器、用户命名空间或 Landlock。
- 同一用户运行的判卷服务只用于测试，记录为 `same-user-test`，报告注明“未隔离，不是盲考”。默认拒绝。
- 开发 Agent 与操作者同一 uid，可能读到授权令牌并触发考试，但读不到题目；每次使用都由服务端计数并签名。可选 `require_owner_approval` 让服务端在所有者批准前挂起 `start`。

## 角色与数据流

1. 所有者在判卷账户中持有完整项目（含留出题），`hb-host exam-server init --store DIR` 生成存储（0700）与 ed25519 签名密钥。
2. `exam-server pack add --store DIR --project PROJECT` 解析完整计划，要求留出题已验题（正确、错误、空交、重放），拒绝已曝光题，冻结完整场景（含留出题与判卷数据）为包，得到 `pack` 摘要。包内容只读。
3. `exam-server export-public --store DIR --pack ID --out DIR` 写出开发侧项目：只含公开练习题、初始做题版本、评分规则和资料，不含留出题文件或答案；`project.toml` 增加 `[exam]` 段，并附服务端签名的 `exam-descriptor.json`。
4. `exam-server grant add --store DIR --pack ID [--uid N] [--uses 1] [--require-approval]` 输出授权 ID 和令牌（令牌只显示一次，服务端存哈希）。
5. 开发侧照常 `optimize`。计划把描述符摘要、服务端公钥指纹和授权 ID 绑定进计划 ID。开发期间不联系判卷域。
6. 交付通过后，`optimize --exam`（或 `exam`）预览考试授权，确认后客户端连接判卷域：握手、上传冻结的对象（基线 `v0`、交付版本、比较对象，按内容哈希）、`start`、`sit` 逐条接收签名结果并镜像到本地账本、结束。
7. `study exam` 用同一协议对研究的共同考试对象（`baseline` 加各轮交付）判卷。

## `[exam]` 配置（开发侧）

```toml
[exam]
backend = "unix:/home/hbexam/run/hb-exam.sock"   # 或 "ssh:hbexam@host"，测试用 "unix:..." + HB_EXAM_SAME_USER_TEST=1
server_key = "<sha256 指纹，64 位十六进制>"
descriptor = "exam-descriptor.json"
grant = "<授权 ID>"
token_file = "~/.config/hb/exam-token"            # 只在考试时读取，不进入开发 Agent 环境
```

`[tasks] exam` 在开发侧必须为空或省略；描述符给出留出题别名（如 `E01`）和数量。设置 `[exam]` 时，本地出现留出题文件视为配置错误。

## 描述符

`exam-descriptor.json` = `{"record": {...}, "sig": "<base64>"}`，`record` 字段：

- `kind: "exam_descriptor"`、`protocol: 1`、`server_key`（公钥 base64）、`fingerprint`。
- `pack`（包摘要）、`tasks`（别名列表）、`groups`（可选）。
- `binding`：开发侧计划可独立重算的摘要，覆盖评分规则与参数、缺交分、聚合、无效重试、初始做题版本哈希、做题程序身份、做题模型与设置、单次运行限制。
- `settings`：`repeats`、`uses`、`invalid_reruns`、`compare`、`without_model`、`aggregate`、`failure_score`。
- `limits`：`run_seconds`、`run_budget`、`parallel_runs`、`score_seconds`。

客户端用固定指纹验证签名，并在计划解析时要求自身 `binding` 等于描述符中的值。

## 协议

传输为任意双向字节流。帧格式：4 字节大端长度 + 规范 JSON（`identity.Canonical`），单帧上限 8 MiB。消息：

```json
{"protocol":1,"id":7,"type":"start","body":{...}}
{"protocol":1,"id":7,"type":"ok","body":{...}}
{"protocol":1,"id":7,"type":"error","body":{"code":"USES_EXHAUSTED","message":"..."}}
{"protocol":1,"id":7,"type":"event","body":{"record":{...},"sig":"..."}}
```

解码拒绝未知字段与未知类型。服务端签名记录 `record` 均含 `kind`、`server_seq`、`fingerprint`，签名覆盖 `identity.Canonical(record)`。

| 请求 | 响应 |
| --- | --- |
| `hello{client_nonce}` | `ok{server_key, fingerprint, engine, domain:{kind, uid, machine}, server_nonce, sig}`，签名覆盖去掉 `sig` 的响应与 `client_nonce` |
| `auth{grant, mac}` | `ok{grant, pack, uses_left, require_approval}`；`mac = HMAC-SHA256(token, client_nonce ‖ server_nonce)` |
| `describe{}` | `ok{descriptor}` |
| `put_begin{hash, size}` / `put_chunk{hash, offset, data}` / `put_end{hash}` | `ok{present}`；对象为 tar 流，服务端解包后用 `identity.Tree` 复算，不符则丢弃。已存在则 `present:true`，幂等 |
| `start{request, plan, start}` | `ok{exam_ref, record, sig}`；同一 `request` 重发返回同一场考试；考试未结束时不同内容拒绝 |
| `sit{exam_ref, since}` | 一串 `event`（`slot_result`），最后 `ok{record: exam_finished, sig}` 或 `error` |
| `close{exam_ref}` | `ok{record: exam_closed, sig}` |
| `status{exam_ref}` | `ok{progress}`，只读 |

`domain.kind`：服务端根据 `SO_PEERCRED` 判断。套接字对端 uid 等于服务端 uid 时为 `same-user-test`；标准输入输出传输由客户端比较服务端返回的 `uid` 与 `machine`（`/etc/machine-id`）和本地值，相同即视为同一用户。

## 判卷执行（服务端）

- 包状态目录与开发侧实验状态同构（`frozen/`、`harness/versions/`、账本、网关日志），考试在 `exam/xNNNN/runs/rNNNN` 下运行，使用与开发侧相同的 `experiment` 运行代码；只有判卷域构造的运行时允许 `exam` 侧题目。开发侧运行时仍拒绝。
- 每个槽位 `(repeat, task, object)` 按 `exam.Pending` 补跑；最后一次无效且尝试次数不超过 `invalid_reruns` 时重试；`without_model` 对象使用 `{"requests":0}` 上限和 `HB_NO_MODEL=1`；出错时停止派发新任务，已在运行的结算后记录。
- 用量记入服务端网关的 `exam` 池；重启时若网关日志少于已结算用量则拒绝继续，考试预算不刷新。
- 服务端账本记录 `exam_started`、`run_started`、`run_finished`、`exam_run`、`exam_finished`、`exam_closed`、`exam_refused`，字段与原 Python 一致。

## 镜像与恢复（客户端）

- 本地 `exam_started` = 原字段 + `backend:{fingerprint, exam_ref, domain, record, sig}`。
- 每个 `slot_result` 以一批写入：`run_finished`（`pool: "exam"`、`area: "exam/x0001"`、`remote: {server_seq, sig}`，不含输出路径）与 `exam_run`。`exam_report.go` 的校验无需改变。
- 续考时客户端发送 `since` = 已镜像的最大 `server_seq`，重复记录跳过；结束记录中的结果必须等于客户端用 `exam.Results` 重算的结果。
- 每次 `sit` 前重算本地对象哈希；改变时记录 `exam_refused`（“harness folders changed since exam … began”）并停止。
- 考试开始后拒绝开发与交付；`uses` 用尽拒绝；无交付验收拒绝。

## 不传输的内容

协议中没有返回题目、输出、日志或自由文本无效原因的消息。无效原因返回代码或摘要；所有者可在考试结束后另行公开。

## 测试与声明

- 同用户 CI 验证协议、数据最小化、幂等、断线恢复、预算与签名；它**不能**证明操作系统隔离，因为同一 uid 能读取存储。
- 设置 `HB_EXAM_TEST_USER` 且存在可用第二账户时，测试以该账户运行服务端并断言开发侧打开存储得到 `EACCES`；否则跳过并注明“未检验操作系统隔离”。
- 留出题与答案中放置金丝雀字符串，断言其从不出现在开发侧项目、状态、账本、报告、视图、网关日志及传输字节中。
