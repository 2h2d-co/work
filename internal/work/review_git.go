package work

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	repoStatusClean   = "clean"
	repoStatusDirty   = "dirty"
	repoStatusUnknown = "unknown"

	exportModeFull = "full"
	exportModeHead = "head"

	exporterBundleRef = "refs/work-export/worktree"
)

type repoGitStatus struct {
	Name            string   `json:"name"`
	Branch          string   `json:"branch"`
	DetachedHead    bool     `json:"detached_head,omitempty"`
	BaseCommit      string   `json:"base_commit,omitempty"`
	HeadCommit      string   `json:"head_commit,omitempty"`
	Status          string   `json:"status"`
	Dirty           bool     `json:"dirty"`
	Modified        int      `json:"modified"`
	Added           int      `json:"added"`
	Deleted         int      `json:"deleted"`
	Ahead           int      `json:"ahead"`
	Behind          int      `json:"behind"`
	ChangedFiles    []string `json:"changed_files"`
	SkippedNested   []string `json:"skipped_nested,omitempty"`
	InspectionError string   `json:"inspection_error,omitempty"`
}

type repoDiffOutput struct {
	Name            string   `json:"name"`
	Branch          string   `json:"branch"`
	DetachedHead    bool     `json:"detached_head,omitempty"`
	BaseCommit      string   `json:"base_commit,omitempty"`
	HeadCommit      string   `json:"head_commit,omitempty"`
	WorktreeDiffers bool     `json:"worktree_differs"`
	SkippedNested   []string `json:"skipped_nested,omitempty"`
	CommittedDiff   string   `json:"committed_diff,omitempty"`
	CommittedStat   string   `json:"committed_stat,omitempty"`
	UncommittedDiff string   `json:"uncommitted_diff,omitempty"`
	UncommittedStat string   `json:"uncommitted_stat,omitempty"`
	Diff            string   `json:"diff,omitempty"`
	Stat            string   `json:"stat,omitempty"`
}

type fetchRepoResult struct {
	Name            string `json:"name"`
	SourcePath      string `json:"source_path"`
	SourceBranch    string `json:"source_branch"`
	TargetBranch    string `json:"target_branch"`
	PreviousCommit  string `json:"previous_commit,omitempty"`
	Commit          string `json:"commit"`
	Updated         bool   `json:"updated"`
	WorktreeDiffers bool   `json:"worktree_differs"`
}

// sanitizeTerminalText escapes non-LF/TAB ASCII control characters (< 0x20,
// 0x7f) and C1 control characters (U+0080–U+009F / raw 0x80–0x9f bytes) into
// visible escape sequences so terminal escape sequences can never hide output.
func sanitizeTerminalText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			raw := s[i]
			if (raw < 0x20 && raw != '\n' && raw != '\t') || raw == 0x7f || (raw >= 0x80 && raw <= 0x9f) {
				_, _ = fmt.Fprintf(&b, "\\x%02x", raw)
			} else {
				b.WriteByte(raw)
			}
			i++
			continue
		}
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			_, _ = fmt.Fprintf(&b, "\\x%02x", r)
		case r >= 0x80 && r <= 0x9f:
			_, _ = fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// exporterScript runs inside an airgapped, read-only container with
