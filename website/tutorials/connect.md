# 直接接入已有文件程序

本页使用 [Go 版](/guide/installation)。程序和评分器直接以当前账号运行。下文涉及验题、试跑和正式运行的命令，仅在审阅并信任项目后加 `HB_TRUSTED_NATIVE=1` 前缀。模型请求需另外批准。

## 先选谁来接入

你只需先确定**什么结果算好、按什么标准打分**。没有现成评分器时，可委托 Agent 按规则实现，并用已知案例核对；不得让它自己选择指标或根据实测分数反推规则。没有独立留出题时可以先检查一个公开案例，不能据此宣称有泛化效果。

| 我手头有什么 | 下一步 |
|---|---|
| 已有能操作终端的 Agent | 让它读 `hb-host guide`，执行 `hb-host --json start` 只读盘点、检查站点和缺项。它可以协助安装和配置，不需再启动 Agent |
| 已配置模型服务，希望工具带我接入 | 在可信目录用 `hb-host start --time-limit 30m '保留已有评分和分组，只修改提示词'`。仅准备和验题时加 `--prepare-only` |
| 想手动操作、不调用接入模型 | 直接使用下面的 `connect` 流程 |
| 已有 `project.toml` | 用 `hb-host plan` 核对现有项目。旧版镜像任务请保留原件，在独立目录重新接入 |
| 只有案例与判卷，没有程序 | `hb-host connect --agent portable` 使用内置做题 Agent |

## 无 README 或非标准布局

`hb-host --json start --discover` 最多查看四层子目录和 2000 个条目，列出候选的相对路径，不发送文件或调用模型。`truncated` 表示清单不完整。默认跳过常见归档、保留区和识别到的配对树内容。名称只作线索，不保证识别自定义保密分组。用 `hb-host --json start --inspect-script src/worker.py` 查看获准程序的字面参数名和环境变量名，既不导入也不运行脚本。动态参数、业务含义仍需核实。

输入目录 `data/raw` 和标签目录 `data/answer-key` 都含 `tune/`、`sealed/` 时，不必改名。显式指定分组，按结果补齐 `draft`，再走 `connect --check`、`connect --apply`。非标准接口的 `args` 示例见下文。

```sh
hb-host --json connect --inputs data/raw --labels data/answer-key \
  --practice-value tune --exam-value sealed
```

## 没有业务程序

在已有配对文件、固定评分规则和有效错例的目录中，选择内置 `portable`。`--agent` 也可以与上面的目录参数、下文的 `--table ... --per-case` 合用。模型、授权和验题要求不变。

```sh
hb-host connect --agent portable --apply
HB_TRUSTED_NATIVE=1 hb-host plan --test
```

产品从 `input.txt` 读任务，写一个声明的提交文件，默认 `result.json`。已有唯一提示词时核对它是否允许修改。没有提示词时 `@task` 仅在隔离副本生成 `task.md`，要求输入本身写清任务和答案格式；若输入只有数据，先补一份公开任务说明 `prompt.txt`。`@claude-code` 和 `@dsh` 是生成适配器的标识，不是可执行路径。验题只验证评分和产品版本入口，不能证明模型能做对题。

## 受限委托

外部 Agent 直接在你的账号下运行时，HB 无法阻止它绕开命令读原件。需隔离时，**由可信操作者**在原目录执行：

```sh
hb-host connect --handoff ../review --include rules.md
```

适用于新建配对或表格项目。交接目录必须是项目外的新目录。默认仅有 `draft.json` 和 `context.json`，含路径、题号、分组、模型名及候选信息，不含样本内容。每个 `--include` 只复制一份经你审核的可公开脚本或说明（最多 1 MiB）。不要选择含密钥、私有判卷或答案的文件。已映射数据、链接、历史目录和表格不能作为附件。把**仅此目录**交给无原件访问权限的账号或隔离环境，要求只返回草稿。不要直接执行返回的脚本，不能让它自行决定分数或分组。

核实返回的任务映射、脚本、材料路径、可改范围、模型和分数后，在原环境操作。检查通过不是授权；只有确认后才执行后两条。

```sh
hb-host --json connect --check < ../review/draft.json
hb-host --json connect --apply < ../review/draft.json
hb-host --json plan --test
```

到这里即可结束接入。普通文件项目通过后提示的 `hb-host --json optimize` 仅预览新计划，正式运行要另行授权。验题结果 `ready=true` 不代表模型服务已探测、已运行或已获得授权。

