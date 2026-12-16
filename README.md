# work

`work` runs coding-agent development sessions inside isolated containers on macOS and Linux using either **Docker** or **Apple `container`**.

Every session owns a copy-on-write (CoW) private Git clone with **zero host `.git` mounts**, mounts at canonical container paths (default `/dev/<name>`), uses stateless 2-state containers, inspects & fetches session Git state through airgapped read-only containers and verified Git bundles, supports reversible `work rm` archiving (`work restore` / `work purge`), instant whole-workspace CoW snapshots and forks, zero-restart `work attach`, PID-namespace `work kill`, baked Mise tooling, OS-safe host package caches, and unified root-level remote SSH dispatch (`--host`).

## Command surface

Commands are organized into four groups in `work --help` (pass `--host SSH_HOST|ALIAS` on any session, workspace, trust, image, or doctor command to forward over multiplexed SSH):

### Session Lifecycle
```sh
work on <name|workspace/name> [--workspace PATH|ALIAS] [--workspace-root] [--repos r1,r2] [--branch BRANCH] [--base REF] [--mount-path PATH] [--runtime auto|docker|apple] [--profile NAME] [--offline] [-p|--port [NAME:]PORT]... [--copy-env] [--no-deps] [--if-exists error|reuse] [--owner OWNER] [--label KEY=VAL] [--plan] [--progress=json] [--detach] [--json] [-- cmd...]
work fork <src> <new> [--owner OWNER] [--label KEY=VAL] [--detach] [--json]
work resume <session> [--runtime auto|docker|apple] [-- cmd...]
work exec <session> [--runtime auto|docker|apple] [--workdir DIR] [--env KEY=VAL] [--stdin] [--tty] [--lease OWNER] [--kill-on-exit] [--status-fd N] -- <cmd...>
work kill <session> [--runtime auto|docker|apple] [--json]
work stop <session> [--runtime auto|docker|apple]
work list [--archived] [--all-hosts] [--json]
work status [session] [--all-hosts] [--json]
work path <session>
work events [session] [--after ID] [--limit N] [--follow] [--json]
work rm <session> [--runtime auto|docker|apple] [--purge] [--json]
work restore <session> [--name NEW_NAME] [--json]
work purge [session] [--all-archived] [--json]
work prune [--dry-run] [--deps-older-than DURATION] [--archived-older-than DURATION] [--all-deps] [--json]
```

### Workspace & Git
```sh
work attach <session> <repo>... [--branch BRANCH] [--copy-env] [--no-deps] [--plan] [--progress=json] [--json]
work diff <session> [--repo NAME] [--stat] [--json]
work fetch <session> [--repo NAME] [--branch TARGET_BRANCH] [--force] [--json]
work snapshot save <session> [label] [--json]
work snapshot restore <session> <snapshot> [--force] [--json]
work snapshot list <session> [--json]
work snapshot rm <session> <snapshot> [--json]
```

### Security & Trust
```sh
work trust [path] [--list] [--json]
work untrust [path] [--json]
```

### Setup & Diagnostics
```sh
work init [--runtime auto|docker|apple] [--base-image IMAGE] [--shell SHELL] [--canonical-root PATH] [--home PATH] [--mise-config PATH] [--mise-exclude t1,t2] [--cache-root PATH] [--force]
work image build [--tag IMAGE] [--file PATH] [--mise-config PATH] [--mise-exclude t1,t2] [--no-mise-bake] [--runtime auto|docker|apple]
work doctor [--runtime auto|docker|apple] [--json] [--strict]
```

## Configuration

`work init` creates `~/.config/work/config.toml` with user-editable defaults:

```toml
[container]
runtime = "auto"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
canonical_root = "/dev"
home = "/home/work"
ssh = true
read_only_root = true
pids_limit = 4096
mise_config = "~/.config/mise/config.toml"
mise_exclude = []
env_passthrough = []

[deps]
auto = true
prune_after = "14d"

[trust]
# Directories whose repository work.toml files are automatically trusted:
paths = []

[state]
root = "~/.local/state/work"
# cache_root = "/srv/user/cache"

[tools]
pi = true
agy = true
codex = true
claude = true
gh = true
azure = false
cloudflare = false

# Optional custom permission profiles (built-ins: trusted, restricted, review):
# [profiles.offline-review]
# extends = "review"
#
# Optional host and workspace aliases:
# [hosts.devbox]
# ssh = "remote-box"
# forward_agent = false
# runtime = "docker"
#
# [workspaces.example-org]
# path = "/Users/dev/example-org"
# host = "devbox"
# repos = ["api"]
```

