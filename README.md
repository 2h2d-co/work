# work

`work` runs coding-agent development sessions inside isolated Apple `container` environments.

Current target: macOS 26+ on Apple Silicon.

## Initial command surface

```sh
work init [--base-image IMAGE] [--shell SHELL] [--force]
work on <name>
work list
work resume <id>
work path <id>
work rm <id>
work doctor
```

## Configuration

`work init` creates:

```txt
~/.config/work/config.toml
```

The generated config stores user-editable runtime defaults such as:

```toml
[container]
base_image = "debian:13-slim"
shell = "/bin/bash"
ssh = true
read_only_root = true

[state]
root = "~/.local/state/work"
```

Runtime commands read image/shell defaults from config instead of relying on implicit code defaults. `work init` also initializes sqlite state at `~/.local/state/work/work.db`.

## Repository isolation status

`work on <name>` currently creates an isolated Git-backed session but does not launch the Apple container yet. It:

- detects the current Git project root and branch
- rejects dirty worktrees, including untracked files
- clones with `git clone --no-local --no-hardlinks`
- restores Git remotes from the source repo, so `origin` does not point at the local source clone path
- stores the isolated repo under `~/.local/state/work/<project-key>/<uuid>/repo`
- records the original project path as the future in-container mount/workdir path

## Example base image

See:

```txt
docs/images/debian13-mise.Containerfile
```

It shows how to build a Debian slim image with `mise`, `bash`, Git, SSH, and common build tools.

## Development

This repository mirrors the `../cage` Go/repo tooling style:

```sh
mise install --locked
go test ./...
mise run lint
goreleaser check
```

GitHub Actions run formatting, module tidiness, `go mod verify`, `go vet`, race tests, build, golangci-lint, actionlint, and zizmor.

## Releases

Release tags must be lightweight tags. Create one with `git tag v<version>`; do not use `git tag -a`, `git tag -s`, `git tag -m`, or `cog bump --annotated`.
