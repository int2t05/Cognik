# Cognik 部署

> 本地优先开发方案。Docker 仅用于基础设施（PostgreSQL + pgvector），后端和前端在宿主机直接运行。

## 并行工作树

在各自的 Git 工作树根目录使用 Node.js 24、Go 和 Docker Compose v2。以下命令只启动本地开发依赖，默认开发环境仍可用原有 Makefile。

```sh
node deploy/worktree.mjs up
node deploy/worktree.mjs server
# 在同一工作树另开终端，首次运行前在 web 目录执行 npm ci
node deploy/worktree.mjs web
# 只在该工作树的测试库执行选定回归
node deploy/worktree.mjs test -run '^(TestWorktreeDatabasePort|TestKBToolRequiresReview|TestKBSourceLookupScope|TestPgvectorRetainsFilteredCandidates|TestAPI_Auth_LoginSuccess)$'
```

- 启动输出给出 Compose 项目、前后端端口、数据库端口、测试库和数据目录。工作树绝对路径决定项目名，目录移动后项目名会变化。PostgreSQL 由 Docker 随机分配回环端口。若前后端端口被占用，在该工作树的所有终端设置同一个 `COGNIK_WORKTREE_SLOT`（0 到 9999），然后重启服务。
- 后端使用工作树内的 `.cognik/worktree/`，强制使用本地存储、禁用 Vault 和重排，重启会生成新的 JWT 密钥，需重新登录。模型等其余设置仍读取当前工作树的环境变量和 .env。仅在可信开发网络使用默认种子账号。
- `test` 将 `TEST_DB_PORT` 和 `COGNIK_API_TEST_PORT` 指向该容器，使用独立的 `cognik_scope_` 前缀测试库。测试会清表。同一工作树不要同时运行两次。不要将该命令与默认 `make test` 混用。进程级 e2e、真实模型和 MinIO 验收另行配置。
- 先在前后端终端按 Ctrl+C，再运行 `node deploy/worktree.mjs down`。只停止并移除本项目的容器与网络，保留数据库卷、本地文件、分支和工作树。重新执行 up 后需重启前后端以读取新端口。

## 目录结构

```
deploy/
├── docker-compose.yml       # 开发环境 Docker Compose（PostgreSQL + 可选 MinIO / llama.cpp）
├── docker/                  # 独立服务 Dockerfile（Docker Compose 全量构建用）
│   ├── server/
│   │   ├── Dockerfile        # Go 后端多阶段构建
│   │   └── .dockerignore
│   └── web/
│       └── Dockerfile        # Next.js standalone 多阶段构建
├── allinone/                 # All-in-One 单容器镜像（生产部署）
│   ├── Dockerfile
│   ├── supervisord.conf
│   └── entrypoint.sh
├── monitoring/              # Prometheus 告警规则与规则测试
├── audit-article-paths.sql  # 历史正文路径盘点
├── audit-vector-models.sql  # 向量模型与维度盘点
└── README.md
```

## 本地开发

### 前置条件

- Go 1.26+
- Node.js 22+
- Docker / Docker Compose
- Python 3（重排序模型下载用）

### 一键启动

```bash
# 1. 复制环境变量
cp .env.example .env

# 2. 安装依赖（首次）
make install

# 3. 下载重排序模型（首次，~80MB）
make rerank-model

# 4. 启动 PostgreSQL
make dev-db

# 5. 一键启动后端 + 前端
make dev
```

访问地址：
- 前端：http://localhost:3000
- 后端 API：http://localhost:8080

### 分终端启动

```bash
# 终端 1：PostgreSQL
make dev-db

# 终端 2：后端（热重载）
make dev-server

# 终端 3：前端（热重载）
make dev-web
```

### 本地 LLM（可选）

