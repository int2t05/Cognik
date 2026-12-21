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
make test

# Frontend E2E tests (Playwright)
cd web
npx playwright test
```

## Pull request flow

1. Search [GitHub Issues](https://github.com/int2t05/Cognik/issues) first. Reuse or open an issue with scope, acceptance criteria, dependencies and verification steps. Track progress in the issue and durable decisions in docs.
2. Branch from the latest main using `<type>/<issue>-<slug>`, for example `test/19-regression`. External contributors should fork first. Give parallel tasks separate worktrees, test databases and ports. Wait for prerequisite PRs to merge.
3. Reproduce the problem or add a regression test before changing code. Check the docs, run the relevant tests, and record before/after evidence, skipped checks and unverified behavior.
4. Within the granted scope, AI agents may open issues, commit and push task branches, and open a Draft PR targeting main. Use `Closes #19` for complete delivery or `Refs #19` for partial work. Include risks and rollback steps.
5. Agents address feedback on the same branch. Maintainers perform final review and merge. Never push directly to main, force-push or merge your own PR.

## Worktree management

From the primary checkout, run `git fetch origin main`, then `git worktree add -b test/19-regression .worktrees/19-regression origin/main`. Substitute the task number and slug. Use `git push -u origin HEAD` for the first push. Keep all task worktrees under the primary checkout's `.worktrees/` directory. Never nest them inside another task checkout.

Only clean up registered, unlocked task worktrees there after the matching same-repository PR merges into main. Its head commit must match local HEAD. Keep the worktree if `git status --porcelain --ignored --untracked-files=all` produces output, an operation is in progress or any check fails. After verification, run `git worktree remove -- .worktrees/19-regression` from the primary checkout. Never force removal. Keep local and remote branches.

## Feedback

- Bug reports: use the Bug Report issue template
- Feature suggestions: use the Feature Request issue template
- Security issues: do **not** open a public issue; contact the maintainers directly
