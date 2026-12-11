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
- Default generated runtime is `auto`, base image is `debian:13-slim`, shell is `/bin/bash`, canonical root is `/dev`, and container home is `/home/work`.
- Local state root defaults to `~/.local/state/work`; SQLite state (schema v2) lives at `~/.local/state/work/work.db`.

## Isolation and Workspace Rules

- Use lazy linked Git worktrees (`git worktree add`) for both single-repository sessions and whole-workspace sessions.
- Whole-workspace sessions copy non-repo root control files (skipping child Git repos and heavy directories) and lazily attach child repos via `--repos` (auto-attaching when a workspace has at most 4 child repos) or `work attach`.
- Mount session workspaces at canonical container paths (`<canonical_root>/<name>`, default `/dev/<name>`) and bind-mount each attached repo's host `.git` common directory at its exact host path so Git works natively inside containers.
- Use a synthetic per-session home mounted at `container.home` (default `/home/work`).
- Do not writable-mount host `~/.pi/agent`.
- Copy host `~/.pi/agent` into the session home, excluding `sessions/` and `notes-telemetry/`.
- Bind-mount only the current project's Pi `sessions/<project-key>` and `notes-telemetry/<project-key>` directories writable when present.
- Mount host global Git config (`~/.gitconfig`, `~/.config/git`) read-only when present.
- Share existing host package/tool caches (`mise`, `pnpm`, `uv`, `npm`) under `/cache` with `XDG_CACHE_HOME=/cache` and `MISE_TRUSTED_CONFIG_PATHS`.
- Forward SSH agent via `--ssh` on Apple `container` and via host SSH agent socket forwarding on Docker rather than mounting private SSH keys.
- Support remote `--host <ssh-host>` dispatch over SSH for session and diagnostic commands.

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
