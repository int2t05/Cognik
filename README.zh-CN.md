<p align="center">
  <img src="docs/assets/icon-dark.svg" width="88" height="88" alt="Cognik">
</p>

<h1 align="center">Cognik</h1>

<p align="center">
  自建 <strong>Agentic RAG</strong> 知识库——AI Agent 自动获取、检索、写回知识，无需手动上传文档。<br/>
  不用 LangChain，不连云，数据留在你的服务器。
</p>

<p align="center">
  <a href="https://github.com/int2t05/cognik/stargazers"><img alt="stars" src="https://img.shields.io/github/stars/int2t05/cognik?style=social"></a>
  <a href="https://github.com/int2t05/cognik/releases"><img alt="release" src="https://img.shields.io/github/v/release/int2t05/cognik?color=5b5bd6"></a>
  <a href="LICENSE"><img alt="license" src="https://img.shields.io/badge/license-MIT-blue"></a>
  <a href="https://github.com/int2t05/cognik/commits/main"><img alt="commits" src="https://img.shields.io/github/commit-activity/m/int2t05/cognik?color=5b5bd6"></a>
  <a href="README.md">English</a>
</p>

---

## 为什么选 Cognik

大多数 RAG 知识库是**只读的**——你上传文档，AI 回答。文档过期了，回答就错了。

Cognik 可以搜索网络、查阅网页来源，并将调研结果保存为知识库草稿。管理员核对正文和引用后提交审核，通过后发布并建立索引。开启 Turbo 后，对话中发现的检索缺口会在后台完成提单、调研、复核与发布。

**自迭代知识闭环：**

```
提问 → 检索（BM25 + pgvector + RRF + rerank + CRAG）
     → 不足时：补搜 → 查阅来源 → 保存草稿 → 人工审核 → 发布和索引
     → 下次提问即可检索到新知识
```

全部跑在你的服务器上。PostgreSQL + pgvector + MinIO（或本地存储）。只有配置并启用后，才会调用外部模型、Embedding、搜索与抓取服务。

## 特性亮点

- **调研写回** — Agent 保存带引用的调研草稿，供人工审核与发布
- **自建 RAG 引擎** — BM25 + pgvector 混合 → RRF 融合 → cross-encoder 重排 → CRAG 充分性评估（不用 LangChain）
- **可恢复的 Agent 循环** — ReAct 循环配合 SQLite 断点、SSE 续传、工具审计与幂等写入
- **六级上下文压缩** — Tool Result Budget → Snip → Microcompact → HeadAndTail → 去重 → Autocompact（熔断器保护）
- **记忆系统** — 会话 + 账号记忆，每轮提取，跨会话 AutoDream 复盘
- **知识范围** — 共享库、个人库、组织库，可选 Obsidian Vault 双向同步
- **工单闭环** — 文档上传、元数据缺失与 Turbo 缺口自动创建复核工单，人工兜底
- **私有部署** — JWT + RBAC，Docker Compose / All-in-One 镜像，支持本地 llama.cpp 推理

## 快速开始

```bash
git clone https://github.com/int2t05/cognik.git
cd cognik

# 启动 PostgreSQL + pgvector
docker compose -f deploy/docker-compose.yml up -d postgres

# 启动后端（:8080）
cd server && go run ./cmd/main.go

# 启动前端（:3000）
cd web && npm install && npm run dev
```

打开 http://localhost:3000 — 默认账号：`admin` / `Admin@123`。`make dev` 可一键启动 PostgreSQL、后端与前端；更多启动方式见 [deploy/README.md](deploy/README.md)。

## 技术栈

| 层 | 技术 |
|----|------|
| 后端 | Go 1.26 + Gin + GORM |
| 数据库 | PostgreSQL + pgvector（halfvec + HNSW） |
| 会话存储 | SQLite（`agent.db`），保存线程、工具审计与断点 |
| 文件存储 | Local / MinIO 双实现（`StorageClient`） |
| RAG | 自建 Go 引擎 — BM25（gse）/ 向量（pgvector）/ RRF / cross-encoder rerank / CRAG |
| Agent | ReAct 循环 + 工具 + 预算 + 压缩；自建 `agent/llm` OpenAI 兼容客户端 |
| 前端 | Next.js 16 + React 19 + TypeScript + shadcn/ui + Tailwind v4 + SWR + next-intl |
| 部署 | Docker Compose / All-in-One 镜像 + Prometheus 规则 |

## 项目结构

