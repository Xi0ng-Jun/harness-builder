# 常见报错与排障手册

遇到命令报错或容器卡住时，可以先对照下面 5 类高频问题，或者直接查文末的日志路径速查表定位根因。

## 1. Docker Socket 权限不足

**典型报错**：`hb-host doctor` 报 `PROBLEM docker socket (/var/run/docker.sock): not writable`，或执行容器阶段报 `permission denied`。

**原因与解决**：当前用户尚未生效进入 `docker` 用户组。
- 如果管理员刚帮你加进 `docker` 组但当前终端还没重登，先运行 `newgrp docker`（或退出终端重新登录）；
- 如果还没加入用户组，请管理员执行 `sudo usermod -aG docker "$USER"` 后重新登录；
- 用下面的命令快速确认是否已恢复可写：

<TerminalBlock
  title="检查并刷新 Docker Socket 权限"
  badge="权限修复"
  command="newgrp docker && test -w /var/run/docker.sock && echo OK"
  output="OK"
/>

## 2. 企业代理环境 `harbor-docker-egress-control-sidecar` 构建失败

**典型报错**：接入配置了 `network_mode = "no-network"` 与 `environment_mode = "separate"` 的题集（如 `analog-design-bench`）时，Harbor `0.24.0` 拉取或构建 sidecar 镜像失败。

**原因与解决**：在“只给 `dockerd` 配了代理、但 `docker buildx` 无法直连 Docker Hub”的企业内网环境中，Harbor 构建 sidecar 时拉不到基础镜像。只需提前一次性按固定摘要预拉取并打标签即可：

<TerminalBlock
  title="预拉取并标记断网 sidecar 镜像"
  badge="企业代理"
  command="docker pull gogost/gost:3.2.7-nightly.20260602@sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196 && docker tag gogost/gost@sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196 gogost/gost:3.2.7-nightly.20260602"
  output="3.2.7-nightly.20260602: Pulling from gogost/gost\nDigest: sha256:afc0137758ab4ce399d47a299f9abbacbf522b52a17e59cbb4b4e7a1a66e9196\nStatus: Image is up to date"
/>

顺手也可以提前拉取常用基础镜像 `python:3.12-bookworm` 与 `node:24.20.0-bookworm-slim`（`product install` 用）。

## 3. 改过配置、题目或适配器后未重跑 `setup` 被拒绝

**典型报错**：运行 `check`、`baseline`、`develop`、`deliver`、`exam`、`go` 或 `tasks check --run` 时提示：
`... changed since the last setup; run hb-host setup again` 或 `no scenario built by setup`。

**原因与解决**：凡是涉及运行的命令启动前，都会由场景一致性检查核对 `project.toml`、`site.toml`、`[solver] harness`、产品 `adapter` 目录以及所有题目内容的字节哈希是否和上次 `setup` 时一致。
- 只要**没有改动 `practice` / `exam` 题目划分**，直接重新运行一次 `hb-host setup` 即可安全继续使用原有的 `state/`；
- 如果后台正跑着 `go` 或 `develop`，请先等它结束或执行 `hb-host stop` 后再重新 `setup`。

## 4. `[agent] timeout_sec` 时限被题目本身截短

**典型提醒**：`hb-host setup` 打印类似信息：
`; 2 of 2 tasks set a shorter limit of their own (task.toml [agent] timeout_sec): example-exam 120 s, example-practice 120 s`

**原因与解决**：每次做题实际允许的最长运行秒数为 `min(task_timeout, run_seconds - reserve_seconds)`。当某道题目自己的 `task.toml` `[agent] timeout_sec` 小于项目配置的 `hours_per_task * 3600 - reserve_seconds` 时，该题会按题目自己的短时限提前结束。如果发现复杂任务没做完就被截断，请适当调大或删掉该题 `task.toml` 的 `[agent] timeout_sec` 并重跑 `hb-host setup`。

## 5. 路径特殊字符、全局选项位置与残余容器清理

- **路径禁止包含 `:` 或 `$`**：Docker Compose 挂载语法不支持这两个字符，出现在 `state`、任务或运行包路径中会被直接拒绝。
- **命令行报 `unrecognized arguments: --site ...`**：全局选项（`--site`、`--scenario`、`--state`、`--json`）必须写在子命令**之前**，例如 `hb-host --site ./site.toml status`。
- **强杀进程导致的 rootful Docker 残余容器或属主问题**：优先用 `hb-host stop` 优雅停机；如果遇到宿主机强杀 `SIGKILL` 留下残余容器，可用标签过滤清理并修复状态目录属主：

```sh
docker ps -a --filter label=hb.run --format '{{.ID}} {{.Names}}'
# 确认无误后按需清理残余容器，并在 rootful Docker 下修复挂载目录属主：
# sudo chown -R "$(id -u):$(id -g)" ./state
```

## 6. 各阶段日志路径速查表

发生报错或需要深挖模型到底输出了什么时，按运行阶段去对应目录查看原始输入、标准输出/错误和判卷日志：

| 阶段 / 命令 | 日志与产物路径 | 关键文件说明 |
|---|---|---|
| `hb-host tasks check --run` | `task-check/<UTC时间戳>/<task-id>/` | `harbor.log`、`traceback.txt`、`result.json`、`replay/score.log`、`wrong/score.log`；总汇总在上一级 `summary.json`。 |
| `hb-host check` | `state/check/cNNNN/` | `runs/rNNNN/{run.stdout,run.stderr,score.stderr,invalid.stdout,invalid.stderr,usage.json}`、`enters/eNNNN/enter.stderr`、`sandbox/logs/agent.stderr`、`sandbox/workspace/probe.json`；私有判卷错在 `state/private-scoring/check/cNNNN/`。 |
| `hb-host baseline` | `state/dev/runs/rNNNN/` | `out/`、`score/`、`run.*`、`score.*`、`usage.json`、`record.json`；私有判卷在 `state/private-scoring/dev/runs/rNNNN/`。 |
| `hb-host develop`（会话本身） | `state/sessions/sNNNN/` | `agent.stdout`、`agent.stderr`、`record.json`，以及开发教练可读写工作区 `state/workspace/`。 |
| 开发期 `hb run` / `score` / `enter` | `state/dev/{runs,scores,enters}/` | 分别对应开发教练试跑运行、单次重判和进容器探测明细。 |
| `hb-host deliver`（交付试跑） | `state/dev/trial/runs/rNNNN/` | 交付验收在干净环境试跑的完整运行记录。 |
| `hb-host exam`（盲测考试） | `state/exam/xNNNN/runs/rNNNN/` | 隔离考题实跑日志（开发沙盒永不挂载此目录）。 |
| `hb-host go --detach` | `state/go.log` | 后台调度器的全流程进度与阶段切换输出流。 |
| 本地计量网关 | `state/model-requests.jsonl` | 所有转发与拒绝的模型请求明细（Token、耗时、pool）。 |
| `hb-host report` | `state/report/report.md`、`report.json` | 中文盲测报告 Markdown 与结构化 JSON 结果。 |