// <session>/workspace mounted at /work:ro and /tmp on tmpfs. It NEVER trusts
// /work/.git/config, /work/.git/index, /work/.git/info/exclude, or
// /work/.git/refs/replace.
//
// In WORK_EXPORT_MODE=head, it exports ONLY committed HEAD history plus a
// lightweight worktree-differs check (zero `git add -A`, immune to >512 MiB
// untracked files and unborn nested .git directories).
//
// In WORK_EXPORT_MODE=full (default), it also snapshots the on-disk worktree
// while safely excluding unborn/invalid nested .git directories.
const exporterScript = `set -eu
WORK_ROOT="${WORK_EXPORT_DIR:-/work}"
REL_PATH="${WORK_EXPORT_REL:-.}"
TMP_DIR="${WORK_EXPORT_TMP:-/tmp}"
BASE_COMMIT="${WORK_BASE_COMMIT:-}"
MODE="${WORK_EXPORT_MODE:-full}"
export GIT_NO_REPLACE_OBJECTS=1
export GIT_CONFIG_NOSYSTEM=1
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_ATTR_NOSYSTEM=1
export GIT_TERMINAL_PROMPT=0
export LC_ALL=C

if [ "$MODE" != "full" ] && [ "$MODE" != "head" ]; then
  echo "unsupported export mode: $MODE" >&2
  exit 1
fi

if [ "$WORK_ROOT" != "/" ]; then
  WORK_ROOT="${WORK_ROOT%/}"
fi
if [ -L "$WORK_ROOT" ] || [ ! -d "$WORK_ROOT" ]; then
  echo "refuse symlink or non-directory export root" >&2
  exit 1
fi

WORK_DIR="$WORK_ROOT"
if [ "$REL_PATH" != "." ]; then
  case "$REL_PATH" in
    /*|*/|""|*//*)
      echo "refuse invalid export relative path" >&2
      exit 1
      ;;
  esac
  OLD_IFS="$IFS"
  IFS='/'
  set -f
  for seg in $REL_PATH; do
    if [ -z "$seg" ] || [ "$seg" = "." ] || [ "$seg" = ".." ]; then
      set +f
      IFS="$OLD_IFS"
      echo "refuse unsafe export path segment" >&2
      exit 1
    fi
    WORK_DIR="${WORK_DIR}/${seg}"
    if [ -L "$WORK_DIR" ] || [ ! -d "$WORK_DIR" ]; then
      set +f
      IFS="$OLD_IFS"
      echo "refuse symlink or non-directory component in export path" >&2
      exit 1
    fi
  done
  set +f
  IFS="$OLD_IFS"
fi

if [ -L "$WORK_DIR" ] || [ ! -d "$WORK_DIR" ]; then
  echo "refuse symlink or non-directory export target" >&2
  exit 1
fi

for meta in ".git" ".git/objects" ".git/HEAD" ".git/packed-refs" ".git/refs" ".git/refs/heads"; do
  if [ -L "${WORK_DIR}/${meta}" ]; then
    echo "refuse symlinked ${meta} in export target" >&2
    exit 1
  fi
done

# 1. Construct a clean bare shadow of $WORK_DIR/.git with ZERO container config,
#    ZERO hooks, ZERO replace refs, and ZERO index.
mkdir -p "${TMP_DIR}/safe-src/refs"
printf '[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n[safe]\n\tdirectory = *\n' > "${TMP_DIR}/safe-src/config"
if [ -d "${WORK_DIR}/.git/objects" ]; then
  ln -s "${WORK_DIR}/.git/objects" "${TMP_DIR}/safe-src/objects"
else
  mkdir -p "${TMP_DIR}/safe-src/objects"
fi
if [ -f "${WORK_DIR}/.git/HEAD" ]; then
  cp "${WORK_DIR}/.git/HEAD" "${TMP_DIR}/safe-src/HEAD"
else
  printf 'ref: refs/heads/main\n' > "${TMP_DIR}/safe-src/HEAD"
fi
if [ -f "${WORK_DIR}/.git/packed-refs" ]; then
  cp "${WORK_DIR}/.git/packed-refs" "${TMP_DIR}/safe-src/packed-refs"
fi
if [ -d "${WORK_DIR}/.git/refs/heads" ]; then
  cp -P -R "${WORK_DIR}/.git/refs/heads" "${TMP_DIR}/safe-src/refs/heads"
fi

HEAD_SHA="$(git --git-dir="${TMP_DIR}/safe-src" rev-parse --verify 'HEAD^{commit}' 2>/dev/null || true)"
BRANCH_NAME="$(git --git-dir="${TMP_DIR}/safe-src" symbolic-ref --short -q HEAD 2>/dev/null || true)"

# 2. Initialize a brand-new export repo backed by read-only workspace objects via
# alternates so existing history never fills the 512 MiB tmpfs.
git init -q --bare "${TMP_DIR}/export.git"
printf '[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tautocrlf = false\n\tsafecrlf = false\n\tattributesFile = /dev/null\n\texcludesFile = /dev/null\n[safe]\n\tdirectory = %s\n' "${WORK_DIR}" > "${TMP_DIR}/export.git/config"
: > "${TMP_DIR}/export.git/info/exclude"
if [ -d "${WORK_DIR}/.git/objects" ] && [ ! -L "${WORK_DIR}/.git/objects" ]; then
  mkdir -p "${TMP_DIR}/export.git/objects/info"
  printf '%s\n' "${WORK_DIR}/.git/objects" > "${TMP_DIR}/export.git/objects/info/alternates"
fi

if [ -n "$HEAD_SHA" ]; then
  git --git-dir="${TMP_DIR}/export.git" update-ref --no-deref HEAD "$HEAD_SHA"
fi

export GIT_DIR="${TMP_DIR}/export.git"
export GIT_WORK_TREE="${WORK_DIR}"
export GIT_INDEX_FILE="${TMP_DIR}/wt.idx"
cd "${WORK_DIR}"

if [ -n "$HEAD_SHA" ]; then
  git read-tree "$HEAD_SHA"
fi

SKIPPED_LINES=""
WORK_DIRTY=0

if [ "$MODE" = "head" ]; then
  # 3a. HEAD-only mode: detect worktree differences without staging/copying files.
  DIRTY_OUT="$(git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null status --porcelain --untracked-files=normal 2>/dev/null || printf 'DIRTY\n')"
  if [ -n "$DIRTY_OUT" ]; then
    WORK_DIRTY=1
  fi
  if [ -n "$HEAD_SHA" ]; then
    WT_TREE="$(git rev-parse --verify "${HEAD_SHA}^{tree}")"
  else
    WT_TREE="$(git mktree < /dev/null)"
  fi
else
  # 3b. Full mode: always record tracked edits/deletions first so nested .git
  # entries can never mask changes to tracked files, then stage untracked files
  # while safely skipping non-ignored unborn/invalid nested .git directories.
  git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null add -u -- .

  : > "${TMP_DIR}/nested-excludes"
  : > "${TMP_DIR}/nested-skipped"
  : > "${TMP_DIR}/nested-dirty"
  find "${WORK_DIR}" -mindepth 2 -name .git -prune -exec /bin/sh -c '
    WORK_DIR="$1"
    TMP_DIR="$2"
    shift 2
    NL="$(printf "\nX")"
    NL="${NL%X}"
    for g in "$@"; do
      case "$g" in
        "${WORK_DIR}/"*) rel="${g#${WORK_DIR}/}" ;;
        *) continue ;;
      esac
      rel="${rel%/.git}"
      [ -n "$rel" ] || continue
      case "$rel" in
        *"$NL"*)
          printf "1\n" >> "${TMP_DIR}/nested-dirty"
          continue
          ;;
      esac
      # Skip tracked submodules (160000 gitlinks) — git add -u already handled them.
      case "$(git ls-files --stage -- "$rel" 2>/dev/null || true)" in
        160000\ *) continue ;;
      esac
      # Skip nested repos inside .gitignore directories so git add never fails on them.
      if git check-ignore -q -- "$rel" 2>/dev/null; then
        continue
      fi
      NESTED_HEAD=""
      if [ ! -L "$g" ] && [ -d "$g" ]; then
        rm -rf "${TMP_DIR}/nested-check"
        mkdir -p "${TMP_DIR}/nested-check/refs"
        printf "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n[safe]\n\tdirectory = *\n" > "${TMP_DIR}/nested-check/config"
        if [ -d "${g}/objects" ] && [ ! -L "${g}/objects" ]; then
          ln -s "${g}/objects" "${TMP_DIR}/nested-check/objects"
        else
          mkdir -p "${TMP_DIR}/nested-check/objects"
        fi
        if [ -f "${g}/HEAD" ] && [ ! -L "${g}/HEAD" ]; then
          cp "${g}/HEAD" "${TMP_DIR}/nested-check/HEAD"
        fi
        if [ -f "${g}/packed-refs" ] && [ ! -L "${g}/packed-refs" ]; then
          cp "${g}/packed-refs" "${TMP_DIR}/nested-check/packed-refs"
        fi
        if [ -d "${g}/refs/heads" ] && [ ! -L "${g}/refs/heads" ]; then
          cp -P -R "${g}/refs/heads" "${TMP_DIR}/nested-check/refs/heads"
        fi
        NESTED_HEAD="$(git --git-dir="${TMP_DIR}/nested-check" rev-parse --verify "HEAD^{commit}" 2>/dev/null || true)"
      fi
      if [ -z "$NESTED_HEAD" ]; then
        # Only exclude if HEAD does not track files beneath this path.
        if [ -z "$(git ls-files -- "$rel" 2>/dev/null || true)" ]; then
          printf "%s\n" "$rel" >> "${TMP_DIR}/nested-excludes"
        fi
        printf "work-skipped-nested: %s\n" "$rel" >> "${TMP_DIR}/nested-skipped"
      fi
    done
  ' _ "${WORK_DIR}" "${TMP_DIR}" {} + 2>/dev/null || true

  set -- -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null add -A -- .
  while IFS= read -r rel; do
    [ -n "$rel" ] || continue
    set -- "$@" ":(top,exclude,literal)${rel}"
  done < "${TMP_DIR}/nested-excludes"
  if [ -s "${TMP_DIR}/nested-skipped" ]; then
    SKIPPED_LINES="$(cat "${TMP_DIR}/nested-skipped")
"
  fi
  if [ -s "${TMP_DIR}/nested-dirty" ]; then
    WORK_DIRTY=1
  fi

  git "$@"
  WT_TREE="$(git write-tree)"
  if [ -n "$SKIPPED_LINES" ]; then
    WORK_DIRTY=1
  elif [ -n "$HEAD_SHA" ]; then
    HEAD_TREE="$(git rev-parse --verify "${HEAD_SHA}^{tree}")"
    if [ "$WT_TREE" != "$HEAD_TREE" ]; then
      WORK_DIRTY=1
    fi
  else
    EMPTY_TREE="$(git mktree < /dev/null)"
    if [ "$WT_TREE" != "$EMPTY_TREE" ]; then
      WORK_DIRTY=1
    fi
  fi
fi

MSG="$(printf 'work-branch: %s\nwork-head: %s\nwork-mode: %s\nwork-dirty: %s\n%s' "$BRANCH_NAME" "$HEAD_SHA" "$MODE" "$WORK_DIRTY" "$SKIPPED_LINES")"
export GIT_AUTHOR_NAME=work
export GIT_AUTHOR_EMAIL=work@local
export GIT_AUTHOR_DATE='2000-01-01T00:00:00Z'
export GIT_COMMITTER_NAME=work
export GIT_COMMITTER_EMAIL=work@local
export GIT_COMMITTER_DATE='2000-01-01T00:00:00Z'

if [ -n "$HEAD_SHA" ]; then
  WT_COMMIT="$(printf '%s' "$MSG" | git commit-tree "$WT_TREE" -p "$HEAD_SHA")"
else
  WT_COMMIT="$(printf '%s' "$MSG" | git commit-tree "$WT_TREE")"
fi
git update-ref refs/work-export/worktree "$WT_COMMIT"

# 4. Stream raw bundle bytes to stdout (delta against BASE_COMMIT when possible).
if [ -n "$BASE_COMMIT" ] && git rev-parse --verify "${BASE_COMMIT}^{commit}" >/dev/null 2>&1 && git merge-base --is-ancestor "$BASE_COMMIT" "$WT_COMMIT" 2>/dev/null; then
  git bundle create -q - "^${BASE_COMMIT}" refs/work-export/worktree
else
  git bundle create -q - refs/work-export/worktree
fi
`

