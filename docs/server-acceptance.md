# 服务器验收（原生静态单文件版）

本分支已彻底移除 Docker/容器运行模式与 Python 兼容桥接包。目标服务器只需满足 **Linux x86_64、常规普通用户、可写临时目录、文件锁及回环网络**；安装、启动、内置双 Agent 与 `.score.json` 加权评分无需 Python、Node.js、Go、Docker 或 root。

> 目标 glibc 兼容基线为 **2.17**。静态链接消除对系统 libc 的依赖，但**不代表旧内核（如 3.10）已在本机实测**，也不代表第三方 Node `v24.20.0`（要求 glibc ≥ 2.28）或用户自备 Python/EDA 二进制兼容 glibc 2.17。

## 1. 交付物与离线校验

发行包位于 `dist-release/static/`：
- `hb-0.6.0a4-linux-amd64-static.tar.gz`（内含静态 `hb-host`、`GO-LICENSE`、`GO-TOML-LICENSE`）
- `hb-0.6.0a4-linux-amd64-static.tar.gz.sha256`
- `install.sh`

上传到目标服务器后，先核对校验和与静态 ELF 属性：

```sh
sha256sum -c hb-0.6.0a4-linux-amd64-static.tar.gz.sha256
tar -ztvf hb-0.6.0a4-linux-amd64-static.tar.gz
```

## 2. 离线安装与回退（普通用户，无需 root）

方式 A（脚本安装，拒绝覆盖已有安装，校验失败不污染目录）：

```sh
export HB_HOME="$HOME/.local/share/harness-builder"
export HB_BIN_DIR="$HOME/.local/bin"
sh install.sh --archive hb-0.6.0a4-linux-amd64-static.tar.gz
export PATH="$HB_BIN_DIR:$PATH"
hb-host system
```

卸载/回退（只移除本脚本创建的目录与软链接，保留用户文件）：

```sh
sh install.sh --uninstall
```

方式 B（直接解压运行，不动现有安装）：

```sh
mkdir -p "$HOME/hb-static-test"
tar -xzf hb-0.6.0a4-linux-amd64-static.tar.gz -C "$HOME/hb-static-test" --strip-components=1
"$HOME/hb-static-test/hb-host" system
```

预期输出包含 `Standalone Go host` 与 `glibc target 2.17 | no isolation`。

## 3. 目标机自动验收（无 Python/Node/Go/Docker 受限 PATH）

使用仓库提供的纯 POSIX `/bin/sh` 验收脚本：

```sh
sh tools/target_acceptance.sh --archive hb-0.6.0a4-linux-amd64-static.tar.gz
```

若目标机连外部测试驱动用的 `python3` 都没有，可指向一台可达的外部模型/模拟服务：

```sh
sh tools/target_acceptance.sh --archive hb-0.6.0a4-linux-amd64-static.tar.gz --model-url http://<host>:<port>
```

脚本会记录主机事实（`uname -a`、`uname -r`、`getconf GNU_LIBC_VERSION`、`id`、`df -T`、`flock`），验证直接解压与 `install.sh`（篡改拒绝、安装、重复拒绝、卸载、重装），构造仅含 POSIX 基础命令与 `hb-host` 的最小 `PATH`（显式确认无 `python`/`python3`/`node`/`npm`/`go`/`docker`/`podman`/`harbor`/`curl`/`wget`），并在非源码目录完整跑通：
1. `tickets-native` 双 Agent 全流程（`new` -> `prepare` -> `connect` -> `doctor` -> `plan --test-one` -> `plan --test` -> `try` -> 脱离终端的后台 `optimize` -> `results` -> `report` -> `verify` -> `view` -> `export` -> 导出物复用与回退）；
2. 分阶段 `baseline` -> `stop` -> `--resume` 交付；
3. 纯 POSIX `sh` 显式 `--scenario/--state` 全流程（`plan --test` -> `go` -> `status` -> `verify` -> `export`）；
4. 若安装有 `strace`，额外审计 `execve` 确认零调用 Python/Node/Go/Docker 或源码树。

## 4. 跨账号盲考隔离验收

单账号本机无法进行保密盲考（默认拒绝 `exam` / `study exam`）。在具备两个独立 Unix 账号（例如判卷账号 `hb_grader` 与开发账号 `hb_dev`）的服务器上运行：

```sh
sh tools/cross_account_exam.sh --hb /path/to/hb-host --grader hb_grader --dev hb_dev
```

脚本会确认双方 UID 不同、判卷存储仅 `hb_grader` 可读（`0700`）、`hb_dev` 直接读取私有目录被操作系统 `Permission denied` 拒绝、并经 Unix 套接字/SSH 协议完成冻结候选盲考与零金丝雀泄漏检查。

## 5. 可选外部产品与真实 EDA 题集前置条件

- **内置 `portable` 与 `.score.json`**：零外部依赖，推荐在 `glibc 2.17` 服务器优先使用。
- **可选外部产品**：`codex`（静态 ELF + `rg`）、`claude-code` / `dsh`（依赖 Node `v24.20.0`，要求 **glibc ≥ 2.28**，不兼容 glibc 2.17）。
- **原容器任务（`alw`、`analog-design-bench`）**：不再使用 Docker/Harbor。本机运行需自行准备 `SKY130A` PDK、`PDK_ROOT`、`KLAYOUT_PATH`、`magic`、`netgen`、`ngspice`、`klayout` 及 Python 3.12 仿真脚本；缺少任一项时保持阻塞状态，不会用简化评分替代。详见 [CLI 对照表](cli-comparison.md)。
- **旧项目与历史账本**：保留原目录不变。旧 Python 账本（无 `experiment_started`）可通过 `--state DIR status/results/report/verify/view` 只读复核，写操作会被 `LEGACY_READ_ONLY` 拒绝。