Runtime commands read defaults from config instead of inventing an implicit image. `work init` also initializes SQLite state (schema v6, WAL mode) at `~/.local/state/work/work.db`.

Projects or workspaces may also provide an optional `work.toml` (host-level `container.env_passthrough` acts as the allowlist for forwarded host variables, `work.toml` cannot weaken global `read_only_root = true`, cannot reference a `containerfile` outside the project root, and privileged or executable fields—`[hooks]`, `init`, `copy_ignored`, `container.containerfile`, `container.image`, `container.shell`, `container.runtime`, `container.home`, `container.canonical_root`, and `container.ssh = true`—require explicit approval via `work trust <dir>` or global `[trust] paths`):

```toml
[container]
image = "work-base:debian13-mise"
shell = "/bin/bash"
cpus = 4
memory = "8G"
ports = ["web:3000", 8080]
copy_ignored = [".env", ".env.local"]
env_passthrough = ["CLOUDFLARE_API_TOKEN"]

[hooks]
on_create = ["mise trust"]
on_attach = ["pnpm install --offline"]
on_start = ["echo container-ready"]

# Optional copy-on-write dependency caching overrides & subproject targets:
# [deps]
# enabled = true
#
# [deps.auto.npm]
# enabled = true
#
# [deps.targets.box]
# dir = "box"
```

## Copy-on-write (CoW) dependency caching & caches

When `state.root` lives on a copy-on-write filesystem (macOS APFS `clonefile` or Linux XFS/Btrfs `FICLONE`), `work on` and `work attach` automatically cache Linux-native dependencies across multiple targets for each newly attached repository (disable globally with `[deps] auto = false`, per project with `[deps] enabled = false` in `work.toml`, or per invocation with `--no-deps`):

- **Polyglot & subproject detection:** detects all matching root lockfiles (`pnpm-lock.yaml`, `package-lock.json`, and `uv.lock` -> `.venv`), honors `[deps.auto.<pnpm|npm|uv>]` overrides, and supports named subproject directories via `[deps.targets.<name>]` (`dir = "..."`, auto-detecting lockfiles inside `dir` and excluding subproject `node_modules`/`.venv` from root snapshots).
- **Exact hit (host-first & parallel CoW):** hashes lockfile contents, relative target `dir`, canonical container workdir, image ID, built-in install command, and sibling toolchain/manifest files (`mise.toml`, `mise.lock`, `.python-version`, `package.json`, `pyproject.toml`), parallelizes Linux `FICLONE` tree walks across a bounded worker pool, CoW-clones exact hits directly into the staged repository on the host **before** container startup, and touches entry mtime to track last use.
- **Cold miss & TTL pruning:** on a cache miss, runs the built-in installer (`pnpm`, `npm ci`, or `uv sync`) inside a credential-free builder container (verifying `.venv/bin/python` for `uv`), snapshots atomically under a per-target `.deps.lock`, and prunes expired entries in `work prune` using host-level `deps.prune_after` (default `14d`, overridable via `--deps-older-than` / `--all-deps`, keeping the newest entry per target unless `--all-deps` is passed).
- **Caches:** mounts a writable host directory directly at `/cache` (`XDG_CACHE_HOME`, from `state.cache_root` or `<state.root>/cache`) alongside `GOCACHE=/cache/go/build`, `MISE_CACHE_DIR`, `PNPM_STORE_DIR`, `UV_CACHE_DIR`, `NPM_CONFIG_CACHE`, and `GOMODCACHE`, and sets `UV_LINK_MODE=copy` to avoid cross-mount hardlink `EXDEV` retries. On non-CoW filesystems (e.g. ext4), auto-caching skips cleanly.

## Universal private CoW Git, workspaces, and zero-restart attach

`work on <name>` supports two modes automatically — both use **universal private CoW Git** with zero host `.git` bind mounts:

- **Single Git repository:** CoW-clones the repository and its standalone private `.git/` directory (excluding host `worktrees/`, `hooks/`, and transient state) into the session workspace on `work/<slug>-<shortid>` (or `--branch`) and mounts it at `/dev/<repo-name>`.
- **Whole workspace root:** copies non-repo root control files (`AGENTS.md`, `.pi/`, `mise.toml`, `knowledge-base/`, etc.) tracked in a detached `.work/control.git` baseline, mounts the workspace at `/dev/<workspace-name>`, and lazily attaches child repos via `--repos` (auto-attaching when a workspace has 4 or fewer child repos, or 0 up front for larger workspaces). Pass `--copy-env` (stateless) to copy `.env*` files from source repositories into the session workspace.

Because every attached repository is self-contained inside `<session>/workspace`, running `work attach <session> <repo>...` from the host materializes additional child repos offline and publishes them atomically inside `/dev/<workspace>` with **zero container restart** — running shells, agents, and dev servers stay alive.

### Airgapped Git inspection & bundle fetch, reversible archive, snapshots, forks, and loopback ports

- **Airgapped container Git inspector & `work fetch`:** host `work` never runs `git` directly against an untrusted session workspace. `work status` and `work diff` run read-only Git queries inside an airgapped (`--network none`, `--read-only`, `--cap-drop=ALL`) ephemeral container. `work fetch <session> [--repo NAME] [--branch TARGET] [--force]` streams a delta (or full fallback) `git bundle` out of an airgapped read-only container and imports it into the host repository with `git -c core.hooksPath=/dev/null -c fetch.fsckObjects=true fetch --no-tags` (rejecting non-fast-forward or ref conflicts with exit `4` unless `--force` is passed).
- **Stateless 2-state containers & reversible `work rm` archive:** containers are disposable (`running` or `stopped`/absent): `work stop` and `work kill` remove the stateless container cleanly, while `work resume` and `work exec` create a fresh container mounting the preserved workspace and home. `work rm <session>` removes any container and archives the session in SQLite—immediately freeing its name without losing commits or files (pass `--purge` to delete permanently). Inspect archived sessions with `work list --archived`, recover them with `work restore <id> [--name NEW_NAME]`, or permanently delete them with `work purge <id|--all-archived>` or `work prune --archived-older-than DURATION`.
- **Whole-tree CoW snapshots (`work snapshot`):** `work snapshot save <session> [label]` briefly quiesces any running container (`docker pause`/`unpause`, or stateless remove/restart when pause is unsupported such as Apple `container`) and CoW-clones the entire `<session>/workspace` (including `.git/`, split-index, stash, rebase state, working tree, untracked files, and cached dependencies). `work snapshot restore <session> <snapshot> [--force]` guards against silently removing later-attached repositories (requiring `--force` if attached repos differ), removes any stateless container, atomically swaps `<session>/workspace` with a fresh CoW clone while keeping a `.workspace-old` rollback backup until SQLite `AttachedRepos`, manifest, and container restart all succeed.
- **Whole-tree CoW forks (`work fork SRC NEW`):** briefly quiesces `SRC` if running, CoW-clones `SRC`'s entire workspace (including `.git/`, exact branches with zero host branch conflicts, uncommitted edits, staged index, and deps) into `NEW` with a fresh private session home, preserving profile, network settings, runtime, image, shell, container paths, and declared ports.
- **In-container session manifest & lifecycle hooks:** every container bind-mounts `/run/work/session.json` read-only (refreshed atomically on `work attach`, `work resume`, and `work snapshot restore`). Repositories can declare `[hooks]` (`on_create`, `on_attach`, `on_start`) in `work.toml` (gated by `work trust`).
- **Loopback port publishing:** declare ports via repeatable `--port`/`-p [NAME:]PORT` or `work.toml` `ports` / `container.ports`. Ports are published strictly on host `127.0.0.1` and surfaced in `work on` and `work status --json`.

## Automation contracts, leases, PID-namespace kill, and lifecycle events

