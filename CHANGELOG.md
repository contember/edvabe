# Changelog

All notable changes to edvabe land here. Format roughly follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## v0.4.5 — 2026-12-22

### Fixed

- **The start command runs as the user the template sets, not as root.**
  As in E2B, it now runs as the last `setUser()` of the template, also
  when that is in its parent template, with that user's `HOME`. So the
  sandbox's default user can signal a process the start command left
  behind. The template build fails when that user does not exist. A
  template that ends with `setUser('user')` and whose start command
  needs root must now use `setUser('root')`. Rebuild a template to pick
  this up, its parent templates first; with `EDVABE_REUSE_IMAGES=1`
  remove `edvabe/envd-source:latest` before that. A template without
  `setUser()` still builds and starts as root, where E2B uses `user`.
- **Pause on timeout keeps a paused sandbox and does not freeze a resumed
  one.** A sandbox paused outside edvabe, or one whose container state
  could not be read, was destroyed with its files when its timeout passed.
  It is now recorded as paused, or tried again on the next sweep. A
  sandbox that a `connect` resumes while the timeout pauses it stays
  running.

## v0.4.4 — 2026-12-09

### Fixed

- **`connect` starts a sandbox whose container was stopped outside
  edvabe.** After `docker stop` (or a crash, or the Docker Desktop
  dashboard) the registry still held the sandbox as running, so
  `connect` answered 200 without starting the container and every port
  call failed with a 502 after 30 s. `connect` now checks the
  container's state: a stopped container is started again (files kept,
  memory lost, as for a demoted sandbox) and answered with 201, also
  when edvabe had paused the sandbox before; a container paused outside
  edvabe is unpaused. If the start fails, `connect` returns the error
  and the sandbox is reported as paused. `GET /sandboxes/{id}` reports
  such a sandbox as `paused`, `pause` records it as paused instead of
  failing with a 500, and the legacy `resume` and the dashboard's resume
  start it. A sandbox whose container was removed answers 404. The list
  still shows `running` until one of these calls runs.
- **Pause on timeout keeps a sandbox whose container was stopped outside
  edvabe.** `docker pause` fails on a stopped container, and edvabe then
  destroyed the sandbox with its files. It now records the sandbox as
  paused, so a later `connect` starts it again with its files.

## v0.4.3 — 2026-11-25

### Fixed

- **Python SDK 2.64 can create and connect to sandboxes.** It calls
  `POST /v2/sandboxes` and `POST /v2/sandboxes/{sandboxID}/connect`,
  which edvabe answered with a plain-text 404, so `Sandbox.create()`
  failed. Both are now served like their v1 counterparts.
- **`connect` without a timeout no longer expires the sandbox.** SDK 2.64
  sends `{}`; edvabe set the TTL to zero. An omitted timeout now means
  the API default of 300 s, and, as on E2B, connect only extends a
  running sandbox's TTL, never shortens it. `memory:false`
  (`on_resume="reboot"`) is still ignored: a frozen sandbox resumes with
  its memory.
- **Python SDK 2.20 `Sandbox.connect()` reaches the control plane.** The
  SDK sends `E2b-Sandbox-Id` on `POST /sandboxes/{sandboxID}/connect`,
  and the header-first dispatcher proxied it to envd (401 on a running
  sandbox, a hang on a paused one). The control plane's sandbox API
  paths now win over a header naming envd, the code interpreter or no
  port; user-service ports and Host-based routing are unchanged.
  Known limit: 2.20's `Sandbox.connect(id)` returns a handle without the
  header, so with `E2B_SANDBOX_URL` its own envd calls still cannot reach
  the sandbox; the handle from `Sandbox.create()` keeps working.

## v0.4.2 — 2026-11-25

### Fixed

