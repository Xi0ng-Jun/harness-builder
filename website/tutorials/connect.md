# 直接接入已有文件程序

## 已有 Python 程序和成对文件

没有装过工具？先看[安装和配置](../guide/installation)。委托操作时，让 Agent 在主机运行 `hb-host guide`，再用 `hb-host --json connect` 检查原目录。只给固定评分标准也能开始讨论接入；未确认评分实现和样例之前不运行实验。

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

`tickets/dev/D01.txt` 对 `answers/dev/D01.json`，`tickets/holdout/H01.txt` 对 `answers/holdout/H01.json`。输入目录与标签目录用相同的 `dev/holdout`、`practice/exam`、`train/test` 或 `dev/test` 分组；每个题号各有一个输入和一个标签文件，题号跨组不能重复。自动识别的标签目录包括 `answers`、`labels`、`expected` 和 `references`。确认标签本身就是正确提交，缺交时评分脚本也能返回分数。只允许修改一个提示词或配置文件。检查 `notes/` 或 `materials/` 中确实只有可供开发的材料。

```sh
hb-host connect --apply --time-limit 30m
hb-host plan --test
```

工单样例中，输入站点支持的模型名；错例路径留空使用 `{}`；输入 `1 0 0` 表示正确、错误、缺交的预期分数，再核对并确认。真实项目按自己的规则填，不能照搬样例分数。默认开发 Agent 使用 Claude Code，与原程序同模型，最多 6 分钟或 40 次开发请求。工具只新建 `project.toml`，每次从原件生成隔离工作区。模型变量映射只填变量名；示例 `SUPPORT_*` 在容器内自动映射，不用再配一套密钥。多个程序、非标准文件名或需调整配置时，操作 Agent 可以修改只读发现返回的 `draft`，用 JSON 提交。参数顺序不同、多文件依赖或每题不同预期请使用下面的通用布局。

可省略 `--time-limit`；指定时从接入命令开始计算，等待确认和重试都算在内。停止时间以 UTC 显示。到期会中断当前工作，释放资源可能还需少量时间；不会自动延时，不能保证一定完成。想继续先查看记录，在新实验中重新确认预算。验题和正式运行使用同一个固定镜像，每个作业仍是独立容器。验题中断后按下文的恢复流程处理。

验题全部通过，核对模型和预算后运行 `hb-host go --detach`，交互确认。`hb-host results` 查看进度和交付目录。程序仍使用原始调用方式，仅把提示词参数换成导出目录中的 `harness/prompt.txt`，恢复原参数即可回退。未单独批准考试时不对留出集调用模型。

## 通用文件布局

假设你的程序从标准输入读题，从工作目录读数据，最后在工作目录写出 `signoff.json`。你已经有固定的判分规则，希望开发 Agent 只改配置和插件。这里不需要手写 `project.toml`、容器启动脚本或 Harbor 题目。

本流程使用当前源码的 `hb-host connect`。已有 `project.toml` 就用 `hb-host plan` 检查原项目。已有标准 Harbor 题库或需要多个输出、自定义容器时，见[准备题目](../modules/tasks)。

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

程序及其依赖要能在站点固定的 Python 镜像中运行。判卷脚本从 `HB_CASE_DIR` 读题目私有资料，从 `HB_SUBMISSION_DIR` 读提交；空提交时目录里没有输出文件。标准输出只写一个 JSON 对象，例如 `{"score": 0.75}`。分数越高越好，先检查边界值和失败计分是否与原规则一致。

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

**只有一个公开案例？** 保留考试一栏留空，创建后用 `hb-host try a` 单独确认一次试跑。会调用模型并持久记录曝光，不能再把该题及关联案例当盲测。补齐独立考试案例后，在已有配置中更新 `tasks.exam`，不要再次创建项目。

## 验题和授权

```sh
hb-host plan --test
```

这会在隔离环境执行验题并留下证据，不调用模型。每题分别检查空提交、正确样例重放、错误样例和程序启动。对照 `expected` 和实测分数，查看 `untested`。不同的判卷内容需要分别覆盖。验题通过只说明样例符合预期，不代表评分标准本身正确。只想验证接入，到这里就可以停。

验题时终端显示题号和总数。等待期间或中断后，可在相同的项目和站点环境下用 `hb-host plan` 查看已有报告数和最后到达的步骤。报告数不代表通过数。确认原进程已停且仍有时间后，再次运行 `hb-host plan --test`。文件程序会复核已通过的整题记录，只在验证输入一致、记录完整时续验；未完整跑完的题仍需重做。旧版残缺记录不能用于续验。不要删除 `task-check/`。

核对可改范围、题目分组、模型和各阶段预算。接入检查、基线、交付验收和考试不算在开发额度内。授权后：

```sh
hb-host go --detach
hb-host results
```

交付后打开 `Delivery` 对应目录旁的 `README.md`。把原启动命令中的 `{harness}` 换成导出的 `harness/` 绝对路径，用独立工作目录和公开案例试跑。回退只需恢复原参数，不覆盖原配置。交付通过不代表提分；默认没有开考。

## 操作 Agent 接口

用 `hb-host --json connect` 获取 `candidates`、`draft` 和 `sample_fields`。按已确认的决定补齐 `draft`，将它单独作为 JSON 从标准输入交给 `hb-host --json connect --apply`。`created=true` 只表示创建成功。每次都要检查退出码、`issues` 和 `next_action`，不要直接执行返回的建议命令。

获准验题后用 `hb-host --json plan --test`。仅在 `launch_ready=true` 且用户批准了当前 `plan_id` 和范围后，才执行 `hb-host --json go --detach --accept-plan ID`。考试须另行预览和确认。
