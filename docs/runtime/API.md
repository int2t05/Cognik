# 现行实现参考 · API

[产品边界](../PRD.md) · [系统设计](TECH.md) · [业务流程](FLOW.md) · [验收清单](../TODO.md) · [请求与响应实现](../../server/internal/shared/pkg/response/response.go)

接口前缀为 `/api/v1`，使用 RESTful JSON。需要登录的请求携带访问令牌：`Authorization: Bearer <access_token>`。

## 通用约定

### 响应结构

成功响应：

```json
{ "code": 0, "message": "success", "data": { } }
```

分页接口的 `data` 为当前页列表，`total`、`page`、`page_size` 位于顶层：

```json
{ "code": 0, "message": "success", "data": [ ], "total": 100, "page": 1, "page_size": 10 }
```

错误响应的 `code` 为业务错误码，HTTP 状态码按错误码映射；响应头 `X-Request-ID` 为本次请求标识（可由客户端传入，否则生成 UUID）。

| 错误码 | HTTP | 含义 |
| --- | --- | --- |
| 0 | 200 | 成功 |
| 10001 | 401 | 未登录、访问令牌无效或登录会话已失效 |
| 10002 | 403 | 无权限、账号不可用或操作受保护对象 |
| 10003 | 400 | 参数校验失败、业务状态不允许或并发变更 |
| 10004 | 404 | 资源不存在 |
| 10005 | 409 | 资源冲突或版本已变化 |
| 10006 | 400 | 用户已被冻结 |
| 10007 | 400 | 用户已处于正常状态 |
| 20001 | 503 | AI 服务不可用 |
| 20002 | 503 | RAG 服务不可用 |
| 20003 | 503 | 存储服务不可用 |
| 99999 | 500 | 未预期错误或依赖未初始化 |

### 认证与分页

