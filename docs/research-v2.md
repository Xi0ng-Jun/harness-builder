# research-v2

项目的出发点见 [core.md](../core.md)。`research-v2` 探索的是：开发 Agent 在帮做题 Agent 适应一个领域时，能不能也让自己更擅长研究这个领域？

例如，做题 Agent 反复忽略同一种报错。开发 Agent 可以给自己写个工具，从多次练习的执行记录里找出报错出现的位置和当时的操作。它也可以改做题 Agent 看到的提示，让它下次及时发现问题。前一项帮自己研究，后一项才随做题版本交付。

这些都是选择。一次会话也可以完成工作。有没有改源码、用了多少子任务，都不能说明效果。要看做题 Agent 在相同条件下遇到新题时，按用户原先定好的标准表现如何。

## 三种独立的快照

| 目录（开发沙盒中） | 用途 | 选择方式 |
|---|---|---|
| `$HB_WORKSPACE/harness` | 做题 Agent 的交付内容，原版 `v0` | `hb save` 保存；`hb fallback --version vN` 选超时保底；`hb deliver --version vN` 后退出即交付 |
| `$HB_WORKSPACE/researcher` | 开发 Agent 自身，原版 `r0` | `hb researcher save` 保存；`hb researcher use rN` 后退出，不提名交付，下一会话切换到 `rN` |
| `$HB_WORKSPACE/experience` | 选给未来开发者审阅的资料，第一次分享为 `e0` | 自建目录，只放选中的文件，运行 `hb researcher share`；不切换版本、不结束开发、不自动交付 |

`r0` 表示使用原始开发产品，不是做题基线。`researcher/` 可以有 `GUIDE.md`、工具、自定义可执行入口 `start`，在 DSH 上还可以有 `product/` 源码和 `plugins/cordis.patch.json`。`hb-base` 调用原适配器。修改不会热替换当前进程。改版启动失败或未发起模型请求且未选择其他版本时，主控可回到 `r0`；切换、回退都不重置开发预算。研究草稿不会自动进入交付物。

`hb worker --brief FILE --researcher draft` 可以先试草稿。每次调用等一个独立进程返回，开发 Agent 可以自己编程控制并行度、分工和合并。每个子任务有自己的工作目录、HOME、说明、输出和回执，但共享开发沙盒、模型出口、时间和工作区，**不是相互隔离的权限边界**。可以只用一个会话。

初始说明见 [brief.md](../src/harness_builder/methods/research-v2/brief.md)，另有可选的[工程判断示例](../src/harness_builder/methods/research-v2/engineering.md)和[研究工具手册](../src/harness_builder/methods/research-v2/researcher.md)。启动时冻结方法，后续会话接收账本摘要和当前研究版本的指南。`research/progress.md` 是开发 Agent 自己维护的交接记录，不代表已验证事实。

## 这个改动有什么证据？

假设改版在两道练习上都得了满分。原版在第一题判为无效，在第二题得了 0.5。可以说第二题提高了 0.5，不能说两题平均提高了 0.5。要补的证据在原版第一题，重复测试改版并不能填上这个缺口。

`research-v2` 在 `hb save`、`hb run`、`hb run-many` 完成回执、`hb fallback` 和 `hb deliver` 中为非 `v0` 快照附上 `practice_review`，对照为 `v0`。换会话时按当前已保存的工作区、提名和保底版本重新计算，未保存的修改不继承旧成绩。无需多跑一次，也不改变评分、交付门槛或选版权。

- **覆盖**：`practice_total` 是全部练习数，`right_tested` 是候选版有合格完整记录的题数，`common` 才是两边在唯一匹配条件下共同测过的题数。`delta` 先按题分别平均重复运行，再在共同题上计算右减左；无共同题时为 `null`。不同题集上的两个 `delta` 不能直接排名。
- **不确定性**：`single_each` 是两边都只跑过一次的共同题数；`regressions` 表示该题均分下降。`ranges_cross` 表示从两边已有样本中既能找到右高于左，也能找到右低于左的组合，不要求相同随机种子，不是显著性检验。两份列表各显示前五项，超出时另报总数。`missing_scores` 是比较中按用户固定缺分规则计分的次数，不含判无效或中止的运行。
- **缺口**：`gaps` 按题统计缺哪一边、条件不匹配、相同快照或多种配对；`excluded_runs` 按运行统计排除原因。`other_versions_only` 是右侧没有合格记录、但两版之外有合格记录的题数。即使只改了 `MANIFEST.md`，也不会把另一份快照的分数计入当前版本。

