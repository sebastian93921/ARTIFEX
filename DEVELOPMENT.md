# ARTIFEX development

Run the Go backend and the hot-reloading Next.js frontend from a source checkout. For Docker
installation, deployment, and the release workflow, see [INSTALL.md](INSTALL.md). Contributor and
CI rules live in [AGENTS.md](AGENTS.md).

## Prerequisites

- Go matching [go.mod](go.mod) (`go 1.27.3`).
- Node.js and npm. CI uses Node.js 22; the Docker build uses Node.js 24.
- A reachable PostgreSQL server. CI uses PostgreSQL 16.

## 1. Install dependencies

From the repository root, install the frontend dependencies once:

```bash
cd web && npm ci && cd ..
```

Go modules are downloaded automatically by `go run` and `go test`; `go mod download` is optional.

## 2. Configure PostgreSQL

The backend reads its database connection from `ARTIFEX_PG_DSN` or `config.json`, with environment
variables taking precedence. Pick one:

```bash
cp config.example.json config.json
# Edit database.host, port, user, password, and dbname.
```

```bash
export ARTIFEX_PG_DSN='postgres://user:password@127.0.0.1:5432/artifex?sslmode=disable'
```

`ARTIFEX_PG_DSN` wins over `config.json`; inside the file, `database.dsn` wins over the individual
fields. `ARTIFEX_CONFIG` selects a different config file. PostgreSQL must be reachable; the backend
creates the target database if it is missing (when the role may create databases) and applies
`db/schema.sql` on startup. `.env` is only for Docker Compose — `go run` does not read it.

## 3. Run two terminals

Start both from the repository root.

**Terminal 1 — backend (repository root).** JSON API on `:8787`, traffic-recording proxy on
`127.0.0.1:8788`. It uses the database configuration from Step 2; if you chose the environment
variable, export it in this shell:

```bash
go run ./cmd/artifex -addr :8787 -proxy 127.0.0.1:8788
```

**Terminal 2 — frontend (repository root).** Next.js dev server with `/api` proxied to the backend:

```bash
cd web && npm run dev
```

Open **http://localhost:3000**. `next dev` serves on port 3000, and the `/api/*` rewrite targets
`AUTOPENTEST_API` (default `http://localhost:8787`). On a fresh database the first visit redirects to
`/setup` to create the administrator password.

Without `-tags embedui`, the backend does not embed a frontend build, so `:8787` is API-only; the UI
is the dev server at `http://localhost:3000`. Stop each process with Ctrl-C in its own terminal.

If a Docker deployment already occupies `8787` or `8788`, stop it first or pass free ports to
`-addr`/`-proxy` and point `AUTOPENTEST_API` at the backend port.

## 4. Run tests

Frontend, from `web/`:

```bash
cd web
npm test              # unit tests (node --test)
npm run typecheck     # tsc --noEmit
npm run build:static  # CI's build; npm run build is not the shipped build
```

Backend tests need a disposable PostgreSQL database. CI gives every Go package its own fresh
database, applies `db/schema.sql` via `db.Open`, and seeds the metering tables with a small
`init-test-db` helper. Use the per-package loop in [AGENTS.md](AGENTS.md#run-the-ci-jobs-locally);
for a single package:

```bash
ARTIFEX_PG_DSN='postgres://user:password@127.0.0.1:5432/artifex_test?sslmode=disable' \
  go test -p 1 ./config -count=1
```

Repository scripts have their own tests:

```bash
python3 -m unittest discover -s scripts -p 'test_*.py' -v
```

Agent adapter checks:

```bash
cd adapters/agent && npm ci && npm test && npm run check
```

## 5. Mock preview (no backend)

The frontend can run entirely from static fixtures:

```bash
cd web && NEXT_PUBLIC_MOCK=1 npm run dev
```

Open **http://localhost:3000**. No PostgreSQL, backend, or API keys are needed. Mock mode bypasses
the login redirect, uses a fake `mock-demo` token, and answers `/api/*` calls from the fixtures in
`web/src/lib/mock/`.

Limitations:

- The dataset is static demo data (one "Acme" company with sample tasks, findings, and traffic), not
  your database.
- Writes are acknowledged without persistence and in-memory changes reset on reload.
- Unmatched endpoints return empty defaults; the Notifications page errors because no notification
  metadata is mocked ([docs/VERIFICATION.md](docs/VERIFICATION.md)).
- There is no real authentication, scan execution, LLM call, or traffic capture. Use the two-terminal
  workflow to test real behavior.
- `NEXT_PUBLIC_MOCK` is read when the dev server starts; restart it after changing the value.

## Troubleshooting

- `Database configuration not found` — set `ARTIFEX_PG_DSN` or add `database` to `config.json`.
- `address already in use` — another process (often the Docker deployment) holds `:8787`/`:8788`;
  stop it or choose other ports.
- UI loads but API calls fail — confirm Terminal 1 is running and that `AUTOPENTEST_API` matches the
  backend address.
