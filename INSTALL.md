# ARTIFEX installation and operations

This is the installation, release, deployment, and recovery runbook. It covers the published GHCR image, source builds, local binaries, the existing release workflow, and nested-Podman containment. For application configuration and development details, see [README.md](README.md); for the sandbox security model, see [docs/sandbox-execution.md](docs/sandbox-execution.md).

**Use only on systems you are authorized to test.** The default Compose file grants broad privileges for nested containers and uses host networking. Review it before running it on a host.

## Choose an installation path

| Path | Use when |
| --- | --- |
| GHCR image | Install or deploy an unmodified published release without compiling |
| Source Docker build | Test source changes or a commit without a published image |
| Local binary | Run the Go backend and embedded frontend directly on the host |
| `./install.sh` | Interactive first-time Docker or local-binary installation |
| `./dev.sh` | Development with separate backend and hot-reloading frontend |

For controlled deployments, use an exact version such as `2.3.0` or the release's immutable multi-architecture digest. Do not use `latest` or a minor alias as the deployment input. A version tag is convenient; a digest is the stronger artifact identity.

## Prerequisites and conventions

- Git, Docker, and the Compose plugin for Docker installations. Check with `git --version`, `docker version`, and `docker compose version`.
- A host compatible with the published `linux/amd64` or `linux/arm64` image. The image is not a native macOS or Windows binary; Docker Desktop or a Linux VM can run the outer container there, but the nested-Podman devices/cgroup privileges still require a compatible Linux environment and must be verified separately.
- PostgreSQL 16 for local-binary installations, or the Compose-provided PostgreSQL 16 container.
- Go matching `go.mod`, Node.js/npm, and `rsync` for local builds. The Dockerfile builds with Go 1.27.3 and Node 24; CI uses Node 22.
- Python 3 for `scripts/check-version.py`; `curl` for health checks.
- A strong PostgreSQL password in `.env`, and an LLM provider configured through `.env` or the application settings before running scans.
- Enough disk space for the image, browser dependencies, PostgreSQL data, workspace artifacts, and nested-Podman storage. The image uses the Podman `vfs` storage driver, so nested storage can consume more space than overlay-based storage.

Replace every clearly marked placeholder before executing a command. Examples below use `2.3.0`, `2.3.1`, and `2.4.0` as placeholder releases, not as recommendations to upgrade or downgrade. Select the release you actually intend to run. Commands are written for Bash on Linux/macOS unless noted.

## Configuration and supported secret injection

For Compose, create `.env` from the example and set at least `POSTGRES_PASSWORD`:

```bash
cp .env.example .env
chmod 600 .env
# Edit .env locally: set POSTGRES_PASSWORD and any required LLM settings.
```

The supported Compose variables are defined in `docker-compose.yml` and `.env.example`: PostgreSQL credentials, `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, and the `ARTIFEX_LLM_*` settings. Compose reads `.env` and injects those values into the application environment. You can also configure an LLM in the UI; its settings are persisted in PostgreSQL.

For a local binary, copy `config.example.json` to `config.json` and fill in the database fields, or set `ARTIFEX_PG_DSN`. `ARTIFEX_CONFIG` selects another configuration file. `ARTIFEX_PG_DSN` takes precedence over the JSON database settings. `ARTIFEX_SKILL_DIR` overrides `skill_dir`, which otherwise defaults to `skills/` beside the executable.

The application creates a random JWT signing key at `jwt.key` beside the executable on first run. In the image that is `/app/jwt.key`; in a local installation it is normally `./jwt.key`. Preserve this file across recreation and upgrades or all existing login sessions are invalidated. The current Compose file does **not** mount `/app/jwt.key`; use the key-preservation step below before recreating an existing app container. Do not move it into `./data`, which is the browsable workspace. The server migrates a legacy `data/jwt.key` to the executable directory when possible.

`.env`, `config.json`, `jwt.key`, database dumps, credentials, tokens, database DSNs, and private keys must not be committed or printed into logs. The repository ignores `.env`, `config.json`, and `jwt.key`, and excludes them from the Docker build context. Do not replace these supported paths with ad-hoc secret files or command-line passwords. `docker inspect` and process environment output can reveal injected secrets; do not paste them into tickets or public logs.

## Preflight checks

Run these checks from the intended source/deployment directory. They do not print secret values:

```bash
git --version
docker version
docker compose version
python3 scripts/check-version.py "v$(cat VERSION)"
test -f .env && test -f docker-compose.yml
mkdir -p data skills
POSTGRES_PASSWORD=placeholder docker compose config --quiet
for path in /dev/fuse /dev/net/tun /sys/fs/cgroup; do
  test -e "$path" || printf 'missing nested-Podman prerequisite: %s\n' "$path"
