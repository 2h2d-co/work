# work

`work` is a pure-Go (`CGO_ENABLED=0`), cross-platform CLI (macOS and Linux) for running coding agents and development workflows inside isolated containers backed by Docker or Apple `container`.

## Five Unbreakable Isolation Rules

1. **Zero host `$HOME` RW mounts:** Every writable container mount must reside strictly beneath `<state.root>` (enforced by `validateWritableMountRule` before invoking the runtime). Coding-agent configs (`pi`, `claude`, `codex`, `agy`) are seeded into `<session>/home` strictly via allowlisted file copies (refreshed on `work resume`). `~/.config/gh` is mounted read-only when enabled. Package caches live under container-owned `<state.root>/cache` (or `<state.root>/cache-isolated` in `restricted`).
2. **Host-only configuration:** All policy, profiles, remotes, and workspace settings live exclusively in the host's `~/.config/work/config.toml` (mode `0600`). Repository files never configure container mounts, images, shells, hooks, or environment passthrough. In-container Mise ignores workspace `mise.toml` by default (`MISE_IGNORED_CONFIG_PATHS=<container_project_path>`) unless opted in via host-owned `[workspaces.<alias>] trust_mise = true`.
3. **Objects-only private Git ingestion:** Host source repositories must have a real `.git` directory (rejecting `gitdir:` pointer files, symlinked `.git`, bare repos, and `.git` subdirectories). `work` initializes a fresh private `.git` inside `<state.root>`, CoW-copies only `objects/pack/*` and `objects/[0-9a-f][0-9a-f]/*` (falling back to `git fetch --no-tags --no-recurse-submodules` when alternates exist), transfers `refs/heads`, `refs/tags`, and `refs/remotes`, and synthesizes a clean allowlisted `.git/config`. Host Git commands always enforce `GIT_NO_LAZY_FETCH=1`, `GIT_PROTOCOL_FROM_USER=0`, `GIT_NO_REPLACE_OBJECTS=1`, `LC_ALL=C`, `-c core.hooksPath=/dev/null`, `-c diff.external=`, `-c protocol.allow=never`, and `GIT_CONFIG_COUNT` neutralization of `hook.*`, `filter.*`, `diff.*`, and `merge.*.driver` (including Git 2.56+ subsection names containing `=`).
4. **Airgapped bundle review & extraction:** Host Git never operates directly on container-writable session workspaces. `work status`, `work diff`, and `work fetch` stream a raw Git bundle out of an ephemeral `--network none --read-only --cap-drop=ALL` exporter container (aligned to the host UID:GID via `--user` on Linux Docker, with `USER 1000:1000` in the base image) with `/work` mounted `:ro`, verify objects on the host with `fetch.fsckObjects=true` into a host-private bare review repo under `<session>/review/`, and inspect or fetch via pure Git plumbing — defeating `assume-unchanged`, `filter.clean`, `refs/replace`, and `.git/info/exclude` spoofing.
5. **Filesystem-native state & atomic publication:** No SQLite or CGO. Each session is a self-contained directory under `<state.root>/sessions/<name>/` with a 128-bit `session_id`, `session.json`, `workspace/`, `home/`, and `review/`, staged privately and published via atomic rename under store-level per-session `flock` locks (`<state.root>/locks/<name>.lock`). Containers carry ownership labels (`work.session.id`, `work.session.name`, `work.state.root`) verified before reuse or removal.

## Requirements

- macOS (`arm64`) or Linux (`amd64` / `arm64`)
- `git` on `PATH`
- Docker (`docker`) or Apple `container` (macOS)
- `ssh` on `PATH` when using `--host`

## Quick Start

```sh
# 1. Initialize ~/.config/work/config.toml and ~/.local/state/work
work init

# 2. Check prerequisites and runtime availability
work doctor

# 3. Build the default Debian 13 + Mise image (or let `work on` build it lazily)
work image build

# 4. Start an isolated session from the current Git repo (or pass a path / workspace alias)
work on fix-auth
work on fix-auth ~/dev/my-repo --branch feat/auth -p web:3000 -d --json

# 5. Run commands, inspect verified status/diff, and fetch commits back to the host
work exec fix-auth -- go test ./...
work status fix-auth --json
work diff fix-auth --stat
work fetch fix-auth

# 6. Warm-session CoW fork workflow
work stop fix-auth
work fork fix-auth fix-auth-v2

# 7. Archive, restore, purge, or prune
work rm fix-auth
work list --archived
work restore fix-auth.20261217T120000.000000000Z --name fix-auth-back
work purge --all-archived
work prune --archived-older-than 14d
```

