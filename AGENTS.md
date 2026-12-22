# Cognik 开发约定

Cognik 是私有部署的 Agentic RAG 知识库平台，覆盖问答、知识发布、自动补库、人工工单和权限管理。后端为 Go 1.26、Gin、GORM、PostgreSQL + pgvector，执行记录仍使用 SQLite。前端为 Next.js 16、React 19、TypeScript、SWR、next-intl 和 Tailwind v4。

## 先查现状

先读[文档导航](docs/README.md)，查 [GitHub Issues](https://github.com/int2t05/Cognik/issues)、关联 PR、分支 HEAD 和 `git worktree list`。先确认要解决的问题，再选方案。查过代码、日志和文档后，只追问影响范围、验收或回退的取舍。

| 入口 | 用途 |
| --- | --- |
| [启动装配](server/cmd/main.go)、[后端模块](server/internal/)、[前端](web/src/) | 核实现状，对照[技术架构](docs/TECH.md)、[业务流程](docs/FLOW.md)与 [API](docs/API.md) |
| [产品需求](docs/PRD.md)、[领域术语](docs/GLOSSARY.md)、[系统设计](docs/TECH.md) | 区分现状和目标。改接口或模型前读需求、技术架构、[模块地图](docs/adr/0004-module-boundaries.md)与[接口契约](docs/API.md) |
| [开发工作流](docs/engineering/workflow.md)、[回归验收](docs/engineering/testing.md)、[部署](deploy/README.md) | 任务分流、并行隔离、真实测试与交接 |

## 文档和任务

- 长期事实归 `docs/`。领域术语与 `docs/adr/` 先提案，维护者敲定后再写入。具体设计取舍只在 ADR 维护，一级文档写稳定边界，现行接口、流程与配置明细归 `docs/runtime/`。调研可先写入 `docs/research/` 再抽审。GitHub Issues 管父规格、子任务、依赖、验收讨论和进度，不建 `.scratch/`。
- 明确的小改动直接复现和验证。高不确定性先调研或做原型。跨模块或预计超过约 150K tokens 的任务先拆 Spec 和 Tickets，写明范围外事项与阻塞关系。落盘后默认暂停等维护者确认，再新开会话或手动 `/compact`，按依赖执行 `implement-spec`。
- 实现偏离设计时，同一 PR 回写受影响的需求、架构、流程、契约与验收文档，说明原因。无影响也写明依据。仅当目录、命令、硬约束或导航变化时更新本文件。正式文档与沟通使用中文，标识符保留原文。

## 实现边界

- Handler → Service → Repository。状态转换、授权与事务在业务层完成，禁止跨层或直接更新状态。后台路由用 JWT + RBAC，管理操作写审计。统一使用 `shared/pkg/response` 和 `errcode`。
- Agent 与 RAG 不依赖 HTTP 层。模型、向量、重排、搜索与抓取通过受控适配器，文件经 `StorageClient`。Service 和 Handler 不直连外部 HTTP、pgvector 或 MinIO。可选步骤失败按契约降级，必需 AI、检索、存储失败分别映射 20001、20002、20003。
- 配置经 Viper 合并 `config.yaml` 与 `COGNIK_*`，禁止硬编码连接、密钥、模型名或向量维度。Compose 内使用服务名。代码文件头与关键函数用简洁中文说明用途。
- 前端沿用 [设计令牌](web/src/app/globals.css)。双语文案同步更新 `web/messages/{zh,en}.json`，用根 `useTranslations()` 与完整键，错误用 `ApiError.messageKey` 和 `translateError`。共用 [Markdown 渲染](web/src/components/shared/Markdown.tsx)，raw 后必须 sanitize，再做数学与高亮处理。

## 开发与验证

从仓库根目录运行 [Makefile](Makefile) 的 `make dev`、`make lint`、`make test-unit`、`make build`。后端 `make test` 可能清空数据，先按[测试指南](docs/engineering/testing.md)核实独立 PostgreSQL + pgvector 临时库。

- 行为变更先从公开入口复现，再最小实现并回归。后端测试放 `server/test/` 外部测试包，禁用 mock，按需接真实 MinIO，集成测试用 `-tags=integration -p 1`。前端用 Vitest 和 Playwright。
- 主代理分配唯一写入范围，固定共享契约，整合后复验。独立任务隔离工作树、端口和测试库。按[贡献指南](CONTRIBUTING.zh-CN.md)用 `<type>/<issue>-<slug>` 分支，按授权提交、推送任务分支并向 main 提正式 PR（`isDraft=false`）。
- 使用 `pr` 或[模板](.github/pull_request_template.md)注明 `Closes` 或 `Refs`、门类型、影响范围、验证证据、未验项和回滚方式。交接附 Issue、PR、HEAD、实测命令与剩余风险，区分本地、CI 与部署结果。技能不可用时按工作流执行同等步骤。

## 合并条件

以下四项全部满足时主代理直接合并。任一不满足或证据不足，交维护者审查合并。

1. `code-review` 双轴通过，分别对照项目规范（Standards）和 Issue 验收条件（Spec）。涉及外部服务或生产时加查安全。
2. 最新提交的 CI 类型检查、lint、测试与构建全部通过。缺失、跳过或等待中均不算通过。
3. 纯双向门，能低成本回滚。涉及 schema 迁移、权限、计费、依赖主版本升级或破坏性对外接口变更均转人工。
4. 净改动不超过 300 行且仅涉及局部模块。

净改动超过约 1500 行或混有单向门时优先拆成有依赖顺序的 PR（Stacked PRs），先合可回退部分，最后处理单向门，按需加功能开关。禁止强推、直接推送 main 或擅自清理分支及工作树。破坏性操作与生产发布须另获明确授权。