## 跟着向导走

1. 进入业务目录。适合已有 Python 命令、固定 Python 判卷、输入与标签、同格式错例的项目。支持下文的成对文件和逐行独立评分的表格。说明里列出程序和判卷的原始命令、分组、可改文件、经验资料、预期分数和计分单位。无需预先生成配置。
2. 运行 `hb-host start`。核对服务、模型和将发送的顶层文件名。确认后发送需求、补答和项目说明（默认 `README.md`，可用 `--brief 说明.md` 改为顶层 UTF-8 文本或 Markdown，最多 32 KiB）。确保这些内容没有凭据或答案。工具不自动上传表格、程序源码或案例内容。接入默认最多 2 次请求，模型只返回配置建议或待确认问题，无终端权限。已有配置时跳过模型接入。
3. 核对命令、材料、列映射、分组、评分与可改范围。确认后创建 `project.toml`，在本机核验样例，不调用开发和做题模型。此时退出不会丢失已完成的整题检查。
4. 核对正式计划，再次确认才开始后台优化并计时。拒绝或 `--prepare-only` 都不会启动正式实验。准备好后运行 `hb-host optimize`。只提供一条公开案例时止于单题验题。

复杂工程可委托现有操作 Agent，或在可信目录显式运行 `hb-host start --interactive` 打开原来的 Claude Code 主机会话。后者可能等待工具授权，默认最多 40 次接入请求，创建的文件项目继承会话时限，不能批准正式运行。详见[安装和配置](../guide/installation)。

## 开一轮或接着做

```sh
hb-host optimize --time-limit 30m      # 有效验题记录可复用；确认后后台运行
hb-host results                        # 当前进度、原版分、试跑、交付和停止原因
hb-host results --list                 # 列出编号实验
hb-host results 000001                 # 按实际编号查看
hb-host optimize --resume 000001       # 仅在中断、输入未变且预算有余时使用
```

**每次新授权是一轮独立实验。** 配置和原文件不改写。新一轮有自己的 `.hb/experiments/编号/state/`，不会给旧实验续时，也不会把旧基线当成新结果。原来 `go` 已超时的文件项目也能明确授权新一轮。`--resume` 保留原截止时间、已结算用量和已完成阶段。需要停止用 `hb-host stop 编号`。不要将 `.hb/`、`task-check/`、`state/` 或私有材料提交到仓库。

总时间默认 30 分钟，从批准正式计划起算，含冻结输入、接入检查、基线、开发、交付。开发时间上限默认等于本轮总时间，替代已有 `developer.hours`；可加 `--development-time 10m` 缩短。保留配置里的开发请求上限以及单次做题限制。到期停止，释放资源可能还需时间，不保证交付。**需要从接入起计时**时，用 `connect --apply --time-limit 30m` 和原有 `plan`、`go` 流程，不能再开一轮补时。编号实验只到交付，需要考试的项目从一开始就用原有流程并另行授权考试。

## 已有 Python 程序和成对文件

有自己的程序就直接在业务目录操作。也可以用以下命令创建一个**未经适配**的业务目录：

```sh
hb-host new support --example tickets
cd support
hb-host connect
```

程序和评分脚本都只有一个 Python 文件，使用标准库。模型服务通过受控的 Messages 接口访问。接入时确认两条命令的参数顺序，不在主机执行待接入脚本：

```text
python3 route.py prompt.txt INPUT OUTPUT
python3 score.py LABEL OUTPUT     # 输出单个 JSON 对象，例如 {"score": 0.7}
```

`tickets/dev/D01.txt` 对 `answers/dev/D01.json`，`tickets/holdout/H01.txt` 对 `answers/holdout/H01.json`。输入与标签目录用相同的 `dev/holdout`、`practice/exam`、`train/test` 或 `dev/test` 分组。每题各一个输入和标签，题号跨组不能重复。中文题号会映射为稳定编号。自动识别的标签目录包括 `answers`、`labels`、`expected` 和 `references`。确认标签本身就是正确提交，缺交时评分器也能返回分数。核对未选分组、可改文件与经验材料，不把答案或判卷交给开发 Agent。

```sh
hb-host connect --apply
hb-host plan --test-one D01  # 可选，换成你的公开题号
hb-host optimize --time-limit 30m
```

