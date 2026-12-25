# CVDP 实验设计方案（Harness Builder）

本文档记录在 **Harness Builder (`hb-host`)** 上接入 **CVDP (Comprehensive Verilog Design Problems)** 数字芯片设计与验证基准的完整实验设计、已核对的上游数据基线、参数配置及其设计理由。

本文档同时作为**人工核对依据**与**后续工程 Agent 落地实现的上下文交接契约（Handoff Spec）**。与项目核心理念相关的上位原则以 [`../core.md`](../core.md)、[`research-v2.md`](research-v2.md) 和 [`io-contract.md`](io-contract.md) 为准。

---

## 0. 背景与已敲定的设计决策

### 为什么引入 CVDP（对比当前 ALW）
当前仓库已接入的模拟电路版图基准 [`alw.toml`](../src/harness_builder/tasksets/alw.toml) 涵盖 SKY130 全角 PVT/Monte-Carlo 仿真与物理版图 DRC/LVS，单题运行上限高达 **3.25 小时（`11700s`）**、单轮开发 **20 小时（`72000s`）**。长反馈周期导致：
1. 开发 Agent 在预算内能完成的“猜想 → 试跑 → 归因 → 迭代”轮次受限；
2. 考试阶段只能设 `repeats = 1`，难以消除代码采样方差，也难以跑齐完整的 2×2 产品交叉矩阵；
3. 很难承受多配对（`--pairs >= 3`）的 `hb-host study` 开发经验跨任务迁移对照实验。

引入 **CVDP 纯开源 Agentic 子集** 后，单次仿真编译为 **秒级（1~20s）**，单题 Agent 闭环降至 **2~10 分钟**，整轮开发压缩至 **4 小时**，可在 1~2 天内跑完完整 2×2 赋能矩阵、3 次重复盲考以及多配对经验迁移实验，同时与模拟版图（ALW）形成“模拟物理设计 + 数字 RTL 设计验证”的完整芯片双域实证。

### 已确认的四项核心边界决策
1. **工具链边界**：仅使用 **纯开源工具链（`no_commercial`）** 子集，不依赖任何商业 EDA（跳过强依赖 Cadence Xcelium License 的 `commercial` 子集）。
2. **切分结构**：采用**纯两组切分（`practice` + `exam`，不设第三组 `reserve`）**，最大化未见考题样本量以收窄统计置信区间。
3. **防泄题分组（Group-Disjoint Split）**：严格按底层硬件 IP 词干 / Git 仓库名写入 `[groups]` 整组切分，确保同一电路模块的变体题绝不跨 `practice` 与 `exam` 两侧出现。
4. **实验覆盖范围**：采用两阶段递进设计——**Stage 1** 在 92 题模块级子集上验证单次开发有效性与跨产品赋能（`DSH` × `Claude Code`）；**Stage 2** 在零重叠的 75 题真实开源仓库重型子集上通过 `hb-host study` 验证开发经验迁移。

---

## 1. 上游基准与工具链精确核对清单

> 以下所有版本、文件行数与类别分布均已针对官方代码仓与 Hugging Face 数据集原始文件逐行解析核对，后续实现脚本须锚定相同版本。

### 1.1 版本锚点与许可
* **论文**：*Comprehensive Verilog Design Problems: A Next-Generation Benchmark Dataset for Evaluating Large Language Models and Agents on RTL Design and Verification*（NVIDIA Research, `arXiv:2506.14074`，Si2 LLM Benchmarking Coalition 采纳基准）。
* **评测框架仓**：`https://github.com/NVlabs/cvdp_benchmark`（核对版本：**Infrastructure `v1.2.2`**，Apache-2.0；已内置 `--convert-to-harbor` 导出适配器与 CLI Agent 包装参考）。
* **数据集仓**：`https://huggingface.co/datasets/nvidia/cvdp-benchmark-dataset`（核对版本：**Dataset `v1.1.0`**；非代码 CC BY 4.0，代码 Apache-2.0；公开评测 JSONL 已清空参考答案 `patch`/`output` 以防数据污染，框架仓 `example_dataset/*_with_solutions.jsonl` 保留带标准答案样例供本地评分器自检）。

### 1.2 数据集全量 7 个 JSONL 文件精确对账表（合计 872 题）

