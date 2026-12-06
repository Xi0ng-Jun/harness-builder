# 服务器验收

目的：在真实的 Docker 和 Harbor 上确认 `product-design.md` §6 和 `harbor-adapter.md` §6 列出的假设。本机测试用的都是假 Harbor 和假 Docker，这些假设至今一项都没有确认过。

约定：

- 代码只经 Git 到服务器。用新的代码目录和新的项目目录，不碰 `~/autoalw/harness-builder`、`~/autoalw/hb-dsh-alw` 和 `/localdata/<用户>/hb-alw-dsh-formal-01`。
- 每段命令不超过 600 字节，由研究员执行并把输出贴回。第 1 步只读；第 5 步的 `check` 和 `baseline` 会调用真实模型，量很小。
- 不发起考试。某一步不成立就停下来，把输出贴回，不绕过去。

下面用到的服务器事实来自已经在那里跑过的脚本（`experiments/alw-dsh/server-check.sh`、`SERVER.md`）：模型服务地址和密钥在环境变量 `SSAP_GATEWAY`、`SSAP_UPSTREAM_KEY` 里；Harbor 是 0.24.0；数据盘是 `/localdata/<用户>`；镜像 `ssap-alw-agent:2.1.302` 里有 Claude Code 2.1.302；做题模型的部署名在 `experiments/alw-dsh/solver-deployment.txt`。标着“待确认”的地方是还没有核实的。

## 1. 只读探针

两个产品现在都装在镜像里，主机上没有运行包文件夹。先看清镜像里的布局，才能写第 3 步。

Claude Code：

```sh
docker run --rm --network none --entrypoint sh ssap-alw-agent:2.1.302 -c 'ls -la /opt/claude-code /opt/claude-code/bin; du -sh /opt/claude-code; readlink -f /opt/claude-code/bin/claude; head -c 4 /opt/claude-code/bin/claude | od -c | head -2; find /opt/claude-code -maxdepth 3 -type l | head'
```

DSH（正式基线用的镜像）：

```sh
I=sha256:74c0ef7ebc645070b9e25a46cb715e74b82b958d6eea61ecbab1d18276d4dd03; docker image inspect --format '{{.RepoTags}}' $I; docker run --rm --network none --entrypoint sh $I -c 'ls -la /opt/hb-dsh /opt/hb-dsh/bin; du -sh /opt/hb-dsh; grep -A4 "\"bin\"" /opt/hb-dsh/runtime/package.json; find /opt/hb-dsh -maxdepth 5 -type l -lname "/*" | head'
```

镜像不存在时改贴 `docker images | grep -i dsh`。

主机：

```sh
command -v harbor docker python3; harbor --version; python3 --version; docker --version; docker compose version; df -h /localdata | tail -1; docker image inspect --format '{{.Id}}' python:3.12-bookworm; grep -o '"python": *"[^"]*"' ~/autoalw/harness-builder/scenarios/alw/scenario.json
```

最后两项：教学题的基础镜像在不在本地；旧场景里开发沙盒用的是镜像里的哪个 python。

## 2. 取代码

待确认：服务器能否访问新仓库 `git@github.com:Xi0ng-Jun/harness-builder.git`。

```sh
cd ~/autoalw && test ! -e hb-product && git clone -b feat/hb-product git@github.com:Xi0ng-Jun/harness-builder.git hb-product && git -C hb-product log -1 --format='%h %s'
```

之后的命令都用这个函数代替 `hb-host`（不安装；`python3` 须为 3.12 以上，以第 1 步的输出为准）：

```sh
hb() { PYTHONPATH=$HOME/autoalw/hb-product/src PYTHONDONTWRITEBYTECODE=1 python3 -B -m harness_builder "$@"; }
```

## 3. 准备两个运行包文件夹

**待定稿，等第 1 步的输出。** 做法是把产品从镜像里拷到 `/localdata/<用户>/hb-runtimes/<产品>/`，并补上不依赖固定路径的启动脚本，使文件夹里有 `bin/claude`，以及 `bin/dsh` 和 `bin/dsh-from-snapshot`。

## 4. 站点文件

每台机器一份，放在 `~/.config/harness-builder/site.toml`。内容待第 1、3 步定稿后给出；已知的部分：

```toml
harbor = "harbor"
reserve_seconds = 300
stop_grace_seconds = 60
gateway_wait_share_max = 0.35

[models]
upstream_url = "${SSAP_GATEWAY}"
upstream_key_env = "SSAP_UPSTREAM_KEY"

[developer]
image = "ssap-alw-agent:2.1.302"
args = []

[products.dsh]
path = "/localdata/<用户>/hb-runtimes/dsh"

[products.claude-code]
path = "/localdata/<用户>/hb-runtimes/claude-code"
```

三个数是这次验收的取值，不是默认值：`gateway_wait_share_max` 沿用 ALW 实验的 0.35，另两个按教学题的规模取。

## 5. 教学题走一遍

```sh
cd /localdata/$(id -un) && test ! -e hb-tiny && hb new hb-tiny --example tiny && cd hb-tiny && M=$(cat ~/autoalw/hb-product/experiments/alw-dsh/solver-deployment.txt) && sed -i "s/<做题模型名>/$M/; s/<开发模型名>/$M/; s/^hours_per_task = .*/hours_per_task = 0.25/" project.toml && grep -n "^model\|^hours" project.toml
```

```sh
cd /localdata/$(id -un)/hb-tiny && hb doctor && hb setup && hb tasks check
```

```sh
cd /localdata/$(id -un)/hb-tiny && hb tasks check --run 2>&1 | tail -8
```

这一步不调用模型。它确认：参考解和空答案在 Harbor 里能跑并有分数；我们的判卷命令对同一份交卷给出相同分数；运行包挂进题目镜像后能由题目的用户启动。

```sh
cd /localdata/$(id -un)/hb-tiny && hb --json check --task example-practice --fail-fast > check.json; echo rc=$?; python3 -c 'import json;d=json.load(open("check.json"));print(d["ok"]);[print(s["step"],s["ok"]) for s in d["steps"]]'
```

这一步有一次真实的做题运行。它确认：断网容器经 Unix socket 到模型出口的路是通的；隔离核对通过；固定设置出现在请求参数里；开发沙盒的各项探针。

```sh
cd /localdata/$(id -un)/hb-tiny && hb --json baseline --task example-practice > baseline.json; echo rc=$?; hb view --out tiny.html && ls -l tiny.html
```

## 6. 贴回什么

每一步的命令、退出码和输出。`tasks check --run` 失败时，另贴那一行给出的日志文件的最后 40 行。`check` 某一步没走通时，另贴 `head -c 3000 check.json`，以及 `state/check/c0001/runs/r0001/` 下 `run.stderr`、`score.stderr` 的最后 40 行和 `usage.json`；判卷出错的完整原因在 `state/private-scoring/check/c0001/` 下的 `error.txt`。再次执行 `check` 时目录是 `c0002`，依此类推。不要贴密钥和 `SSAP_GATEWAY` 的值。

## 7. 之后

教学题全部走通之后，才做 ALW × DSH 一道练习题（新旧判卷对同一份交卷的分数，见 `task-preflight.md`）和 ADB（静态检查、一道题的 `--run`、三道题的基线，统计为 ADB 新写的代码行数，目标是 0）。ADB 的划分和 CC BY-NC 4.0 的用途要在看成绩之前确认。
