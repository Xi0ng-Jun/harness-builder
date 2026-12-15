# 教程 3：完整案例 signoff-bot

[教程 2](/tutorials/hello-world) 里的程序只有一轮对话，题目也是借来的。这一篇走一个更接近真实工作的例子：一个带工具扩展口的自研程序 `signoff-bot`，加上 5 道自己出的芯片签核题。程序和题目都已经写好放在仓库的一个分支上，你只需要拉下来照着做。

- **前提**：已完成[安装和配置](/guide/installation)，装了 `claude-code` 运行包，当前终端里有模型密钥的环境变量。模型服务要支持 Anthropic 的 `/v1/messages` 接口。
- **时间**：动手约 15 分钟；后台优化的上限在配置里设的是 45 分钟。
- **读完能做什么**：照这个样子把自己的程序和自己的题接进来。

## 这个例子里有什么

`signoff-bot` 是一个约 560 行的纯 Python 命令行程序：从标准输入读任务，调用模型，把回答里 `<write_file>` 标记的内容写成文件。它通过 `--config-dir` 加载一个外挂文件夹，里面可以有：

| 文件 | 作用 |
|---|---|
| `system_prompt.txt` | 系统提示词 |
| `config.json` | 是否递归扫描工作目录、每个文件读多少字符、最多几轮 |
| `plugin.py`（可选） | 三个钩子：`build_context` 自定义怎么把输入文件拼进提示词；`get_tools` 给模型提供工具；`post_check` 在写完文件后检查结果，不合格就让模型重做 |

5 道题都是“读 `/work` 下的报表，按规则算出结论，写成 `/work/signoff.json`”：

| 划分 | 题号 | 内容 |
|---|---|---|
| 练习 | `timing-slack-audit` | 三个工艺角的时序报告，`ns` 和 `ps` 混用，找出违例路径 |
| 练习 | `power-rail-budget` | 各模块功耗表，`mW` 和 `uW` 混用，带温度折算 |
| 练习 | `drc-waiver-triage` | DRC 违例日志对照豁免清单，区分已豁免、过期和未豁免 |
| 考试 | `ir-drop-hotspot-exam` | 多个电源域的压降，`V` 和 `mV` 混用 |
| 考试 | `clock-skew-matrix-exam` | 多个模式下的时钟偏斜 |

初始外挂在这些题上做不好，原因有两个，而且都在外挂里，不用改程序本身：

- `config.json` 里 `scan_recursive` 是 `false`，程序只看工作目录顶层的文件，而报表都在子文件夹里（`corners/`、`blocks/`、`reports/`），模型根本看不到数据。
- 没有 `plugin.py`。程序只在外挂提供了工具或 `post_check` 时才进行多轮对话，否则只有一轮；模型既没有工具做单位换算，写错了也没有机会改。

这正是开发 agent 应该发现并改掉的东西。

## 1. 拉取材料

```sh
mkdir -p ~/hb-signoff-demo && cd ~/hb-signoff-demo
git clone --depth 1 -b demo/signoff-dogfood https://github.com/Xi0ng-Jun/harness-builder.git kit
ls kit
```

```text
WALKTHROUGH.md  cases  signoff-bot-adapter  signoff-bot-runtime
```

| 文件夹 | 内容 |
|---|---|
| `signoff-bot-runtime/` | 程序本身：`bin/signoff-bot` 和 `lib/signoff_bot.py` |
| `signoff-bot-adapter/` | 接入文件夹：`product.json`、`launch.py`、初始外挂 `harness/` |
| `cases/tasks/` | 5 道题 |
| `cases/samples/` | 每道题一份“格式对、内容错”的答案，用来检验判卷 |
| `cases/project.toml.template` | 项目配置模板 |

接入文件夹的结构和教程 2 相同。值得看一眼的差别在 `product.json`：它声明了一个可以在 `project.toml` 里固定的设置。

```json
{
  "name": "signoff-bot",
  "launcher": "launch.py",
  "harness": "harness",
  "api": "messages",
  "version_command": ["/opt/hb/product/bin/signoff-bot", "--version"],
  "settings": {
    "max_output_tokens": {
      "type": "positive_integer",
      "request_path": "max_tokens"
    }
  }
}
```

`request_path` 的意思是：这个设置对应模型请求里的 `max_tokens` 字段。`hb-host` 会检查每次请求里这个字段是不是你在 `project.toml` 里定的值，外挂偷偷改了的运行会被判无效。

## 2. 登记产品

在 `~/.config/harness-builder/site.toml` 末尾加一节，路径换成你的实际位置：

```toml
[products.signoff-bot]
path    = "/home/you/hb-signoff-demo/kit/signoff-bot-runtime"
adapter = "/home/you/hb-signoff-demo/kit/signoff-bot-adapter"
```

```sh
hb-host doctor
```

输出里应该有 `ok  product signoff-bot (...)`。

## 3. 建项目，放进题目

```sh
cd ~/hb-signoff-demo
hb-host new signoff-proj && cd signoff-proj
rm -rf tasks && cp -r ../kit/cases/tasks ./tasks
cp -r ../kit/cases/samples ./samples
cp ../kit/cases/project.toml.template ./project.toml
sed -i 's/<MODEL>/你的模型名/g' project.toml
```

现在的 `project.toml` 里，和教程 1、2 不同的地方是这些：

