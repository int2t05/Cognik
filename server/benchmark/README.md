# RAG 检索 Benchmark — 脚本流水线

> 基于 BEIR SciFact 全量数据集,评估 Cognik 检索管道(向量 + BM25 + RRF 混合)的检索质量。

---

## 1. 概述

### 能拿它满足什么需求

量化评估检索系统的召回率和排序质量。回答"检索准不准"这个问题的客观数据,而非凭感觉。用 BEIR 标准数据集 + 标准指标(Recall@k / MRR / nDCG@10),结果可与公开基准横向对比。

| 维度 | 说明 |
|------|------|
| 评估对象 | 向量检索(DashScope) + BM25(gse) + RRF 混合融合 |
| 数据集 | BEIR SciFact 官方(5183 文档 + 300 test 查询 + 339 条相关性标注) |
| 指标 | Recall@5, Recall@10, MRR, nDCG@10(二值相关性) |
| 依赖 | PostgreSQL + pgvector(cognik_benchmark DB)+ DashScope embedding(.env) |

### 核心术语

| 术语 | 通俗解释 |
|------|---------|
| BEIR | 信息检索评估基准,含 18 个异构数据集,是检索器评估的事实标准 |
| SciFact | BEIR 子集,科学文献事实核查,5183 篇 + 300 查询 |
| Recall@k | 前 k 条结果中,相关文档的覆盖率(召回率) |
| MRR | 首个相关结果的倒数排名(1=第一即正确,0.5=第二位) |
| nDCG@10 | 前 10 条的排序质量,考虑位置折扣和分级相关性 |
| RRF | 倒数排名融合,按排名位置合并多路检索结果 |

---

## 2. 目录结构

```
server/benchmark/
├── README.md                  # 本文档(评估说明与结果)
├── scifact/
│   ├── dataset.go             # BEIR SciFact 下载 + 解析(缓存到 benchmark/.cache/scifact)
│   ├── metrics.go             # Recall@k / MRR / nDCG@10 纯函数
│   ├── benchmark_test.go      # 全量评估测试(种子→向量化→检索→报告)
│   └── rerank_policy_test.go  # 重排策略与正文去重开销对照
└── kb/
    ├── recall_test.go         # 运维手册与独立业务语料召回评测(使用仓库 test/docs)
    └── independent_test.go    # 独立业务政策页面样本
```

---

## 3. 流水线流程

```mermaid
flowchart TD
    subgraph 下载["数据加载"]
        DL["LoadSciFact()"] --> DL2["下载 zip (首次,2.8MB)"]
        DL2 --> PARSE["解析 corpus.jsonl / queries.jsonl / qrels"]
    end
    subgraph 种子["DB 种子"]
        PARSE --> KB["创建 KB + 5183 篇文章 status=4"]
        KB --> EMB["串行向量化(embedder.Embed + ReplaceVectors)"]
    end
    subgraph 索引["索引构建"]
        EMB --> BM25["装载已发布分块并构建 BM25"]
        BM25 --> VEC["VectorRetriever(pgvector)"]
    end
    subgraph 评估["检索评估"]
        VEC --> Q["300 条 query 逐条检索"]
        Q --> M["计算 Recall@k / MRR / nDCG@10"]
        M --> R["输出汇总报告"]
    end
```

### 3.1 数据加载(dataset.go)

- 首次运行从 BEIR 官方下载 SciFact zip,缓存到测试包目录下的 `benchmark/.cache/scifact/`（即 `server/benchmark/scifact/benchmark/.cache/scifact/`，git-ignored）
- 解析三类文件:
  - `corpus.jsonl` — 5183 篇文档(`_id` / `title` / `text`)
  - `queries.jsonl` — 1109 条查询,过滤出 300 条 test 查询(有 qrels 标注的)
  - `qrels/test.tsv` — 339 条相关性标注(query-id → corpus-id → score)

### 3.2 DB 种子(benchmark_test.go Phase 3-4)

- `AutoMigrate(db, 1536)` 创建 halfvec(1536) 列 + HNSW 索引
- 插入 5183 篇 `knowledge_articles`(status=4 Published)
- 串行向量化:每篇 `chunker.Split` → `embedder.Embed`(batch=20) → `store.ReplaceVectors`

### 3.3 索引构建(benchmark_test.go Phase 5)

- `PublishedBM25Documents` 读取分块，`BuildIndex` 构建倒排索引
- `VectorRetriever`:封装 embedder + pgvector store,查询时 query→embedding→cosine 检索

### 3.4 检索评估(benchmark_test.go Phase 6-7)

每条 query 执行三路检索:
- 向量路:`VectorRetriever.RetrieveFiltered` → `[]RetrievalResult`(含 ArticleID)
- BM25 路:`BM25Retriever.RetrieveFiltered` → `[]RetrievalResult`
- 混合路:`rag.HybridFuse(vec, bm25, 10)` → RRF 融合

指标计算(ground truth: docID → articleID 映射):
- `RecallAtK(retrieved, relevant, k)` — 前 k 条覆盖率
- `ReciprocalRank(retrieved, relevant)` — 首个相关排名
- `NDCGAtK(retrieved, relevant, k)` — 排序质量

---

## 4. 运行方式

### 4.1 前置依赖

```bash
# 1. PostgreSQL + pgvector(cognik_benchmark DB)
make dev-db                    # 启动 Docker PostgreSQL
docker exec cognik-postgres psql -U cognik -c "CREATE DATABASE cognik_benchmark OWNER cognik"

# 2. .env 含 DashScope embedding 配置
# COGNIK_EMBEDDING_BASE_URL / COGNIK_EMBEDDING_API_KEY / COGNIK_EMBEDDING_MODEL
```

