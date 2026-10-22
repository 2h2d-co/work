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

GitHub Actions run formatting, module tidiness, `go mod verify`, `go vet`, race tests, build, golangci-lint, jactionlint, and zizmor.

## Releases

Create a signed release commit and lightweight tag from clean, synchronized
`main`:

```sh
scripts/release.sh 0.0.1-alpha.0
git push --atomic origin main v0.0.1-alpha.0
```

The release command dispatches read-only validation and GitHub-owned build
jobs for the exact signed source commit. It downloads and validates that
immutable preparation artifact locally, then signs its canonical manifest
digest, source commit, workflow run, and artifact ID in a tree-identical
release commit. The tag workflow transfers that exact artifact rather than
rebuilding host-sensitive CGO output before credentialed publication.

Prereleases keep changelog entries under `Unreleased`; stable releases create
and push a dated release-source commit before artifact preparation.

Do not create annotated or signed tag objects. Release tags must be
lightweight tags pointing to the signed release commit.