done
df -h .
```

The version check must print `version metadata consistent: <VERSION>`. Compose validation must exit successfully. The placeholder password is only for parsing; it does not start or alter a service. Confirm `.env` contains your real password before deployment without displaying it. Confirm `8787`, `8788`, and `127.0.0.1:5432` are available when using the defaults.

The app uses `network_mode: host`. The web UI/API defaults to `:8787`; the traffic-recording proxy defaults to `:8788`; PostgreSQL is published only on `127.0.0.1:5432`. Set `ARTIFEX_BIND_ADDR` and `ARTIFEX_PROXY_ADDR` in `.env` to bind specific addresses or different ports. Do not expose the UI or recording proxy publicly without an authentication and reverse-proxy boundary.

## Option A: install or deploy from GHCR

The published image is `ghcr.io/sebastian93921/artifex`. The release workflow publishes `linux/amd64` and `linux/arm64` images, verifies the multi-architecture image index, and puts its digest in the GitHub Release notes.

### Exact-version installation

Replace `2.3.0` with the intended release throughout:

```bash
VERSION=2.3.0
git clone https://github.com/sebastian93921/ARTIFEX.git
cd ARTIFEX
git checkout "v${VERSION}"
cp .env.example .env
chmod 600 .env
# Edit .env and set POSTGRES_PASSWORD plus any LLM configuration.
mkdir -p data skills

