# Harness Builder

**你定评分标准，一个 Agent 负责做题，另一个负责让它下次做得更好。**

客户说：「快递收到了，但同一个订单扣了两笔钱。」客服 Agent 看到「快递」，把工单派给了物流团队。你把它转给支付团队，这张工单就解决了。下一张呢？

Harness Builder 是一个命令行工具。它让**开发 Agent** 查看做题记录，试着改提示词、配置、工具或程序。比如，让客服 Agent 先判断客户想解决什么问题，再决定派给谁。每次改完，都能用同一套规则打分、对比，最后把选中的版本导出来继续用。

准备几道案例和一套评分规则就能开始。做题 Agent 可以用内置的，也可以接你自己的程序。

[使用手册](https://xi0ng-jun.github.io/harness-builder/) · [接入自己的项目](website/tutorials/connect.md) · [开发指南](CONTRIBUTING.md) · [为什么做这个项目](core.md)

## 不用模型密钥，先试一次评分

在 Linux x86_64 或 WSL2 中，用 Go 1.24+ 从仓库根目录构建。首次构建可能下载依赖，之后运行内置示例只需 `hb-host`，不用 Docker、Python 或 Node.js。

```sh
CGO_ENABLED=0 GOAMD64=v1 go build -trimpath -o dist-release/hb-host .
export PATH="$PWD/dist-release:$PATH"
hb-host new demo --example tickets-native
cd demo
hb-host prepare --local --apply --model offline
hb-host connect --agent portable --apply
```

模型名和错例文件各按一次回车。输入 `1 0 0`，表示正确答案得 1 分、示例错答和缺交各得 0 分。核对只有 `prompt.txt` 允许修改，输入 `yes`。然后运行：

```sh
HB_TRUSTED_NATIVE=1 hb-host plan --test
```

看到 `2 practice, 2 reserved` 和 `Ready: true`，四张工单的评分就核对好了。接上模型服务，就可以让开发 Agent 试着改进 `prompt.txt`。

## 继续使用

| 你想做什么 | 从这里开始 |
| --- | --- |
| 看懂工单的分数，换成自己的案例 | [工单示例](website/tutorials/quickstart.md) · [准备评分规则](website/modules/tasks.md) |
| 接模型、限制用量、启动或恢复实验 | [安装和配置](website/guide/installation.md) · [运行优化](website/modules/optimization.md) |
| 看结果、导出新版本、回退 | [判断交付是否有用](website/modules/results.md) |
| 在服务器部署、做盲考或研究经验迁移 | [进阶指南](docs/README.md) |
| 修改 Go 实现、运行测试 | [贡献者指南](CONTRIBUTING.md) |
