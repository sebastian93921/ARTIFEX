# AGENTS.md — ARTIFEX

Rules for coding agents working on this tree. The GitHub Actions check is a
release gate, not an optional extra.

## Installation, release, and deployment

Follow `INSTALL.md` for procedures; do not duplicate its runbook here. Before
acting, inspect the current workflows, Compose files, configuration, and running
installation. Use only the documented GHCR, source-build, or `install.sh` paths.

- Create releases or tags only when explicitly authorized. Follow the repository's `vX.Y.Z` convention and version checks, then deploy the exact version or image digest produced by that release. Never substitute `latest`, a minor alias, or another floating tag for a pinned artifact.
- To validate the release workflow without publishing, dispatch `release` with `dry_run: true`: it pushes no image, writes the notes without an image section, uploads them as an artifact, and creates no release. Never hand-write an image digest into release notes — the section is generated only from a published, verified multi-arch index digest.
- Before an upgrade, confirm persistent data and configuration are backed up and identify a known-good rollback target. Respect the documented nested-Podman prerequisites and supported secret-injection paths; do not weaken containment or improvise secret handling.
- Change only the requested ARTIFEX service. Do not restart, recreate, reconfigure, upgrade, or otherwise change PostgreSQL, host networking, or unrelated services unless explicitly authorized.
- After installation, deployment, upgrade, or rollback, verify the running image/version or digest, `/api/health`, and `/api/ready`, and inspect relevant logs for errors. A successful command alone is not verification.
- This is a public repository: never commit secrets, tokens, credentials, private endpoints, database DSNs, private keys, or unredacted operational output. Do not print secret files or values while inspecting configuration.
- Clearly report any production or destructive steps not executed, including releases, tags, deployments, database restores, and service restarts, plus any remaining operator action.

## Review and self-review before commit

No implementation is committed until it has passed two separate reviews:

1. **Self-review** — inspect the complete diff (including untracked files) against the task and acceptance criteria. Check authorization, input validation, error handling, concurrency, secrets, and test coverage. Fix every blocking issue before proceeding.
2. **Independent review** — give a fresh reviewer the exact diff and relevant source/tests, with read-only authority. Require reproducible findings with `path:line`, a severity, and a concrete fix. Treat a reviewer summary as evidence to verify, not as approval.
3. **Functional test** — exercise the changed user-facing flow against a real backend and database, not only unit tests. Record the command, input, and observed result in the handoff.

Resolve blocking findings, re-run the affected checks, and repeat the review when the fix changes the reviewed surface. Record the review result and any accepted residual risk in the handoff. Do not commit or push while a blocking review finding is open.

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
