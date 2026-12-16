# work CLI Project Instructions

`work` is a Go-based, cross-platform (macOS and Linux) CLI for launching isolated container sessions for coding-agent development using Docker or Apple `container`.

## Conventions

- Format commit messages according to [Conventional Commits](https://www.conventionalcommits.org/).
- Maintain `CHANGELOG.md` using the [Keep a Changelog](https://keepachangelog.com/) style.
- Add changelog entries for changes whose commit would be `feat:` or `fix:`; keep entries under `Unreleased` until a release is made.
- Release commits should do the following:
  - be created with `scripts/release.sh VERSION` from clean `main` synchronized with `origin/main`;
  - package CGO artifacts in the read-only `prepare-release.yml` workflow;
  - locally download and validate the exact immutable preparation artifact;
  - include the release-manifest digest, source commit, preparation run, and artifact ID in an SSH-signed commit;
  - move `Unreleased` changelog entries into a dated section for stable releases;
  - keep prerelease changes under `Unreleased`;
  - use `release: vVERSION` as the commit subject;
  - leave the release commit's tree identical to its prepared, signed parent;
  - create a lightweight `vVERSION` tag and push the commit and tag atomically.

## Core Constraints

- Target macOS (`arm64` / `amd64`) and Linux (`arm64` / `amd64`).
- Support both Docker (`docker`) and Apple `container` (`apple`) runtimes via `container.runtime = "auto" | "docker" | "apple"` and `--runtime`.
- Global config is `$XDG_CONFIG_HOME/work/config.toml`, falling back to `~/.config/work/config.toml`.
- `--config PATH` is supported for testing/development.
- Runtime commands must not invent a base image if config is missing; tell the user to run `work init`.
- `work init` writes user-editable defaults, including `container.runtime`, `container.base_image`, `container.shell`, `container.canonical_root`, and `container.home`.
- Default generated runtime is `auto`, base image is `work-base:debian13-mise`, shell is `/bin/bash`, canonical root is `/dev`, and container home is `/home/work`.
- Local state root defaults to `~/.local/state/work`; SQLite state (schema v6, WAL mode) lives at `~/.local/state/work/work.db`; optional `state.cache_root` configures a dedicated shared package cache root.

## Isolation and Workspace Rules

- Tests, live validations, and bug reproductions must use throwaway temporary Git repositories and isolated temporary `--config` / state roots only — never user workspaces (`~/dev/*`) or real user config (`~/.config/work/config.toml`).
- Treat every container mount, shared volume, host Git command, and repo-owned `work.toml` field as a container-to-host and cross-session security boundary: harden host Git execution (`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ATTR_NOSYSTEM=1`, disabling hooks/`fsmonitor`/`sshCommand`/`diff.external` and repo-defined `filter.*`/`diff.*`/`merge.*.driver` commands), use universal private CoW-cloned `.git` sessions with zero host `.git` mounts and a fresh allowlisted `.git/config`, inspect and bundle-fetch untrusted session workspaces exclusively inside airgapped read-only containers (`fetch.fsckObjects=true` on host import in `work fetch [--force]`), narrow `safe.directory` to explicit project/repo paths, enforce global `container.env_passthrough` as the host allowlist, disallow `work.toml` from weakening `read_only_root = true` or escaping the project root with `container.containerfile`, require SHA-256 `work trust` (or global `[trust] paths`) before applying `work.toml` `[hooks]`, `init`, `copy_ignored`, `container.containerfile`, `container.image`, `container.shell`, `container.runtime`, `container.home`, `container.canonical_root`, or `container.ssh = true`, enforce Docker `--security-opt no-new-privileges`, `--cap-drop=ALL`, and `--pids-limit` (default `4096`), never forward `GITHUB_TOKEN` BuildKit secrets to custom Containerfiles, and exclude `.env` / `.env.*` from workspace control-file copies unless explicitly requested.
- Organize root CLI commands into four Cobra groups: Session Lifecycle (`on`, `fork`, `resume`, `exec`, `kill`, `stop`, `list`, `status`, `path`, `events`, `rm`, `restore`, `purge`, `prune`), Workspace & Git (`attach`, `diff`, `fetch`, `snapshot`), Security & Trust (`trust`, `untrust`), and Setup & Diagnostics (`init`, `image`, `doctor`).
- Mount `/run/work/session.json` read-only (schema v1 with `attached_repos`, `available_repos`, `profile`, and `offline`), refreshing atomically on `work attach`, `work resume`, and `work snapshot restore`.
- Enforce typed CLI exit codes `0–7` (`0` ok, `1` internal, `2` usage/config, `3` not found, `4` conflict, `5` runtime/transport unavailable, `6` preparation failed, `7` policy/safety refused) with structured stderr JSON error envelopes when `--json` is requested, side-effect-free `--plan [--json]` (reading a throwaway SQLite snapshot with zero writes to the live state root) and `--progress=json` NDJSON stderr streaming on `work on` and `work attach`, and zero-restart `work attach` (quarantining failed live attaches instead of deleting published repos).
- Support exclusive non-blocking `work exec --lease OWNER` and `--kill-on-exit` serialized via `exec.lock` + `exec.active` (tearing down the stateless container so the kernel destroys the entire PID namespace on explicit `--kill-on-exit`, cancellation, remote stdin-EOF disconnect, or unclean crash recovery), `--status-fd N` structured exit-status reporting (using an authoritative out-of-band private status file over `--host`), `work kill SESSION [--json]`, whole-tree CoW `work fork SRC NEW`, reversible `work rm` archiving (`work list --archived`, `work restore [--name]`, `work purge [--all-archived]`, `work prune --archived-older-than`), resumable SQLite lifecycle events (`work events [SESSION] [--after ID] [--limit N] [--follow]`), `--all-hosts` parallel fan-out on `work list [--archived]` and `work status`, and hidden `--client-protocol 2` remote SSH handshake validation over `ControlMaster=auto` multiplexed connections (rejecting protocol `< 2` or `> 2` with exit `5` / `protocol_mismatch`).
- Publish declared ports (`--port`/`-p`, `work.toml`) strictly on host `127.0.0.1`.
- Support instant whole-tree CoW workspace checkpoints (`work snapshot save|restore|list|rm`) quiescing running containers (`docker pause`/`unpause`, or stateless remove/restart when pause is unsupported), swapping workspaces transactionally with `.workspace-old` rollback on failure, and refusing silent loss of later-attached repositories on `work snapshot restore` unless `--force` is passed.
- Support permission profiles (`trusted`, `restricted`, `review`, and global `[profiles.<name>]` with `extends`) and `--offline` (`--network none`), persisting effective `offline = true` when the profile enforces `network = "none"`.
- On Linux Docker, run containers as the host user's `uid:gid` (`--user <uid>:<gid>`), generate read-only `/etc/passwd` and `/etc/group` entries when host UID/GID differs from `1000`, and forward SSH signing via unique per-exec Unix socket relays (`/run/work-ssh/agent-<id>.sock`) active only during container `exec` calls.
- Use a synthetic per-session home mounted at `container.home` (default `/home/work`).
- Scope host `[tools]` agent mounts using a 2-tier table-driven model to protect host config/hooks while preserving SQLite WAL integrity:
  - In `trusted`: `pi` copies allowlisted config into `<session>/home/.pi/agent` and mounts parent `~/.pi/agent/sessions` (and `notes-telemetry` when present) writable plus `~/.pi/agent/{npm,git}` read-only; `claude` copies allowlisted config and `~/.claude.json` and mounts parent `~/.claude/projects` writable; `codex` (`~/.codex`) and `agy` (`~/.gemini/antigravity-cli`, with copied `~/.gemini/oauth_creds.json`) mount their root directories writable while overlaying host-executed entries (`config.toml`, `hooks.json`, `AGENTS.md`, `skills`, `plugins`, `rules`, `automations`; `settings.json`, `statusline.sh`, `bin`, `builtin`, `updater`) read-only.
  - In `restricted` and `review`: isolate all four coding agents (`pi`, `claude`, `codex`, `agy`) into `<session>/home` using allowlisted file copies with zero host RW mounts.
  - Non-agent CLIs: `gh` (`~/.config/gh` read-only), opt-in `azure` (`~/.azure`), and opt-in `cloudflare` (`~/.config/.wrangler`, `~/.wrangler`).
- Copy only SSH public keys (`~/.ssh/*.pub`) and `known_hosts` (never private keys), and copy a sanitized host Git config into the session home rewriting host-home paths to `container.home`, overriding macOS-only SSH signing programs with `ssh-keygen`, and disabling `commit.gpgsign`/`tag.gpgsign` when SSH forwarding is inactive.
- Share only OS-safe host package caches (`MISE_CACHE_DIR`, `PNPM_STORE_DIR`, `UV_CACHE_DIR`, `NPM_CONFIG_CACHE`, `GOMODCACHE`, `GOCACHE`) under a writable `/cache` mount (`XDG_CACHE_HOME`) and set `UV_LINK_MODE=copy`. Never mount host `~/.local/share/mise` or a shared writable `/mise` Docker volume; baked Mise tools stay read-only (`a+rX`) in the image layer under `MISE_SYSTEM_DATA_DIR=/mise` with `--read-only`, while per-session `MISE_DATA_DIR` (`$HOME/.local/share/mise`), `MISE_STATE_DIR`, and `MISE_CACHE_DIR` remain writable.
- When `state.root` supports copy-on-write (`clonefile` on macOS APFS, `FICLONE` on Linux XFS/Btrfs), lazily cache built-in multi-target lockfile-hashed Linux dependencies (`pnpm-lock.yaml`, `package-lock.json`, `uv.lock`, and `work.toml` `[deps.auto.<pnpm|npm|uv>]` / `[deps.targets.<name>]` `dir` overrides) into `<state.root>/deps/<platform>/<repo-key>/<target-id>/<hash>/` via a credential-free builder container on cache miss (bypassable via `--no-deps` or `[deps] auto = false`) and prune expired entries by host-level TTL (`deps.prune_after`, default `14d`) in `work prune`.
- Forward SSH agent via `--ssh` on Apple `container` and via host SSH agent socket forwarding on Docker rather than mounting private SSH keys.
- Support configured `[hosts.<alias>]` and `[workspaces.<alias>]` aliases and remote `--host <ssh-host|alias>` dispatch over SSH for session, image, and diagnostic commands.

## Linting/security expectations

Do not lower thresholds, disable linters, or add suppressions just to get green builds.

Expectations:

- No `nolint`.
- No `#nosec`.
- No golangci-lint `disable` or `exclude-rules`.
- Zizmor runs as `zizmor --pedantic --no-ignores .github/workflows`.
- GitHub Actions are pinned by full commit SHA and use `persist-credentials: false`.

Run the complete non-writing validation before committing:

```sh
mise run check
```

It runs `go mod verify`, race-enabled tests, `go build`, the shared hk checks (gofmt, go vet, golangci-lint, and govulncheck), and `goreleaser check`.

If mise config is untrusted in a non-interactive harness, run commands with:

```sh
export MISE_TRUSTED_CONFIG_PATHS=$PWD
```

## Tooling files

- `mise.toml` defines Go, jactionlint, zizmor, golangci-lint, and GoReleaser.
- `mise.lock` is present and should be kept in sync after tool changes.
- `.golangci.yml` intentionally enables established Go quality/security linters.
- `.goreleaser.yaml` describes normalized archive builds; the canonical release archive is built by `scripts/package-release.sh`.
- `Makefile` mirrors common tasks.

## Documentation/metadata

- License: MIT, copyright `Two Humans and Two Dogs LLC (2h2d.co)`.
- Repo URL: `https://github.com/2h2d-co/work`.
- Keep README, command help, shell completions, manpage support, `internal/work/assets/debian13-mise.Containerfile`, and `docs/images/debian13-mise.Containerfile` aligned with CLI behavior.