type exportedReviewState struct {
	ReviewRepo      string
	Branch          string
	DetachedHead    bool
	HeadCommit      string
	HeadRef         string
	WorktreeRef     string
	WorktreeDiffers bool
	SkippedNested   []string
	cleanupFn       func()
}

func (s exportedReviewState) Cleanup() {
	if s.cleanupFn != nil {
		s.cleanupFn()
	}
}

func cleanExportRelPath(relPath string) (string, error) {
	raw := strings.TrimSpace(relPath)
	if raw == "" || raw == "." {
		return ".", nil
	}
	if strings.ContainsRune(raw, '\x00') || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return "", fmt.Errorf("invalid session repository relative path %q", relPath)
	}
	cleaned := path.Clean(filepath.ToSlash(raw))
	if cleaned == "" || cleaned == "." {
		return ".", nil
	}
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("invalid session repository relative path %q", relPath)
	}
	return cleaned, nil
}

func reviewRepoPath(sessionDir string, repo SessionRepo) string {
	key := repo.ReviewRepoKey
	if strings.TrimSpace(key) == "" {
		key = reviewRepoKeyForRel(repo.RelPath)
	}
	return filepath.Join(sessionDir, "review", key+".git")
}

// ensureReviewRepoReady makes sure the host-private bare review repository
// exists and has repo.BaseCommit seeded when possible without running git fetch
// inside repo.SourcePath.
func ensureReviewRepoReady(ctx context.Context, sessionDir string, repo SessionRepo) (string, error) {
	reviewDir := filepath.Join(sessionDir, "review")
	if err := os.MkdirAll(reviewDir, 0o700); err != nil {
		return "", err
	}
	rPath := reviewRepoPath(sessionDir, repo)
	if _, err := os.Lstat(filepath.Join(rPath, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(rPath, 0o700); mkErr != nil {
			return "", mkErr
		}
		if _, initErr := runGit(ctx, rPath, "init", "--bare", "--quiet"); initErr != nil {
			return "", wrapGitPrepError("init bare review repo", initErr)
		}
	}
	if repo.BaseCommit != "" {
		if _, _, verifyErr := runGitCapture(ctx, rPath, "rev-parse", "--verify", repo.BaseCommit+"^{commit}"); verifyErr != nil {
			if err := validateSourceGitRepo(repo.SourcePath); err == nil {
				srcObjects := filepath.Join(repo.SourcePath, ".git", "objects")
				altPath := filepath.Join(srcObjects, "info", "alternates")
				if _, altErr := os.Lstat(altPath); errors.Is(altErr, os.ErrNotExist) {
					_ = copyGitObjectsOnly(srcObjects, filepath.Join(rPath, "objects"))
				}
				if _, _, postCopyErr := runGitCapture(ctx, rPath, "rev-parse", "--verify", repo.BaseCommit+"^{commit}"); postCopyErr != nil {
					_, _ = runGit(ctx, rPath,
						"-c", "protocol.file.allow=always",
						"fetch", "--no-tags", "--no-recurse-submodules", "--", repo.SourcePath, repo.BaseCommit,
					)
				}
				if _, _, seededErr := runGitCapture(ctx, rPath, "rev-parse", "--verify", repo.BaseCommit+"^{commit}"); seededErr == nil {
					_, _ = runGit(ctx, rPath, "update-ref", "refs/work-base/commit", repo.BaseCommit)
				}
			}
		}
	}
	return rPath, nil
}

func classifyExporterRunError(repoName string, runErr error, rawStderr string) error {
	if runErr == nil {
		return nil
	}
	if _, ok := extractCLIError(runErr); ok {
		return runErr
	}
	errText := sanitizeTerminalText(strings.TrimSpace(rawStderr))
	msg := fmt.Sprintf("export %s: %v", sanitizeTerminalText(repoName), runErr)
	if errText != "" {
		msg = fmt.Sprintf("export %s: %v: %s", sanitizeTerminalText(repoName), runErr, errText)
	}

	isRuntimeFailure := errors.Is(runErr, exec.ErrNotFound)
	var exitErr ExitError
	if errors.As(runErr, &exitErr) && (exitErr.Code == 125 || exitErr.Code == 126 || exitErr.Code == 127) {
		isRuntimeFailure = true
	}
	if !isRuntimeFailure && errText != "" {
		lower := strings.ToLower(errText)
		for _, marker := range []string{
			"cannot connect to the docker daemon",
			"error response from daemon",
			"unable to find image",
			"no such image",
			"docker daemon",
			"apple container system unavailable",
			"container cli not found",
		} {
			if strings.Contains(lower, marker) {
				isRuntimeFailure = true
				break
			}
		}
	}
	if isRuntimeFailure {
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, runErr)
	}
	return newCLIError(ExitPrepFailed, ErrCodePrepFailed, msg, runErr)
}

