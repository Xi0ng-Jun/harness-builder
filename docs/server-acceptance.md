# 服务器验收

目标：用普通用户在 Linux x86_64 上跑通安装、验题、模拟优化、导出和回退。只需要试用时，看[安装说明](../website/guide/installation.md)即可。

## 构建机

在仓库根目录准备 Go 1.24+、Python 3.12+、GNU tar 和 `readelf`，运行：

```sh
python3 -B tools/build_native.py --static --output dist-release/static
```

把生成的 `*-static.tar.gz` 及同名 `.sha256`、仓库的 `install.sh` 和 `tools/target_acceptance.sh` 传到目标机同一个目录。通过可信渠道核对包来源。

## 目标机

需要可执行的用户目录与临时目录、常用 Linux 命令、文件锁和本机回环网络。使用实际部署账号。下例把 `ARCHIVE` 换成真实包名：

```sh
uname -m
uname -r
getconf GNU_LIBC_VERSION
id -u
sh target_acceptance.sh --archive ARCHIVE --install-sh ./install.sh
```

脚本默认用 Python 3 在本机启动模拟服务，`hb-host` 在精简环境里独立运行。目标机没有 Python 时，用 `--model-url URL` 指向另备的模拟服务。成功时脚本退出码为 0，最后一行以 `PASS` 开头。

## Benchmark 运行时验收

在独立源码副本中以非 root 用户执行。准备好 Go 工具链和 `go.sum` 对应的模块缓存，使用可写且路径较短的 `TMPDIR`。脚本限制 Go 并发为 2，串行执行各组，关闭 Go 模块下载，使用本地模拟模型。每次 `--out` 必须是新目录，建议放在源码树外。

```sh
sh tools/accept_benchmark_runtime.sh --suite native --out ../evidence-native
sh tools/accept_benchmark_runtime.sh --suite docker --preflight --out ../check-docker
sh tools/accept_benchmark_runtime.sh --suite docker --out ../evidence-docker
sh tools/accept_benchmark_runtime.sh --suite exam --out ../evidence-exam
```

`native` 检查优化闭环、外部适配器、冻结对比、重判、配对恢复、判卷协议与经验迁移，不证明跨账号隔离。`docker` 需要专用本地默认 daemon、预装 Python 的 `HB_TEST_DOCKER_IMAGE=sha256:...`、指向含 `harbor==0.24.0` 解释器的 `HARBOR_PYTHON` 及[已审批的上游镜像锁](../adapters/harbor/README.md)。脚本不拉取或构建镜像。`exam` 需要独立的 `HB_TEST_GRADER` 账号、可供双账号使用的 `/tmp` 和已配置的非交互切换命令，不能共享高权限 Docker。可在不同主机上分别运行三组；默认 `all` 要求同时满足全部条件。

核对 `report.json` 与原始 Go JSONL。预检成功仅为 `PREFLIGHT_ONLY`，缺前置条件为 `UNVERIFIED`；实际执行遇到失败、跳过或缺少指定测试都会失败。Git 工作树报告记录 HEAD 和是否有改动；若用 `git archive --prefix=hb-<完整提交号>/`，`archive_label` 仅标识来源，传输前后另行比对压缩包 SHA-256。

## 部署到业务环境

在 glibc 2.17 等旧系统上，直接在目标机运行上面的脚本。再挑一道真实练习题，连同项目自带的脚本、证书和仿真工具一起试跑。需要盲考时，按[独立判卷](exam-domain.md)配置第二个账号。