- **Dry-run plans & JSON progress:** pass `--plan [--json]` on `work on` or `work attach` for side-effect-free static planning (including read-only dependency cache classification), and `--progress=json` to stream NDJSON phase updates to stderr while keeping stdout valid JSON.
- **Typed exit codes & JSON error envelopes:** commands exit with stable codes — `0` success, `1` internal error, `2` usage/config error, `3` not found, `4` conflict (duplicate session or exec lease contention), `5` runtime/transport unavailable (including remote protocol mismatch), `6` preparation failed, and `7` policy/safety refused (untrusted `work.toml` or archived-session guard). When `--json` is passed, errors emit a single structured `{"error":{"code":"...","exit_code":N,"message":"..."}}` JSON object on stderr.
- **Exclusive exec leases, PID-namespace `work kill`, and `--status-fd`:** pass `work exec SESSION --lease OWNER -- <cmd...>` or `--kill-on-exit` to acquire a host-only non-blocking advisory `flock` (`exec.lock` + `exec-lease.json`, exiting `4` with holder details on contention). A host-only `exec.active` marker tracks leased / `--kill-on-exit` runs: explicit `--kill-on-exit` tears down the stateless container on exit, `--lease` tears it down on cancellation (including remote non-interactive disconnect via stdin-EOF keepalive) or when a subsequent run detects a stale `exec.active` from a crashed run, so the kernel destroys the entire PID namespace (killing 100% of descendants, including `setsid()` daemons). `work kill SESSION [--json]` performs the same instant PID-namespace teardown on demand. Pass `--status-fd N` to write a structured JSON exit-status object distinguishing container command exits from `work` CLI/transport errors (including over `--host`, via an authoritative out-of-band private status file with zero stderr spoofing).
- **Resumable lifecycle events (`work events`):** SQLite schema v6 records `session.created`, `session.forked`, `repo.attached`, `session.stopped`, `session.resumed`, `session.killed`, `snapshot.saved`, `snapshot.restored`, `session.archived`, `session.restored`, and `session.purged`. Replay from any cursor with `work events [SESSION] [--after ID] [--limit N] [--json]` or stream live NDJSON events with `work events --follow --json`.

## Base image & baked Mise tooling

Build the bundled Debian 13 + pinned `mise` image (with optional baked host Mise tooling) using:

```sh
work image build --mise-config ~/.config/mise/config.toml
```

See [docs/images/debian13-mise.Containerfile](docs/images/debian13-mise.Containerfile). When `base_image` is `work-base:debian13-mise` (the default) or `work.toml` specifies `container.containerfile`, `work on` builds the image lazily if it is not present locally.

When baking from a host `mise.toml`, `work` automatically filters macOS-only tools, drops platform-incompatible `http:` tools for the container architecture, strips host-only `postinstall` hooks, stages any sibling `mise.lock`, and passes `GITHUB_TOKEN`/`GH_TOKEN` via BuildKit secrets for the bundled image only (never persisted in image layers and never passed to custom repo Containerfiles). At runtime, baked tools live read-only (`a+rX`) under `MISE_SYSTEM_DATA_DIR=/mise` in the image layer under `--read-only` (no shared writable `/mise` Docker volume), while per-session `MISE_DATA_DIR` (`$HOME/.local/share/mise`), `MISE_STATE_DIR`, and shared `MISE_CACHE_DIR` remain writable.

## Isolation, trust, permission profiles, and agent/CLI state