每次运行创建一座独立知识库，测试结束时按 ID 清理本次创建的文章和分块。

### 4.2 运行

```bash
cd server && go test ./benchmark/scifact/... -v -tags=integration -run Benchmark -p 1 -timeout 1800s
```

- `-tags=integration`:集成测试(需真实 DB)
- `-p 1`:串行(避免 DB 竞争)
- `-timeout 1800s`:5183 篇向量化约 17 分钟

### 4.3 缓存

首次运行自动下载 SciFact 到测试包目录下的 `benchmark/.cache/scifact/`（`server/benchmark/scifact/benchmark/.cache/scifact/`，git-ignored），后续运行复用缓存。

---

## 5. 评估结果

### 5.1 全量 SciFact(N=300 queries, 5183 docs)

```
Stage       Rec@5   Rec@10      MRR  nDCG@10
----------------------------------------
vector   0.6834   0.7568    0.5810  0.6172
bm25     0.7119   0.7723    0.6331  0.6630
hybrid   0.7552   0.8298    0.6319  0.6754
```

### 5.2 关键发现

| 发现 | 说明 |
|------|------|
| 混合检索覆盖率最高 | 混合的 Recall@10 为 0.830，BM25 的 MRR 为 0.633，略高于混合的 0.632 |
| BM25 略优于向量 | 科学文献场景关键词精确匹配强;DashScope 通用嵌入非领域专用 |
| RRF 融合有效 | 两路互补,Recall@10 提升 6 个百分点(0.772→0.830) |
| nDCG 与官方持平 | 混合 nDCG@10 = 0.675,接近 BEIR 官方 BM25 基线 ~0.678 |
| 向量化耗时 | 5183 篇串行约 17 分钟(DashScope API,无并发) |

### 5.3 与 BEIR 官方对比

| 基线 | nDCG@10 | 来源 |
|------|---------|------|
| BEIR 官方 BM25 | 0.678 | BEIR 论文(Thakur et al. 2021) |
| Cognik BM25 | 0.663 | 本测试(gse + Okapi k1=1.5/b=0.75) |
| Cognik 混合 | 0.675 | 本测试(BM25 + DashScope 向量 + RRF k=30) |

差异分析:Cognik BM25 略低于官方(0.663 vs 0.678),可能因 gse 分词器对英文学术文本不如 BM25 原生实现。混合检索补齐了这一差距。

### 5.4 产品检索验收

SciFact 结果只覆盖英文科学文献的召回与排序。产品验收需要带版本和权限标注的实际知识库样本，覆盖精确编号或术语、语义改写、多段证据、失效版本和库内无答案。每条查询标注可访问的相关文档和回答所需的证据。

用同一批查询比较 BM25、向量、混合和混合加重排。记录 Recall@10、首条相关结果排名、无答案误判充分的比例，以及各阶段和端到端的 p50、p95 延迟。冷启动、索引已加载和缓存命中分别记录。重排阈值用校准集设置，再在独立测试集验收。

仓库运维手册的小样本评测位于 `benchmark/kb`。它比较中文问题的证据召回，包含语义改写、双文档证据和库内无答案。从 `server/` 目录运行前，将 `TEST_KB_EMBED_MODEL` 指向本地 BGE-small-zh-v1.5 目录，将 `TEST_RERANK_MODEL` 指向要验证的本地重排模型目录，两者均使用绝对路径。Python 环境需安装 `sentence-transformers`，可用 `TEST_RERANK_PYTHON` 指定解释器。向量路径使用精确余弦排序，RRF 和重排调用应用代码。

```text
go test -tags=integration ./benchmark/kb -run '^TestOperationalRecall$' -v -count=1 -timeout 5m
```

### 5.5 独立业务语料

`TestIndependentRecall` 使用 8 份虚构业务手册的 32 个独立政策页面，包含 12 条有答案问题和 4 条无答案问题。分块、分词、向量、融合及重排都沿用运维样本的评测入口。复测时保持同一向量模型与 CPU 线程数，只切换 `TEST_RERANK_MODEL`。结果分别报告证据 Recall@5、Recall@10、MRR@10、无答案误判充分的数量和重排耗时。

```text
go test -tags=integration ./benchmark/kb -run '^TestIndependentRecall$' -v -count=1 -timeout 5m
```

---

## 6. 扩展

新增 benchmark(如 HotpotQA / FEVER / MS MARCO):在 `benchmark/` 下新建子目录,复用 `scifact/metrics.go` 的指标函数,实现 `dataset.go`(下载+解析)+ `benchmark_test.go`(评估)。架构对称,互不干扰。

---

## 7. 索引

### 7.1 关键函数

- `LoadSciFact()` — 下载 + 解析 SciFact 数据集
- `RecallAtK` / `ReciprocalRank` / `NDCGAtK` — 检索质量指标
- `rag.HybridFuse` — RRF 融合
- `rag.VectorRetriever.RetrieveFiltered` — 向量检索
- `rag.BM25Retriever.RetrieveFiltered` — BM25 检索
- `rag.BM25Retriever.BuildIndex` — BM25 索引构建
- `adapter.PgvectorStore.ReplaceVectors` — 向量写入(含 embedding)

### 7.2 关联文档

- [TECH.md](../../docs/TECH.md#检索与索引) — 系统架构与检索组件
- [FLOW.md](../../docs/FLOW.md#检索与充分性评估) — 检索管道 + CRAG 评估
- [ADR 0002](../../docs/adr/0002-text-retrieval.md) — 纯文本检索设计与验收目标