// exportRepoToReviewRepo runs the airgapped exporter container in full snapshot
// mode against a session repository, imports the resulting bundle into the
// host-private bare review repo under unique per-run refs with
// fetch.fsckObjects=true, and returns the verified state.
func exportRepoToReviewRepo(
	ctx context.Context,
	rt containerRuntime,
	image string,
	sessionDir string,
	repo SessionRepo,
) (exportedReviewState, error) {
	return exportRepoToReviewRepoWithMode(ctx, rt, image, sessionDir, repo, exportModeFull)
}

func exportRepoToReviewRepoWithMode(
	ctx context.Context,
	rt containerRuntime,
	image string,
	sessionDir string,
	repo SessionRepo,
	mode string,
) (exportedReviewState, error) {
	if mode != exportModeFull && mode != exportModeHead {
		return exportedReviewState{}, newCLIError(ExitInternal, ErrCodeInternal, fmt.Sprintf("invalid export mode %q", mode), nil)
	}
	reviewRepo, err := ensureReviewRepoReady(ctx, sessionDir, repo)
	if err != nil {
		return exportedReviewState{}, wrapGitPrepError(fmt.Sprintf("prepare review repo for %s", repo.Name), err)
	}

	workspaceDir := filepath.Join(sessionDir, "workspace")
	wsRoot, err := openRealDirRoot(workspaceDir, "session workspace")
	if err != nil {
		return exportedReviewState{}, wrapGitPrepError(fmt.Sprintf("open session workspace for %s", repo.Name), err)
	}
	defer func() { _ = wsRoot.Close() }()

	exportRel, err := cleanExportRelPath(repo.RelPath)
	if err != nil {
		return exportedReviewState{}, wrapGitPrepError(fmt.Sprintf("validate session repository path for %s", repo.Name), err)
	}

	targetRoot := wsRoot
	if exportRel != "." {
		subRoot, subErr := openRealSubpathRoot(wsRoot, exportRel, "session repository")
		if subErr != nil {
			return exportedReviewState{}, wrapGitPrepError(fmt.Sprintf("validate session repository %s", repo.Name), subErr)
		}
		defer func() { _ = subRoot.Close() }()
		targetRoot = subRoot
	}
	if gitInfo, gitErr := targetRoot.Lstat(".git"); gitErr == nil {
		if gitInfo.Mode()&os.ModeSymlink != 0 {
			return exportedReviewState{}, newCLIError(
				ExitPrepFailed,
				ErrCodePrepFailed,
				fmt.Sprintf("refuse symlinked .git in session repository %s", repo.Name),
				nil,
			)
		}
	}

	// Only pass WORK_BASE_COMMIT for delta bundling when reviewRepo actually has it.
	deltaBase := ""
	if repo.BaseCommit != "" {
		if _, _, verifyErr := runGitCapture(ctx, reviewRepo, "rev-parse", "--verify", repo.BaseCommit+"^{commit}"); verifyErr == nil {
			deltaBase = repo.BaseCommit
		}
	}

	tmpBundle, err := os.CreateTemp(filepath.Join(sessionDir, "review"), ".export-*.bundle")
	if err != nil {
		return exportedReviewState{}, fmt.Errorf("create temp bundle file: %w", err)
	}
	bundlePath := tmpBundle.Name()
	defer func() { _ = os.Remove(bundlePath) }()

	var stderr bytes.Buffer
	ephemeralSpec := containerEphemeralSpec{
		Image:        image,
		User:         containerUserForOS(rt.Name(), runtime.GOOS, os.Getuid(), os.Getgid()),
		Network:      networkNone,
		ReadOnlyRoot: true,
		PidsLimit:    512,
		Mounts: []mountSpec{
			{Source: workspaceDir, Target: "/work", ReadOnly: true},
		},
		Tmpfs: []string{"/tmp:rw,noexec,nosuid,nodev,size=512m"},
		Env: []string{
			"WORK_BASE_COMMIT=" + deltaBase,
			"WORK_EXPORT_REL=" + exportRel,
			"WORK_EXPORT_MODE=" + mode,
			"GIT_NO_REPLACE_OBJECTS=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_ATTR_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
			"LC_ALL=C",
		},
		Command: []string{"/bin/sh", "-c", exporterScript},
	}

	runErr := rt.RunEphemeral(ctx, ephemeralSpec, tmpBundle, &stderr)
	closeErr := tmpBundle.Close()
	if runErr != nil {
		return exportedReviewState{}, classifyExporterRunError(repo.Name, runErr, stderr.String())
	}
	if closeErr != nil {
		return exportedReviewState{}, fmt.Errorf("close bundle %s: %w", bundlePath, closeErr)
	}

	return importBundleIntoReviewRepo(ctx, reviewRepo, bundlePath)
}

