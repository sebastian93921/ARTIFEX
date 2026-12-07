# Sandboxed tool execution

Agent tools that execute commands run inside a **per-intent nested Podman
container** in the ARTIFEX app container — not on the host and not through the
host's docker socket. The container is created on the first Bash call for an
intent, reused for the rest of that intent, and removed when the intent ends.

## Containment model

| Control | Implementation |
| --- | --- |
| Podman-in-Docker | The app image ships `podman` (vfs storage, cgroupfs, file events). Podman runs inside the app container; sandbox containers are children of the app container, never siblings on the host. |
| No secrets | Sandbox env is an explicit allowlist: `PATH`, `HOME`, `TMPDIR`, the three proxy vars, and CA paths when configured. Host env (LLM keys, JWT key, DB DSN) is never forwarded. |
| Read-only root | `--read-only` rootfs; `/tmp` and `/dev/shm` are ephemeral tmpfs. |
| Run-dir-only mount | The intent run dir is mounted rw at `/work` and at its own host path (so host-side Read/Write and sandboxed commands agree on paths). The app toolset is mirrored read-only through `/usr`, `/opt`, the Playwright cache, `/app/browser_engine` and `/app/skills`; `/app/data`, `/app/keys`, `/run/secrets` and other credential paths are never mounted. |
| Toolset | `ARTIFEX_SANDBOX_HOST_TOOLSET=1` by default: the sandbox sees the same binaries as the ARTIFEX image (nmap, curl, wget, jq, git, Node, Python, Patchright and any other installed tools) through read-only mounts. Set it to `0` to use a clean image without the host toolset. |
| Scoped egress | Sandbox containers join an `--internal` Podman network with **no default gateway**. The only reachable peer is the per-intent egress container. |
| Egress proxy | A stdlib Go forward proxy (CONNECT tunneling, optional upstream/capture chain) allows destinations from the intent allowlist and refuses everything else with `403 egress denied: <host> not in scope`. Out-of-scope CONNECTs never dial. |
| Scoped DNS | The same egress container serves DNS on UDP :53. Only allowlisted names resolve (public DNS forwarding); anything else returns NXDOMAIN, so tools can resolve targets but cannot resolve exfil/C2 hosts. |
| No rebinding | The proxy resolves allowlisted names itself and dials a pinned public IP; literal private/loopback/link-local destinations are refused unless explicitly allowlisted by CIDR. |
| Caps | `--cap-drop ALL`, `--security-opt no-new-privileges`, `--pids-limit 256`, `--memory 2g`, `--cpus 1` (image may be configured). |
| Teardown | Intent end removes the container, egress container and network. Containers carry `artifex.sandbox=1`. |
| Fail-open | If the sandbox cannot start (no podman, missing image, network error), the intent logs `[sandbox] ...; falling back to host execution (no containment for this run)` and continues on the host. A sandbox problem never fails an agent run. |

## What is routed

- `Bash` — wrapped at tool assembly, so planner, workers, chat agents and the
  finding-retester all execute shell commands in the sandbox. Background
  (`run_in_background`) commands run detached inside the container and write to
  `<run dir>/.sandbox/task-<id>.log`, which the agent reads with Read.
- `shell_open` (interactive PTY) — the PTY command jumps into the same
  per-intent container with `docker exec`-equivalent Podman exec.
- Custom tools of kind `command` and `script` (Python) — executed through the
  sandbox for the calling intent; scripts are written under the run dir and run
  inside the container with the params JSON on stdin.
- Browser (browser MCP sidecar) — the browser engine runs in its own sandboxed
  container on an internal network. A trusted relay process in the app container
  listens directly on `127.0.0.1:9222` and forwards through the dual-homed egress
  container to the browser's DevTools relay. No container port is published and
  no NAT rules are added. Page loads go through the same scoped proxy/DNS.
- `WebFetch`/`WebSearch` stay host-side by design (pure Go clients).

## Allowlist

