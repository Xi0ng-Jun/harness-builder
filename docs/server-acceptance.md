# 首版服务器验收（研究员）

只在独立的 Linux 目录和新虚拟环境操作；不要修改、挂载或复用运行中的 DSH 场景或状态。先备好 Python 3.12+、Harbor 0.24.0、Docker、缓存镜像、本地产品运行包文件夹、已授权题包、模型网关和预算。题目构建与参考解会执行代码，只使用管理员审查的题库，在隔离评测机运行。公开材料和私有审计目录不能重叠。

从离线演示转到真实站点时，另建项目，核对四处配置：

1. `site.toml`：Harbor 命令、开发镜像和参数（`[developer]` 的 `image`、`args`）、各产品运行包文件夹（`[products.<名称>] path`）。
2. `site.toml` 的 `[models]`：真实 `upstream_url` 与密钥的**环境变量名**；真正的值由管理员注入。
3. `project.toml`：换成获准使用的题目目录、练习与考试划分，填入求解端和开发端的实际产品、模型名。
4. `project.toml` 的预算、时限和 `[exam]`：保留新建模板里的完整字段，确认重复次数和无模型对照是本次实验的选择，而不是演示设置。

### 1. 安装及无消耗冒烟

解开交付包，在包目录执行（SHA256SUMS 校验传输完整性，不能替代可信来源）：

```sh
sha256sum -c SHA256SUMS
python3 -m venv .venv
. .venv/bin/activate
python -m pip install --no-deps --no-index ./harness_builder-*.whl
umask 077
hb-host new smoke --example tiny
cd smoke
hb-host tasks check > static.json
```

预期 `static_ok: true`。在站点配置里指定镜像、上游 URL、密钥环境变量名和运行包文件夹；在项目中设置真实模型、预算与时限。不要把密钥写入文件。站点文件按 `--site`、`HB_SITE`、项目里的 `site.toml`、`~/.config/harness-builder/site.toml` 的顺序查找，`doctor` 第一行显示用的是哪一份。说明见 `docs/project-setup.md`。

```sh
hb-host doctor
hb-host setup > assembly.txt
```

`doctor` 每项一行，`ok` 或问题及处理办法。`setup` 可以反复运行；改了配置就再运行一次。

### 2. 单道教学题动态检查 → 首份基线

选择一个新审计目录（父目录已存在，且在项目、题库、状态和材料之外）。`SECONDS_PER_TASK` 由研究员按机器和镜像构建时间给出，含全部阶段，不是模型预算。

```sh
hb-host tasks check --dynamic --task example-practice --timeout "$SECONDS_PER_TASK" --audit ../tiny-private > dynamic.json
```

预期 `qualified: true`。参考答案高于 nop、交付物重判等于参考分、题目用户能运行 Python 和产品的版本命令。失败时停在该题，检查私有审计目录，不通过改大容器权限、忽略失败或改题面来绕过。

```sh
hb-host check --task example-practice --fail-fast > check.json
hb-host baseline --task example-practice > baseline.json
hb-host view --out first-baseline.html
```

`check` 会查真实开发沙盒；不要加 `--sandbox none`。这两步才需要真实求解模型；两次都检查用量、模型名和固定参数。若需检查只读查看器兼容性，先用**复制出的**旧状态目录执行 `hb-host --state "$COPY" view --out "$OUTSIDE"`，确认查看前后的账本及头摘要不变。

### 3. ALW × DSH：只用一份已知交付物

在另一个新项目里按 `docs/task-preflight.md` 选 ALW 配置，先 `tasks check`、`doctor`、`setup`。准备一份练习题归档和当时的分数；不读取考试成绩。用文档中的 `python -m harness_builder.alw_parity` 命令分别运行旧、新判卷，追加 `--expected-score "$ARCHIVED_SCORE" --check-empty`。确认三方得分一致且高于空交付，再 `hb-host check --task "$PRACTICE_ID" --fail-fast`。若做通用动态检查，传 `--reference-product`（其下是 `artifacts/alb-workspace/submission/`），不是旧产品的 `submission/` 路径。

### 4. ADB 换题集验收

使用新项目。**看成绩之前**核准 CC BY-NC 4.0 用途和题族划分，记录批准的清单哈希。不把题目或答案发出公司。只改项目/站点/题集数据，不写 Python。选定 3 道练习题 A/B/C。先静态检查所有所选题并 setup，再从单道 A 的动态检查开始，成功后扩大到约定范围；不静默执行保留题。`--all-selected` 会执行选中保留题的参考解/判卷，仅可由有权限的研究员显式运行，不能把报告交给开发 agent。

```sh
hb-host tasks check --dynamic --task "$A" --timeout "$SECONDS_PER_TASK" --audit "$AUDIT"
hb-host check --task "$A" --fail-fast > adb-check.json
hb-host baseline --task "$A" --task "$B" --task "$C" > adb-baseline.json
hb-host view --out adb-baseline.html
```

记录：Harbor/Docker/产品版本、镜像标识、选中题号、静态及动态通过数、三题基线有效性、ADB 专用新增代码行数（目标 0）。没有声明可判卷交付物、依赖商业 EDA 在线许可证或镜像无法断网执行，均记为未满足的条件，不算通过。无需执行 `develop` 或正式 `exam` 来验收此阶段。反馈只需失败的命令、退出码、阶段与脱敏错误；不要发送完整私有审计目录、答案、轨迹或密钥。