func deleteReviewRunRefs(reviewRepo string, refs ...string) {
	cleanupCtx := context.Background()
	for _, ref := range refs {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		_, _, _ = runGitCapture(cleanupCtx, reviewRepo, "update-ref", "-d", ref)
	}
}

// importBundleIntoReviewRepo verifies and imports an exporter bundle into the
// host-private bare review repo under unique per-invocation refs using
// fetch.fsckObjects=true.
func importBundleIntoReviewRepo(ctx context.Context, reviewRepo string, bundlePath string) (exportedReviewState, error) {
	runID, err := randomTempSuffix()
	if err != nil {
		return exportedReviewState{}, err
	}
	runPrefix := "refs/work-export/run-" + runID
	worktreeRef := runPrefix + "/worktree"
	headRef := runPrefix + "/head"

	cleanup := func() {
		deleteReviewRunRefs(reviewRepo, headRef, worktreeRef)
	}

	if _, err := runGit(ctx, reviewRepo,
		"-c", "fetch.fsckObjects=true",
		"-c", "protocol.file.allow=always",
		"fetch", "--no-tags", "--no-recurse-submodules", "--",
		bundlePath, "+"+exporterBundleRef+":"+worktreeRef,
	); err != nil {
		cleanup()
		return exportedReviewState{}, wrapGitPrepError("fsck import bundle into review repo", err)
	}

	msg, err := runGitRaw(ctx, reviewRepo, "log", "-1", "--format=%B", worktreeRef)
	if err != nil {
		cleanup()
		return exportedReviewState{}, wrapGitPrepError("read export metadata", err)
	}
	meta := parseExportCommitMessage(msg)
	headCommit := meta.HeadCommit

	// Confirm headCommit matches the actual parent of the worktree/metadata commit
	// and pin the unique per-run head ref.
	if parent, _, pErr := runGitCapture(ctx, reviewRepo, "rev-parse", "--verify", worktreeRef+"^"); pErr == nil && gitSHAPattern.MatchString(parent) {
		headCommit = parent
	}
	if headCommit != "" {
		if _, err := runGit(ctx, reviewRepo, "update-ref", headRef, headCommit); err != nil {
			cleanup()
			return exportedReviewState{}, wrapGitPrepError("pin review head ref", err)
		}
	}

	return exportedReviewState{
		ReviewRepo:      reviewRepo,
		Branch:          meta.Branch,
		DetachedHead:    meta.Branch == "" && headCommit != "",
		HeadCommit:      headCommit,
		HeadRef:         headRef,
		WorktreeRef:     worktreeRef,
		WorktreeDiffers: meta.WorktreeDiffers || len(meta.SkippedNested) > 0,
		SkippedNested:   meta.SkippedNested,
		cleanupFn:       cleanup,
	}, nil
}

type exportCommitMeta struct {
	Branch          string
	HeadCommit      string
	Mode            string
	WorktreeDiffers bool
	SkippedNested   []string
}

func parseExportCommitMessage(msg string) exportCommitMeta {
	var meta exportCommitMeta
	for _, line := range strings.Split(msg, "\n") {
		switch {
		case strings.HasPrefix(line, "work-branch:"):
			meta.Branch = strings.TrimSpace(strings.TrimPrefix(line, "work-branch:"))
		case strings.HasPrefix(line, "work-head:"):
			meta.HeadCommit = strings.TrimSpace(strings.TrimPrefix(line, "work-head:"))
		case strings.HasPrefix(line, "work-mode:"):
			meta.Mode = strings.TrimSpace(strings.TrimPrefix(line, "work-mode:"))
		case strings.HasPrefix(line, "work-dirty:"):
			val := strings.TrimSpace(strings.TrimPrefix(line, "work-dirty:"))
			meta.WorktreeDiffers = val == "1" || strings.EqualFold(val, "true")
		case strings.HasPrefix(line, "work-skipped-nested:"):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "work-skipped-nested:"))
			if rel != "" {
				meta.SkippedNested = append(meta.SkippedNested, rel)
			}
		}
	}
	sort.Strings(meta.SkippedNested)
	return meta
}