```
server/
├── cmd/main.go                 # 启动装配：配置 → DB → 适配器 → RAG/Agent → 领域服务 → 路由 → 工作线程
├── internal/
│   ├── domain/                 # 业务领域（Handler → Service → Repository）
│   │   ├── chat/session/       # 线程、SSE 流、生成权、记忆任务、恢复
│   │   ├── knowledge/          # 知识库、文章、发布/索引、历史版本、个人/组织库、Vault
│   │   ├── ticket/             # 工单状态机、处理记录、系统工单
│   │   ├── turbo/              # 缺口发现、调研、成文复核、来源检查、修订
│   │   ├── system/             # audit / config+turbo / dashboard / message
│   │   └── user/               # auth / account / role
│   ├── agent/                  # ReAct 循环、上下文、压缩、预算、检查点、子 Agent、记忆提取
│   │   ├── llm/                # 自建 ChatModel（net/http，OpenAI 兼容）
│   │   ├── store/              # SQLite：线程、消息、工具审计、断点
│   │   └── tools/              # kb / memory / web_search / web_fetch / 文件与 bash 工具
│   ├── rag/                    # BM25 与短语增强、分块、Embedding、融合、重排、CRAG、处理器
│   ├── parser/                 # 文档解析：本地（PDF/DOCX/XLSX/PPTX/TXT/MD）+ MinerU 降级
│   ├── infra/
│   │   ├── adapter/            # Embedding、pgvector、重排子进程、搜索/抓取链、页面缓存
│   │   ├── storage/            # StorageClient + Local / MinIO
│   │   ├── config/             # Viper config.yaml + .env / COGNIK_* 环境变量与热同步
│   │   ├── database/           # PostgreSQL 连接池、AutoMigrate、扩展与触发器迁移
│   │   ├── middleware/         # JWT / RBAC / CORS / Logger / Request ID
│   │   ├── runtime/            # SSE 网关、调度器、事务管理器
│   │   └── log/ metrics/       # 轮转日志、Prometheus 指标
│   ├── router/                 # public / auth / portal / admin 路由注册
│   └── shared/                 # dto/request|response、model、pkg（jwt/hash/errcode/response/identity/...）
├── migrations/                 # init.sql / seed_essential.sql / clear_all.sql
├── benchmark/                  # SciFact 基准 + 运维/业务语料召回测试
├── models/rerank/              # 本地重排模型与下载脚本
├── rerank_server.py            # cross-encoder 重排子进程
└── test/                       # 外部测试包（integration/domain/rag/agent/parser/infra/e2e）
web/
├── src/app/                    # App Router：login / portal（聊天、工单、消息）/ admin（看板、知识库、工单、用户、角色、审计、配置）
├── src/components/             # ui / layout / shared（Markdown、图表）/ chat（含 parts）/ knowledge
├── src/contexts/               # ChatStreamProvider（SSE 状态）
├── src/hooks/                  # 认证、会话列表、未读计数、批量选择、主题
├── src/lib/                    # 按域拆分的 API 客户端、token/账号存储、RBAC 辅助、类型；src/proxy.ts 路由守卫
├── src/i18n/ + messages/       # next-intl 配置与中英文文案
└── test/                       # Playwright E2E + API 测试（单测在 src/**/__tests__）
docs/                           # PRD / ROADMAP / TECH / FLOW / API / TODO / CAPACITY + adr/
deploy/                         # docker-compose.yml / allinone / docker / monitoring / 盘点 SQL
test/                           # QA 运维手册（同时供召回 benchmark 使用）+ 手动端到端脚本
Makefile                        # 本地开发、测试、构建与镜像命令
```

## 文档

| 文档 | 用途 |
|------|------|
| [设计与开发导航](docs/README.md) | 架构决策、模块协议和并行子代理工作流 |
| [PRD.md](docs/PRD.md) | 产品边界、使用场景与约束 |
| [ROADMAP.md](docs/ROADMAP.md) | 产品里程碑与架构取舍 |
| [TECH.md](docs/TECH.md) | 系统架构、模块职责、数据归属、权限、配置与可观测性 |
| [FLOW.md](docs/FLOW.md) | 业务流程与数据流（状态机与时序图） |
| [API.md](docs/API.md) | 接口契约：通用约定、用户、知识库、对话、工单、系统 |
| [TODO.md](docs/TODO.md) | GitHub 任务、里程碑与验收记录导航 |
| [CAPACITY.md](docs/CAPACITY.md) | 本地实测数据、测试证据与历史验证索引 |
| [adr/](docs/adr/README.md) | 详细设计记录：知识搜索与更新、文本检索、Obsidian Vault 同步 |

## License

[MIT](LICENSE)