`hb compare v3 v7` 可直接换成任意两个保存版。详情给出逐题结果、缺口、排除记录和其他版本的运行编号 `other_version_runs`。用 `hb history --task TASK` 找原始记录，用 `hb diff v3 v7` 检查实际变化。开发 Agent 自己决定哪些不确定性值得继续研究。练习只能帮助做决定，是否更适合新题仍看共同考试。

## 什么观察会改变判断？

开发 Agent 可以在单次 `hb score` 或 `hb run` 上附加 `--expect`，无需单独登记计划。也可以完全不用。比如它认为某项测量偏低是因为读到了旧产物，可以先拿一份重新生成的产物送评。下面假设公开评分文件含有 `measured.signal`，第一次实验确实拿到编号 `s0001`，且后续有了另一种解释：

```bash
hb score p1 sample --expect '{"why":"重新生成后该读数应恢复","metric":"measured.signal","min":10}'
hb run p1 --version v2 --expect '{"why":"新鲜产物仍偏低，修改生成逻辑后才应恢复","metric":"measured.signal","min":10,"revises":"s0001"}'
hb predictions --task p1
```

`why` 说明依据（1 至 500 字符），`min`、`max` 至少给一个有限数值，含端点。省略 `metric` 时预测用户的正式得分；指定时仅查同一个公开评分 JSON 的点分数字键，不能指定文件或执行表达式。预测不改变评分。`revises` 只关联本次开发里已完成的、有预测的 `r…` 或 `s…`，不覆盖旧判断，也不表示两次测量可直接比较。

**同一次测量能区分哪些解释？** 在看到结果前，可用 `alternatives` 给同一指标增加 1 至 4 个有各自理由的区间，允许重叠：

```bash
hb score p1 sample --expect '{"metric":"measured.signal","why":"若是旧产物，重建后会恢复","min":10,"alternatives":[{"why":"若是固定偏差，重建后仍偏低","max":7}]}'
```

有备选时，`prediction.matches` 列出所有相符的编号（主预测为 `0`，备选从 `1` 开始）。`[1]` 表示仅备选相符，`[0,1]` 表示两者都说得通，`[]` 表示都不符，`null` 表示无可用测量。`outcome` 仍只描述主预测。主机报告不附任何一条 `why`。开发者不需要登记预测才能做实验。

预测随启动事件绑定到做题版本及哈希，或送评产物的哈希。`record.prediction` 返回 `met`、`missed` 或 `unknown` 及实测值。缺失或非数值测量、无效运行、评分失败都不能当作反例；仍在运行或中止的实验在查询中也显示为 `unknown`。一个数值符合预期不证明解释成立；单独送评的结果和缩时试跑仍不进入完整做题比较。

`hb predictions` 默认按最近事件返回 20 条，可用 `--offset`、`--limit` 翻页。换会话时只给最近五条的编号、题名和结果；主机报告的 `development.predictions` 列出观测、修正关系及对应的账本序号。原始理由有可能包含本题答案，留在来源实验，**不自动写入经验快照或新任务**。分享时自行提炼适用条件和反例，仍需用户审阅。

**修正后试过这道题吗？** `practice_review.misses_without_rerun` 在有缺口时列出最近五道练习，每题只指向最近一次预测偏离的编号和来源版本（单独送评没有版本）。`hb compare` 列全，检查对象为右侧版本。只有在偏离结果入账之后才启动、使用该快照、完整有效且有正式得分的同题开发试跑，才移除这一提示。事先启动的并行运行、另一版本、缩时、单独送评、交付检查和考试都不算。即使试跑后提示消失，也不代表复现了原测量或解决了问题。没有强制复跑，不改变评分和交付。主机报告有预测和提名时，`development.last_nomination` 按最后一次提名当时的记录重建这一信息，不用后来的结果补写。

## 用在自己的项目里

新建 Harbor 项目时可给 `hb-host init` 加 `--method research-v2`。已有项目在新实验开始前改 `project.toml` 的 `[developer]`，设置 `method = "research-v2"`。不选时仍用 `default`。