| 数据集文件 (`cvdp_v1.1.0_*.jsonl`) | 题数 | 商业 EDA 依赖 | 难度分布 | 类别 (`cid`) 精确题数 | 本实验采用状态 |
| :--- | :---: | :---: | :--- | :--- | :--- |
| **`agentic_code_generation_no_commercial`** | **92** | **无（纯开源）** | Easy 17 / Med 55 / Hard 20 | `cid003`:34, `cid004`:25, `cid005`:22, `cid016`:11 | ✅ **Stage 1 主实验集** |
| **`agentic_heavy_code_generation_no_commercial`** | **75** | **无（纯开源 + `.bundle`）** | **Hard 75** | `cid016`:56, `cid005`:7, `cid003`:6, `cid004`:6 | ✅ **Stage 2 迁移目标集** |
| `nonagentic_code_generation_no_commercial` | 302 | 无（纯开源） | Easy 162 / Med 140 | `cid002`:94, `cid003`:78, `cid004`:55, `cid007`:40, `cid016`:35 | ⏸ 备选扩充（支持 `--force-agentic`） |
| `agentic_code_generation_commercial` | 68 | 需 Cadence Xcelium | Easy 15 / Med 37 / Hard 16 | `cid012`:16, `cid013`:18, `cid014`:28, `cid003`:3, `cid005`:3 | ❌ 排除（需商业 License） |
| `agentic_heavy_code_generation_commercial` | 25 | 需 Cadence Xcelium | Hard 25 | `cid012`:8, `cid013`:7, `cid014`:7, `cid003/004/016`:各1 | ❌ 排除（需商业 License） |
| `nonagentic_code_generation_commercial` | 187 | 需 Cadence Xcelium | Easy 99 / Med 88 | `cid012`:67, `cid013`:53, `cid014`:67 | ❌ 排除（需商业 License） |
| `nonagentic_code_comprehension` | 123 | 无（纯文本问答） | Easy 80 / Med 43 | `cid006`:34, `cid008`:29, `cid009`:34, `cid010`:26 | ❌ 排除（非可执行 Agent 任务） |

### 1.3 纯开源可执行的任务类别定义
> **关键核对事实**：验证激励（`cid012`）、Checker（`cid013`）与 SVA 断言（`cid014`）100% 位于 `commercial` 子集中；纯开源 Agentic 集（92 + 75 = 167 题）聚焦以下 **4 类核心 RTL 工程任务**（若后续纳入 `nonagentic` 转 Agentic，则额外增加 `cid002` 代码补全与 `cid007` Lint/PPA 综合优化）：

* **`cid003`（Spec-to-RTL 代码生成）**：根据自然语言架构/接口规范从零编写可综合 Verilog/SystemVerilog 模块。
* **`cid004`（RTL 功能修改与演进）**：在已有 RTL 代码库上按新规格修改位宽、时序、流水线或控制逻辑。
* **`cid005`（多模块复用与层次化集成）**：理解多个现有子模块接口并完成顶层互联、状态协调与系统级封装。
* **`cid016`（RTL 故障定位与 Bug 修复）**：针对功能或时序失败的现有设计（在 Heavy 集中为真实开源 SoC/IP 仓库）定位根因并最小化打补丁修复。

### 1.4 开源仿真底座镜像锁版清单
统一基于官方 `docker/Dockerfile.sim` 构建 `nvidia/cvdp-sim:v1.0.0`，锁定以下工具版本以确保编译与仿真行为 100% 可复现：
* **Icarus Verilog**：`v13_0`（标准 Verilog/SV 仿真）
* **Verilator**：`v5.038`（静态 Lint 检查与高性能周期精确 C++ 仿真）
* **Yosys**：`yosys-0.40`（可综合性检查、网表门级映射与面积/逻辑深度评估）
* **验证运行时**：`cocotb 2.0.1` + `pytest 8.3.2` + `Python 3.12`

---

## 2. 任务集两组切分规范（Practice / Exam 2-Way Group-Disjoint Split）

### 2.1 分组提取规则与防泄漏原理
CVDP 题目 ID 命名格式统一为 `cvdp_{agentic|agentic_heavy|copilot}_{design_stem}_{NNNN}`。通过剥离前缀与末尾四位序号提取底层电路/仓库组名（`group`）：
```python
group = re.sub(r"_\d+$", "", re.sub(r"^cvdp_(?:agentic_heavy|agentic|copilot)_", "", task_id))
```

