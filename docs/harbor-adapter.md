# 通用 Harbor 接入

这份说明写给两种读者：要弄清一个由 `setup` 生成的场景目录里有什么的人，和要给一个新的 agent 产品写适配的人。场景与外部程序之间的约定见 `scenario-interface.md`；这里说的是那四条命令（做题、判卷、进环境、无效判定）对任何 Harbor 格式题集的通用实现，代码在 `src/harness_builder/harbor/files/`，内置产品的适配在 `src/harness_builder/products/<产品>/`，站点加的产品在 `[products.<名称>] adapter` 指定的文件夹里。

状态：代码和本机测试已有；在真实的 Docker 和 Harbor 上还没有跑过。只能在服务器上确认的事列在最后一节。

## 1. 生成的场景目录

`setup` 把下列文件放进同一个目录。它们互相按文件名导入，所以必须平铺在一起。再次运行 `setup` 会重建整个目录（只替换 `site.json` 里有 `generated_by` 标记的目录）。

```
<场景目录>/
  scenario.json                  外部程序读的配置
  site.json                      这台机器和这个题集的事实（第 2 节）
  product.json                   所选做题产品的描述（第 4 节）
  launch.py                      所选做题产品的启动器，从产品描述文件夹复制（product.json 的 launcher）
  developer/                     所选开发产品描述文件夹顶层文件（product.json、developer 启动器及同级模块）
  run.py score.py enter.py invalid.py
  job.py bridge.py artifacts.py submission.py outcome.py isolation.py
  hb_agents.py score_agent.py enter_agent.py
  container/entry.py container/forward.py     挂进题目容器的两个文件
  harness/                       初始外挂，从产品描述文件夹复制（product.json 的 harness）
  <site.json 的 tasks_dir>/<题号>/   完整的 Harbor 题目目录（含 tests/ 和 solution/）
  practice/<题号>/               练习题去掉 tests/ 和 solution/ 的副本
```

完整的题目目录只给 Harbor 用，不进开发沙盒。给开发 agent 看的是 `practice/` 里的副本：练习题的整个目录（题面、`task.toml`、`environment/` 等），只去掉 `tests/` 和 `solution/`，由 `scenario.json` 里各题的 `files` 指定。考试题没有 `files`。

`scenario.json` 的 `developer.command` 由 `setup` 写成在沙盒内执行 `$HB_BIN/developer/<developer>` 的命令（带上站点 `[developer] args`），`developer.product` 为产品名、`developer.adapter` 为 `"developer"`、`developer.product_runtime` 和 `product_runtime_sha256` 是开发产品运行包的路径和树哈希。

## 2. site.json

| 键 | 是否必需 | 含义 |
|---|---|---|
| `harbor` | 必需 | Harbor 可执行文件的路径 |
| `tasks_dir` | 必需 | 题目目录，相对场景目录 |
| `product_runtime` | 做题必需 | 主机上产品运行包的绝对路径（站点 `[products.<名称>] path` 解析后的真实路径），只读挂到容器的 `/opt/hb/product` |
| `product_runtime_sha256` | 记录 | `setup` 时算出的运行包树哈希，报告据此说明用的是哪个运行包；之后不再校验 |
| `product` | 记录 | 做题产品的名字，即站点文件 `[products.<名称>]` 里的名称 |
| `product_adapter`、`product_adapter_sha256` | 记录 | 用到的做题产品描述文件夹（站点的 `adapter`，或包里的内置文件夹）的路径和树哈希 |
| `developer_product`、`developer_adapter`、`developer_adapter_sha256` | 记录 | 用到的开发产品名称、描述文件夹路径和树哈希 |
| `reserve_seconds` | 做题必需 | 从一次运行的时限里留给起环境和收卷的秒数 |
| `stop_grace_seconds` | 做题必需 | 做题时间用完之后，Harbor 再等多少秒才算超时 |
| `gateway_wait_share_max` | 无效判定必需 | 等模型服务的时间占做题时间的比例超过它，这次运行算无效 |
| `artifacts` | 可选 | 题目自己没有声明交卷位置时用的声明（第 3 节） |
| `build_args` | 可选 | 构建题目镜像时的构建参数 |
| `reward_key` | 可选，默认 `reward` | 判卷器给出多个数时，哪一个是分数 |
| `public_verifier_files` | 可选 | 判卷器输出里可以给开发 agent 看的文件，相对判卷器的输出目录 |
| `invalid_script` | 可选 | 题集自己的无效判定脚本，相对场景目录 |
| `project_sha256`、`site_sha256` | 记录 | 生成时两份配置文件的 SHA-256；`tasks check --run` 用它们发现配置在 `setup` 之后又改过 |
| `task_manifest_sha256` | 记录 | 使用命名题集或共享题组时，题集清单的 SHA-256 |
| `generated_by` | 记录 | 值为 `hb-host setup`，表示这个目录由 `setup` 生成，可以被下一次 `setup` 替换 |

