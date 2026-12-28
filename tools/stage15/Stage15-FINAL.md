# Stage 1.5 定稿 v1 | 冻结交付物的同期配对复测

这份文件取代此前聊天中所有冲突的方案。交给服务器端执行者。研究设计已定；以下是启动前的实现与验收要求，不是说当前 CLI 已能直接跑。未经用户授权不调用付费模型。

## 问题与结论

在 CVDP Agentic OSS 原有 68 道留出题、同后端、同一时段、相同 600s 预算、共享并发上限 4 下，冻结的 DSH 开发成果相对于各自原厂版本，能否提高首次运行交付有效且通过 v2 验证的概率？分别检验 DSH（2A−1A）和 Claude Code（3A−1C），不平均掩盖差异。本次只比较四个指定版本在这次运行条件下的表现；不是全新盲测，不检验故障恢复机制、网关归因、重新开发的可重复性或 Heavy 迁移。

正式统计只取每个位置的第一次完整实验尝试；每臂固定 204 个位置。成功 = invalid.verdict 为 valid 且 v2 score=1；其余可归类的已运行尝试计 0。模型请求的内部重试是 harness 的行为，保留不改。valid 且 score=1 的提前结束仍计 1。不得因高错误率、题目困难或有利/不利结果筛样。网关错误率只做运行诊断，不作为匹配、剔除、补跑或认定成因的指标。

两个差值均用 204 对中的净胜次数 / 204，以百分点报告；按题目所属的 47 个 IP 家族有放回抽 47 簇，携带全部重复和两臂结果，按所抽题目次数加权，20,000 次，种子 20261228。两项同时看，每项使用 97.5% 双侧百分位区间（Bonferroni，目标联合覆盖约 95%）。这是对题族差异的近似不确定性描述，不覆盖换日、换模型或重新开发的波动。下界 >0：支持改善；上界 <0：支持退步；其余：未定，不称为相同。两项都改善才称两种 solver 都复现；只一项改善只报告该项，另一项按单项结果写；均未改善则不声称复现。未定是允许的最终结论，不据此追加轮数。旧成绩不参与判定。

## 锁定输入

- 基础代码 55192a2010647a271113f3042e53ecaca746a88f。普通组 cvdp-agentic-oss，使用本目录 stage15-pairs.csv；SHA-256 080e204e3775a1927907dd373a2748327441138e0eaad618790df524caecc294。每轮每池 68 个配对块、各臂先发 34 次。两个池按各自 position 并行推进，不能将 CSV 从上到下当串行队列。
- 从原服务器账本取完整 64 位 harness hash，按 hb-host 原哈希规则核对实际载入版本；本地档案前缀 1A dabd6037dc1fcbe、2A cbfb1d28b10e511、1C df9e936a1456bb8、3A 4bc0104fc8f2a9e。不要用当前默认 v0 替换。无开发、无调整。使用独立新 exp-root、state-root、cvdp-data-root；旧目录只读。
- 模型路由 ExternalAPI-Physical-Design-deepseek-v4-1-flash-volcengine-public，回报 deepseek-v4-1-flash-261017，effort=max。Solver 600 秒，外层 660 秒，评分 180 秒；每 solver、verifier 各 2 CPU、4g。固定相同上游配额规则及原两种客户端各自镜像，记录镜像 ID、host 二进制、容器入口、场景、评分器、运行器及四臂完整哈希。四臂使用同一 v2 普通组评分器；对 68 题检查实际 plan_schema=2、服务顺序与数据集一致、cwd=/code/rundir；不混旧评分。

## 实现与开跑门槛

当前 tools/cvdp_matrix.py 没有该调度器，四个批量 launch 或 queue-weekend 不等价。执行端须先补配对调度，使用同一 hb-host run/score/invalid 路径；每次仅调度计划中的一个任务、一次、parallel_runs=1、invalid_reruns=0。不得把整份 exam 交给四个独立 baseline 自动推进。用独立 state 或唯一目录隔离运行；维护持久化的 pair_id + arm 状态，恢复不得重复提交已运行的位置。

