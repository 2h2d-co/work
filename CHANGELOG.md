# Changelog

## Unreleased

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
