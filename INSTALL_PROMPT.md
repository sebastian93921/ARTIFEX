# ARTIFEX installation prompt for AI agents

Read this file when the user asks you to install, upgrade, or deploy ARTIFEX.

Also read `AGENTS.md` and `INSTALL.md` before acting. This file is the agent
workflow; `INSTALL.md` is the detailed runbook. Do not guess commands or versions.

## Non-negotiable rules

- Never print, commit, or paste `.env`, passwords, API keys, tokens, private keys,
  database DSNs, or unredacted operational output.
- Do not install Docker, change OS packages, edit firewall/NAT, or expose a public
  port without explicit operator approval.
- Deploy an exact release tag or image digest. Never deploy `latest`, a minor alias,
  or an assumed version.
- Change only the `artifex` service. Do not recreate or reconfigure PostgreSQL,
  host networking, or unrelated services unless separately approved.
- Back up PostgreSQL and `./data` plus `./skills` before an upgrade.
- Verify the running version, `/api/health`, and `/api/ready` before reporting success.
- If a prerequisite is missing or a command would be destructive, stop and report it.

## 1. Intake — ask only for missing information

Collect:

1. Target host and whether ARTIFEX is already installed there.
2. Install path: published GHCR image, source Docker build, or `./install.sh`.
3. Exact version or image digest. If the user says "latest", resolve the newest
   immutable release tag and confirm it before deploying.
4. Whether Docker and the Compose plugin are already installed.
5. LLM provider and endpoint. Ask for the provider name and base URL, never the key
   in chat; the operator enters secrets directly.
6. Expected URL, TLS/reverse-proxy boundary, and whether the UI may be public.
7. Whether nested-Podman containment is required.
8. Approval to install OS/Docker prerequisites, if they are missing.

Do not ask for information you can determine safely from the host.

## 2. Preflight — inspect before changing anything

Run read-only checks:

```bash
uname -a
cat /etc/os-release 2>/dev/null || true
docker --version
docker compose version
git --version
df -h .
free -h 2>/dev/null || true
ss -ltnp 2>/dev/null | grep -E ':(8787|8788|8790)\b' || true
```

If an installation already exists, inspect it read-only:

```bash
docker compose ps
docker inspect --format '{{.Config.Image}}' artifex 2>/dev/null || true
curl -fsS http://127.0.0.1:8787/api/health || true
```

Stop and report if:

- Docker/Compose is missing and the user has not approved installing it.
- Port `8787` or `8788` is occupied by an unrelated service.
- An existing deployment would be replaced without a backup and rollback target.
- The requested version/digest is missing or ambiguous.

## 3. Install — choose the approved path

### Option A — published GHCR image (preferred)

Resolve `<VERSION>` to an exact release, for example `2.3.4`.

```bash
git clone https://github.com/sebastianmkk/ARTIFEX.git
cd ARTIFEX
git checkout "v<VERSION>"
cp .env.example .env
```

Ask the operator to set `POSTGRES_PASSWORD` and LLM configuration in `.env`
directly. Do not echo the file.

```bash
docker pull "ghcr.io/sebastianmkk/artifex:<VERSION>"
docker tag "ghcr.io/sebastianmkk/artifex:<VERSION>" artifex:local
docker compose up -d --no-build
```

For a digest-pinned deployment, replace the pull/tag image with:

```bash
docker pull "ghcr.io/sebastianmkk/artifex@sha256:<index-digest>"
docker tag "ghcr.io/sebastianmkk/artifex@sha256:<index-digest>" artifex:local
```

### Option B — build from source

```bash
VERSION="<VERSION>"
python3 scripts/check-version.py "v${VERSION}"
docker build --network=host \
  --build-arg "VERSION=${VERSION}" \
  -t "artifex:${VERSION}" \
  -t artifex:local .
docker compose up -d
```

### Option C — interactive installer

Run only when the user approves its prompts:

```bash
./install.sh
```

Do not let it install Docker or OS packages without explicit approval.

## 4. Verify installation

```bash
docker compose ps
curl -fsS http://127.0.0.1:8787/api/health
curl -fsS http://127.0.0.1:8787/api/ready
docker compose logs --tail=200 artifex
```

Confirm the health response reports the expected version. Open
`http://127.0.0.1:8787` and complete the initial admin setup. Do not expose the
UI or traffic proxy publicly without an authentication/reverse-proxy boundary.

For a source checkout, the remote MCP runtime requires:

```bash
cd adapters/agent
npm ci
```

The published image includes it. `/mcp` returns HTTP 503 until the runtime is
installed.

## 5. Upgrade an existing installation

Back up first:

```bash
mkdir -p backups
docker compose exec -T postgres \
  sh -c 'pg_dump -U "$POSTGRES_USER" "$POSTGRES_DB"' \
  > "backups/artifex-$(date +%Y%m%d-%H%M%S).sql"
```

Preserve `./data` and `./skills`, then deploy the exact new version:

```bash
VERSION="<VERSION>"
git fetch --tags
git checkout "v${VERSION}"
docker pull "ghcr.io/sebastianmkk/artifex:${VERSION}"
docker tag "ghcr.io/sebastianmkk/artifex:${VERSION}" artifex:local
docker compose up -d --no-build artifex
curl -fsS http://127.0.0.1:8787/api/health
curl -fsS http://127.0.0.1:8787/api/ready
```

## 6. Rollback

Retag the previously verified image and recreate only the app:

```bash
docker pull "ghcr.io/sebastianmkk/artifex:<PREVIOUS_VERSION>"
docker tag "ghcr.io/sebastianmkk/artifex:<PREVIOUS_VERSION>" artifex:local
docker compose up -d --no-build artifex
```

Application rollback does not undo database migrations. Do not restore a database
backup or delete volumes without reviewing migration impact and obtaining approval.

## 7. Troubleshooting

- **GHCR `unauthorized`** — confirm the package is public and the tag exists, or
  use the source build.
- **Port already in use** — identify the listener; do not kill an unrelated service.
- **Health/readiness fails** — inspect `docker compose logs --tail=200 artifex`
  and the database connection; do not report success.
- **MCP `/mcp` returns 503** — install adapter dependencies or use the published image.
- **Sandbox falls back to host execution** — report the `[sandbox]` log line and
  review nested-Podman privileges with the operator.

## 8. Final report template

Report:

- Installation path and exact version/digest
- Host and URL
- Files/services created or changed
- Health and readiness results
- Whether MCP is available
- Backup and rollback target, if upgrading
- Any approval-gated step not executed
- Any remaining operator action or residual risk

Do not claim success from a successful command alone. Success requires the verified
running version and health/readiness checks.
