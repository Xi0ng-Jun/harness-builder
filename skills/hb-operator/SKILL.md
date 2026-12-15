---
name: hb-operator
description: 在主机上受托接入 Harness Builder，核对固定评分规则、计划和授权，跟踪交付。仅供操作者使用，不放入开发沙盒。
---

# 主机操作

先确认用户提供的固定评分标准、允许使用的材料和资源范围。程序、案例、判卷脚本和站点配置可以协助准备。只有“提高质量”或评分有歧义时，停止并询问用户；不能代选指标、阈值、权重或失败计分。不要把试用等同于正式运行授权。

在项目目录运行 `hb-host --json 子命令`。全局 `--site 文件` 放在子命令前。只解析标准输出的单个 JSON 对象。检查 `schema_version = 1`、`stage`、`ready`、`issues` 和 `next_action`，同时检查退出码；缺字段、未知版本、未获授权时停止。不要打印密钥或把私有判卷、样例答案放进开发材料。

首次机器准备：`hb-host --json prepare` 只预览。若需要隔离旧站点，获准后在新目录用 `--local`，先确认没有 `HB_SITE` 覆盖。已有 `dsh/`、`claude-code/` 时指定 `--runtime-dir DIR`。`confirm_site` 需授权 `--apply` 写配置，`confirm_install` 需单独同意 `--install` 联网。安装中断可重试，不能自动改全局站点。只传密钥和地址的环境变量名。

`next_command` 是建议的参数数组，不是授权。先检查 `issues`、`launch_issues`、`requires_user`、作用目录和行为，再在 `hb-host` 后插入 `--json`，不要拼成 Shell 字符串。预览缺项可返回 1。`plan` 的 `ready` 说明验题状态，`launch_ready` 还检查本地模型环境变量，不证明服务可达。遇到 `MODEL_ENV_REQUIRED` 由用户配置环境后重新预览，禁止代填密钥。不要直接执行 `next_command` 中的付费或联网操作。

1. `hb-host --json init --rule grading/rules.md` 建草稿；已有项目用 `hb-host --json init`，不会覆盖原文件。`SCORING_RULE_REQUIRED` 必须由用户回答。`hb-host --json plan` 只读，按 `issues[].path` 补缺。站点可用 `hb-host --json doctor` 检查，不加 `--model`。既有 Harbor 判卷可用 `init --agent dsh --model MODEL --tasks tasks --practice a --exam b`，分组必须经确认，`--exam b` 只保留题目。只有用户要求体验示例时才在空目录运行 `init --example tiny --model MODEL`，不能拿示例判卷代替业务标准。
2. 有明确规则且获委托时可实现判卷，给出正确、边界、空和错误样例及各自预期。普通程序在 `project.toml` 使用如下结构（路径相对项目，程序入口相对 runtime，判卷入口相对规则所在目录）：

```toml
format = 2
name = "signoff"
[agent]
runtime = "runtime"
command = ["bin/signoff-bot", "--config-dir", "{harness}"]
editable = ["config.json", "plugins/"]
model = "solver-model"
[tasks]
path = "cases"
practice = ["a"]
exam = ["b"]
[evaluation]
rule = "grading/rules.md"
command = ["python3", "grade.py"]
artifact = "signoff.json"
[evaluation.checks.a]
reference = "private/good"
wrong = "private/bad"
score = 1
wrong_score = 0
empty_score = 0
[developer]
product = "claude-code"
model = "developer-model"
hours = 1
requests = 100
```

3. 替换示例模型、额度和题号，确认独立划分。每题含 `instruction.md`、公开 `input/` 和私有 `private/`。程序支持 `--version`，从 stdin 读题，在工作目录生成约定文件。判卷读 `HB_CASE_DIR`、`HB_SUBMISSION_DIR`，只输出 `{"score": 数值}`。按站点固定镜像摘要。开发方法默认 `default`，仅按委托指定 `method = "research-v1"`。
4. 获准执行本地验题后运行 `hb-host --json plan --test`。把样例、预期与实测、覆盖缺口、评分方向和聚合方式返回用户。失败时保留失败记录，修工程问题后重验，不改标准或删除反例。只有用户确认评分实现、划分、计划编号、产品、模型、各阶段上限和范围后才执行。单题 `hb-host --json try a` 另需一次性确认；这会使该题及关联案例失去盲测资格。
5. `hb-host --json go --detach --accept-plan 已批准编号` 默认只到交付。`PLAN_CHANGED` 重新预览并等待批准；`BUDGET_EXHAUSTED` 报告余额，禁止加额。后台启动成功不代表交付成功。用 `hb-host --json status` 跟踪，结束后用 `hb-host --json results`，不要自动循环重启失败的任务。
6. 报告候选、共同覆盖、回退、未验证项、实际费用和 `output`。交付后用 `output` 下的 `harness/` 替换原 `--config-dir` 参数试跑公开案例，切回原目录即可回退，不覆盖原配置。未考试要明说。考试须另行授权 `plan --exam` 的完整范围和新编号；未授权即停止。

记录首次有效试跑耗时、手写文件数、业务决定和工具导致的额外人工干预次数。此手册不是开发会话的提示词。
