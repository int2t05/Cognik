# Contributing to Cognik

Thanks for your interest in Cognik! Bug reports, feature suggestions, and code contributions are all welcome.

[简体中文](CONTRIBUTING.zh-CN.md)

## Development setup

```bash
git clone https://github.com/int2t05/Cognik.git
cd Cognik

# Start dependency services (PostgreSQL + pgvector)
docker compose -f deploy/docker-compose.yml up -d postgres

# Backend
cd server
go mod tidy
go run ./cmd/main.go

# Frontend (new terminal)
cd web
npm install
npm run dev
```

Default account: `admin` / `Admin@123`

## Code conventions

- **Go**: follow standard Go style (`go vet`, `golangci-lint`)
- **TypeScript**: follow the project ESLint config (`npm run lint`)
- **Comments**: comments in Chinese, explaining *why*, not restating code logic
- **Architecture**: Handler → Service → Repository three-layer separation; no cross-layer calls
- **API**: when changing an interface, keep `docs/API.md` in sync
- **Docs**: after code changes, update `docs/TECH.md`, `docs/FLOW.md`, `docs/API.md` or the related `docs/adr/` record to keep doc/impl consistent

## Commit conventions

Commit messages may be written in **Chinese or English**, in the format: `type: short description`

```
feat: implement BM25 hybrid retrieval
fix: fix pgvector batch write transaction
docs: update API docs
test: add ticket state machine tests
```

## Tests

Go integration tests clear test tables. Provision a dedicated PostgreSQL database with pgvector first. Domain and RAG processor tests default to `127.0.0.1:5432/cognik_test` and accept `TEST_DB_HOST`, `TEST_DB_PORT`, `TEST_DB_USER`, `TEST_DB_PASSWORD`, `TEST_DB_NAME`, and `TEST_DB_SSLMODE`. Set `COGNIK_API_TEST_DB` for the API suite. Use `-p 1` when suites share a database.

The standalone Go E2E process uses `127.0.0.1:5432/cognik_e2e`, initialized by the application's migrations and seed data. Run the authentication cases from `server` with `go test -tags=e2e ./test/e2e -run '^TestE2E_Auth_'`.

```bash
# Go integration tests (requires PostgreSQL + pgvector)
cd server
go test ./test/... -v -tags=integration -p 1

# Frontend E2E tests (Playwright)
cd web
npx playwright test
```

Make sure all tests pass before submitting a PR.

## Pull request flow

1. Fork this repository
2. Create a feature branch (`feat/xxx` or `fix/xxx`)
3. Write code + tests
4. Ensure CI passes
5. Submit a PR to `main`
6. Wait for code review

## Feedback

- Bug reports: use the Bug Report issue template
- Feature suggestions: use the Feature Request issue template
- Security issues: do **not** open a public issue; contact the maintainers directly
