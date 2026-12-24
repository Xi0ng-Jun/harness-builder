# 参与 Harness Builder 开发

想把自己的数据或程序接进来？先看[项目接入](website/tutorials/connect.md)，通常不用改 Go 代码。本页给要改 `hb-host` 的开发者。

## 跑一次最小实验

在 Linux x86_64 或 WSL2 中使用 Go 1.24+，从仓库根目录执行：

```sh
CGO_ENABLED=0 GOAMD64=v1 go build -trimpath -o dist-release/hb-host .
./dist-release/hb-host system
CGO_ENABLED=0 go test -count=1 -run '^TestNativeOptimization$' .
```

这个[集成测试](standalone_test.go)用本地模拟服务跑优化流程，不需要商业模型密钥。想看真实文件布局，按 [README](README.md) 创建工单示例，比较 `connect` 前后的 `project.toml` 和验题结果。项目为什么区分开发和做题两种角色，见[核心理念](core.md)。

## 从哪里读代码

以工单为例：`connect` 记录哪份提示词可改，`plan --test` 用已知答案检查评分。用户确认计划并通过接入检查后，开发 Agent 直接试验不同版本，按需试跑原版。只有显式指定 `--until baseline` 才预跑整套练习。结果来自保存的运行记录，不采用 Agent 自报的成绩。

| 要改什么 | 入口 | 需要守住的行为 |
| --- | --- | --- |
| 命令、交互、项目发现 | [main.go](main.go)、[connect_text.go](connect_text.go)、[internal/project](internal/project) | 预览不启动实验，不覆盖已有配置 |
| 评分和验题 | [internal/worker](internal/worker)、[internal/qualification](internal/qualification) | 按事先约定的分数区分缺交、答案错误与判卷失败 |
| 计划与授权 | [internal/plan](internal/plan)、[standalone.go](standalone.go) | 输入、预算或范围变更后重新授权 |
| 模型调用和 Agent | [internal/gateway](internal/gateway)、[internal/portable](internal/portable)、[internal/products](internal/products) | 请求计入对应预算，项目不保存上游密钥 |
| 运行、恢复和交付 | [launch.go](launch.go)、[internal/experiment](internal/experiment)、[internal/ledger](internal/ledger) | 恢复时沿用剩余预算，导出已验收版本 |
| 对照研究与判卷 | [study.go](study.go)、[exam.go](exam.go)、[internal/examserver](internal/examserver) | 保持比较条件一致，区分同账号测试与独立判卷 |

Go 是主实现。`src/harness_builder/` 和 `tests/` 保留 Python 行为对照，部分示例还由 `main.go` 直接嵌入二进制。改示例后要重新编译。历史版本见 [Python 归档](https://github.com/Xi0ng-Jun/harness-builder/tree/8b9c05f)。

## 提交前检查

为改动补一个能复现问题的测试。涉及审批、预算、恢复或交付时，也测拒绝路径。提交说明写清用户能看到的变化、复现命令和未验证的环境。

```sh
CGO_ENABLED=0 GOAMD64=v1 go test -count=1 ./...
CGO_ENABLED=0 go vet ./...
git diff --check
```

发布前另看[服务器验收](docs/server-acceptance.md)。需要比较性能时，用 Python 运行 `tools/bench_compare.py`，通过 `--ref-repo` 指定参考版本的目录。

## 文档放哪里

| 读者的问题 | 维护位置 |
| --- | --- |
| 这个工具适不适合我？ | `README.md`，一个真实示例和阅读入口 |
| 怎么操作，怎么判断成功？ | `website/`，用户指南与命令参考；在 `website/` 下用 Node.js 24 运行 `npm ci` 和 `npm run docs:build` |
| 为什么这么设计，如何验证？ | `core.md`、本页和 [docs/](docs/README.md) 中可复用的技术说明 |
| 这次工作还剩什么、某台机器跑了什么？ | 本地 `docs/field-notes/`，不提交交接单、临时方案、原始日志或单机报告 |

用公开样本写示例，直接给出操作、输出和用法。费用和权限提示放在相关命令旁，详细的边界条件写进测试。