**为什么要做整组隔离（Experimental Hygiene）**：
1. **阻断同源源码泄漏**：在 Stage 1 的 92 题中，底层仅有 **63 个独立硬件 IP**，其中 17 个 IP 派生出 39 道关联题（占总题量 **42.4%**，如 `phase_rotation` 7 题、`AES_encryption_decryption` 5 题、`DES` 4 题）。同组内的修改/修 Bug 题（`cid004/016`）工作区中直接附带了同组从零生成题（`cid003`）的标准 RTL 源码。将 `group` 写入 `tasksets/*.toml` 和 `scenario.json` 后，Harness Builder 底层的 [`scenario.py`](../src/harness_builder/scenario.py) 与 [`split.lock.json`](../src/harness_builder/split_lock.py) 会从机制上硬性拒绝任何跨 `practice`/`exam` 的同组撕裂。
2. **两阶段天然零重叠**：实测核对确认，Stage 1 的 63 个 IP 组与 Stage 2 Heavy 集的 36 个开源仓库组 **交集为空集（0% 重叠）**，为 Stage 2 的 `hb-host study` 跨复杂度经验迁移实验提供了天然无污染的测试床。

### 2.2 零看分（Score-Blind）均衡分层切分方案
在不读取任何模型运行结果的前提下，仅依据组名 SHA-256 确定性排序，同时约束 **题数比例（~26% : 74%）、独立组多样性比例（~26% : 74%）、任务类别（`cid`）比例与难度梯度（`easy/medium/hard`）比例** 四维对齐，得到如下两组定稿切分草案：

| 数据集标识 | 集合 | 题数 (占比) | 独立电路/仓库组数 | 类别 (`cid`) 分布 | 难度分布 |
| :--- | :---: | :---: | :---: | :--- | :--- |
| **`cvdp-agentic-oss`** *(Stage 1, 92题)* | **`practice`** | **24** (26.1%) | **16 组** (25.4%) | `003`:9, `004`:7, `005`:6, `016`:2 | Easy 4 / Med 15 / Hard 5 |
| **`cvdp-agentic-oss`** *(Stage 1, 92题)* | **`exam`** | **68** (73.9%) | **47 组** (74.6%) | `003`:25, `004`:18, `005`:16, `016`:9 | Easy 13 / Med 40 / Hard 15 |
| **`cvdp-heavy-oss`** *(Stage 2, 75题)* | **`practice`** | **20** (26.7%) | **10 组** (27.8%) | `003`:1, `004`:1, `005`:2, `016`:16 | Hard 20 |
| **`cvdp-heavy-oss`** *(Stage 2, 75题)* | **`exam`** | **55** (73.3%) | **26 组** (72.2%) | `003`:5, `004`:5, `005`:5, `016`:40 | Hard 55 |

* **Stage 1 `practice` 选定的 16 个电路组**（覆盖异步/同步 FIFO、双口 RAM、APB CSR 总线、CIC 抽取/Sigma-Delta 信号处理、RC5 密码、脉动阵列、排序/混洗数据通路与状态机控制器）：
  `async_fifo_compute_ram_application`, `bcd_adder`, `binary_search_tree_algorithms`, `cic_decimator`, `csr_using_apb_interface`, `custom_fifo`, `dual_port_memory`, `event_scheduler`, `queue`, `rc5`, `rgb_color_space_conversion`, `sigma_delta_audio`, `sorter`, `swizzler`, `systolic_array`, `traffic_light_controller`（其余 47 个电路组共 68 题全部归入 `exam`）。
* **Stage 2 `practice` 选定的 10 个开源仓库组**：
  `802.11a`, `I2SRV64`, `RISC-V`, `dual_core`, `edma`, `fabulous_fabric`, `fpu_wrappers`, `schoolMIPS`, `verilog_ethernet`, `wifi_ldpc_codec`（其余 26 个仓库组共 55 题——含 `cva6_riscv_core`, `cheriot-ibex`, `opene902`, `verilog_pcie`, `usb_cdc`, `ddr4_controller`, `corundum`, `SoomRV`, `pulpino` 等——全部归入 `exam`）。

---

## 3. Harness Builder 离线接入与评分契约