**只改方法不会取消模板里已有的请求上限。** 若只限制开发时间，保留 `hours`，删除 `[developer]` 下的 `requests`。单次做题另看 `[limits]` 的 `run_budget`，设为 `{}` 才表示不限制单次请求和 token。用 `hb-host plan` 核对。下面的题数、模型、时限、交付检查和考试安排只属于这次 ALW 实验。

## 换一批任务，过去的经验还有用吗？

开发 Agent 可以只留下一个诊断工具、一段失败记录或一份实验说明，不必先改造自己。`hb researcher list` 列出本实验分享过的快照。相同内容复用编号，之后修改草稿不影响之前的快照。`e0` 是第一次分享，不代表原版或最佳版。

也可以只分享一条带适用条件的观察。比如练习中发现重复使用同一份输入不能区分两种解释：

```bash
hb researcher share --note '输入未变，重复测得同一结果，两种解释仍都成立。' \
  --scope '只检查过固定输入下的重复性' --recheck '改变输入或换环境时' --from s0001 r0003
```

以上命令只生成一份 `GUIDE.md`，不带走 `experience/` 草稿。`--note` 最多 1800 字符，`--scope` 和 `--recheck` 各 500 字符。`--from` 可引用本实验已完成的 1 至 16 个练习 `run`、`score`、`enter` 编号；单独使用时给目录分享注明出处。来源只留在旧实验的 `citations`，不复制原记录、编号或预测理由。引用可包括失败、无效记录，表示可追查，不证明结论成立。

**先审阅，再使用。** 在主机上指定旧实验的状态目录，第二条命令核对账本、元数据和内容，列出每个文件的路径、大小、可执行标记以及快照目录 `directory`：

```bash
hb-host --state "$OLD_STATE" experience
hb-host --state "$OLD_STATE" --json experience e0
```

打开 `directory` 逐项检查，包括脚本。HB 拒绝链接、特殊文件、`.env`、`.git` 和 `__pycache__`，但不能判断正文里有没有凭据、答案或不适用的旧结论。不要把旧工作区、交付版、考试材料或带答案的日志当经验。旧 ALW 实验如果没有 `eN`，可以另选少量已审阅文件放进独立目录；这是人工整理的材料，没有旧实验的分享记录。

在**目标项目**里使用新的状态目录。把 `EXP` 指向审阅过的 `directory` 或独立目录，放在目标场景、公共材料和新状态之外。下例的两对共启动四轮开发，每轮各有一份完整预算。两个批准编号不同，先核对计划再授权，封存后再核对考试对象及运行次数。

```bash
hb-host plan --test
study=(hb-host --state "$PWD/transfer-study" study)
"${study[@]}" plan --experience "$EXP" --pairs 2
"${study[@]}" run --experience "$EXP" --pairs 2 --accept-plan "$PLAN_ID"
"${study[@]}" seal
"${study[@]}" exam --accept-plan "$EXAM_ID"
"${study[@]}" results
```

两边都用 `research-v2`，从相同的 `v0`、`r0` 和新会话开始，模型、权限、预算、公共材料和用户的评分标准相同。只有 `inherited` 额外收到 `$HB_MATERIALS/NNNN-experience/` 只读目录。开发 Agent 自己判断是否使用，HB 不执行其中的入口，不导入旧对话。各对交替先后顺序；开发者能看到资料是否存在，这不是盲测。首次登记不带 `--experience`、`--researcher` 或 `--compare-tool` 仍比较 `default` 和 `research-v1`。

可以用 `hb researcher review 0001-experience --decision adapt --why '输入不同，需要重测' --from s0001` 记录判断。目录名以 `hb status` 为准。选项为 `use`、`adapt`、`set-aside`、`unsure`，`--from` 可省略。`hb researcher list` 显示最近 20 次判断，后续可以修正。主机报告和封存结果的 `experience_reviews` 保留判断与来源，不附私有理由。没有记录不代表没读过，记录采用也不等于实际采用。

计划绑定内容哈希；原生快照还绑定版本和来源账本记录。冻结完成后，续跑可省略 `--experience`，保留原来的 `--pairs`、其他登记参数和批准编号。系统核对冻结副本并跳过已完成的轮次。全部开发结束后才进行共同考试；无人交付时直接查看结果。

- `rounds[].delta`：该轮交付版减去原版在同一批未见题上的得分。
- `transfer.mean_delta`：在完整配对中，继承组减去从头组的平均分差。一起看 `complete_pairs / total_pairs`、逐对 `reason` 和两组 `arms` 的交付率。缺交付或考试不完整不当成零分，也不计入平均分差。
- 这项比较衡量**提供这份资料**的效果。是否阅读、采用了哪一部分，需要另看开发轨迹。脚本驱动的本机测试只验证流程和计分，不证明经验有效，也不验证容器权限隔离。

