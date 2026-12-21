<p align="center">
  <img src="docs/assets/icon-dark.svg" width="88" height="88" alt="Cognik">
</p>

<h1 align="center">Cognik</h1>

<p align="center">
  Self-hosted <strong>Agentic RAG</strong> knowledge base — an AI agent that captures, retrieves, and writes back knowledge automatically.<br/>
  No LangChain. No cloud. Your data stays on your server.
</p>

<p align="center">
  <a href="https://github.com/int2t05/cognik/stargazers"><img alt="stars" src="https://img.shields.io/github/stars/int2t05/cognik?style=social"></a>
  <a href="https://github.com/int2t05/cognik/releases"><img alt="release" src="https://img.shields.io/github/v/release/int2t05/cognik?color=5b5bd6"></a>
  <a href="LICENSE"><img alt="license" src="https://img.shields.io/badge/license-MIT-blue"></a>
  <a href="https://github.com/int2t05/cognik/commits/main"><img alt="commits" src="https://img.shields.io/github/commit-activity/m/int2t05/cognik?color=5b5bd6"></a>
  <a href="README.zh-CN.md">简体中文</a>
</p>

---

## Why Cognik

Most RAG knowledge bases are **read-only** — you upload docs, the AI answers. When the docs are outdated, answers are wrong.

Cognik can search the web, read source pages, and save its findings as a knowledge base draft. A reviewer checks the draft before publishing it for retrieval. When Turbo is enabled, knowledge gaps found during chat are queued, researched, reviewed, and published in the background.

**Knowledge workflow**

```
ask → retrieve (BM25 + pgvector + RRF + rerank + CRAG)
    → if gap: web search → fetch → draft → human review → publish and index
    → published knowledge is available to later queries
```

Everything runs on your server. PostgreSQL + pgvector + MinIO (or local storage). External model, embedding, search and fetch services are only called when configured.

