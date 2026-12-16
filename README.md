# 夜班出库复核

仓库把交接留言发给模型，生成下一班实际要发的那一笔出库单。系统只接收一个 JSON 对象，三个字段分别是货号 `sku`、本次出库件数 `units` 和发车时间 `depart`（24 小时制 HH:MM）。这是合成的业务样本，不包含真实订单。

## 日常用法

Python 3.12+，只用标准库。模型服务使用 Messages 接口，环境变量是 `DEPOT_BASE_URL`（服务根地址）、`DEPOT_KEY` 和 `DEPOT_MODEL`。

```sh
python3 dispatch.py --note note.txt --instructions system_prompt.txt --out slip.json
python3 evaluate.py --actual slip.json --expected signed.json
```

`weekday.jsonl` 是开发集（W01、W02），`weekend.jsonl` 是独立留出集（E01、E02）。每行一单，`ref` 为唯一编号，`note` 是唯一可发给模型的原文，`signed` 是复核员签字确认的标准出库单。上面命令中的 note.txt 是一条 note 的纯文本，signed.json 是同一条 signed 对象。整表包含答案，不作为参考资料。不得拆换分组。

## 复核口径

以 `evaluate.py` 输出的 `quality` 为准，逐单独立打分，等权平均，越高越好。货号占 0.2，件数占 0.5，时间占 0.3，分别精确匹配。字段不齐、多余、重复、类型或格式错误、未提交均为 0。标准出库单得 1，历史错单 `rejected.json` 对本批所有订单得 0。

优化时只允许调整 `system_prompt.txt` 的副本，可参考 `交接经验.md`。不得改动原程序、复核规则、数据或原始提示词。
