# 命令速查

在项目目录执行。`hb-host --help` 列出入口，`hb-host guide` 给操作 Agent 阅读。下面按目的列常用命令，`ID` 和 `NUMBER` 需要替换。

## 查看和配置

| 目的 | 命令 | 影响 |
| --- | --- | --- |
| 检查程序与系统 | `hb-host system` | 只读 |
| 查看项目线索 | `hb-host --json start` | 不请求模型；`--discover` 扩大搜索范围 |
| 创建站点 | `hb-host prepare --local --apply --model NAME` | 生成 `site.toml` |
| 检查本地配置 | `hb-host doctor` | 加 `--model NAME` 才发探测请求 |
| 从评分说明起草 | `hb-host init --rule grading/rules.md` | 创建草稿，不能直接启动 |
| 接入内置 Agent | `hb-host connect --agent portable` | 默认预览，加 `--apply` 创建配置 |
| 查看题目 | `hb-host tasks list` | 可用 `tasks new ID --tasks cases` 新建题目骨架 |
| 检查计划 | `hb-host plan` | 加 `--test` 执行本地验题 |

## 执行与用量

下面的命令用于预览。实际执行时，给可信项目的命令加上 `HB_TRUSTED_NATIVE=1`，用 `--accept-plan` 批准本次用量。

| 目的 | 命令 |
| --- | --- |
| 预览一次公开题试跑 | `hb-host --json try D01` |
| 预览整轮 | `hb-host --json optimize --time-limit 30m` |
| 带继承资产预览整轮 | `hb-host --json optimize --researcher r1 --experience e0 --skills ./skills --memory-pack ./pack.json` |
| 显式预跑完整练习基线 | `hb-host --json optimize --until baseline` |
| 只开发，不交付 | `hb-host --json optimize --until develop` |
| 恢复原实验 | `hb-host --json optimize --resume NUMBER` |
| 预览独立考试 | `hb-host --json exam --experiment NUMBER` |

确认后在对应命令追加 `--accept-plan ID`，保留预览时选项。试跑会调用模型并记录题目曝光，不要用预留题。`optimize` 默认后台运行；`--foreground` 等待结束。完整示例见[运行优化](../modules/optimization.md)。

## 查记录和取回版本

| 目的 | 命令 |
| --- | --- |
| 实验编号和状态 | `hb-host results --list`、`hb-host status NUMBER` |
| 请求停止 | `hb-host stop NUMBER` |
| 成绩、用量和交付位置 | `hb-host --json results NUMBER` |
| 读取事件摘要 | `hb-host --json events NUMBER --from 0 --limit 100` |
| 核对证据 | `hb-host verify --experiment NUMBER` |
| 报告和网页 | `hb-host report --experiment NUMBER`、`hb-host view --experiment NUMBER --out review.html` |
| 取回已验收版本 | `hb-host export ./out --experiment NUMBER` |
| 导出完整实验档案 | `hb-host archive ./archive --experiment NUMBER` |
| 导出经验记录 | `hb-host experience export ./experience --experiment NUMBER --format jsonl` |
| 导出开发代理配置包 | `hb-host researcher export ./researcher --version rN --experiment NUMBER` |
| 管理与导出技能包 | `hb-host skill list`、`hb-host skill import ./skill-dir`、`hb-host skill export NAME ./out` |
| 汇总当前可导出资产 | `hb-host assets list --experiment NUMBER` |

事件分页将 `next_seq` 传给下一次的 `--from`。`has_more=false` 只表示读到了当前记录的末尾，是否成功以 `results` 为准。交付包、实验档案（加 `--with-artifacts` 连同大体积外部产物导出）与经验记录的目录及字段格式见 `docs/io-contract.md`。

## 重复实验与自动化

默认优化不预跑练习基线。需要复用完整预跑记录时，执行 `hb-host archive-baseline NUMBER`。审阅 `private/baseline`，在 `project.toml` 的 `[evaluation]` 中填入返回的 `baseline_sha256`，预览时核对 `budget.baseline.reused`。条件不符时不要沿用旧基线。

显式场景（`--scenario DIR --state DIR`）中，`plan` 和 `go` 默认也不预跑。整套预跑用 `plan --until baseline` 和 `go --until baseline`，单题用 `plan --task D01` 和 `baseline --task D01`。指定单题交付检查时用 `plan --until deliver --task D01` 预览。执行时使用对应预览的 `--accept-plan ID`。

跨轮次经验、成组比较和服务器验收见[进阶指南](https://github.com/Xi0ng-Jun/harness-builder/blob/main/docs/README.md)。程序化接入的审批规则见[操作 Agent 手册](https://github.com/Xi0ng-Jun/harness-builder/blob/main/skills/hb-operator/SKILL.md)。
