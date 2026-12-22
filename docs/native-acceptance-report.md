# Harness Builder 原生静态 Go 重构最终验收报告

## 1. 交付概要

- **开发分支**：`codex/portable-native`（审查基准 `3e38227`，原版只读参考 `8b9c05f`）
- **核心代码提交**：`fd6e1bf3d4b4dd926e10f623c750241f17`（前序主重构提交 `fd35475`，合计相对 `3e38227` 变更 `97` 个文件，待本报告与 `benchmarks/latest-results.json` 单独文档提交）
- **静态发行归档**：`dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz`（`5,020,786` 字节 ≈ `4.79 MiB`）
- **归档校验文件**：`dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz.sha256`
- **归档 SHA-256**：`7b9d1dfd85870359a75fcac562ce2761086429b3096bbd0bb85cdb3a0ae546d3`
- **二进制属性**：`hb-host`（`12,046,498` 字节，`go1.26.12`，`GOOS=linux`，`GOARCH=amd64`，`GOAMD64=v1`，`CGO_ENABLED=0`，`-trimpath=true`）
  - 归档内容仅含：`hb-host`（`0755`）、`GO-LICENSE`、`GO-TOML-LICENSE`
  - `readelf -l`：无 `INTERP`
  - `readelf -d`：`There is no dynamic section in this file.`（无 `NEEDED`，无 `GLIBC_` 符号要求）
- **本机验证环境**：`Linux WIN-G10Q7ADONQU 6.18.33.2-microsoft-standard-WSL2 x86_64`，`glibc 2.39`，`uid=1000(wabiwabi)`，`ext4`，`Intel(R) Core(TM) i7-14650HX`（24 核），内存限制 `1000M`/`1300M`（`MemorySwapMax=0M`）。

### 离线安装与回退命令

```sh
# 校验与脚本安装（普通用户，无需 root，完全离线，不覆盖已有安装）
sha256sum -c dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz.sha256
sh install.sh --archive dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz
# 卸载 / 回退（保留用户文件）
sh install.sh --uninstall
# 或直接解压独立运行（不影响现有安装）
mkdir -p "$HOME/hb-static" && tar -xzf dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz -C "$HOME/hb-static" --strip-components=1
"$HOME/hb-static/hb-host" system
```

---

## 2. 交接单逐项验收（对照 `docs/native-handoff.md`）

