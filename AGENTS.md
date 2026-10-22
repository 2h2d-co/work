# work CLI Project Instructions

`work` is a Go-based, macOS-only CLI for launching isolated Apple `container` sessions for coding-agent development.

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

- Target macOS 26+ on Apple Silicon.
- Initial runtime is Apple `container` only.
- Global config is `$XDG_CONFIG_HOME/work/config.toml`, falling back to `~/.config/work/config.toml`.
- `--config PATH` is supported for testing/development.
- Runtime commands must not invent a base image if config is missing; tell the user to run `work init`.
- `work init` writes user-editable defaults, including `container.base_image` and `container.shell`.
- Default generated base image is `debian:13-slim`.
- Default generated shell is `/bin/bash`.
- Local state root defaults to `~/.local/state/work`; sqlite state will live at `~/.local/state/work/work.db`.

## Isolation decisions

- Use full independent git clones for sessions, not git worktrees.
- Preserve the original absolute project path inside the container.
- Use a synthetic per-session home mounted at `/Users/kaan` inside the container.
- Do not writable-mount host `~/.pi/agent`.
- Copy host `~/.pi/agent` into the session home, excluding `sessions/` and `notes-telemetry/`.
- Bind-mount only the current project's Pi `sessions/<project-key>` and `notes-telemetry/<project-key>` directories writable.
- Host global Git config should be mounted read-only.
- Use Apple `container --ssh` for SSH agent forwarding rather than mounting private SSH keys writable.

## Current implementation status

- `work init` is functional and tested.
- `work doctor` has initial config/platform/tool checks.
- `work on` creates an isolated repository clone and records the session, but container launch is not implemented yet.
- `work list` and `work path` read persisted session state.
- `work resume` and `work rm` are registered placeholders until container lifecycle and cleanup work lands.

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
- `.goreleaser.yaml` describes normalized darwin/arm64 snapshots; the canonical release archive is built by `scripts/package-release.sh`.
- `Makefile` mirrors common tasks.

## Documentation/metadata

- License: MIT, copyright `Two Humans and Two Dogs LLC (2h2d.co)`.
- Repo URL: `https://github.com/2h2d-co/work`.
- Keep README, command help, shell completions, manpage support, and `docs/images/debian13-mise.Containerfile` aligned with CLI behavior.