## 3. 交卷位置和产物目录

题目用 Harbor 的 `artifacts` 声明哪些容器路径是交卷：一个绝对路径，或一个带 `source`（以及可选的 `destination`、`exclude`）的表。没有声明、`site.json` 里也没给的题目不能接入，因为没有东西可判。不支持的声明会被拒绝并说明原因：来自别的服务的、相对路径、`/logs` 之下的、互相包含的。

**产物目录**是一次做题的输出目录，或开发 agent 自己搭出来交给 `hb score` 的目录。其中只有 `artifacts/` 被判卷，每个交卷放在“容器路径去掉开头的斜杠”的位置：

```
容器里  /work/out/answer.txt     →  <产物目录>/artifacts/work/out/answer.txt
容器里  /alb-workspace/submission →  <产物目录>/artifacts/alb-workspace/submission/
```

Harbor 自己把下载的文件放在哪里（`destination`）与此无关；做题命令按 Harbor 的清单找到文件，再按上面的规则放好。

**判卷**时，每个声明的交卷位置先被清空，再放入产物目录里对应的内容。产物里没有的交卷，在判卷时就是不存在，不会用镜像里原有的文件顶替。产物里的任何东西都不会被执行。之后由 Harbor 自己的判卷器判分。判卷的全部输出进 `HB_PRIVATE_SCORE`；给开发 agent 看的目录里只有 `score.json`（`{"score": 数}`）和 `public_verifier_files` 列出的文件。

## 4. 产品适配

一个产品由一个产品描述文件夹里的三样东西描述。内置的三个在软件包的 `products/<产品>/` 下；站点可以用 `[products.<名称>] adapter` 指定别的文件夹，加一个新产品或代替内置的（见 `project-setup.md`）。怎样写一个新产品见 `add-a-product.md`。

**`product.json`**

| 键 | 含义 |
|---|---|
| `name` | 产品名，只作说明；消息和记录用站点文件里的名称 |
| `launcher` | 做题启动器文件名；`setup` 把它复制成场景里的 `launch.py` |
| `developer` | 可选。开发启动器文件名；有这一键才可用作开发 agent 产品 |
| `harness` | 初始外挂的目录名 |
| `api` | 可选，默认 `"messages"`；`"messages"` 或 `"responses"`，供 `hb-host doctor --model` 按对应协议探测 |
| `version_command` | 在容器里查产品版本的命令，题目检查用它确认产品能在题目镜像里启动；第一项是产品的程序，必须在 `/opt/hb/product` 之下 |
| `settings` | 这个产品接受的固定设置。每项给出允许的值（`values`）或类型（`type: positive_integer`），以及它应当出现在模型请求的哪个字段（`request_path`）。无效判定据此核对模型出口记录到的请求 |

**启动器 `launch.py`**：在容器里位于 `/opt/hb/launch.py`，只读。它读 `/opt/hb/fixed.json`（这次运行的模型名和固定设置，只读，外挂改不了），从环境变量拿模型地址和密钥（`HB_MODEL_URL`、`HB_MODEL_KEY`），把它们写成产品自己的配置，再启动 `/opt/hb/product` 里的产品。题面从标准输入来。产品自己的记录要写到 `$HB_LOGS` 下，这样才会随运行留下来。

