# ARTIFEX development

This is the local development workflow. For installation and deployment, see [INSTALL.md](INSTALL.md).

## Prerequisites

- Go matching `go.mod`
- Node.js and npm
- PostgreSQL configured in `config.json` or `ARTIFEX_PG_DSN`
- Frontend dependencies installed once from the repository root:

  ```bash
  cd web && npm ci && cd ..
  ```

## Run the backend and frontend

Start both from the repository root in separate terminals.

**Terminal 1 — backend.** API on `:8787`, traffic-recording proxy on `127.0.0.1:8788`:

```bash
go run ./cmd/artifex -addr :8787 -proxy 127.0.0.1:8788
```

Without `-tags embedui`, the backend does not embed a frontend build.

**Terminal 2 — frontend.** Hot-reloading Next.js development server:

```bash
cd web && npm run dev
```

Open **http://localhost:3000**. This is `next dev`'s default port. The `/api` routes are reverse-proxied to the backend at `AUTOPENTEST_API` (default `http://localhost:8787`). Stop each process with Ctrl-C in its own terminal; PostgreSQL keeps running independently.

## Tests

Backend tests require a disposable PostgreSQL database; see [AGENTS.md](AGENTS.md) for the recipe.

```bash
go test ./...
python3 -m unittest discover -s scripts -p 'test_*.py' -v
```

Frontend tests and the static export:

```bash
cd web && npm test && npm run build:static
```

Agent-adapter checks:

```bash
cd adapters/agent && npm ci && npm test && npm run check
```

## Mock preview without a backend

```bash
cd web && NEXT_PUBLIC_MOCK=1 npm run dev
```

The mock preview also uses **http://localhost:3000**.
