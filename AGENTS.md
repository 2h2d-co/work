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
- Local state root defaults to `~/.local/state/work`; SQLite state (schema v2) lives at `~/.local/state/work/work.db`; optional `state.cache_root` configures a dedicated shared package cache root.

## Isolation and Workspace Rules

- Use lazy linked Git worktrees (`git worktree add`) for both single-repository sessions and whole-workspace sessions.
- Whole-workspace sessions copy non-repo root control files (skipping child Git repos and heavy directories) and lazily attach child repos via `--repos` (auto-attaching when a workspace has at most 4 child repos) or `work attach`.
- Mount session workspaces at canonical container paths (`<canonical_root>/<name>`, default `/dev/<name>`). On Docker, pre-mount discovered child repos' `.git` common dirs at their host paths so `work attach` avoids restarting running containers.
- On Linux Docker, run containers as the host user's `uid:gid` (`--user <uid>:<gid>`) so bind-mounted files keep host ownership.
- Use a synthetic per-session home mounted at `container.home` (default `/home/work`).
- Do not writable-mount host `~/.pi/agent`. Copy host `~/.pi/agent` excluding `sessions/` and `notes-telemetry/`, and create & bind-mount only the current canonical project's `sessions/<project-key>` (and `notes-telemetry/<project-key>` when present) writable.
- Support configurable `[tools]` mounts for `pi`, `agy` (`~/.gemini/antigravity-cli` and `~/.gemini` OAuth/config files), `codex` (`~/.codex`), `claude` (`~/.claude` and `~/.claude.json`), `gh` (`~/.config/gh` read-only), opt-in `azure` (`~/.azure`), and opt-in `cloudflare` (`~/.config/.wrangler`, `~/.wrangler`).
- Copy only SSH public keys (`~/.ssh/*.pub`) and `known_hosts` (never private keys), and copy a sanitized host Git config into the session home rewriting host-home paths to `container.home` and overriding macOS-only SSH signing programs with `ssh-keygen`.
- Share only OS-safe host package caches (`MISE_CACHE_DIR`, `PNPM_STORE_DIR`, `UV_CACHE_DIR`, `NPM_CONFIG_CACHE`, `GOMODCACHE`, `GOCACHE`) under `/cache` and set `UV_LINK_MODE=copy`. Never mount host `~/.local/share/mise` (`MISE_DATA_DIR`) into Linux containers; on Docker back `/mise` with an image-ID-keyed named volume so baked Mise tools and lazy per-project installs stay Linux-native and writable under `--read-only`.
- When `state.root` supports copy-on-write (`clonefile` on macOS APFS, `FICLONE` on Linux XFS/Btrfs), lazily auto-seed lockfile-hashed Linux dependencies (`pnpm-lock.yaml`, `package-lock.json`, or `work.toml` `[seed]` overrides) into newly attached worktrees on `work on` and `work attach` (bypassable via `--no-seed` or `container.auto_seed = false`) and prune old seeds in `work prune`.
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