## Commands

### Session Lifecycle

| Command | Description |
| --- | --- |
| `work on NAME [PATH\|WORKSPACE] [-- COMMAND...]` | Create and start a session (`--repo`, `--branch`, `--base`, `--image`, `--profile`, `--offline`, `-p`/`--port`, `--mount-path`, `--runtime`, `--copy-env`, `--workspace-root`, `-d`/`--detach`, `--json`) |
| `work fork SOURCE NEW_NAME` | CoW-clone a stopped session's `workspace/`, `home/`, and `review/` into a new session (`--stop`, `-d`/`--detach`, `--json`) |
| `work resume SESSION [-- COMMAND...]` | Refresh allowlisted host agent auth files in `<session>/home` and start/enter the session (`-d`/`--detach`, `--json`) |
| `work exec SESSION [-e KEY[=VAL]] [-w DIR] -- COMMAND...` | Execute a command inside a session container (reserved work env keys are rejected; values are passed via child env, never CLI argv) |
| `work stop SESSION` (alias: `kill`) | Stop and remove the stateless session container while keeping `workspace/`, `home/`, and `review/` (`--json`) |
| `work list` (alias: `ls`) | List active sessions and live container state (`--archived`, `--json`) |
| `work status SESSION` | Inspect live container status, published loopback ports, and airgapped verified Git status (`--json`) |
| `work path SESSION` | Print the host `workspace/` path for a session |
| `work rm SESSION` (alias: `remove`) | Archive a session via atomic rename to `<state.root>/archive/` (releasing `SESSION` immediately), or delete permanently with `--purge` (`--json`) |
| `work restore ARCHIVED_ID` | Restore an archived session back to active sessions (`--name NEW_NAME`, `--json`) |
| `work purge [ARCHIVED_ID]` | Permanently delete one archived session or `--all-archived` (`--json`) |
| `work prune --archived-older-than DURATION` | Permanently delete expired archived sessions (e.g. `14d`, `72h`); never touches active sessions (`--json`) |

### Workspace & Git

| Command | Description |
| --- | --- |
| `work attach SESSION REPO...` | Quiesce a running multi-repo session container, ingest additional child repos via objects-only ingestion, publish atomically, and restart the container if it was running (`--branch`, `--base`, `--copy-env`, `--json`) |
| `work diff SESSION` | Show verified Git diff against `base_commit` via the airgapped exporter, clearly separating committed changes (`base..HEAD`, imported by `work fetch`) from uncommitted worktree changes (`HEAD..worktree`, not imported) (`--repo`, `--stat`, `--json`) |
| `work fetch SESSION` | Fetch verified commits from the session's active branch via pure-plumbing bundle transfer into the recorded pinned host branch (`work/<session>`) or `--branch NAME`, warning when uncommitted worktree changes exist and refusing checked-out host branches and detached HEAD unless `--branch` is given (`--repo`, `--branch`, `-f`/`--force`, `--json`) |

### Setup & Diagnostics

| Command | Description |
| --- | --- |
| `work init` | Initialize `~/.config/work/config.toml` and `<state.root>` (`--runtime`, `--base-image`, `--shell`, `--canonical-root`, `--home`, `--mise-config`, `--mise-exclude`, `--cache-root`, `--force`) |
| `work image build` | Build the embedded `debian13-mise.Containerfile` (or custom `-f Containerfile`) with optional sanitized Mise baking (`-t`/`--tag`, `-f`/`--file`, `--runtime`, `--mise-config`, `--mise-exclude`, `--no-mise-bake`) |
| `work doctor` | Validate host platform, config permissions, runtimes, state directories, leftover `.stage-*` directories, and CoW support (`--runtime`, `--strict`, `--json`) |
| `work completion [bash\|zsh\|fish\|powershell]` | Generate shell completions |
| `work man DIR` | Generate man pages |

## Configuration (`~/.config/work/config.toml`)

Global configuration defaults to `$XDG_CONFIG_HOME/work/config.toml` (falling back to `~/.config/work/config.toml`, overridable via `WORK_CONFIG` or `--config`). The file must be private (`0600`) inside a private (`0700`) directory.

