# AGENTS.md — Cognik 开发约定

> AI 编程代理与开发者的项目上下文。只保留高频约定；详细设计以 `docs/` 为准。

领取任务先读[文档导航](docs/README.md)。涉及并行子代理、工作树隔离、冲突或交接时，按[开发工作流](docs/engineering/workflow.md)划分唯一写入范围并复核整合结果。

## 1. 项目概览

Cognik 是私有部署的 Agentic RAG 知识库平台：自建 Go RAG 引擎与 Agent（不用 LangChain），支持智能问答、Turbo 自动补库、知识库、工单、RBAC。

- **后端**：Go 1.26 + Gin + GORM
- **数据库**：PostgreSQL + pgvector（halfvec + HNSW）
- **存储**：MinIO / Local 双实现（`StorageClient`）
- **RAG**：BM25（gse）+ 向量混合 → RRF → cross-encoder rerank → CRAG 评估
- **Agent**：ReAct 循环 + 工具编排 + SQLite 记忆 + 上下文压缩；自建 `agent/llm` OpenAI 兼容客户端
- **LLM/Embedding**：llama.cpp 或任意 OpenAI 兼容 API，经适配器调用
- **前端**：Next.js 16 + React 19 + TypeScript + shadcn/ui（Radix + Tailwind v4）+ SWR + next-intl
- **部署**：Docker Compose / All-in-One 镜像

## 2. 项目结构

```
server/
├── cmd/main.go              # 启动：配置 → DB → 适配器 → RAG/Agent/领域 → 路由 → 运行时
├── internal/
│   ├── domain/              # 业务领域（Handler → Service → Repository）
│   │   ├── chat/session/    # 会话、SSE、记忆任务与恢复
│   │   ├── knowledge/       # 知识库、发布/索引、版本修订
│   │   ├── ticket/          # 工单状态机
│   │   ├── turbo/           # 自动补库：缺口发现/调研/复核/修订/回源
│   │   ├── system/          # audit / config / dashboard / message
│   │   └── user/            # auth / account / role
│   ├── agent/               # Agent 引擎：loop/compressor/context/subagent/checkpoint
│   │   ├── llm/             # 自建 ChatModel（net/http）
│   │   ├── store/           # SQLite 记忆与执行记录
│   │   └── tools/           # kb / memory / web_search / web_fetch / 文件与 bash
│   ├── rag/                 # 自建 RAG 引擎：bm25/chunker/embedder/hybrid/rerank/crag/processor
│   ├── infra/
│   │   ├── adapter/         # LLM / Embedding / VectorStore / Rerank / Search / Fetch
│   │   ├── storage/         # StorageClient + MinIO / Local 双实现
│   │   ├── config/          # Viper：config.yaml + COGNIK_* 环境变量
│   │   ├── middleware/      # JWT / RBAC / CORS / Logger
│   │   ├── runtime/         # scheduler / tx_manager / gateway
│   │   └── database/ log/ metrics/
│   ├── parser/              # 文档解析（MinerU + 本地降级）
│   ├── router/              # 路由注册（router/admin/portal/permissions）
│   └── shared/              # dto/request|response、model、pkg（jwt/hash/errcode/response/...）
├── migrations/              # DDL + seed
├── test/                    # 外部测试包（integration/domain/rag/agent/infra/...）
├── benchmark/               # SciFact 检索 benchmark
├── models/                  # 本地重排模型
└── rerank_server.py         # cross-encoder rerank 服务
web/
├── src/app/                 # App Router（admin/ portal/ login/）+ globals.css
├── src/components/          # ui/ layout/ shared/ chat/ knowledge/
├── src/contexts/            # ChatStreamProvider
├── src/hooks/  src/lib/api/ # 自定义 Hooks 与 API 客户端
├── src/i18n/                # next-intl 配置
├── messages/{zh,en}.json    # 前端文案
└── test/                    # Playwright E2E（单测在 src/**/__tests__）
docs/                        # 顶层文档 + adr/ 专项设计（见 §5）
deploy/                      # docker-compose.yml / allinone / docker / monitoring
test/                        # 运维 QA 手册（benchmark 复用）与手动端到端脚本
Makefile                     # 本地开发命令入口
```

## 3. 开发规范

- **分层**：Handler（参数校验、响应）→ Service（业务、事务、状态机）→ Repository（数据访问），禁止跨层；`rag/`、`agent/` 不依赖 HTTP 层。
- **适配器边界**：LLM / Embedding / VectorStore / Rerank / Search 只能经 `internal/infra/adapter/`，存储只能经 `internal/infra/storage/`；禁止 Service/Handler 直连 HTTP、pgvector、MinIO。外部失败必须处理并返回 20001/20002/20003，禁止静默吞错。
- **配置**：读 `.env` / `COGNIK_*` 环境变量（Viper 合并 `config.yaml`），禁止硬编码 URL、Key、模型名、向量维度、数据库连接、JWT 密钥；系统配置页支持 .env 读写与热重载。
- **状态机**：工单与文章状态转换只在 Service 中执行，禁止直接 `UPDATE status`。
- **响应与权限**：统一 `{code, message, data}`（`shared/pkg/response`），错误码见 `shared/pkg/errcode`；后台路由必须 JWT + RBAC 权限码中间件；管理操作写 `audit_logs`。
- **RAG 降级**：单步失败不阻塞后续步骤；向量检索与 LLM 生成是核心链路，失败返回 20002/20001。
- **注释**：中文简洁注释；每个文件有文件头注释，关键函数写用途说明（可带短例），不复述代码。
- **测试**：后端放 `server/test/` 外部测试包（`_test`），禁止 mock，跑真实 PostgreSQL + pgvector（+ MinIO）；集成测试用 `-tags=integration -p 1`。前端 vitest（`web/src/**/__tests__`）+ Playwright（`web/test`）。
- **前端 i18n**：`next-intl` cookie 策略，无 URL 前缀；文案在 `web/messages/{zh,en}.json`，根 `useTranslations()` + 全路径键；客户端错误用 `ApiError.messageKey` + `translateError`；label 常量改为接收 `t` 的函数或 `labelKey`。后端 `json.message` 原样透传。
- **Markdown 安全**：`web/src/components/shared/Markdown.tsx` 是共用渲染入口；`rehype-raw` 之后必须接 `rehype-sanitize`（再 katex/highlight），schema 扩 `math` + `unwrapDisallowed`。
- **设计系统**：Linear/Vercel 工具风格，靛蓝 `#5b5bd6` + zinc 灰阶，13px 正文，中性小圆角；tokens 在 `web/src/app/globals.css`。
- **Docker 内部主机名**：用服务名（`postgres:5432`、`minio:9000`、`http://llama-cpp:8080/v1`），不用 `localhost`。

