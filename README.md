# work

`work` runs coding-agent development sessions inside isolated containers on macOS and Linux using either **Docker** or **Apple `container`**.

It creates fast, lazy linked Git worktrees for both single repositories and multi-repository workspaces, mounts them at canonical container paths (default `/dev/<name>`), bakes your Mise tooling into ready-to-go base images, shares OS-safe host package caches, isolates Pi/Antigravity/`gh`/cloud-CLI state, sanitizes Git & SSH commit signing inside containers, and dispatches commands transparently to remote hosts over SSH (`--host`).

## Command surface

Commands are organized into four groups in `work --help`:

### Session Lifecycle
```sh
work on <name|workspace/name> [--workspace PATH|ALIAS] [--workspace-root] [--repos r1,r2] [--branch BRANCH] [--base REF] [--mount-path PATH] [--runtime auto|docker|apple] [--isolation worktree|private] [--profile NAME] [--offline] [-p|--port [NAME:]PORT]... [--pitchfork] [--host SSH_HOST|ALIAS] [--copy-env] [--no-deps] [--if-exists error|reuse] [--owner OWNER] [--label KEY=VAL] [--plan] [--progress=json] [--detach] [--json] [-- cmd...]
work fork <src> <new> [--dirty] [--branch BRANCH] [--owner OWNER] [--label KEY=VAL] [--detach] [--no-deps] [--host SSH_HOST|ALIAS] [--json]
work resume <session> [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [-- cmd...]
work exec <session> [--runtime auto|docker|apple] [--workdir DIR] [--env KEY=VAL] [--stdin] [--tty] [--lease OWNER] [--kill-on-exit] [--status-fd N] [--host SSH_HOST|ALIAS] -- <cmd...>
work kill <session> [--signal TERM|KILL] [--exec-id ID] [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [--json]
work stop <session> [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS]
work list [--host SSH_HOST|ALIAS] [--all-hosts] [--json]
work status [session] [--host SSH_HOST|ALIAS] [--all-hosts] [--json]
work path <session> [--host SSH_HOST|ALIAS]
work events [session] [--after ID] [--limit N] [--follow] [--host SSH_HOST|ALIAS] [--json]
work rm <session> [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [--delete-branch] [--force]
work prune [--dry-run] [--deps-older-than DURATION] [--all-deps] [--host SSH_HOST|ALIAS] [--json]
```

### Workspace & Git
```sh
work attach <session> <repo>... [--branch BRANCH] [--copy-env] [--no-deps] [--no-restart] [--plan] [--progress=json] [--host SSH_HOST|ALIAS] [--json]
work diff <session> [--repo NAME] [--stat] [--host SSH_HOST|ALIAS] [--json]
work fetch <session> [--repo NAME] [--branch TARGET_BRANCH] [--host SSH_HOST|ALIAS] [--json]
work snapshot save <session> [label] [--host SSH_HOST|ALIAS] [--json]
work snapshot restore <session> <snapshot> [--preserve-attached] [--force] [--host SSH_HOST|ALIAS] [--json]
work snapshot list <session> [--host SSH_HOST|ALIAS] [--json]
work snapshot rm <session> <snapshot> [--host SSH_HOST|ALIAS] [--json]
```

### Security & Trust
```sh
work trust [path] [--list] [--host SSH_HOST|ALIAS] [--json]
work untrust [path] [--host SSH_HOST|ALIAS] [--json]
```

### Setup & Diagnostics
```sh
work init [--runtime auto|docker|apple] [--base-image IMAGE] [--shell SHELL] [--canonical-root PATH] [--home PATH] [--mise-config PATH] [--mise-exclude t1,t2] [--cache-root PATH] [--force]
work image build [--tag IMAGE] [--file PATH] [--mise-config PATH] [--mise-exclude t1,t2] [--no-mise-bake] [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS]
work doctor [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [--json] [--strict]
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
isolation = "worktree" # or "private" for CoW-cloned .git with zero host .git mounts
ssh = true
read_only_root = true
pids_limit = 4096
mise_config = "~/.config/mise/config.toml"
mise_exclude = []
env_passthrough = []

[deps]
auto = true
prune_after = "14d"

[ports]
pitchfork_proxy = false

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
# [profiles.private-review]
# extends = "review"
# isolation = "private"
#
# Optional host and workspace aliases:
# [hosts.devbox]
# ssh = "devbox"
# forward_agent = false
# runtime = "docker"
#
# [workspaces.myorg]
# path = "~/dev/myorg"
# host = "devbox"
# repos = ["api"]
```

