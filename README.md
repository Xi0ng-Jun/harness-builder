# harness-builder

在命令行配置 agent 产品、Harbor 题集与预算，运行练习题基线并查看结果。第一次使用不必先准备 ALW 或 ADB。

## 从安装包开始（Linux / WSL，Python 3.12+）

```sh
python3 -m venv .venv
. .venv/bin/activate
python -m pip install --no-index --no-deps /path/to/harness_builder-0.1.0-py3-none-any.whl
hb-host new my-project --example tiny
cd my-project
hb-host tasks check
```

把示例 wheel 路径换成收到的本地发行包；若是源代码开发环境，可用 `python -m pip install .` 安装。`tasks check` 应返回 `static_ok: true`，不需要容器、服务器或模型密钥。

项目内的[快速上手指南](src/harness_builder/examples/tiny/README.md)也会随 `new --example tiny` 复制到新项目。按它接入已有站点、运行 `check` 和 `baseline`，再用 `view` 打开第一份练习题报告。真实基线需要本地可用的镜像、产品运行包及模型服务；静态检查不能代替它。

正式项目用 `hb-host new NAME` 创建空模板。另见[站点与项目配置](docs/project-setup.md)和[题集检查](docs/task-preflight.md)。