| 编号 | 主题 | 状态 | 可验证证据 |
| --- | --- | --- | --- |
| **A1** | 交付防误报（未提名拒绝、静态交付、无效重试、零分通过、破评分/崩溃/超时失败、导出校验） | **已通过** | `internal/plan/scenario*.go`、`internal/experiment/scenario_stages.go`、`legacy_delivery_test.go`（`TestLegacyDeliveryOutcomesAndExport`、`TestLegacyDeliveryStaticAndInvalidRetries`）、`verify_static.py`、`verify_parity.py` |
| **A2** | 独立开发/做题模型、单次与共享预算、恢复不重置计时 | **已通过** | `internal/experiment/scenario_worker.go`、`legacy_budget_test.go`（`TestLegacyModelsBudgetsAndEnterOp`：区分 `models.developer`/`models.solver` 与 upstream、预算硬限、截断日志拒绝恢复、无界拒绝、`hb enter`） |
| **A3** | 基线按 `(task, repeat)` 槽位补缺不重复、开发后拒绝、历史只读 | **已通过** | `legacy_budget_test.go`（`TestLegacyBaselineGapsAndHistoricalReadOnly`）、`verify_static.py` #5（`p1` 后只补 `p2`，重复 `p1` 0 新增请求）、`verify_parity.py`（与 `8b9c05f` 精确同为 6 次调用） |
| **A4** | 预览只读、互斥、分阶段授权绑定、停止结算、统一接入限制 | **已通过** | `legacy.go`、`legacy_cli.go`、`staged_test.go`、`verify_static.py`（29/29 通过）、`target_acceptance.sh`（真实 `stop` + `--resume` 省略新预算并成功交付） |
| **A5** | 原 CLI 对照表、恢复 `setup` 与 `tasks check --run`、旧配置/历史兼容、ALW/ADB 依赖、外部产品说明 | **已通过（EDA 题集阻塞）** | `docs/cli-comparison.md`；`tasks_test.go`、`taskcheck_test.go`（`TestTaskCheck*` 10/10、`TestSetup*` 4/4）；`alw`/`analog-design-bench` 因缺 `SKY130A` PDK 与 `magic`/`netgen`/`ngspice`/`klayout` **明确标记阻塞** |
| **A6** | 实验方法保真与跨引擎行为对账 | **已通过** | `tools/verify_parity.py`（对原版 `8b9c05f` 与 `--ref-repo .` 双模式均 PASS：`paired_tickets_connect`、`table_csv_connect`、`table_jsonl_connect`、`ordinary_connect`、`explicit_scenario_e2e` 精确一致）；`test_native_gateway.py`（116 passed）、`test_native_qualification.py`（40 passed / 137 comparisons）、`test_native_workflow.py`（20 passed） |
| **B1** | 跨账号 OS 盲考隔离测试（禁止空通过） | **未在本机实测（环境阻塞）；门禁逻辑已通过** | `exam_os_isolation_test.go`（未配置 SKIP 并标注 `NOT exercised`、无效账号 FAIL、同账号 FAIL）；`tools/cross_account_exam.sh --bin ... --grader hb_no_such_user_99 --go-test` 实测 `exit=1`；本机仅单账号 `uid=1000` 且 `sudo` 需密码，无法实跑真实双账号 |
| **B2** | 零金丝雀泄漏、同账号默认拒绝、非盲考持续标注 | **已通过** | `exam_leak_test.go`、`exam_e2e_test.go`、`verify_static.py --exam-only`（验证输出、历史、报告含“未隔离（同用户测试，非盲考）”且不含金丝雀） |
| **B3** | 冻结题包全量校验（集合/评分/重复次数/模型/上限/`60` vs `60.0`） | **已通过** | `internal/examserver/validate.go`、`validate_test.go`、`internal/examserver/serve.go`（`normalizeJSONNumbers` 修复 `study exam` `60.0` vs `60` 差异并拒绝 `90.5` vs `90`）、`exam_refusal_test.go` |
| **B4** | 并发交错确定性编号、断线重启续考、`--close`、无模型 0 请求 | **已通过** | `exam_recovery_test.go`（编号稳定、断线重启不重计费、`--close` 对齐服务端、无模型对象 0 请求） |
| **B5** | `optimize --exam` 组合运行与 `study exam` 实跑 | **已通过** | `verify_static.py` `exam_cycle` 已在独立 grant 上实跑 `optimize --exam --foreground`、`optimize` 后单独 `exam` 及 `study exam` |
| **C1** | 从干净提交构建纯静态 ELF 与 CI 一致 | **已通过** | 从 `git archive fd6e1bf` 构建；`.github/workflows/release.yml` 已同步 `GOAMD64=v1`、`go vet`、ELF 检查、`verify_static.py`、`timed_trial_loop.py`、`verify_parity.py`、`target_acceptance.sh` |
| **C2** | 清理旧兼容包构建与过时文档 | **已通过** | `tools/build_native.py` 仅保留静态单文件构建；`README.md`、`docs/native-migration.md`、`docs/server-acceptance.md`、`docs/cli-comparison.md` 全部对齐 |
| **C3** | 无 Docker/Python/Node/Go 受限 PATH 完整运行 | **已通过** | `tools/target_acceptance.sh`（零 `python`/`python3`/`node`/`npm`/`go`/`docker`/`podman`/`harbor`/`curl`/`wget`）与 `zero_libc_check.py`（仅 `/bin/hb-host` 的 chroot rootfs 完整跑通 `tickets-native`） |
| **C4** | 真实 `glibc 2.17` 目标机 / 等价 VM（含旧内核）实测 | **未在本机实测（环境阻塞）** | 本机为 WSL2 `Linux 6.18.33.2` / `glibc 2.39`；已提供 `zero_libc_check.py`（纯静态零 libc chroot PASS）与 `el7_interop_check.py`（静态 `hb-host` 调起 `el7` `ld-2.17.so` 用户程序 PASS），但不能替代真实 CentOS 7 / 3.10 内核目标机 |
| **C5–C6** | 离线解压与 `install.sh` 全路径、`tickets-native` 完整流程、后台存活与恢复、导出复用回退 | **已通过（WSL2 本机）；目标机待实测** | `tools/target_acceptance.sh`（篡改 SHA 拒绝、安装、重复拒绝、卸载保留用户文件、重装、子shell退出后后台存活、`stop`+`--resume`、导出复用回退、纯 POSIX `sh` 显式场景全流程 PASS） |
| **C7** | 远程测试资源 | **未实测（无可用已核实目标机）** | 按交接约定未擅自连接任何未核实远程主机 |
| **D1–D4** | 性能对比（`8b9c05f` vs Go）、原始数据与热点优化 | **已通过** | `tools/bench_compare.py`、`benchmarks/latest-results.json`；完成 `internal/ledger/read.go` `decodeFast` 安全优化并退役 `internal/legacystate.State.Last` O(N^2) 扫描（详见第 3 节） |
| **E1** | `timed_trial` 边界超时确定性 `124/TIME_LIMIT` | **已通过** | `internal/window/window.go`、`internal/experiment/trial.go`、`trial_deadline_test.go`、`tools/timed_trial_loop.py`（**20/20 ok，全部退出 `124/TIME_LIMIT`，0 失败**） |
| **E2–E5** | 回归测试、干净源码全量验收与交付物 | **已通过** | 见第 4 节全量验证统计 |

