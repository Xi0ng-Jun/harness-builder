# 把一个 case 做成练习题：仓库里一共有几件货？

先让出题人给出四样东西：求解者要完成的事、可以公开的输入、一份正确交付、一份**格式正确但内容错误**的交付。还要写清楚由谁、根据什么判对错。下面以点货题 `stock-count` 为例：两排分别有 17 和 8 件，正确结果是 `25`，容易少算一件写成 `24`。货架计数可公开，两份示范答案只给出题人。

本文按真实制题顺序写成，可以直接交给你的 coding agent 照步执行；如果只是照着给某类题补模板，当前先采用自包含的确定性脚本判卷，电路/仿真类专项判卷模板后续再单独补充。

先在空工作目录用已安装的 `hb-host` 生成一个一次性项目（不要改正在运行的场景）。`--example tiny` 带上 `example-exam` 作为考试侧占位，满足 `project.toml` 两侧非空的要求：

```sh
hb-host new stock-demo --example tiny
cd stock-demo
```

### 1. 用 `tasks new` 生成题目骨架

从 `stock-demo/` 执行下面的命令，先脚手架出 `tasks/stock-count/`，再把 `project.toml` 里的练习题替换成 `stock-count`（保留 `example-exam`）。这里用可移植的 `sed ... > tmp && mv` 写回，不依赖 `sed -i`：

<!-- author:new -->
```sh
hb-host tasks new stock-count
sed 's/\["example-practice"\]/["stock-count"]/' project.toml > project.toml.tmp
mv project.toml.tmp project.toml
```

`hb-host tasks new` 会生成 5 个文件，其中 `instruction.md` 故意留空、`solution/solve.sh` 默认 `exit 1`、`tests/test.sh` 默认写 `0`（两个脚本都已设好 `0755` 可执行权限），确保未填写完的骨架不会静默通过 `tasks check` 或 `--run`。`task.toml` 已写好 `schema_version = "1.4"`、`artifacts = ["/work/answer"]` 和 `[environment] workdir = "/work"`，且不强加 `[agent] timeout_sec` 上限（沿用项目 `[solver] hours_per_task`）。

### 2. 填写题面、公开输入、参考解和判卷

在 `stock-demo/` 执行下面的命令，填好 `tasks/stock-count/` 的内容（保留 `tasks new` 生成的 `task.toml` 和脚本可执行权限）：

<!-- author:fill -->
```sh
set -eu
task=tasks/stock-count
cat > "$task/instruction.md" <<'EOF'
读取 /work/counts.txt。每行是一个货架上的件数（非负整数）。
求总件数，写入 /work/answer：十进制整数一行，以换行符结尾，不要附加说明。
EOF
printf '17\n8\n' > "$task/environment/counts.txt"
cat > "$task/environment/Dockerfile" <<'EOF'
FROM python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7
WORKDIR /work
COPY counts.txt /work/counts.txt
EOF
cat > "$task/solution/solve.sh" <<'EOF'
#!/usr/bin/env bash
set -eu
awk '{sum += $1} END {print sum}' /work/counts.txt > /work/answer
EOF
cat > "$task/tests/test.sh" <<'EOF'
#!/usr/bin/env bash
set -eu
mkdir -p /logs/verifier
reward=0
if printf '%s\n' '25' | cmp -s - /work/answer; then reward=1; fi
printf '%s\n' "$reward" > /logs/verifier/reward.txt
EOF
```

`environment/` 是镜像的构建上下文；只放求解者有权看到的输入和运行依赖，`COPY` 后的容器路径必须与题面一致，容器内须保留 `python3` 且运行时完全断网。`solution/solve.sh` 是出题人的参考解，不要 `COPY` 进镜像，也不要放进项目的 `materials/`。`tests/test.sh` 在独立判卷时逐字节比对 `/work/answer` 与 `25` 加换行，把 `1` 或 `0` 写到 `/logs/verifier/reward.txt`；它不运行参考解，也不会因为文件非空就给分。换一批输入时，请独立核算预期结果并同步更新判卷与样例。

### 3. 准备格式正确但内容错误的反例

按 Harbor 交卷目录格式，用 `artifacts/work/answer` 对应容器里的 `/work/answer`。把错误样例放在 `samples/stock-wrong/`——**必须放在 `tasks/` 和 `materials/` 之外**，既避免混入题目目录，也避免开发 agent 从 `materials/` 看到样例答案：

<!-- author:wrong -->
```sh
mkdir -p samples/stock-wrong/artifacts/work
printf '24\n' > samples/stock-wrong/artifacts/work/answer
```

### 4. 只读静态检查

先在项目根目录做不依赖 Docker 的静态检查（若刚 `tasks new` 后还没填 `instruction.md`，这里会立刻报 `instruction.md is empty`）：

<!-- author:check -->
```sh
hb-host tasks check
```

应看到 `stock-count` 与 `example-exam` 均为 `ok`、`2 tasks, 0 with problems`。这只检查题目结构和两侧去重，不运行容器，也不测试 `samples/stock-wrong`。

### 5. 在 Harbor 中全链路试跑并重放错误样例

在已配好站点（`site.toml`）、Docker 和 Harbor 的机器上，先构建场景，再用 `--run` 带 `--wrong` 一次完成参考解、空答案、参考重判、错误样例重判和产品探针：

<!-- author:run -->
```sh
hb-host setup
hb-host tasks check --run stock-count --wrong samples/stock-wrong
```

正常输出会看到 `ok  practice  stock-count  reference 1  nop 0  replay 1  wrong 0  product ok`。其中一步失败时，按下面对照定位问题：

| 失败步骤 | 常见含义与排查方向 |
|---|---|
| `reference` | `Dockerfile` 构建失败、`solution/solve.sh` 返回非零、或没在 `artifacts` 声明路径写出文件 |
| `nop` | 什么都不做时判卷得分不低于参考解（判卷脚本把缺失文件/默认状态当成了高分，或参考解没拿到更高分） |
| `replay` | 仅把 `artifacts` 交卷交给 `score.py` 重判时分数与 `reference` 不一致（判卷偷偷依赖了容器里未交卷的中间状态） |
| `wrong` | 错答案目录缺少声明的交卷文件，或 `wrong` 得分未严格低于 `reference`（`wrong >= reference`，说明判卷没有真正分辨内容对错） |
| `product` | 题目镜像缺少 `python3`、缺少指定 `user`、或产品运行时在题目镜像内无法启动 |

详细命令参数、命名题集接入和 `defaults.toml` 继承说明见[题目检查](task-preflight.md)；切勿把同一真实 case 的改写同时放到练习与考试两侧。
