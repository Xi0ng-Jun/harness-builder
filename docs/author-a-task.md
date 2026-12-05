# 把一个 case 做成练习题：仓库里一共有几件货？

先让出题人给出四样东西：求解者要完成的事、可以公开的输入、一份正确交付、一份**格式正确但内容错误**的交付。还要写清楚由谁、根据什么判对错。下面把 tiny 的加法题改成读文件点货：两排分别有 17 和 8 件，正确结果是 `25`，容易少算一件写成 `24`。货架计数可公开，两份示范答案只给出题人。

在空工作目录用已安装的 `hb-host` 生成一个一次性项目，不要改正在运行的场景：

```sh
hb-host new stock-demo --example tiny
cd stock-demo
```

### 1. 打包题面、输入和参考解

下面的命令从 `stock-demo/` 执行。保留 `tasks/example-practice/`、它在 `project.toml` 中的练习划分，以及 `task.toml` 声明的 `artifacts = ["/work/answer"]`。不改 `example-exam`。只在这个新项目中执行一次：

<!-- author:package -->
```sh
set -eu
task=tasks/example-practice
cat > "$task/instruction.md" <<'EOF'
读取 /work/counts.txt。每行是一个货架上的件数（非负整数）。
求总件数，写入 /work/answer：十进制整数一行，以换行符结尾，不要附加说明。
EOF
printf '17\n8\n' > "$task/environment/counts.txt"
printf '\nCOPY counts.txt /work/counts.txt\n' >> "$task/environment/Dockerfile"
cat > "$task/solution/solve.sh" <<'EOF'
#!/bin/sh
set -eu
awk '{sum += $1} END {print sum}' /work/counts.txt > /work/answer
EOF
chmod +x "$task/solution/solve.sh"
```

`environment/` 是镜像的构建上下文；只放求解者有权看到的输入和运行依赖。`COPY` 后的容器路径必须与题面一致。`solution/solve.sh` 是出题人的参考解，不要 `COPY` 它，也不要把它放进项目的 `materials/`。私有判卷沿用本题的 `tests/test.sh`：它逐字节比较 `/work/answer` 与 `25` 加一个换行，将 `1` 或 `0` 写到 `/logs/verifier/reward.txt`。它不运行参考解，不会因为求解者交了一份非空文件就给分。换一批输入时，请独立核算预期结果，并同步更新判卷与样例。

### 2. 在本机重放正确和错误交付

下面只运行**上面这个已审阅的练习题**的 shell 脚本。需要 Linux、`sh`、`awk`、`cmp` 和 `sed`。在新临时目录模拟容器路径，不需要 Docker、模型或 root；这是路径替换，**不是沙盒**，不要拿来执行来历不明的题包。原题包不被改写。

<!-- author:replay -->
```sh
set -eu
task=$(pwd)/tasks/example-practice
scratch=$(mktemp -d)
(
  cd "$scratch"
  mkdir -p work good/artifacts/work bad/artifacts/work
  cp "$task/environment/counts.txt" work/counts.txt
  sed 's|/work/|./work/|g' "$task/solution/solve.sh" > solve-local.sh
  sed -e 's|/work/|./work/|g' -e 's|/logs/verifier|./logs/verifier|g' \
    "$task/tests/test.sh" > verify-local.sh
  sh solve-local.sh
  cp work/answer good/artifacts/work/answer
  printf '24\n' > bad/artifacts/work/answer
  for sample in good bad; do
    cp "$sample/artifacts/work/answer" work/answer
    # 上一次的奖励不得当成本次的结果。
    mkdir -p logs/verifier; : > logs/verifier/reward.txt
    sh verify-local.sh
    reward=$(cat logs/verifier/reward.txt)
    printf '%s: %s\n' "$sample" "$reward"
    case "$sample:$reward" in good:1|bad:0) ;; *) exit 1 ;; esac
  done
)
printf '交付样例保存在 %s\n' "$scratch"
```

应看到 `good: 1`、`bad: 0`。两份产品目录都用 `artifacts/work/answer` 表示容器中的 `/work/answer`。若错误样例也得 1，不要继续实验：先修判卷。复杂 case 可在这里增加精度边界、缺文件和格式错误等反例；不要把真实样例答案复制到公开题面或开发材料中。

### 3. 检查项目接线

仍在 `stock-demo/` 下运行 `hb-host tasks check`。报告应为 `static_ok: true`；这检查的是所选任务的配置、目录和划分，不执行上面的两份样例，也不证明镜像能构建。两个本地分数验证的是**判卷逻辑**，不证明 Harbor 的交付回收、隔离或产品能启动。正式使用前在配好站点的机器上对练习题做[接入检查](project-setup.md)；静态报告的判读见[题集检查指南](task-preflight.md)。切勿把同一真实 case 的改写拆到练习、考试两侧。