```bash
# 启动 PostgreSQL + llama.cpp（LLM + Embedding）
make dev-ai

# .env 中配置
# COGNIK_LLM_BASE_URL=http://localhost:8081/v1
# COGNIK_EMBEDDING_BASE_URL=http://localhost:8082/v1
```

### MinIO 对象存储（可选）

```bash
# 启动 PostgreSQL + MinIO
make dev-storage

# .env 中配置
# COGNIK_STORAGE_DRIVER=minio
```

MinIO 地址供后端访问。浏览器通过 Cognik 的附件和图片接口读取文件，MinIO 可以保留在容器内网。

### 停止 / 清理

```bash
make dev-stop      # 停止 Docker 服务
make dev-clean     # 停止并清除数据卷（谨慎）
```

## 生产部署

### All-in-One 单容器

```bash
# 1. 下载重排序模型
(cd server && python models/rerank/download.py)

# 2. 构建镜像（从项目根目录）
docker build -f deploy/allinone/Dockerfile -t cognik-allinone .

# 3. 运行
docker run -d --name cognik \
  -p 3000:3000 \
  -e COGNIK_JWT_SECRET \
  -v cognik-data:/data \
  cognik-allinone
```

All-in-One 镜像内含：
- PostgreSQL 18 + pgvector
- MinIO
- Go 后端
- Next.js 前端
- rerank_server.py（cross-encoder 重排序）

首次启动自动 initdb + 建库，种子数据由 Go AutoSeed 加载。

启动前在宿主机导出 `COGNIK_JWT_SECRET`。All-in-One 数据卷挂载到 `/data`，应用数据默认写入 `/data/cognik`。升级较早的容器前，先核查旧容器的 `COGNIK_DATA_ROOT`。旧默认路径 `/app/.cognik` 位于容器可写层，应在替换容器前停服导出，并还原到新卷中的 `/data/cognik`。

浏览器通过网页端口发起 API 请求，流式问答和续传也走同一入口。使用不同域名或端口时，将浏览器实际访问的源地址加入 `COGNIK_CORS_ALLOW_ORIGINS`。入口反向代理需保留 SSE 实时传输，避免压缩或缓冲问答响应。

数据库初始化和后端连接共用 `COGNIK_DATABASE_USER`、`COGNIK_DATABASE_PASSWORD`、`COGNIK_DATABASE_DBNAME`。未设置时分别读取 `POSTGRES_USER`、`POSTGRES_PASSWORD`、`POSTGRES_DB`。首次启动为应用创建普通登录角色，由本地 PostgreSQL 管理员安装 pgvector。已有角色的密码由数据库保留。

### Docker Compose 全量

```bash
# 从项目根目录
docker compose -f deploy/docker-compose.yml up -d
docker compose -f deploy/docker-compose.yml --profile ai-local up -d
docker compose -f deploy/docker-compose.yml --profile storage --profile ai-local up -d
```

## 环境变量

多实例使用后台在线配置时，以同一个可写目录共享 `.env`，并连接同一个 PostgreSQL 数据库。目录共享允许在原位置原子替换文件。实例通过 PostgreSQL 锁串行写入，并每两秒读取文件变更。使用 Compose 环境变量注入或部署系统管理的字段，在后台显示为只读，更新后按部署流程重启实例。

见 [.env.example](../.env.example)，核心配置：

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `COGNIK_DATABASE_HOST` | localhost | PostgreSQL 地址 |
| `COGNIK_STORAGE_DRIVER` | local | 存储后端（local / minio） |
| `COGNIK_LLM_BASE_URL` | http://llama-cpp:8081/v1 | LLM API 地址 |
| `COGNIK_EMBEDDING_BASE_URL` | http://llama-cpp-emb:8082/v1 | Embedding API 地址 |
| `COGNIK_JWT_SECRET` | — | JWT 签名密钥（必须设置） |

## 备份与恢复

使用同一停写窗口备份以下数据。暂停入口流量，待对话、文章处理等正在写入的任务结束，再停止所有应用实例。逻辑备份时 PostgreSQL 保持运行。

