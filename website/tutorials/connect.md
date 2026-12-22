# 接入自己的项目

先在业务项目的副本里操作。准备好[评分规则和案例](../modules/tasks.md)，把密钥、历史结果和无关文件留在目录外。还没有配置过服务时，按[安装说明](../guide/installation.md)运行 `hb-host prepare --local --apply --model YOUR_MODEL`。

| 已有材料 | 选择 |
| --- | --- |
| 输入文件、答案和规则，没有程序 | 用内置 `portable`，见下方配对文件 |
| CSV 或 JSONL，每行可以独立评分 | 用表格接入 |
| 已有做题程序和判卷程序 | 按[程序接口](../modules/products.md)保留原来的调用方式 |
| 已有 `project.toml` | 直接用 `hb-host plan` 查看 |

## 配对文件

下面是[工单示例](quickstart.md)的目录。每个题号在整个项目中唯一，输入和答案用同一个题号配对。

```text
tickets/dev/D01.txt          练习输入
answers/dev/D01.json         对应标签，也是正确提交
tickets/holdout/H01.txt      预留输入
answers/holdout/H01.json     对应标签
prompt.txt                   允许改的提示词
weights.score.json           固定规则
wrong.json                   格式有效的错答
```

先看工具识别了什么，确认后再创建：

```sh
hb-host --json connect --agent portable
hb-host connect --agent portable --apply
```

核对输入和答案的配对、可改文件、模型名和错例。填入正确、错误、缺交的预期分数，最后输入 `yes`。在生成的 `project.toml` 中，开发资料只列可公开的文件。

目录名不同可以指定映射。例如输入 `raw/` 和答案 `expected/` 下各有 `tune/`、`sealed/` 两组：

```sh
hb-host --json connect --agent portable --inputs raw --labels expected \
  --practice-value tune --exam-value sealed
```

## 表格

仅适用于每行独立评分、最后等权平均的项目。表格只替代成对的输入和答案文件，仍需提供评分规则、错例和任务说明。单表默认列为 `id,input,label,split`，分组为 `dev` 和 `test`。两张表按文件分组。

```sh
hb-host connect --agent portable --table cases.csv --per-case
hb-host connect --agent portable --table dev.jsonl --reserved-table test.jsonl \
  --per-case --input-field question --label-field answer
```

二选一。预览无误，在同一条命令末尾加 `--apply` 完成创建。整批指标请保持原判卷方式。

## 交给已有的编程 Agent

可以给它这段指令：

> 读 `hb-host guide`，用 `hb-host --json start` 查看公开项目材料。沿用原来的评分和分组。先把缺少的材料、准备修改的文件和预计用量列给我，等我确认。

想让另一个账号帮忙配置，运行 `hb-host connect --handoff ../review`，把交接目录发给对方。收到 `draft.json` 后，核对材料路径、脚本和可改范围。用 `hb-host --json connect --check < ../review/draft.json` 检查，确认后把 `--check` 改成 `--apply` 创建项目。

也可以用 `hb-host start --prepare-only '沿用现有评分和分组'` 请模型帮忙配置。确认后会发送项目说明和需求，按模型用量计费。

## 确认接入成功

只在信任评分器和程序后执行 `HB_TRUSTED_NATIVE=1 hb-host plan --test`。核对每道题的分数和分组，再[预览运行预算](../modules/optimization.md)。