## 4. 常用命令

```bash
make dev / dev-detached   # DB + 后端(:8080) + 前端(:3000)
make dev-db / dev-server / dev-web
make dev-ai / dev-storage # 可选：llama.cpp / MinIO
make build                # 编译后端 + 前端
make test                 # 后端集成测试（需 PostgreSQL + pgvector）
make test-unit            # 前端 vitest
make lint                 # go vet + eslint
make docker-allinone      # 构建 All-in-One 镜像
make dev-stop / dev-clean
```

## 5. 文档与 TODO

所有正式文档在 `docs/`，以 `main` 分支为源：

| 文档 | 用途 |
| --- | --- |
| `docs/TODO.md` | GitHub Issues、里程碑和历史验收基线的导航 |
| `docs/ROADMAP.md` | 路线图、里程碑、技术决策 |
| `docs/PRD.md` | 产品需求与范围 |
| `docs/TECH.md` | 技术架构、接口、DDL、配置、设计系统 |
| `docs/API.md` | 接口契约（用户 / 知识 / 对话 / 工单 / 系统） |
| `docs/FLOW.md` | 业务流程与数据流（mermaid） |
| `docs/CAPACITY.md` | 容量、性能与验收测量记录 |
| `docs/adr/` | 详细设计与决策：知识搜索与更新（0001）、文本检索（0002）、Vault 同步（0003） |

- **改接口或数据模型前**先读 `docs/PRD.md` + `docs/TECH.md`，实现后同步更新 `docs/API.md`、`docs/TECH.md`、`docs/FLOW.md` 与相关 ADR。
- GitHub Issues 是唯一进度来源。开工前检查验收条件与依赖，在关联 Issue 和 PR 中记录命令、结果、跳过项与差距。本地验收与真实部署分开记录，测量数据写入 `docs/CAPACITY.md`。
- **文档纯净**：正文只写当前事实，不写 "v2 新增 / 已观测 / 保留" 等版本日期残留；图与注释必须携带信息；无死链接、死字段；正文中文、标识符保持原样。
- `reference/` 为 git-ignored 本地过程材料，不入库。

## 6. 协作纪律

- 先看文档再改代码；需求不清或存在多解时先问，不猜。
- 结论有证据：引用文件、命令或测试输出，区分已验证与未验证。
- 最小改动，跟随现有约定；抽象必须值得复杂度；清理自己产生的残留。
- 按 [贡献指南](CONTRIBUTING.zh-CN.md) 使用 `<type>/<issue>-<slug>` 分支。仅在明确授权范围内提交、推送任务分支和创建正式 PR（Ready for review）。禁止直接推送 main、强推或启用自动合并。维护者负责最终审查、合并、删除分支和清理工作树。
- 不创建未授权的文档或产物；用户说 "可以 / 都行" 不算明确同意。
- 沟通与正式文档使用中文。

## 7. 多客户端协作

Codex、Claude Code 和 Antigravity 共用本文件。领取任务前核对 Issue、关联 PR 与本地工作树，避免重复开发。接手已有任务先确认来源分支与最新提交，保留其他人的改动。下表中的 Matt Skills 按需使用，未安装时直接执行同行步骤。

| 任务 | 可选技能 | 完成条件 |
| --- | --- | --- |
| 澄清需求 | `grilling` | 先查源码与 Issue，只追问尚未明确且会改变验收结果的取舍 |
| 建模 | `domain-modeling` | 对照 [领域术语](docs/GLOSSARY.md) 明确数据归属、调用边界、失败与恢复方式 |
| 改变行为 | `tdd` | 沿公开入口复现失败，最小实现后复跑并记录结果。按第 3 节使用真实依赖，缺少服务时标记未验证 |
| 评审 | `code-review` | 对比 main 的共同祖先，逐项核对 Issue 验收条件、项目规范、权限和回退风险 |
| 提交与交接 | `pr` | 按 [PR 模板](.github/pull_request_template.md) 填写证据，核对目标 main、`isDraft=false`、提交与检查结果，未运行或等待中的检查单列 |

示例：接手 [#19](https://github.com/int2t05/Cognik/issues/19) 时，先核对前置任务和 `test/19-regression` 分支。在独立 PostgreSQL + pgvector 库复现来源查询与草稿审核失败，验证修复后跨库仍被拒绝。提交正式 PR，用 `Closes #19` 关联任务。交接时附 PR 链接、提交号、验证命令和剩余风险，等待维护者合并。
