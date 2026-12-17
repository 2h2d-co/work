package work

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	repoStatusClean   = "clean"
	repoStatusDirty   = "dirty"
	repoStatusUnknown = "unknown"

	reviewWorktreeRef = "refs/work-export/worktree"
	reviewHeadRef     = "refs/work-export/head"
)

type repoGitStatus struct {
	Name            string   `json:"name"`
	Branch          string   `json:"branch"`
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
	InspectionError string   `json:"inspection_error,omitempty"`
}

type repoDiffOutput struct {
	Name       string `json:"name"`
	Branch     string `json:"branch"`
	BaseCommit string `json:"base_commit,omitempty"`
	HeadCommit string `json:"head_commit,omitempty"`
	Diff       string `json:"diff,omitempty"`
	Stat       string `json:"stat,omitempty"`
}

type fetchRepoResult struct {
	Name           string `json:"name"`
	SourcePath     string `json:"source_path"`
	SourceBranch   string `json:"source_branch"`
	TargetBranch   string `json:"target_branch"`
	PreviousCommit string `json:"previous_commit,omitempty"`
	Commit         string `json:"commit"`
	Updated        bool   `json:"updated"`
}

// exporterScript runs inside an airgapped, read-only container with /work
// mounted :ro and /tmp on tmpfs. It NEVER trusts /work/.git/config,
// /work/.git/index, /work/.git/info/exclude, or /work/.git/refs/replace.
// It outputs pure raw `git bundle` bytes to stdout containing
// refs/work-export/worktree (whose parent is the session's true committed HEAD
// and whose tree is the exact on-disk /work filesystem).
const exporterScript = `set -eu
WORK_DIR="${WORK_EXPORT_DIR:-/work}"
TMP_DIR="${WORK_EXPORT_TMP:-/tmp}"
BASE_COMMIT="${WORK_BASE_COMMIT:-}"
export GIT_NO_REPLACE_OBJECTS=1
export GIT_CONFIG_NOSYSTEM=1
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_ATTR_NOSYSTEM=1
export GIT_TERMINAL_PROMPT=0
export LC_ALL=C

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
  cp -R "${WORK_DIR}/.git/refs/heads" "${TMP_DIR}/safe-src/refs/heads"
fi

HEAD_SHA="$(git --git-dir="${TMP_DIR}/safe-src" rev-parse --verify 'HEAD^{commit}' 2>/dev/null || true)"
BRANCH_NAME="$(git --git-dir="${TMP_DIR}/safe-src" symbolic-ref --short -q HEAD 2>/dev/null || true)"

# 2. Initialize a brand-new export repo and import committed HEAD (if any).
git init -q --bare "${TMP_DIR}/export.git"
printf '[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tautocrlf = false\n\tsafecrlf = false\n\tattributesFile = /dev/null\n\texcludesFile = /dev/null\n[safe]\n\tdirectory = %s\n' "${WORK_DIR}" > "${TMP_DIR}/export.git/config"
: > "${TMP_DIR}/export.git/info/exclude"

if [ -n "$HEAD_SHA" ]; then
  git --git-dir="${TMP_DIR}/export.git" -c protocol.file.allow=always fetch -q --no-tags "${TMP_DIR}/safe-src" "$HEAD_SHA"
fi

# 3. Build an independent worktree snapshot using a fresh index ($TMP_DIR/wt.idx),
#    immune to assume-unchanged, skip-worktree, clean filters, and info/exclude.
export GIT_DIR="${TMP_DIR}/export.git"
export GIT_WORK_TREE="${WORK_DIR}"
export GIT_INDEX_FILE="${TMP_DIR}/wt.idx"
if [ -n "$HEAD_SHA" ]; then
  git read-tree "$HEAD_SHA"
fi
git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null add -A
WT_TREE="$(git write-tree)"

MSG="$(printf 'work-branch: %s\nwork-head: %s\n' "$BRANCH_NAME" "$HEAD_SHA")"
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
	ReviewRepo string
	Branch     string
	HeadCommit string
}

func sessionRepoHostPath(sessionDir string, repo SessionRepo) string {
	ws := filepath.Join(sessionDir, "workspace")
	if repo.RelPath == "" || repo.RelPath == "." {
		return ws
	}
	return filepath.Join(ws, filepath.FromSlash(repo.RelPath))
}

func reviewRepoPath(sessionDir string, repo SessionRepo) string {
	key := repo.ReviewRepoKey
	if strings.TrimSpace(key) == "" {
		key = reviewRepoKeyForRel(repo.RelPath)
	}
	return filepath.Join(sessionDir, "review", key+".git")
}

// ensureReviewRepoReady makes sure the host-private bare review repository
// exists and has repo.BaseCommit seeded from repo.SourcePath if missing.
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
			return "", initErr
		}
	}
	if repo.BaseCommit != "" {
		if _, _, verifyErr := runGitCapture(ctx, rPath, "rev-parse", "--verify", repo.BaseCommit+"^{commit}"); verifyErr != nil {
			if err := validateSourceGitRepo(repo.SourcePath); err == nil {
				_, _ = runGit(ctx, rPath,
					"-c", "protocol.file.allow=always",
					"fetch", "--no-tags", "--no-recurse-submodules", "--", repo.SourcePath, repo.BaseCommit,
				)
				_, _ = runGit(ctx, rPath, "update-ref", "refs/work-base/commit", repo.BaseCommit)
			}
		}
	}
	return rPath, nil
}

// exportRepoToReviewRepo runs the airgapped exporter container against a
// session repository, imports the resulting bundle into the host-private bare
// review repo with fetch.fsckObjects=true, and returns the verified state.
func exportRepoToReviewRepo(
	ctx context.Context,
	rt containerRuntime,
	image string,
	sessionDir string,
	repo SessionRepo,
) (exportedReviewState, error) {
	reviewRepo, err := ensureReviewRepoReady(ctx, sessionDir, repo)
	if err != nil {
		return exportedReviewState{}, fmt.Errorf("prepare review repo for %s: %w", repo.Name, err)
	}
	repoPath := sessionRepoHostPath(sessionDir, repo)
	if _, err := os.Lstat(repoPath); err != nil {
		return exportedReviewState{}, fmt.Errorf("session repository %s missing at %s: %w", repo.Name, repoPath, err)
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
		Network:      networkNone,
		ReadOnlyRoot: true,
		PidsLimit:    512,
		Mounts: []mountSpec{
			{Source: repoPath, Target: "/work", ReadOnly: true},
		},
		Tmpfs: []string{"/tmp:rw,noexec,nosuid,nodev,size=512m"},
		Env: []string{
			"WORK_BASE_COMMIT=" + repo.BaseCommit,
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
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return exportedReviewState{}, fmt.Errorf("export %s: %w: %s", repo.Name, runErr, errText)
		}
		return exportedReviewState{}, fmt.Errorf("export %s: %w", repo.Name, runErr)
	}
	if closeErr != nil {
		return exportedReviewState{}, fmt.Errorf("close bundle %s: %w", bundlePath, closeErr)
	}

	return importBundleIntoReviewRepo(ctx, reviewRepo, bundlePath)
}

// importBundleIntoReviewRepo verifies and imports an exporter bundle into the
// host-private bare review repo using fetch.fsckObjects=true.
func importBundleIntoReviewRepo(ctx context.Context, reviewRepo string, bundlePath string) (exportedReviewState, error) {
	if _, err := runGit(ctx, reviewRepo,
		"-c", "fetch.fsckObjects=true",
		"-c", "protocol.file.allow=always",
		"fetch", "--no-tags", "--no-recurse-submodules", "--",
		bundlePath, "+"+reviewWorktreeRef+":"+reviewWorktreeRef,
	); err != nil {
		return exportedReviewState{}, fmt.Errorf("fsck import bundle into review repo: %w", err)
	}

	msg, err := runGitRaw(ctx, reviewRepo, "log", "-1", "--format=%B", reviewWorktreeRef)
	if err != nil {
		return exportedReviewState{}, fmt.Errorf("read export metadata: %w", err)
	}
	branch, headCommit := parseExportCommitMessage(msg)

	// Confirm headCommit matches the actual parent of the worktree snapshot commit
	// and pin refs/work-export/head so host fetch never relies on unadvertised SHAs.
	if parent, _, pErr := runGitCapture(ctx, reviewRepo, "rev-parse", "--verify", reviewWorktreeRef+"^"); pErr == nil && gitSHAPattern.MatchString(parent) {
		headCommit = parent
	}
	if headCommit != "" {
		if _, err := runGit(ctx, reviewRepo, "update-ref", reviewHeadRef, headCommit); err != nil {
			return exportedReviewState{}, fmt.Errorf("pin review head ref: %w", err)
		}
	}

	return exportedReviewState{
		ReviewRepo: reviewRepo,
		Branch:     branch,
		HeadCommit: headCommit,
	}, nil
}

func parseExportCommitMessage(msg string) (branch string, headCommit string) {
	for _, line := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(line, "work-branch:"); ok {
			branch = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "work-head:"); ok {
			headCommit = strings.TrimSpace(v)
		}
	}
	return branch, headCommit
}

func inspectRepoStatusFromReview(ctx context.Context, repo SessionRepo, state exportedReviewState) (repoGitStatus, error) {
	branch := state.Branch
	if branch == "" {
		branch = repo.Branch
	}
	st := repoGitStatus{
		Name:         repo.Name,
		Branch:       branch,
		BaseCommit:   repo.BaseCommit,
		HeadCommit:   state.HeadCommit,
		Status:       repoStatusClean,
		ChangedFiles: []string{},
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
	if compareBase != "" {
		raw, err := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", "--name-status", "-z", compareBase, reviewWorktreeRef)
		if err != nil {
			return repoGitStatus{}, fmt.Errorf("diff worktree status for %s: %w", repo.Name, err)
		}
		mod, added, del, files := parseNameStatusZ(raw)
		st.Modified = mod
		st.Added = added
		st.Deleted = del
		st.ChangedFiles = files
		st.Dirty = len(files) > 0
	}
	if st.Dirty {
		st.Status = repoStatusDirty
	}
	return st, nil
}

func diffRepoFromReview(ctx context.Context, repo SessionRepo, state exportedReviewState, statOnly bool) (repoDiffOutput, error) {
	branch := state.Branch
	if branch == "" {
		branch = repo.Branch
	}
	out := repoDiffOutput{
		Name:       repo.Name,
		Branch:     branch,
		BaseCommit: repo.BaseCommit,
		HeadCommit: state.HeadCommit,
	}
	compareBase := repo.BaseCommit
	if compareBase == "" {
		compareBase = state.HeadCommit
	}
	if compareBase == "" {
		return out, nil
	}
	statOut, err := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", "--stat", compareBase, reviewWorktreeRef)
	if err != nil {
		return repoDiffOutput{}, fmt.Errorf("diff --stat for %s: %w", repo.Name, err)
	}
	out.Stat = strings.TrimRight(statOut, "\n")
	if !statOnly {
		diffOut, diffErr := runGitRaw(ctx, state.ReviewRepo, "diff", "--no-ext-diff", "--no-textconv", compareBase, reviewWorktreeRef)
		if diffErr != nil {
			return repoDiffOutput{}, fmt.Errorf("diff for %s: %w", repo.Name, diffErr)
		}
		out.Diff = diffOut
	}
	return out, nil
}

// fetchRepoViaExporter exports the session repo through the airgapped exporter,
// verifies objects with fetch.fsckObjects=true into the host review repo, and
// fetches the verified commit into repo.SourcePath under a validated branch.
func fetchRepoViaExporter(
	ctx context.Context,
	rt containerRuntime,
	image string,
	sessionDir string,
	repo SessionRepo,
	targetBranchOverride string,
	force bool,
) (fetchRepoResult, error) {
	if err := validateSourceGitRepo(repo.SourcePath); err != nil {
		return fetchRepoResult{}, err
	}
	state, err := exportRepoToReviewRepo(ctx, rt, image, sessionDir, repo)
	if err != nil {
		return fetchRepoResult{}, err
	}
	if state.HeadCommit == "" {
		return fetchRepoResult{}, fmt.Errorf("session repository %s has no committed HEAD to fetch", repo.Name)
	}
	if state.Branch == "" && strings.TrimSpace(targetBranchOverride) == "" {
		return fetchRepoResult{}, newCLIError(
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
		return fetchRepoResult{}, err
	}

	// Refuse overwriting a branch currently checked out in the host repository.
	if headSym, _, symErr := runGitCapture(ctx, repo.SourcePath, "symbolic-ref", "--quiet", "HEAD"); symErr == nil {
		if strings.TrimSpace(headSym) == "refs/heads/"+destBranch {
			return fetchRepoResult{}, newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("refuse to fetch into checked-out host branch %q in %s; pass --branch to fetch into another branch", destBranch, repo.SourcePath),
				nil,
			)
		}
	}

	prevCommit, _, _ := runGitCapture(ctx, repo.SourcePath, "rev-parse", "--verify", "refs/heads/"+destBranch)

	refspec := reviewHeadRef + ":refs/heads/" + destBranch
	if force {
		refspec = "+" + refspec
	}
	if _, err := runGit(ctx, repo.SourcePath,
		"-c", "fetch.fsckObjects=true",
		"-c", "protocol.file.allow=always",
		"fetch", "--no-tags", "--no-recurse-submodules", "--",
		state.ReviewRepo, refspec,
	); err != nil {
		if !force && strings.Contains(strings.ToLower(err.Error()), "non-fast-forward") {
			return fetchRepoResult{}, newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("non-fast-forward update for %s (%s); pass --force to overwrite: %v", repo.Name, destBranch, err),
				err,
			)
		}
		return fetchRepoResult{}, fmt.Errorf("fetch %s into %s (%s): %w", repo.Name, repo.SourcePath, destBranch, err)
	}

	sourceBranch := state.Branch
	if sourceBranch == "" {
		sourceBranch = "(detached)"
	}
	return fetchRepoResult{
		Name:           repo.Name,
		SourcePath:     repo.SourcePath,
		SourceBranch:   sourceBranch,
		TargetBranch:   destBranch,
		PreviousCommit: prevCommit,
		Commit:         state.HeadCommit,
		Updated:        prevCommit != state.HeadCommit,
	}, nil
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