Per intent: hosts derived from the task scope and its assets (worker/planner),
or from the finding's assets and its task scope (finding retest), plus every
configured LLM gateway host and `ARTIFEX_SANDBOX_ALLOW`. Root-domain scope
entries also add `*.domain`. Bare IP entries (asset IPs, IP scope rows) are
matched as /32 or /128 networks, so IP-only targets are reachable through the
proxy and resolvable in scope.

The shared browser sidecar cannot be per-intent: its allowlist is the union of
all registered assets and task scope plus LLM gateways, rebuilt on sidecar
restart.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `ARTIFEX_SANDBOX_EXEC` | `podman` | Container execution is the default, including an unset variable. Set `host`/`off`/`false`/`0`/`disabled`/`none` to opt out. A saved `podman_containment` setting overrides this default in both directions. |
| `ARTIFEX_SANDBOX_CLI` | `podman` | Container CLI used for nested containers. |
| `ARTIFEX_SANDBOX_IMAGE` | `python:3.12-slim-bookworm` | Tool image for intent containers. Needs `/bin/sh`; `bash`/`timeout` are used when present. |
| `ARTIFEX_SANDBOX_BROWSER_IMAGE` | same as `ARTIFEX_SANDBOX_IMAGE` (`python:3.12-slim-bookworm`) | Browser image; the read-only toolset mounts provide `/app/browser_engine/engine.py`, Patchright and the Playwright Chromium cache. |
| `ARTIFEX_SANDBOX_HOST_TOOLSET` | `1` | Mirror the ARTIFEX toolset read-only into every tool/browser sandbox: `/usr`, `/opt`, Playwright cache, browser engine and skills. Set `0` to disable these mounts. |
| `ARTIFEX_SANDBOX_EGRESS_BIN` | `/app/artifex-egress`, else cross-compiled | Static egress proxy binary. |
| `ARTIFEX_SANDBOX_CA` | empty | Extra CA appended to the image's public roots and mounted read-only at `/etc/artifex/ca-bundle.pem` (exported as `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS` and `GIT_SSL_CAINFO` inside the sandbox). |
| `ARTIFEX_SANDBOX_UPSTREAM_PROXY` | empty | Chain the egress proxy through a capture/global proxy (e.g. `host.containers.internal:8788`). |
| `ARTIFEX_SANDBOX_ALLOW` | empty | Extra comma-separated hosts/CIDRs for every intent. |
| `ARTIFEX_SANDBOX_MEMORY` / `_CPUS` / `_PIDS` | `2g` / `1` / `256` | Resource caps. `0` disables the memory/CPU quota; PID `0` maps to Podman's unlimited `--pids-limit=-1`. |
| `ARTIFEX_SANDBOX_CAP_ADD` | empty | Comma-separated capabilities to add after `cap-drop=ALL`, e.g. `NET_RAW,NET_BIND_SERVICE` for nmap/raw-socket and privileged-port use cases. |

## Runtime toggle

**System settings → Podman containment** persists the boolean `podman_containment`
setting, which takes precedence over `ARTIFEX_SANDBOX_EXEC` in both directions:

| Saved `podman_containment` | `ARTIFEX_SANDBOX_EXEC` | Effective mode |
| --- | --- | --- |
| unset | unset or any container-enabled value | container |
| unset | `host` / `off` / `false` / `0` / `disabled` / `none` | host |
| `true` | any | container |
| `false` | any | host |

`GET /api/settings` reports the effective value and `PUT /api/settings` accepts it.
Saving applies without a process restart: the current browser sidecar stops, the
sidecar for the selected mode starts, the browser MCP is respawned with matching
launch args, and the agents are rebuilt. A single save that also changes
`browser_engine` reconciles both together in one pass instead of racing two
stop/start sequences. Tool execution resolves the effective mode when an intent
starts, so an intent that already opened a container keeps it until it ends.

The toggle only selects the mode; it cannot add capabilities. Container mode
requires the nested-Podman privileges included in the default Compose deployment
(or the compatibility override).

## Deployment

**Sandbox execution is the default.** The base `docker-compose.yml` sets
`ARTIFEX_SANDBOX_EXEC=podman` and includes the nested-Podman privileges:
`SYS_ADMIN`, `NET_ADMIN`, `/dev/fuse`, `/dev/net/tun`, a writable
`/sys/fs/cgroup`, host cgroup namespace, unconfined seccomp/AppArmor/system
paths and unlimited `memlock`. A fresh `docker compose up -d --build` therefore
uses containment without an override.

