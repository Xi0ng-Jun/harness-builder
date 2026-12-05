# 从配置组装本机场景（第 4 步）

在 Linux 或 WSL 上创建项目：

```sh
hb-host new my-project
cd my-project
```

编辑生成的 `project.toml` 和 `site.toml`。模板里的模型、题号、预算和哈希都要换成实验实际值。将练习题和考试题分别放入 `tasks/<题号>/`，把准备给开发 agent 阅读的材料放入 `materials/`。为每个使用的产品准备本地运行包，在站点配置里填写运行包目录及可信来源提供的树哈希（`harness_builder.harness_repo.tree_hash`，不是压缩包的 SHA-256）。项目文件里的相对路径从项目文件所在目录解析，站点文件同理。

若由你准备运行包，可在可信原件所在的机器上用 `hb-host product hash /path/to/runtime` 得到 `[products.<名称>].sha256`，不需要已有项目、站点或网络；将该值与包一起交给站点管理员。接收方应使用可信来源提供的值，不应在安装报错后直接用新算的值替换。

以 DSH 做题、Claude Code 开发为例，在项目目录执行：

```sh
hb-host product install dsh
hb-host product install claude-code
hb-host doctor
hb-host setup
```

多项目共用站点配置时，把 `--site /path/to/site.toml` 放在 `product`、`doctor` 或 `setup` 前。`setup` 输出场景和状态路径、考试对照组、每次考试最多尝试次数以及对应的命令时限总和。此后从项目目录调用 `hb-host status` 等核心命令即可使用生成的场景。

| 用户填写 | 生成 / 交给核心 |
|---|---|
| `name`, `state`, `[materials].paths` | 生成 `scenario/`；`state` 在场景之外。只有 `develop` 导入研究员主动提供的公开材料；`setup` 不初始化状态。 |
| `[tasks].path`；`practice`、`exam` 两个题号数组；可选 `groups`（题号 → 相关题组） | 从 `path/<题号>/` 复制所选 Harbor 题；完整目录只给主机。考试题不设 `files`；练习题 `files` 仅指向单独的公开副本，默认只公开 `instruction.md`。不要默认公开任意环境目录，镜像构建上下文也可能含答案。 |
| `[tasks]` 可选 `artifacts`、`build_args`、`reward_key`、`public_verifier_files` | 题集覆盖项进入 `site.json`，不覆盖题目自己声明的交卷位置。不要将私有判卷输出列为公开。命名题集、划分的确认方式和静态预检见[题集检查指南](task-preflight.md)。 |
| `[solver]`：`product`, `model`, `settings`, `hours_per_task`；`[developer]`：`product`, `model`, `hours`, `requests` | 由产品描述核对设置，把小时换为秒；生成 `models`、`solver_settings`、`limits.run_seconds/dev_seconds/dev_budget`、四条通用命令、分数位置、初始外挂。开发角色首版仅支持 Claude Code。 |
| `[limits]`：`score_seconds`, `enter_seconds`, `parallel_runs`, `run_budget`；`[exam]`：`repeats`, `aggregate`, `failure_score`, `invalid_reruns`, `uses`, `without_model` | 原样给核心检查。基线对照为随场景固化的初始外挂。不把开发阶段可能无限次尝试的动作算作固定工作量。 |
| 站点 `harbor`, `runtime_store`, `reserve_seconds`, `stop_grace_seconds`, `gateway_wait_share_max`；`[models]` 网关参数；`[developer]` 镜像及启动参数；`[products.<名称>]` 含本地 `source` 和 `sha256` | `product install <名称>` 按已知树哈希校验、复制到站点的内容寻址目录，已有副本也须校验。不下载、不运行产品。运行包留在场景外，做题和开发侧各只读挂入所选产品；场景记录哈希。密钥只记录环境变量名，不读取值写入场景。 |

站点的 `[developer].command` 填参数数组，第一项为 `/opt/hb/product/bin/claude`。开发沙盒将说明通过标准输入交给 Claude Code，将模型请求送往沙盒网关。做题端使用独立启动器，读取场景固定的模型设置。

`doctor` 静态检查 Docker 和 Harbor 命令、站点声明的运行包以及网关环境变量。真实容器、镜像与网关连通性留给 `check` 和服务器验收。`setup` 用核心加载器检查新场景，再使用 Linux 的原子重命名发布目录，目标已存在时会报错。考试估算给出重试上限和命令时限之和，实际耗时还取决于并行度、进程退出和环境准备。已有项目仍可显式指定 `--scenario` 和 `--state`。