## 3. 性能实测对比（原版 `8b9c05f` vs 静态 Go `fd6e1bf`）

原始数据：[benchmarks/latest-results.json](../benchmarks/latest-results.json)（同机、同输入、同 `0 ms` 本机回环模拟 HTTP 响应、同 `MemoryMax=1000M` 限制，交替采样）。

| 工作负载 | 样本数 | Go 中位数 (ms) | Python `8b9c05f` 中位数 (ms) | 中位加速比 | Go p95 (ms) | Python p95 (ms) | 峰值 RSS Go / Py (KiB) | 等价性 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `cli_help`（热；冷 Go `3.01` / Py `77.33`） | 30 | `2.90` | `69.50` | **23.97×** | `3.32` | `70.95` | `22,608 / 27,248` | `true` |
| `guide_json`（schema 一致，文案已更新） | 30 | `2.95` | `68.96` | **23.38×** | `3.28` | `74.15` | `23,760 / 27,308` | `true` |
| `connect_scan_tickets`（项目扫描） | 30 | `21.72` | `77.08` | **3.55×** | `23.90` | `79.62` | `23,760 / 30,328` | `true` |
| `results_list_10`（10 条账本） | 30 | `3.17` | `70.18` | **22.14×** | `3.59` | `73.12` | `23,760 / 27,592` | `true` |
| `results_list_50000`（50,000 条全链 SHA-256 校验） | 30 | `41.06` | `550.62` | **13.41×** | `42.04` | `562.34` | `23,760 / 138,640` (**省 5.84×**) | `true` |
| `qualify_1_tasks`（单题离线验题） | 5 | `85.90` | `140.62` | **1.64×** | `87.93` | `141.51` | `24,040 / 27,672` | `true` |
| `qualify_3_tasks`（3 题离线验题） | 5 | `187.81` | `268.77` | **1.43×** | `193.63` | `270.34` | `24,040 / 27,664` | `true` |
| `full_go_e2e_parallel2`（6 次调用，含外部 Python 子进程） | 5 | `1565.60` | `1468.91` | **0.94×** | `1589.37` | `1570.02` | `24,040 / 29,948` | `true` |

**单列 Go 原生指标（原版 `8b9c05f` 无对应命令或需 Docker/Claude Code，不计倍数）**：
- `go_only_version`：`2.67 ms`（p95 `2.96 ms`，n=30）
- `go_only_events_page_5000`（5,000 条全链校验 + 分页）：`7.09 ms`（p95 `7.34 ms`，n=30）
- `go_only_tickets_native_optimize`（内置双 Agent 完整优化交付）：`1229.39 ms`（p95 `1241.04 ms`，n=5）

**主要性能优化收益**：
1. **`internal/ledger/read.go` (`decodeFast`)**：复用 `sha256.New()` 哈希实例与缓冲切片、`bufio.NewReaderSize(256 KiB)` + `ReadSlice('\n')`、零反射后缀解析（保留完整 `json.Valid(data)` 与 SHA-256 哈希链校验，遇转义/非 ASCII/前导零 `seq` 回退 `decode()`，并新增 `TestDecodeFastEdgeCases`）。`results_list_50000` 由优化前 **`178.04 ms`** 降至 **`41.06 ms`**（单次提速 **4.34×**，吞吐 **1,217,730 条/秒**），相对 Python `550.62 ms` 为 **13.41×**。
2. **退役 `internal/legacystate.State.Last`**：消除旧版 `--scenario/--state` 路径中反复全量重扫账本的 O(N²) 开销。
3. **如实说明无提升项**：`full_go_e2e_parallel2` 为 `0.94×`（Go `1565.6 ms` vs Py `1468.9 ms`），因为双方均反复启动相同的外部 Python `run.py`/`score.py`/`bench_dev.py`/`invalid.py` 子进程（耗时由 Python 子进程启动主导），且 Go 每次写入均执行完整哈希链校验与 `fsync` 落盘；峰值内存 Go 仍低 `20%`（`24.0 MiB` vs `29.9 MiB`）。