All-in-One 可用 `docker exec "$container" supervisorctl stop cognik-web cognik-server` 停止应用，保留 PostgreSQL 和 MinIO。数据库端口只在容器内可用时，在容器内用 `pg_dump --file` 生成归档，再用 `docker cp` 导出归档和应用文件。

| 数据 | 默认位置或来源 |
| --- | --- |
| 账号、权限、工单、站内消息、审计、文章、向量与索引版本 | PostgreSQL `COGNIK_DATABASE_DBNAME` |
| Agent 线程、消息、反馈和工具轨迹 | `COGNIK_AGENT_DB`，默认 `$COGNIK_DATA_ROOT/agent.db` |
| 个人记忆及写入凭证 | `COGNIK_MEMORY_STORAGE_ROOT`，默认 `$COGNIK_DATA_ROOT/memory` |
| 正文、附件和解析产物 | 本地模式为 `COGNIK_STORAGE_LOCAL_BASE_DIR`，默认 `$COGNIK_DATA_ROOT/storage`。MinIO 模式备份实际使用的文档桶和对象键 |
| 启动配置和凭据 | 按部署方式备份配置文件及密钥存储，记录服务版本、Embedding 模型与向量维度 |

### 本地存储模式备份

以下命令在已配置 PostgreSQL 连接凭据的管理终端运行。先将 `agent_db`、`storage_dir` 和 `memory_dir` 设为应用实际使用的绝对路径。目录从未产生数据时可在备份中保留对应的空目录。

```bash
set -euo pipefail
umask 077
backup_dir="$(mktemp -d)"

pg_dump --format=custom --no-owner --no-privileges --file="$backup_dir/postgres.dump"
sqlite3 "$agent_db" ".backup '$backup_dir/agent.db'"
test "$(sqlite3 "$backup_dir/agent.db" 'PRAGMA integrity_check;')" = ok
cp -a -- "$storage_dir" "$backup_dir/storage"
cp -a -- "$memory_dir" "$backup_dir/memory"
(
  cd "$backup_dir"
  find postgres.dump agent.db storage memory -type f -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS
)
```

将备份与版本、向量维度和配置记录一起存放在受控位置。MinIO 部署需要同时核对备份中的对象键和数据库引用。

### MinIO 文档桶备份

在同一停写窗口保存 PostgreSQL、SQLite 和记忆目录，并用 `mc mirror source/cognik-documents "$backup_dir/objects"` 导出当前对象。将 `objects/` 加入校验清单。恢复时准备独立的空文档桶，用 `mc mirror "$backup_dir/objects" target/cognik-documents` 按原对象键写入。再将目标桶镜像到独立目录，逐文件比较摘要并核对应用读取。

`source` 和 `target` 是配置好的 MinIO Client 别名。应用的源与目标 MinIO 连接分别由 `COGNIK_MINIO_*` 配置。

#### 单节点单卷保留历史版本

需要保留版本 ID、删除标记和桶策略时，在同一停写窗口正常停止单节点 MinIO，再归档整个数据卷，包含隐藏元数据。将源卷以只读方式挂载到归档工具，`minio_source_dir` 指向其挂载根目录，`backup_dir` 指向源卷外的备份目录。以下路径变量均使用绝对路径。

```bash
(
  cd "$backup_dir" &&
  tar -cpf minio-volume.tar -C "$minio_source_dir" . &&
  sha256sum minio-volume.tar > minio-volume.tar.sha256
)
```

恢复到同一 MinIO 版本的独立空卷。目标服务启动前，以能保留文件所有权和权限的身份执行以下步骤。将 `minio_target_dir` 指向目标卷的挂载根目录。

