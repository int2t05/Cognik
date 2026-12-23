# 回归与验收

## 新主线验收边界

按 [0017](../adr/0017-verification.md) 分层。模块内共置外部测试包，系统验收集中。受控 HTTP 上游只验证协议与故障。M1 真实对话使用获准模型和合成内容，不依赖 Embedding，缺凭据记录阻塞。队列竞争、暂停、撤权、断线、低序号权威快照和跨标签同步需要独立证据。

目标命令 make doctor、check、verify、test-live 分别用于预检、快速检查、全栈回归和真实模型验收，随工程任务交付。下列已有命令与源码为换代前入口。旧库不纳入新架构自动升级。

[开发工作流](workflow.md) · [测量记录](../CAPACITY.md) · [接口协议](../contracts/README.md)

## 测试环境

每个并行工作树使用独立 PostgreSQL + pgvector 测试库。集成测试可能执行 TRUNCATE，运行前核实数据库主机、端口及库名，不能使用开发业务库、共享用户库或生产库。业务测试读取 `TEST_DB_NAME`，API 测试读取 `COGNIK_API_TEST_DB`。同一测试进程可把两者指向同一个专用空库，并用 `-p 1` 串行执行。不同进程间仍需独立库。

[工作树启动器](../../deploy/worktree.mjs) 分别通过 `TEST_DB_PORT` 和 `COGNIK_API_TEST_PORT` 指定业务测试和 API 测试的数据库端口。按[部署指南](../../deploy/README.md)核对两条连接，不要与默认 `make test` 混用。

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

## SQL 迁移与恢复演练

当前启动通过 [AutoMigrate 与 AutoSeed](../../server/internal/infra/database/migrate.go) 初始化。目标是 [显式 SQL 迁移 #26](https://github.com/int2t05/Cognik/issues/26)。以下为验收要求，不是可直接执行的生产命令。

| 阶段 | 所需证据 | 立即停止条件 |
| --- | --- | --- |
| 盘点 | 数据库版本、pgvector 扩展、表与索引清单、备份和恢复点 | 未确认目标库身份或没有验证过的恢复路径 |
| 扩展 | 迁移编号唯一，记录执行版本与校验信息，升级互斥。空库初始化、新架构相邻版本升级和再次执行结果一致 | 旧迁移被改写、版本冲突、并发升级或失败记录未处理 |
| 回填 | 分批、可续跑、保留原标识与关联。记录缺失、重复、失败和重试数 | 数据归属不明、权限越界或重复副作用 |
| 切换 | 对照行数、关联、正文和代表性授权查询，冻结旧写入后核对最后增量，明确唯一写入方 | 新旧读取不一致、未完成任务无法恢复、回退窗口不明确 |
| 收尾 | 在独立环境从备份恢复，验证登录、问答、文件读取、任务恢复与版本查询 | 无法重建已发布知识或恢复凭证 |

迁移编号由整合负责人统一分配。已发布的迁移不得就地改写。兼容期先扩展结构，再迁移读写，最后单独评审破坏性收缩。新库已有独占写入时，直接切回旧库会丢数据，必须先停止新写入、对账和回放差异。生产迁移、删表和删除备份均需另行明确授权。

## 文件与空间隔离

在副本上分别执行连续保存、临时文件替换、同名文件、跨目录移动、两端同时编辑、网络断开与重启。核对原文、来源版本、可见正文和索引代次。分别测量设备到落盘、落盘到数据库、数据库到可检索的耗时，记录文件数、大小、失败数和 P50/P95。跨设备传输延迟单列，不能用本地扫描周期替代端到端实测。

验收时用受限数据库身份，在同一连接上依次访问空间 A、回滚、访问空间 B、清空上下文再查询。验证跨空间读写、缺失上下文及撤权后的任务均被拒绝。具体受保护表、数据库角色与策略按模块评审，不能从现有 JWT 检查推断 RLS 已生效。

## AI 质量评测目标

固定样本、授权范围、索引版本、模型与预算，对照同一基线复跑。先记录分布和失败样例，再定质量阈值。权限泄漏、未经审核发布和重复写入必须逐例拦截，不能用平均分抵消。

| 对象 | 样本与判定 |
| --- | --- |
| 检索 | 用 SciFact 和业务知识库样本分别报告前 K 条召回率与排序质量，拆开文本、混合与重排结果 |
| Agent | 对有依据、证据不足与工具中断的任务，核对引用支持、拒答、工具选择、恢复结果、耗时与调用成本 |
| 知识演化 | 从已标注的缺口追踪到调研、复核与发布，统计误报、重复提案和错误更新，单列人工驳回原因 |

结果与复现环境写入 [容量与验收](../CAPACITY.md)。通用检索数据集不能替代业务问答与演化验收。

## 证据与发布

在 PR 写出基准和目标提交、环境、命令、预期与实测、失败和跳过数。核对 `-run` 确实命中目标测试。CI 的覆盖范围以该提交的实际任务日志为准，[PR 检查](../../.github/workflows/pr-checks.yml) 仅覆盖选定回归。任何越权读取、丢失已发布内容、重复不可逆写入或无法还原的数据升级都应阻止对应变更发布。
