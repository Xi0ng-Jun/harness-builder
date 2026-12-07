# 把共用考试题组和自己的练习题拼成一个项目

`alw/reserve` 会选中内置 [ALW 清单的 `sets.reserve`](../src/harness_builder/tasksets/alw.toml) 里的全部 **14** 道题号。这是一个可选的共用考试题组，不是原有的 `alw` 考试划分。代码仓库只提供题号与电路族标签，**不包含**题目内容本身。ADB 目前没有发布为内置共用考试题组。

## 配置站点与项目

在现有的 `site.toml` 中，在**顶层**（第一个表之前）加上一行：

```toml
task_bank = "/srv/hb-private/task-bank"
```

由管理员把获得授权的本地 Harbor 题目目录放到 `<task_bank>/alw/<task-id>/` 下；工具不提供下载器。题库目录应仅对研究员账号可读，并保留写权限以便记录使用次数；公开的参考资料（`materials`）不得与题库目录重叠。

在 `project.toml` 中，**只替换 `[tasks]` 这一节**，其余实验配置保持不变：

```toml
[tasks]
path = "./my-practice"            # my-practice/filter-01/task.toml, instruction.md, …
practice = ["filter-01"]
exam_group = "alw/reserve"        # 代替 exam 或 taskset
groups = { filter-01 = "my-filter-family" }
```

`groups` 是可选的。把相关的题写到同一个组名下，包括与已知题库题相关的自建练习题；清单里已有的 ALW 题号会保留原来的家族组名。两侧出现重复题号、同一个组跨越练习和考试两侧，或两侧存在字节完全相同的 `instruction.md`，都会被拒绝。哈希查重**不会**识别改写后的同义题面。每道自建练习题都必须自己声明 Harbor `artifacts`，并提供参考解（`solution/solve.sh`）供 `tasks check` 使用。题库里的考试题可以沿用清单里的产物兜底配置；对它们运行 `tasks check --run` 时每次单独检查一道题，且需搭配已保存的产物目录（`--reference DIR --score N`），而非参考解。这类混合项目在检查结果中只公开分数，不输出额外的判卷文件。使用普通本地 `exam = [...]` 和命名题集（`taskset`）的项目行为保持不变。

在项目目录中运行以下命令（如果使用项目目录内的 `site.toml`，可省略 `--site`）：

```sh
hb-host --site /srv/hb/site.toml tasks list
hb-host --site /srv/hb/site.toml tasks check
hb-host --site /srv/hb/site.toml setup
```

`tasks list` 只读取站点配置和题库目录，为每个题组打印一行，例如 `alw/reserve  14 tasks, used by 0 project(s)`。这是读取目录清单，**不是盘点题面内容**：列举时不会打开各个题目目录。`tasks check` 会读取选中的源题目目录；`setup` 会把题目复制到私有的场景目录中，并只让开发 agent 看到练习题（去掉 `tests/` 和 `solution/`）。

## 什么算作一次使用？

`uses` 统计的是**使用该题组运行过 `setup` 的不同项目数量**。`setup` 会在题库文件夹里的 `usage.jsonl` 追加一行（包含题组名、`project.toml` 里的项目名、`project.toml` 的绝对路径和 UTC 时间），除非相同的题组和项目路径组合已经记录在案。同一个项目反复运行 `setup` 仍只算一次使用；不同的项目路径哪怕项目名相同也会分别计数。`tasks check` 和 `tasks list` 不会计入使用次数；这里统计的也不是考试次数。