![cognik.png](https://s3.bmp.ovh/2026/09/06/039tVckl.png)

## Highlights

- **Research writeback** — the agent saves cited research drafts for human review and publication
- **From-scratch RAG engine** — BM25 + pgvector hybrid → RRF fusion → cross-encoder rerank → CRAG sufficiency assessment (no LangChain)
- **Recoverable agent loop** — ReAct loop with SQLite checkpoints, SSE resume, tool audit and idempotent writes
- **Six-stage context compression** — Tool Result Budget → Snip → Microcompact → HeadAndTail → De-dup → Autocompact (circuit-breaker protected)
- **Memory system** — session + account memory, per-turn extraction, cross-session AutoDream review
- **Workspace scopes** — shared, personal and organization knowledge bases, plus optional Obsidian Vault sync
- **Ticket workflow** — uploads, metadata gaps and Turbo gaps create review tickets for human-in-the-loop
- **Private deployment** — JWT + RBAC, Docker Compose / All-in-One image, optional local llama.cpp inference

## Quick start

```bash
git clone https://github.com/int2t05/cognik.git
cd cognik

# Start PostgreSQL + pgvector
docker compose -f deploy/docker-compose.yml up -d postgres

# Start backend (:8080)
cd server && go run ./cmd/main.go

# Start frontend (:3000)
cd web && npm install && npm run dev
```

Open http://localhost:3000 — default account: `admin` / `Admin@123`. `make dev` starts PostgreSQL, backend and frontend together; see [deploy/README.md](deploy/README.md) for options.

## Tech stack

| Layer | Technology |
|-------|-----------|
| Backend | Go 1.26 + Gin + GORM |
| Database | PostgreSQL + pgvector (halfvec + HNSW) |
| Session store | SQLite (`agent.db`) for threads, tool audit and checkpoints |
| Storage | Local filesystem or MinIO via `StorageClient` |
| RAG | Self-built Go engine — BM25 (gse) / vector (pgvector) / RRF / cross-encoder rerank / CRAG |
| Agent | ReAct loop + tools + budget + compression; self-built `agent/llm` OpenAI-compatible client |
| Frontend | Next.js 16 + React 19 + TypeScript + shadcn/ui + Tailwind v4 + SWR + next-intl |
| Deploy | Docker Compose / All-in-One image + Prometheus rules |

## Project structure

```
server/
├── cmd/main.go                 # startup wiring: config → DB → adapters → RAG/Agent → domain → router → workers
├── internal/
│   ├── domain/                 # business domains (Handler → Service → Repository)
│   │   ├── chat/session/       # threads, SSE stream, generation lock, memory jobs, recovery
│   │   ├── knowledge/          # libraries, articles, publish/index, revisions, personal/org spaces, Vault
│   │   ├── ticket/             # ticket state machine, records, system tickets
│   │   ├── turbo/              # gap discovery, research, curation, source checks, revisions
│   │   ├── system/             # audit / config+turbo / dashboard / message
│   │   └── user/               # auth / account / role
│   ├── agent/                  # ReAct loop, context, compressor, budget, checkpoint, subagent, memory extraction
│   │   ├── llm/                # self-built ChatModel (net/http, OpenAI-compatible)
│   │   ├── store/              # SQLite: threads, messages, tool audit, checkpoints
│   │   └── tools/              # kb / memory / web_search / web_fetch / file & bash tools
│   ├── rag/                    # BM25 + phrase boost, chunker, embedder, hybrid, rerank, crag, processor
│   ├── parser/                 # document parsing: local (PDF/DOCX/XLSX/PPTX/TXT/MD) + MinerU fallback
│   ├── infra/
│   │   ├── adapter/            # embedding, pgvector, rerank subprocess, search/fetch chains, page cache
│   │   ├── storage/            # StorageClient + Local / MinIO
│   │   ├── config/             # Viper config.yaml + .env / COGNIK_* env, runtime hot reload
│   │   ├── database/           # PostgreSQL pool, AutoMigrate, extension & trigger migrations
│   │   ├── middleware/         # JWT / RBAC / CORS / logger / request ID
│   │   ├── runtime/            # SSE gateway, scheduler, transaction manager
│   │   └── log/ metrics/       # rotating logs, Prometheus metrics
│   ├── router/                 # public / auth / portal / admin route registration
│   └── shared/                 # dto/request|response, model, pkg (jwt/hash/errcode/response/identity/...)
├── migrations/                 # init.sql / seed_essential.sql / clear_all.sql
├── benchmark/                  # SciFact benchmark + operational/business recall tests
├── models/rerank/              # local rerank model + download script
├── rerank_server.py            # cross-encoder rerank subprocess
└── test/                       # external test packages (integration/domain/rag/agent/parser/infra/e2e)
web/
├── src/app/                    # App Router: login / portal (chat, tickets, messages) / admin (dashboard, knowledge, tickets, users, roles, audit, config)
├── src/components/             # ui / layout / shared (Markdown, charts) / chat (+ parts) / knowledge
├── src/contexts/               # ChatStreamProvider (SSE state)
├── src/hooks/                  # auth, sessions, unread count, batch selection, theme
├── src/lib/                    # api clients by domain, token/account store, RBAC helpers, types; src/proxy.ts route guard
├── src/i18n/ + messages/       # next-intl config and zh/en messages
└── test/                       # Playwright E2E + API tests (unit tests in src/**/__tests__)
docs/                           # PRD / ROADMAP / TECH / FLOW / API / TODO / CAPACITY + adr/
deploy/                         # docker-compose.yml / allinone / docker / monitoring / audit SQL
test/                           # QA manuals (shared with recall benchmark) + manual E2E script
Makefile                        # local dev, test, build and image commands
```

## Documentation

| Doc | Purpose |
|------|---------|
| [Design and development](docs/README.md) | Architecture decisions, contracts and parallel development workflow |
| [PRD.md](docs/PRD.md) | Product scope, scenarios and boundaries |
| [ROADMAP.md](docs/ROADMAP.md) | Product milestones and trade-offs |
| [TECH.md](docs/TECH.md) | Architecture, module map, data ownership, permissions, config and observability |
| [FLOW.md](docs/FLOW.md) | Business flows and data flows (state and sequence diagrams) |
| [API.md](docs/API.md) | API contract: conventions, user, knowledge, chat, ticket, system |
| [TODO.md](docs/TODO.md) | GitHub issues, milestones and verification records |
| [CAPACITY.md](docs/CAPACITY.md) | Local measurements, test evidence and verification index |
| [adr/](docs/adr/README.md) | Detailed design records: knowledge search & update, text retrieval, Obsidian Vault sync |

## License

[MIT](LICENSE)
