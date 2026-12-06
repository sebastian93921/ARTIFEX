# Foothold Registry

The Foothold Registry (上线列表) records assets an engagement already controls so a
later task can reuse their access, egress vantage point and identity traits instead
of exposing new infrastructure. It is metadata plus a cleanup ledger: no key
material is stored, and every persistence artefact must have a purge path.

## Gating

Writes are behind the **Full Auto Red Team** switch. Reads are always allowed;
cleanup is always allowed even when the switch is off, because keeping the target
usable must never depend on a feature flag.

- Global switch: `full_auto_redteam` setting, armed only with the confirmation word
  `FULL-AUTO-REDTEAM`; the acknowledgement timestamp is stored in
  `full_auto_redteam_ack`.
- Per-task override: `tasks.auto_redteam` is `''` (inherit), `on` or `off`.
  `on` still requires the global acknowledgement.
- `scope=all` purge requires the confirmation word `PURGE-ALL`.
- When the switch is off the agent sees no registry prompt block and every write
  tool refuses with a reason.

## Data model

- `footholds` — one row per access path: host/IP/port, access kind, user, key path
  reference, privilege, persistence kind/path, purge script, marker token, TTL,
  heartbeat protocol, isolation, escape flags, credential scope, reachable
  networks, capabilities, identity traits, ATT&CK entries, grade, appraisal.
- `foothold_beats` — heartbeat observations (ok, latency, detail), pruned to a
  bounded window.
- `foothold_purges` — cleanup attempts and their outcome.
- `foothold_appraisals` — grade history (tier, scores, stage, techniques, model,
  dropped techniques).
- `tasks.auto_redteam` — per-task switch override.

`auth_ref` is a **path** to a key on the platform host, never the key body. The
database stores only metadata; losing the work directory loses the access.

## Lifecycle

`pending` (registered, never beat) → `active` (successful heartbeat) →
`dormant` (three consecutive failures) → `lost` (ten failures or TTL expiry).
`revoked` and `purged` are terminal; a manual probe must not resurrect them.
Revoked rows remain purgeable because revoke only disables access; `purged` is the
only state where the artefact is known to be gone. TTL expiry always wins for a
live row. Every transition is recorded as a beat.

## Scope admission

`asset_id` is mandatory. `RegisterFoothold` runs `FootholdScopeCheck`, which accepts
an asset when it is:

- linked to the task (`assets.task_ids` or `task_asset_links`), or
- inside the task scope (`task_scope`: company, root domain/subdomain, IP/CIDR), or
- inside the company scope (`company_scope`).

IP containment uses the schema's `try_inet()` helper because `assets.ip` is free
text; a direct `::inet` cast would let one non-IP row break the check. A host
discovered off-graph must be inserted with `insert_assets` first, which also links
it to the task.

Registration serialises on the task with a transaction-scoped advisory lock;
concurrent registrations of the same host/access dedupe to one live row. The
per-task cap counts live rows (`pending`, `active`, `dormant`); `lost`, `revoked`
and `purged` rows do not block a replacement.

## Write scope

Agent writes (`foothold_update`, `foothold_appraise`, `foothold_revoke`,
`foothold_probe`) load the row and re-check its asset against the caller task's
scope. The registry is shared, so a task may write a row registered by another
task when that asset is inside its task/company scope; an out-of-scope asset is
refused with the scope reason. `foothold_use` and agent single purge are
task-scoped. The operator REST API is not task-scoped and may write any row.

## Grading

The tier, red score, blue score, stage and ATT&CK rules are deterministic functions
of the ledger row (`foothold/grade.go`). Tiers:

- **T0** — credential/session only, no command execution.
- **T1** — unprivileged shell, or a container shell without an escape surface.
- **T2** — privileged shell, or a container shell with an escape surface.
- **T3** — T2 plus at least two hub traits (egress, domain/cloud credentials,
  multi-segment reach, durable persistence).
- **T4** — domain admin, cloud root, or a network-device/appliance control plane.

An optional appraiser pass (`POST /api/footholds/{id}/appraise` with
`with_llm=true`) writes prose, suggested techniques and next moves. The model may
not change the grade; suggested techniques are validated against the offline
ATT&CK catalog and unknown ones are dropped and reported. An operator tier
override (`PUT /api/footholds/{id}/tier`) wins over the computed tier.

## Agent tools

- `foothold_list` — live rows from every task, this task's first.
- `foothold_register` — file a row; requires `asset_id`; persistence requires a
  purge script, and a script with a marker token must reference it.
- `foothold_update` — patch metadata, persistence and heartbeat fields.
- `foothold_use` — start a per-task `ssh -D` socks5 tunnel through an active or
  dormant ssh row; scope is re-checked.
- `foothold_probe` — run one heartbeat now.
- `foothold_appraise` — re-grade from the ledger (rules only).
- `foothold_revoke` — take a row out of service without running cleanup.
- `foothold_purge` — run the recorded cleanup script for one row or the task.
- `foothold_tunnel_stop` — stop the task's tunnel without revoking the row.

The registry tools are in the auto-approve whitelist when the effective switch is
on; other tools still need a human.

## Operator API

- `GET /api/footholds`, `GET /api/footholds/meta`, `GET /api/footholds/summary`,
  `GET /api/footholds/purges`
- `GET /api/footholds/{id}`, `GET /api/footholds/{id}/beats`,
  `GET /api/footholds/{id}/appraisals`
- `POST /api/footholds/{id}/probe`, `POST /api/footholds/{id}/revoke`,
  `POST /api/footholds/{id}/use`, `POST /api/footholds/{id}/appraise`
- `PUT /api/footholds/{id}/tier`, `PUT /api/footholds/{id}/ttps`
- `POST /api/footholds/purge`, `DELETE /api/footholds/tunnel`

The operator surface is REST; the web UI does not yet expose the switch or the
registry panel.

## Egress tunnel

`ssh -D` binds a socks5 listener on `127.0.0.1` only and is replaced per task.
The tunnel outlives the request that started it; `foothold_tunnel_stop` or
revoke/purge stops it. The SSH hop uses `StrictHostKeyChecking=no` (no pinned host
key); acceptable for an operator-owned host but a MITM could impersonate it.

The tunnel returns a socks5 URL. The built-in `http_request`/`http_do` custom
HTTP tools use the task's tunnel automatically when the tool has no explicit
proxy and is not configured to use the recording proxy. Bash must export
`ALL_PROXY`; the browser engine is not proxied. An explicit proxy in the tool's
exec config wins, and `use_recording_proxy` routes through the recording proxy
and trusts its CA instead of the foothold tunnel.

## Cleanup

The purge executor runs the recorded script on the platform host and refuses to
run when:

- persistence is recorded but the script is empty (reported as a residual), or
- the row has a marker token and the script does not reference it (ambiguous
  deletion target).

Scopes are `single`, `task`, `company` and `all` (confirmation word). An agent
single purge cannot execute another task's script. Revoked rows remain purgeable
because revoke does not remove the artefact; purged rows are skipped. Task
terminal cleanup runs task-scope purge by default when
`foothold_autopurge_on_task_end` is on.

## Limitations

- The beacon callback receiver is not wired in this build. If the row carries
  `identity.probe_url`, the prober falls back to a bounded HTTP GET; otherwise it
  reports "beacon check unavailable" and the row degrades to lost. Set
  `beat_protocol` to `http`/`tcp`/`ssh` when possible.
- The registry is metadata; it does not itself keep a shell alive. The heartbeat
  proves reachability, not session state.
- The web UI is not implemented; use the REST API.
- The design doc is the source of truth for the intended behaviour; the code and
  tests are the executable specification.
