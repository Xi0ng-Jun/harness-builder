# 售后工单分派

程序 `route.py` 每次调用一次模型，根据工单输出处理队列和优先级。希望只优化 `prompt.txt`，不要改变模型调用、输入、案例分组或评分脚本。`notes/` 是可用于优化的团队经验，不能直接作为每次调用的额外输入。

原用法：设置 `SUPPORT_BASE_URL`、`SUPPORT_KEY`、`SUPPORT_MODEL`，运行 `python3 route.py prompt.txt tickets/dev/D01.txt result.json`。模型服务支持 Messages 接口。不要把凭据写进文件。

开发案例 D01、D02；留出案例 H01、H02。`tickets/holdout` 和 `answers/holdout` 的内容只供私有评测，不用于开发或选提示词。案件之间没有同一事件的变体。

固定评分以 `score.py` 和对应人工标签为准。示例：`python3 score.py answers/dev/D01.json result.json`。每题满分 1，队列准确得 0.7，优先级准确得 0.3。只接受包含 queue 和 priority 两个字段的 JSON 对象，缺失、格式错误或有额外字段均为 0。各题等权。不得根据实测更改预期。

`wrong.json` 是字段齐全、两项都错的验题样例，预期 0 分。正确、错误、缺交的预期分数为 `1 0 0`。

只用开发集进行优化。未获单独授权前不要执行留出集上的模型推理。请交付新提示词，保留原版，并列出哪些分数来自实际测量、如何切换和回退。
