# Contributing to Cognik

感谢你对 Cognik 的关注！无论是 Bug 报告、功能建议还是代码贡献，都非常欢迎。

[English](CONTRIBUTING.md)

## 开发环境设置

```bash
git clone https://github.com/int2t05/Cognik.git
cd Cognik

# 启动依赖服务（PostgreSQL + pgvector）
docker compose -f deploy/docker-compose.yml up -d postgres

# 后端
cd server
go mod tidy
go run ./cmd/main.go

# 前端（新终端）
cd web
npm install
npm run dev
```

默认账号：`admin` / `Admin@123`

## 代码规范

- **Go**：遵循标准 Go 风格（`go vet`、`golangci-lint`）
- **TypeScript**：遵循项目 ESLint 配置（`npm run lint`）
- **注释**：中文注释，解释"为什么这样做"而非重复代码逻辑
- **架构**：Handler → Service → Repository 三层分离，不允许跨层调用
- **API**：变更接口时同步更新 `docs/API.md` 文档
- **文档**：代码变更后同步更新 `docs/TECH.md`、`docs/FLOW.md`、`docs/API.md` 或对应 `docs/adr/` 记录，保持 doc/impl 一致

## 提交规范

提交信息可使用**中文或英文**，格式：`类型: 简短描述`

```
feat: 实现 BM25 混合检索
fix: 修复 pgvector 批量写入事务
docs: 更新 API 文档
test: 添加申告状态机测试
```

## 测试

Go 集成测试会清理测试表。请先准备专用的 PostgreSQL + pgvector 测试库。业务域和 RAG 处理器测试默认连接 `127.0.0.1:5432/cognik_test`，可通过 `TEST_DB_HOST`、`TEST_DB_PORT`、`TEST_DB_USER`、`TEST_DB_PASSWORD`、`TEST_DB_NAME` 和 `TEST_DB_SSLMODE` 覆盖。API 集成测试用 `COGNIK_API_TEST_DB` 指定测试库。共用同一个库时通过 `-p 1` 串行运行。

Go 进程级端到端测试使用独立的 `127.0.0.1:5432/cognik_e2e`，首次启动通过正式迁移和种子数据初始化。认证用例可用 `go test -tags=e2e ./test/e2e -run '^TestE2E_Auth_'` 单独运行。

```bash
# Go 集成测试（需 PostgreSQL + pgvector）
make test

# 前端 E2E 测试（Playwright）
cd web
npx playwright test
```

## Pull Request 流程

1. 先查 [GitHub Issues](https://github.com/int2t05/Cognik/issues)。复用已有任务或创建 Issue，明确范围、验收、依赖和验证方法。进度统一更新在 Issue，长期设计写入 docs。
2. 每个里程碑从 main 建立一个集成分支（如 `m1`）。从对应集成分支创建 `<type>/<issue>-<slug>` 分支，例如 `test/19-regression`。外部贡献者先 Fork。并行任务各用一个 worktree、独立测试库和端口，前置 PR 合并后再推进依赖任务。
3. 先复现或补回归测试，再修改实现。核对文档并运行相关测试，记录验证前后的证据、跳过原因与未验证范围。
4. AI 可在授权范围内创建 Issue、提交并推送任务分支，向对应里程碑分支发起正式 PR（Ready for review），用 `Refs #19` 关联任务。整体验收后由维护者审查里程碑到 main 的 PR，完整交付用 `Closes #编号`。附风险与回退方案。
5. AI 在原分支跟进反馈。仅当 [四项合并条件](AGENTS.md#合并条件) 全部满足时，获授权的主代理直接合并。其余交维护者审查合并。禁止直接推送 main 或强推。

## 问题反馈

- Bug 报告：使用 Bug Report Issue 模板
- 功能建议：使用 Feature Request Issue 模板
- 安全问题：请勿公开 Issue，直接联系维护者
