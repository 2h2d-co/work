# work

`work` runs coding-agent development sessions inside isolated containers on macOS and Linux using either **Docker** or **Apple `container`**.

It creates fast, lazy linked Git worktrees for both single repositories and multi-repository workspaces, mounts them at canonical container paths (default `/dev/<name>`), bakes your Mise tooling into ready-to-go base images, shares OS-safe host package caches, isolates Pi/Antigravity/`gh`/cloud-CLI state, sanitizes Git & SSH commit signing inside containers, and dispatches commands transparently to remote hosts over SSH (`--host`).

## Command surface

```sh
work init [--runtime auto|docker|apple] [--base-image IMAGE] [--shell SHELL] [--canonical-root PATH] [--home PATH] [--mise-config PATH] [--mise-exclude t1,t2] [--cache-root PATH] [--force]
work on <name|workspace/name> [--workspace PATH|ALIAS] [--workspace-root] [--repos r1,r2] [--branch BRANCH] [--mount-path PATH] [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [--copy-env] [--no-seed] [--detach] [--json] [-- cmd...]
work attach <session> <repo>... [--branch BRANCH] [--copy-env] [--no-seed] [--no-restart] [--host SSH_HOST|ALIAS] [--json]
work resume <session> [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [-- cmd...]
work stop <session> [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS]
work exec <session> [--runtime auto|docker|apple] [--workdir DIR] [--host SSH_HOST|ALIAS] [--tty] -- <cmd...>
work list [--host SSH_HOST|ALIAS] [--json]
work path <session> [--host SSH_HOST|ALIAS]
work rm <session> [--runtime auto|docker|apple] [--host SSH_HOST|ALIAS] [--delete-branch] [--force]
work prune [--dry-run] [--host SSH_HOST|ALIAS] [--json]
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
ssh = true
read_only_root = true
mise_config = "~/.config/mise/config.toml"
mise_exclude = []
env_passthrough = []
auto_seed = true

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

Runtime commands read defaults from config instead of inventing an implicit image. `work init` also initializes SQLite state (schema v2) at `~/.local/state/work/work.db`.

Projects or workspaces may also provide an optional `work.toml`:

```toml
[container]
image = "work-base:debian13-mise"
shell = "/bin/bash"
cpus = 4
memory = "8G"
copy_ignored = [".env", ".env.local"]
env_passthrough = ["CLOUDFLARE_API_TOKEN"]
init = ["mise trust"]

