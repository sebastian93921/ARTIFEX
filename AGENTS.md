# AGENTS.md — ARTIFEX

Rules for coding agents working on this tree. The GitHub Actions check is a
release gate, not an optional extra.

## Installation, release, and deployment

Read `INSTALL.md` before installing, upgrading, rolling back, or deploying ARTIFEX.

- Prefer the exact-version GHCR image for an unmodified release. Use a source Docker build for code changes or commits without a published image.
- Never deploy an uncontrolled `latest` tag. Verify that the Git tag, `VERSION`, `web/package.json`, and `web/package-lock.json` agree with `python3 scripts/check-version.py vX.Y.Z`.
- For a release, update `VERSION`, run `(cd web && npm version --no-git-tag-version "$(cat ../VERSION)")`, update `CHANGELOG.md`, merge the change, then push one `vX.Y.Z` tag. The release workflow publishes GHCR images and release notes; it does not deploy a running installation.
- For deployment, inspect the current image/version first and change only the required service. Do not recreate PostgreSQL or unrelated services unless explicitly requested.
- Preserve the nested-Podman privileges in `docker-compose.yml` when containment is required. Do not add host NAT/firewall rules as a substitute for the documented browser/sandbox design.
- Never print or commit `.env`, `config.json`, credentials, tokens, database DSNs, or private keys.
- After every install, upgrade, or rollback, verify the running image/version and both `/api/health` and `/api/ready`. A successful command alone is not a verified deployment.

## CI is a hard gate

`.github/workflows/ci.yml` runs on every push to `main` and on every pull
request:

- **backend** — builds every Go package and runs its tests against a fresh
  disposable PostgreSQL database per package.
- **frontend** — `web` unit tests and the static Next.js export
  (`npm run build:static`).
- **agent-adapter** — adapter unit tests, syntax checks, and an E2E run against
  a real backend.

A red run blocks the change. Before you push:

1. Run the checks for the code you touched locally (recipes below).
2. Read the result. `go test ./... | tail` returns `tail`'s exit code, not
   `go test`'s — use `set -o pipefail`, or read the `ok` / `FAIL` lines.
3. Push only when the relevant job is green locally.

`npm run build` is not the shipped build; the CI job runs
`npm run build:static`. Do not assume a successful `next build` proves the
static export.

## Run the CI jobs locally

### backend

The CI service is PostgreSQL 16 with a fresh database per package. On this
workstation the test cluster is `pg-test` on `127.0.0.1:5544`:

```bash
export LD_LIBRARY_PATH="$HOME/.local/opt/pg17/lib"
~/.local/opt/pg17/bin/pg_ctl -D /opt/artifex/pg-test \
  -o "-p 5544 -k /tmp -h 127.0.0.1" -w -l /opt/artifex/pg-test/log start
pg_isready -h 127.0.0.1 -p 5544
```

Build the CI's init helper once (it applies the supplementary tables the server
expects), then run each package against its own fresh database:

```bash
export PGHOST=127.0.0.1 PGPORT=5544 PGUSER=artifex_test PGPASSWORD=test_only_password
index=0
while IFS= read -r package; do
  index=$((index + 1))
  db="artifex_ci_${index}"
  createdb "$db"
  dsn="postgres://artifex_test:test_only_password@127.0.0.1:5544/${db}?sslmode=disable"
  ARTIFEX_PG_DSN="$dsn" ./init-test-db   # db.Open + EnsureLLMUsageTable + EnsureLLMRecordsTable
  ARTIFEX_PG_DSN="$dsn" go test -p 1 "$package" -count=1
  dropdb --force "$db"
done < <(go list ./...)
```

`init-test-db` is the small `main` embedded in the workflow: it opens
`ARTIFEX_PG_DSN`, then calls `EnsureLLMUsageTable` and
`EnsureLLMRecordsTable`. Without it, server tests fail on missing tables.
`schema.sql` is applied by `db.Open`, so each package needs a fresh database —
never reuse one between packages.

### frontend

```bash
cd web
npm ci
npm test
npm run build:static
```

### agent-adapter

```bash
cd adapters/agent
npm ci
npm test && npm run check
```

Then the E2E test against a real backend and a database:

```bash
ARTIFEX_ADAPTER_E2E=1 \
ARTIFEX_PG_DSN="postgres://artifex_test:test_only_password@127.0.0.1:5544/artifex_adapter_e2e?sslmode=disable" \
go test ./server -run '^TestAgentAdapterE2E$' -count=1 -v
```

## When CI fails

1. Open the failed job in Actions. The REST log download needs an
   authenticated token; the job page in a browser lists the failing step and
   its annotation.
2. Reproduce that package/test locally with a fresh database before changing
   code.
3. Fix the cause, re-run the local check, and push the fix.
4. If the failure does not reproduce locally and the diff cannot affect it
   (for example a docs- or screenshots-only commit), treat it as a flake:
   re-run the failed job once. If it repeats, fix the test rather than
   re-running again.

Do not make a red run green by deleting or skipping the failing test without a
reason.

## Hygiene

- Keep `go.mod` / `go.sum` and the npm lockfiles in sync with the code; CI runs
  `npm ci` and builds with the checked-in Go version.
- Do not commit build output (`web/.next`, `web/out`, `node_modules`, `dist`) or
  local databases.
- The `actions/checkout@v4` / `actions/setup-go@v5` Node 20 deprecation notice
  is a warning, not a failure.
- Screenshot-only and docs-only commits still run the full CI. If the backend
  job fails on such a commit, re-run it; the diff cannot be the cause.
