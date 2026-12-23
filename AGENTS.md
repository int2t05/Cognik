# Cognik 开发约定

Cognik 是私有部署的 Agentic RAG 知识库平台，支持知识问答、审核发布、自动补库与人工工单。

- 后端用 Go 1.26、Gin、GORM 和 PostgreSQL + pgvector。会话与执行记录仍存于 SQLite。
- 前端用 Next.js 16、React 19、TypeScript、SWR、next-intl 和 Tailwind CSS v4。

## 目录与索引

- [server/cmd/main.go](server/cmd/main.go) 装配服务，[server/internal/](server/internal/) 包含业务、Agent、RAG 和基础设施。
- [web/src/](web/src/) 包含页面、组件和客户端状态，[deploy/](deploy/) 包含部署与隔离环境。
- [docs/](docs/README.md) 导航区分目标设计与当前运行行为。[CODING_STANDARDS.md](CODING_STANDARDS.md) 收录现有前后端编码与测试约定。

## 常用命令

安装依赖后在仓库根目录运行，入口见 [Makefile](Makefile)。

| 命令 | 用途 |
| --- | --- |
| `make dev-server`、`make dev-web` | 分两个终端启动后端和前端。后端会先通过 Docker Compose 启动 PostgreSQL |
| `make lint` | Go vet 与前端 ESLint |
| `make test-unit` | 仅前端 Vitest |
| `go -C server test ./cmd ./test/infra/runtime -count=1` | 后端启停与运行时回归 |
| `make build` | 构建 Go 后端和 Next.js 前端 |

## 硬约束

- 后端启动默认迁移并初始化数据库。运行 `make test` 前按[测试指南](docs/engineering/testing.md)核实两套连接均指向专用临时库，集成测试会清表。
- 后台操作须鉴权、校验资源权限并记录审计。密钥不得提交到仓库或写入日志。
- 破坏性操作、生产变更和推送须事先明确授权。禁止强推、直接推送 main 或擅自清理分支和工作树。

## 协作与角色分工

长期事实归 `docs/`，[GitHub Issues](https://github.com/int2t05/Cognik/issues) 管 Spec、Ticket、依赖和验收进度。不建 `.scratch/`。[GLOSSARY](docs/GLOSSARY.md) 和 [ADR](docs/adr/README.md) 先提案，维护者确认后落盘。

每个任务从最新 `main` 切出短期分支（如 `<type>/<issue>-<slug>`），远程仅长期保留 `main`，任务 PR 统一以 `main` 为目标分支，合入后删除远程与本地临时分支。详见[分支工作流](docs/engineering/workflow.md)。

- **主代理（协调与决策）**：拆解 Spec / Ticket、派单、核验整合结果、复核截图与证据、管理 PR 合入与收尾清理；不亲自堆大段实现。
- **开发代理**：优先使用 `Codex CLI`（固定 `-s workspace-write`，禁用已废弃 `--full-auto`），其次主代理开发子代理；若沙箱内无法跑验证命令，直接交回外部测试链路。
- **审查与测试代理**：另派独立子代理（严禁实现代理自审），负责沙箱外回归与双轴 `code-review`（Standards + Spec），结论与勾选状态**必须回写 PR 正文**，不得留「待审查」占位。
- **深模块与视觉反馈**：新增测试穿过模块窄接口（seam）验证外部行为与契约，避免耦合私有实现；涉及 UI / 交互改动须运行端到端校验并**逐张打开截图**核查裁切、错位、重叠与对比度，结论写入 PR 正文 `Evidence`。

## 合并条件与收尾清理

仅当以下四项全部满足时，主代理自动合并小型双向门任务 PR。任一不满足或证据不足，贴 `needs-design` 交维护者审查合并。

1. `code-review` 的项目规范（Standards）与 Issue 验收（Spec）双轴通过且已回写 PR 正文。涉及外部服务或生产时加查安全。
2. 最新提交的 CI 类型检查、lint、测试和构建全部通过，无缺失、跳过或等待项；涉及 UI 改动已完成截图视觉验收无异常。
3. 纯双向门，可低成本回滚。涉及数据库结构迁移、权限、计费、依赖主版本升级或破坏性对外接口变更均转人工。
4. 净改动不超过 300 行，且仅涉及局部模块。

**合入后彻底清理（授权范围内标准动作）**：`gh pr merge --delete-branch` → 确认无未合入/未提交改动后卸载对应任务工作树 → `git worktree prune` → `git fetch --prune origin` → 删除已合入本地临时分支 → 清理临时构建/日志产物（`web/.next`、`server/bin`、`.cognik/logs/*.log`），保留 `.cognik/agent.db` 等本地数据。
