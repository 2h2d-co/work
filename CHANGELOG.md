# Changelog

## Unreleased

### Added

- Add reversible session archiving: `work rm` now archives sessions by default (releasing the session name immediately), paired with `work list --archived`, `work restore <session> [--name NEW_NAME]`, `work purge [session] [--all-archived]`, `work rm --purge`, and `work prune --archived-older-than DURATION`.
- Add `--force` to `work fetch` for intentional non-fast-forward updates to the target host branch, and stream delta bundles (`^base_commit`) from the session's active checked-out branch into the recorded session branch by default.
- Add root-level `--host SSH_HOST|ALIAS` dispatch with `--client-protocol 2` handshake validation, multiplexed `ssh -O check` exit-255 disambiguation, and an out-of-band `--remote-status-file` channel for `--status-fd`.

### Changed

- **Breaking (`v0.5.x` → `v0.6.0` upgrade notes):**
  - SQLite schema v6 is a clean break with no automatic migration from pre-`v0.6.0` databases. Before upgrading, finish or remove existing `v0.5.x` sessions, remove `<state.root>/work.db` (and its `-wal`/`-shm` sidecars if present), and re-run `work trust` for trusted projects (trust records live in `work.db`).
  - Remove removed configuration keys (`container.isolation`, `[profiles.*] isolation`, `container.auto_seed`, `[ports]` Pitchfork settings, and custom `[deps]` command entries) from `config.toml` and `work.toml`.
  - `work rm` archives sessions instead of permanently deleting them; pass `work rm --purge` or run `work purge` to delete session directories permanently.
- Standardize every session on universal copy-on-write (CoW) private Git clones with zero host `.git` mounts, stateless 2-state containers (`running` / `stopped` — `work stop` and `work kill` remove the stateless container so the kernel tears down the entire PID namespace), whole-tree CoW `work snapshot` and `work fork` (including `.git/` state with container quiescing), and zero-restart `work attach` staged offline in host-private directories.
- Replace the custom whole-workspace control-file diff engine with a detached `.work/control.git` baseline inspected inside an airgapped read-only container, and build dependency cache misses exclusively in credential-free throwaway builder containers with container-absolute symlink support for `uv` `.venv`.
- Streamline `[tools]` agent mounts into a 2-tier model: isolate `pi`, `claude`, `codex`, and `agy` into the disposable session home with zero host RW mounts in `restricted` and `review`, while mounting static parent directories and pre-created `:ro` overlays in `trusted`.

### Fixed

- Harden lifecycle, concurrency, and remote reliability: trap signals and enforce bounded rollback timeouts across `work on`, `work fork`, `work attach`, and `work snapshot restore`, quarantine failed live attaches instead of deleting published repos, roll back `.workspace-old` cleanly when `work snapshot restore` fails mid-swap, handle `paused` containers and unclean `exec.active` teardown safely, and copy SQLite WAL/SHM sidecars when opening read-only `--plan` snapshots.
- Align `work on --plan` and `work on` with `--base` and existing `--branch` commits so dependency planning (`deps_plan`), `work.toml` parsing, ports, hooks, and trust checks inspect the exact target commit rather than the host working tree.
- Keep default `work fetch` targeting the recorded session branch when the session checks out a different branch inside the container (never creating or clobbering unrelated host branches), avoid repeating no-op updates after creating the target branch, and surface accurate container/transport diagnostics over `--host`.
- Harden removal and recovery paths by retrying permission errors (`chmod` writable on `0555` directories), enforcing strict `.session.lock` → `.sessions.lock` lock ordering, and preserving `work rm` / `work prune` recovery across interrupted operations.

### Removed

- Remove linked worktree isolation (`--isolation`, `container.isolation`, `[profiles.*] isolation`, `--delete-branch`, and host `.git` read-only overlays), legacy clone mode, and `container.auto_seed` / `--no-seed`.
- Remove in-container `control_spool` (`/run/work/work-attach`), `work attach --no-restart`, `work snapshot restore --preserve-attached`, `work fork --dirty` / `--branch` / `--no-deps`, built-in Pitchfork proxy registration (`--pitchfork`), custom `[deps]` shell commands, `work kill --exec-id` / `--signal`, and `--client-protocol 1`.

