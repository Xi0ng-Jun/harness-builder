# 从配置组装场景

本页是已有 Harbor 题目的手动配置参考。普通 Python 程序先看[接入业务程序](../website/tutorials/connect.md)，无需手写配置、题目或执行 `setup`。外部操作 Agent 先运行 `hb-host guide` 和只读的 `hb-host --json start`。手动使用 `hb-host start` 时，确认后模型只建议配置。已有文件项目可直接用 `hb-host optimize` 开新一轮。

一个项目由两份文件描述：`project.toml` 是这次实验的选择（题目、模型、预算、考试），`site.toml` 是这台服务器的情况（Harbor、模型服务、开发沙盒镜像、各产品的运行包）。`hb-host setup` 把两者变成核心读取的场景目录 `scenario/`。

## 步骤

```sh
hb-host new my-project
cd my-project
# 填好 project.toml（以及 site.toml，如果 new 写了模板）
# 把每道题放到 tasks/<题号>/，参考资料放到 materials/
hb-host tasks check
hb-host doctor
hb-host plan --test
# 核对验题结果和预算，明确同意调用模型后：
hb-host go --detach
hb-host results
```

`tasks check` 只读题目，几秒钟，说出每道题能否接入；`tasks check --run` 在 `setup` 之后把每道题在 Harbor 里跑一遍，不调用模型，见[验题说明](task-preflight.md)。模板里的 `<...>` 是待填的占位，两个题号列表起初是空的。`hb-host new 名字 --example tiny` 另带两道教学题，见项目里的 `README.md`。

`project.toml` 的 `[developer]` 选择开发产品、模型、方法和预算。`method` 默认是 `default`。选择 [research-v2](research-v2.md) 后可只按 `hours` 限制开发时间，但要明确删掉模板里的 `requests`。站点文件的同名小节只管开发环境和启动参数。

## site.toml：每台机器一份

按下面的顺序找，第一个找到的生效：

1. 命令行 `--site 路径`（放在子命令前）；
2. 环境变量 `HB_SITE`；
3. 项目文件夹里的 `site.toml`；
4. `~/.config/harness-builder/site.toml`。

`new` 找到了站点文件就不再写模板，并打印项目将用哪一份；`doctor`、`setup`、`tasks list` 都用同一个顺序，找不到时列出找过的位置。推荐管理员把这台机器的文件放在第 4 个位置，各项目共用。

产品运行包是一个文件夹，里面是产品自己的运行环境（DSH 约 1.2 GB），运行时只读挂进题目容器和开发沙盒。内置产品 `claude-code`、`dsh` 和 `codex` 可直接用 `hb-host product install` 准备：

```sh
hb-host product install dsh /data/runtimes/dsh
hb-host product install claude-code /data/runtimes/claude-code
hb-host product install codex /data/runtimes/codex
```

命令会拉取 `node:24.20.0-bookworm-slim`（如本地已有则直接复用），安全透传代理环境变量（只传变量名，不写入磁盘或命令行），在临时目录组装并做断网去 Node 自检后原子落盘（`codex` 仅提取静态原生 ELF 二进制与 `rg`，无需把 Node 放进运行包），最后输出可直接粘贴进 `site.toml` 的配置段。对于 `dsh`，若允许开发 agent 修改 DSH 源码，还可把输出的 `<目录>/source` 加进 `project.toml` 的 `[materials] paths`。

```toml
[products.dsh]
path = "/data/runtimes/dsh"
```

文件夹里要有产品的程序（DSH 是 `bin/dsh`，Claude Code 是 `bin/claude`，Codex 是 `bin/codex`）。不用复制、不用填哈希；`setup` 计算一次文件夹的树哈希并写进生成的场景，报告里因此能看出用的是哪个运行包。非内置产品则需自行准备运行包并在 `site.toml` 中同时填写 `path` 和 `adapter`。

### 加一个做题产品：`adapter`

内置的做题产品是 `dsh`、`claude-code` 和 `codex`。别的产品（另一个编程 agent，或同事自己调用模型的程序）不用改软件包，在站点文件里写一节，多一个 `adapter`：

```toml
[products.my-agent]
path    = "/data/runtimes/my-agent"      # 运行包文件夹，只读挂到 /opt/hb/product
adapter = "/data/hb-products/my-agent"   # 产品描述文件夹
```

`adapter` 文件夹里是 `product.json`、它指定的启动器和它指定的初始外挂文件夹（里面有可执行的 `start`），写法见 `add-a-product.md`。之后 `project.toml` 里写 `[solver] product = "my-agent"`，`settings` 按这个 `product.json` 检查，`setup` 把它的启动器和外挂放进场景，`doctor` 检查它的运行包和程序，`tasks check --run` 启动它的查版本命令。消息和记录里用的产品名是站点文件里的名字，`product.json` 里的 `name` 只作说明。

`adapter` 文件夹在用到时才读；有问题时消息会说出是哪个文件夹、缺了哪一样。`setup` 把用到的描述文件夹路径和树哈希写进 `site.json`（`product_adapter`、`product_adapter_sha256`），与运行包的路径和哈希放在一起；内置产品也这样记下包里那个文件夹的哈希。