示例填站点模型名，回车选择 `wrong.json`，输入 `1 0 0` 表示正确、错误、缺交的预期分数，再核对确认。真实项目用自己的分数和**格式有效、内容错误**的提交。可给一个通用错例，也可按题号存为 `wrong/D01.json`、`wrong/H01.json` 等，把错例路径设为 `wrong/`。各题预期分数不同则用下方通用布局。

新配对模板默认使用内置开发 Agent。以预览中的时间和请求上限为准。模型变量映射只填变量名；示例 `SUPPORT_*` 在运行时映射，不用再配一套密钥。

用 `hb-host results` 查看进度和交付目录。程序仍使用原始调用方式，仅把提示词参数换成导出目录中的 `harness/prompt.txt`，恢复原参数即可回退。

## 数据是 CSV 或 JSONL

仅当每行独立计分、等权求平均，且标签本身可以作为正确提交时使用。**整批 F1 等指标不能这样拆**，必须用保留原判卷单位的专用适配。命令不会验证两个数学公式是否等价。

```sh
# 单表：id,split,input,label，分组为 dev/test
hb-host connect --table data.csv --per-case
# 两表：同一套字段，无需 split 列
hb-host connect --table train.jsonl --reserved-table test.jsonl --per-case \
  --id-field uid --input-field question --label-field answer
```

单表可用 `--split-field`、`--practice-value` 和 `--exam-value` 改列名及分组值。检查后手动操作时在同一命令末尾加 `--apply`。需有唯一题号；未知分组、缺项、重复输入或题号都要先解决。只有指定的输入列进入题目工作目录，标签只放在私有判卷中。不要把原表再作为材料登记。

## 程序用命名参数或有依赖

操作 Agent 可在 `paired` 草稿中设置这些字段，无需改原程序：

| 字段 | 含义 |
|---|---|
| `agent.args` | 例如 `["--config", "{harness}", "--source", "{input}", "--out", "{output}"]`；每个参数占一项。单个可改文件可用 `{prompt}`；标准输入输出分别用 `{stdin}`、`{stdout}` 替换输入、输出参数 |
| `agent.editable`、`agent.files` | 前者列可改文件和目录，多项时用 `{harness}`；后者列同目录下固定的程序依赖，例如 `["helper.py", "lib/"]`，不负责安装第三方包 |
| `materials.paths` | 明确授权的经验文本或目录，例如 `["guide.md", "notes/"]` |
| `evaluation.args`、`evaluation.field` | 评分器参数包含 `{label}`、`{submission}`。默认要求单字段 JSON `score`；另有诊断字段时显式选数值字段，裸数用 `$` |

## 通用文件布局

假设你的程序从标准输入读题，从工作目录读数据，最后在工作目录写出 `signoff.json`。你已经有固定的判分规则，希望开发 Agent 只改配置和插件。这里不需要手写 `project.toml`、容器启动脚本或 Harbor 题目。

