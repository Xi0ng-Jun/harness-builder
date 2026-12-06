# harness-builder

用同一个项目记录原始版本、开发中的修改和最终交付，再用保留题比较成绩。第一次使用不必先准备 ALW 或 ADB。

## 没有服务器？先离线看一次完整结果

解开离线发行包，在包目录运行（Linux / WSL，Python 3.12+，需有 `venv` 和 `ensurepip`）：

```sh
python3 tools/offline_demo.py ./harness_builder-*.whl
```

脚本会创建独立环境，安装本包并逐步打印 `hb-host` 命令。在同一个新建的 `tiny` 项目中，它运行练习基线、保存并提名修改后的外挂、冻结交付版，再对教学保留题模拟考试。结束后打开终端输出的 HTML 路径，看 `v0`、`v1` 和无模型对照；项目和报告会留下，不需启动网页服务。

**哪些是真的？** CLI、版本、账本、交付和报告来自已安装的产品；Docker、Harbor、开发者和上游模型由本地教学脚本替代。不会使用公司的密钥或评测额度。这份报告演示的是如何读结果，不是模型能力证明。切到真实实验时请另建项目，不复制演示的站点、运行包或状态。

## 从安装包开始（Linux / WSL，Python 3.12+）

```sh
python3 -m venv .venv
. .venv/bin/activate
python -m pip install --no-index --no-deps /path/to/harness_builder-0.1.0-py3-none-any.whl
hb-host new my-project --example tiny
cd my-project
hb-host tasks check
```

把示例 wheel 路径换成收到的本地发行包；若是源代码开发环境，可用 `python -m pip install .` 安装。`tasks check` 应对两道题各打印一行 `ok`，不需要容器、服务器或模型密钥。

项目内的[快速上手指南](src/harness_builder/examples/tiny/README.md)也会随 `new --example tiny` 复制到新项目。按它接入已有站点、运行 `check` 和 `baseline`，再用 `view` 打开第一份练习题报告。真实基线需要本地可用的镜像、产品运行包及模型服务；静态检查不能代替它。

正式项目用 `hb-host new NAME` 创建空模板。换题集前先做[题目检查](docs/task-preflight.md)。可按[站点与项目配置](docs/project-setup.md)接入服务器，用[本地题库](docs/task-bank.md)组合自带练习题和私有考题，或参照[制题指南](docs/author-a-task.md)打包自己的案例；要用内置之外的做题产品，见[加一个做题产品](docs/add-a-product.md)。

收到首版候选包后，从[服务器验收手册](docs/server-acceptance.md)开始。教学示例的本地测试不等同于真实 ALW 对分或 ADB 基线验收。
