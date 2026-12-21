# Cognik 领域术语

[产品场景](PRD.md) · [业务流程](FLOW.md) · [模块地图任务 #21](https://github.com/int2t05/Cognik/issues/21)

## 从一次提问看边界

用户问“夜间寄存上限是多少小时？”会话限定可读库，检索只在该范围找依据。若唯一命中的是日间寄存规则，回答应指出证据不足。用户补充“仅限内部资料”后，即使后台已经领取任务，旧任务也无权继续提交原先的公开调研结论。

| 术语 | 现在如何识别 | 目标边界 |
| --- | --- | --- |
| 工作空间 Workspace | 账号、角色和库归属共同限制访问。RAGWorkspaceSlug 是库的技术标识 | 单独管理成员资格和授权范围。一个空间可包含多个库，撤权也约束恢复执行与后台任务 |
| 知识库 Knowledge Base | KnowledgeBase 以 ID 区分，同名库可有不同所有者。会话可绑定单库 | 组织文章、附件和检索策略。读文章时同时校验调用者、库与文章归属 |
| 知识缺口 Knowledge Gap | TurboGap 记录待判断的检索缺证，按主题与轮次去重 | 对缺证作出跳过、合并或立项决定。无权限、索引故障和禁止外发的请求不能自动触发外部调研 |
| 调研任务 Research Task | Turbo 借用 Ticket 的领取凭证、尝试次数和复核字段 | 知识演化模块管理领取、取证、重试和复核。失去领取权后不得提交结果 |
| 工单 Ticket | 用户申告、系统复核和 Turbo 提案共用工单状态机 | 人工处理有自己的受理、补充、解决和撤回流程。通过引用关联调研任务，结单不能直接发布文章 |

## 会话与执行

| 术语 | 生命周期及现有入口 | 迁移时必须保持的行为 |
| --- | --- | --- |
| 会话与轮次 Thread / Turn | 一个会话容纳多轮提问。一次提问及其续执行共享轮次标识 | 重连沿用原轮次，范围变更另开会话 |
| 消息 Message | 对话中可读的内容，包括生成中的部分回答。当前保存在 [SQLite 存储](../server/internal/agent/store) | 按消息和事件序号续读，断开连接不等于生成结束 |
| 执行 Execution | Agent 为一轮回答进行模型调用和工具调用，可因中断而恢复 | 单独跟踪步骤、工具结果和失败。已提交的草稿不能因重试再创建一次 |
| 检查点 Checkpoint | [ModelStep 和 ExecutionResume](../server/internal/agent/checkpoint.go) 保存模型步骤与待处理调用的恢复信息 | 续跑前重验权限。无法确认副作用时保留中断状态，不能直接重放 |
| 记忆 Memory | [轮次记忆任务](../server/internal/domain/chat/session/memory_jobs.go) 异步提炼可跨轮次复用的信息 | 记忆按主体隔离，独立管理召回与删除。删除记忆不应篡改已经发布的知识 |

目标是把会话与执行记录迁入 PostgreSQL。消息展示、执行恢复与记忆提炼各自验证，不能只靠一张聊天记录表推断工具是否执行成功。

## 从文件到可引用知识

- **来源文件**是外部编辑器可以任意改写的 Markdown。[现有 Vault 同步](adr/0003-obsidian-vault-sync.md) 将一个目录绑定到个人库，按相对路径、摘要和版本定期对账。重命名不会自动合并，删除不会跨端传播。
- **草稿**是可以继续编辑的候选内容。对话工具写回只产生草稿。人工审核通过后仍需发布，检索才能使用该正文。
- **正式知识版本**是读者引用的已发布内容。现有 [修订服务](../server/internal/domain/knowledge/revision.go) 在事务中切换正文、处理版本与分块。目标是记录不可变的发布版本与来源，重建索引不产生新的内容版本。

目标同步方式由每个来源选择。托管内容以 PostgreSQL 为准，外部目录以文件为准，双向写回须显式开启。普通文件夹和 Obsidian 都可接入，无需写入专用元数据。第三方工具负责跨设备传输，局域网服务监听落盘变化并定期对账。遇到双方改动时保存冲突，文件失踪先标记待确认，不能直接抹掉已发布版本。

## 可核对的业务路径

| 场景 | 当前实现与回归入口 |
| --- | --- |
| 共享库缺证 | [RecordGap](../server/internal/domain/turbo/discovery.go) 检查 Turbo 开关、账号与共享范围，再登记缺口。TestGapTurnIsolation 覆盖同轮改写和跨库隔离 |
| 自动调研转人工 | [CreateTurboTicket 和 SupplementTicket](../server/internal/domain/ticket/service.go) 连接提案与人工补充。[TestManualSupplementInvalidatesClaim](../server/internal/domain/turbo/restricted_integration_test.go) 验证改题和补充后旧凭证失效 |
| 审核与发布 | [知识服务](../server/internal/domain/knowledge/service.go) 管理提交、审核、发布和停用。[文章接口测试](../server/test/integration/api_knowledge_test.go) 覆盖自审拒绝和未批准发布 |
| 文件编辑与恢复 | [TestVaultConcurrentEditAndRecovery](../server/internal/domain/knowledge/vault_test.go) 验证并发编辑和写入中断后保留新内容 |