## 开发者改了自己，值得沿用吗？

`--researcher` 与 `--experience` 互斥。前者会让继承组用一个旧开发版本启动，后者只增加可选资料。选旧实验原生的 `researcher/versions/rN`（非 `r0`），事先审阅所有内容和目标开发产品的兼容性。**这项授权可以在开发容器里执行该版本的入口、插件或源码。** 不能把任意目录、分享笔记 `eN` 或做题版本 `vN` 当开发版本。

```bash
rev="$OLD_STATE/researcher/versions/r2"
study=(hb-host --state "$PWD/researcher-study" study)
"${study[@]}" plan --researcher "$rev" --pairs 2
# 核对来源版本、文件清单、哈希和每轮预算后填写 PLAN_ID。
"${study[@]}" run --researcher "$rev" --pairs 2 --accept-plan "$PLAN_ID"
"${study[@]}" seal
# 有交付时才批准共同考试。
"${study[@]}" exam --accept-plan "$EXAM_ID"
"${study[@]}" results
```

两组仍从同一做题原版开始。`fresh` 的开发者从 `r0` 开始；仅 `inherited` 将所选快照登记为本轮 `r1`。原版本号、哈希和来源账本记录见计划和结果的 `researcher`，不复制旧工作区。冻结后续跑可省略路径，已有切换和回退不会被覆盖。可信原生场景的 `--sandbox local` 只接受一份不可执行的 `GUIDE.md`，没有容器隔离。

看 `rounds[].researcher_sessions` 确认实际发起了哪些会话、请求数、退出码和回退。仅选中但没启动时列表为空；有启动记录也不证明具体插件生效。配对仍按初始分组，回退不导致剔除。若两边没交齐或没有完整可比的交付成绩，分差为 `null`。原版缺成绩时仍可直接比较两个完整交付版，但不能据此计算相对原版的完整提分。

## 单独比较一项开发工具

在可信原生本机场景中，`study plan` 和 `study run` 可选 `--compare-tool NAME --pairs 2 --sandbox local`，与 `--experience`、`--researcher` 互斥。两边都是 `research-v2`，从 `r0`、`v0` 独立开始，第一对先关闭再开放，第二对反过来。`seal` 和 `exam` 仍需 `--sandbox local`，共同考试须单独批准。本机模式没有容器隔离，只适用于可信代码。

开发适配器通过 `product.json` 的 `study_tools` 列表声明支持的名字。关闭组的开发进程收到 `HB_DISABLED_TOOL=NAME`，开放组不设置。HB 在 `dev_session_started.disabled_tool` 记录派发条件，并在封存时核对；实际控制由适配器完成。比较的是工具是否可用，开放组未调用也不剔除。

读 `tool_effect.mean_delta`（完整配对中开放减关闭），同时看 `complete_pairs / total_pairs`、逐对 `reason`、`arms` 的交付率和成本。未交付、未完成或缺有效考试不补零；没有完整配对时均差为 `null`。交付版相对原版的 `rounds[].delta` 不能替代组间差。派发记录不能证明适配器实现正确或开发者采用了某项信息，还要核对实际视图与决策。开发者也可能自行完成等价实验。

## 观察成组实验

只需指定实验状态目录。下面两条命令都不调用模型，不需要原来的项目、场景路径或 API 配置。

```bash
hb-host --state "$PWD/researcher-study" study status
hb-host --state "$PWD/researcher-study" --json study results
```

`status` 可在运行中或只读归档上查询。它校验父子账本，不占用实验写锁。`busy` 表示采样时有进程持有实验锁；阶段是最近记录，不是进程存活保证。`Launched` 是实际启动过的开发版本，`Selected` 是最后选中版本，`Solver` 是本轮交付的做题版本。`Requests` 和 `Seconds` 为已结算的开发请求及会话时间，不含接入、基线、考试；超时会另列进程时间和含收尾的会话时间。有在途请求时用量可能不完整。练习基线提示只比较首次重复的最终有效分数，不判断答卷或轨迹是否相同。

