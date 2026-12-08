# ARTIFEX installation and deployment

This guide covers Docker-based installation, upgrades, rollback, and the release workflow. For local development without Docker, see [Local development](#local-development).

## Choose an installation path

| Path | Use when |
| --- | --- |
| GHCR image | Normal installation or deploying a published version without compiling |
| Source Docker build | Testing source changes or a commit without a published image |
| `./install.sh` | Interactive first-time Docker or local-binary installation |
| Local development | Backend and hot-reloading frontend from a source checkout without Docker |

For controlled deployments, use an exact version such as `2.3.0` or an image digest. Do not use `latest` as the deployment input.

## Prerequisites

- Docker with the Compose plugin (`docker compose version`)
- A strong PostgreSQL password in `.env`
- An LLM provider configured through `.env` or the application settings
- Host support for the nested-Podman privileges in `docker-compose.yml` when containment is enabled

Do not run automatic OS/Docker installation steps without the operator's approval.

## Common configuration

Create `.env` from the example and set at least `POSTGRES_PASSWORD`:

```bash
cp .env.example .env
```

`.env`, `config.json`, database dumps, credentials, and JWT keys must not be committed or printed into logs.

The default Compose deployment uses host networking and listens on:

- `8787` — web UI and API
- `8788` — traffic recording proxy

Override `ARTIFEX_BIND_ADDR` and `ARTIFEX_PROXY_ADDR` when needed. Persistent data is stored in `./data`, `./skills`, and the `pgdata` Docker volume.

## Option A: install from GHCR

Replace `2.3.0` with the intended release throughout.

```bash
VERSION=2.3.0
git clone https://github.com/sebastian93921/ARTIFEX.git
cd ARTIFEX
git checkout "v${VERSION}"
cp .env.example .env
# Edit .env and set POSTGRES_PASSWORD plus any LLM configuration.

docker pull "ghcr.io/sebastian93921/artifex:${VERSION}"
docker tag "ghcr.io/sebastian93921/artifex:${VERSION}" artifex:local
docker compose up -d --no-build
```

The GHCR workflow publishes `linux/amd64` and `linux/arm64` images. A new tag push also updates the minor and `latest` tags; a manual workflow rerun updates only the immutable version tag. Each release note carries the multi-arch index digest, so a deployment can pin the exact image instead of a tag:

```bash
docker pull "ghcr.io/sebastian93921/artifex@sha256:<index-digest>"
docker tag "ghcr.io/sebastian93921/artifex@sha256:<index-digest>" artifex:local
docker compose up -d --no-build
```

A manual `workflow_dispatch` with `dry_run: true` validates the release without publishing: it builds both platforms without pushing, uploads the notes without an image section as an artifact, and creates no release.

If GHCR returns `unauthorized`, check that the package is public and the tag exists, or use the source build below.

## Option B: build the Docker image from source

```bash
VERSION=2.3.0
git clone https://github.com/sebastian93921/ARTIFEX.git
cd ARTIFEX
git checkout "v${VERSION}"
python3 scripts/check-version.py "v${VERSION}"
cp .env.example .env
# Edit .env before continuing.

docker build --network=host \
  --build-arg "VERSION=${VERSION}" \
  -t "artifex:${VERSION}" \
  -t artifex:local .
docker compose up -d
```

Without `--build-arg`, the Dockerfile reads the version from the checked-out `VERSION` file.

## Option C: interactive installer

From a source checkout:

```bash
./install.sh
```

Choose the Docker installation or local-binary installation. The Docker path also creates `artifex:<VERSION>` and `artifex:local` tags. Agents should not select the installer's automatic Docker/OS package installation without explicit approval.

## Local development

Prerequisites: Go matching `go.mod`, Node.js/npm, and PostgreSQL configured in `config.json` or `ARTIFEX_PG_DSN`. Do not run `start.sh` here; development runs the Go program directly so backend changes rebuild on restart.

Install the frontend dependencies once from the repository root:

```bash
cd web && npm ci && cd ..
```

Run the backend and the frontend in two separate terminals, both started from the repository root.

**Terminal 1 — backend.** API on `:8787`, traffic-recording proxy on `127.0.0.1:8788`:

```bash
go run ./cmd/artifex -addr :8787 -proxy 127.0.0.1:8788
```

**Terminal 2 — frontend.** Hot-reloading Next.js dev server on `http://localhost:3000` (`next dev`'s default port), with `/api` reverse-proxied to the backend at `AUTOPENTEST_API` (default `http://localhost:8787`):

```bash
cd web && npm run dev
```

Without `-tags embedui` the backend does not embed a frontend build, so the dev server in terminal 2 is the UI you open at `http://localhost:3000`. Stop each process with Ctrl-C in its own terminal; PostgreSQL keeps running independently.

## Verify the installation

```bash
docker compose ps
curl -fsS http://127.0.0.1:8787/api/health
curl -fsS http://127.0.0.1:8787/api/ready
```

The health response must report the expected version. Check logs if either request fails:

```bash
docker compose logs --tail=200 artifex
```

Open `http://127.0.0.1:8787` and complete the initial admin setup. Do not expose the UI or proxy publicly without an appropriate authentication and reverse-proxy boundary.

## Upgrade an existing Docker deployment

Back up PostgreSQL and local data first:

```bash
mkdir -p backups
docker compose exec -T postgres \
  sh -c 'pg_dump -U "$POSTGRES_USER" "$POSTGRES_DB"' \
  > "backups/artifex-$(date +%Y%m%d-%H%M%S).sql"
```

Preserve `./data` and `./skills` as well. Then deploy the exact new version:

```bash
VERSION=2.3.1
git fetch --tags
git checkout "v${VERSION}"
docker pull "ghcr.io/sebastian93921/artifex:${VERSION}"
docker tag "ghcr.io/sebastian93921/artifex:${VERSION}" artifex:local
docker compose up -d --no-build artifex
curl -fsS http://127.0.0.1:8787/api/health
curl -fsS http://127.0.0.1:8787/api/ready
```

For a modified source tree, replace the pull/tag steps with the source build command and run `docker compose up -d --build artifex`.

Unless the task explicitly includes database work, change only the `artifex` service. Do not recreate PostgreSQL or unrelated services.

## Rollback

Retag the previously verified image and recreate only the app:

```bash
VERSION=2.3.0
docker pull "ghcr.io/sebastian93921/artifex:${VERSION}"
docker tag "ghcr.io/sebastian93921/artifex:${VERSION}" artifex:local
docker compose up -d --no-build artifex
curl -fsS http://127.0.0.1:8787/api/health
```

Application rollback does not undo database migrations. Restore a database backup only after reviewing the migration impact; do not overwrite a live database blindly.

## Nested-Podman containment

Containment is enabled by default. The base `docker-compose.yml` deliberately grants the app container `SYS_ADMIN`, `NET_ADMIN`, `/dev/fuse`, `/dev/net/tun`, writable cgroup access, host cgroup namespace, unconfined seccomp/AppArmor/system paths, unlimited `memlock`, and a raised `nofile` limit. Do not remove these settings when containment is required.

The runtime **Podman containment** toggle cannot add missing privileges to an already-running container. Sandbox startup failures fall back to host execution and remove containment for that run; review `[sandbox]` fallback logs.

To opt out explicitly, set `ARTIFEX_SANDBOX_EXEC=host` or disable **Podman containment** in System settings. See `docs/sandbox-execution.md` for the security model and limitations.

## Release and publish a new version

1. Update `VERSION`.
2. Synchronize frontend metadata:

   ```bash
   (cd web && npm version --no-git-tag-version "$(cat ../VERSION)")
   ```

3. Update the `## Latest changes` section in `CHANGELOG.md`.
4. Run the relevant tests and merge the change.
5. Tag the resulting commit and push the tag:

   ```bash
   git tag -a v2.4.0 <commit> -m "ARTIFEX 2.4.0"
   git push origin v2.4.0
   ```

The release workflow verifies version consistency, builds and pushes both GHCR architectures, adds the image digest to the release notes, and publishes the GitHub Release. A GitHub Release does not deploy a running installation; deployment is a separate, explicit step.

## Agent deployment checklist

Before making changes, an AI agent must:

1. Read `AGENTS.md` and this file.
2. Inspect the existing installation and identify the currently running version/image.
3. Use the exact requested version or digest, never an assumed version or uncontrolled `latest`.
4. Avoid printing `.env`, credentials, tokens, database DSNs, or private keys.
5. Change only the required service and avoid host firewall/NAT changes unless separately authorized.
6. Verify the resulting image/version, `/api/health`, and `/api/ready` before reporting success.
7. Report what was changed, what was verified, and anything still requiring operator action.