- **Repository trust (`work trust` / `work untrust`):** before applying repo-defined `work.toml` `[hooks]`, `init`, `copy_ignored`, `container.containerfile`, `container.image`, `container.shell`, `container.runtime`, `container.home`, `container.canonical_root`, or `container.ssh = true`, `work` verifies the file's SHA-256 hash against the SQLite `trusted_configs` table (or global `[trust] paths` prefixes). Any modification invalidates trust until re-approved.
- **Permission profiles & offline mode (`--profile`, `--offline`):** choose built-in profiles (`trusted`, `restricted`, `review`) or custom `[profiles.<name>]` definitions (supporting `extends`, `ssh`, `network`, `read_only_root`, `read_only_workspace`, `tools`, `env_passthrough`, and `pids_limit`). `restricted` disables SSH and cloud/GitHub CLIs, isolates all four coding agents (`pi`, `claude`, `codex`, `agy`) into the disposable session home with zero host RW mounts, and skips host-home cache discovery in favor of `<state.root>/cache-isolated`. `review` mounts the workspace and discovered host download caches read-only (with writable per-session `XDG_CACHE_HOME`/`GOCACHE` inside the session home), isolates all four coding agents with zero host RW mounts, sets `--network none`, and disables SSH; `--offline` forces `--network none` on any profile.
- **Docker security hardening & Linux UID/GID alignment:** Docker containers enforce `--security-opt no-new-privileges`, `--cap-drop=ALL`, and `--pids-limit` (default `4096`). On Linux Docker, containers run with `--user <uid>:<gid>`, mount generated read-only `/etc/passwd` and `/etc/group` entries when host UID/GID differs from `1000`, and forward SSH signing via unique per-exec Unix socket relays (`/run/work-ssh/agent-<id>.sock`) active only during container `exec` calls instead of exposing the raw host `SSH_AUTH_SOCK`.
- **Git & SSH commit signing:** host-side Git commands run in a sanitized environment (`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, disabling hooks, `fsmonitor`, `sshCommand`, `diff.external`, and repo-defined filter/diff/merge drivers), container `safe.directory` is scoped to explicit project/repo paths, and `work` copies only SSH public keys (`~/.ssh/*.pub`), `known_hosts` (never private keys), and allowlisted `~/.config/git/{config,ignore,attributes,allowed_signers}` files (never `credentials`) with a sanitized host Git config (`gpg.ssh.program=ssh-keygen`, disabling `commit.gpgsign`/`tag.gpgsign` when no SSH agent is active) and forwarded SSH agent socket.
- **Agent & CLI integration (`[tools]`, 2-tier table-driven model):**
  - **`trusted` profile:** `pi` copies allowlisted config into `<session>/home/.pi/agent` and mounts parent `~/.pi/agent/sessions` (and `notes-telemetry` when present) RW plus `~/.pi/agent/{npm,git}` RO; `claude` copies allowlisted config and `~/.claude.json` and mounts parent `~/.claude/projects` RW; `codex` (`~/.codex`) and `agy` (`~/.gemini/antigravity-cli` + copied `~/.gemini/oauth_creds.json`) mount their root directories RW for SQLite WAL/SHM with read-only overlays on host-executed config/scripts/hooks.
  - **`restricted` / `review` profiles:** isolate all four coding agents (`pi`, `claude`, `codex`, `agy`) by copying only allowlisted auth/config files into `<session>/home` with **zero host RW mounts**.
  - **Read-only / opt-in CLIs:** `gh` (`~/.config/gh` read-only, default `true`), `azure` (`~/.azure`, opt-in `false`), `cloudflare` (`~/.config/.wrangler`, `~/.wrangler`, opt-in `false`).

## Remote execution

Pass `--host <ssh-host|alias>` on any supported command (or configure `[workspaces.<alias>]` with a default `host`) to forward commands transparently at the root CLI layer over multiplexed OpenSSH (`-o LogLevel=ERROR -o ControlMaster=auto -o ControlPersist=60s`, negotiating `--client-protocol 2` automatically—rejecting incompatible v0.5.x protocol v1 clients with exit `5` / `protocol_mismatch`—and using `ssh -O check` on exit `255` to distinguish SSH transport drops from genuine remote exit `255`):

```sh
work on example-org/fix-auth --host remote-box --detach --json
work exec fix-auth --host remote-box --lease agent-1 -- git -C api status
work list --all-hosts --json
work status --all-hosts
work stop fix-auth --host remote-box
work rm fix-auth --host remote-box
```

Use `--all-hosts` on `work list` or `work status` to query local state and all configured `[hosts.<alias>]` targets concurrently (bounded concurrency 8, 15s per-host timeout), surfacing partial host failures in stderr warnings (text mode) or `host_errors` (`--json` mode).

## Development

```sh
mise install --locked
mise run check
```

`mise run check` runs `go mod verify`, `go test -race -mod=readonly ./...`, `go build ./...`, `hk check --all --check` (formatting, imports, module tidiness, `go vet`, `golangci-lint`, `govulncheck`, `betterleaks`, `jactionlint`, `zizmor`), and `goreleaser check`.

## Releases

Create a signed release commit and lightweight tag from clean, synchronized `main`:

```sh
scripts/release.sh 0.0.1-alpha.0
git push --atomic origin main v0.0.1-alpha.0
```

The release command dispatches read-only validation and GitHub-owned build jobs for the exact signed source commit. It downloads and validates that immutable preparation artifact locally, then signs its canonical manifest digest, source commit, workflow run, and artifact ID in a tree-identical release commit. The tag workflow transfers that exact artifact rather than rebuilding host-sensitive CGO output before credentialed publication.

Prereleases keep changelog entries under `Unreleased`; stable releases create and push a dated release-source commit before artifact preparation.

Do not create annotated or signed tag objects. Release tags must be lightweight tags pointing to the signed release commit.
