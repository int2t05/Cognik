# 0004 模块边界与数据归属

[领域术语](../GLOSSARY.md) · [业务流程](../FLOW.md) · [架构约束任务 #27](https://github.com/int2t05/Cognik/issues/27)

## 现有业务依赖

[启动装配](../../server/cmd/main.go) 把知识服务注入工单服务，再通过 SetTicketCreator 回注工单服务。这里的环发生在运行时。Go 的包导入图无法发现接口回调及跨表写入。

```mermaid
flowchart LR
  K[Knowledge] -->|元数据复核 CreateSystemTicket| T[Ticket]
  T -->|工单转草稿 CreateArticle| K
  E[Turbo] -->|提案 CreateTurboTicket| T
  E -->|直接更新领取和复核字段| DB[(tickets)]
  T --> DB
  E -->|草稿及发布| K
```

- [工单服务](../../server/internal/domain/ticket/service.go) 的 CreateKnowledgeCandidate 以共享库范围创建草稿。[知识服务](../../server/internal/domain/knowledge/service.go) 的发布流程可发起人工复核，创建复核工单失败时已有发布流程不会随之回滚。
- [缺口发现](../../server/internal/domain/turbo/discovery.go) 读取账号、共享库并写入缺口。[调研](../../server/internal/domain/turbo/research.go) 和 [复核](../../server/internal/domain/turbo/curation.go) 直接修改工单。人工补充必须使旧领取凭证失效。
- [目录对账](../../server/internal/domain/knowledge/vault.go) 在 Knowledge 内处理文件、映射与正文。[修订服务](../../server/internal/domain/knowledge/revision.go) 同时协调文件上传、正文切换和索引替换。[会话存储](../../server/internal/agent/store/store.go) 仍使用 SQLite，与 PostgreSQL 写入不共享事务。

## 目标写入边界

采用模块化单体。下表是迁移目标，操作名表达业务能力。每行只有一个写入方，调用方只使用公开接口或订阅已提交事件。数据库连接、存储适配器和 HTTP 层都不能自行决定业务状态。

| 数据 | 唯一写入方 | 调用方和公开操作 |
| --- | --- | --- |
| 账号、登录失败、认证会话 | Identity | 登录入口验证身份、撤销会话，后台任务查账号有效性 |
| 工作空间与成员 | Workspace | 管理端邀请、移除成员，Access 查询成员关系 |
| 角色、菜单授权、库授权与权限版本 | Access | 管理端授予或撤销，其他模块按主体、空间、资源和操作检查 |
| 知识库、文章、草稿凭证、不可变版本、发布指针、附件归属和文件清理记录 | Knowledge | 编辑器、Agent、调研及工单流程提交候选，审核者批准、发布、停用或恢复版本 |
| 来源目录、路径映射、同步基线、冲突与删除标记 | Folder Sync | 文件监听与周期对账登记变更，用户选择合并或允许写回 |
| 导入任务、解析结果 | Ingestion | 上传与目录同步提交来源，处理器按来源版本解析或重试 |
| 索引任务、分块、向量与索引代次 | Indexing | 发布流程准备指定版本，检索按授权版本读取，重建只换索引代次 |
| 检索临时缓存 | Retrieval | Agent 查询、重排、读取引文。缓存按授权范围和版本隔离，热命中仍需验权 |
| 线程、轮次、消息、反馈与流事件序号 | Conversation | 门户提交提问、恢复流、读取历史，执行器提交输出片段 |
| 执行、步骤、工具回执与检查点 | Agent | 会话启动、取消或恢复执行，工具按操作凭证提交结果 |
| 记忆任务和记忆内容 | Memory | 会话完成后提取，Agent 按主体召回，用户删除 |
| 缺口、调研任务、来源证据、领取凭证与自动复核 | Evolution | 问答登记缺证，工作进程领取、补证、重试或移交人工 |
| 人工工单与处理记录 | Ticket | 门户提单，处理人受理、请求补充、解决或撤回 |
| 站内通知与已读状态 | Notification | 业务事件触发投递，用户标记已读 |
| 审计日志 | Audit | 管理命令在业务事务内追加，管理员按权限查询 |
| 运行配置与 Turbo 开关 | Configuration | 管理端校验、保存并通知重载，工作进程领取和提交前核对 |
| 后台作业、发件箱与消费去重记录 | Runtime | 业务模块在事务中登记，调度器领取、退避和记录投递结果 |

看板仅聚合各模块授权后的读模型。对象存储保存字节，文件存在无法证明调用者有读取权限。前端按业务功能调用 API，不依赖内部表结构。

## 解除循环

```mermaid
flowchart TD
  C[Conversation] -->|记录缺证| E[Evolution]
  E -->|提交候选| K[Knowledge]
  E -.->|需要人工判断| H[交接流程]
  K -.->|需要人工复核| H
  T[Ticket] -.->|补充或转知识请求| H
  H -->|新建或补充工单| T
  H -->|提交草稿| K
  H -->|撤销领取或恢复调研| E
```

实线为同步命令。虚线为已提交事件，箭头表示投递方向。交接流程在应用层订阅事件并调用公开命令，依赖三个模块的公开接口。领域模块不引用交接流程，也不相互回调。每次移交以来源类型、来源 ID、版本和动作去重，处理结果不能再次触发同一移交。

1. 先把工单转草稿和知识请求复核移至交接流程，移除双向服务注入。保留原 API 的同步成功语义时，由应用层调用双方接口并返回真实结果。异步受理需先修改契约。
2. 将 Turbo 领取、重试和复核迁入独立调研任务，以原工单 ID 对账。切换前核对未完成任务、领取状态和人工记录。切换后只有 Ticket 写工单，禁止新旧处理器同时领取。
3. 为跨模块提交增加持久发件箱，替换直接表访问。在 [#27](https://github.com/int2t05/Cognik/issues/27) 同时检查导入方向与跨域写表，装配层回归验证移除反向注入。

## 一致性与失败处理

| 路径 | 同步决定与事务 | 后台处理与恢复 |
| --- | --- | --- |
| 问答与恢复 | 新建轮次、重连、回放及工具读取前重新校验主体与库。检索故障和拒绝访问不能生成外发缺口 | 同轮同库重复登记去重。撤权后停止后续输出与工具执行。已提交的草稿查凭证，结果未知时中断待核实 |
| 发布与修订 | Knowledge 在同一事务核对预期版本、审核状态、权限，写版本、审计与发件箱。状态变更失败整体回滚 | Indexing 在事务外准备新代次。收到完成事件后 Knowledge 再核验目标版本并原子切换可见指针。失败保留上一个可读版本，首次发布无旧版则不可读。迟到任务不得复活已停用内容 |
| Markdown 同步 | 普通目录以文件为准，托管知识以数据库为准。读取稳定内容后按来源和摘要登记，一次导入对应一个候选 | 第三方负责跨设备传输。监听加周期对账补漏，丢失先标记。双向写回需显式开启并复查基线，双方变化保留冲突。文件操作不可随 SQL 回滚，失败按凭证对账 |
| 自动补库与人工接管 | 领取与提交核对授权、开关、领取凭证及问题版本。人工改题时同步使旧领取失效，不能只等待消息到达 | 外部取证不占用数据库事务。缺证移交人工，重复投递只产生一张工单。工单解决不等于发布，需等待知识版本可读后再确认调研完成 |

撤权或停用时立即拒绝读取，不能依赖缓存过期。同步跨模块强一致操作由应用层开启同库事务，各模块仅通过自己的命令写入。迁移到同库前，SQLite 与 PostgreSQL 间使用可重放凭证和对账恢复。

## 回归入口

在独立 PostgreSQL + pgvector 测试库运行带 integration 标签的测试。权限与发布覆盖 TestKBSourceLookupScope、TestKBToolRequiresReview、TestAPI_Article_ReviewAtomic。人工接管覆盖 TestManualSupplementInvalidatesClaim，文件冲突覆盖 TestVaultConcurrentEditAndRecovery。TestRecoverInterruptedReplyAfterStoreReopens 覆盖持久化回复恢复。以上验证现有行为，发件箱重复投递、角色撤销竞态和迁移对账仍需在对应实现落地时补测。