```bash
(
  cd "$backup_dir" &&
  sha256sum -c minio-volume.tar.sha256 &&
  test -d "$minio_target_dir" &&
  target_contents=$(ls -A "$minio_target_dir") &&
  test -z "$target_contents" &&
  tar -xpf minio-volume.tar -C "$minio_target_dir"
)
```

按原存储拓扑启动目标 MinIO，核对 `mc ls --versions --recursive` 中的版本 ID 和删除标记，再用 `mc cat --version-id` 回读历史对象并比较摘要。核对桶策略后，分别以匿名和应用身份验证公开对象与私有对象。部署环境中的凭据、外部 IAM、KMS、对象锁和多卷拓扑需要按实际配置另行演练。

### 还原到独立环境

1. 执行 `(cd "$backup_dir" && sha256sum -c SHA256SUMS)`。准备带 pgvector 的 PostgreSQL、目标数据库角色、空数据库和独立的数据目录。
2. 指定新库连接后运行 `pg_restore --exit-on-error --single-transaction --no-owner --no-privileges --dbname="$restore_db" "$backup_dir/postgres.dump"`。目标端需具有创建扩展及表的权限，数据库角色和授权由目标部署配置。
3. 将 `agent.db`、`storage/` 和 `memory/` 分别放到目标的 SQLite、文件和记忆路径。MinIO 模式先还原文档桶及对象键。使用与归档一致的应用版本和向量维度，在首次启动前配置新的 JWT 签名密钥，使备份中的旧会话凭证失效。
4. 启动目标服务，检查登录与数据归属、工单详情、已发布文章和附件、历史对话及工具轨迹。发起新会话，核对关键词、向量和个人记忆召回。记录备份时间、还原时间与待处理差异后再切换流量。

本地演练的范围和结果见 [容量基线](../docs/CAPACITY.md)。

### 历史正文盘点

批量迁移前，在有权限读取 `knowledge_articles` 的数据库连接上运行 [正文路径盘点 SQL](audit-article-paths.sql)。优先使用独立还原库。

```bash
psql -X -v ON_ERROR_STOP=1 -f deploy/audit-article-paths.sql
```

结果列出路径缺失、历史标题路径、属于另一文章 ID 的路径，以及其他异常路径。被共用的标准路径也会列入结果。同一 `reference_group` 表示引用同一对象，`reference_count` 包含跨知识库引用。结果通过文章 ID 定位记录。迁移前用实际存储核对正文和引用关系，确认所有引用已切换后再安排清理。SQL 在只读事务中执行。

批量切换正文路径前，先在隔离还原库演练。路径切换沿用源对象的 `draft` 或 `published` 目录，只将文件名改为 `article-{id}.md`。已发布但索引失败的文章仍可能指向草稿目录。

1. 从同一数据基线记录现有路径、文章版本和原文件 SHA-256。核对数据库正文时，将对象开头的 Markdown 元数据块与实际标题、正文分别比较。正文存在实质差异时先核对版本来源。复制原文件到 ID 路径并核对副本 SHA-256，完整保留原对象的元数据和正文。
2. 确认目标路径没有被其他文章引用。在同一数据库事务内重新检查文章版本、现有路径和索引任务状态，仅切换依然符合计划的 `minio_path`。遇到版本变化或目标冲突时回滚本批。
3. 核对新路径可读、正文及索引数据保持原样、原对象可用于回滚。重新生成受影响知识库的 `INDEX.md`，检查发布条目链接指向新路径。清理前重新核对所有知识库的引用，涉及共享路径时按实际路径计算剩余引用。

### 历史向量盘点

升级后，已发布且索引完成的文章可从管理页在线重建以应用新分块规则。滚动升级应在所有检索实例升级后再登记重建。向量检索按当前模型筛选，切换嵌入模型后旧模型的分块仍可走关键词召回。

切换嵌入模型或准备重建索引时，在目标库或独立还原库运行[向量模型盘点 SQL](audit-vector-models.sql)。

```bash
psql -X -v ON_ERROR_STOP=1 -f deploy/audit-vector-models.sql
```