给内置产品写 `adapter`，就用给出的文件夹代替内置的，例如想试一个改过的启动器而不重装软件包。没有 `adapter` 的一节必须是内置产品。开发 agent 一侧也受 `adapter` 影响：内置的 `claude-code`、`dsh` 和 `codex` 都已支持作为开发 agent；站点用 `adapter` 接入的产品，只要其 `product.json` 里声明了 `"developer"` 启动器，也可以在 `[developer] product` 中选用。

开发 agent 在 `[developer]` 里配置：`image` 是开发沙盒的 Docker 镜像（用 `hb-host prepare` 生成固定摘要，不能只填可变标签），`args` 是传给开发 agent 产品的额外参数（例如 `claude-code` 可传 `["--effort", "max"]`，`dsh` 只接受 `[]` 或 `["--effort", "high"|"max"]`，`codex` 只接受 `[]` 或 `["--effort", "low"|"medium"|"high"|"xhigh"]`，不需要就写 `[]`）；可选 `python`、`memory`、`cpus`、`pids_limit`。

密钥不写进任何文件：`[models] upstream_key_env` 只写存放密钥的环境变量名。`[models]` 支持可选 `auth = "x-api-key"`（默认）或 `auth = "bearer"`（对应 OpenAI 式 `Authorization: Bearer ...`，使用 `codex` 连 OpenAI Responses `/v1/responses` 上游时通常设为此项；不能与 `upstream_auth_header` / `upstream_auth_prefix` 同时写；非标准认证头仍可直接写那两个底层键）。如果开发 agent 要单独使用另一套上游服务或认证方式，可在 `[models]` 中增设可选的 `developer_upstream_url`、`developer_upstream_key_env`、`developer_auth = "x-api-key" | "bearer"`（或成对的 `developer_upstream_auth_header` / `developer_upstream_auth_prefix`）；未写时 `url` 与 `key_env` 各自回退到做题侧，`auth_header`/`auth_prefix` 成对回退（显式写 `developer_auth = "x-api-key"` 会覆盖做题侧的 `bearer`）。模型出口按凭据角色分别转发并在所有子命令/沙盒中隐藏两侧密钥环境变量；配置独立上游或不同产品协议时，`hb-host doctor --model` 也会分别按产品的 `api` 格式探测做题与开发上游。可选 `gateway_wait_share_max`（0 到 1 之间）仅在运行超时（`timed_out = true`）时检查模型等待时间占比。

### 支持的环境边界

1. **共享 Linux x86_64 服务器**：完整支持，需 Docker（`docker` 组权限生效，`/var/run/docker.sock` 对当前用户可写）及 Harbor 0.24.0。
2. **个人 x86_64 Linux / WSL2**：安装 Docker 与 Harbor 0.24.0 后完整支持。
3. **不支持的题目镜像**：不承诺支持镜像内无 `python3` 或非 glibc（如 musl / Alpine）的题目镜像。

## 路径

两份文件里的相对路径从该文件所在的文件夹算起，`~` 表示家目录。符号链接可以出现在任何地方（家目录、数据目录、运行包里）。

唯一的限制是参考资料：`[materials] paths`、`develop --materials` 和 `add-material` 给的路径，不能是、不能包含、也不能位于题目文件夹、共享题库、场景目录、状态目录或 `tasks check --run` 的结果文件夹（默认是项目里的 `task-check/`）之中。这些资料会交给开发 agent，考试题和答案不能经它们进入沙盒。另外，因为 Docker Compose 的挂载写法，运行包、场景和状态的路径里不能有 `:` 或 `$`。

## setup 做什么

- 把每道题完整复制到 `scenario/tasks/<题号>/`，只给 Harbor 用，不进开发沙盒。
- 练习题另复制一份到 `scenario/practice/<题号>/`，去掉 `tests/` 和 `solution/`，这是开发 agent 能读到的部分。考试题没有这样的副本。两侧有字节相同的 `instruction.md` 时拒绝。
- 若题目文件夹的父目录存在 `defaults.toml`，`tasks check` 和 `setup` 会把其中的公共表项合并进每道题的 `task.toml`（不计 `defaults.toml` 自身的 `schema_version`，单题 `task.toml` 已写的键优先）。
- 打印场景和状态目录、题数、考试要跑多少次（对比对象 × 考试题 × 重复次数）、算上无效重跑最多多少次及按时限算的最长小时数，以及下一步 `hb-host check`。

改了配置（模型名、时限、题目……）就再运行一次 `setup`。它先在旁边的临时文件夹里组装，成功后才替换旧的 `scenario/`；它只替换自己生成过的场景目录（`site.json` 里有标记），别的东西占着 `scenario/` 时会拒绝并说明那是什么。

状态目录已经打开过之后再 `setup` 也没有问题：

- 划分（哪道题在哪一侧、怎么分组）在第一次打开状态目录时锁定。划分改了，`setup` 当场拒绝并保留原来的场景；要换划分就新建一个项目。
- 有开发会话、基线、交付检查或考试正在进行时，`setup` 拒绝替换场景，等它结束或先 `hb-host stop`。
- 其他改动（模型、时限、预算等）在下一次打开状态目录时连同新配置写进记录。

使用共享考试题组（`exam_group`）的项目，`setup` 在题库文件夹的 `usage.jsonl` 里记一行（题组、项目名、项目路径、时间）；同一个项目再 `setup` 不重复记。`hb-host tasks list` 显示每个题组被多少个项目用过。题组的配置见 `task-bank.md`。