# Optional copy-on-write dependency seeding overrides:
# [seed]
# enabled = true
# lockfile = "pnpm-lock.yaml"
# command = "pnpm install --frozen-lockfile"
# paths = ["node_modules"]
# keep = 2
```

## Copy-on-write (CoW) dependency seeding & caches

When `state.root` lives on a copy-on-write filesystem (macOS APFS `clonefile` or Linux XFS/Btrfs `FICLONE`), `work on` and `work attach` automatically seed Linux-native dependencies for each newly attached repository (disable globally with `container.auto_seed = false`, per project with `[seed] enabled = false` in `work.toml`, or per invocation with `--no-seed`):

- **Auto-detection:** detects `pnpm-lock.yaml` (`pnpm install --frozen-lockfile`) or `package-lock.json` (`npm ci --ignore-scripts`), or uses explicit `[seed]` overrides in `work.toml`.
- **Exact hit:** hashes the lockfile and CoW-clones `<state.root>/seeds/<linux-platform>/<repo-key>/<hash>/tree/*` directly into the new worktree on the host filesystem (sub-100ms, zero extra disk blocks, works for monorepo nested `node_modules`).
- **Near-hit & cold miss:** on a lockfile bump, CoW-clones the newest prior seed before running the container install so only the delta is applied, then snapshots the result atomically and retains the newest `keep` (default `2`) seeds per repository. Stale seeds are also cleaned up by `work prune`.
- **Caches:** mounts `GOCACHE=/cache/go/build` alongside `MISE_CACHE_DIR`, `PNPM_STORE_DIR`, `UV_CACHE_DIR`, `NPM_CONFIG_CACHE`, and `GOMODCACHE`, and sets `UV_LINK_MODE=copy` to avoid cross-mount hardlink `EXDEV` retries. On non-CoW filesystems (e.g. ext4), auto-seeding skips cleanly.

## Workspaces, lazy worktrees, and zero-restart attach

`work on <name>` supports two modes automatically:

- **Single Git repository:** creates a linked worktree on `work/<slug>-<shortid>` (or `--branch`) and mounts it at `/dev/<repo-name>`.
- **Whole workspace root:** copies non-repo root control files (`AGENTS.md`, `.pi/`, `mise.toml`, `knowledge-base/`, etc.) while skipping child Git repos and heavy directories, mounts the workspace at `/dev/<workspace-name>`, and lazily attaches child repos via `--repos` (auto-attaching when a workspace has 4 or fewer child repos, or 0 up front for larger workspaces).

On Docker, `work` pre-mounts each discovered child repository's `.git` common directory (never its working tree) at its host path, so running `work attach <session> <repo>...` materializes additional child repos inside `/dev/<workspace>` with **zero container restart** — running shells, agents, and dev servers stay alive.

## Base image & baked Mise tooling

Build the bundled Debian 13 + pinned `mise` image (with optional baked host Mise tooling) using:

```sh
work image build --mise-config ~/.config/mise/config.toml
```

See [docs/images/debian13-mise.Containerfile](docs/images/debian13-mise.Containerfile). When `base_image` is `work-base:debian13-mise` (the default) or `work.toml` specifies `container.containerfile`, `work on` builds the image lazily if it is not present locally.

When baking from a host `mise.toml`, `work` automatically filters macOS-only tools, drops platform-incompatible `http:` tools for the container architecture, strips host-only `postinstall` hooks, stages any sibling `mise.lock`, and passes `GITHUB_TOKEN`/`GH_TOKEN` via BuildKit secrets (never persisted in image layers). At runtime on Docker, `/mise` is backed by an image-ID-keyed named volume (`work-mise-<id>`) so baked tools are immediately ready, additional project tools can install lazily even with `--read-only`, and host macOS binaries are never mixed with Linux containers.

## Isolation, Git signing, and agent/CLI state

- **Linux UID/GID alignment:** Docker containers on Linux run with `--user <uid>:<gid>` so worktree edits, `.git` objects, and caches keep host ownership.
- **Git & SSH commit signing:** `work` copies only SSH public keys (`~/.ssh/*.pub`) and `known_hosts` (never private keys) into the session home, sanitizes host Git config paths from host `$HOME` to container `$HOME`, strips macOS-only signing helpers (overriding `gpg.ssh.program=ssh-keygen`), and forwards the SSH agent socket.
- **Agent & CLI integration (`[tools]`):**
  - `pi` (default `true`): copies host `~/.pi/agent` excluding `sessions/` and `notes-telemetry/`, and creates & bind-mounts the canonical project's `sessions/<key>` directory writable so transcripts persist across `work rm`.
  - `agy` (default `true`): bind-mounts host `~/.gemini/antigravity-cli` plus `~/.gemini/{oauth_creds.json,google_accounts.json,settings.json,skills}` when present.
  - `codex` (default `true`): bind-mounts host `~/.codex` when present so `auth.json`, sessions, and global state persist across container sessions.
  - `claude` (default `true`): bind-mounts host `~/.claude` and `~/.claude.json` when present so Linux credentials, settings, and project transcripts persist across container sessions.
  - `gh` (default `true`): bind-mounts host `~/.config/gh` read-only when present.
  - `azure` / `cloudflare` (opt-in `false`): bind-mounts `~/.azure` and `~/.config/.wrangler` / `~/.wrangler` when enabled and present.

## Remote execution

Pass `--host <ssh-host|alias>` (or configure `[workspaces.<alias>]` with a default `host`) to forward commands transparently over SSH:

```sh
work on 2h2d-co/fix-auth --host eminent-cattle --detach --json
work exec fix-auth --host eminent-cattle -- git -C work status
work stop fix-auth --host eminent-cattle
work rm fix-auth --host eminent-cattle --delete-branch
```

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
