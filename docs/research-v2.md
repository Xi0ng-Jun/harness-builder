# 开发经验能迁移到新任务吗？

假设开发 Agent 在工单分类中写下了一条排查经验：「先找出业务动作，再看关键词」。下一次换成退款审核，这条经验还能帮助它交付更好的版本吗？

## 只改变一个条件

两组使用相同的初始做题版本、模型、工具权限、评分规则和时间预算。两边都开启新会话，其中一组额外收到上次积累的资料。不要把原任务标签或考试答案带过去。方法背景见[项目理念](../core.md)。

1. 在原项目的 `[developer]` 中选择 `method = "research-v2"`，重新核对并批准计划。开发 Agent 可以把值得复用的发现写成经验笔记。
2. 用 `hb-host --json experience` 查找记录，再用 `hb-host --json experience e0 --experiment 000001` 检查真实版本。审阅 `directory` 指向的内容、来源及适用范围，记录绝对路径。读取记录不会自动把它交给下一轮。
3. 在新项目完成验题。有保密验证需求时，先建立[独立判卷](exam-domain.md)，只在公开项目上开发。

## 做成对比较

将 `DIR` 换成已审阅的经验目录。`--pairs 2` 是两对、共四轮开发，每轮有自己的预算。先预览整组开销：

```sh
hb-host --json study plan --pairs 2 --experience DIR
```

确认后用返回的 `plan_id` 替换 `ID`。`run` 会请求模型并产生用量：

```sh
HB_TRUSTED_NATIVE=1 hb-host --json study run --pairs 2 --experience DIR --accept-plan ID
hb-host study status
```

确认各轮结束并检查失败原因后，执行 `hb-host --json study seal` 封存。封存后不能追加开发。需要独立考试时另行预览并批准 `study exam`。用 `hb-host --json study results` 看结果。另开一组可在每条命令的 `study` 前加同一个 `--state .hb/studies/NAME`，不要混用目录。

## 解读结果

先看各组交付率、覆盖和用量。完成独立考试后，逐对比较新题得分。如果继承经验的一组经常胜出，回看开发记录，找出它用过哪些笔记，做了哪些不同的尝试。

`--experience` 测资料，`--researcher` 测研究者版本，`--compare-tool` 测有无某个工具，三者互斥。不传这些参数时默认比较 `default` 和 `research-v1`，回答的是另一个问题。实现见 [study.go](../study.go) 和[对照结果计算](../internal/experiment/study_results.go)。