```toml
[tasks]
path = "tasks"
practice = ["timing-slack-audit", "power-rail-budget", "drc-waiver-triage"]
exam = ["ir-drop-hotspot-exam", "clock-skew-matrix-exam"]

[solver]
product = "signoff-bot"
hours_per_task = 0.25                      # 每道题最多 15 分钟
settings = { max_output_tokens = 4096 }    # 对应 product.json 里声明的设置

[developer]
hours = 0.75                               # 开发最多 45 分钟
requests = 200

[limits]
run_budget = { requests = 10 }             # 每次做题最多 10 次模型请求

[exam]
without_model = true                       # 加一组不许调用模型的对照
```

注意 `samples/` 放在项目根目录，不在 `tasks/` 里，也不在 `materials/` 里。`materials/` 里的东西开发 agent 都能看到，错误答案放进去等于提示了答案的结构。

## 4. 检查题目

```sh
hb-host doctor --model
hb-host tasks check
```

```text
ok       practice  timing-slack-audit
ok       practice  power-rail-budget
ok       practice  drc-waiver-triage
ok       exam      ir-drop-hotspot-exam
ok       exam      clock-skew-matrix-exam
5 tasks, 0 with problems
```

然后组装，并在容器里把一道题真跑一遍。这一步不调用模型：

```sh
hb-host setup
hb-host tasks check --run timing-slack-audit --wrong samples/timing-slack-audit-wrong
```

```text
ok       practice  timing-slack-audit  reference 1  nop 0  replay 1  wrong 0  product ok
1 tasks, 0 with problems; details in /home/you/hb-signoff-demo/signoff-proj/task-check/<时间>
```

五项的意思：

| 项 | 做了什么 | 这里的结果说明 |
|---|---|---|
| `reference 1` | 运行出题人的参考解并判卷 | 参考解能得满分，题目是可解的 |
| `nop 0` | 什么都不做就判卷 | 空交卷得 0 分，判卷不会白给分 |
| `replay 1` | 把参考解的交卷文件放进全新容器重判 | 分数不变，判卷只依赖交卷文件 |
| `wrong 0` | 判 `samples/` 里那份错误答案 | 格式对但内容错的答案得 0 分，判卷确实在检查内容 |
| `product ok` | 在题目容器里执行 `signoff-bot --version` | 程序能在这道题的环境里启动 |

不带题号运行 `hb-host tasks check --run` 会把 5 道题都跑一遍（没有 `wrong` 那一项）。自己出题时，这几项各自失败意味着什么，见[准备题目](/modules/tasks#check-failed)。

## 5. 运行

先固定站点和各任务的镜像摘要，执行 `hb-host plan --test`。使用已有交卷时，在 `[evaluation.checks.题号]` 里提供 `reference` 目录和 `score`。验题通过、用户确认后运行 `hb-host go --detach`，用 `hb-host results` 取回交付物。下面的考试例子仅在另行核对 `hb-host plan --exam` 并获授权时执行。

```sh
hb-host go --exam --detach
hb-host status
```

按设计，开发 agent 读了 `MANIFEST.md` 和原始外挂在三道练习题上的失败日志之后，会做这样几件事：把 `scan_recursive` 改成 `true`；写一个 `plugin.py`，提供一个执行 Python 的工具用来做单位换算和解析报表，并用 `post_check` 检查 `signoff.json` 的字段；在练习题上试跑确认后交付。它具体怎么改，取决于你用的模型。

结束后（`hb-host status` 第一行是 `in use: no`）：

```sh
hb-host report
hb-host view --out signoff-view.html
```

报告开头的对比表形如下面这样，数字是示意：

```text
| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | ir-drop-hotspot-exam | clock-skew-matrix-exam | 耗时 | 请求数 | Token |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| delivered | v3 | 允许 | 1.0 | +1.0 | 1.0 | 1.0 | 26.2s | 6 | 14820 |
| baseline | v0 | 允许 | 0.0 | — | 0.0 | 0.0 | 7.4s | 2 | 3190 |
| delivered-without-model | v3 | 禁用 | 0.0 | 0 | 0.0 | 0.0 | 2.1s | 0 | 0 |
```

读这张表时看三件事：

- `delivered` 比 `baseline` 高多少。这是在开发 agent 没见过的两道题上的差距。
- `delivered-without-model` 是不是接近 0。如果它也很高，说明外挂是靠写死的脚本得分，而不是让模型做得更好。
- 交付版多花了多少请求和 token。分数提高通常伴随着花费增加，是否划算由你判断。

## 6. 把外挂用回自己的程序

```sh
hb-host export ./exported-signoff-harness
```

`exported-signoff-harness/harness/` 里是改好的 `config.json`、`system_prompt.txt` 和新增的 `plugin.py`。在生产环境里，把 `signoff-bot` 的 `--config-dir` 指向这个文件夹即可，不用改调用方式。

想在这个结果上再优化一轮（换模型、加材料、加新题），新建一个项目，在它的 `project.toml` 里写：

```toml
[solver]
harness = "../signoff-proj/exported-signoff-harness/harness"
```

## 照这个例子接入你自己的程序

1. 确认程序满足教程 2 里的三点：题面从标准输入读、请求模型不走代理、支持 `--version`。
2. 想清楚哪些东西应该放进外挂。只有外挂里的东西开发 agent 才能改：提示词、配置、可插拔的工具和检查脚本适合放进去；程序主体不适合。
3. 在 `MANIFEST.md` 里写清楚每个文件的作用和可改范围，尤其是扩展口的函数签名。开发 agent 对你的程序的全部了解都来自这份文件和运行日志。
4. 出题时，每道题准备一份错误答案，用 `--wrong` 检验判卷。

相关细节：[接入产品](/modules/products)、[准备题目](/modules/tasks)。