```toml
[container]
runtime = "auto" # auto | docker | apple
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
canonical_root = "/dev"
home = "/home/work"
ssh = true
read_only_root = true
cpus = 4
memory = "8g"
pids_limit = 4096
mise_config = "~/.config/mise/config.toml"
mise_exclude = ["age-plugin-se"]
# Global host allowlist ceiling for env passthrough (never passed unless a workspace also requests the key):
env_passthrough = ["ANTHROPIC_API_KEY", "OPENAI_API_KEY"]

[state]
root = "~/.local/state/work"
# Optional dedicated cache root; must be a cache subdirectory inside state.root:
# cache_root = "~/.local/state/work/cache/shared"

[tools]
pi = true
claude = true
codex = true
agy = true
gh = true

[profiles.ci]
extends = "restricted"
network = "none"

[hosts.devbox]
target = "dev@remote-box"
forward_agent = true

[workspaces.platform]
path = "~/dev/platform"
image = "work-base:debian13-mise"
repos = ["api", "apps/web"]
ports = ["web:3000", 8080]
profile = "trusted"
# Effective passthrough = intersection of workspaces.<alias>.env_passthrough and container.env_passthrough (always empty in restricted/review):
env_passthrough = ["OPENAI_API_KEY"]
trust_mise = false
```

### Permission Profiles

| Profile | SSH | Network | Workspace | Cache | Tools | `env_passthrough` |
| --- | --- | --- | --- | --- | --- | --- |
| `trusted` (default) | config default | `default` | RW (`<session>/workspace`) | `<state.root>/cache` (RW) | all enabled `[tools]` | workspace ∩ global `[container]` |
| `restricted` | disabled | `default` | RW (`<session>/workspace`) | `<state.root>/cache-isolated` (RW) | coding agents only (no `gh`) | empty |
| `review` | disabled | `none` | RO (`<session>/workspace`) | `<state.root>/cache` (RO) | coding agents only (no `gh`) | empty |

## Remote SSH Forwarding (`--host`)

Prefix or pass `--host <ssh-host|alias>` to forward any `work` invocation verbatim over SSH:

```sh
work --host devbox list --json
work --host devbox exec fix-auth -- sh -c "echo 'quoted $VARS' !ok"
```

`work` encodes the forwarded argument slice as base64 JSON and runs `ssh [-t] [-A] -- <target> work --argv64 <b64>`. Because base64 uses only `[A-Za-z0-9+/=]`, arguments arrive byte-for-byte identically across `sh`, `bash`, `zsh`, `fish`, and `tcsh` with zero shell quoting issues.

## Warm-Session Fork Workflow

Instead of maintaining a separate dependency-hydration subsystem, prepare a warm base session once, install dependencies inside its container, stop it, and fork instantaneously via APFS `clonefile` (macOS) or `FICLONE` (Linux XFS/Btrfs):

```sh
work on warm-base ~/dev/my-repo -d
work exec warm-base -- pnpm install
work stop warm-base

# Instant CoW forks with warm node_modules / .venv / build caches:
work fork warm-base task-a
work fork warm-base task-b
```

## CLI Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Internal or unexpected failure |
| `2` | Usage, invalid argument, or configuration error |
| `3` | Session or repository not found |
| `4` | Conflict (duplicate session/config, non-fast-forward fetch, running source or active `.git/index.lock` on fork) |
| `5` | Container runtime or SSH transport unavailable |
| `6` | Session preparation or repository ingestion failed |
| `7` | Policy or security boundary refused (e.g. writable mount outside `state.root`) |

When `--json` is passed on a failing command, `work` writes a structured `{"error":{"code":...,"exit_code":...,"message":...}}` JSON envelope to stderr (except `work doctor --json`, which reports failures in its stdout JSON document without duplicating stderr output).

For `work exec` (and interactive shells opened by `work on` / `work resume` / `work fork`), errors raised by `work` itself use the `0–7` codes above, while the exit status of the command executed inside the container is passed through directly.

## Development

```sh
mise run check   # go mod verify, go test -race, CGO_ENABLED=0 go build, hk check, goreleaser check
mise run build   # CGO_ENABLED=0 go build -o ./dist/work .
```

## License

MIT — Copyright Two Humans and Two Dogs LLC (2h2d.co).
