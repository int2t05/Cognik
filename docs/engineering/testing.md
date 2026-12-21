# 回归与验收

[开发工作流](workflow.md) · [测量记录](../CAPACITY.md) · [接口协议](../contracts/README.md)

## 测试环境

每个并行工作树使用独立 PostgreSQL + pgvector 测试库。集成测试可能执行 TRUNCATE，运行前核实数据库主机、端口及库名，不能使用开发业务库、共享用户库或生产库。业务测试读取 `TEST_DB_NAME`，API 测试读取 `COGNIK_API_TEST_DB`。同一测试进程可把两者指向同一个专用空库，并用 `-p 1` 串行执行。不同进程间仍需独立库。

[并行环境方案 #38](https://github.com/int2t05/Cognik/pull/38) 提供工作树启动器与独立 API 端口。先在当前分支确认入口存在。没有该改动时，API 测试使用固定本机端口 5432，仅修改 `TEST_DB_PORT` 无法改变 API 连接。不要猜测端口或自动回退到默认库。

## 由风险选择用例

| 变更 | 入口与可观察结果 | 额外反例 |
| --- | --- | --- |
| 身份与授权 | TestAPI_Perm_AccessChangesApplyToIssuedToken 检查现有令牌权限变化 | 跨库猜 ID、热缓存、流重连与任务领取 |
| 草稿与发布 | TestKBToolRequiresReview、TestKBSourceLookupScope 验证草稿不可读、跨库拒绝和修订切换 | 重复写回、同名歧义、停用后旧任务迟到 |
| 断线与重启 | TestGateway_ReplayThenLiveNoGap、TestResumeReplyWithWrappedStreamBuffer、TestRecoverInterruptedReplyAfterStoreReopens | 重复帧、快照覆盖、权限失效与未知工具副作用 |
| 前端流状态 | [恢复单测](../../web/src/lib/__tests__/recovery.test.ts) | 重连后重复内容、旧轮次迟到、终态后继续追加 |
| 文件夹同步 | TestVaultConcurrentEditAndRecovery | 同步工具替换文件、断电、冲突副本、目录暂时离线 |
| 自动转人工 | TestManualSupplementInvalidatesClaim、TestGapTurnIsolation | 领取后改题、停用、重复投递、人工接管后旧结果提交 |
| 数据库升级 | [迁移任务 #26](https://github.com/int2t05/Cognik/issues/26) | 空库、已有数据、重复执行、并发升级和恢复演练 |

右列是需要按变更验证的风险，不表示左侧用例已覆盖全部反例。

## 常用入口

后端在 server 目录运行。以下第二条命令只在核实过的临时库执行。TestGapTurnIsolation 还要求库名以 `cognik_scope_` 开头。

```sh
go test -count=1 ./test/infra/runtime ./test/domain/chat ./internal/domain/knowledge -run '^(TestGateway_ReplayThenLiveNoGap|TestResumeReplyWithWrappedStreamBuffer|TestRecoverInterruptedReplyAfterStoreReopens|TestVaultConcurrentEditAndRecovery)$' -v
go test -tags=integration -p 1 -count=1 ./test/integration ./internal/domain/turbo -run '^(TestKBToolRequiresReview|TestKBSourceLookupScope|TestManualSupplementInvalidatesClaim|TestGapTurnIsolation)$' -v
```

前端在 web 目录按锁文件安装依赖，再运行 `npm test -- src/lib/__tests__/recovery.test.ts`。修改页面交互时用 Playwright 补真实用户路径。完整前端检查还包括 `npm run lint`、`npm test` 和 `npm run build`。

真实模型验收只使用指定网关与模型，凭证从本机配置按需注入。使用专用 `cognik_answers_` 前缀临时库，核对 [真实问答入口](../../server/test/integration/api_chat_live_test.go) 的环境检查。不可用则记录阻塞，不替换模型，不用模拟结果宣称验收通过。MinIO、第三方同步与 Linux 部署分别记录实际环境。

## 证据与发布

在 PR 写出基准和目标提交、环境、命令、预期与实测、失败和跳过数。核对 `-run` 确实命中目标测试。CI 的覆盖范围以该提交的实际任务日志为准，[检查方案 #35](https://github.com/int2t05/Cognik/pull/35) 仅覆盖选定回归。任何越权读取、丢失已发布内容、重复不可逆写入或无法还原的数据升级都应阻止对应变更发布。
