# 现行实现参考 · TECH

[产品边界](../PRD.md) · [业务流程](FLOW.md) · [接口契约](API.md) · [详细设计（ADR）](../adr/README.md) · [验收清单](../TODO.md) · [部署配置](../../.env.example)

## 冻结版独立复验与回退

[旧版代码](https://github.com/int2t05/Cognik/tree/legacy/pre-rebuild) 固定在 `2f1057cc3e604fc22d227ef0828f41a302ad52ed`。只读参考树用于比对。运行时另选从未使用的路径，避免复用由路径派生的 Compose 卷。先核对 [换代边界](../adr/0005-rebuild.md)。

```sh
git rev-parse "refs/tags/legacy/pre-rebuild^{commit}"
# 输出必须与上方提交一致。目标目录须不存在。
git worktree add --detach ../Cognik-legacy-run refs/tags/legacy/pre-rebuild
cd ../Cognik-legacy-run
git rev-parse HEAD
go -C server mod verify
npm --prefix web ci
node deploy/worktree.mjs up
```

仅在可信的隔离开发环境运行。先排除继承的业务配置、代理凭据和模型密钥，不复制主仓库的 .env。使用该提交的 deploy/README.md 核对项目、回环数据库端口、前后端端口和 .cognik/worktree 目录。端口冲突时各终端指定相同的空闲 COGNIK_WORKTREE_SLOT。不得挂载其他实例的 PostgreSQL、SQLite、存储或日志目录。

在运行树根目录分两个终端执行 `node deploy/worktree.mjs server` 和 `node deploy/worktree.mjs web`。按输出端口检查后端 /health、/readyz 与前端首页均返回 200。通过前端向 /api/v1/auth/me/change-password 发送无凭据 POST 应返回 401。重启后等就绪再复查。停止两个进程后执行 `node deploy/worktree.mjs down`，数据库卷和本地文件保留。

独立启动仅验证旧代码可用。恢复已有服务还需核对与旧版匹配的备份、配置和文件。新系统已有写入时先停写、备份并对账，交维护者确认后再切换流量，禁止把旧版指向新库。

## 技术栈

| 层 | 选型 | 说明 |
| --- | --- | --- |
| 后端 | Go 1.26 + Gin + GORM | 单进程单体，启动装配在 [main.go](../../server/cmd/main.go) |
| 数据库 | PostgreSQL + pgvector（halfvec + HNSW） | 业务数据、分块、向量、审计与会话认证 |
| 会话存储 | SQLite（`agent.db`） | 对话线程、消息、工具审计、断点与记忆任务 |
| 文件存储 | Local / MinIO 双实现（`StorageClient`） | 正文 Markdown、附件、图片；路径由数据根目录派生 |
| RAG | 自建 Go 引擎 | BM25（gse）+ 向量混合 → RRF → cross-encoder 重排 → CRAG 充分性评估 |
| Agent | 自建 ReAct 循环与 OpenAI 兼容客户端 | 工具编排、预算、断点恢复、上下文压缩、记忆提取与跨会话复盘 |
| 前端 | Next.js 16 + React 19 + TypeScript | App Router；shadcn/ui（Radix + Tailwind v4）、SWR、next-intl |
| 部署 | Docker Compose / All-in-One 镜像 | `deploy/` 提供单容器与全栈编排、监控规则与运维 SQL |

## 组件与数据归属

```mermaid
flowchart LR
  UI[Next.js 门户和管理端] --> HTTP[Go 路由与鉴权]
  HTTP --> Chat[会话服务]
  HTTP --> Domain[知识、工单、Turbo 与用户服务]
  Chat --> Agent[Agent 执行循环]
  Chat --> SQLite[(SQLite)]
  Agent --> Model[对话模型]
  Agent --> Domain
  Agent -->|允许联网| Web[搜索与抓取]
  Domain --> PG[(PostgreSQL)]
  Domain --> Files[本地文件或 MinIO]
  Worker[Turbo 后台任务] --> Domain
  Worker --> Web
  Vault[Obsidian 同步] <--> Domain
```

| 数据 | 权威来源 | 恢复原则 |
| --- | --- | --- |
| 用户、角色、文章、修订、工单、消息、审计、私有附件 | PostgreSQL | 关联变更用同一[事务](https://www.postgresql.org/docs/current/tutorial-transactions.html)提交。备份须包含正文和附件 |
| 会话、消息片段、工具记录、模型断点 | [SQLite](https://www.sqlite.org/lang_transaction.html) 会话库 | 按账号和会话区分。重启后从已提交的消息和断点恢复 |
| 文档文件与图片 | 本地存储或 MinIO | 核对数据库文件指针与对象是否一致。共享图片不能按未引用统计直接删除 |
| 个人记忆 | 账号范围内的记忆文件 | 区分会话记录和跨会话经验，恢复时保持原归属 |
| 目录、分块和向量 | 从已发布正文派生 | 可重建。缺少向量不影响纯文本路径 |

## 项目结构与模块职责

### 根目录

| 路径 | 职责 |
| --- | --- |
| [server/](../../server) | Go 后端：API、Agent、RAG、解析器、后台任务 |
| [web/](../../web) | Next.js 前端：门户、管理后台、共享组件与测试 |
| [docs/](../.) | PRD、路线、系统设计、业务流程、接口契约、验收记录与 ADR |
| [deploy/](../../deploy) | Docker Compose、All-in-One 镜像、监控规则、备份/盘点 SQL 与部署文档 |
| [test/](../../test) | 运维 QA 语料（`test/docs` 同时供召回 benchmark 使用）、问题集与手动端到端脚本 |
| `models/` | 本地 llama.cpp 模型文件（可选，不入库） |
| [Makefile](../../Makefile) | 本地开发、测试、构建与镜像命令 |

### 后端 `server/`

| 路径 | 职责 |
| --- | --- |
| [cmd/main.go](../../server/cmd/main.go) | 启动装配：配置 → 数据库/迁移 → 适配器 → RAG/Agent → 领域服务 → 路由 → 调度器、Turbo 工作线程与 HTTP 服务 |
| [internal/router](../../server/internal/router) | 路由分组（public / auth / portal / admin）、RBAC 权限码与统一响应注册 |
| [internal/domain/chat/session](../../server/internal/domain/chat/session) | 对话线程 CRUD、SSE 发送/续传/取消、生成权、消息落库、记忆任务与中断恢复（`recovery.go`、`memory_jobs.go`） |
| [internal/domain/knowledge](../../server/internal/domain/knowledge) | 知识库与文章生命周期、审核发布、异步索引收尾、在线重建、历史版本与恢复、个人库与组织库范围（`spaces.go`）、附件、Vault 同步（`vault.go`）、`INDEX.md`、图片盘点、元数据补全 |
| [internal/domain/ticket](../../server/internal/domain/ticket) | 工单 CRUD、状态机、处理记录、知识候选、批量操作与系统工单 |
| [internal/domain/turbo](../../server/internal/domain/turbo) | 自动补库：缺口发现（`discovery.go`）、调研（`research.go`）、证据选段（`evidence.go`）、成文复核（`curation.go`）、来源检查与撤回（`source_check.go`、`withdrawal.go`）、候选修订（`revision.go`）、租约监视（`claim_watch.go`） |
| `internal/domain/system/{audit,config,dashboard,message}` | 审计日志读写、运行时 `.env` 配置与 Turbo 开关、看板统计趋势、站内消息通知 |
| `internal/domain/user/{auth,account,role}` | 登录/刷新/登出/改密与会话表、用户管理、角色与菜单权限 |
| [internal/agent](../../server/internal/agent) | ReAct 执行循环、上下文装配与目录缓存、压缩、预算、检查点、子 Agent、工具审计、记忆提取与 AutoDream、知识缺口判定 |
| [internal/agent/llm](../../server/internal/agent/llm) | 自建 OpenAI 兼容流式 ChatModel（`net/http`），工具调用协议类型 |
| [internal/agent/store](../../server/internal/agent/store) | SQLite 存储：线程、消息、模型步骤、工具调用审计、断点、会话用量与记忆任务 |
| [internal/agent/tools](../../server/internal/agent/tools) | 工具实现：`kb`（search/list/get/create）、`memory`（files 存储）、`web_search`、`web_fetch`、文件读写、bash/grep/glob 与子任务派发 |
| [internal/rag](../../server/internal/rag) | BM25 索引与短语增强、分块器、Embedding、RRF 融合、cross-encoder 重排、CRAG 评估、上下文打包、异步处理器（`processor.go`）与 Contextual Retrieval |
| [internal/parser](../../server/internal/parser) | 文档解析入口；`local/` 纯 Go 解析（PDF/DOCX/XLSX/PPTX/TXT/MD），`mineru/` 云端解析与超时降级 |
| [internal/infra/adapter](../../server/internal/infra/adapter) | 外部适配器：OpenAI Embedding、pgvector 向量存储、重排子进程、Exa/Tavily/DuckDuckGo 搜索链、Firecrawl/本地抓取链、页面条件缓存与共享 HTTP 重试辅助 |
| [internal/infra/storage](../../server/internal/infra/storage) | `StorageClient` 接口与 Local / MinIO 实现 |
| [internal/infra/config](../../server/internal/infra/config) | Viper 加载 `config.yaml`、`.env` 与 `COGNIK_*` 环境变量；在线配置校验与共享文件热同步 |
| [internal/infra/database](../../server/internal/infra/database) | PostgreSQL 连接池、AutoMigrate、向量扩展与 BM25 版本触发器等迁移补充 |
| [internal/infra/middleware](../../server/internal/infra/middleware) | JWT 认证与访问快照、RBAC、CORS、请求日志、Request ID |
| [internal/infra/runtime](../../server/internal/infra/runtime) | SSE 网关（`gateway.go`）、工单定时任务调度器（`scheduler.go`）、事务管理器 |
| `internal/infra/log` · `internal/infra/metrics` | 日志文件轮转；Prometheus 指标注册、鉴权端点与耗时直方图 |
| [internal/shared](../../server/internal/shared) | `dto/request|response` 请求响应结构、`model` GORM 模型与枚举、`pkg/` 公共包（`errcode`、`response`、`jwt`、`hash`、`identity`、`crypto`、`dbutil`、`pathutil`、`textutil`） |
| [migrations/](../../server/migrations) | `init.sql` 扩展与列注释、`seed_essential.sql` 最小角色/用户/菜单、`clear_all.sql` 清库脚本 |
| [benchmark/](../../server/benchmark) | SciFact 全量检索评估与运维/业务语料召回测试 |
| [rerank_server.py](../../server/rerank_server.py) | cross-encoder 重排 Python 子进程（JSON Lines stdio） |
| [test/](../../server/test) | 外部测试包：`integration`（API 集成，`-tags=integration -p 1`）、`domain`、`rag`、`agent`、`parser`、`infra`、`shared`、`e2e` |

### 前端 `web/`

| 路径 | 职责 |
| --- | --- |
| [src/app](../../web/src/app) | App Router：`login`；`portal/`（聊天与知识空间 `LibraryPanel`、工单、消息）；`admin/`（看板、工单、知识库与文章/版本、用户、角色、审计、系统配置）；全局样式与布局 |
| [src/components/chat](../../web/src/components/chat) | 聊天输入/消息、工具轨迹弹窗（`ToolTraceDialog`）与消息部件（`parts/`：推理、文本、工具调用/结果、子 Agent） |
| `src/components/{knowledge,layout,shared,ui}` | 文档上传、后台外壳与门户布局、通用交互/图表/Markdown+Mermaid 渲染、shadcn/ui 基础组件 |
| [src/contexts/ChatStreamProvider.tsx](../../web/src/contexts/ChatStreamProvider.tsx) | 流式对话状态、SSE 订阅/续传/取消与本地 reducer |
| [src/hooks](../../web/src/hooks) | 认证、账号切换、会话列表、未读计数、批量选择、应用配置与主题 |
| [src/lib/api](../../web/src/lib/api) | 按业务域拆分的请求客户端（`client.ts` 统一响应与错误、`error.ts`、类型定义） |
| `src/lib/` · [src/proxy.ts](../../web/src/proxy.ts) | token/账号存储、JWT 解析、路由守卫与续期、角色路由规则、类型与格式化 |
| [src/i18n](../../web/src/i18n) · `messages/` | next-intl 请求配置（cookie / Accept-Language）与中英文文案 |
| [test/](../../web/test) | Playwright E2E 与 API 集成测试；单元测试在 `src/**/__tests__`（vitest） |

### 文档与验收

| 文档 | 职责 |
| --- | --- |
| [PRD.md](../PRD.md) / [ROADMAP.md](../ROADMAP.md) | 产品边界、使用场景与路线 |
| [TECH.md](TECH.md) | 系统设计总览与本页模块结构 |
| [FLOW.md](FLOW.md) | 业务流程与数据流（含状态机与时序图） |
| [API.md](API.md) | 接口契约：通用约定、用户、知识库、对话、工单、系统 |
| [TODO.md](../TODO.md) / [CAPACITY.md](../CAPACITY.md) | 任务导航与本地测量、测试证据、历史验证索引 |
| [adr/](../adr/README.md) | 专项详细设计与决策记录：[知识搜索与更新](../adr/0001-knowledge-search-and-update.md)、[文本检索](../adr/0002-text-retrieval.md)、[Vault 同步](../adr/0003-obsidian-vault-sync.md) |

## 分层与适配器边界

- **领域分层**：Handler（参数校验、统一响应）→ Service（业务、事务、状态机）→ Repository（数据访问）；禁止跨层。`rag/`、`agent/` 不依赖 HTTP 层。
- **外部访问**：LLM 对话经 `agent/llm`；Embedding、VectorStore、Rerank、Search、Fetch 经 `internal/infra/adapter/`；文件对象经 `internal/infra/storage/`。Service/Handler 不直连外部 HTTP、pgvector 或 MinIO，外部失败映射为 20001/20002/20003。
- **状态机**：工单与文章状态转换只在 Service 中执行；条件更新检测并发，状态、记录、审计与通知/索引尽量落在同一事务。
- **配置**：运行时配置以 `.env` / `COGNIK_*` 为唯一来源（Viper 合并 `config.yaml`）；代码不硬编码地址、密钥、模型名或向量维度。`system/config` 提供在线字段校验、审计与热重建，各实例每 2 秒同步共享文件；部署环境变量指定的字段只读。Turbo 开关保存在 PostgreSQL `turbo_settings`。

## 权限模型

[基于角色的访问控制（RBAC）](https://en.wikipedia.org/wiki/Role-based_access_control)决定账号可以执行哪些动作。对象范围决定动作能作用于哪些记录。两项都满足才允许访问。

| 知识库 | 归属字段 | 范围 |
|---|---|---|
| 共享 | `owner_id` 和 `organization_id` 均为空 | 登录账号 |
| 个人 | `owner_id` | 仅所有者。`personal_key` 唯一约束配合 [ON CONFLICT](https://www.postgresql.org/docs/current/sql-insert.html) 让重复开通返回同一库 |
| 组织 | `organization_id` | 绑定一个非系统角色。创建人须为成员，写入另需管理权限 |

服务从认证上下文读取账号。`visibleBases` 和 `visibleArticles` 把约束下推到查询。读取热索引之前也要检查权限。普通更新不能转移库的归属。

`threads.library_id` 固定对话范围。进入会话、重连、恢复及每次模型步骤都复核访问权。撤权无法追回已发出的内容。受限会话只使用会话内记忆，跳过外部向量、重排、充分性复核和全局记忆提取。权限码与路由对应关系见 [API.md](API.md#权限码)。

## Agent 上下文与执行

Agent 是根据问题决定是否调用工具的执行循环。入口从固定规则、允许读取的个人偏好、知识库目录和近期消息组成上下文。只加载可见库的名称与 ID，按需读正文。

| 环节 | 机制 | 失败处理 |
|---|---|---|
| 目录 | 共享目录缓存 5 秒，用[并发同步](https://pkg.go.dev/sync)合并同时到达的读取。个人和组织目录实时查询 | 读取预算 250 毫秒。失败不缓存，不借用其他范围 |
| 历史 | 优先合并重复片段，必要时压缩较早的消息 | 摘要超时沿用可用上下文，不用摘要代替原始证据 |
| 工具 | 同一步独立只读任务可并行，父子任务共享预算 | [Go context](https://pkg.go.dev/context) 传递截止时间和取消信号。中断后只重试明确允许重放的读取 |
| 模型 | 流式输出，逐步记录模型决策和工具结果 | 已完成的步骤复用结果。写入结果不明时先查提交凭证 |
| 用量 | `COGNIK_AGENT_INPUT_TOKEN_LIMIT` 与 `COGNIK_AGENT_TOOL_CALL_LIMIT` 限制单轮消耗 | 主流程超限停止，可选步骤降级。用量字段见 [API.md](API.md#对话接口) |

执行细节、SSE 事件与恢复见 [FLOW.md](FLOW.md#问答执行与恢复)；记忆层次与压缩见 [FLOW.md](FLOW.md#记忆与上下文压缩)。

## 检索与索引

[检索增强生成（RAG）](https://en.wikipedia.org/wiki/Retrieval-augmented_generation)指先查资料，再让模型依据资料生成答案。通用问题不强制检索。

| 组件 | 作用 | 使用条件 |
|---|---|---|
| 原文匹配 | 识别标题、错误码、命令选项、连续中文短语 | 本地可用，不需要模型 |
| [BM25](https://en.wikipedia.org/wiki/Okapi_BM25) | 根据词频、词的稀有程度和文档长度排序 | 文本检索的基础路径 |
| Embedding | 把文本转换成向量，查找语义相近的片段 | 配置模型且目标共享库允许向量化 |
| [pgvector](https://github.com/pgvector/pgvector) | PostgreSQL 中的向量存储与近邻查询 | 当前数据库结构仍需扩展，停用向量模型不会移除扩展 |
| [倒数排名融合（RRF）](https://www.elastic.co/docs/reference/elasticsearch/rest-apis/reciprocal-rank-fusion) | 用各路候选的排名合并结果，避免直接比较不同量纲的分数 | 多路召回时使用，重排失败则沿用融合顺序 |

`text_only` 控制库级向量化。恢复向量模式后，缺向量的文章需重新索引。目录和正文不能依赖向量服务才能读取。检索细节见 [FLOW.md](FLOW.md#检索与充分性评估)，纯文本模式与目标见 [ADR 0002](../adr/0002-text-retrieval.md)，知识搜索、取证与更新见 [ADR 0001](../adr/0001-knowledge-search-and-update.md)。

## 存储布局与配置

`COGNIK_DATA_ROOT`（默认 `../.cognik`，相对 `server/` 运行目录）派生运行数据：`storage/`（文档文件与附件）、`memory/`（账号与会话记忆）、`logs/`（轮转日志）、`agent.db`（SQLite 会话库）；日志目录可由 `COGNIK_LOG_DIR` 覆盖，SQLite 路径可由 `COGNIK_AGENT_DB` 覆盖。

文档存储为单桶 `cognik-documents`（Local 或 MinIO）：正文位于 `kb-{kbID}/{draft,published}/article-{id}.md`，公开图片位于 `image/`，文章附件位于 `article-assets/`；个人库附件保存在 PostgreSQL。核心环境变量分组（数据库、存储、JWT、LLM/Embedding、RAG、搜索、解析、Vault、指标令牌）见 [.env.example](../../.env.example) 与 [部署指南](../../deploy/README.md)。

## 可观测性与健康检查

- `GET /health` 校验进程存活；`GET /readyz` 校验数据库连通性，失败返回 503。
- 设置 `COGNIK_METRICS_TOKEN` 后开放 `GET /metrics`，请求需携带对应 Bearer 令牌；指标按固定操作类型（Agent、Embedding、检索、索引及检索各阶段）聚合耗时与错误，不记录用户标识或业务正文。
- 所有请求经 Request ID 中间件注入 `X-Request-ID`；错误响应返回业务错误码与请求标识。运行日志写入 `logs/` 并轮转。

<a id="vault"></a>
## Obsidian 同步

[Vault](https://obsidian.md/help/Files+and+folders/Manage+vaults) 是 Obsidian 管理的笔记目录。一个服务实例绑定一个个人库，同一目录只运行一个同步实例；先使用副本，以普通 Linux 账号运行。容器部署时使用[绑定挂载](https://docs.docker.com/engine/storage/bind-mounts/)后的容器内路径。

同步通过环境变量 `COGNIK_VAULT_ROOT`、`COGNIK_VAULT_USER_ID`、`COGNIK_VAULT_KB_ID`、`COGNIK_VAULT_WRITE`、`COGNIK_VAULT_AGENTS` 开启与限制；Vault 根目录留空时关闭。重启后首次扫描，此后每 30 秒对账；冲突判断与写入中断恢复见 [FLOW.md](FLOW.md#vault)，完整设计与配置取值见 [ADR 0003](../adr/0003-obsidian-vault-sync.md)。
