# 模块 3：无人值守优化与投喂专家经验

把题目与产品接好之后，真正耗时的多轮迭代全部交给 `hb-host go`。你只需要提前规划好预算、把领域经验放进 `materials/`，就能放心把任务丢到后台跑完。

## `hb-host go` 全自动编排与断点续跑

<WorkflowHeroDiagram initialStage="loop" />

`hb-host go` 按固定顺序驱动整个闭环：`check`（访问与隔离自检）→ `baseline`（初始外挂 `v0` 基线跑分）→ `develop ↔ deliver`（开发迭代与交付试跑循环）→（加 `--exam` 时）`exam`（隔离考题盲测）→ `report`。

### 1. 基于账本的断点续跑

如果中途机器重启、手动 `hb-host stop` 或网络中断，**直接再次执行同一条 `hb-host go ...` 命令即可续跑**：

- `go` 依据总账本 `state/ledger/ledger.jsonl` 判断已完成阶段（如已有 `check_finished (ok=true)` 则跳过 `check`，已有 `dev_session_started` 则跳过 `baseline`，已有 `delivery_accepted` 则跳过开发直奔考试）。
- 即使是在 `baseline` 或 `exam` 多题多轮跑了一半时中断，已完成的运行槽位也不会重复耗费 Token 重跑。

### 2. 未交付自动续开会话与打回循环

开发教练在沙盒里有时一轮会话用完上下文或工具预算还没来得及调用 `hb deliver`，或者交付后的干净试跑没通过（`dstate == "failed"`）。只要 `dev_seconds` 和 `dev_budget` 仍有余量，且上一轮会话不是超时退出（`timed_out = false`）并至少发起过 1 次模型请求，`go` 会**自动拉起下一轮开发会话**（开发教练通过保留在 `$HB_WORKSPACE` 里的自留笔记与 `/records` 恢复进度）。

若开发教练已标记交付（`dstate == "pending"`），`go` 会自动执行干净交付试跑：
- 若出现 `invalid` 运行，最多按 `exam.invalid_reruns` 重跑确认；
- 若试跑不达标（`failed`），自动把失败记录写进 `dev/trial/` 并重新开启开发会话继续修改。

### 3. `--until` 与 `--exam` 单次考试防过拟合保护

- 默认不加参数时，`hb-host go` 在验收交付（`deliver`）通过后停止，让你先用 `hb-host report` / `view` 检查练习表现再决定是否开考。
- 加上 `--exam` 则在交付冻结后自动运行最终盲测并出表（`--exam` 与 `--until {baseline,develop,deliver}` 互斥）。
- **防刷分硬保护**：账本一旦记入 `exam_started`，同一 `state/` 目录就**永久禁止继续开发或交付**；且 `[exam] uses` 默认为 `1`，防止反复拿考题结果倒推修改外挂。

### 4. `--detach` 后台运行与动态干预

<TerminalBlock
  title="后台运行与常用控制台指令"
  badge="无人值守"
  command="hb-host go --exam --detach"
  output="go:     started in background (pid 12345, target=exam)\nlog:    /path/to/proj/state/go.log"
/>

后台运行期间，你可以随时在另一个终端做三件事：
- **看进度与日志**：运行 `hb-host status` 或 `tail -f state/go.log`（`hb-host view` 也可随时只读生成当前快照）。
- **临时调预算**：用 `hb-host limits dev_budget='{"requests":8000}'` 或 `hb-host limits parallel_runs=4` 调整下个会话/运行的限额（合法键：`run_seconds`、`score_seconds`、`enter_seconds`、`run_budget`、`dev_budget`、`dev_seconds`、`parallel_runs`）。
- **优雅停机**：运行 `hb-host stop` 发送 `SIGTERM`，等当前正在运行的容器收尾记账后再安全退出。

## 投喂专家经验：`materials/` 与 `hb-host add-material`

开发教练在断网沙盒里除了能读练习题日志外，唯一额外的“老师”就是你投喂的只读材料目录。

### 两种投喂方式

1. **在 `project.toml` 中声明**：`[materials] paths = ["materials", "/path/to/official-docs"]`。运行 `develop` 或 `go` 启动开发会话前，系统会按内容树哈希自动去重导入 `state/materials/NNNN-<name>/` 并设成只读。
2. **命令行手动追加**：在开发启动前执行：

<TerminalBlock
  title="投喂专家经验材料"
  badge="开发前导入"
  command='hb-host add-material ./docs-and-notes --note "团队排障手册与格式规范"'
  output="material 0001-docs-and-notes: hash 9f3c12ab34de\nnote:     团队排障手册与格式规范\nrecords: /path/to/my-proj/state/materials/0001-docs-and-notes"
/>

### 必须遵守的两条隔离规则

- **首次开发开始后永久锁定（规则 5）**：一旦账本出现第一条 `dev_session_started`，材料区立刻永久封板——哪怕会话中断，后续也不再接受任何 `add-material` 或新的 `--materials` 目录，保证提分归因干净可复现。
- **严禁路径重叠与考题泄漏（规则 1）**：材料目录不能与 `[tasks] path`、`task_bank`、`scenario/`、`state/` 或 `task-check/` 重叠；编写材料的人（或提供经验的模型）绝不能接触过保留考题内容、考题答案或考试分数。

::: tip 放什么材料提分最明显？
- 业务输入/输出文件的真实字段说明、常见坑点和单位换算表（不要放题解答案）；
- 自研工具的 CLI 用法、报错码含义或插件接口说明；
- 如果使用 `dsh` 且希望开发教练定制底层插件或源码，记得把 `hb-host product install dsh` 打印提示的 `<dest>/source` 也加入 `[materials] paths`。
:::

## 时间与请求预算规划建议

合理的预算能避免开发教练在环境拉起或空转上浪费配额：

- **先预热镜像，再跑正式优化**：`[solver] hours_per_task` 会换算为 `limits.run_seconds = hours_per_task * 3600`（包含容器启动、首次构建镜像与 `reserve_seconds` 收卷时间）。首次跑新题集前先执行一遍 `hb-host tasks check --run`，把基础镜像提前缓存好，避免把构建时间算进做题预算。
- **区分两层请求配额**：
  - `[limits] run_budget`（如 `{ requests = 1000 }`）：限制**单次做题运行**最多发多少次请求/Token（支持 `requests`、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`、`total_tokens`），防止做题死循环刷爆账单。
  - `[developer] hours` 与 `[developer] requests`：分别对应开发总时长 `dev_seconds` 与开发池请求上限 `dev_budget`——**注意 `dev_budget` 同时统计开发教练自身调用和它在练习题上发起的 `hb run` 请求总和**（不含 `check`、`baseline`、`deliver` 试跑和 `exam`）。
- **善用 `setup` 估算**：每次运行 `hb-host setup` 都会在终端算出实际扣完 `reserve_seconds` 的单题可用秒数以及考试最坏总耗时，对照确认后再启动 `go`。