若已结束的开发会话明确记录了零请求且没有在途请求，`status` 会列出 `no_request_sessions`，文本输出指向对应的 `agent.stderr`。这条提示单独看开发者调用，不会被试跑请求掩盖。先检查启动、运行环境和日志，不能据此推断开发者采取了什么策略。

考试进度按题目、版本、重复次数组成的槽位计算。重试耗尽也算结束，不等于有有效成绩。`status` 不在考试过程中显示部分成绩。`results` 用于封存后在空闲时读完整报告，需可写的实验锁和保存的冻结场景。原版缺考时以 `rounds[].delta = null` 为准，不能把比较表带星号的估算解释为完整提分。

## 原 ALW 实验专用入口

在独立 Git 检出里运行。仅适用于保有原始 ALW checkout、DSH 镜像、Harbor、原实验和模型服务环境变量 `ANTHROPIC_BASE_URL`、`ANTHROPIC_AUTH_TOKEN` 的 Linux 服务器。使用 `HB_LAB/.venv/bin/python`，不改全局安装和站点配置。

```bash
export HB_LAB="$HOME/hb-trial-e25f997.Lub55f"
v2=(bash "$PWD/tools/alw_v2.sh")
"${v2[@]}" start
```

默认从 `/localdata/$(id -un)/hb-alw-dsh-formal-01` 校验并导入 12 题的原始 DSH v0 有效记录。路径不同时设置 `HB_V2_BASELINE`。默认新目录为 `/localdata/$(id -un)/hb-alw-research-<10位提交号>`，可用 `HB_V2_RUN` 指定另一个空缺路径。准备程序校验历史账本、评分回执、任务划分、模型和镜像，不继承以前的开发工作区。已有目录不会覆盖。

请用有 Docker 权限的普通用户启动。旧做题镜像里的 DSH 文件可能只有镜像内的 root 能读。`start` 从本地固定镜像离线派生一个 `hb-alw-dev` 开发镜像，只补齐 `/opt/hb-dsh` 必需的读取和执行权限，不改原镜像、标签或宿主文件。预检和正式开发使用同一新镜像 ID 和当前 UID:GID；做题仍用原镜像。实验和续跑期间保留开发镜像。

看到 `Developer: DSH 0.2.2-rc.3 headless OK` 表示版本和 headless 入口已通过离线检查，尚未调用模型或开始计时。若此阶段报 `Cannot prepare ALW` 且目标目录尚未创建，修正后再次 `start`；已有实验目录时先查 `status`。

启动时确认一次 `go --exam --detach` 的计划。先复核固定判分样例，再在后台做接入检查（含一次实际练习题运行），不重跑整组基线。确认后无需再次批准开考。

- 开发和做题均为 DSH、原 DeepSeek V4.1 Flash 部署、`max`。开发共 20 小时，可提前结束。HB 不设请求数或 token 用量上限，模型服务自身限制仍生效。单题运行上限 11700 秒，最多 4 个并行做题运行。接入、交付、考试不计入 20 小时。
- 交付只核对所选版本哈希、可执行的 `start` 和非空的 `MANIFEST.md`，不试跑、不设分数线。开发超时优先使用已提交的正式提名，否则使用开发 Agent 明确选择的保底版。没有可用选择就停止，不猜测最新版。手动停止不视为超时交付。
- 只把冻结的做题版本用于剩余 28 题（原考试 14 题和预留 14 题），每题一次。按原规则，仅无效运行可重试一次。考试开始后不能再开发。

这次实验能测出交付版在 28 道新题上的成绩。原版的 12 道练习题是另一批题，不能用两批题的分差判断是否提分。要算提升，还需要原版在同一批 28 题、相同条件下的成绩。

```bash
"${v2[@]}" status    # 当前会话、剩余时间、研究版本、保底版、考试进度
"${v2[@]}" log       # 主流程最近日志
"${v2[@]}" results   # 成绩与交付路径
"${v2[@]}" verify    # 账本、版本和导入记录
```

中断后在同一检出和相同路径使用 `resume`，不要再次 `start`。主会话记录在 `state/sessions/`，研究快照在 `state/researcher/versions/`，子任务的 `request.json`、`receipt.json` 和可选 `result.md` 在 `state/workspace/research/workers/`。检查 `state/ledger/ledger.jsonl` 的 `researcher_selected` 和 `dev_session_started` 可以区分“选过”和“实际启动过”。仅有草稿或快照不代表被采用。交付目录在 `output/`，最终逐题报告在 `state/report/report.md`。