### Security

- Eliminate host-side `git` execution on untrusted session workspaces: `work status`, `work diff`, and `work fetch` inspect and bundle session repositories exclusively inside ephemeral `--network none --read-only --cap-drop=ALL` containers, importing bundles on the host with `fetch.fsckObjects=true` and hardened Git config overrides.
- Write a fresh allowlisted `.git/config` in private clones (filtering non-allowlisted keys, repacking shared-object repos before stripping alternates, and sanitizing initialized submodule configs/hooks/symlinks), reject symlink/escape entries in `copy_ignored` (including `.git`/`.work` and case-insensitive `.env*`), and require `work trust` for `copy_ignored`, `container.canonical_root`, `container.home`, and child-repo `work.toml` settings.
- Use FD-pinned `O_NOFOLLOW` directory descriptors (`openNoFollowDirFD` / `openRealSubpathDirFD` + `Renameat`) for offline staging publication, failed-attach quarantine, dependency cache capture/apply, and session-home/control-file operations so a running container cannot redirect host writes or renames through planted symlinks (such as `workspace/apps -> ../manifest`).
- Harden dependency builder containers and runtime boundaries by dropping all capabilities (`--cap-drop=ALL`, `--security-opt no-new-privileges`, `--pids-limit`), pinning `HOME`/`XDG_*`/`MISE_*` paths away from workspace dotfiles, rejecting reserved container paths and mount-option characters, validating `--status-fd` and non-blocking `O_NOFOLLOW` reads, and authenticating `--remote-json-errors` with per-invocation nonce framing.

## [0.5.2] - 2026-12-14

### Changed

- Default the built-in `restricted` profile to `isolation = "private"` (still overridable via `--isolation worktree`), isolate `~/.codex` and `~/.gemini/antigravity-cli` into the disposable session home with zero host bind mounts in `restricted` and `review` profiles, mount discovered host package caches read-only in `review` profiles (with writable per-session `XDG_CACHE_HOME` and `GOCACHE`), and skip host-home cache discovery in `restricted` profiles in favor of `<state.root>/cache` or `state.cache_root`.
- Default built-in `pnpm` auto-hydration to `--ignore-scripts --ignore-pnpmfile` and `uv` auto-hydration to `--no-install-project --no-install-workspace` (adding `--no-build` for untrusted repositories), and bump dependency cache keys to `deps-v2` hashing normalized target paths, `exclude_subdirs`, and a SHA-256 target path suffix.
- Bind-mount host `~/.pi/agent/npm` and `~/.pi/agent/git` read-only into session homes instead of bulk-copying them, and pre-mount discovered child-repo Pi and Claude transcript directories on Apple `container` as well as Docker.

### Fixed

- Harden `work rm`, `work snapshot restore`, `work fork`, and `work fetch` against data loss: stop running containers before re-checking non-force `work rm` safety, check unattached Git repositories, local branches, detached `HEAD`, `refs/stash`, missing `control-files.json`, and `copied-ignored.json` baselines, preserve pre-existing branches on non-force `work rm --delete-branch`, guard `work snapshot restore` against branches checked out in other worktrees, reject linked `work fork --branch` mismatches, pin default `work fetch` to the recorded session branch, and resolve sessions by exact UUID, exact name, or unique >=4-character UUID prefix.
- Harden remote SSH transport, concurrency, and Linux SSH relays: forward `--remote-json-errors` and `--watchdog-stdin` on remote `work exec` so `--status-fd` accurately distinguishes pre-exec CLI errors (`kind: "work_error"`) from command exits (`kind: "command"`) and SSH drops trigger lease and process-group cleanup, buffer remote stderr and map SSH exit `255` to exit `5` (`transport_error`) with a single JSON error envelope, keep Linux SSH relay socket paths under 100 bytes while dynamically toggling `commit.gpgsign`/`tag.gpgsign` per exec via `GIT_CONFIG_PARAMETERS`, and serialize `work prune` and `work rm` with non-blocking `.session.lock` and `removing` state markers.
- Refresh control watcher `.alive` markers periodically and ignore stale markers in `/run/work/work-attach`, validate mounts on stopped containers for `work attach --no-restart` while completing deferred `PendingPrep` hooks and dependency hydration on next start, run workspace and branch rollbacks under a bounded `context.WithoutCancel` timeout, make `--plan` CoW detection zero-write while inspecting `--base` config via `git show` and validating `--if-exists reuse` compatibility, forward explicit `--offline=false` to remote hosts, and restrict control-file diff path normalization to Git headers and `--stat` lines.