func displayBranchForState(repo SessionRepo, state exportedReviewState) string {
	if state.DetachedHead {
		return "(detached)"
	}
	if state.Branch != "" {
		return state.Branch
	}
	if repo.Branch != "" {
		return repo.Branch
	}
	return "(detached)"
}

func inspectRepoStatusFromReview(ctx context.Context, repo SessionRepo, state exportedReviewState) (repoGitStatus, error) {
	st := repoGitStatus{
		Name:          repo.Name,
		Branch:        displayBranchForState(repo, state),
		DetachedHead:  state.DetachedHead,
		BaseCommit:    repo.BaseCommit,
		HeadCommit:    state.HeadCommit,
		Status:        repoStatusClean,
		ChangedFiles:  []string{},
		SkippedNested: append([]string(nil), state.SkippedNested...),
	}

	if repo.BaseCommit != "" && state.HeadCommit != "" {
		if lrOut, _, lrErr := runGitCapture(ctx, state.ReviewRepo, "rev-list", "--left-right", "--count", repo.BaseCommit+"..."+state.HeadCommit); lrErr == nil {
			if behind, ahead, ok := parseAheadBehindOutput(lrOut); ok {
				st.Behind = behind
				st.Ahead = ahead
			}
		}
	}

	compareBase := state.HeadCommit
	if compareBase == "" {
		compareBase = repo.BaseCommit
	}
	if compareBase != "" && state.WorktreeRef != "" {
		raw, err := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", "--name-status", "-z", compareBase, state.WorktreeRef)
		if err != nil {
			return repoGitStatus{}, wrapGitPrepError(fmt.Sprintf("diff worktree status for %s", repo.Name), err)
		}
		mod, added, del, files := parseNameStatusZ(raw)
		st.Modified = mod
		st.Added = added
		st.Deleted = del
		st.ChangedFiles = files
		st.Dirty = len(files) > 0 || state.WorktreeDiffers || len(state.SkippedNested) > 0
	} else if state.WorktreeDiffers || len(state.SkippedNested) > 0 {
		st.Dirty = true
	}
	if st.Dirty {
		st.Status = repoStatusDirty
	}
	return st, nil
}

func diffRepoFromReview(ctx context.Context, repo SessionRepo, state exportedReviewState, statOnly bool) (repoDiffOutput, error) {
	out := repoDiffOutput{
		Name:            repo.Name,
		Branch:          displayBranchForState(repo, state),
		DetachedHead:    state.DetachedHead,
		BaseCommit:      repo.BaseCommit,
		HeadCommit:      state.HeadCommit,
		WorktreeDiffers: state.WorktreeDiffers,
		SkippedNested:   append([]string(nil), state.SkippedNested...),
	}

	// 1. Committed changes (base..HEAD — exact content `work fetch` imports).
	if repo.BaseCommit != "" && state.HeadCommit != "" {
		headTarget := state.HeadRef
		if headTarget == "" {
			headTarget = state.HeadCommit
		}
		cStat, err := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", "--stat", repo.BaseCommit, headTarget)
		if err != nil {
			return repoDiffOutput{}, wrapGitPrepError(fmt.Sprintf("committed diff --stat for %s", repo.Name), err)
		}
		out.CommittedStat = strings.TrimRight(cStat, "\n")
		if !statOnly {
			cDiff, diffErr := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", repo.BaseCommit, headTarget)
			if diffErr != nil {
				return repoDiffOutput{}, wrapGitPrepError(fmt.Sprintf("committed diff for %s", repo.Name), diffErr)
			}
			out.CommittedDiff = cDiff
		}
	}

	// 2. Uncommitted worktree changes (HEAD..worktree).
	uncommittedBase := state.HeadCommit
	if uncommittedBase == "" {
		uncommittedBase = repo.BaseCommit
	}
	if uncommittedBase != "" && state.WorktreeRef != "" {
		uStat, err := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", "--stat", uncommittedBase, state.WorktreeRef)
		if err != nil {
			return repoDiffOutput{}, wrapGitPrepError(fmt.Sprintf("uncommitted diff --stat for %s", repo.Name), err)
		}
		out.UncommittedStat = strings.TrimRight(uStat, "\n")
		if !statOnly {
			uDiff, diffErr := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", uncommittedBase, state.WorktreeRef)
			if diffErr != nil {
				return repoDiffOutput{}, wrapGitPrepError(fmt.Sprintf("uncommitted diff for %s", repo.Name), diffErr)
			}
			out.UncommittedDiff = uDiff
		}
	}

	if out.UncommittedStat != "" || out.UncommittedDiff != "" || len(out.SkippedNested) > 0 {
		out.WorktreeDiffers = true
	}
	out.Stat = out.CommittedStat
	out.Diff = out.CommittedDiff
	return out, nil
}

