# 0012 契约优先与 HTTP 资源

已采纳 · [决策索引](README.md) · 新架构目标

## 背景与取舍

旧接口将门户角色、数字码和存储对象带入协议。新接口按资源组织，先评审契约再并行实现，承担生成工具链的维护成本。

## 决策

contracts/openapi 管 OpenAPI 3.1、paths、schemas、examples，contracts/events 与之共享事件定义。候选 oapi-codegen、openapi-typescript、openapi-fetch 需实测 UUID、时间、联合、可空与缺省、Cookie、分页、多响应及 SSE。固定版本并提交 Go DTO、参数和服务接口、TS 路径和类型，路由绑定以验证为准。业务模型、Hook 与流控制手写，关键输入运行时验证。

同源 /api/v1，资源复数，多词路径 kebab-case、字段 snake_case。身份用 auth/sessions、me，空间资源从 workspaces/{workspace_id} 定位。成功直接返回资源，查询 200、创建 201、受理 202、无正文 204。历史按稳定唯一排序和不透明游标，items、next_cursor、has_more。确需跳页可用 page、page_size、total。

失败按 RFC 9457，type 与稳定 code 同源，附 request_id 和可选字段错误。400 格式、401 身份、403 禁止、404 缺失或隐藏、409 状态、412 前置条件、422 参数语义、429 限流、500 未知、503 必需能力故障。客户端按标识本地化。资源修改用 ETag 与 If-Match。

## 验收与回退

验证实际路由、响应和两端共享样例，篡改生成结果必须失败。新约自首次发布起评估破坏性变更、兼容窗口和回放。回退同一契约的服务与客户端，禁止直接编辑生成文件。
