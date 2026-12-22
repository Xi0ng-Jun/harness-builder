# 安装和配置

Linux x86_64 或 WSL2 上只需一个可执行文件 `hb-host`。普通账号就能安装，内置示例无需 Docker、Python 或 Node.js。部署到 glibc 2.17 等老系统时，用[服务器验收脚本](https://github.com/Xi0ng-Jun/harness-builder/blob/main/docs/server-acceptance.md)检查兼容性。

## 从源码构建

在装有 Go 1.24+ 的开发机运行。首次构建可能需要下载 Go 模块。目标服务器无需安装 Go。

```sh
git clone --depth 1 https://github.com/Xi0ng-Jun/harness-builder.git
cd harness-builder
mkdir -p dist-release
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -trimpath -o dist-release/hb-host .
export PATH="$PWD/dist-release:$PATH"
hb-host system
```

在 Linux x86_64 上应显示 `Standalone Go host`。也可以将生成的 `hb-host` 放到目标机自己的可执行目录。`export PATH` 只对当前终端生效。

## 已有离线包

将同一版本的 `install.sh`、`*-static.tar.gz` 和对应 `.sha256` 放在一起。从可信来源核对校验值，在该目录执行下列命令。文件名按实际版本替换，旧版 Python 压缩包不适用。

```sh
archive=hb-0.6.0a4-linux-amd64-static.tar.gz
sha256sum -c "$archive.sha256"
sh install.sh --archive "$archive"
export PATH="$HOME/.local/bin:$PATH"
hb-host system
```

安装器不会覆盖已有安装。需要同时保留旧版时，用独立目录直接解压并通过绝对路径调用。卸载脚本安装的版本用 `sh install.sh --uninstall`。

## 配置模型服务

在项目目录执行 `hb-host prepare --local --apply --model YOUR_MODEL`，将 `YOUR_MODEL` 换成实际模型名。它将站点配置写入当前目录的 `site.toml`。在启动实验的终端设置 `ANTHROPIC_BASE_URL` 和 `ANTHROPIC_AUTH_TOKEN`，不要把密钥写在项目文件中。离线安装不包含模型服务。

内置 Agent 使用兼容 Messages 的服务。在 Bash 中可以这样输入凭据，避免将密钥留在命令历史里：

```sh
read -r -p '服务地址: ' ANTHROPIC_BASE_URL
read -r -s -p '访问令牌: ' ANTHROPIC_AUTH_TOKEN
export ANTHROPIC_BASE_URL ANTHROPIC_AUTH_TOKEN
hb-host doctor
```

`hb-host doctor` 只检查配置，显式附加 `--model MODEL` 才会发出真实请求。仅验题可以不配置密钥，见[工单示例](../tutorials/quickstart.md)。

## 从旧版迁移

保留原目录，在新目录[重新接入](../tutorials/connect.md)。复现历史实验请查[归档版安装指南](https://github.com/Xi0ng-Jun/harness-builder/blob/8b9c05f/website/guide/installation.md)。