访问令牌默认有效 2 小时（`COGNIK_JWT_ACCESS_EXPIRE`），刷新令牌与会话绑定、默认 7 天（`COGNIK_JWT_REFRESH_EXPIRE`）。服务在每次请求时校验令牌、登录会话、账号状态和当前角色权限，权限变更与冻结即时生效。登录、刷新、登出与修改密码见[认证接口](#认证接口)。

分页参数：`page` 默认 1；`page_size` 默认 10，取值上限 100。

### 权限码

后台接口由权限码控制，常量定义在 [role/service.go](../../server/internal/domain/user/role/service.go)，路由检查在 [admin.go](../../server/internal/router/admin.go)。用户拥有其全部角色的权限并集；`RequirePermission` 支持精确匹配、`前缀:*` 和 `*` 通配。

| 权限码 | 用途 |
| --- | --- |
| `user:manage` | 用户、角色与菜单管理 |
| `ticket:read` | 工单列表与详情 |
| `ticket:write` | 工单状态流转、处理记录、知识候选、批量删除与批量关闭 |
| `knowledge:read` | 知识库、文章、历史版本、文档状态与共享附件读取 |
| `knowledge:write` | 知识库/文章编辑、文档与附件上传、在线重建、重试与删除 |
| `knowledge:review` | 审核、发布、停用、启用、恢复历史版本与恢复复查 |
| `dashboard:read` | 看板统计、趋势与导出 |
| `audit:read` | 审计日志查询与批量删除 |
| `system:config` | 系统配置读写与 Turbo 开关 |

`ticket:manage`、`knowledge:create`、`knowledge:manage` 仍保留在角色权限白名单中，但当前路由不直接检查这三个权限码；种子数据中的系统管理员角色同时拥有上述细粒度权限。

### 健康检查与公开端点

| 路径 | 说明 |
| --- | --- |
| `GET /health` | 存活探针，返回 `{"status":"ok"}` |
| `GET /readyz` | 就绪探针，校验数据库连通性；正常返回 `{"status":"ready"}`，不可达返回 503 与 `{"status":"not ready","error":"..."}` |
| `GET /api/v1/public/configs/:key` | 公开配置，仅 `app_name` 可读 |
| `GET /api/v1/public/images/:filename` | 解析器提取的公开图片，无需认证 |
| `GET /api/v1/config/upload` | 上传限制与允许类型，仅需登录 |

### 模块索引

| 业务域 | 章节 |
| --- | --- |
| 用户与权限 | [认证接口](#认证接口)、[用户管理接口](#用户管理接口)、[角色与菜单接口](#角色与菜单接口) |
| 知识库 | [知识库接口](#知识库接口) |
| 对话 | [对话接口](#对话接口) |
| 工单 | [工单接口](#工单接口) |
| 系统 | [系统接口](#系统接口) |

## 用户域

### 认证接口

[认证、会话与权限流程](FLOW.md#认证会话与权限) · [请求字段](../../server/internal/shared/dto/request/auth.go)

接口前缀为 `/api/v1/auth`。修改密码使用访问令牌，刷新和登出使用刷新令牌。

| 方法与路径 | 认证 | 用途 |
| --- | --- | --- |
| `POST /api/v1/auth/login` | 无 | 登录并返回令牌、用户信息、角色、权限与菜单树 |
| `POST /api/v1/auth/refresh` | 刷新令牌 | 签发新的访问令牌 |
| `POST /api/v1/auth/me/logout` | 刷新令牌 | 撤销该刷新令牌所属会话 |
| `POST /api/v1/auth/me/change-password` | 访问令牌 | 修改密码并撤销该账号全部会话 |

#### 登录

```http
POST /api/v1/auth/login
Content-Type: application/json

{ "username": "admin", "password": "Admin@123" }
```

`username`、`password` 必填。成功返回：

| 字段 | 说明 |
| --- | --- |
| `access_token` | 访问令牌，默认有效期 `COGNIK_JWT_ACCESS_EXPIRE`（2 小时） |
| `refresh_token` | 刷新令牌，与会话绑定，有效期 `COGNIK_JWT_REFRESH_EXPIRE`（默认 7 天） |
| `user` | `id`、`username`、`real_name`、`phone`、`email`、`first_login` |
| `roles` | 角色名数组 |
| `permissions` | 当前角色权限并集 |
| `menus` | 菜单树，元素含 `id`、`name`、`path`、`icon`、`parent_id`、`sort_order`、`type`、`children` |

系统管理员角色返回全部菜单；其他角色按 `role_menus` 聚合。登录成功会清除该账号的失败计数并创建会话。

**登录限制**：各实例共享 PostgreSQL 中的失败窗口。同一用户名在 3 分钟内累计 5 次凭据失败后拒绝后续尝试；首次失败开始计时，窗口过期后重新计数。同一账号的并发登录串行处理，后到请求返回稍后重试。

| code | HTTP | 场景 |
| --- | --- | --- |
| 10003 | 400 | 用户名或密码错误、登录失败次数过多、同账号正在登录 |
| 10002 | 403 | 账号已冻结 |
| 99999 | 500 | 查询或令牌生成失败 |

#### 刷新令牌

```http
POST /api/v1/auth/refresh
Content-Type: application/json

{ "refresh_token": "<refresh_token>" }
```

校验刷新令牌类型、签名及对应 `auth_sessions` 会话是否有效（未过期、未登出、未改密）。成功返回与登录相同的结构：新的访问令牌、原刷新令牌及当前用户、角色、权限、菜单。刷新令牌本身不续期，会话到达登录时确定的过期时间后需重新登录。

| code | HTTP | 场景 |
| --- | --- | --- |
| 10001 | 401 | 刷新令牌无效、类型错误或对应会话已失效 |
| 10002 | 403 | 账号不可用 |
| 10003 | 400 | 缺少 `refresh_token` |
| 99999 | 500 | 查询失败 |

#### 修改密码

```http
POST /api/v1/auth/me/change-password
Authorization: Bearer <access_token>
Content-Type: application/json

{ "old_password": "Admin@123", "new_password": "NewPass456" }
```

新密码长度 8–32 个字符，须同时包含大写字母、小写字母和数字，且不能与旧密码相同。服务在事务中锁定账号、复核旧哈希仍匹配后更新密码并删除该账号的全部会话；成功后所有设备都需要用新密码重新登录。

| code | HTTP | 场景 |
| --- | --- | --- |
| 10001 | 401 | 未登录、令牌无效或账号信息已变更 |
| 10003 | 400 | 缺少字段、旧密码错误、新旧密码相同或不符合密码策略 |
| 99999 | 500 | 查询或更新失败 |

#### 登出

```http
POST /api/v1/auth/me/logout
Content-Type: application/json

{ "refresh_token": "<refresh_token>" }
```

按刷新令牌中的会话 ID 与用户 ID 删除该会话，该会话已签发的访问令牌和刷新令牌随即失效，同账号其他会话不受影响。重复登出、无效或过期的刷新令牌均返回成功。

| code | HTTP | 场景 |
| --- | --- | --- |
| 10003 | 400 | 缺少 `refresh_token` |
| 99999 | 500 | 撤销会话失败 |

### 用户管理接口

[认证、会话与权限流程](FLOW.md#认证会话与权限) · [请求字段](../../server/internal/shared/dto/request/user.go)

前缀 `/api/v1/admin/users`，需要权限 `user:manage`。密码策略统一为 8–32 个字符，须同时包含大写字母、小写字母和数字。

| 方法与路径 | 用途 |
| --- | --- |
| `GET /` | 分页查询用户，支持 `page`、`page_size`、`keyword` |
| `POST /` | 创建用户 |
| `GET /:id` | 用户详情 |
| `PUT /:id` | 更新基本信息并全量替换角色 |
| `PATCH /:id/freeze` | 冻结用户 |
| `PATCH /:id/unfreeze` | 恢复用户 |
| `POST /batch-delete` | 批量删除用户 |

#### 查询用户

```http
GET /api/v1/admin/users?page=1&page_size=10&keyword=admin
```

`keyword` 模糊匹配用户名与姓名。`data` 为 `UserDetailResponse` 数组，顶层附 `total`、`page`、`page_size`。列表项包含 `id`、`username`、`real_name`、`phone`、`email`、`status`（1 正常、2 冻结）、`first_login`、`roles`（角色名数组）、`created_at`、`updated_at`。

`GET /api/v1/admin/users/:id` 额外返回 `role_ids`（角色 ID 数组）；无效 ID 返回 10003，不存在返回 10004。

#### 创建与更新

```http
POST /api/v1/admin/users
Content-Type: application/json

{
  "username": "newuser",
  "password": "NewUser123",
  "real_name": "新用户",
  "phone": "13800001000",
  "email": "newuser@cognik.local",
  "role_ids": [2]
}
```

`username`、`password`、`real_name`、`phone` 必填；`phone` 为 11 位大陆手机号，`email` 可选但须符合邮箱格式，`role_ids` 省略时不分配角色。新用户 `first_login` 为 `true`，返回 `data: null`。

| code | HTTP | 场景 |
| --- | --- | --- |
| 10003 | 400 | 参数校验失败或密码不符合策略 |
| 10005 | 409 | 用户名已存在 |

```http
PUT /api/v1/admin/users/:id
Content-Type: application/json

{ "real_name": "新姓名", "phone": "13800001001", "email": "updated@cognik.local", "role_ids": [2] }
```

`real_name`、`phone` 必填；`role_ids` 为全量替换（省略或空数组会清空角色），只更新基本信息，不修改密码。更新、冻结与删除在事务中锁住系统管理员角色行，保证至少保留一个状态正常的系统管理员，否则返回 10003。错误：10003、10004。

#### 冻结与恢复

- `PATCH /api/v1/admin/users/:id/freeze`：状态 1 → 2。不能冻结自己（10003）；不能冻结最后一个正常系统管理员（10003）；用户不存在 10004；重复冻结返回 10006。冻结后登录被拒（10002），已有令牌的后续请求返回 10001。
- `PATCH /api/v1/admin/users/:id/unfreeze`：状态 2 → 1。用户不存在 10004；已处于正常状态返回 10007。

#### 批量删除

```http
POST /api/v1/admin/users/batch-delete

{ "ids": [1, 2, 3] }
```

`ids` 必填且至少一项；不能删除自己（10003），同样受最后管理员保护。返回 `{"deleted": n}`，按实际删除的用户逐条写入 `user.delete` 审计。

### 角色与菜单接口

[认证、会话与权限流程](FLOW.md#认证会话与权限) · [请求字段](../../server/internal/shared/dto/request/role.go)

前缀 `/api/v1/admin`，所有接口需要权限 `user:manage`。可写入的权限码集合见[权限码](#权限码)，传入白名单之外的权限码返回 10003。

#### 预设角色

种子数据（[seed_essential.sql](../../server/migrations/seed_essential.sql)）包含以下角色。角色带 `is_system` 标志，当前种子角色均为普通角色；`is_system=true` 的角色不可删除。

| 角色 | 说明 | 种子中的权限 |
| --- | --- | --- |
| 系统管理员 | 系统全局管理 | 全部 12 个权限码；必须保留角色名和 `user:manage` |
| 团队成员 | 处理工单和回访 | `ticket:read`、`ticket:write`、`knowledge:read`、`knowledge:write` |
| 知识库管理员 | 维护和审核知识 | `knowledge:read`、`knowledge:write`、`knowledge:create`、`knowledge:manage`、`knowledge:review` |
| 普通成员 | 门户端用户 | 无后台权限 |

非系统角色也可作为组织成员组：创建知识库时传 `organization_id` 指定本人所属的非系统角色即可创建组织库。

| 方法与路径 | 用途 |
| --- | --- |
| `GET /roles` | 分页查询角色，支持 `page`、`page_size`、`keyword` |
| `POST /roles` | 创建角色 |
| `GET /roles/:id` | 角色详情 |
| `PUT /roles/:id` | 更新角色与权限 |
| `DELETE /roles/:id` | 删除角色 |
| `GET /menus` | 全部菜单 |
| `PUT /roles/:id/menus` | 全量替换角色菜单绑定 |

角色对象字段：`id`、`name`、`description`、`permissions`（字符串数组）、`is_system`、`created_at`、`updated_at`。

- **列表**：`keyword` 模糊匹配名称与描述，按 `id` 倒序；`data` 为角色数组，顶层附分页字段。
- **创建**：`name` 必填，`description`、`permissions` 可选；权限逐项校验白名单。返回 `data: null`。错误：10003、10005（角色名已存在）。
- **详情**：无效 ID 返回 10003，不存在返回 10004。
- **更新**：`name` 必填，`description`、`permissions` 全量替换。系统管理员角色不能改名或移除 `user:manage`（10002）。错误：10003、10004、10005（角色名冲突）。
- **删除**：`is_system=true` 的角色返回 10002；角色不存在 10004；仍有用户关联时返回 10005。

```http
GET /api/v1/admin/menus
```

返回全部菜单，按 `sort_order`、`id` 升序；字段为 `id`、`name`、`path`、`icon`、`parent_id`、`sort_order`、`type`。菜单决定后台入口展示，接口权限仍由角色权限码决定。

```http
PUT /api/v1/admin/roles/:id/menus
Content-Type: application/json

{ "menu_ids": [1, 2, 3] }
```

`menu_ids` 必填且不能为空，所有 ID 必须存在；服务在事务中先删后插，全量替换该角色的菜单绑定。错误：10003（参数缺失或菜单不存在）、10004（角色不存在）。

## 知识库接口

[文章与索引流程](FLOW.md#知识库文章发布与索引) · [请求字段](../../server/internal/shared/dto/request/knowledge.go)

文章有两个独立状态：`status` 为审核与发布状态（0 已停用、1 草稿、2 待审核、3 已通过、4 已发布、5 已驳回），`process_status` 为索引处理状态（`pending`、`processing`、`parsing`、`chunking`、`contextual`、`embedding`、`indexing`、`completed`、`failed`）。检索只使用已发布且索引完成的当前版本。

### 个人库

前缀 `/api/v1/portal/knowledge-bases`，仅需登录，账号来自登录凭证。目录返回当前账号可见的共享、个人和组织库，字段为 `scope`（`shared`、`personal`、`organization`）、`id`、`name`、`description`。

| 方法与路径 | 契约 |
| --- | --- |
| `POST /personal` | 幂等开通个人库，重复请求返回同一库的 `id`、`name`、`scope`；个人库固定为纯文本模式 |
| `POST /:kb_id/notes` | 请求体 `title`、`content`。标题不超过 255 字，正文不超过 1 MiB。保存为已发布并完成本地分块的笔记，返回 `id`、`version` |
| `GET /:kb_id/notes/:note` | 读取 `id`、`title`、`content`、`version`；不可用返回 10004 |
| `PUT /:kb_id/notes/:note` | 请求体 `content`、`version`；版本不一致返回 10005，重新读取合并后提交；标题保持不变，返回新 `id`、`version` |
| `POST /:kb_id/assets` | `multipart/form-data` 提交 `file`，单个上限 8 MiB；文件名不超过 255 字符且不含路径或控制字符；返回 `id`、`name`、`created_at` |
| `GET /:kb_id/assets` | 按创建时间倒序返回最近 100 项附件元数据 |
| `GET /:kb_id/assets/:asset` | 按 UUID 下载附件，每次核对库归属；响应带 `Content-Disposition: attachment`、`Cache-Control: private, no-store`、`X-Content-Type-Options: nosniff` |

个人笔记直接保存并索引（无独立待审核流程），正文与分块在同一事务提交；附件不会自动转成可检索内容。访问非本人或非个人库返回 10004。

### 管理端：知识库

前缀 `/api/v1/admin`。读接口需要 `knowledge:read`，写与删除需要 `knowledge:write`，审核与发布类接口需要 `knowledge:review`。

| 方法与路径 | 权限 | 契约 |
| --- | --- | --- |
| `GET /knowledge-bases` | read | 返回可见知识库数组；`keyword` 模糊匹配名称与描述。字段：`scope`、`id`、`name`、`description`、`text_only`、`embedding_model`、`vector_dimension`、`article_count`、`created_by`、`created_at`、`updated_at` |
| `POST /knowledge-bases` | write | `name` 必填；可传 `description`、`text_only`、`embedding_model`、`organization_id`。传 `organization_id` 时创建人须是该非系统角色的成员，组织库固定 `text_only=true`，省略时创建共享库。返回 `data: null` |
| `PUT /knowledge-bases/:id` | write | 更新 `name`（必填）、`description`、`text_only`（省略保持原值，非共享库强制为 true）、`embedding_model`；归属不可修改 |
| `DELETE /knowledge-bases/:id` | write | 同一事务删除分块、文章、Vault 映射与知识库；失败回滚 |

错误：10003、10004、10005（同名知识库冲突或并发变更）。`article_count` 统计该库非停用文章数。

### 管理端：文章

| 方法与路径 | 权限 | 契约 |
| --- | --- | --- |
| `GET /knowledge-bases/:kb_id/articles` | read | 支持 `page`、`page_size`、`keyword`（标题或标签）、`status`（-1 全部）、`source_type`（1 手动、2 上传、3 深度研究，0 全部）、`process_status`；`data` 为文章数组，顶层附分页字段，按 ID 倒序 |
| `POST /knowledge-bases/:kb_id/articles` | write | `title`、`content` 必填；可传 `source_type`（默认 1）、`article_type`、`tags`。同库标题唯一。创建为草稿（1），返回文章对象（含 `id`） |
| `GET /articles/:id` | read | 文章详情，在列表字段基础上附带 `chunks`（`id`、`kb_id`、`content`、`chunk_index`、`embedding_model`、`vector_dimension`、`created_at`） |
| `PUT /articles/:id` | write | 请求体 `title`、`content` 必填，可传 `article_type`、`tags`。仅草稿、驳回、停用状态可编辑；停用文章编辑后回到草稿。同库标题唯一 |
| `DELETE /articles/:id` | write | 事务删除文章及分块，异步清理存储中的草稿与发布正文；任意状态可删除 |

文章字段：`id`、`kb_id`、`kb_name`、`title`、`content`、`tags`、`status`、`status_text`、`source_type`、`source_type_text`、`article_type`、`file_type`、`minio_path`、`word_count`、`chunk_count`、`process_status`、`process_error`、`serving_previous_index`、`created_by`、`created_by_name`、`reviewed_by`、`published_by`、`published_by_name`、`review_comment`、`created_at`、`updated_at`。`serving_previous_index` 表示在线重建运行或失败期间仍在召回上一版索引。

错误：10003（参数、状态或嵌入模型配置不允许）、10004、10005（同库标题重复或并发版本变化）。发布、重建与文件保存失败可返回 20001/20002/20003。

### 审核与发布

以下路径接在 `/api/v1/admin/articles/:id` 后，除 `submit-review` 与 `reindex` 使用 `knowledge:write` 外均使用 `knowledge:review`。

| 操作 | 结果 |
| --- | --- |
| `POST /submit-review` | 草稿（1）提交为待审核（2）；其他状态返回 10003 |
| `POST /review` | 请求体 `approved`、`review_comment`。仅待审核可审核；通过为 3；驳回为 5 且必须填写意见。审核结论、`knowledge.review` 审计与作者站内消息同事务提交；并发版本冲突返回 10005 |
| `POST /publish` | 审核通过（3）可发布：登记状态 4 并提交异步索引。共享库文章 `article_type` 缺失或非法时调用模型补全并创建【元数据复核】工单，补全失败按 `guide` 处理。正文上传失败返回 20003 |
| `POST /reindex` | 已发布且索引完成的文章可在线重建：保留旧分块继续服务，成功后同事务切换；状态不符、重复入队或缺少旧分块返回 10005。处理失败可调用文档重试接口 |
| `POST /disable` | 已发布（4）→ 已停用（0）：保留分块供再次启用，清空处理状态与分块计数，把已发布正文复制为草稿版本并写入 `knowledge.disable` 审计 |
| `POST /enable` | 已停用（0）→ 已发布（4）：复用发布管道，重新处理并建立索引 |

### 历史正文与恢复

| 方法与路径 | 权限 | 契约 |
| --- | --- | --- |
| `GET /articles/:id/revisions?before=0` | read | `before` 为排他版本游标。返回 `current_version`（在线处理版本）、`checks_paused`（人工恢复后是否暂停自动复查）、`entries`（倒序，最多 10 项，含 `version`、`content`、`created_at`）与 `has_more`；不返回内部取证数据 |
| `POST /articles/:id/revisions/:version/restore` | review | 请求体 `{"expected_version": 9}`。仅已发布、索引完成、仍关联当前 Turbo 工单版本且版本一致的文章可恢复；目标历史不存在返回 10004，当前版本或状态不符返回 10005。恢复会保存当前快照，切换正文、来源证据与索引，并暂停该文章的自动复查；不回退版本号，标题与标签保持不变 |
| `POST /articles/:id/revisions/:version/resume-checks` | review | 路径版本取自 `current_version`。确认重启来源复查，写入审计并安排排期；版本过期或重复提交返回 10005。全局 Turbo 关闭时不立即执行 |

### 文档上传与处理

```http
POST /api/v1/admin/knowledge-bases/:kb_id/documents/upload
Content-Type: multipart/form-data
```

`files` 字段可提交多文件（最多 10 个），可选表单字段 `tags`（逗号分隔）。仅共享库支持文件上传；私库返回 10003。服务按 MIME 与扩展名识别类型，支持 `pdf`、`docx`、`xlsx`、`pptx`、`md`、`txt` 与图片 `jpg`、`png`、`gif`、`bmp`、`webp`，大小与类型限制取自上传配置（默认单文件 50 MB）。每个文件独立处理：解析正文、创建草稿文章并生成 `source=3` 的【文档复核】工单；分块与向量化在发布时执行。返回 `data.documents`，每项含 `article_id`、`file_name`、`file_size`、`file_type`、`process_status`、`success`、`error_msg`。

| 方法与路径 | 权限 | 契约 |
| --- | --- | --- |
| `GET /knowledge-bases/:kb_id/documents/:id/status` | read | 返回 `article_id`、`file_name`、`process_status`、`process_error`；不属于该库返回 10004 |
| `POST /knowledge-bases/:kb_id/documents/:id/retry` | write | 仅 `process_status=failed` 可重试，重新提交当前版本处理；其他状态返回 10003，文章不属于该库或不存在返回 10004 |

### 文件服务

| 完整路径 | 权限/认证 | 用途 |
| --- | --- | --- |
| `GET /api/v1/config/upload` | 登录 | 返回 `max_upload_size_kb`、`max_upload_size`、`allowed_types`、`max_files` |
| `POST /api/v1/admin/files/upload?article_id=123` | `knowledge:write` | 提交单文件 `file`，仅共享库文章可用；文件限制同上传配置。文件名改为 UUID 加原扩展名，返回 `url` 与 `filename` |
| `GET /api/v1/admin/files/article-assets/:filename` | `knowledge:read` | 读取文章附件，文件名禁止路径分隔符、冒号与控制字符；支持 Range 与条件请求；可预览的栅格图像内联返回，其余强制附件下载 |
| `GET /api/v1/public/images/:filename` | 无 | 解析器提取的公开图片（全局 `image/` 目录，内容寻址），支持 Range 与条件请求 |

文件服务错误：10003（文件名非法或文件类型不允许）、10004（文件不存在）、20003（存储服务不可用）。

## 对话接口

[问答执行与恢复](FLOW.md#问答执行与恢复) · [请求字段与存储实现](../../server/internal/domain/chat/session/handler.go)

对话数据保存在 SQLite。所有接口均需要 `Authorization: Bearer <token>`，会话操作限于所有者。会话不存在或属于其他用户时统一返回未找到。

### 会话

绑定库的会话禁用联网、跨库写入、全局记忆及后台补库。问题、引用和可选的 AGENTS.md 偏好仍会发送给当前对话模型。撤销成员资格后拒绝详情、工具记录、流重连和启动恢复。已发送的内容无法撤回。

| 方法与路径 | 请求与响应 |
| --- | --- |
| `POST /api/v1/portal/threads` | 可传 `{"title":"调研会话","library_id":12}`。省略或 0 只查共享库，正数绑定一个可见库，创建后不可更改。空标题默认为「新对话」，首轮提问更新默认标题。 |
| `GET /api/v1/portal/threads` | 返回当前用户的会话数组，按更新时间倒序。 |
| `GET /api/v1/portal/threads/:id` | 返回会话、按时间排序的 `messages` 和会话累计模型用量 `model_usage`。 |
| `PATCH /api/v1/portal/threads/:id` | 请求体为 `{"title":"新标题"}`，更新当前会话标题。 |
| `DELETE /api/v1/portal/threads/:id` | 删除会话及其消息。 |
| `PUT /api/v1/portal/threads/:id/messages/:message_id/feedback` | 更新当前用户对已完成回答的反馈。请求体为 `{"feedback":1}`。取值 0 为撤销，1 为有帮助，2 为无帮助。 |
| `GET /api/v1/portal/threads/:id/tool-calls` | 读取当前会话的工具执行记录。首屏（after_id=0）附会话累计 model_usage，后续页省略，不逐页相加。可传 `after_id` 和 `limit`，默认每页 20 条，最多 100 条。 |

会话字段为 `id`、`user_id`、`library_id`、`title`、`created_at`、`updated_at`。接口采用通用 `{ "code": 0, "message": "success", "data": ... }` 响应结构。

消息字段为 `id`、`thread_id`、`role`、`parts`、`status`、`error`、`created_at`、`feedback` 和 `last_seq`。有有效知识库检索样本的回复还包含 `retrieval_confidence`。`last_seq` 是快照覆盖的最后一个流事件序号，初始为 -1。`parts` 为序列化的 JSON 数组，元素类型包括 `text`、`reasoning`、`tool_call`、`tool_result`。处理状态包括 `generating`、`completed`、`failed` 和 `cancelled`。

`model_usage.calls` 统计会话回复生成期间已记录的模型调用，包含主循环和子任务。`reported_calls` 统计收到有效供应商用量的调用，`input_tokens` 和 `output_tokens` 汇总这些回执。缺少回执的调用只增加 `calls`。历史对话从启用计量后开始累积。后台记忆任务和 Turbo 工单的独立调用另按各自业务处理。

`cache_reported_calls` 统计回执含有效缓存分项的调用，包含明确报告零命中的调用。`cached_input_tokens` 和 `uncached_input_tokens` 汇总这些调用中命中和未命中的输入。缓存明细缺失或无效时，输入、输出总量仍按有效回执累计。命中率以这两项输入之和为分母，分母为零时暂无样本。

每条回答保留一份反馈，可以修改或撤销。相同请求可重复提交。提问、未完成的回复或不属于当前会话的消息返回未找到。

工具记录按 ID 递增分页。响应含 `items` 和 `next_after_id`，后一字段为 `null` 时已到末页。记录含回复 ID、工具名称、内部调用标识及父调用标识、状态、开始与结束时间。状态包括运行中、成功、失败、拒绝、取消和中断。未注册的工具统一显示为 `unknown`。审计条目只保留上述字段，工具参数、提供方标识、工具输出和错误正文由该接口省略。

会话详情与断线续传的可机读子集见 [OpenAPI](../contracts/openapi.yaml)，兼容性要求见[通信协议](../contracts/README.md)。

### 发送、续传与取消

| 方法与路径 | 行为 |
| --- | --- |
| `POST /api/v1/portal/threads/:id/stream` | 请求体为 `{"question":"如何重置密码？"}`。同一会话一次只允许一个生成任务。 |
| `GET /api/v1/portal/threads/:id/stream?message_id=17` | 先返回指定回复的 `snapshot`，再发送快照之后的可用事件。客户端用快照替换回复内容。省略回复 ID 时恢复最新回复。 |
| `GET /api/v1/portal/threads/:id/stream?since=10` | 直接读取本进程缓冲内序号从 10 开始的可用事件。缓冲过期或进程重启后客户端可按回复 ID 恢复。 |
| `POST /api/v1/portal/threads/:id/cancel` | 请求取消生成。生成处理退出后可开始下一轮。 |

发送和续传成功返回 `text/event-stream` 和 `Cache-Control: no-cache, no-transform`，防止中间层压缩缓冲。实时事件带回复 ID 与轮次内递增序号。流可以用 `done`、`error` 或已结束回复的 `snapshot` 收尾。

```text
id: 0
data: {"type":"token","seq":0,"message_id":17,"content":"打开个人设置"}

id: 1
data: {"type":"done","seq":1,"message_id":17,"metadata":{"thread_id":42,"question":"如何重置密码？","answer":"打开个人设置","created_at":"2026-12-05T12:30:00Z"}}
```

过程事件还包括 `reasoning`、`tool_call` 和 `tool_result`。工具事件可带 `id`、`label` 和 `task_id`，供客户端关联调用、结果及子任务。断开 HTTP 连接后服务端继续生成。在工具事件、每 10 个过程事件及终态保存快照。服务重启后，原登录会话有效且主 Agent 有可用断点时，服务在原回复上续跑。其他中断回复保留最近的快照。

Agent 可按需调用知识库、联网检索与记忆工具。识别到“仅查库”“不要联网”等明确限制、内部业务标记或敏感信息特征时，本轮及其子任务不向模型提供网页搜索和抓取工具，也不提交 Turbo 公开调研线索。工具执行前还会检查实际查询和目标地址。

“那下一步呢”“继续”等可识别的追问继承同一会话上一条用户问题的限制。SQLite 随用户消息保存检索范围，中断恢复时读取，独立新问题重新判断。旧消息没有保存范围时，按当前规则复查上一条原文。

此限制只控制公开检索和调研，模型、嵌入等服务仍按系统配置调用。自然语言识别可能遗漏内部信息，不能替代部署隔离和数据权限。

调研写回生成待人工审核草稿。同一账号在同一轮次写入同样的草稿时复用原文章记录。草稿删除后，重复调用返回原草稿已删除。相关流程见[联网补搜与知识库写回](FLOW.md#联网补搜与知识库写回)。

同一轮生成及其子任务共用模型输入与工具次数预算。模型输入包括流式回答、模型摘要和检索充分性复核。默认上限为估算输入 120,000 tokens 和 24 次工具调用，可通过 `COGNIK_AGENT_INPUT_TOKEN_LIMIT` 和 `COGNIK_AGENT_TOOL_CALL_LIMIT` 设置。主模型或工具达到上限时结束本轮并保留已生成的内容。可选摘要或复核额度不足时沿用已有上下文或阈值判断。

新一轮问答从最近的会话历史构建模型上下文。`COGNIK_AI_MAX_HISTORY_MESSAGES` 默认取 10 条历史消息，本轮问题单独追加。会话详情仍可读取全部历史。

## 工单接口

[工单生命周期](FLOW.md#工单生命周期) · [请求字段](../../server/internal/shared/dto/request/ticket.go)

门户前缀 `/api/v1/portal/tickets`（仅需登录，仅本人数据）；后台前缀 `/api/v1/admin/tickets`（JWT + RBAC）。工单状态流转与记录规则见[工单生命周期](FLOW.md#工单生命周期)。

### 来源与状态

| `source` | 来源 | 说明 |
| --- | --- | --- |
| 1 | 门户提交 | 用户通过门户创建 |
| 2 | 问答转单 | 门户提交时携带 `chat_context`，并将对应会话最后一条回答标记为无帮助 |
| 3 | 知识库复核 | 上传文档创建【文档复核】、发布时补全文章类型创建【元数据复核】；无联系电话，归属 admin，关联文章与知识库 |
| 4 | Turbo | 后台检索缺口生成，归属触发检索的账号，关联 `related_kb_id` |

状态值：1 待处理、2 处理中、3 需补充信息、4 已解决、5 已关闭、6 已撤回。

### 门户接口

| 方法与路径 | 用途 |
| --- | --- |
| `POST /api/v1/portal/tickets` | 创建工单 |
| `GET /api/v1/portal/tickets` | 我的工单列表 |
| `GET /api/v1/portal/tickets/:id` | 工单详情 |
| `PATCH /api/v1/portal/tickets/:id` | 编辑工单 |
| `PATCH /api/v1/portal/tickets/:id/supplement` | 补充信息 |
| `POST /api/v1/portal/tickets/:id/withdraw` | 撤回待处理工单 |

#### 创建与列表

```http
POST /api/v1/portal/tickets
Content-Type: application/json

{
  "title": "公司邮箱无法登录",
  "description": "从今天上午开始，Outlook 一直提示密码错误",
  "tags": ["邮箱"],
  "contact_phone": "13800001111",
  "contact_email": "user@company.com",
  "deadline_at": "2026-06-20T18:00:00+08:00",
  "chat_context": { "session_id": 42, "question": "邮箱无法登录怎么办？", "answer": "……", "confidence": 0.85 }
}
```

`title`、`description`、`contact_phone` 必填；`tags`、`contact_email`、`deadline_at`、`chat_context` 可选。工单号格式 `TK-YYYYMMDD-NNNNNN`，初始状态 1、来源 1。返回 `data: null`；参数错误 10003。

```http
GET /api/v1/portal/tickets?page=1&page_size=10&keyword=&status=-1
```

`keyword` 模糊匹配标题、工单号和描述；`status` 为 -1 时不过滤。`data` 为工单数组，顶层附 `total`、`page`、`page_size`，按 ID 倒序。工单条目字段：`id`、`ticket_no`、`user_id`、`submitter_name`、`title`、`tags`、`contact_phone`、`status`、`status_text`、`supplement_count`、`source`、`related_article_id`、`related_kb_id`、`deadline_at`、`created_at`、`updated_at`。

#### 详情、编辑、补充与撤回

- **详情**：返回工单条目字段加 `description`、`contact_email`、`records`（按时间正序的处理记录，字段 `id`、`ticket_id`、`operator_id`、`action`、`content`、`detail`、`created_at`）。非本人查看返回 10002，不存在 10004。
- **编辑**：`PATCH /api/v1/portal/tickets/:id`，请求体可选 `title`、`description`、`tags`、`contact_phone`、`contact_email`、`deadline_at`，只更新非空字段。仅工单人、仅待处理或处理中可编辑。Turbo 工单在关联草稿后修改标题或描述会暂停自动流程转人工核查；未关联草稿的待处理工单修改主题后重新排队调研。错误：10002、10003、10004、10005（并发变更）。
- **补充信息**：`PATCH /api/v1/portal/tickets/:id/supplement`，请求体 `{"content": "..."}`。仅工单人在需补充信息（3）状态可提交，同一事务写入 `supplement` 记录并把状态改回处理中（2）。错误：10002、10003（非需补充状态、内容缺失或并发变更）、10004。
- **撤回**：`POST /api/v1/portal/tickets/:id/withdraw`。仅工单人在待处理（1）状态可撤回，状态转为已撤回（6）并写入 `withdraw` 记录，不可恢复。错误：10002、10003、10004。

### 后台接口

| 方法与路径 | 权限 | 用途 |
| --- | --- | --- |
| `GET /api/v1/admin/tickets` | `ticket:read` | 全部工单列表，参数同门户列表 |
| `GET /api/v1/admin/tickets/:id` | `ticket:read` | 工单详情，不限所有权 |
| `PATCH /api/v1/admin/tickets/:id/status` | `ticket:write` | 状态流转 |
| `POST /api/v1/admin/tickets/:id/records` | `ticket:write` | 添加处理记录 |
| `POST /api/v1/admin/tickets/:id/knowledge-candidate` | `ticket:write` | 生成知识库草稿 |
| `POST /api/v1/admin/tickets/batch-delete` | `ticket:write` | 批量删除 |
| `POST /api/v1/admin/tickets/batch-close` | `ticket:write` | 批量关闭 |

#### 状态流转

```http
PATCH /api/v1/admin/tickets/:id/status
Content-Type: application/json

{ "action": "start", "result": "已接单" }
```

| `action` | 转换 | 说明 |
| --- | --- | --- |
| `start` | 1 → 2 | 开始处理 |
| `request_info` | 2 → 3 | 请求补充，同一工单最多 3 次 |
| `resolve` | 2 → 4 | 标记已解决 |
| `close` | 1/2/3 → 5 | 关闭未完结工单；已解决与已关闭不可关闭 |

`result` 写入处理记录。状态变更采用条件更新，冲突返回 10003；状态、处理记录、`ticket.<action>` 审计和站内消息在同一事务提交。错误：10003（状态不允许或并发变更）、10004。

#### 处理记录

```http
POST /api/v1/admin/tickets/:id/records
Content-Type: application/json

{ "action": "note", "content": "已联系用户确认问题", "detail": "{\"contact_method\":\"phone\"}" }
```

`action` 仅支持 `note`、`callback`、`escalate`；`content` 可选；`detail` 可选且必须是合法 JSON 字符串。只追加记录，不改变状态。返回 `data: null`。错误：10003、10004。

#### 生成知识候选

```http
POST /api/v1/admin/tickets/:id/knowledge-candidate
Content-Type: application/json

{ "kb_id": 1 }
```

基于工单标题和描述在指定知识库创建草稿文章，标题为「工单经验 - {原标题}」，正文含标题、详细描述与待补充的解决方案，标签沿用工单。返回 `data: null`。错误：10003、10004（工单或知识库不存在）、10005（标题冲突）。

#### 批量操作

- `POST /api/v1/admin/tickets/batch-delete`：请求体 `{"ids": [1, 2]}`，`ids` 必填且至少一项；删除工单及关联处理记录，返回 `{"deleted": n}`。
- `POST /api/v1/admin/tickets/batch-close`：请求体同上；逐条复用单条关闭流程，部分失败不影响其他条目，返回 `{"results": [{"id": 1, "success": true, "error_msg": ""}]}`。单条失败原因写入 `error_msg`（如工单不存在、已关闭、已解决不允许关闭、状态已变更）。

`ids` 缺失或为空返回 10003。

### 后台任务

| 任务 | 周期 | 行为 |
| --- | --- | --- |
| 自动关闭 | 启动执行一次，此后每小时 | 关闭创建超过 7 天且处于待处理、处理中或需补充信息的工单；写入 `auto_close` 记录（操作人 0）与 `ticket.auto_close` 审计 |
| 超时提醒 | 启动执行一次，此后每小时 | 对 `deadline_at` 已过且未完结的工单，按当前处理时限去重写入 `ticket_overdue` 站内消息 |

两项任务在事务内完成状态或提醒标记的领取，与手动关闭并发时只有一个提交成功。

## 系统接口

### 系统配置接口

[配置实现](../../server/internal/infra/config/config.go) · [问答与补库](FLOW.md#问答与补库)

服务启动时从 `.env` 与环境变量加载配置（环境变量优先）。管理端接口需要权限 `system:config`；公开配置与图片端点无需认证。

#### 公开配置

```http
GET /api/v1/public/configs/:key
```

仅 `app_name` 可读取，返回字符串 `data`；其他键返回 10004。

#### LLM 与 Embedding 信息

```http
GET /api/v1/admin/configs/llm-info
```

返回 `llm_base_url`、`llm_model`、`embedding_base_url`（未单独配置时回退为 LLM 地址）、`embedding_model`、`embedding_dimension`，不含凭据。

#### 全部配置项

```http
GET /api/v1/admin/configs/env
```

返回数组，每项为 `{ "key": "COGNIK_...", "value": "...", "editable": true }`。凭据类字段已配置时返回 `***`，未配置返回空字符串。`key` 为真实环境变量名，当前列表包含：

`COGNIK_APP_NAME`、`COGNIK_LLM_BASE_URL`、`COGNIK_LLM_API_KEY`、`COGNIK_LLM_MODEL`、`COGNIK_LLM_MAX_TOKENS`、`COGNIK_EMBEDDING_BASE_URL`、`COGNIK_EMBEDDING_API_KEY`、`COGNIK_EMBEDDING_MODEL`、`COGNIK_EMBEDDING_DIMENSION`、`COGNIK_AI_TOP_K`、`COGNIK_AI_CONFIDENCE_THRESHOLD`、`COGNIK_AI_MAX_HISTORY_MESSAGES`、`COGNIK_SEARCH_EXA_API_KEY`、`COGNIK_SEARCH_TAVILY_API_KEY`、`COGNIK_SEARCH_FIRECRAWL_API_KEY`、`COGNIK_KB_MAX_UPLOAD_SIZE`、`COGNIK_RERANK_ENABLED`。

`editable` 同时要求存在 `.env` 文件、字段属于在线可改集合、且启动时未被非空部署环境变量覆盖。在线可改集合为：`COGNIK_APP_NAME`、`COGNIK_LLM_BASE_URL`、`COGNIK_LLM_API_KEY`、`COGNIK_LLM_MODEL`、`COGNIK_EMBEDDING_API_KEY`、`COGNIK_EMBEDDING_MODEL`。

#### 更新配置项

```http
PUT /api/v1/admin/configs/env
Content-Type: application/json

{ "key": "COGNIK_LLM_MODEL", "value": "qwen3-4b" }
```

`key`、`value` 必填；`value` 可为空字符串以清空对应配置（用于清除凭据或嵌入模型）。值不能包含换行或空字节；模型地址须为有效的 HTTP/HTTPS URL，应用名与对话模型名不能为空，嵌入模型名不能有首尾空格且不超过 128 字符。

更新流程：

1. 校验可编辑性与值；失败返回 10003。
2. 写入 `config.update.requested` 审计（记录操作者、配置项和服务端生成的操作 ID）；写入失败返回 500，配置保持原值。
3. 在 PostgreSQL 咨询锁保护下原子替换 `.env` 中的对应行，保留其他配置与注释；保存失败追加 `config.update.failed` 并返回 500。
4. 读取共享文件中的其他在线字段，应用新配置；LLM 或 Embedding 配置变化时替换运行中的客户端。
5. 追加 `config.update.applied`。结果审计写入失败时仅记录服务端日志，接口仍返回成功。

各实例每 2 秒核对一次共享 `.env` 文件并应用在线字段；由进程环境变量指定的字段保持只读，其他配置需重启生效。修改嵌入模型前应确认已有向量的模型与维度兼容；清空 `COGNIK_EMBEDDING_MODEL` 后全局转为纯文本检索，已有向量不会批量删除。

成功响应 `data` 为 `null`。错误：10003（参数或值非法、字段不可编辑）、99999（审计或保存失败）。

#### Turbo 开关

| 方法与路径 | 行为 |
| --- | --- |
| `GET /api/v1/admin/configs/turbo` | 返回 `{"enabled": true/false}`，读取 PostgreSQL `turbo_settings`，默认关闭 |
| `PUT /api/v1/admin/configs/turbo` | 请求体 `{"enabled": true}`，返回保存后的值 |

两个接口均需要 `system:config`。保存与 `config.turbo.update` 审计在同一事务提交，状态未变化时不新增审计；缺少 `enabled` 返回 10003，读取或保存失败返回 99999。

### 数据看板接口

[请求字段](../../server/internal/shared/dto/request/dashboard.go)

前缀 `/api/v1/admin/dashboard`，需要权限 `dashboard:read`。

#### 统计概览

```http
GET /api/v1/admin/dashboard/stats
```

八个统计并行查询，返回字段：

| 字段 | 含义 |
| --- | --- |
| `today_tickets` | 今日新增工单数（数据库当日） |
| `pending_tickets` | 待处理工单数（status=1） |
| `processing_tickets` | 处理中工单数（status=2） |
| `resolved_tickets` | 已解决工单数（status=4） |
| `today_chats` | 今日问答数（历史 PostgreSQL 会话与当前 SQLite 会话合并，按 UTC 日期） |
| `avg_confidence` | 今日 UTC 已完成回复中重排结果首位分数的均值；每个回复取最近一次有效重排分数，无样本时为 `null` |
| `knowledge_count` | 共享知识库中的文章记录数（不含个人库与组织库） |
| `helpful_feedback` / `unhelpful_feedback` | 有帮助 / 无帮助反馈总数（当前 SQLite 回复与历史消息合并） |

数据库查询失败返回 99999。

#### 趋势数据

```http
GET /api/v1/admin/dashboard/trends?start_date=2026-06-01&end_date=2026-06-11&granularity=day
```

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `start_date`、`end_date` | 是 | `YYYY-MM-DD`，结束日期不能早于开始日期，跨度不超过 90 天 |
| `granularity` | 否 | `day`（默认）或 `week`；其他值按 `day` 处理 |

按周聚合时数据点日期为周一，只统计所选日期范围内的记录；缺失区间补零。响应 `data.data_points` 为 `{ "date": "YYYY-MM-DD", "ticket_count": 0, "chat_count": 0 }` 数组。

错误：10003（日期格式错误、范围非法或超过 90 天）、99999（查询失败）。

#### 导出趋势

```http
GET /api/v1/admin/dashboard/trends/export?start_date=2026-06-01&end_date=2026-06-11&granularity=day
```

参数与错误同趋势数据。返回 UTF-8 BOM 的 CSV 下载：`Content-Type: text/csv; charset=utf-8`，`Content-Disposition: attachment; filename=trends.csv`，表头为 `日期,工单数,问答数`。

### 审计日志接口

[请求字段](../../server/internal/shared/dto/request/audit.go)

前缀 `/api/v1/admin/audit-logs`，需要权限 `audit:read`。

#### 查询审计日志

```http
GET /api/v1/admin/audit-logs?page=1&page_size=10&operator_id=0&action=&target_type=&target_id=0&keyword=&date_from=&date_to=
```

| 参数 | 说明 |
| --- | --- |
| `page`、`page_size` | 分页，默认 1 / 10，`page_size` 上限 100 |
| `operator_id` | 按操作人筛选；0 或省略不过滤。`operator_id=0` 的记录表示系统操作 |
| `action` | 精确匹配；以 `*` 结尾时按前缀匹配（如 `knowledge.*`） |
| `target_type` | 操作对象类型精确匹配，如 `user`、`role`、`ticket`、`knowledge_article`、`config` |
| `target_id` | 操作对象 ID；0 不过滤 |
| `keyword` | 模糊匹配 `action`、`target_type` 与 `detail` 文本 |
| `date_from`、`date_to` | `YYYY-MM-DD`，含当日，闭区间 |

按创建时间与 ID 倒序返回。`data` 为日志数组，顶层附 `total`、`page`、`page_size`。单条字段：

| 字段 | 说明 |
| --- | --- |
| `id`、`operator_id` | 日志 ID、操作人 ID（0 为系统） |
| `operator_name` | 操作人姓名；系统操作显示「系统」 |
| `action` | 动作名，按 `模块.动作` 命名，如 `user.create`、`user.freeze`、`ticket.start`、`ticket.turbo.propose`、`knowledge.publish`、`knowledge.restore`、`config.update.applied`、`config.turbo.update` |
| `target_type`、`target_id` | 操作对象类型与 ID |
| `detail` | JSON 文本；无详情时为空字符串 |
| `ip_address` | 操作人 IP |
| `created_at` | `YYYY-MM-DD HH:MM:SS` |

多数业务操作与对应状态变更在同一事务写入审计（如审核、发布、工单状态流转、Turbo 动作）；配置变更先记录请求、再记录结果，流程见[系统配置接口](#系统配置接口)。

#### 批量删除

```http
POST /api/v1/admin/audit-logs/batch-delete
Content-Type: application/json

{ "ids": [1, 2, 3] }
```

`ids` 必填且至少一项。返回 `{"deleted": n}`。

错误：10003（参数校验失败或日期/分页参数非法）、99999（查询或删除失败）。

### 站内消息接口

[消息模型](../../server/internal/shared/model/message.go)

前缀 `/api/v1/portal/messages`，需要登录；只能访问当前账号的消息。

#### 消息类型

| `type` | 触发 |
| --- | --- |
| `ticket_supplement` | 工单请求补充信息 |
| `ticket_resolved` | 工单标记已解决 |
| `ticket_closed` | 工单关闭 |
| `ticket_overdue` | 工单超过处理时限（每个时限提醒一次） |
| `knowledge_approved` / `knowledge_rejected` | 文章审核通过 / 驳回 |
| `system` | 系统通知 |

#### 消息列表

```http
GET /api/v1/portal/messages?page=1&page_size=10&is_read=false&type=ticket_supplement
```

`is_read` 可选（`true`/`1` 为已读，其余按未读处理；不传不过滤），`type` 可选（不传不过滤）。按创建时间倒序，`data` 为消息数组，顶层附 `total`、`page`、`page_size`。消息字段：`id`、`user_id`、`title`、`content`、`type`、`related_type`、`related_id`、`is_read`、`created_at`。

#### 标记已读

```http
PUT /api/v1/portal/messages/:id/read
```

仅当消息属于当前用户时更新为已读，返回 `{"unread_count": n}` 供前端同步角标。错误：10003（ID 非法）、10004（消息不存在或不属于当前用户）、99999。

#### 全部已读

```http
PUT /api/v1/portal/messages/read-all
```

将当前用户所有未读消息标记为已读，返回 `{"affected": n}`。

#### 未读计数

```http
GET /api/v1/portal/messages/unread-count
```

返回 `{"count": n}`，直接查询数据库。错误：10003、99999。