**初始外挂 `harness/`**：`start` 和 `MANIFEST.md`。`start` 做外挂自己的事，然后调用启动器。

内置的三个产品：

| | Claude Code | DSH | Codex |
|---|---|---|---|
| 运行包里要有 | `bin/claude` | `bin/dsh`；要支持改源码，还要有 `bin/dsh-from-snapshot` | `bin/codex`（及可选 `bin/rg`） |
| 固定设置 | `reasoning_effort`、`max_output_tokens` | `reasoning_effort` | `reasoning_effort`（`low`/`medium`/`high`/`xhigh`） |
| 外挂能改什么 | `CLAUDE.md`、`settings.json`、`bin/`，以及 `start` 传给启动器的其他参数 | `plugins/cordis.patch.json`（只能添加本地插件）、`product/`（改过的源码） | `codex-home/`（不含 `auth.json`）、`bin/` |
| 启动器不让改的 | 模型、权限模式、输出格式、固定设置；各处模型名都指向这次运行的模型 | 模型、模型服务地址、固定设置 | 模型、provider 配置（`HB_MODEL_URL`/`HB_MODEL_KEY`）、`web_search`、固定推理强度（`-c` 覆盖） |
| 留下的记录 | 事件流在 `product.stdout`，会话文件在 `claude-config/` | 事件流在 `product.stdout`，DSH 自己的目录在 `dsh-home/` | JSONL 事件流在 `product.stdout`，Codex 目录在 `codex-home/` |

## 5. 一次做题留下什么

```
<输出目录>/
  meta.json            题目、时限、固定设置、是否通过隔离检查、agent 是否启动、退出码、收到了哪些交卷
  artifacts/           交卷（第 3 节）。只有这里被判卷
  hb/                  这次运行的固定设置、交给 Harbor 的配置、隔离检查结果
  harbor/<作业>/<试次>/agent/hb/
    run.json           是否启动、是否超时、退出码、用时、工作目录副本是否完整
    product.stdout  product.stderr
    workdir/           做题结束时工作目录的副本（只含普通文件和目录，不跟随链接）
    <产品自己的记录>
```

容器断网。模型请求经容器内的回环地址、一个 Unix socket 转到主机上的模型出口；这次运行的密钥放在临时目录里，只读挂载到容器中。容器启动后、agent 启动前，主机用 `docker inspect` 核对：网络为 none、非特权、只有预期的只读挂载。核对不过，这次运行不算数。

`run`、`score`、`enter` 在启动 Harbor 前会启动独立的清理进程，只尝试删除带本次作业标签的容器；`run` 还删除存放密钥和 socket 的临时目录。正常退出会限时等待清理；命令被终止（包括 `SIGKILL`）时，清理进程独立继续。清理是尽力而为，Docker 不可用时仍会尝试删除临时目录。

## 6. 只能在服务器上确认的事

便宜的先做。任何一项不成立都先停下来改设计。

1. 两个产品的运行包挂进题目镜像后，能否由题目指定的用户执行查版本命令。
2. Harbor 的下载清单与第 3 节的假设是否一致（两种声明形式各试一题）。
3. Claude Code 以 root 身份、带 `IS_SANDBOX=1` 能否无提示启动，会话文件是否写到 `claude-config/`。
4. Claude Code 的一次真实运行里，模型出口记录到的每组请求参数是否都带着固定设置的值。现在的无效判定要求每一组都带；如果压缩、子智能体这类附带请求用了别的值，所有运行都会被判无效，那时要按真实数据放宽规则。
5. ALW 的原生判卷与 `alw verify` 对同一份产物的分数是否相同。
6. 非 root 用户在断网容器里能否使用 Unix socket 和密钥文件。
7. 工作目录副本能否在 `stop_grace_seconds` 内完成。
8. 多个 Harbor 进程同时构建同一个镜像是否冲突。