`docker-compose.sandbox.yml` remains as an optional compatibility selector for
legacy stacks. It only selects `ARTIFEX_SANDBOX_EXEC=podman`; the base
`docker-compose.yml` already carries the privileges, so no duplicate security
entries are added.

```sh
POSTGRES_PASSWORD=... docker compose -f docker-compose.yml -f docker-compose.sandbox.yml up -d --build
```

`systempaths=unconfined` is required: without it crun cannot write
`/proc/sys/net/ipv4/ping_group_range` (Docker mounts `/proc/sys` read-only) and
every nested container fails to start, silently degrading the run to host
execution.

To run without containment, set System settings → **Podman containment** to
`false`, or set `ARTIFEX_SANDBOX_EXEC=host` explicitly. The saved setting
overrides the new default in both directions. Enabling containment at runtime
on an app container started without the required privileges still fails back to
host execution; the toggle cannot grant capabilities to a running container.

The Dockerfile installs `podman`, `fuse-overlayfs`, `uidmap`, `slirp4netns`,
configures vfs storage (`storage.conf`) and the cgroupfs/file event engine
(`containers.conf`), and bakes `/app/artifex-egress`.

## Tests

`sandbox/` holds unit tests plus opt-in container tests (`ARTIFEX_SANDBOX_TEST=1`):

- `TestDockerContainment` — no host secrets (path + env), no direct external
  egress, out-of-scope DNS refused, in-scope target reachable through the proxy,
  read-only rootfs, run-dir-only write, caps/pids/memory/network inspection.
- `TestBashToolRunsInSandbox` — the real `Bash` tool executes in the container
  (hostname differs, host-path run dir visible, background log lands in the run
  dir).
- `TestScriptStdinInSandbox` — a Python process inside the container reads the
  tool params JSON from stdin.
- `TestSandboxFallback` — a bad image falls back to host execution and records it.
- `TestFindingRetestInSandbox` — reruns a finding's PoC (unauthenticated
  `GET /mcp`) inside a real per-intent sandbox and records proxy, direct-egress
  and HTTP status/body evidence (optionally to
  `ARTIFEX_SANDBOX_TEST_RETEST_OUT`).
- `TestBrowserContainment` — a hostile page cannot read `file://`, an
  out-of-scope IP is refused by the proxy (page shows the 403), an in-scope
  target loads, and the browser container is read-only/capped.

They run either against a local Docker/Podman CLI or nested inside an app-like
container (`ARTIFEX_SANDBOX_TEST_CLI=podman`). The sandbox compose override is
verified by running the suite in `python:3.12-slim-bookworm` + podman 4.3.1 with
exactly the `docker-compose.sandbox.yml` grants (`SYS_ADMIN`, `NET_ADMIN`,
unconfined seccomp/AppArmor/system paths, host cgroup namespace,
`/sys/fs/cgroup` rw).

## Limitations

- **Host fallback removes containment.** Any sandbox start failure executes on
  the host with a log line; alert on `[sandbox]` fallback logs. Custom
  command/script tools without a run-dir tool context also stay host-side.
- **File tools stay host-side.** Read/Write/Edit/LS/Glob/Grep are not
  containerized; they operate on the host filesystem with the app's privileges.
  Bash is the boundary that matters for command execution, but a malicious agent
  could still read host files through Read.
- **Shared browser scope.** Browser egress is the union of the estate, not the
  intent scope; adding targets requires a browser restart to refresh it.
- **Image content.** Containment is only as good as the image: tools that need
  extra privileges or missing binaries behave differently. `curl` may be absent.
- **Root in container.** Sandbox processes run as root inside the container;
  caps are dropped and the rootfs is read-only, but a kernel vulnerability is the
  remaining escape path (plain Podman, no gVisor).
- **DNS is UDP-only** and must be reachable; TCP fallback queries are not served.
- **/tmp writes are ephemeral** and invisible to the host; only the run dir
  persists.
