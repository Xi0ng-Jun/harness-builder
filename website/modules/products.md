# 接入已有程序

有自己的做题程序时，先确认它怎样读题、从哪里读取允许优化的文件、把结果写到哪里。只想用内置 Agent 的项目可以跳过本页。

## 一个 Python 入口，配对输入和答案

用 `hb-host new support --example tickets` 生成可读的样例。进入 `support`，按[安装说明](../guide/installation.md)准备站点后执行 `hb-host connect` 预览。它保留如下调用约定：

```text
python3 route.py prompt.txt INPUT OUTPUT
python3 score.py LABEL OUTPUT
```

评分器向标准输出写 `{"score":0.7}` 这样的单个对象。缺交时提交文件不存在，也应按约定返回分数。需要自备 `python3` 和库；可用 `HB_PROJECT_PYTHON` 指定解释器绝对路径。

`hb-host connect --apply` 交互确认并写入配置。非标准参数可在 `--json connect` 返回的 `draft` 中调整，按[草稿检查流程](../tutorials/connect.md)核对后创建：

| 配置项 | 含义 |
| --- | --- |
| `agent.args` | 默认 `['{prompt}', '{input}', '{output}']`。多个可改文件用 `{harness}` 指向整个目录。标准输入输出可用 `{stdin}`、`{stdout}` |
| `agent.files` | 需要一起带入的固定依赖，如 `helper.py` 和 `lib/`；可改内容单独列在 `agent.editable` |
| `agent.env` | 写服务地址、密钥和模型对应的环境变量名，不填真实密钥 |
| `evaluation.args` | `{label}`、`{submission}` 分别占一个参数 |
| `evaluation.field` | 默认取 `score`，直接返回数值时用 `$` |

## 独立可执行文件

程序可从标准输入读题、在工作目录读取数据并生成文件时，使用通用文件布局。例如：

```text
runtime/bin/solver          支持 --version 的入口
config.json                 可编辑配置
grading/rules.md            固定评分说明
grading/judge               可执行判卷程序
cases/a/instruction.md      题面
cases/a/input/              公开输入
cases/a/private/            判卷数据
cases/b/                    另一道题，结构同上
private/good/result.json    正确提交样例
private/bad/result.json     错误提交样例
```

运行 `hb-host connect` 核对候选。做题命令例如 `bin/solver --config-dir {harness}`，只允许改 `config.json`。判卷命令例如 `./judge`，在 `grading/` 下运行，从 `HB_CASE_DIR` 和 `HB_SUBMISSION_DIR` 读取副本。缺交时提交目录为空。标准输出只写分数对象，非零退出表示判卷失败。

用 `hb-host connect --apply` 创建配置后[核对样例分数](tasks.md)。本机程序能使用当前账号的文件与网络权限。外部 Agent、解释器、仿真器和动态库需要自行确认目标机兼容性。