### Security

- Enforce symlink containment and FD-pinned `os.Root` isolation across container-writable host operations: validate canonical roots for `copy_ignored` (gating `.env` / `.env.*` behind `--copy-env`) and relative repo paths, reject symlink components across `copy_ignored` destinations, dependency cache capture/apply, 2-level workspace attach/remove, control-spool I/O, session-home repopulation, tree syncs, and Linux SSH relay sockets, and harden CoW and copy primitives with `CLONE_NOFOLLOW` / `O_NOFOLLOW`.
- Validate session `.git` and `.git/index` boundaries before host Git and index operations (requiring a real `.git` directory in `private` sessions, a `.git` file strictly under `<commonGitDir>/worktrees` in `worktree` sessions, and a non-symlink direct `.git/index` child), and apply read-only `.git` overlays (`hooks`, `config`, `config.worktree`, `worktrees/*/config.worktree`, and bounded `modules/**/{config,config.worktree,hooks}`) on both Docker and Apple `container` runtimes.
- Harden host-side Git config overrides via NUL-delimited `GIT_CONFIG_COUNT`/`KEY`/`VALUE` enumeration (including symlink-safe `<commonGitDir>/modules/**/config`, `core.askPass=false`, and `core.gitProxy=false`, failing closed on parse errors), restrict `~/.config/git` copies to the allowlist (`config`, `ignore`, `attributes`, `allowed_signers`), and require `work trust` (returning exit `7` / `untrusted_config`) when `work.toml` sets `container.image`, `container.shell`, `container.runtime`, or `container.ssh = true` (never allowing `work.toml` to enable SSH when global `container.ssh` is `false`).

## [0.5.1] - 2026-12-14

### Added

- Add `--preserve-attached` to `work snapshot restore` (forwarded over `--host`) to preserve repositories attached after a snapshot instead of refusing or overwriting them.
- Add `--status-fd N` to `work exec` to write a structured JSON exit-status object distinguishing container command exits (`kind: "command"`) from `work` CLI or transport failures (`kind: "work_error"`).

### Fixed

