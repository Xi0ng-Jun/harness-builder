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

## 部署到业务环境

在 glibc 2.17 等旧系统上，直接在目标机运行上面的脚本。再挑一道真实练习题，连同项目自带的脚本、证书和仿真工具一起试跑。需要盲考时，按[独立判卷](exam-domain.md)配置第二个账号。