---

## 4. 干净源码（`git archive fd6e1bf`）全量验证统计

| 验证项目 | 命令 / 脚本 | 结果 | 耗时 / 统计 |
| --- | --- | --- | --- |
| 静态 ELF 审计 | `build_native.py --static`、`sha256sum -c`、`readelf -l -d` | **PASS** | `12,046,498 B` ELF / `5,020,786 B` tar.gz，无 `INTERP`、无动态段 |
| 全量 Go 单元测试 | `CGO_ENABLED=0 GOAMD64=v1 go test -p 1 -count=1 ./...` | **PASS** | 25/25 含测试包通过，0 失败（首轮 `fd35475` 暴露 2 个陈旧根包测试，于 `fd6e1bf` 修复后全绿） |
| 静态分析 | `CGO_ENABLED=0 go vet -p 1 ./...` | **PASS** | 0 告警 |
| 全量逐包竞态检测 | `CGO_ENABLED=1 GORACE=atexit_sleep_ms=0 go test -race -p 1 -count=1` | **PASS** | 根包 `^Test[A-L]`（`498.97s`）+ `^Test[M-Z]`（`131.68s`）+ 24 个 `internal/*` 包全部 0 竞态 |
| 静态端到端总验收 | `tools/verify_static.py "$HB"` | **PASS** | 29/29 全部通过（含 `optimize --exam --foreground`、`study exam`、`--scenario/--state` 全流程） |
| 限时边界稳定性 | `tools/timed_trial_loop.py "$HB" 20` | **PASS** | **`20/20 ok`**，全部退出 `124/TIME_LIMIT`，0 残留进程 |
| 跨引擎行为对账 | `tools/verify_parity.py "$HB"` | **PASS** | 对 `8b9c05f` 与 CI 模式 `--ref-repo .` 全绿（6 次调用、`export_hash` 完全一致） |
| 目标机离线无依赖验收 | `tools/target_acceptance.sh --archive ...` | **PASS** | `tar` 直解、`install.sh` 篡改/安装/重复/卸载/重装、受限 PATH `tickets-native` + `stop`/`--resume` + 导出回退 + POSIX `sh` 显式场景全过（`strace` 审计因未安装 `strace` 跳过） |
| 网关与工作流参考测试 | `test_native_gateway.py` | **PASS** | **116 passed**（`81.01s`） |
| 验题参考测试 | `test_native_qualification.py` | **PASS** | **40 passed**（`11.04s`，**137** 次逐字段对照） |
| 调度工作流参考测试 | `test_native_workflow.py` | **PASS** | **20 passed**（`44.97s`） |
| 安装脚本测试 | `pytest -q tests/test_install_script.py` | **PASS** | **15 passed**（`0.33s`） |
| 零 glibc `chroot` | `scratch/zero_libc_check.py` | **PASS** | 仅含 `/bin/hb-host` 的 rootfs 完整跑通 `tickets-native`（5 次模拟模型请求） |
| `el7` glibc 2.17 互操作 | `scratch/el7_interop_check.py` | **PASS** | 静态 `hb-host` 调起 `el7` `ld-2.17.so` 做题与评分程序并完成交付（5 次请求） |
| 无效判卷账号拒绝 | `cross_account_exam.sh --bin ... --grader hb_no_such_user_99 --go-test` | **PASS** | 显式失败 `exit=1`（拒绝空通过） |

---

## 5. 已知限制与未在本机实测项