Runtime commands read defaults from config instead of inventing an implicit image. `work init` also initializes SQLite state (schema v5, WAL mode) at `~/.local/state/work/work.db`.

Projects or workspaces may also provide an optional `work.toml` (host-level `container.env_passthrough` acts as the allowlist for forwarded host variables, `work.toml` cannot weaken global `read_only_root = true` or `container.isolation = "private"`, cannot reference a `containerfile` outside the project root, and executable fields—`[hooks]`, `init`, custom `[deps]` commands, or custom `container.containerfile`—require explicit approval via `work trust <dir>` or global `[trust] paths`):

```toml
[container]
image = "work-base:debian13-mise"
shell = "/bin/bash"
cpus = 4
memory = "8G"
isolation = "private"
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

- **Polyglot & subproject detection:** detects all matching root lockfiles (`pnpm-lock.yaml`, `package-lock.json`, and `uv.lock` -> `.venv`), honors `[deps.auto.<pnpm|npm|uv>]` overrides, and supports named subproject/custom targets via `[deps.targets.<name>]` (auto-detecting lockfiles inside `dir` when `lockfile`/`command` are omitted and excluding subproject `node_modules` from root snapshots).
- **Exact hit (host-first & parallel CoW):** hashes lockfile contents, relative target `dir`, canonical container workdir, image ID, install command, and sibling toolchain/manifest files (`mise.toml`, `mise.lock`, `.python-version`, `package.json`, `pyproject.toml`), parallelizes Linux `FICLONE` tree walks across a bounded worker pool, CoW-clones exact hits directly into the worktree on the host **before** container startup or mount refresh, and touches entry mtime to track last use.
- **Near-hit, cold miss & TTL pruning:** on a lockfile bump, CoW-clones the newest prior cache before running the container install for incremental installers (`pnpm`, `uv`; skipped for `npm ci`), snapshots atomically under a per-target `.deps.lock`, and prunes expired entries in `work prune` using host-level `deps.prune_after` (default `14d`, overridable via `--deps-older-than` / `--all-deps`, keeping the newest entry per target unless `--all-deps` is passed).
- **Caches:** mounts a writable host directory directly at `/cache` (`XDG_CACHE_HOME`, from `state.cache_root` or `<state.root>/cache`) alongside `GOCACHE=/cache/go/build`, `MISE_CACHE_DIR`, `PNPM_STORE_DIR`, `UV_CACHE_DIR`, `NPM_CONFIG_CACHE`, and `GOMODCACHE`, and sets `UV_LINK_MODE=copy` to avoid cross-mount hardlink `EXDEV` retries. On non-CoW filesystems (e.g. ext4), auto-caching skips cleanly.

## Workspaces, lazy worktrees, and zero-restart attach

`work on <name>` supports two modes automatically:

- **Single Git repository:** creates a linked worktree on `work/<slug>-<shortid>` (or `--branch`) and mounts it at `/dev/<repo-name>`.
- **Whole workspace root:** copies non-repo root control files (`AGENTS.md`, `.pi/`, `mise.toml`, `knowledge-base/`, etc.) while skipping child Git repos and heavy directories, mounts the workspace at `/dev/<workspace-name>`, and lazily attaches child repos via `--repos` (auto-attaching when a workspace has 4 or fewer child repos, or 0 up front for larger workspaces).

On Docker, `work` pre-mounts each discovered child repository's `.git` common directory (never its working tree) at its host path, so running `work attach <session> <repo>...` materializes additional child repos inside `/dev/<workspace>` with **zero container restart** — running shells, agents, and dev servers stay alive. Pass `--no-restart` to guarantee transactional refusal (exit `7` / `restart_required`) before mutating worktrees or SQLite if a running container lacks a required `.git` mount.

Inside writable whole-workspace sessions (`read_only_workspace = false`), agents can also attach additional child repos directly from inside the container without a background host daemon by invoking `/run/work/work-attach <repo>...` (advertised as `control_attach_helper` in `/run/work/session.json`). Requests flow over a per-session `/run/work-control` spool polled only while `work on`, `work resume`, `work exec`, or interactive `work fork` is active, enforcing strict `attach`-only validation, symlink/size guards, pre-mounted `.git` checks, host-first CoW deps, and `work trust`-gated `on_attach` hooks.

### Private Git isolation, snapshots, forks, manifest & hooks, and loopback ports

- **Private Git isolation (`--isolation private` / `container.isolation = "private"`):** `isolation = "worktree"` shares the host `.git` object store (for trusted repositories where immediate host branch visibility is desired), whereas `isolation = "private"` (the default for `--profile restricted`) provides the hard Git isolation boundary: it CoW-clones each repository's `.git` directory into the session workspace (excluding host `worktrees/`, `hooks/`, and transient index/merge state) so the container mounts **zero host `.git` directories** and still supports zero-restart `work attach`. Bring verified commits back to host branches with `work fetch <session> [--repo NAME] [--branch TARGET]` (runs `git -c core.hooksPath=/dev/null -c fetch.fsckObjects=true fetch --no-tags`).
- **CoW workspace snapshots (`work snapshot`):** `work snapshot save <session> [label]` captures an instant CoW checkpoint of the workspace tree plus every attached repo's Git `HEAD` and index (in both `worktree` and `private` modes). `work snapshot restore <session> <snapshot>` reverts `HEAD`, index, and files in-place without recreating the container or changing the bind-mounted workspace root inode, refusing to clobber repositories attached after the snapshot unless `--preserve-attached` or `--force` is passed.
- **Session forks (`work fork SRC NEW [--dirty]`):** branches a new isolated session from `SRC`'s current Git `HEAD` (or CoW-clones uncommitted tracked/untracked files, staged Git index, and local dependencies with `--dirty`) across both `worktree` and `private` isolation modes while preserving workspace mode, profile, network settings, runtime, image, shell, container paths, and declared ports without affecting `SRC`.
- **In-container session manifest & lifecycle hooks:** every container bind-mounts `/run/work/session.json` read-only (schema v1 with `session_id`, `name`, `workspace_mode`, `isolation_mode`, `profile`, `offline`, `attached_repos`, `available_repos`, and `control_attach_helper`, refreshed atomically on `work attach`, `work resume`, and control-spool attaches). Repositories can declare `[hooks]` (`on_create`, `on_attach`, `on_start`) in `work.toml` (gated by `work trust`).
- **Loopback port publishing & Pitchfork proxy:** declare ports via repeatable `--port`/`-p [NAME:]PORT`, `work.toml` `ports` / `container.ports`, or `pitchfork.toml` `[daemons.<name>]` auto-discovery. Ports are published strictly on host `127.0.0.1`, surfaced in `work on` and `work status --json`, and optionally registered with local Pitchfork `2.37+` (`--pitchfork` or `[ports] pitchfork_proxy = true`).

## Automation contracts, leases, process-group kill, and lifecycle events

- **Dry-run plans & JSON progress:** pass `--plan [--json]` on `work on` or `work attach` for side-effect-free planning (including read-only dependency cache classification), and `--progress=json` to stream NDJSON phase updates to stderr while keeping stdout valid JSON.
- **Typed exit codes & JSON error envelopes:** commands exit with stable codes — `0` success, `1` internal error, `2` usage/config error, `3` not found, `4` conflict (duplicate session or exec lease contention), `5` runtime/transport unavailable (including remote protocol mismatch), `6` preparation failed, and `7` policy/safety refused (untrusted `work.toml`, dirty worktree on `work rm`, or `restart_required` under `--no-restart`). When `--json` is passed, errors emit a single structured `{"error":{"code":"...","exit_code":N,"message":"..."}}` JSON object on stderr.
- **Exclusive exec leases, process-group kill, and `--status-fd`:** pass `work exec SESSION --lease OWNER -- <cmd...>` to acquire a non-blocking advisory lock (`exec.lock` + `exec-lease.json`, exiting `4` with holder details on contention or when tracked container PIDs remain alive). Tracked execs (`--kill-on-exit`, defaulting to `true` when `--lease` is set) record their in-container process group ID under `/run/work-exec`, automatically terminate that process group on host cancellation or stdin-EOF watchdog disconnect, and can be signaled on demand via `work kill SESSION [--signal TERM|KILL] [--exec-id ID] [--json]`. Pass `--status-fd N` to write a structured JSON exit-status object distinguishing container command exits from `work` CLI/transport errors.
- **Resumable lifecycle events (`work events`):** SQLite schema v5 records `session.created`, `session.forked`, `repo.attached`, `session.stopped`, `session.resumed`, `session.killed`, `snapshot.saved`, `snapshot.restored`, and `session.removed`. Replay from any cursor with `work events [SESSION] [--after ID] [--limit N] [--json]` or stream live NDJSON events with `work events --follow --json`.

## Base image & baked Mise tooling

Build the bundled Debian 13 + pinned `mise` image (with optional baked host Mise tooling) using:

```sh
work image build --mise-config ~/.config/mise/config.toml
```

See [docs/images/debian13-mise.Containerfile](docs/images/debian13-mise.Containerfile). When `base_image` is `work-base:debian13-mise` (the default) or `work.toml` specifies `container.containerfile`, `work on` builds the image lazily if it is not present locally.

When baking from a host `mise.toml`, `work` automatically filters macOS-only tools, drops platform-incompatible `http:` tools for the container architecture, strips host-only `postinstall` hooks, stages any sibling `mise.lock`, and passes `GITHUB_TOKEN`/`GH_TOKEN` via BuildKit secrets for the bundled image only (never persisted in image layers and never passed to custom repo Containerfiles). At runtime, baked tools live read-only (`a+rX`) under `MISE_SYSTEM_DATA_DIR=/mise` in the image layer under `--read-only` (no shared writable `/mise` Docker volume), while per-session `MISE_DATA_DIR` (`$HOME/.local/share/mise`), `MISE_STATE_DIR`, and shared `MISE_CACHE_DIR` remain writable.

## Isolation, trust, permission profiles, and agent/CLI state

- **Repository trust (`work trust` / `work untrust`):** before executing repo-defined `work.toml` `[hooks]`, `init` commands, custom `[deps]` commands, or custom `container.containerfile` builds, `work` verifies the file's SHA-256 hash against the SQLite `trusted_configs` table (or global `[trust] paths` prefixes). Any modification invalidates trust until re-approved.
- **Permission profiles & offline mode (`--profile`, `--offline`):** choose built-in profiles (`trusted`, `restricted`, `review`) or custom `[profiles.<name>]` definitions (supporting `extends`, `ssh`, `network`, `isolation`, `read_only_root`, `read_only_workspace`, `tools`, `env_passthrough`, and `pids_limit`). `restricted` defaults to `isolation = "private"`, disables SSH and cloud/GitHub CLIs, isolates Codex/Agy state into the disposable session home, and skips host-home cache discovery in favor of `<state.root>/cache`. `review` mounts the workspace and discovered host download caches read-only (with writable per-session `XDG_CACHE_HOME`/`GOCACHE` inside the session home), isolates Codex/Agy state, sets `--network none`, and disables SSH; `--offline` forces `--network none` on any profile.
- **Docker security hardening & Linux UID/GID alignment:** Docker containers enforce `--security-opt no-new-privileges`, `--cap-drop=ALL`, and `--pids-limit` (default `4096`). On Linux Docker, containers run with `--user <uid>:<gid>`, mount generated read-only `/etc/passwd` and `/etc/group` entries when host UID/GID differs from `1000`, and forward SSH signing via unique per-exec Unix socket relays (`/run/work-ssh/agent-<id>.sock`) active only during container `exec` calls instead of exposing the raw host `SSH_AUTH_SOCK`.
- **Git & SSH commit signing:** host-side Git commands run in a sanitized environment (`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, disabling hooks, `fsmonitor`, `sshCommand`, `diff.external`, and repo-defined filter/diff/merge drivers), managed worktrees are created with `--lock`, both Docker and Apple `container` overlay mounted `.git` `hooks`, `config`, `config.worktree`, `worktrees/*/config.worktree`, and `modules/**/{config,hooks}` read-only in `worktree` mode, container `safe.directory` is scoped to explicit project/repo paths, and `work` copies only SSH public keys (`~/.ssh/*.pub`), `known_hosts` (never private keys), and allowlisted `~/.config/git/{config,ignore,attributes,allowed_signers}` files (never `credentials`) with a sanitized host Git config (`gpg.ssh.program=ssh-keygen`, disabling `commit.gpgsign`/`tag.gpgsign` when no SSH agent is active) and forwarded SSH agent socket.
- **Agent & CLI integration (`[tools]`):**
  - `pi` (default `true`): populates `~/.pi/agent` using a strict allowlist (copying `auth.json` onto a fresh inode without `auth.json.lock`), and creates & bind-mounts scoped `sessions/<key>` (and `notes-telemetry/<key>` when present) directories writable for both the workspace root and every attached or discovered child repository so transcripts persist across `work rm`.
  - `agy` (default `true`): in `trusted` mode, bind-mounts host `~/.gemini/antigravity-cli` writable for SQLite WAL/SHM consistency, overlays host-executed config/scripts (`settings.json`, `statusline.sh`, `bin`, `builtin`, `updater`) read-only, copies `~/.gemini/oauth_creds.json` into the session home, and mounts `~/.gemini/{google_accounts.json,settings.json,skills}` read-only when present. In `restricted` and `review` profiles, copies only safe auth/config files (`~/.gemini/{oauth_creds.json,google_accounts.json,settings.json}` and `~/.gemini/antigravity-cli/settings.json`) into the disposable session home with zero host mounts.
  - `codex` (default `true`): in `trusted` mode, bind-mounts host `~/.codex` writable for SQLite WAL/SHM consistency while overlaying host-executed entries (`config.toml`, `hooks.json`, `AGENTS.md`, `skills`, `plugins`, `rules`, `automations`) read-only. In `restricted` and `review` profiles, copies only safe auth/config files (`auth.json`, `config.toml`, `AGENTS.md`, `models_cache.json`) into the disposable session home with zero host mounts.
  - `claude` (default `true`): populates `~/.claude` using a strict allowlist alongside `~/.claude.json` in the disposable session home, and bind-mounts only `~/.claude/projects/<encoded-cwd>` writable for the workspace root and every attached or discovered child repository.
  - `gh` (default `true`): bind-mounts host `~/.config/gh` read-only when present.
  - `azure` / `cloudflare` (opt-in `false`): bind-mounts `~/.azure` and `~/.config/.wrangler` / `~/.wrangler` when enabled and present.

## Remote execution

Pass `--host <ssh-host|alias>` (or configure `[workspaces.<alias>]` with a default `host`) to forward commands transparently over multiplexed OpenSSH (`ControlMaster=auto`, `ControlPersist=60s`, negotiating `--client-protocol 1` automatically and failing with exit code `5` on version mismatch):

```sh
work on 2h2d-co/fix-auth --host remote-box --detach --json
work exec fix-auth --host remote-box --lease agent-1 -- git -C work status
work list --all-hosts --json
work status --all-hosts
work stop fix-auth --host remote-box
work rm fix-auth --host remote-box --delete-branch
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