- **Control-plane success codes now match E2B's API.** The generated
  Python SDK client parses only the documented status code and treats any
  other 2xx as a failure, so `Template.build()` failed with
  `BuildException: Failed to request build`
  ([#6](https://github.com/contember/edvabe/issues/6)).
  - `POST /v3/templates` (and the legacy `POST /templates`): 201 → 202.
  - `GET /templates/{templateID}/files/{hash}`: 200 → 201. A Python
    template with a `copy()` step failed with `Failed to get file upload
    link`.
  - `POST /sandboxes/{sandboxID}/resume` (deprecated): 200 → 201, and
    409 for a sandbox that is not paused (was 200).
  - `POST /sandboxes/{sandboxID}/connect`: 201 when it resumes a paused
    sandbox, 200 when the sandbox was already running (was always 200).
  - `GET /health`: 204 → 200.

## v0.4.1 — 2026-10-24

### Fixed

- **Sandbox proxy no longer cuts streams that start while the request body
  is still being relayed.** Go's HTTP/1 server closed the inbound request
  body as soon as the proxied response began. When the backend answered
  before the transport's final EOF read of that body (envd's Connect
  `process.Process/Start` does this when the host is busy), the transport
  failed the request write, closed the upstream connection, and the client
  saw the stream drop (`ReverseProxy read error during body copy: … use of
  closed network connection`). The proxy now enables full duplex on every
  request, so the body keeps flowing upstream.

## v0.4.0 — 2026-06-05

### Added

- **Skip the startup envd/base rebuild via `EDVABE_REUSE_IMAGES=1`.**
  When set, `edvabe serve` reuses an existing `edvabe/base:latest` /
  `edvabe/envd-source:latest` instead of rebuilding it (the multi-minute
  envd compile). Default off — a bumped `EnvdSourceSHA` or Dockerfile
  always triggers a fresh rebuild for correctness. Intended for CI, which
  sets it after restoring the images from a cache: the cache key MUST pin
  the edvabe version so a bumped image busts it (else a stale envd would
  be reused). Opt-in.

## v0.3.0 — 2026-06-03

### Added

- **Configurable container security via `EDVABE_SECURITY_OPT`.** Sets
  `HostConfig.SecurityOpt` (comma-separated) on every spawned sandbox.
  When set it replaces edvabe's default `seccomp=unconfined,
  apparmor=unconfined`; unset keeps that default. `systempaths=unconfined`
  is recognized specially and translated to empty
  `MaskedPaths`/`ReadonlyPaths` (Docker CLI sugar the daemon rejects as an
  API-level opt) so in-sandbox bubblewrap can mount a fresh `/proc`.
  Opt-in; relaxes the sandbox's isolation.
- **Extra bind mounts via `EDVABE_EXTRA_BINDS`.** Adds bind mounts
  (`host:ctr[:ro]`, comma-separated) to every spawned sandbox on top of
  the per-request ones. Lets the operator share host fixtures (e.g. LLM
  replay snapshots) with sandboxes for deterministic local testing.
  Opt-in.

### Fixed

- Dashboard overview now lists sandboxes and templates in a stable order
  (by `CreatedAt`, then `ID`) instead of Go map iteration order.

## v0.2.0 — 2026-04-24

### Fixed

- `SetTimeout` no longer returns `ErrExpired` (410) for a paused
  sandbox whose original running-TTL has lapsed — same state-guard
  the `Connect` path got in v0.1.1. Matters when SDK code calls
  `sandbox.setTimeout()` on a paused sandbox ahead of `connect()`.

### Added

- **Sandbox registry rehydration on startup.** `edvabe serve` now
  enumerates every `edvabe.managed=true` container on the Docker
  daemon and rebuilds its in-memory sandbox registry from Docker
  labels + container state. Paused sandboxes survive edvabe
  restarts and SDK `reconnect(sandboxId)` works across them. New
  sandbox-level labels (stamped at Create time):
  - `edvabe.sandbox.template.id`
  - `edvabe.sandbox.template.alias`
  - `edvabe.sandbox.token.envd`
  - `edvabe.sandbox.token.traffic`
  - `edvabe.sandbox.ontimeout`

  Containers created before this release (missing the new labels)
  still rehydrate with `State` / `PauseMode` / resource limits /
  metadata intact, and remain destroyable. The envd access token
  is not recoverable for them, so SDK reconnect against pre-upgrade
  sandboxes will fail envd auth — destroy and recreate.

## v0.1.1 — 2026-04-24

### Fixed

- `Connect` no longer returns `ErrExpired` (410) when resuming a
  paused sandbox whose original running-TTL has lapsed. Paused
  sandboxes have their own lifecycle (`FreezeDuration` → demote,
  `StoppedGCAfter` → destroy); the running-TTL check now only applies
  to running sandboxes. Previously, any sandbox paused past its TTL
  was permanently un-resumable.

### Changed

- Sandbox containers now start with `seccomp=unconfined` and
  `apparmor=unconfined` security options. Unblocks tools that create
  user namespaces inside the sandbox — notably `bwrap`, which bun's
  install-script sandbox shells out to on Linux. Consistent with the
  single-user local-dev threat model (see `docs/05-architecture.md`).
  Existing sandboxes must be recreated to pick up the change.

## v0.1.0 — 2026-04-15

First usable release. Phase 1 goal met: a user can run `edvabe serve`
on their laptop, point the unmodified Python or TypeScript E2B SDK at
it (see README for the env vars), and exercise the full hot path
against real Docker-backed sandboxes.

### Added

- **Control plane (T0):** `GET /health`, `POST /sandboxes` (201),
  `GET /sandboxes/{id}`, `GET /v2/sandboxes` (paginated list),
  `DELETE /sandboxes/{id}`, `POST /sandboxes/{id}/timeout`,
  `POST /sandboxes/{id}/connect`.
- **Runtime:** Docker backend (`internal/runtime/docker`) with socket
  auto-discovery (Docker Desktop / Colima / OrbStack / Podman), create,
  destroy, stats, image pull/build, and container labeling for later
  reconnect flows.
- **Agent provider:** upstream envd @ `0.5.7` baked into
  `edvabe/base:latest` via an embedded multi-stage Dockerfile. No
  separate envd binary download or cache.
- **Reverse proxy:** header-first dispatch (`E2b-Sandbox-Id` /
  `E2b-Sandbox-Port`) with a `parseHost` fallback for
  `<port>-<id>.localhost` URLs; streaming `httputil.ReverseProxy` with
  `FlushInterval: -1` so PTY and watcher events are not coalesced.
- **CLI subcommands:** `serve`, `doctor` (four preflight checks with
  aligned-dot output and non-zero exit on failure), `build-image`,
  `pull-base`, `version`.
- **E2E suites:** `make test-e2e-python` and `make test-e2e-ts` spin up
  a real `edvabe serve` and run six tests each (create/kill,
  `commands.run`, `files.write/read/list`, PTY, `watchDir`) against
  unmodified SDKs pinned to `e2b==2.20.0` / `e2b@2.19.0`.

### Known limitations

- **`E2B_SANDBOX_URL` is mandatory.** The SDK's default
  `https://49983-<id>.<domain>` data-plane URL is HTTPS and edvabe does
  not terminate TLS. Set
  `E2B_SANDBOX_URL=http://localhost:3000` in the client env. See README
  and `docs/03-api-surface.md`.
- **Pause / resume / snapshots** are stubs — returning Phase-4 errors
  rather than committing containers.
- **Code interpreter overlay** (`@e2b/code-interpreter`) is Phase 2.
- **Template builds** beyond the pinned `edvabe/base:latest` are
  Phase 3.
- **Auth** is shape-only — `X-API-Key` must exist but is not validated.
  Local dev threat model only.
- **Metrics, teams, volumes, admin** endpoints are unimplemented (T4 —
  Phase 5).

### E2E coverage

Six tests per SDK cover the Phase-1 hot path: create, commands,
filesystem read/write/list, PTY stdin + data callback, and directory
watch. Not yet covered (intentional, queued for Phase 2 polish):
background commands, bulk filesystem ops, recursive watch, PTY resize
/ reconnect, sandbox list / reconnect / timeout endpoints,
user-bound HTTP port forwarding, and error-path responses (404 / 410 /
401).
