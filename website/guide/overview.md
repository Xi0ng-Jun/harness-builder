# 核心概念与标准流程

`harness-builder`（命令行入口 `hb-host`）的目标很简单：**把“反复试错调外挂”的脏活累活交给隔离沙盒里的开发教练，把“客观判分对比”的标尺留给沙盒外的独立考官。**

你不需要手写复杂的调度胶水代码，只需准备待优化程序与业务题，就能自动走完从基线摸底、外挂演进、冻结验收、盲测考试到导出投产的完整闭环。

## 一图看懂四角色分工

整个系统由四个彼此边界分明的角色协作完成：

| 角色 | 职责与权限 | 它能看到什么 / 不能看到什么 |
|---|---|---|
| **做题选手（Solver Agent）** | 待优化的真正对象。可以是内置 Agent（`dsh`、`claude-code`、`codex`），也可以是你自己写的大模型脚本。 | 在断网题目容器里从标准输入读取单道题目、使用外挂 `harness/start` 干活交卷；看不到答案和判卷脚本。 |
| **开发教练（Developer Agent）** | 在 `--network none` 断网沙盒里工作的 AI 工程师（由内置或支持开发模式的 Agent 担任）。 | **只读**看到 `materials/` 专家经验、公开练习题题面（不含 `tests/` 和 `solution/`）、练习运行日志与历史版本；只能改写 `$HB_WORKSPACE/harness/` 并通过 `hb run` / `hb score` / `hb deliver` 等内置命令推进优化。**永远看不到任何考题或考分。** |
| **判卷考官与外部调度器（`hb-host` / Harbor）** | 在容器外扮演“客观监考+记账员”。负责锁定题集划分、调用 Harbor 原生判卷器、通过本地网关计量与限流、执行盲测对比。 | 它掌管独立私有目录 `HB_PRIVATE_SCORE` 与 SHA-256 防篡改账本，只向沙盒暴露公开分数与允许公开的判卷文件，自身不做领域解读或主观改分。 |
| **外挂装备（Harness `harness/`）** | 除底层大模型与固定参数外，决定“怎么做题”的一切配置、提示词、工具和脚本。 | 唯一硬性约定只有两项：可执行入口 `start`（`0755`），以及交付时必须非空的纯文字说明 `MANIFEST.md`（写清外挂结构与可修改位置）。 |

## 交互式全流程演示

点击下方阶段标签，查看每一步在全局闭环中的位置、核心约束与对应命令行：

<WorkflowHeroDiagram initialStage="all" />

## 准备一次实验需要什么：5 项输入速查表

启动一个 `harness-builder` 项目前，只需要对齐下面 5 项输入。**其中真正必填的只有前 2 项**，后 3 项都有默认模板或可省略：

| 序号 | 输入项 | 是否必填 | 说明与常见写法 |
|---|---|---|---|
| 1 | **待优化程序 / 产品** | **必填** | 选择内置 `dsh`、`claude-code`、`codex`（通过 `hb-host product install` 安装并写入 `site.toml`），或编写 3 个小文件的自研 `adapter` 目录；并在 `project.toml` 指定 `[solver] model`。 |
| 2 | **业务题目与划分** | **必填** | Harbor 格式题目目录 `[tasks] path`，明确划分 `practice`（公开练习题）与 `exam`（隔离保留考题）；也可用内置题集名称（`taskset = "alw"` / `"analog-design-bench"`）或共享题库 `exam_group = "alw/reserve"`。初次体验可直接用 `hb-host new demo --example tiny` 自带的两道小练习。 |
| 3 | **开发教练配置 `[developer]`** | **有内置默认** | 模板已预设 `claude-code`（也可切换 `dsh` / `codex`），使用公开镜像 `python:3.12-bookworm` 启动断网开发沙盒；可与做题选手共用一个模型，也可在 `site.toml` 配独立开发侧上游服务。 |
| 4 | **专家经验材料 `[materials]`** | **可省** | 放官方工具手册、领域规范、排障笔记、已有代码参考的只读目录，默认 `paths = ["materials"]`（可留空 `[]`）。**注意：必须在首次开发会话启动前加入**，且不能与题集、题库或状态目录重叠。 |
| 5 | **预算、时限与接力起点** | **有默认值 / 可选** | `[limits]` 与 `[exam]` 均有开箱即用的默认值（可按需调单题时长、请求预算、盲测重复次数或无模型对照 `without_model`）；若要基于上一轮导出的外挂继续优化，再配置可选的 `[solver] harness`。 |

## 日常标准 4 步工作流

熟悉概念后，日常跑任何新业务都可以按这 4 步推进：

1. **创建项目与连通体检**
   - 运行 `hb-host new <项目名>`（初次体验加 `--example tiny`），填入 `project.toml` 中的模型名。
   - 运行 `hb-host doctor --model` 一次性检查 Docker、Harbor、密钥环境变量、产品运行时与真实模型请求连通性。
2. **查题与组装环境**
   - 运行 `hb-host tasks check` 离线秒查所有题目格式（自制新题推荐再跑 `hb-host tasks check --run` 验一遍真容器重判）。
   - 运行 `hb-host setup` 锁定练习/考题划分、合并 `defaults.toml`、生成隔离场景 `scenario/` 并估算最坏耗时。
3. **投喂经验与无人值守打磨**
   - （可选）把文档或经验放入 `materials/`，或运行 `hb-host add-material <目录>`。
   - 执行 `hb-host go --exam --detach` 在后台自动完成 `check → baseline → develop ↔ deliver → exam → report` 全闭环；随时用 `hb-host status` 看进度、用 `hb-host limits` 动态微调后续配额或用 `hb-host stop` 优雅停机。
4. **查看对比报告与导出投产**
   - 执行 `hb-host report` 查看带账本序号的中文盲测对比汇总表，或运行 `hb-host view` 生成交互式单文件网页快照 `hb-view.html`。
   - 运行 `hb-host verify` 校验全程账本哈希链无篡改后，用 `hb-host export <导出目录>` 输出可直接部署生产或开启下一轮接力的成品外挂。

<TerminalBlock
  title="标准 4 步闭环速览"
  badge="日常流程"
  command="hb-host doctor --model && hb-host setup && hb-host go --exam --detach"
  output="go:     started in background (pid 12345, target=exam)\nlog:    /path/to/my-proj/state/go.log"
/>

## 下一步去哪里？

- **第一次部署环境**：前往[安装与单机初始化](/guide/installation)，完成 `hb-host` 安装、内置产品预装和全局 `site.toml` 配置。
- **直接动手跑一遍**：前往[实战一：10 分钟跑通内置 Agent](/tutorials/quickstart)，零代码体验完整闭环。
- **5 步接一个最简自研脚本**：前往[实战二：5 步接入最简自研脚本（helloworld）](/tutorials/hello-world)，用 35 行 Python 脚本 + 内置 `tiny` 题看懂自研接入全流程。
- **多轮工具与自制业务题实战**：前往[实战三：芯片签核多轮工具实战](/tutorials/custom-app)，看懂如何用 `plugin.py` 扩展工具并制作带 `--wrong` 校验的真实业务题。