// ensureTargetBranchNotCheckedOut verifies via `git worktree list --porcelain -z`
// (and `symbolic-ref --quiet HEAD`) that destBranch is not checked out in the
// main worktree OR any linked worktree of repoPath.
func ensureTargetBranchNotCheckedOut(ctx context.Context, repoPath string, destBranch string) error {
	wantRef := "refs/heads/" + destBranch
	wantLine := "branch " + wantRef

	wtOut, err := runGitRaw(ctx, repoPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return wrapGitPrepError(fmt.Sprintf("list worktrees for %s", repoPath), err)
	}
	for _, entry := range strings.Split(wtOut, "\x00") {
		if entry == wantLine {
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("refuse to fetch into checked-out host branch %q in %s; pass --branch to fetch into another branch", destBranch, repoPath),
				nil,
			)
		}
	}

	if headSym, _, symErr := runGitCapture(ctx, repoPath, "symbolic-ref", "--quiet", "HEAD"); symErr == nil {
		if strings.TrimSpace(headSym) == wantRef {
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("refuse to fetch into checked-out host branch %q in %s; pass --branch to fetch into another branch", destBranch, repoPath),
				nil,
			)
		}
	}
	return nil
}

func createReviewFetchBundle(ctx context.Context, sessionDir string, state exportedReviewState, repo SessionRepo) (string, func(), error) {
	reviewDir := filepath.Join(sessionDir, "review")
	tmpDir, err := os.MkdirTemp(reviewDir, ".fetch-bundle-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp fetch bundle dir: %w", err)
	}
	cleanup := func() {
		_ = removeAllWithRetry(tmpDir)
	}
	bundlePath := filepath.Join(tmpDir, "export.bundle")

	useDelta := false
	if repo.BaseCommit != "" && repo.BaseCommit != state.HeadCommit {
		if _, _, revErr := runGitCapture(ctx, state.ReviewRepo, "rev-parse", "--verify", "--quiet", repo.BaseCommit+"^{commit}"); revErr == nil {
			if _, _, srcErr := runGitCapture(ctx, repo.SourcePath, "rev-parse", "--verify", "--quiet", repo.BaseCommit+"^{commit}"); srcErr == nil {
				if _, _, ancErr := runGitCapture(ctx, state.ReviewRepo, "merge-base", "--is-ancestor", repo.BaseCommit, state.HeadRef); ancErr == nil {
					useDelta = true
				}
			}
		}
	}

	var bundleErr error
	if useDelta {
		_, bundleErr = runGit(ctx, state.ReviewRepo, "bundle", "create", bundlePath, "^"+repo.BaseCommit, state.HeadRef)
	} else {
		_, bundleErr = runGit(ctx, state.ReviewRepo, "bundle", "create", bundlePath, state.HeadRef)
	}
	if bundleErr != nil {
		cleanup()
		return "", nil, wrapGitPrepError(fmt.Sprintf("create fetch bundle for %s", repo.Name), bundleErr)
	}
	return bundlePath, cleanup, nil
}