结果按文章和异常类型统计分块数，覆盖模型标记缺失、与知识库绑定的模型不一致、向量缺失、实际维度不一致或归属异常。同一分块可能计入多个异常。输出包含文章状态，便于区分仍在用的索引和历史保留的分块。模型标记和维度一致只能证明元数据相符，向量实际由哪个模型生成须另有记录可核对。

## 服务生命周期

后端成功监听 HTTP 端口后才启动后台调度。端口冲突或监听异常会以非零状态退出，部署系统可据此识别失败。收到退出信号时，服务停止接受新连接并取消后台任务，等待正在处理的 HTTP 请求结束。

## 运行指标

设置 `COGNIK_METRICS_TOKEN` 后可通过 `GET /metrics` 抓取 Prometheus 文本指标。抓取端使用 Bearer 认证，建议从部署的密钥挂载读取令牌，并通过内部网络或 HTTPS 抓取。端点记录 Agent 运行、检索、Embedding 和索引任务的次数、错误、超时与累计耗时。

检索阶段使用固定操作名 `retrieval_vector`、`retrieval_keyword`、`retrieval_rerank` 和 `retrieval_review`。用下面的查询比较各阶段的 p95。

```promql
histogram_quantile(0.95, sum by (operation, le) (rate(cognik_operation_duration_seconds_bucket{operation=~"retrieval.*"}[5m])))
```

`cognik_retrieval_routes_total` 记录混合、仅向量、仅关键词、无候选和检索失败的次数。结合 `retrieval_vector` 的超时计数，可以观察向量超时与仅关键词返回的变化。

将 [告警规则](monitoring/cognik-alerts.yml) 加入 Prometheus 的 `rule_files`。将下例的地址和文件路径换成实际部署值，并保持 Cognik 的抓取任务名为 `cognik`，供抓取失败规则匹配。

```yaml
rule_files:
  - /etc/prometheus/cognik-alerts.yml
alerting:
  alertmanagers:
    - static_configs:
        - targets: ['alertmanager:9093']
scrape_configs:
  - job_name: cognik
    authorization:
      credentials_file: /run/secrets/cognik_metrics_token
    static_configs:
      - targets: ['cognik:8080']
```

| 告警 | 触发条件 | 首查 |
| --- | --- | --- |
| `CognikTargetDown` | 已配置的 Cognik 实例连续 2 分钟抓取失败 | 查看 Prometheus Targets 的抓取错误，检查实例、网络、`/metrics` 路径和抓取令牌 |
| `CognikRetrievalErrors` | 过去 10 分钟至少 5 次检索失败，条件保持 5 分钟 | 看检索失败日志，分别检查 PostgreSQL 与向量化请求 |
| `CognikEmbeddingTimeouts` | 同一时间窗内向量化超时达到阈值 | 看提供方响应时间、网络和客户端超时 |
| `CognikEmbeddingErrors` | 同一时间窗内的非超时向量化错误达到阈值 | 看 HTTP 状态码、提供方额度、模型及配置维度 |
| `CognikAgentRunErrors` | 同一时间窗内 Agent 执行失败达到阈值 | 按发生窗口查看对话生成与工具日志，并用一条受控请求验证恢复 |
| `CognikIndexingErrors` | 同一时间窗内索引任务失败达到阈值 | 查看文章处理状态和错误，修复依赖后验证重试及重新召回 |

用 `promtool check rules deploy/monitoring/cognik-alerts.yml` 检查语法，用 `promtool test rules deploy/monitoring/cognik-alerts.test.yml` 验证阈值、等待期和解除条件。Alertmanager 的接收端启用恢复通知后，分别核验触发和恢复送达。排查时记录实例、告警名、发生窗口和业务影响，按对应依赖联系值班人员。演练与性能数据见 [容量基线](../docs/CAPACITY.md)。