- Layer in-container Mise with `MISE_SYSTEM_DATA_DIR=/mise` and a per-session writable `MISE_DATA_DIR` (`$HOME/.local/share/mise`), always mount a writable host cache root directly at `/cache` (`XDG_CACHE_HOME`) under `--read-only`, and override `commit.gpgsign=false` / `tag.gpgsign=false` when SSH agent forwarding is disabled or `SSH_AUTH_SOCK` is empty while preserving user identity and active SSH-agent signing.
- Track non-repo whole-workspace control files against a baseline `control-files.json` SHA-256 manifest (preserved across `work fork`), surfacing `control_files_dirty` and `changed_control_files` in `work status` and `work diff` and blocking non-force `work rm` (exit `7`) when control files change.
- Refuse `work snapshot restore` (exit `7`) when repositories were attached after the snapshot unless `--preserve-attached` or `--force` is passed.
- Fail closed on Git inspection failures in `work status` (`status: "unknown"` with `inspection_error`) and `work rm` (exit `7` without `--force`), validate explicitly requested `--workspace`, `--profile`, `--isolation`, `--offline`, and `--runtime` flags on `work on --if-exists reuse` (exit `4` on mismatch), and make `work attach` and control-spool attach transactional by rolling back worktrees and session state on mount, dependency, or `on_attach` hook failure.
- Fix an infinite loop in Pitchfork daemon name deduplication for colliding >63-byte labels, implement `appleRuntime.ImageID`, and persist effective `offline: true` when a profile enforces `network = "none"` (such as `review`).
- Harden `work exec` leases and cancellation by trapping `SIGHUP`, rejecting `--lease` grants when tracked container PIDs remain alive, and attaching a stdin-EOF watchdog pipe for non-interactive `--kill-on-exit` commands.
- Allocate unique per-exec Unix socket paths (`/run/work-ssh/agent-<8hex>.sock`) for Linux Docker SSH agent relays so concurrent `work exec` calls never clobber each other, enable SQLite WAL mode on writable state store connections, narrow `.sessions.lock` to fast SQLite reservation and final row deletion, and write watcher `.alive` markers so `/run/work/work-attach` fails fast when no host watcher is active.
- Enable OpenSSH `ControlMaster=auto` / `ControlPersist=60s` multiplexing for `--host` dispatch under a private `0700` control directory, prevent duplicate JSON error envelopes on remote stderr failures, and run CI on both `macos-15` and `ubuntu-latest`.

### Security

- Harden host-side Git execution with `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ATTR_NOSYSTEM=1`, `GIT_TERMINAL_PROMPT=0`, static overrides disabling hooks, `fsmonitor`, `sshCommand`, `pager`, `editor`, `diff.external`, `attributesFile`, `alternateRefsCommand`, `credential.helper`, and `protocol.ext`, `--no-ext-diff --no-textconv` on diffs, and dynamic neutralization of repo-defined `filter.*`, `diff.*`, and `merge.*.driver` commands.
- Replace denylists with strict allowlists when populating `~/.pi/agent` (copying `auth.json` onto a fresh inode without `auth.json.lock`) and `~/.claude` in disposable session homes, and bind-mount scoped Pi and Claude transcript directories for both the workspace root and every attached or discovered child repository.

## [0.5.0] - 2026-12-13

### Added

- Add daemonless in-container repository attach for writable whole-workspace sessions via a POSIX `/run/work/work-attach` helper (advertised as `control_attach_helper` in `/run/work/session.json`) and a per-session `/run/work-control` request/response spool (`WORK_CONTROL_DIR`) polled while `work on`, `work resume`, `work exec`, or interactive `work fork` is active, enforcing strict `attach`-only validation, symlink/16 KiB size guards, pre-mounted `.git` verification without container restart, host-first CoW dependency hydration, `work trust`-gated `on_attach` hooks, SQLite persistence, atomic `session.json` refresh, and `repo.attached` lifecycle events (`via: "control_spool"`).
- Add `--all-hosts` parallel fan-out to `work list` and `work status` across local state and all configured `[hosts.<alias>]` targets with bounded concurrency (8), per-host timeouts (15s), deterministic host/session sorting, `HOST`-prefixed tables and `[<host>]` status headers, and partial-failure `host_errors` reporting in `--json` mode.
- Add side-effect-free `--plan [--json]` dry-run planning and `--progress=json` NDJSON stderr progress streaming on `work on` and `work attach`, strict transactional `--no-restart` on `work attach` (refusing before worktree or SQLite mutation when a running container requires restart), and typed CLI exit codes (`0` success, `1` internal, `2` usage/config, `3` not found, `4` conflict, `5` runtime/transport unavailable, `6` preparation failed, `7` policy/safety refused) with structured stderr JSON error envelopes when `--json` is requested.
- Add exclusive non-blocking `work exec --lease OWNER` advisory locking (`exec.lock` + `exec-lease.json`, returning exit code `4` on contention), `--kill-on-exit` process-group tracking via `/run/work-exec` with automatic host-cancellation cleanup (defaulting to `true` when `--lease` is set), `work kill SESSION [--signal TERM|KILL] [--exec-id ID] [--host] [--json]` (recording `session.killed` events), and remote `--client-protocol 1` version negotiation returning exit code `5` (`transport_error`) on mismatch.
- Add `work fork SRC NEW [--dirty] [--branch] [--owner] [--label] [--detach] [--no-deps] [--host] [--json]` to branch new isolated sessions from an existing session's exact Git `HEAD` or CoW-cloned uncommitted working tree, staged index, and cached dependencies across both `worktree` and `private` isolation modes.
- Add resumable SQLite lifecycle event logging (`work events [SESSION] [--after ID] [--limit N] [--follow] [--host] [--json]`) backed by SQLite schema v5 (`session_events` table with idempotent v4-to-v5 migration), recording `session.created`, `session.forked`, `repo.attached`, `session.stopped`, `session.resumed`, `session.killed`, `snapshot.saved`, `snapshot.restored`, and `session.removed` with one-shot JSON arrays and 200ms daemonless `--follow` NDJSON streaming.