// fetchReposViaExporter exports and validates ALL selected repositories first
// (using HEAD-only export and pure-plumbing bundle unbundle + merge-base +
// update-ref — ZERO host-side `git fetch` in untrusted source repos), and only
// updates host refs once every selected repository has passed validation.
func fetchReposViaExporter(
	ctx context.Context,
	rt containerRuntime,
	image string,
	sessionDir string,
	repos []SessionRepo,
	targetBranchOverride string,
	force bool,
) ([]fetchRepoResult, error) {
	type preparedFetch struct {
		repo         SessionRepo
		state        exportedReviewState
		destBranch   string
		prevCommit   string
		sourceBranch string
		bundlePath   string
		bundleClean  func()
	}

	prepared := make([]preparedFetch, 0, len(repos))
	defer func() {
		for _, p := range prepared {
			if p.bundleClean != nil {
				p.bundleClean()
			}
			p.state.Cleanup()
		}
	}()

	// Phase 1: Export HEAD and validate every repository with ZERO host writes.
	for _, repo := range repos {
		if err := validateSourceGitRepo(repo.SourcePath); err != nil {
			return nil, wrapGitPrepError(fmt.Sprintf("validate source repository %s", repo.Name), err)
		}
		state, err := exportRepoToReviewRepoWithMode(ctx, rt, image, sessionDir, repo, exportModeHead)
		if err != nil {
			return nil, err
		}
		entry := preparedFetch{
			repo:  repo,
			state: state,
		}
		prepared = append(prepared, entry)
		idx := len(prepared) - 1

		if state.HeadCommit == "" {
			return nil, newCLIError(
				ExitPrepFailed,
				ErrCodePrepFailed,
				fmt.Sprintf("session repository %s has no committed HEAD to fetch", repo.Name),
				nil,
			)
		}
		if state.DetachedHead && strings.TrimSpace(targetBranchOverride) == "" {
			return nil, newCLIError(
				ExitUsage,
				ErrCodeInvalidArgument,
				fmt.Sprintf("session repository %s is on a detached HEAD; pass --branch to specify destination branch", repo.Name),
				nil,
			)
		}

		destBranch := strings.TrimSpace(targetBranchOverride)
		if destBranch == "" {
			destBranch = repo.Branch
		}
		if destBranch == "" {
			destBranch = state.Branch
		}
		if err := validateBranchName(ctx, destBranch); err != nil {
			return nil, err
		}
		if err := ensureTargetBranchNotCheckedOut(ctx, repo.SourcePath, destBranch); err != nil {
			return nil, err
		}

		prevCommit, _, _ := runGitCapture(ctx, repo.SourcePath, "rev-parse", "--verify", "--quiet", "refs/heads/"+destBranch)
		if prevCommit != "" && !force {
			if _, _, inReviewErr := runGitCapture(ctx, state.ReviewRepo, "rev-parse", "--verify", "--quiet", prevCommit+"^{commit}"); inReviewErr == nil {
				if _, _, ancErr := runGitCapture(ctx, state.ReviewRepo, "merge-base", "--is-ancestor", prevCommit, state.HeadCommit); ancErr != nil {
					var exitErr ExitError
					if errors.As(ancErr, &exitErr) && exitErr.Code == 1 {
						return nil, newCLIError(
							ExitConflict,
							ErrCodeConflict,
							fmt.Sprintf("non-fast-forward update for %s (%s); pass --force to overwrite", repo.Name, destBranch),
							ancErr,
						)
					}
					return nil, wrapGitPrepError(fmt.Sprintf("verify ancestry for %s", repo.Name), ancErr)
				}
			}
		}

		bundlePath, bundleClean, err := createReviewFetchBundle(ctx, sessionDir, state, repo)
		if err != nil {
			return nil, err
		}

		sourceBranch := state.Branch
		if sourceBranch == "" {
			sourceBranch = "(detached)"
		}
		prepared[idx].destBranch = destBranch
		prepared[idx].prevCommit = prevCommit
		prepared[idx].sourceBranch = sourceBranch
		prepared[idx].bundlePath = bundlePath
		prepared[idx].bundleClean = bundleClean
	}

	// Phase 2: Pure-plumbing unbundle & authoritative fast-forward verification
	// across all selected repos BEFORE updating ANY host branch ref.
	for _, p := range prepared {
		// Skip unbundling when the host source repo already contains the commit
		// so untouched repos in multi-repo sessions do not accumulate duplicate packs.
		if _, _, haveErr := runGitCapture(ctx, p.repo.SourcePath, "cat-file", "-e", p.state.HeadCommit+"^{commit}"); haveErr != nil {
			if _, err := runGit(ctx, p.repo.SourcePath,
				"-c", "transfer.fsckObjects=true",
				"-c", "fetch.fsckObjects=true",
				"bundle", "unbundle", p.bundlePath,
			); err != nil {
				return nil, wrapGitPrepError(fmt.Sprintf("unbundle %s into %s", p.repo.Name, p.repo.SourcePath), err)
			}
		}
		if p.prevCommit != "" && !force {
			if _, _, ancErr := runGitCapture(ctx, p.repo.SourcePath, "merge-base", "--is-ancestor", p.prevCommit, p.state.HeadCommit); ancErr != nil {
				var exitErr ExitError
				if errors.As(ancErr, &exitErr) && exitErr.Code == 1 {
					return nil, newCLIError(
						ExitConflict,
						ErrCodeConflict,
						fmt.Sprintf("non-fast-forward update for %s (%s); pass --force to overwrite", p.repo.Name, p.destBranch),
						ancErr,
					)
				}
				return nil, wrapGitPrepError(fmt.Sprintf("verify fast-forward for %s (%s)", p.repo.Name, p.destBranch), ancErr)
			}
		}
	}

	// Phase 3: Atomically advance/create each host ref via compare-and-swap update-ref.
	results := make([]fetchRepoResult, 0, len(prepared))
	for _, p := range prepared {
		expectedOld := p.prevCommit
		if expectedOld == "" {
			expectedOld = strings.Repeat("0", len(p.state.HeadCommit))
		}
		if _, stderr, err := runGitCapture(ctx, p.repo.SourcePath,
			"update-ref", "--no-deref", "refs/heads/"+p.destBranch, p.state.HeadCommit, expectedOld,
		); err != nil {
			lower := strings.ToLower(stderr)
			if strings.Contains(lower, "cannot lock ref") || strings.Contains(lower, "but expected") {
				return nil, newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("concurrent ref update conflict for %s (%s): %s", p.repo.Name, p.destBranch, sanitizeTerminalText(stderr)),
					err,
				)
			}
			return nil, wrapGitPrepError(fmt.Sprintf("update ref refs/heads/%s in %s", p.destBranch, p.repo.SourcePath), formatGitErr([]string{"update-ref"}, err, stderr))
		}
		results = append(results, fetchRepoResult{
			Name:            p.repo.Name,
			SourcePath:      p.repo.SourcePath,
			SourceBranch:    p.sourceBranch,
			TargetBranch:    p.destBranch,
			PreviousCommit:  p.prevCommit,
			Commit:          p.state.HeadCommit,
			Updated:         p.prevCommit != p.state.HeadCommit,
			WorktreeDiffers: p.state.WorktreeDiffers,
		})
	}
	return results, nil
}

func validateBranchName(ctx context.Context, branch string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "branch name must not be empty", nil)
	}
	if trimmed == "@" || trimmed == "HEAD" || strings.HasPrefix(trimmed, "@{") || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, ": \t\r\n\x00") {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid branch name %q", branch), nil)
	}
	if _, err := runGit(ctx, "", "check-ref-format", "--branch", trimmed); err != nil {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid branch name %q: %v", branch, err), err)
	}
	if _, err := runGit(ctx, "", "check-ref-format", "refs/heads/"+trimmed); err != nil {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid branch name %q: %v", branch, err), err)
	}
	return nil
}

func parseAheadBehindOutput(out string) (behind int, ahead int, ok bool) {
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0, false
	}
	b, err1 := strconv.Atoi(fields[0])
	a, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return b, a, true
}

func parseNameStatusZ(raw string) (modified, added, deleted int, files []string) {
	files = []string{}
	if raw == "" {
		return 0, 0, 0, files
	}
	parts := strings.Split(raw, "\x00")
	seen := make(map[string]struct{})
	addFile := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		files = append(files, p)
	}
	for i := 0; i < len(parts); i++ {
		status := parts[i]
		if status == "" {
			continue
		}
		switch status[0] {
		case 'R', 'C':
			if i+2 < len(parts) {
				modified++
				addFile(parts[i+2])
				i += 2
			}
		case 'A':
			if i+1 < len(parts) {
				added++
				addFile(parts[i+1])
				i++
			}
		case 'D':
			if i+1 < len(parts) {
				deleted++
				addFile(parts[i+1])
				i++
			}
		default:
			if i+1 < len(parts) {
				modified++
				addFile(parts[i+1])
				i++
			}
		}
	}
	sort.Strings(files)
	return modified, added, deleted, files
}