1. 零模型检查：在仓库根目录执行 python3.12 -B <方案目录>/stage15.py check。验证上述哈希、评分计划、原 reference=1/wrong=0/empty=0。模拟调度全部 408 对，注入中断、单侧 invalid，确认无漏项、无重复、无自动重试；模拟输出必须能被 analyze 验收。不得用演练结果替代正式结果。
2. 最小真实冒烟：只在练习题 dual_port_memory_0001 和 _0004 上分别跑 DSH、Claude 一对，共 4 次，在独立目录并发。不是默认含开发的 smoke。两对均要求实际启动差 ≤5 秒、实际回报模型和 effort 正确、每臂至少 1 次成功响应、能完成评分和 invalid 判定、网关日志与收据可关联、产物可取回。不要以是否答对决定放行。服务器端输出包括排程哈希、四臂哈希、实测启动差、状态路径、实际启动和恢复命令的验收记录。未通过不得启动正式实验。
3. 正式运行：两个固定池分别同时申请两个位置，按 first/second 顺序连续异步启动，不等先发者结束。以容器内 run.json 的 started_unix 衡量启动差；双方结束、评分和收据落盘才释放本池。两池当轮均完成才进入下一轮。每轮仅检查完整性；不得按成绩早停、增补、改配置。历史耗时按此调度、不含补跑约 25 小时，预留 30 小时，时间不是终止条件。
4. 存档每次原始提交、判分日志、metrics、record、usage、run.json、ledger、model-requests.jsonl；按 pair_id + arm + 唯一 run_uid 关联。日志限本机脱敏保存。必需诊断只有启动/结束时间、模型身份及请求数/成功数/错误数、invalid/退出原因，无需额外开发 TTFT 或全链路追踪。
5. 已启动且可判的请求失败、429、超时、in-flight、invalid 按原判定计分，不因失败重开。启动差 >5 秒立即暂停新派发并检查，保留原对；任一池超过 10 对 >5 秒，或任一对 >30 秒，停止并标记协议未达标。主机崩溃、计划任务未发车、缺原始记录、评分基础设施不可用、错误版本或模型漂移不能算 solver 答错，立即暂停。尚未发车的整对可恢复；已保存提交仅缺评分时只重判原提交，保留原始证据。已启动但无法恢复证据或只有一侧启动且不能满足时差时，不补替、不删除，报告未完成。程序退出不等于实验成功。

## 结果交接

在仓库根目录 python3.12 -B <方案目录>/stage15.py analyze FIRST.jsonl。脚本负责排程与结构、时序、哈希前缀及统计核查，不替代服务器原件、模型回执和启动前核验。FIRST.jsonl 仅含正式 816 行，每行一个 JSON 对象。必填字段：

- pair_id、task 和小写 arm 取自 CSV；run_uid 全局唯一；attempt=1；harness_hash 为实测完整哈希；agent_seconds=600 指配置预算；effort=max；plan_schema=2；infra_ok 为布尔值，须经宿主及评分完整性核验，不能无条件写 true。
- started_unix 为实际 agent 启动秒，finished_unix 为本次评分与记录最终落盘秒，保留小数；model 为实际响应模型，零成功且 invalid 时可为 null；admitted、errors、successful_responses 为 usage.inference 下的 admitted、upstream_errors、successful_responses；verdict 为 valid/invalid，score 为 0/1 或 invalid 无分时 null。
- 最终报告每臂 x/204、各对胜/负/平、净提升及区间；附 invalid 数、请求错误数/分母、启动时差、缺失和中断说明。不得将旧成绩、练习冒烟或重判重复行混入。historical 子命令仅演练旧账本，旧首试通过数依次 1A 76、2A 130、1C 99、3A 132，不是新结果。