## [0.4.0] - 2026-12-13

### Added

- Add copy-on-write session workspace snapshots (`work snapshot save|restore|list|rm` with `--host` and `--json`) capturing Git `HEAD`, index state, and CoW-cloned workspace trees and restoring them in-place without recreating running containers or changing the bind-mounted workspace root inode (across both `worktree` and `private` isolation modes).
- Add read-only in-container session manifest `/run/work/session.json` (schema v1 with `attached_repos`, `available_repos`, `isolation_mode`, `profile`, and `offline`, updated atomically on `work attach` and `work resume`) and per-repo `[hooks]` (`on_create`, `on_attach`, `on_start`) in `work.toml`.
- Add loopback-only container port publishing (`-p`/`--port [NAME:]PORT`, `work.toml` `ports`/`container.ports`, and `pitchfork.toml` `[daemons.<name>]` auto-discovery), surface live published host ports in `work on` and `work status --json`, and add optional Pitchfork `2.37+` reverse-proxy integration (`--pitchfork` / `[ports] pitchfork = true`).
- Add `isolation = "private"` mode (`--isolation private`, `container.isolation = "private"`, or `[profiles.<name>] isolation = "private"`) using CoW-cloned `.git` directories with zero host `.git` mounts and zero-restart `work attach`, plus `work fetch SESSION [--repo] [--branch] [--host] [--json]` with `fetch.fsckObjects=true` and host hooks disabled.
- Add repository configuration trust enforcement (`work trust [PATH]`, `work trust --list`, `work untrust [PATH]`, and global `[trust] paths`) backed by SQLite SHA-256 verification before running `work.toml` `[hooks]`, `init`, custom `[deps]` commands, or custom `container.containerfile` builds.
- Add built-in permission profiles (`trusted`, `restricted`, `review`), user-configurable `[profiles.<name>]` with `extends` inheritance and cycle detection, `work on --profile` and `--offline` (`--network none`), and idempotent SQLite schema v4 migration (`isolation_mode`, `profile`, `offline`, `trusted_configs`).
- Organize `work --help` into four discoverable command groups (`Session Lifecycle`, `Workspace & Git`, `Security & Trust`, `Setup & Diagnostics`) with usage examples across commands.

### Changed

- Parallelize Linux `FICLONE` copy-on-write tree walks across a bounded worker pool and split dependency hydration into host-first exact-hit cloning before container startup or mount refresh followed by post-start cold-miss/near-hit builds inside the container.

### Security

- Harden Docker containers with `--security-opt no-new-privileges`, `--cap-drop=ALL`, and configurable `--pids-limit` (default `4096`).
- Mount generated read-only `/etc/passwd` and `/etc/group` entries on Linux Docker when host UID or GID differs from `1000`, and forward SSH signing via a per-session Unix socket relay (`/run/work-ssh/agent.sock`) active only during container `exec` calls instead of bind-mounting the raw host `SSH_AUTH_SOCK`.

