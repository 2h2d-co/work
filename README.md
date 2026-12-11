# work

`work` runs coding-agent development sessions inside isolated containers on macOS and Linux using either **Docker** or **Apple `container`**.

It creates fast, lazy linked Git worktrees for both single repositories and multi-repository workspaces, mounts them at canonical container paths (default `/dev/<name>`), shares host package caches, isolates Pi agent state, and dispatches commands transparently to remote hosts over SSH (`--host`).

## Command surface

```sh
work init [--runtime auto|docker|apple] [--base-image IMAGE] [--shell SHELL] [--canonical-root PATH] [--home PATH] [--force]
work on <name> [--workspace PATH] [--workspace-root] [--repos r1,r2] [--branch BRANCH] [--mount-path PATH] [--runtime auto|docker|apple] [--host SSH_HOST] [--copy-env] [--detach] [--json] [-- cmd...]
work attach <session> <repo>... [--branch BRANCH] [--copy-env] [--no-restart] [--host SSH_HOST] [--json]
work resume <session> [--runtime auto|docker|apple] [--host SSH_HOST] [-- cmd...]
work exec <session> [--runtime auto|docker|apple] [--workdir DIR] [--host SSH_HOST] [--tty] -- <cmd...>
work list [--host SSH_HOST] [--json]
work path <session> [--host SSH_HOST]
work rm <session> [--runtime auto|docker|apple] [--host SSH_HOST] [--force]
work image build [--tag IMAGE] [--file PATH] [--runtime auto|docker|apple] [--host SSH_HOST]
work doctor [--runtime auto|docker|apple] [--host SSH_HOST] [--json] [--strict]
```

## Configuration

`work init` creates `~/.config/work/config.toml` with user-editable defaults:

```toml
[container]
runtime = "auto"
base_image = "debian:13-slim"
shell = "/bin/bash"
canonical_root = "/dev"
home = "/home/work"
ssh = true
read_only_root = true

[state]
root = "~/.local/state/work"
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
init = ["mise trust"]
```

## Workspaces, lazy worktrees, and canonical paths

`work on <name>` supports two modes automatically:

- **Single Git repository:** creates a linked worktree on `work/<slug>-<shortid>` (or `--branch`) and mounts it at `/dev/<repo-name>`.
- **Whole workspace root:** copies non-repo root control files (`AGENTS.md`, `.pi/`, `mise.toml`, `knowledge-base/`, etc.) while skipping child Git repos and heavy directories, mounts the workspace at `/dev/<workspace-name>`, and lazily attaches child repos via `--repos` (auto-attaching when a workspace has 4 or fewer child repos, or 0 up front for larger workspaces). Use `work attach <session> <repo>...` to materialize additional child repos into an existing session at any time.

Each attached repository's host `.git` common directory is bind-mounted at its exact host path inside the container so `git status`, `git diff`, `git commit`, and `git push` work natively inside both Docker and Apple `container`.

## Base image

Build the bundled Debian 13 + `mise` image with:

```sh
work image build
```

See [docs/images/debian13-mise.Containerfile](docs/images/debian13-mise.Containerfile). When `base_image` is set to `work-base:debian13-mise` (or `work.toml` specifies `container.containerfile`), `work on` builds the image lazily if it is not present locally.

## Remote execution

Pass `--host <ssh-host>` to forward any session or diagnostic command to a remote machine running `work`:

```sh
work on fix-auth --host eminent-cattle --workspace ~/dev/2h2d-co --repos work --detach --json
work exec fix-auth --host eminent-cattle -- git -C work status
work rm fix-auth --host eminent-cattle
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