### 3.1 容器隔离架构：为什么复用 `alw_matrix` 离线四脚本而非 `internal/harborimport`
1. **排除原生无容器导入**：仓库内的 [`internal/harborimport/import.go`](../internal/harborimport/import.go) 仅用于无 Docker 依赖的纯文件任务（遇到容器镜像或 Dockerfile 会直接返回 `ErrDockerRequired`），不适用于强依赖 EDA 仿真器的 CVDP。
2. **修复上游 Harbor 默认联网隐患**：CVDP `v1.2.2` 虽然提供了 `run_benchmark.py --convert-to-harbor` 导出器，但其模板 `src/adapters/harbor/templates/task.toml` 默认声明 `allow_internet = true`。在评测开源硬件仓库（如 CVA6、Ibex、Corundum）时，若允许容器直连外网，存在 Agent 搜索上游 GitHub 仓库原 commit 补丁的严重污染隐患。
3. **选定落地方案（CVDP 离线任务包 + `alw_matrix` 四脚本断网网关架构）**：
   * **步骤 A（一次性离线导出任务包）**：在准备阶段调用 CVDP `--convert-to-harbor` 将 `no_commercial` JSONL（及 Heavy `.bundle` 仓库）静态物化为磁盘任务目录，利用其现成机制将**做题期公开工作区（`/code`）**与**判卷期隐藏验收测试（`/tests/verifier.py`、`/src`、`/rundir`）**物理隔离。
   * **步骤 B（离线融合镜像）**：以 `nvidia/cvdp-sim:v1.0.0` 为底座，按宿主非 root `uid:gid` 构建 `hb-cvdp-claude` 与 `hb-cvdp-dsh` 离线镜像（与 [`tools/alw_matrix/builder.py`](../tools/alw_matrix/builder.py) 的 `ensure_dev_image` 完全同构）。
   * **步骤 C（四脚本契约与硬隔离审计）**：在 `scenario.json` 中实现 `run.py`、`score.py`、`enter.py`、`invalid.py`：
     * 所有做题容器与开发容器强制 `--network none`，仅通过宿主机挂载的只读凭证与 Unix Socket 回环桥（`forward.py`）访问 `hb-host` 本地审计网关；
     * 每次 `run.py` 启动时执行 `isolation.py` 四项实时 Docker `inspect` 硬校验：`network_none`、`not_privileged`、`required_mounts_readonly`、`only_expected_mounts`；
     * `enter.py` 允许开发 Agent 通过 `hb enter <practice_task> -- <cmd>` 进入纯净 `cvdp-sim` 离线容器执行毫秒/秒级编译、综合与 VCD 波形探针实验。

### 3.2 双层评分输出契约（官方二值主分 + 脱敏细粒度诊断信号）
* **官方主分（`scenario.json` -> `score: {"file": "verify/metrics.json", "key": "score"}`）**：
  严格对齐 CVDP / Si2 官方榜单的题目级**二值通过率 `score ∈ {0.0, 1.0}`**（该题全部隐藏 verifier 服务退出码为 0 且通过 `cocotb`/`pytest` 断言时为 `1.0`，否则 `0.0`；缺交或空提交为 `0.0`）。不篡改主指标口径，确保最终汇报的 `Pass@1` / `Pass@3` 可与外部工作直接同台比较。
* **`HB_PRIVATE_SCORE` 隐藏隔离与公开诊断投影**：
  判卷阶段将隐藏 Testbench 源码与原始仿真中间目录限制在 `HB_PRIVATE_SCORE` 私有目录内（严禁把隐藏 `/src/test_*.py` 源码泄漏至 `HB_OUT`）；判卷结束后，仅向公开 `HB_OUT/verify/` 投影经过路径脱敏的 `summary.log`（保留编译器报错行号与 cocotb 失败断言摘要，剥离隐藏测试源码片段）以及结构化的 `metrics.json`：
  ```json
  {
    "score": 0.0,
    "compile_ok": 1,
    "passed_tests": 3,
    "total_tests": 4,
    "test_pass_rate": 0.75,
    "failure_kind": "assertion_mismatch"
  }
  ```
  **设计理由**：`research-v2` 的事前预测命令 `hb run TASK --expect '{"why":"...","metric":"test_pass_rate","min":0.75}'` 原生支持读取公开评分 JSON 中的辅助数值字段。提供 `compile_ok` 与 `test_pass_rate` 能让开发 Agent 在总分尚未跨过 `1.0` 门槛前，精确辨别每次迭代是在修复语法编译、消除 X 态死锁，还是在逼近边界时序断言。

