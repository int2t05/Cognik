# Cognik 编码规范

适用于当前实现。重构目标见 [ADR](docs/adr/README.md)，各模块切换时同步更新对应规范。

## Go 后端

- 按 Handler → Service → Repository 分工。Handler 解析请求并映射响应，Service 决定授权、状态转换与事务，Repository 执行数据访问。禁止绕过业务层直接更新状态。
- 后台路由使用 JWT 与 RBAC，参考[路由注册](server/internal/router/admin.go)。操作前校验目标资源归属，管理操作写审计。
- HTTP 响应使用 [response](server/internal/shared/pkg/response/response.go) 和 [errcode](server/internal/shared/pkg/errcode/errcode.go)。可选能力按契约降级，必需模型、检索、存储不可用分别映射 20001、20002、20003。
- Agent 和 RAG 不依赖 HTTP 层。模型、向量、重排、搜索及抓取走受控适配器，文件经 `StorageClient`。Handler 与 Service 不直连外部 HTTP、pgvector 或 MinIO。
- [配置加载器](server/internal/infra/config/config.go) 用 Viper 合并 [config.yaml](server/internal/infra/config/config.yaml) 和 `COGNIK_*`。连接、密钥、模型名及向量维度从配置读取。Compose 内使用服务名。
- 文件头与关键函数用简短中文说明职责。

## Web 前端

- 复用[设计令牌](web/src/app/globals.css)。文案同步更新[中文](web/messages/zh.json)和[英文](web/messages/en.json)，使用根 `useTranslations()` 与完整键。
- 客户端错误使用 `ApiError.messageKey`，展示时调用 [translateError](web/src/lib/api/error.ts)，避免按错误文本分支。
- 复用 [Markdown](web/src/components/shared/Markdown.tsx)。解析原始 HTML 后先清洗，再处理公式与代码高亮。

## 回归测试

- 从公开入口复现行为变更。当前后端新增测试放 [server/test/](server/test/)，使用外部测试包，禁用 mock。集成测试使用 `-tags=integration -p 1`，按需连接真实 MinIO。
- 业务测试读取 `TEST_DB_NAME`，API 测试读取 `COGNIK_API_TEST_DB`。按[测试指南](docs/engineering/testing.md)逐一核对主机、端口与库名，不得指向开发业务库或生产库。
- 前端逻辑与组件用 Vitest，用户路径用 [Playwright](web/playwright.config.ts)。分别记录实际通过和未执行的场景。