1. **真实 `glibc 2.17` / CentOS 7（Linux 3.10 内核）物理机或虚拟机实测**：**未验证（环境阻塞）**。本机为 WSL2 `Linux 6.18.33.2` / `glibc 2.39`。虽已通过纯静态 ELF 检查、零 glibc `chroot` 及 `el7` `ld-2.17.so` 用户程序互操作，仍需在真实目标机由普通用户执行 `sh tools/target_acceptance.sh --archive dist-release/static/hb-0.6.0a4-linux-amd64-static.tar.gz`。
2. **真实双账号 Unix `sudo` OS 盲考隔离**：**未验证（环境阻塞）**。本机仅单账号 `uid=1000(wabiwabi)` 且 `sudo` 需密码。`TestExamOSIsolationGated` 明确 SKIP（`NOT exercised`）；门禁与无效账号拒绝已实测通过。请在双账号主机执行 `sh tools/cross_account_exam.sh --grader <USER> --bin <PATH> --go-test`。
3. **原容器化 EDA 题集（`alw`、`analog-design-bench`）**：**阻塞**。本机无 `SKY130A` PDK、`magic`/`netgen`/`ngspice`/`klayout` 及对应题库数据（已列明于 `docs/cli-comparison.md`，绝未使用简化评分替代）。
4. **可选第三方外部产品（`claude-code`、`dsh`、`codex`）**：已通过离线安装与模拟适配器测试，**未接真实模型服务实测**。且 `claude-code`/`dsh` 依赖 Node.js `v24.20.0`，要求 **glibc ≥ 2.28**（**不兼容 `glibc 2.17`**）。

---

## 6. 五项最终结论回答（E6）

1. **原来的功能和实验逻辑是否保留？**
   **是（EDA 容器题集与外部真实产品待外部环境）**。核心工作流、严格验题、分阶段授权绑定、独立预算池、基线补缺不重复、未提名拒绝交付、静态交付与独立预算试跑、无效重试、历史账本只读复核、研究方法与成组对照（含 `--compare-tool`）、独立 `exam-server` 盲考域与 `study exam`、`setup`、`tasks check --run` 均已保留并通过 `verify_static.py`、`verify_parity.py`（对照 `8b9c05f`）与 176 项参考 pytest。
2. **是否完全不需要 Docker？**
   **是**。核心代码、构建、安装、验收与发行包已彻底移除 Docker/容器模式、`hb_compat` Python 桥接和兼容包入口；容器专用开关（`--sandbox container`、`--pull-image`、`Dockerfile`/`docker-compose.yaml`）均被显式拒绝。
3. **内置功能是否只靠 Go 单文件？**
   **是**。静态归档仅含单个纯静态 ELF `hb-host`（无 `INTERP`、无 `NEEDED`、无 `GLIBC_`）。已在仅含 `/bin/hb-host` 的零 glibc `chroot` 与剔除 `python`/`python3`/`node`/`npm`/`go`/`docker`/`podman`/`harbor`/`curl`/`wget` 的最小 POSIX `PATH` 下完整跑通 `tickets-native` 双 Agent 生命周期与 `.score.json` 评分。用户自备脚本、EDA 工具与第三方产品仍各自维护其运行时。
4. **普通用户能否在 glibc 2.17 目标环境跑完真实流程？**
   **未验证（环境阻塞）**。二进制本身无 `glibc` 依赖且 `GOAMD64=v1`，并已通过本机零 glibc `chroot`、最小 POSIX `PATH` 验收与 `el7` glibc 2.17 用户程序互操作；但因本机无真实 CentOS 7 / `glibc 2.17`（如 3.10 内核）物理机或虚拟机，实机签收仍待目标机执行 `tools/target_acceptance.sh`。
5. **与原版相比具体快了多少？**
   - CLI 启动 / 查询 / 扫描：**`22×–24×`**（`cli_help` `2.90 vs 69.50 ms`、`guide_json` `2.95 vs 68.96 ms`、`results_list_10` `3.17 vs 70.18 ms`、`connect_scan_tickets` `21.72 vs 77.08 ms` = `3.55×`）
   - 50,000 条全链 SHA-256 校验 `results --list`：**`13.41×`**（`41.06 vs 550.62 ms`，吞吐 `1.22M 条/秒`，峰值内存省 **`5.84×`**：`23.8 vs 138.6 MiB`）
   - 离线验题：**`1.43×–1.64×`**（1 题 `85.90 vs 140.62 ms`，3 题 `187.81 vs 268.77 ms`）
   - 外部 Python 子进程主导的 `full_go_e2e_parallel2`：**`0.94×`**（`1565.60 vs 1468.91 ms`，无加速，峰值内存低 `20%`：`24.0 vs 29.9 MiB`）
