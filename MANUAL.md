# 手动组

先自行阅读 README.md、CONNECT.md 和 hb-host 的命令帮助。在 manual 内执行 hb-host connect，记录看到的首个阻塞点。不要运行 init。lab-time 显示剩余时间。如果需要下面的帮助，请记一次人工干预。

## 只有卡住时才用

在未创建 runtime、grading、cases、private 或 project.toml 的原始 manual 目录里：

```sh
bash ../help/adapt.sh
echo "$LAB_MODEL"
hb-host connect --apply
```

adapt.sh 是专为本案例写的外部适配示例，并非产品能力。它复制原始输入与评分脚本，加入运行和判卷入口，不改原始程序。只读取固定分组，不把答案放进公开输入。按提示依次核对：

| 提问 | 填写 |
|---|---|
| 规则、判卷、文件名 | 规则回车；判卷输入 `python3 grade.py`（不要选原始 score.py）；文件名回车 |
| 程序命令 | `bin/route {harness}` |
| 可编辑路径 | `prompt.txt` |
| 开发、考试、验题 | 分别填 `D01 D02`、`H01 H02`、`D01 D02 H01 H02` |
| 每题的正确样例 | `private/D01`，其余按当前题号替换 |
| 每题的错误样例、分数 | `private/wrong`，下一行 `1 0 0` |
| 做题模型 | 填 echo 显示的实际名称，不能填变量名 |
| 开发产品和模型 | 确认 claude-code 和同一模型 |
| 开发小时数、开发请求数 | 分别输入 `0.1`、`40`，即最多六分钟开发，其他阶段另计 |

检查并确认创建。只有经过你同意才验题。四题都需要验题，因为每题有不同的私有标签；验题不进行模型推理。

```sh
lab-time plan --test --materials notes
lab-time
```

核对开发题 2、保留题 2、经验材料 notes、只改 prompt.txt、预期和实测、模型与预算。单题默认上限可能大于实验剩余时间，外层 lab-time 仅对本次前台命令计时。时间不足时停止并记录原因。未授权不得调用模型。批准后才在当前终端执行：

```sh
lab-time go --materials notes --accept-plan 已批准的计划号
hb-host results
```

将最后一个参数替换为你已明确批准的完整计划 ID。不要使用 --detach，不开考。接近截止会先发出中断，结果可能不完整。只记录实际结果。若已交付，使用交付目录的 harness/prompt.txt 作为原程序的第一个参数，切回原 prompt.txt 即回退。
