# 教程 1：跑通示例项目

已有业务程序请直接[接入程序](./connect)，不要先创建模板。这里的 `tiny` 演示的是使用 DSH 和 Claude Code 两种内置产品的 Harbor 流程。

## 第一次使用

完成[安装和配置](/guide/installation)的环境和 CLI 安装后，在空目录运行 `hb-host prepare`，查看实际站点和运行包。新机器确认允许联网后运行 `hb-host prepare --install`。若已有 `dsh/` 和 `claude-code/` 且想隔离旧站点，改用 `hb-host prepare --local --runtime-dir /path/to/runtimes --apply`。已有可用站点就跳过这一步。

```sh
hb-host init --example tiny --model MODEL
hb-host plan --test
```

把 `MODEL` 换成模型服务里的名称，两端共用。不同模型加 `--developer-model NAME`。默认方法 `default`，也可在 `init` 时加 `--method research-v1` 或 [`--method research-v2`](/modules/optimization#research-v2)。切换方法不会取消示例的时间和请求上限。不需要改 Dockerfile、执行 `setup` 或再次建子目录。

`plan --test` 可能构建镜像，但不调用模型。检查两题各自的 `reference 1.0`、`nop 0.0`、`replay 1.0` 和 `product ok`。只想验证判卷和程序启动，就停在这里。想在公开题上付费试一次，可以用 `hb-host try example-practice`，它不启动开发，也不替代正式基线。

## 授权运行

确认模型环境变量、题目划分和预算，再执行：

```sh
hb-host go --detach
hb-host status
hb-host results
```

交互确认后才开始访问模型。开发最多 5 分钟或 40 次请求；每次做题最多 3 分钟或 10 次请求。准备镜像、接入检查、基线、判卷、交付另计，没有整轮 10 分钟的保证。小预算可能用尽而未交付。`results` 显示交付路径时可取回 `harness/`；未提名不会把最后一个版本当成交付。另行查看 `hb-host plan --exam` 并授权 `hb-host go --exam --detach` 后才开考。

::: details 旧版 new 模板和分步操作参考（不要接在上述命令后执行）

旧模板使用不同预算。使用当前版的正式执行门槛时须先固定站点开发镜像摘要并通过 `plan --test`；旧安装生成的题目 Dockerfile 也要固定 `FROM` 摘要。以下历史运行耗时和请求数不对应新版 tiny。

用自带的两道示例题把整个流程走一遍：建项目、检查、后台自动优化、考试、看报告、导出外挂。不需要写代码。

- **前提**：已完成[安装和配置](/guide/installation)，`hb-host doctor --model <模型名>` 全部是 `ok`，装了 `dsh` 和 `claude-code` 两个运行包，当前终端里有模型密钥的环境变量。
- **时间**：你动手的部分约 10 分钟。后台优化在我们的服务器实测里跑了约 1 小时，这段时间不用人管。
- **花费**：那次实测一共约 250 次模型请求、2000 万 token，几乎都花在开发 agent 上。

两道示例题只是为了走通流程：练习题是“17 加 8，结果写进 `/work/answer`”，考试题是“三个单词按字母排序”。分数高低不说明外挂好坏。

## 1. 建项目

```sh
hb-host new demo --example tiny
cd demo
```

```text
project: /home/you/demo
site:    /home/you/.config/harness-builder/site.toml (found; the project uses it)
next:    cd demo; fill in project.toml, then run hb-host doctor and hb-host setup
```

得到的文件夹：

```text
demo/
├── project.toml        这次实验的全部选择
├── materials/          给开发 agent 的参考资料，现在是空的
├── README.md
└── tasks/
    ├── example-practice/   练习题
    └── example-exam/       考试题
```

如果第二行写的是 `(a template: fill it in; ...)`，说明没找到站点文件，命令在项目里另写了一份模板。回到[安装和配置](/guide/installation)第 4 步把站点文件放好，再删掉项目里这份。

## 2. 填模型名，调小预算

打开 `project.toml`，改四行。前两行必须改，后两行是把开发阶段的上限从模板默认的 24 小时、6000 次请求调到适合试跑的大小。

```toml
[solver]
model = "<做题模型名>"     # 改成你的模型名

[developer]
model = "<开发模型名>"     # 改成你的模型名，可以和上面相同
hours = 1                  # 模板里是 24
requests = 300             # 模板里是 6000
```

其余的值先不动。想用命令改的话：

```sh
sed -i -e 's/<做题模型名>/你的模型名/' -e 's/<开发模型名>/你的模型名/' project.toml
sed -i -e 's/^hours = 24/hours = 1/' -e 's/^requests = 6000/requests = 300/' project.toml
```

## 3. 检查和组装

三条命令，每条几秒到十几秒。

```sh
hb-host tasks check
```

```text
ok       practice  example-practice
ok       exam      example-exam
2 tasks, 0 with problems
```

这一步只读题目文件，检查格式和划分，不启动容器。

```sh
hb-host doctor --model
```

在项目文件夹里运行时，它除了检查机器，还会检查 `project.toml` 和用到的两个产品，并用项目里写的模型名发一次真实请求。每一行都应该是 `ok`；有 `PROBLEM` 的话，冒号后面是原因，对照[安装和配置](/guide/installation#doctor)里的表处理。

```sh
hb-host setup
```

```text
site:     /home/you/.config/harness-builder/site.toml
scenario: /home/you/demo/scenario (new)
state:    /home/you/demo/state
tasks:    1 practice, 1 exam
time:     each run gives the solver at most 7180 s (7200 s - 20 s reserve); 2 of 2 tasks set a
          shorter limit of their own (task.toml [agent] timeout_sec): example-exam 120 s,
          example-practice 120 s
exam:     2 objects (delivered, baseline) x 1 exam tasks x 1 repeats = 2 runs
          with up to 1 reruns of each invalid run: at most 4 runs,
          ...
next:     hb-host check
```

`setup` 把配置和题目组装成 `scenario/`，并告诉你两件值得看一眼的事：

- `time` 一行：每次做题最多给多长时间。这里两道示例题自己把时限定成了 120 秒，所以不会真的等两小时。
- `exam` 一行：考试一共要跑几次。这里是交付版和原版各做一道题，共 2 次。

正式运行前，在 `site.toml` 的开发镜像和两道示例题的 `environment/Dockerfile` 中，把可变标签换成对应的不可变镜像引用 `镜像名@sha256:实际摘要`。摘要由站点维护者核实。只写标签会返回 `IMAGE_NOT_PINNED`。`go` 会自行准备场景，独立阶段命令才需要重新 `setup`。

## 4. 后台运行

先运行 `hb-host plan`，确认允许执行验题程序后运行 `hb-host plan --test`。核对评分规则、样例结果、划分、模型与各阶段上限。默认运行 `hb-host go --detach`，确认后停在交付。用 `hb-host results` 查看可用产物。只有另外同意使用考试题及对应额度时才执行下面的完整示例：

```sh
hb-host plan --exam
hb-host go --exam --detach
```

```text
go:     started in background (pid 31042, target=exam)
log:    /home/you/demo/state/go.log
```

这条命令在后台依次做下面的事，可以关掉终端：

| 阶段 | 做什么 | 大致耗时 |
|---|---|---|
| 接入检查 | 在练习题上真跑一次，确认做题、判卷和隔离正常 | 几分钟（第一次要构建题目镜像） |
| 基线 | 原始外挂 `v0` 做一遍练习题 | 一两分钟 |
| 开发 | 开发 agent 读日志、改外挂、试跑，直到交付 | 实测 58 分钟（上限设的是 1 小时） |
| 交付检查 | 交付的版本在干净环境里试跑一次 | 一两分钟 |
| 考试 | 交付版和原版各做一遍考试题 | 一两分钟 |
| 报告 | 写出报告文件 | 几秒 |

随时可以看进度：

```sh
hb-host status
tail -n 20 state/go.log
```

`status` 第一行 `in use:` 是当前正在做什么；变成 `no` 就是全部结束了。下面摘录了那次实测结束后的输出：

```text
in use:      no
development: 1 session(s), time 58m / 1h 0m, requests 250 / 300
             10 run(s) (1 baseline), 4 invalid, 13 version(s) saved, last designated: v12
delivery:    1 check(s)
  v12: passed
  accepted: v12 (bbdf8918cef5)
exam x0001 (finished):
  delivered: agg=0, counted=1, no_score=0, empty=0
  baseline: agg=0, counted=1, no_score=0, empty=0
```

怎么读：

- `development`：开了 1 次开发会话，用了 58 分钟和 250 次请求。开发 agent 试跑了 10 次，存下 13 个外挂版本（`v0` 到 `v12`），最后提名交付的是 `v12`。`4 invalid` 是 4 次被判为无效的试跑，无效的运行不计分。
- `delivery`：`v12` 通过了交付检查，成为正式交付的版本。
- `exam`：每个对象一行，`agg` 是汇总分。这次交付版和原版在考试题上都是 0 分。只有一道考试题、用的又是一个小模型，这个结果不说明什么；你用自己的模型跑出来的数字会不同。

**如果中途停了**（机器重启、`go.log` 末尾有报错、`in use: no` 但没有 `exam` 那几行）：看 `state/go.log` 最后几行的原因，处理后重新运行同一条 `hb-host go --exam --detach`，已经完成的阶段会跳过。想主动停下来用 `hb-host stop`。

::: warning 考试只能考一次
默认情况下，一个状态文件夹里考试只能进行一次，考过之后不能再继续开发。想先看看开发结果再决定考不考，就去掉 `--exam`：`hb-host go --detach` 会停在交付检查之后，之后再运行 `hb-host go --exam`。
:::

## 5. 看结果

```sh
hb-host report
```

报告开头是一张对比表，后面是逐条明细。同样的内容也写在 `state/report/report.md` 和 `report.json` 里。

```text
## 对比汇总

| 对象 | 版本 | 模型 | 汇总（mean） | 相对基线 | example-exam | 耗时 | 请求数 | Token |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| delivered | v12 | 允许 | 0.0 | 0 | 0.0 | 23.9s | 3 | 38765 |
| baseline | v0 | 允许 | 0.0 | — | 0.0 | 22s | 2 | 17724 |
```

- `delivered` 是交付的版本，`baseline` 是原始外挂。
- “相对基线”是交付版汇总分减去原版汇总分，正数表示提高了。
- 后三列是这个对象做完全部考试题的总耗时、模型请求数和 token 数。

想看每个版本改了什么、每次试跑的分数，生成网页：

```sh
hb-host view
```

它在当前文件夹写出 `hb-view.html`，是一个不依赖网络的单文件。在服务器上生成的话，拷到自己电脑上用浏览器打开，例如 `scp 服务器:~/demo/hb-view.html .`。这个命令只读状态文件夹，后台还在运行时也可以随时生成。

## 6. 导出外挂

```sh
hb-host export ./out
```

输出形如（文件数因外挂而异）：

```text
exported v12 (hash bbdf8918cef5, 4 file(s))
harness: /home/you/demo/out/harness
readme:  /home/you/demo/out/README.md
next:    set [solver] harness in the next project's project.toml, or see README.md
```

`out/harness/` 就是交付的外挂，一个可以随意复制的普通文件夹。`out/README.md` 写着它的版本、哈希、来自哪个产品和模型，以及怎么单独运行它。

:::

## 接下来

- 把自己的程序接进来优化：[教程 2：接入自己的程序](/tutorials/hello-world)。
- 换成自己的题：[准备题目](/modules/tasks)。
- 想一步步手动执行、调预算、加参考资料：[运行优化](/modules/optimization)。