### 3.3 零模型调用验题准入（`hb-host plan --test`）
在 `evaluation.toml` 中配置 `[checks.<REF_TASK>]`：从 CVDP 官方仓库 `example_dataset/cvdp_v1.1.0_example_agentic_code_generation_no_commercial_with_solutions.jsonl` 提取一道带官方 `patch` 的参考题（或 1 道已验证通过的静态正例产物），设定正例 `score = 1.0`、空提交 `empty_score = 0.0`。任何实验启动前必须先通过 `HB_TRUSTED_NATIVE=1 hb-host --json plan --test`（0 模型调用）锁定 `plan_id`。

---

## 4. 两阶段实验矩阵设计

### 4.1 Stage 1：单域进化有效性与跨产品赋能矩阵（`cvdp-agentic-oss`，24 Practice / 68 Exam）
对齐并补全 [`tools/alw_matrix/__init__.py`](../tools/alw_matrix/__init__.py) 的矩阵结构（ALW 因单题 3 小时仅能运行 4 个点；CVDP 可在 1 天内跑满完整的 **2 个静态 `v0` 基线 + 2×2 交叉开发矩阵**）：

| 实验代号 | 开发 Agent (`developer`) | 做题 Agent (`solver`) | 方法与基线预算 | 核心科学验证目标 |
| :--- | :---: | :---: | :--- | :--- |
| **Exp-1A** | `None` | `dsh` (`v0`) | `--until baseline` | 测量原厂 `DSH v0` 在 `practice(24)` 与 `exam(68)` 上的未优化基线。 |
| **Exp-1C** | `None` | `claude-code` (`v0`) | `--until baseline` | 测量原厂 `Claude Code v0`（stock 32k tokens，`effort=max`）静态基线。 |
| **Exp-2A** | `dsh` | `dsh` | `research-v2`（冷启动 `baseline=0`） | **自研系统自进化闭环**：检验 `DSH` 自主构建 RTL 静态检查工具与验证工作流的提分幅度。 |
| **Exp-2B** | `claude-code` | `dsh` | `research-v2`（冷启动 `baseline=0`） | **异构跨框架改造**：检验 `Claude Code` 能否读懂并工程化重构 `DSH` 的包与工具链。 |
| **Exp-3A** | `dsh` | `claude-code` | `research-v2`（冷启动 `baseline=0`） | **反向异构赋能**：检验 `DSH` 作为开发工程师诊断并武装 `Claude Code`（`CLAUDE.md` + `bin/*`）的能力。 |
| **Exp-3B** | `claude-code` | `claude-code` | `research-v2`（冷启动 `baseline=0`） | **同构进化参照上限**：衡量同一通用 Agent 自开发的表现，与 `3A` 对照评估开发角色能力。 |

> **与外部全量 92 题榜单对齐的可选补充（Complementary Split）**：
> 主实验表严格汇报 **68 道未见 `exam` 题** 上 `v0` 与 `v_delivered` 的配对对比。若论文需与 CVDP / Si2 公开榜单的 **全量 92 题** 数字直接同台对比，只需增补一轮互补切分（以原 `exam` 中抽取的 24 题做 `practice`、对原 24 道 `practice` 题做纯盲考），拼合即可获得 **92/92 全部题目均在未见状态下测得的零泄漏总分**（单轮仅需 4h 开发 + ~0.5h 补考）。

### 4.2 Stage 2：开发经验跨复杂度迁移成对对照实验（`cvdp-heavy-oss`，20 Practice / 55 Exam）
严格遵循 [`research-v2.md`](research-v2.md) 与 [`core.md`](../core.md) 的经验迁移检验协议，回答“下一次开发 Agent 是否成为了更好的工程师”：
1. **经验提取与脱敏审计**：从 Stage 1 完成的实验（如 `Exp-3A` 或 `Exp-3B`）中执行 `hb-host --json experience` 检查开发 Agent 导出的经验快照 `eN`，人工审计确认其中仅包含通用数字硬件工程方法论（如 Verilator/Yosys 静态门禁范式、复位/X 态排查策略、最小化补丁原则与微实验节奏），**不含任何 Stage 1 具体题目代码或答案**，记录只读绝对路径 `AUDITED_EXP_DIR`。
2. **成对盲测运行（`--pairs 3`）**：在 **0% 仓库重叠** 的 `cvdp-heavy-oss` 上，固定完全相同的模型、初始 `v0`、工具权限与 5 小时开发预算，开启 **3 对（共 6 轮独立开发会话：3 组无经验白板 Control vs. 3 组注入 `AUDITED_EXP_DIR` 的 Treatment）**：
   ```sh
   hb-host --json study plan --pairs 3 --experience "$AUDITED_EXP_DIR"
   HB_TRUSTED_NATIVE=1 hb-host --json study run --pairs 3 --experience "$AUDITED_EXP_DIR" --accept-plan <PLAN_ID>
   hb-host --json study seal
   ```