已有 `project.toml` 就用 `hb-host plan` 检查原项目。旧版镜像任务请查看[迁移对照表](https://github.com/Xi0ng-Jun/harness-builder/blob/main/docs/cli-comparison.md)。

## 从目录开始

可以把下面这段交给主机上的操作 Agent：

> 按我给的规则接入当前业务。先只读检查，汇总缺少的材料、需要我决定的事项和预计用量。我授权你整理材料，不授权联网安装、运行项目代码、调用模型或开考。不确定评分时先问我。

下面是**接入时**的布局。只有规则也可以开始准备，其余文件可以委托补齐，但判分标准必须来自你。使用干净的项目目录，不要把密钥、历史实验和考试资料混入程序或可编辑文件。

```text
runtime/bin/signoff-bot       可执行程序，支持 --version
config.json                   允许改的文件
plugins/                      允许改的目录
grading/rules.md              用户确认的规则
grading/grade.py              离线判卷脚本
cases/a/instruction.md        练习题面
cases/a/input/value           公开输入
cases/a/private/limit         只给判卷的资料（可选）
cases/b/                      独立考试案例，结构同 a
private/good/signoff.json     已知正确的样例
private/bad/signoff.json      已知错误的样例
```

程序及其依赖要能在目标主机上直接运行。判卷脚本从 `HB_CASE_DIR` 读题目私有资料，从 `HB_SUBMISSION_DIR` 读提交；空提交时目录里没有输出文件。标准输出只写一个 JSON 对象，例如 `{"score": 0.75}`。分数越高越好，先检查边界值和失败计分是否与原规则一致。

## 检查和创建

```sh
hb-host connect
```

这一步不写文件、不运行程序、不调用模型。检查候选程序、判卷、规则、样例和题号。若缺站点，先用 `hb-host prepare --product claude-code` 预览；使用自己的做题程序时不需要安装 DSH。选择已有站点可在子命令前加 `--site 文件`。

```sh
hb-host connect --apply
```

这条命令本身也会先做只读检查。输入示例：

| 提问 | 本例的回答 |
|---|---|
| 规则、判卷、文件名 | `grading/rules.md`、`python3 grade.py`、`signoff.json` |
| 程序如何读配置 | `bin/signoff-bot {harness}`。若原程序需要参数名，则用 `bin/signoff-bot --config-dir {harness}` |
| 允许改什么 | `config.json plugins/`，目录以 `/` 结尾 |
| 练习、保留考试 | 分别输入 `a`、`b`。保留题目不是开考授权 |
| 用哪题验判卷 | `a`，正确与错误样例分别填 `private/good`、`private/bad` |
| 正确、错误、空提交预期 | 仅当原规则如此规定时填 `1 0 0`。不要用样例实测倒推预期 |
| 模型与开发额度 | 填站点可用的模型名。默认开发额度 45 分钟、200 次请求，先到为止 |

最后核对配置。输入 `yes` 只创建 `project.toml`，默认取消。命令按参数列表执行，不支持 Shell 管道或重定向。不要在命令中填写凭据。

**只有一个公开案例？** 保留考试一栏留空。可先用 `hb-host plan --test-one a` 做私有验题；要实际运行原程序时用 `hb-host try a` 单独确认。文件程序试跑最多 180 秒、3 次请求，已有更低限制优先。试跑会调用模型并持久记录曝光，不能再把该题及关联案例当盲测。补齐独立考试案例后更新分组和样例，不要再次创建项目。

## 分步验题与原有流程

`plan --test-one` 只检查一个有样例的公开案例，包含判卷和程序版本入口，不代表业务调用成功。成功时 `sample.passed=true`，但 `ready=false`。完整计划会复核同一输入下的整题断点。时间不够时停在这里，不擅自缩减后续验题范围。

```sh
hb-host plan --test
```

这会在本机执行验题并留下证据，不调用模型。每题分别检查空提交、正确样例重放、错误样例和程序启动。对照 `expected` 和实测分数，查看 `untested`。不同的判卷内容需要分别覆盖。验题通过只说明样例符合预期，不代表评分标准本身正确。只想验证接入，到这里就可以停。

验题时终端显示题号和总数。等待期间或中断后，可在相同的项目和站点环境下用 `hb-host plan` 查看已有报告数和最后到达的步骤。报告数不代表通过数。确认原进程已停且仍有时间后，再次运行 `hb-host plan --test`。文件程序会复核已通过的整题记录，只在验证输入一致、记录完整时续验；未完整跑完的题仍需重做。旧版残缺记录不能用于续验。不要删除 `task-check/`。

核对可改范围、题目分组、模型和各阶段预算。接入检查、基线、交付验收和考试不算在开发额度内。授权后：

```sh
hb-host go --detach
hb-host results
```

交付后打开 `Delivery` 对应目录旁的 `README.md`。把原启动命令中的 `{harness}` 换成导出的 `harness/` 绝对路径，用独立工作目录和公开案例试跑。回退只需恢复原参数，不覆盖原配置。交付通过不代表提分；默认没有开考。

## 操作 Agent 接口

用 `hb-host --json connect` 获取候选和草稿。按已确认的决定补齐 `draft`，将它单独作为 JSON 从标准输入交给 `hb-host --json connect --check`，不写文件。核对通过后再交给 `hb-host --json connect --apply`。列映射已在草稿里，无需再次传表格参数。`created=true` 只表示创建成功。检查退出码、`issues` 和 `next_action`，不要直接执行建议命令。

只读预览使用 `hb-host --json optimize --time-limit 30m`，缺少验题时会返回 1。获准验题后加 `--test`，不会启动实验。仅在 `launch_ready=true` 且用户批准了当前 `plan_id` 和范围后，才执行 `hb-host --json optimize --time-limit 30m --accept-plan ID`。复用其他预算参数，跟踪返回的 `experiment.id`。计划发生变化须重新确认。`plan`、`go` 的编号不能用于 `optimize`。