## [0.3.0] - 2026-12-12

### Added

- Replace single-target `[seed]` dependency seeding with multi-target copy-on-write dependency caching (`[deps]` in `config.toml` and `work.toml`, `--no-deps`, and host-level TTL pruning via `deps.prune_after` / `work prune --deps-older-than` / `--all-deps`), supporting polyglot root lockfiles (`pnpm-lock.yaml`, `package-lock.json`, `uv.lock`), subproject `[deps.targets.<name>]` auto-detection, scoped monorepo `node_modules` discovery, container-path/image/toolchain cache keying, `npm ci` near-hit skipping, and mtime touch on exact hits (while retaining `container.auto_seed` as a deprecated fallback).
- Add `work status [SESSION] [--host] [--json]` (reconciling live container state and per-repo Git status) and `work diff SESSION [--repo] [--stat] [--host] [--json]` (multi-repo Git diff/diffstat output).
- Add `work on` flags `--if-exists reuse`, `--base <ref>`, `--owner <string>`, and repeatable `--label k=v`, SQLite schema v3 migration (`base_commit`, `owner`, `labels_json`, and unique session names), and `flock`-based session creation and per-session mutation serialization.
- Add repeatable `--env KEY=VAL` and decoupled `-i`/`--stdin` flags to `work exec` (forwarded over `--host`) for headless stdio workflows without PTY allocation.

### Fixed

- Stamp the resolved remote host instead of `"local"` in `--json` output returned via `--host`.
- Execute trailing commands passed to `work on NAME --json -- COMMAND` (routing command output to stderr and failing cleanly on non-zero exit) before printing session JSON.
- Route lazy image build progress to stderr when `work on --json` triggers a build so stdout stays valid JSON.
- Reconcile live container state via `InspectState` in `work list` and `work list --json`.
- Prevent `work prune` from deleting sessions solely because their container is missing (`work resume` recreates containers safely), and refuse `work rm` on dirty or unpushed attached worktrees unless `--force` is passed.

### Security

- Disable host-side Git hooks (`-c core.hooksPath=/dev/null`), lock managed linked worktrees (`--lock`) so in-container `git worktree prune` cannot remove sibling sessions, overlay mounted `.git/hooks` and `.git/config` read-only on Docker, and narrow container `safe.directory` to explicit project and repository paths.
- Enforce `work.toml` trust boundaries: treat global `container.env_passthrough` as the host env allowlist, prevent `work.toml` from weakening global `read_only_root = true`, confine `container.containerfile` strictly inside the project root, never pass `GITHUB_TOKEN` BuildKit secrets to custom Containerfiles, and exclude `.env` / `.env.*` from workspace control-file copies unless explicitly requested.
- Eliminate the shared writable `/mise` Docker named volume and tighten `/mise` permissions to `a+rX` in `debian13-mise.Containerfile` so baked Mise shims stay read-only across sessions under `--read-only`.
- Scope host agent mounts while preserving SQLite WAL/SHM integrity: copy `~/.claude` (excluding ephemeral/session state) and `~/.claude.json` while bind-mounting only `~/.claude/projects/<encoded-cwd>` writable; overlay host-executed config/hooks/scripts read-only inside writable `~/.codex` and `~/.gemini/antigravity-cli`; and copy `~/.gemini/oauth_creds.json` into the disposable session home instead of single-file bind-mounting.

## [0.2.0] - 2026-12-12

### Added

- Add host-side copy-on-write (`clonefile` on macOS APFS, `FICLONE` on Linux XFS/Btrfs) file and tree cloning, and lockfile-hashed dependency auto-seeding on `work on` and `work attach` (auto-detecting `pnpm-lock.yaml` and `package-lock.json`, supporting monorepo nested `node_modules`, near-hit delta pre-cloning, `work.toml` `[seed]` overrides, `container.auto_seed`, `--no-seed`, and `work prune` seed retention cleanup).
- Mount a shared container-safe Go build cache (`GOCACHE=/cache/go/build`) and set `UV_LINK_MODE=copy` to avoid cross-mount hardlink `EXDEV` retries inside containers.

