# 独立判卷：怎样保证开发侧看不到新题

开发开始前，在独立的判卷账号或主机上准备完整题库。判卷方导出一份只含公开材料的项目，交给开发方。

## 两边分别保留什么

| 位置 | 保留内容 |
| --- | --- |
| 判卷端 | 完整项目、预留输入、标签、私有判卷文件、考试运行记录和签名密钥 |
| 开发端 | 导出的公开项目、练习材料、服务端指纹和考试描述、受限的考试授权 |

两端程序各自使用所在账号的文件和网络权限。判卷方保管切换账号的凭据，并在执行前审阅提交的代码。

## 操作顺序

1. 判卷方独立验题。在判卷账号中用 `exam-server init` 创建私有存储，`pack` 固定已验题的项目。`grant` 限定授权对象和次数，可加 `--require-approval` 要求每次核准。令牌单独保管，不写入仓库或公开日志。
2. 用 `exam-server export-public` 导出开发侧项目，审查公开内容后再发给开发方。确认开发账号无法读取完整项目和存储。使用 `serve` 提供 Unix 套接字，或经受限 SSH 命令运行 `stdio`。通过独立渠道核对服务端指纹。
3. 开发方只在公开项目中优化。交付后用 `hb-host --json exam --experiment 000001` 预览考试。核对原版、交付版、任务数和预算。确认后在同一条命令追加 `--accept-plan ID`，使用本次考试的 ID。若需人工批准，由判卷方核对请求后执行 `exam-server approve`。
4. 查看签名结果、实际运行范围、用量和账号信息。

## 验证实现

命令和参数组合见 [跨账号脚本](../tools/cross_account_exam.sh)，客户端流程见 [exam.go](../exam.go)，服务端见 [exam_server.go](../exam_server.go)，通信实现见 [internal/examproto](../internal/examproto)。

在有 Go 工具链和第二个测试账号的测试机上执行下例，`hb_grader` 换成测试账号，`--bin` 指向双方可执行的绝对路径。脚本默认使用非交互 `sudo` 切换账号，还需要套接字访问权限。

```sh
sh tools/cross_account_exam.sh --grader hb_grader --go-test --bin /opt/hb/hb-host
```

成功时两个 UID 不同、开发方直接读私有存储被拒、考试记录为 `separate-uid`。本地调试审批和判卷流程可用[同账号测试](../exam_e2e_test.go)，记录标为 `same-user-test`。