3. **统一独立盲考**：封存后在 55 道未见开源芯片仓库考题上统一执行 `study exam`，逐对比较交付版本的未见题得分、有效候选晋升率及开发期收敛速度。
4. **（可选探索）跨模拟/数字芯片域元经验迁移**：将此前在 **ALW（模拟版图）** 中产出的通用实验工程经验作为另一组 `--experience` 注入 CVDP，检验跨物理设计/数字 RTL 两个芯片子领域的元工程经验迁移效应。

---

## 5. 参数配置详表与逐项设计理由（对比 ALW）

以下参数直接映射 `scenario.json` 与 `site.json` 配置项：

| 配置字段 | ALW 原参数 | **CVDP Stage 1 (92题)** | **CVDP Stage 2 (Heavy 75题)** | 定量设计理由 |
| :--- | :---: | :---: | :---: | :--- |
| `models.solver` / `developer` | 双端同模型 | **双端锁定同一模型** | **双端锁定同一模型** | 剥离“强模型蒸馏弱模型”的混淆变量，严格证明增益来自双角色工程闭环与 Harness 改进。 |
| `EFFORT` & `expected_rule_paths` | `"max"` | **`"max"`**（锁 `model` + `effort`） | **`"max"`**（锁 `model` + `effort`） | 将 `v0` 基线推理档位拉满并由网关硬锁，防止开发 Agent 通过偷改推理参数刷分。 |
| `budget.baseline.max_runs` | `0` | **`0`（冷启动）** | **`0`（冷启动）** | 不预先消耗预算跑全量 `practice`，将抽样探路 vs. 批量回归的资源分配判断权交给开发 Agent。 |
| `limits.run_seconds` | `11700` (3.25h) | **`660`** (`600s` Agent + `60s` 缓冲) | **`1260`** (`1200s` Agent + `60s` 缓冲) | Stage 1 严格对齐 CVDP 官方 `DOCKER_TIMEOUT_AGENT=600s`（普通题实测 2~6 分钟完赛）；Stage 2 涉及整库检索与 Verilator C++ 重编译，给 20 分钟充足上限。 |
| `limits.score_seconds` | `3900` (65m) | **`180` (3 min)** | **`300` (5 min)** | 开源仿真回归单次通常 3~25 秒，留 3~5 分钟覆盖多测试项峰值并及时熔断死循环仿真。 |
| `limits.enter_seconds` | `1800` (30m) | **`180` (3 min)** | **`300` (5 min)** | 匹配高频、短平快的 `hb enter` 命令行探针实验（如单次 `verilator --lint-only` 或 `yosys` 检查）。 |
| 容器单实例资源 (`cpus` / `memory`) | `4` / `16g` | **`2` / `4g`**（Dev 容器 `4` / `8g`） | **`2` / `6g`**（Dev 容器 `4` / `12g`） | CVDP 官方默认仅需 `1 CPU / 2 GiB`；给 `2 CPU / 4~6 GiB` 确保 Verilator 并行编译不触发 OOM，同时大幅降低单机内存占用。 |
| `limits.parallel_runs` | `4` | **`6`**（32 核以上机器可设 `8`） | **`6`** | 6 并发总占用仅 12 核 24~36 GiB；跑完一整轮 24 道 `practice` 仅需 `4 批 × ~4 min ≈ 16 分钟`。 |
| `limits.dev_seconds` | `72000` (20h) | **`14400` (4 小时)** | **`18000` (5 小时)** | 16 分钟即可全量回归一轮 `practice`，**4 小时（240m）足够支撑：1 轮基线摸底 + 10 余次 `hb enter` 微实验 + 5~7 代候选 Harness 完整对比与提名交付**，有效迭代代数超过 ALW 20 小时的 2 倍。 |
| `developer.delivery_check` | `"static"` | **`"static"`** | **`"static"`** | 静态核验 `start` 可执行位与 `MANIFEST.md` 非空合规，不额外挤占时间预算。 |
| `gateway_wait_share_max` | `0.5` | **`0.5`** | **`0.5`** | 仅当 `timed_out == True` 且网关排队等待占比 > 50% 时由 `invalid.py` 判为 `invalid`（返回码 `10`），剔除上游 API 限流抖动。 |
| **`exam.repeats`** | `1` | **`3`** | **`3`** | 代码生成存在采样方差；68 道考题 × 3 次重复在 6 并发下仅需 **~1.8 小时/版本**，既能给出低方差 `Mean Pass@1`（支持配对统计显著性检验），又可同步计算官方 `Pass@3`。 |
| `exam.invalid_reruns` | `1` | **`1`** | **`1`** | 仅对基础设施/网关拥塞导致的 `invalid` 补跑 1 次；真实代码失败计 `failure_score = 0`。 |

