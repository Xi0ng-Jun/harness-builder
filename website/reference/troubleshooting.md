# 遇到问题

## 找不到 hb-host

在构建目录运行 `./dist-release/hb-host system`。如果成功，在仓库根目录重新执行 `export PATH="$PWD/dist-release:$PATH"`。换终端后需要重新设置。报 `Permission denied` 时确认文件可执行且所在目录允许执行。

## 提示缺少密钥，但验题显示 Ready

`Ready` 表示评分检查通过了。离线示例到这里就完成了。正式实验请按[安装说明](../guide/installation.md)配置模型，再用 `hb-host --json optimize` 查看 `issues` 和 `launch_ready`。

## 为什么拒绝运行本机程序？

程序使用当前账号的文件和网络权限。确认项目可信后，给这条命令加上执行许可：`HB_TRUSTED_NATIVE=1 hb-host plan --test`。

## 单题通过，为什么还不能开始？

`--test-one` 检查一道题。用 `HB_TRUSTED_NATIVE=1 hb-host plan --test` 检查其余题目，判卷失败时查看输出格式、错例和空提交处理。

## 计划变了或时间不够

`PLAN_CHANGED` 时重新预览，比较文件、模型、范围和预算。只批准核实过的新计划。`TIME_LIMIT` 或 `BUDGET_EXHAUSTED` 时先看已完成的结果，恢复不会增加时间或请求次数。

## 跑完了却没有导出文件

用 `hb-host results --list` 找编号，再看 `hb-host --json results 000001` 的 `outcome`、`reason` 和 `output`。只跑到某个阶段、没有候选或交付检查失败时都可能没有导出物。已成功交付但副本丢失时，先 `verify` 再[重新导出](../modules/results.md)。
