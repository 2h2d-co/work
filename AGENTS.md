# work CLI Project Instructions

`work` is a Go-based, macOS-only CLI for launching isolated Apple `container` sessions for coding-agent development.

## Conventions

- Format commit messages according to [Conventional Commits](https://www.conventionalcommits.org/).
- Maintain `CHANGELOG.md` using the [Keep a Changelog](https://keepachangelog.com/) style.
- Add changelog entries for changes whose commit would be `feat:` or `fix:`; keep entries under `Unreleased` until a release is made.
- Release commits should do the following:
  - update the project version;
  - move `Unreleased` changelog entries into the new release section;
  - commit with `release: vX.Y.Z` as the commit message;
  - create a lightweight tag named `vX.Y.Z` with `git tag vX.Y.Z`; do not use `git tag -a`, `git tag -s`, `git tag -m`, or `cog bump --annotated`.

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

Recommended validation:

```sh
go mod verify
test -z "$(gofmt -l .)"
go test -race -mod=readonly ./...
go vet ./...
mise run lint
goreleaser check
```

If mise config is untrusted in a non-interactive harness, run commands with:

```sh
export MISE_TRUSTED_CONFIG_PATHS=$PWD
```

## Tooling files

- `mise.toml` defines Go, actionlint, zizmor, golangci-lint, and GoReleaser.
- `mise.lock` is present and should be kept in sync after tool changes.
- `.golangci.yml` intentionally enables established Go quality/security linters.
- `.goreleaser.yaml` builds darwin/arm64 releases.
- `Makefile` mirrors common tasks.

## Documentation/metadata

- License: MIT, copyright `Two Humans and Two Dogs LLC (2h2d.co)`.
- Repo URL: `https://github.com/2h2d-co/work`.
- Keep README, command help, shell completions, manpage support, and `docs/images/debian13-mise.Containerfile` aligned with CLI behavior.