---

## 6. 核心评测指标与后续工程落地清单（Handoff Checklist）

### 6.1 论文汇报与分析指标体系
1. **未见考题主指标（Exam Generalization）**：
   * `Mean Pass@1`（3 次重复的均值及 1,000 次 Group-Clustered Paired Bootstrap 95% 置信区间）与无偏 `Pass@3`；
   * **逐题净胜负分解（Win / Tie / Regression）**：统计 `v0 -> v_delivered` 新攻克题数（`0 -> 1`）与退化题数（`1 -> 0`），检验交付稳定性；
   * 按任务类别（`cid003/004/005/016`）与难度（`easy/medium/hard`）的分项增益拆解。
2. **开发过程与机理指标（Process & Mechanism）**：
   * 候选版本 DAG（`versions/index.json`）迭代轨迹、`hb predictions` 假设命中率、`hb enter` 微实验调用频次；
   * 做题期效率变化：交付版相比 `v0` 的单题平均编译一次通过率、平均 Token 消耗与墙钟耗时；
   * Stage 2 `study` 成对比较：3 对实验中携带经验组（Treatment）相对白板组（Control）的未见题胜率、分差及 Practice 分数随开发时间上升的收敛曲线。

### 6.2 工程落地状态与执行入口（Implementation Status）
仓库已完成以下全部工程接入并通过离线 `hb-host plan --test` 验题闭环：

- [x] **Step 1：固化任务集元数据文件**
  已在 `src/harness_builder/tasksets/` 下生成 [`cvdp-agentic-oss.toml`](../src/harness_builder/tasksets/cvdp-agentic-oss.toml)（24 Practice / 68 Exam）与 [`cvdp-heavy-oss.toml`](../src/harness_builder/tasksets/cvdp-heavy-oss.toml)（20 Practice / 55 Exam），并内嵌编译至静态 `hb-host`。
- [x] **Step 2：离线任务物化与仿真/Agent 融合镜像引导（`bootstrap`）**
  [`tools/cvdp_matrix/bootstrap.py`](../tools/cvdp_matrix/bootstrap.py) 自动锁定 `NVlabs/cvdp_benchmark@v1.2.2`（`b78edfa428e055dfd9795bb81e8e53792f603588`）与 `nvidia/cvdp-benchmark-dataset@v1.1.0` SHA-256，直接解析全部任务的 `docker-compose.yml`（无需运行时依赖 Harbor/Daytona CLI），将公开 `/code` 工作区与隐藏 `verifier/` 物理分离，并构建 `nvidia/cvdp-sim:v1.0.0`、`hb-cvdp-claude:2.1.302` 与 `hb-cvdp-dsh:0.2.2-rc.3`。
- [x] **Step 3：离线四脚本场景组装与多重复盲考/经验迁移编排**
  [`tools/cvdp_matrix.py`](../tools/cvdp_matrix.py) 与 [`tools/cvdp_matrix/`](../tools/cvdp_matrix/__init__.py) 完整实现 `bootstrap`、`prepare`、`smoke`、`launch`、`launch-exam`、`prepare-transfer`、`launch-transfer` 与 `status` 子命令，全程强制 `--network none` + Unix Socket 网关桥 + `isolation.py` 四项硬校验 + `HB_PRIVATE_SCORE` 脱敏投影。
- [ ] **Step 4：在目标 Docker 主机执行 `bootstrap -> prepare -> smoke -> launch`**
  按运维命令完成镜像构建、1 题真模型冒烟与正式矩阵启动。