### Fixed

- Ensure baked `/mise/config.toml`, `/mise/mise.lock`, and `/mise/locks` in `debian13-mise.Containerfile` are world-readable (`0644` / `a+rX`) so non-root Linux Docker containers (`--user <uid>:<gid>`) can run baked Mise shims and `mise activate` without permission errors.
- Retry transient `EACCES`/`EBUSY` errors briefly when removing session directories after container removal so macOS Docker VirtioFS nested mount teardown does not fail `work rm`.

## [0.1.0] - 2026-12-12

### Added

- Support both Docker (`docker`) and Apple `container` (`apple`) runtimes with `auto` selection across macOS and Linux (`arm64` and `amd64`).
- Support lazy linked Git worktrees for both single-repository sessions and whole-workspace sessions at canonical container paths (default `/dev/<name>` and `/home/work`), with pre-mounted child `.git` directories on Docker for zero-restart `work attach`.
- Add `work attach`, `work exec`, `work stop`, `work prune`, `work image build`, `work rm --delete-branch`, duplicate session-name guards, and full container lifecycle implementations for `work on`, `work resume`, and `work rm` (including `--detach` and `--json` output).
- Add configured `[hosts.<alias>]` and `[workspaces.<alias>]` aliases (including `work on <workspace>/<name>` shorthand) and remote `--host <ssh-host|alias>` SSH dispatch across session, image, and diagnostic commands.
- Default `work init` to `work-base:debian13-mise` with SHA-256-verified pinned `mise` (`2026.12.1`) and optional host `mise.toml` + `mise.lock` toolchain baking (`--mise-config`, `--mise-exclude`, BuildKit `github_token` secret support, and image-ID-keyed Docker `/mise` named volumes).
- Add Linux `--user <uid>:<gid>` alignment, sanitized container Git config & SSH public-key/signing setup, guaranteed Pi project session persistence, configurable `[tools]` mounts (`pi`, `agy`, `codex`, `claude`, `gh`, `azure`, `cloudflare`), `env_passthrough`, configurable `state.cache_root` for OS-safe package caches (`mise`, `pnpm`, `uv`, `npm`, `go`), `.env` / `work.toml` project config support, multi-platform (`darwin_arm64`, `linux_amd64`, `linux_arm64`) release artifacts, and SQLite v1-to-v2 state schema migration.

## [0.0.3] - 2026-12-10

### Security

- Build release binaries with Go 1.27.5. Go 1.27.4 fixes CVE-2026-97033 to CVE-2026-97043 and
  CVE-2026-97054 in the Go toolchain and standard library, none of them reachable from `work`.
  Go 1.27.5 fixes CVE-2026-97044, CVE-2026-97047, CVE-2026-97048, CVE-2026-97049,
  CVE-2026-97050, and CVE-2026-97053 in `net/http`, `net/http/httputil`, `mime/multipart`, and
  `encoding/json`. govulncheck reports GO-2026-7038 (CVE-2026-97050) in `encoding/json` as
  reachable through the JSON output of `work doctor`.

## [0.0.2] - 2026-10-21

### Changed

- Built release binaries with Go 1.27.3, which requires macOS 13 Ventura or later.

## [0.0.1] - 2026-08-27

### Added

- Add the initial `work` CLI scaffold with configuration, diagnostics, isolated repository cloning, and persisted session state.
- Add a local signed release command that authorizes an exact GitHub-built Go release manifest.

### Security

- Update the Go toolchain to 1.26.7 to include standard-library security fixes.
- Split third-party validation, GitHub-owned CGO artifact construction, local authorization, and credentialed GitHub publication into separate trust domains.
- Bind each release to a signed source commit, immutable preparation run and artifact IDs, an exact file manifest, pinned tools, and checksums.