docker pull "ghcr.io/sebastian93921/artifex:${VERSION}"
docker tag "ghcr.io/sebastian93921/artifex:${VERSION}" artifex:local
docker compose up -d --no-build
```

This uses the checked-out Compose file for PostgreSQL, persistence, networking, and privileges, but does not build the app. The local `artifex:local` tag points to the selected image because that is the image name in `docker-compose.yml`.

### Digest-pinned deployment

Use the exact `sha256:...` multi-architecture image-index digest from the intended GitHub Release, not an architecture-specific manifest digest. The placeholder below is deliberately invalid until replaced:

```bash
VERSION=2.3.0
DIGEST='sha256:REPLACE_WITH_RELEASE_DIGEST'
if [[ ! "$DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  printf 'Set DIGEST to the full sha256 release digest first.\n' >&2
  exit 1
fi

git checkout "v${VERSION}"
docker pull "ghcr.io/sebastian93921/artifex@${DIGEST}"
docker tag "ghcr.io/sebastian93921/artifex@${DIGEST}" artifex:local
docker compose up -d --no-build
```

For an existing deployment, use the upgrade/rollback commands below with `--no-deps artifex` after backup instead of starting dependencies. Record the selected `VERSION` and `DIGEST` in your private deployment record. Do not retag `latest` as a substitute. The version tag identifies the source configuration; the digest identifies the pulled image manifest. If the registry digest and release notes disagree, stop and investigate rather than deploying.

If GHCR returns `unauthorized`, check that the package is public and the tag/digest exists. Authenticate through your approved GHCR credential process if required; do not put a registry token in `.env` or a command pasted into shared logs. Otherwise use the source build below.

## Option B: build and run the Docker image from source

Use this for local changes or commits without a published image:

```bash
VERSION=2.3.0
git clone https://github.com/sebastian93921/ARTIFEX.git
cd ARTIFEX
git checkout "v${VERSION}"
python3 scripts/check-version.py "v${VERSION}"
cp .env.example .env
chmod 600 .env
# Edit .env before continuing.
mkdir -p data skills

docker build --network=host \
  --build-arg "VERSION=${VERSION}" \
  -t "artifex:${VERSION}" \
  -t artifex:local .
docker compose up -d --no-build
```

Without `--build-arg`, the Dockerfile reads the version from the checked-out `VERSION` file. The build creates the static frontend, the Go binary, the egress helper, browser dependencies, and nested-Podman tooling. Host networking avoids BuildKit bridge/TLS problems on some VPN or tunnel configurations. Do not pass secrets as build arguments.

For an existing checkout with uncommitted changes, record the source commit and diff privately; a source-built image does not have the same provenance as a GHCR release artifact.

## Option C: interactive installer

From a source checkout:

```bash
./install.sh
```

Choose Docker installation or local-binary installation. The Docker path generates `.env` when absent, builds `artifex:<VERSION>` and `artifex:local`, then runs `docker compose up -d`. The local path prompts for PostgreSQL, writes `config.json`, builds the binary, and starts `./start.sh`.

The installer can offer to install Docker through `curl -fsSL https://get.docker.com | sh` and modify the user's Docker group. **That changes the host and requires explicit operator approval.** Do not select automatic OS/Docker installation in an unattended or agent-driven run. Install prerequisites yourself first when that approval is absent.

## Option D: local binary build and run

Prerequisites: Go matching `go.mod`, Node.js/npm, PostgreSQL, and network access to download modules. The following is the repository's `build.sh` workflow for the current platform:

```bash
git clone https://github.com/sebastian93921/ARTIFEX.git
cd ARTIFEX
cp config.example.json config.json
chmod 600 config.json
# Edit config.json with the local PostgreSQL connection; do not paste it into logs.
ARTIFEX_OUTPUT=./artifex ./build.sh
./start.sh
```

`ARTIFEX_OUTPUT=./artifex` deliberately places the binary where the checkout's `start.sh` expects it. `build.sh` exports the frontend, copies it to `server/webui/dist`, and embeds it with `-tags embedui`. Without `ARTIFEX_OUTPUT`, its default single-target layout is `dist/artifex-<os>-<arch>/artifex`; when running that packaged binary, use its adjacent `start.sh` and keep its `config.json`, `data/`, `skills/`, and `jwt.key` together as appropriate.

To build the checkout binary directly with version metadata:

```bash
(cd web && npm ci && npm run build:static)
mkdir -p server/webui/dist
cp -R web/out/. server/webui/dist/
CGO_ENABLED=0 go build -tags embedui -trimpath \
  -ldflags "-s -w -X main.version=$(cat VERSION)" \
  -o artifex ./cmd/artifex
./start.sh
```

Start through `start.sh` (or `start.bat` on Windows), not by relying on a bare background binary. The supervisor forwards termination signals, restarts after the self-update exit code, and backs off after abnormal exits. Defaults are web/API `:8787` and proxy `127.0.0.1:8788`; pass `-addr` and `-proxy` through `start.sh` to override them.

For cross-platform release archives, `./build.sh --release` creates Linux amd64/arm64, macOS amd64/arm64, and Windows amd64 ZIPs under `dist/`; it also writes `SHA256SUMS` when `sha256sum` or `shasum` is available. UPX is off by default; request it only after checking target compatibility. These locally built archives are not automatically published by the release workflow.

For development with a separate Next.js process, configure `config.json` or `ARTIFEX_PG_DSN`, then run `./dev.sh`. It starts the backend on `:8787`, proxy on `127.0.0.1:8788`, and frontend on `http://localhost:5173`.

## Preserve the JWT key before container recreation

The current Compose file bind-mounts only `./data` and `./skills` for the app. Before an upgrade, rollback, or other recreation of an **existing** app container, preserve `/app/jwt.key` so users are not logged out:

```bash
BACKUP_ROOT='/absolute/path/to/restricted/artifex-backups'
mkdir -p "$BACKUP_ROOT/jwt-key"
chmod 700 "$BACKUP_ROOT" "$BACKUP_ROOT/jwt-key"
APP_ID="$(docker compose ps -q artifex)"
test -n "$APP_ID"
docker cp "${APP_ID}:/app/jwt.key" "$BACKUP_ROOT/jwt-key/jwt.key"
chmod 600 "$BACKUP_ROOT/jwt-key/jwt.key"
```

Use an absolute path outside the source checkout and protect the backup like a credential. The repository does not ignore a `backups/` directory, so keeping secret-bearing backups in the checkout could expose them to a commit or Docker build context. After the new container is created and before users log in, restore the key and restart only the app:

```bash
BACKUP_ROOT='/absolute/path/to/restricted/artifex-backups'
APP_ID="$(docker compose ps -q artifex)"
test -n "$APP_ID"
docker cp "$BACKUP_ROOT/jwt-key/jwt.key" "${APP_ID}:/app/jwt.key"
docker compose restart artifex
```

This copy/restart is an operational service interruption and was not executed while writing this guide. A long-term deployment may instead use a deliberately configured single-file `/app/jwt.key` bind mount after securely creating the host file; that requires an operator-reviewed Compose change and migration. Never mount all of `/app`, and do not silently mount the browsable `./data` directory as the key directory.

## Verify installation or deployment

Run after installation, upgrade, rollback, or key restoration:

```bash
docker compose ps
APP_ID="$(docker compose ps -q artifex)"
test -n "$APP_ID"
docker inspect "$APP_ID" --format 'running_image={{.Image}}'
docker image inspect artifex:local \
  --format 'local_image={{.Id}} digests={{json .RepoDigests}} version={{index .Config.Labels "org.opencontainers.image.version"}} revision={{index .Config.Labels "org.opencontainers.image.revision"}}'
curl -fsS http://127.0.0.1:8787/api/health
printf '\n'
curl -fsS http://127.0.0.1:8787/api/ready
printf '\n'
docker compose logs --tail=200 artifex
```

Expected results:

- `docker compose ps` shows the app running and PostgreSQL healthy.
- `running_image` and `local_image` are identical, and the recorded digest is the selected artifact. For a release image, the OCI version and revision labels match the intended release and source commit. A local source build may have no repository digest or release labels; use its recorded image ID and source revision instead.
- `/api/health` returns HTTP 200 with `{"ok":true,"service":"artifex","version":"<VERSION>"}`. Current source returns the version on this unauthenticated endpoint; older releases may return only `{"ok":true}` anonymously. In that case verify the version in the authenticated UI instead of treating the reduced response as a failure.
- `/api/ready` returns HTTP 200 with `{"ready":true}`. HTTP 503 with `{"ready":false}` means PostgreSQL is not reachable/configured, even if health returns 200.
- Logs show the expected startup version and no recurring configuration, database, migration, or sandbox errors. Review and redact logs before sharing them.

Open `http://127.0.0.1:8787` and complete initial admin setup on a new installation. Health/readiness do not prove that an LLM is configured or that nested-Podman containment is working; check those separately.

For a local binary, use the same health/readiness URLs and inspect the supervisor's log. Confirm its startup banner/log reports the intended version, and verify the binary/source revision you recorded.

## Nested-Podman host and container requirements

Containment is enabled by default in `docker-compose.yml`. The image installs Podman, `fuse-overlayfs`, `uidmap`, and `slirp4netns`; configures `vfs` storage, `cgroupfs`, and file events; and runs child containers inside the app container. It does not use the host Docker socket. Do not mount `/var/run/docker.sock` or another host container socket into ARTIFEX.

The app container deliberately requires:

- `SYS_ADMIN` and `NET_ADMIN` capabilities.
- `/dev/fuse` and `/dev/net/tun` devices.
- Writable `/sys/fs/cgroup` and the host cgroup namespace.
- Unconfined seccomp, AppArmor, and `systempaths` so nested `crun` can write required `/proc/sys` settings.
- Unlimited `memlock` and `nofile=1048576`.
- Writable nested-Podman storage at `/var/lib/containers/storage` and `/run/containers/storage`; enough inodes and disk space for images and ephemeral sandboxes. These paths live in the app container, not the host's own Podman storage. They are rebuildable runtime state, not application backup data; container recreation can require nested images to be pulled again.

These grants weaken the outer container's isolation. Use a dedicated, trusted host/VM and keep the image and host kernel updated. They are not a request to add host NAT/firewall rules; the documented browser/sandbox design uses internal nested networks and scoped egress.

`docker-compose.sandbox.yml` is only a compatibility selector for `ARTIFEX_SANDBOX_EXEC=podman`; the base Compose file already contains the privileges. The saved **System settings → Podman containment** value overrides `ARTIFEX_SANDBOX_EXEC` in either direction. The toggle cannot add missing privileges to an already-running container.

To opt out explicitly, disable **Podman containment** or set `ARTIFEX_SANDBOX_EXEC=host` before creating the app. Host execution removes command-execution containment and is a security decision, not a troubleshooting default.

Known limitations:

- Sandbox startup failure logs `[sandbox] ... falling back to host execution (no containment for this run)` and continues without containment. Alert on and investigate that message.
- File tools run host-side with app privileges; command sandboxing does not constrain every file operation.
- Nested containers use `vfs`, not overlay storage; expect additional disk usage.
- Browser scope is shared across the estate, not isolated per intent.
- Sandbox processes are root inside the child container, with dropped capabilities and a read-only rootfs; there is no gVisor boundary.
- Sandbox DNS is UDP-only. Custom command/script tools without run-dir context can remain host-side.

## Persistent data, configuration, and backup

| State | Location | Recovery significance |
| --- | --- | --- |
| PostgreSQL | Compose named volume `pgdata` at `/var/lib/postgresql/data` | Application records, settings, graph data, and other database state |
| Workspace/artifacts | `./data` → `/app/data` | Task/session files, transcripts, archives, traffic, and other runtime artifacts |
| Skills | `./skills` → `/app/skills` | Local skill content and modifications |
| Compose secrets/settings | `.env` | PostgreSQL and optional LLM environment configuration |
| Local-binary configuration | `config.json`, or `ARTIFEX_CONFIG` | PostgreSQL DSN and optional `skill_dir` |
| JWT signing key | `jwt.key` beside the executable (`/app/jwt.key` in Docker) | Existing login sessions remain valid when preserved |
| Selected artifact | Private record of release version, digest, and source revision | Reproducible upgrade and rollback target |
| Backups | Operator-controlled restricted backup location | Needed for actual recovery; keep outside the Compose project when possible |

`docker compose down` without `-v` preserves the named PostgreSQL volume. **`docker compose down -v`, deleting `pgdata`, or restoring over a live database can destroy data. Do not run them as routine upgrade or rollback steps.** Bind mounts survive container removal but can be changed or deleted directly on the host.

### Cold backup

A cold backup avoids copying changing database and workspace state. It requires a maintenance window and stops writes. Run the block in a dedicated Bash session so failures stop the procedure instead of producing a partial backup silently:

```bash
set -euo pipefail
BACKUP_ROOT='/absolute/path/to/restricted/artifex-backups'
STAMP="$(date +%Y%m%d-%H%M%S)"
BACKUP_DIR="${BACKUP_ROOT}/${STAMP}"
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_ROOT" "$BACKUP_DIR"
APP_ID="$(docker compose ps -q artifex)"
test -n "$APP_ID"
docker cp "${APP_ID}:/app/jwt.key" "${BACKUP_DIR}/jwt.key"
docker compose stop artifex
docker compose exec -T postgres \
  sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' \
  > "${BACKUP_DIR}/postgres.dump"
tar -C . -czf "${BACKUP_DIR}/data-skills.tgz" data skills
cp .env "${BACKUP_DIR}/env.backup"
chmod 600 "${BACKUP_DIR}/jwt.key" "${BACKUP_DIR}/postgres.dump" \
  "${BACKUP_DIR}/data-skills.tgz" "${BACKUP_DIR}/env.backup"
docker compose start artifex
```

In the same shell, verify the dump/archive are nonempty and readable without printing their contents:

```bash
test -s "${BACKUP_DIR}/postgres.dump"
test -s "${BACKUP_DIR}/data-skills.tgz"
tar -tzf "${BACKUP_DIR}/data-skills.tgz" >/dev/null
docker run --rm -v "${BACKUP_DIR}:/backup:ro" postgres:16-alpine \
  pg_restore --list /backup/postgres.dump >/dev/null
```

Store the backup off-host with restricted access and record the release/digest beside it. If a command fails, the app may remain stopped and the backup may be incomplete; inspect the error, keep the partial files for diagnosis, and use `docker compose start artifex` after resolving the cause. A hot `pg_dump` is possible while the app runs, but file copies can then be inconsistent; use the cold procedure for a coordinated recovery point. A full `pgdata` filesystem copy is not a substitute for a PostgreSQL-consistent dump/snapshot. `pg_restore --list` checks dump readability, not full recoverability; rehearse a restore in an isolated environment when recovery assurance is required.

### Restore: destructive, maintenance-window procedure

**Restoring replaces current state and can permanently discard newer data. These commands were not executed while writing this guide. Confirm the backup, target environment, maintenance window, and a fresh safety backup with the operator first.** Application rollback alone does not require or perform a database restore.

Stop writes and recreate only the intended application state. Run the block in a dedicated Bash session; a failure can leave the app stopped or the database only partly restored and requires operator recovery. For the Compose database:

```bash
set -euo pipefail
BACKUP_ROOT='/absolute/path/to/restricted/artifex-backups'
RESTORE_DIR="${BACKUP_ROOT}/REPLACE_WITH_BACKUP_TIMESTAMP"
test -s "${RESTORE_DIR}/postgres.dump"
test -s "${RESTORE_DIR}/data-skills.tgz"
test -s "${RESTORE_DIR}/jwt.key"
test -d data
test -d skills
APP_ID="$(docker compose ps -aq artifex)"
test -n "$APP_ID"
PRE_RESTORE_DIR="${BACKUP_ROOT}/pre-restore-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$PRE_RESTORE_DIR"
chmod 700 "$PRE_RESTORE_DIR"

docker compose stop artifex
# DESTRUCTIVE: drop and recreate only the selected ARTIFEX database.
docker compose exec -T postgres \
  sh -c 'dropdb -U "$POSTGRES_USER" --if-exists "$POSTGRES_DB" && createdb -U "$POSTGRES_USER" "$POSTGRES_DB"'
docker compose exec -T postgres \
  sh -c 'pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --no-owner --exit-on-error /dev/stdin' \
  < "${RESTORE_DIR}/postgres.dump"
mv data skills "$PRE_RESTORE_DIR"/
mkdir -p data skills
tar -C . -xzf "${RESTORE_DIR}/data-skills.tgz"
docker cp "${RESTORE_DIR}/jwt.key" "${APP_ID}:/app/jwt.key"
docker compose start artifex
```

Select the compatible known-good application artifact before starting the app again; otherwise the current image can immediately reapply newer schema changes. Run the verification section afterward. The `dropdb`/`createdb` pair replaces the selected database rather than merging the backup into newer objects; `mv data skills` preserves the prior directories under `PRE_RESTORE_DIR` before extracting the backup. Keep that safety copy until recovery is verified. This procedure does not restore cluster-wide roles/tablespaces. Restoring `.env` or moving a `pgdata` volume between hosts requires separate operator review; do not overwrite configuration or volumes blindly.

## Upgrade to an exact artifact

1. Record the currently running release/digest and confirm a rollback target.
2. Take and validate a backup; preserve the JWT key.
3. Check the target release notes and `python3 scripts/check-version.py "v${VERSION}"` in its source tag.
4. Pull the exact new version or digest, retag `artifex:local`, and recreate only the app unless PostgreSQL work is explicitly authorized.
5. Restore the preserved JWT key if using the current unmounted-key Compose layout, restart only the app, and verify health/readiness/version/logs.

Example using a new exact version:

```bash
VERSION=2.3.1
git fetch --tags
git checkout "v${VERSION}"
docker pull "ghcr.io/sebastian93921/artifex:${VERSION}"
docker tag "ghcr.io/sebastian93921/artifex:${VERSION}" artifex:local
docker compose up -d --no-build --no-deps artifex
```

For a modified source tree, build from that source and run `docker compose up -d --build --no-deps artifex`. The application applies its idempotent schema initialization at startup; an application-only upgrade can still change database schema. Do not recreate PostgreSQL or unrelated services as a side effect of an app upgrade.

## Rollback to a known-good artifact

Rollback first means restoring the previously verified **application artifact**, not deleting volumes or automatically restoring the database. Use the preserved release/digest:

```bash
VERSION=2.3.0
DIGEST='sha256:REPLACE_WITH_KNOWN_GOOD_DIGEST'
if [[ ! "$DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  printf 'Set DIGEST to the full known-good sha256 digest first.\n' >&2
  exit 1
fi
git checkout "v${VERSION}"
docker pull "ghcr.io/sebastian93921/artifex@${DIGEST}"
docker tag "ghcr.io/sebastian93921/artifex@${DIGEST}" artifex:local
docker compose up -d --no-build --no-deps artifex
```

Restore the preserved JWT key if needed, restart only the app, then run all verification checks. If the failed/new version applied incompatible database changes, application rollback may not be sufficient. Review the migration impact before using the destructive database-restore procedure; do not overwrite a live database blindly.

For a local binary, stop through the supervisor's normal signal path, restore the known-good binary and its adjacent runtime files from the recorded artifact, preserve `jwt.key`, and start with `start.sh`. A binary replacement alone does not reverse database migrations.

## Maintainer release and publishing

Only maintainers with explicit release authorization should perform these steps. The existing automation is `.github/workflows/release.yml`; it publishes images and GitHub Release notes, but does not deploy a running installation.

1. Update `VERSION` to the new semantic version.
2. Synchronize frontend metadata and verify all version fields from the repository root:

   ```bash
   (cd web && npm version --no-git-tag-version "$(cat ../VERSION)")
   python3 scripts/check-version.py "v$(cat VERSION)"
   ```

3. Update `CHANGELOG.md` under `## Latest changes`; `scripts/release-notes.py` extracts the release notes.
4. Run the relevant CI checks and merge the release change. CI is defined in `.github/workflows/ci.yml` and includes backend, frontend/static-export, agent-adapter, and release-script tests.
5. On the merged release commit, verify the exact tag, create it once, and push it:

   ```bash
   VERSION=2.4.0
   COMMIT='<merged-release-commit>'
   git checkout "$COMMIT"
   python3 scripts/check-version.py "v${VERSION}"
   git tag -a "v${VERSION}" "$COMMIT" -m "ARTIFEX ${VERSION}"
   git push origin "v${VERSION}"
   ```

**Tag push and image publication are external, potentially irreversible release actions; they were not executed for this documentation change.** A pushed stable `vX.Y.Z` tag publishes the exact `X.Y.Z`, `X.Y`, and `latest` GHCR tags plus a GitHub Release. A prerelease tag publishes only the exact version and does not move the minor or `latest` aliases. The workflow checks out the tag, validates metadata, builds both architectures, verifies the published multi-architecture index digest, and only then writes the digest into the release notes and creates the release.

The workflow also supports an ordinary manual run through **Actions → release → Run workflow** with an existing `tag_name` such as `v2.4.0` and `dry_run: false`. It checks out that existing tag and republishes only the exact `X.Y.Z` tag; it does not update the minor or `latest` aliases. The rebuild can replace the version-tag manifest and produce a different digest, so deploy the digest recorded by the completed run rather than assuming an earlier digest is unchanged. Confirm the existing tag and intended overwrite before dispatching. Do not move a tag to another commit as a routine repair; follow the project's release policy and publish a new version when artifact provenance is in doubt.

For non-publishing validation on an existing tag, select `dry_run: true`. This builds both platforms without pushing, publishes no image digest, uploads `release-notes-preview` without an image section as an artifact, and creates no GitHub Release. The dry-run setting does **not** suppress the independent tag-push trigger: pushing a new tag can still start a real release, so do not treat a later manual dry run as a safeguard for that push.

After a publishing workflow completes, read the GitHub Release and verify the version, both architecture publications, and the recorded multi-architecture index digest. Use that exact artifact for deployment. A successful release is not evidence of a successful deployment.

## Focused troubleshooting

### Compose reports a missing PostgreSQL password

The `postgres` service requires `POSTGRES_PASSWORD`. Confirm `.env` exists in the Compose project directory and that the variable is set, without printing its value. Recreate only the affected service after correcting configuration; do not expose the DSN in logs.

### `/api/health` works but `/api/ready` returns 503

The backend is serving HTTP but cannot ping PostgreSQL. Check `docker compose ps`, PostgreSQL health, and redacted app logs. Confirm the database name/user and that PostgreSQL is listening on the Compose-configured `127.0.0.1:5432`. Check for a host port conflict. Do not treat health alone as readiness.

### UI or proxy is unreachable

Confirm `8787`/`8788` and any override addresses with the startup log and `docker compose ps`. Host networking means published `ports` entries are not used for the app. Ensure bind addresses match the interface you are testing and that no other process owns the ports. For remote access, verify the authorized reverse proxy/firewall path rather than binding broadly as a first response.

### GHCR pull is unauthorized or a tag is missing

Check repository/package visibility, the exact `X.Y.Z` tag or digest, and the GitHub Release/workflow result. Use approved registry credentials when needed. Do not silently substitute `latest`; use a source build or stop for an operator decision.

### Image version does not match the requested release

Inspect `artifex:local` and the running container, then confirm the tag/digest came from the intended release. Remove ambiguity by pulling the release digest and recreating only `artifex`. A successful `docker compose up` command does not prove that a new image was selected.

### Build fails on dependency downloads through a VPN/tunnel

Use the documented `docker build --network=host` path. The Compose app also intentionally uses host networking because bridged networking can stall TLS on reduced-MTU tunnels. Do not weaken certificate verification or commit local CA/proxy credentials to the Dockerfile.

### Nested Podman fails and logs host fallback

Check `/dev/fuse`, `/dev/net/tun`, writable cgroup access, capabilities, seccomp/AppArmor/`systempaths`, `memlock`, `nofile`, and available storage against the base Compose file. Confirm the saved containment toggle has not changed unexpectedly. Recreate the app with the documented privileges; toggling the setting cannot grant them to an existing container. Until fixed, command execution is not contained.

### Users are logged out after recreation

The JWT signing key changed or was not restored. Recover the preserved `jwt.key` into `/app/jwt.key` and restart only the app. Do not generate a replacement key intentionally unless session invalidation is accepted.

### Rollback still fails after restoring the old image

Check logs for schema/migration incompatibility and confirm the database/files are from a compatible recovery point. Application rollback does not reverse migrations. Use a reviewed maintenance-window restore only with a verified backup and explicit approval; never delete `pgdata` as an improvised fix.

## Documentation validation scope

The commands and coordinates in this guide were checked against the current Dockerfile, Compose files, scripts, release/CI workflows, configuration loader, JWT-key implementation, and health/readiness handlers. Safe local checks executed for this documentation change were: Bash syntax parsing of every `bash` block, local Markdown-link resolution, `docker compose config --quiet` with a placeholder password, `scripts/check-version.py`, `scripts/release-notes.py`, all 36 release-script unit tests, repository script syntax checks, `build.sh --help`, and Compose flag/help checks.

No GHCR pull, image build, installer run, local application build/run, backup, restore, tag, release, deployment, service stop/restart, or production verification was executed while preparing this guide. Those procedures are operational templates, not claims of successful live validation. The restore procedure and JWT copy/restart are explicitly unexecuted; perform them only in the approved maintenance context described above.

## Agent deployment checklist

Before making changes, an AI agent must:

1. Read `AGENTS.md` and this file; inspect the actual workflows, Compose files, configuration examples, and running installation.
2. Identify the current release, image ID/digest, source revision, persistent paths, and known-good rollback target.
3. Use only the documented GHCR, source-build, installer, or local-binary paths; use an exact release or digest, never an assumed/floating version.
4. Back up and validate recovery data before upgrades; preserve `jwt.key`; mark downtime and destructive restore/recreation steps explicitly.
5. Keep secrets out of commits, command output, logs, tickets, and public documentation; use the supported `.env`, `config.json`, environment, or UI configuration paths.
6. Preserve nested-Podman prerequisites or explicitly report the approved host-execution security tradeoff. Do not mount the host container socket or add unrelated host NAT/firewall changes.
7. Change only the requested ARTIFEX service. Do not recreate PostgreSQL, change host networking, or modify unrelated services unless explicitly authorized.
8. Verify image/version or digest, `/api/health`, `/api/ready`, and relevant logs. Report executed checks separately from unexecuted production/destructive steps and remaining operator action.
