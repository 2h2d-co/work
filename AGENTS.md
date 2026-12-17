# work CLI Project Instructions

`work` is a pure-Go (`CGO_ENABLED=0`), cross-platform (macOS and Linux) CLI for launching isolated container sessions for coding-agent development using Docker or Apple `container`.

## Conventions

- Format commit messages according to [Conventional Commits](https://www.conventionalcommits.org/).
- Maintain `CHANGELOG.md` using the [Keep a Changelog](https://keepachangelog.com/) style.
- Add changelog entries for changes whose commit would be `feat:` or `fix:`; keep entries under `Unreleased` until a release is made.
- Release commits must:
  - be created with `scripts/release.sh VERSION` from clean `main` synchronized with `origin/main`;
  - package pure-Go (`CGO_ENABLED=0`) artifacts in the read-only `prepare-release.yml` workflow via `scripts/package-release.sh`;
  - locally download and validate the exact immutable preparation artifact with `scripts/validate-release.sh` (verifying exact member count, regular executable `work` binary, regular non-executable docs, and rejecting symlinks/hardlinks/duplicates/special files);
  - include the release-manifest digest, source commit, preparation run, and artifact ID in an SSH-signed commit;
  - move `Unreleased` changelog entries into a dated section for stable releases;
  - keep prerelease changes under `Unreleased`;
  - use `release: vVERSION` as the commit subject;
  - leave the release commit's tree identical to its prepared, signed parent;
  - create a lightweight `vVERSION` tag and push the commit and tag atomically.

## Threat Model & Five Unbreakable Isolation Rules

Treat every session container and every untrusted source repository as potentially adversarial. Every change and audit must uphold all five invariants:

1. **Zero Host `$HOME` RW Mounts (`validateWritableMountRule`):**
   - Every container mount across `trusted`, `restricted`, `review`, and custom profiles MUST be read-only OR strictly beneath canonical `state.root`. `buildContainerStartSpec` enforces `validateWritableMountRule` before invoking the runtime (`ExitPolicyRefused = 7`).
   - All four coding agents (`pi`, `claude`, `codex`, `agy`) are seeded into `<session>/home` strictly via allowlisted file copies (refreshed on `work resume`) — zero host `$HOME` RW mounts, zero `:ro` overlay denylists, zero placeholder files created in host `$HOME`.
   - `gh` CLI config (`~/.config/gh`) is mounted strictly read-only when enabled.
   - Package caches (`MISE_CACHE_DIR`, `PNPM_STORE_DIR`, `UV_CACHE_DIR`, `NPM_CONFIG_CACHE`, `GOMODCACHE`, `GOCACHE`) live exclusively under container-owned `<state.root>/cache` (or `<state.root>/cache-isolated` in `restricted`, or read-only `/cache` with session-local `GOCACHE`/`MISE_CACHE_DIR` in `review`). `state.cache_root` must reside within `state.root`.
   - Baked Mise tools stay read-only (`a+rX`) in the image layer under `MISE_SYSTEM_DATA_DIR=/mise` with `--read-only` and `USER 1000:1000`, while per-session `MISE_DATA_DIR` (`$HOME/.local/share/mise`) and `MISE_STATE_DIR` remain writable.
   - Copy only SSH public keys (`~/.ssh/*.pub`) and `known_hosts` (never private keys); forward SSH agent via `--ssh` on Apple `container` and host socket / per-exec Linux Unix relay strictly inside `<state.root>/r/<16hex>/s-<8hex>` (derived from the persisted 128-bit `session_id`, mounted at `/run/work-ssh/s-<8hex>`, never falling back outside `state.root`) on Docker.
2. **Host-Only Configuration & Env Boundaries:**
   - All policy lives in the host-owned private (`0600`) config at `$XDG_CONFIG_HOME/work/config.toml` (fallback `~/.config/work/config.toml`, overridable via `WORK_CONFIG` / `--config`). Never read or trust repo-local `work.toml` files; reject unknown config keys (including the removed `[workspaces.<alias>] host` key).
   - `loadOptionalConfig` (used by `--host` and `work image build`) returns `(nil, false, nil)` only when `config.toml` does not exist; it never swallows `0644` permission errors or TOML syntax/validation errors.
   - Workspace `mise.toml` is ignored inside containers by default (`MISE_IGNORED_CONFIG_PATHS=<container_project_path>`) unless explicitly opted in via host-owned `[workspaces.<alias>] trust_mise = true`.
   - `env_passthrough` passes ONLY variables requested in `[workspaces.<alias>].env_passthrough` intersected with global `[container].env_passthrough` (always empty in `restricted`/`review`). Reserved keys (`HOME`, `PATH`, `USER`, `LOGNAME`, `SSH_AUTH_SOCK`, `XDG_*`, `MISE_*`, `GIT_*`, `WORK_SESSION_*`) are rejected everywhere, including `work exec -e`.
   - Docker passes container environment entries via a private `0600` temporary `--env-file` (unlinked immediately after `docker run`/`docker exec`), keeping secret values off CLI argv without clobbering the host `docker` CLI's own `HOME`/`PATH`/`DOCKER_CONTEXT`. Apple `container` uses `-e KEY` name-only flags with child process env (`splitEnvForCLI`).
   - Session containers mount `--tmpfs /tmp:rw,exec,nosuid,nodev` and `/var/tmp:rw,exec,nosuid,nodev` so toolchains like `go test ./...` can execute temp binaries under `--read-only`; the airgapped exporter keeps `/tmp` strictly `noexec`.
   - Docker containers always enforce `--security-opt no-new-privileges`, `--cap-drop=ALL`, `--pids-limit` (default `4096`), and loopback-only (`127.0.0.1`) port publishing. Never forward `GITHUB_TOKEN` BuildKit secrets to custom Containerfiles.
3. **Objects-Only Private Git Ingestion & Hardened Host Git:**
   - Source repositories MUST pass `validateSourceGitRepo` (`Lstat(.git)` is a real directory — rejecting `gitdir:` pointer files, symlinked `.git`, bare repos, and `.git` subdirectories).
   - `ingestPrivateRepo` initializes a fresh `.git`, CoW-copies ONLY regular files under `objects/pack/*` and `objects/[0-9a-f][0-9a-f]/*` (falling back to `git fetch --no-tags --no-recurse-submodules` when `objects/info/alternates` exists), transfers `refs/heads`, `refs/tags`, and `refs/remotes` via `for-each-ref | update-ref --stdin`, and synthesizes a clean static `.git/config` preserving only validated identity and non-`ext::`/non-`file:` remotes.
   - Every host Git invocation enforces `GIT_NO_LAZY_FETCH=1`, `GIT_PROTOCOL_FROM_USER=0`, `GIT_NO_REPLACE_OBJECTS=1`, `LC_ALL=C`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ATTR_NOSYSTEM=1`, `GIT_TERMINAL_PROMPT=0`, `-c core.hooksPath=/dev/null`, `-c core.fsmonitor=false`, `-c core.sshCommand=false`, `-c core.askPass=false`, `-c core.gitProxy=false`, `-c core.alternateRefsCommand=`, `-c diff.external=`, `-c protocol.allow=never`, `-c protocol.ext.allow=never`, and dynamic `GIT_CONFIG_COUNT`/`KEY`/`VALUE` neutralization of `hook.*` (including Git 2.56+ subsection names containing `=`), `filter.*`, `diff.*`, and `merge.*.driver`.
   - Exclude `.env` / `.env.*` unless `--copy-env` is passed, and copy only top-level regular files via `*os.Root` without following symlinks.
4. **Airgapped Bundle Review & Extraction:**
   - Host Git never inspects container-writable `<session>/workspace` directly.
   - `work status`, `work diff`, and `work fetch` run an ephemeral `--network none --read-only --cap-drop=ALL` exporter container (passing `--user <uid>:<gid>` on Linux Docker to match host-private `0700` workspaces) with `/work` mounted `:ro` and `/tmp` on `noexec,nosuid,nodev` tmpfs, constructing an independent worktree snapshot immune to `assume-unchanged`, `filter.clean`, `refs/replace`, and `.git/info/exclude`, and streaming raw `git bundle` bytes to stdout.
   - The host imports the bundle with `fetch.fsckObjects=true` into a host-private bare review repo under `<session>/review/`, pins `refs/work-export/head`, and performs status/diff/fetch exclusively against that verified review repo via pure Git plumbing (`work diff` separates committed `base..HEAD` changes from uncommitted `HEAD..worktree` changes).
   - `work fetch` transfers committed objects via pure-plumbing bundle unbundle/index-pack into the recorded pinned branch (`work/<session>`) by default or explicit `--branch` (warning when uncommitted worktree changes differ from `HEAD`; rejecting `HEAD`, `@`, `@{-1}`, checked-out host branches, and detached HEAD unless `--branch` is passed; rejecting non-fast-forward without `--force` with `ExitConflict = 4`; enforcing `fetch.fsckObjects=true`).
5. **Pure-Go Filesystem-Native State & Atomic Lifecycle:**
   - Pure Go (`CGO_ENABLED=0`) with zero SQLite or C dependencies. Each session lives under `<state.root>/sessions/<name>/` (`session.json` with 128-bit `session_id`, `workspace/`, `home/`, `review/`), staged in host-private `.stage-*` directories and published atomically via rename under store-level per-session advisory `flock` (`<state.root>/locks/<name>.lock`). Container ownership labels (`work.session.id`, `work.session.name`, `work.state.root`) are verified before container reuse or removal.
   - Stateless 2-state containers (`running` / `stopped`). `work stop`/`kill` removes the container; `work attach` quiesces a running container before staging + atomic publish and restarts it if it was running; `work fork` requires a stopped source (or `--stop`) with zero `.git/index.lock` files and CoW-clones into a new session.
   - Reversible `work rm` archives sessions via atomic rename to `<state.root>/archive/<name>.<utc-ns>/` (releasing `<name>` immediately), paired with `work list --archived`, `work restore`, `work purge [ID|--all-archived]`, `work rm --purge`, and `work prune --archived-older-than DURATION` (never touching active sessions).
   - Remote `--host` forwarding uses `ssh [-t] [-A] -- <target> work --argv64 <base64-json>` so argv survives every remote login shell (`sh`, `bash`, `zsh`, `fish`, `tcsh`) verbatim; `validateRemoteHost` rejects leading `-`, whitespace, and control characters with `ExitUsage = 2`.

## Core Constraints

- Target macOS (`arm64`) and Linux (`amd64` / `arm64`).
- Support both Docker (`docker`) and Apple `container` (`apple`) runtimes via `container.runtime = "auto" | "docker" | "apple"` and `--runtime`.
- Organize root CLI commands into three Cobra groups: Session Lifecycle (`on`, `fork`, `resume`, `exec`, `stop`/`kill`, `list`/`ls`, `status`, `path`, `rm`/`remove`, `restore`, `purge`, `prune`), Workspace & Git (`attach`, `diff`, `fetch`), and Setup & Diagnostics (`init`, `image`, `doctor`).
- Enforce typed CLI exit codes `0–7` (`0` ok, `1` internal, `2` usage/config, `3` not found, `4` conflict, `5` runtime/transport unavailable, `6` prep failed, `7` policy refused) with structured stderr JSON error envelopes when `--json` is requested (`work doctor --json` uses `ReportedError` to avoid duplicate stderr JSON).
- Tests, live validations, and bug reproductions must use throwaway temporary Git repositories and isolated temporary `--config` / state roots / `HOME` / `XDG_CONFIG_HOME` only — never user workspaces (`~/dev/*`) or real user config (`~/.config/work/config.toml`).

## Linting & Security Expectations

Do not lower thresholds, disable linters, or add suppressions just to get green builds.

- No `nolint`.
- No `#nosec`.
- No golangci-lint `disable` or `exclude-rules`.
- Zizmor runs as `zizmor --pedantic --no-ignores .github/workflows`.
- GitHub Actions are pinned by full commit SHA and use `persist-credentials: false`.

Run the complete non-writing validation before committing:

```sh
mise run check
```

If mise config is untrusted in a non-interactive harness, run commands with:

```sh
export MISE_TRUSTED_CONFIG_PATHS=$PWD
```

## Documentation & Metadata

- License: MIT, copyright `Two Humans and Two Dogs LLC (2h2d.co)`.
- Repo URL: `https://github.com/2h2d-co/work`.
- Keep `README.md`, command help, shell completions, manpage support, `internal/work/assets/debian13-mise.Containerfile`, and `docs/images/debian13-mise.Containerfile` aligned with CLI behavior (Containerfiles must stay byte-for-byte identical).
