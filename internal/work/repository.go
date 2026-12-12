package work

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	sessionStatusStarting = "starting"
	sessionStatusRunning  = "running"
	sessionStatusStopped  = "stopped"
)

var skippedWorkspaceDirs = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	".venv":        {},
	"venv":         {},
	"dist":         {},
	"build":        {},
	"target":       {},
	"vendor":       {},
	".cache":       {},
	"tmp":          {},
	".tmp":         {},
	".DS_Store":    {},
}

func gitArgsNoHooks(args ...string) []string {
	out := make([]string, 0, len(args)+2)
	out = append(out, "-c", "core.hooksPath=/dev/null")
	out = append(out, args...)
	return out
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "git", dir, gitArgsNoHooks(args...)...)
	if err != nil {
		if stderr != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, stderr)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return stdout, nil
}

// runGitRaw executes git with host hooks disabled and returns stdout untouched
// (preserving leading whitespace and NUL bytes needed by porcelain/diff parsers).
func runGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", gitArgsNoHooks(args...), processOptions{
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, errText)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return stdout.String(), nil
}

func gitTopLevel(ctx context.Context, dir string) (string, bool, error) {
	stdout, stderr, err := runProcessCapture(ctx, "git", dir, gitArgsNoHooks("rev-parse", "--show-toplevel")...)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not a git repository") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("detect git repository for %s: %w: %s", dir, err, stderr)
	}
	absRoot, err := filepath.Abs(strings.TrimSpace(stdout))
	if err != nil {
		return "", false, fmt.Errorf("resolve git root %s: %w", stdout, err)
	}
	canonical, err := evalSymlinksOrAbs(absRoot)
	if err != nil {
		return "", false, err
	}
	return canonical, true, nil
}

func gitCommonDir(ctx context.Context, repoPath string) (string, error) {
	out, err := runGit(ctx, repoPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git common dir for %s: %w", repoPath, err)
	}
	return evalSymlinksOrAbs(strings.TrimSpace(out))
}

func gitBranchExists(ctx context.Context, repoPath string, branch string) bool {
	_, _, err := runProcessCapture(ctx, "git", repoPath, gitArgsNoHooks("show-ref", "--verify", "--quiet", "refs/heads/"+branch)...)
	return err == nil
}

func gitResolveCommit(ctx context.Context, repoPath string, ref string) (string, error) {
	target := strings.TrimSpace(ref)
	if target == "" {
		target = "HEAD"
	}
	out, err := runGit(ctx, repoPath, "rev-parse", "--verify", target+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q in %s: %w", target, repoPath, err)
	}
	return strings.TrimSpace(out), nil
}

func createLinkedWorktree(ctx context.Context, repoName string, sourceRepo string, worktreePath string, branch string, baseRef string) (attachedRepo, error) {
	canonicalSource, err := evalSymlinksOrAbs(sourceRepo)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("resolve source repo %s: %w", sourceRepo, err)
	}
	gitDir, err := gitCommonDir(ctx, canonicalSource)
	if err != nil {
		return attachedRepo{}, err
	}
	parentDir := filepath.Dir(worktreePath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return attachedRepo{}, fmt.Errorf("create worktree parent %s: %w", parentDir, err)
	}
	canonicalParent, err := evalSymlinksOrAbs(parentDir)
	if err != nil {
		return attachedRepo{}, err
	}
	canonicalWorktree := filepath.Join(canonicalParent, filepath.Base(worktreePath))

	var baseCommit string
	var args []string
	if gitBranchExists(ctx, canonicalSource, branch) {
		if strings.TrimSpace(baseRef) != "" {
			baseCommit, err = gitResolveCommit(ctx, canonicalSource, baseRef)
		} else {
			baseCommit, err = gitResolveCommit(ctx, canonicalSource, "refs/heads/"+branch)
		}
		if err != nil {
			return attachedRepo{}, err
		}
		args = []string{"worktree", "add", "--lock", "--reason", "managed by work", canonicalWorktree, branch}
	} else {
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, baseRef)
		if err != nil {
			return attachedRepo{}, err
		}
		args = []string{"worktree", "add", "--lock", "--reason", "managed by work", "-b", branch, canonicalWorktree, baseCommit}
	}
	if _, err := runGit(ctx, canonicalSource, args...); err != nil {
		return attachedRepo{}, fmt.Errorf("create git worktree for %s at %s: %w", canonicalSource, canonicalWorktree, err)
	}
	return attachedRepo{
		Name:         repoName,
		SourcePath:   canonicalSource,
		WorktreePath: canonicalWorktree,
		Branch:       branch,
		BaseCommit:   baseCommit,
		GitDir:       gitDir,
	}, nil
}

func removeLinkedWorktree(ctx context.Context, sourceRepo string, worktreePath string) error {
	if strings.TrimSpace(sourceRepo) == "" || strings.TrimSpace(worktreePath) == "" {
		return nil
	}
	if _, err := os.Stat(sourceRepo); errors.Is(err, os.ErrNotExist) {
		return os.RemoveAll(worktreePath)
	}
	// Unlock first so locked worktrees ("managed by work") can be removed cleanly.
	_, _ = runGit(ctx, sourceRepo, "worktree", "unlock", worktreePath)
	_, err := runGit(ctx, sourceRepo, "worktree", "remove", "--force", worktreePath)
	if err == nil {
		return nil
	}
	removeErr := os.RemoveAll(worktreePath)
	_, pruneErr := runGit(ctx, sourceRepo, "worktree", "prune")
	if removeErr == nil && pruneErr == nil {
		return nil
	}
	return errors.Join(err, removeErr, pruneErr)
}

type repoGitStatus struct {
	Name         string   `json:"name"`
	Branch       string   `json:"branch"`
	BaseCommit   string   `json:"base_commit,omitempty"`
	HeadCommit   string   `json:"head_commit,omitempty"`
	Dirty        bool     `json:"dirty"`
	Staged       int      `json:"staged"`
	Unstaged     int      `json:"unstaged"`
	Untracked    int      `json:"untracked"`
	Ahead        int      `json:"ahead"`
	Behind       int      `json:"behind"`
	ChangedFiles []string `json:"changed_files"`
}

func inspectRepoGitStatus(ctx context.Context, repo attachedRepo, fallbackBase string) (repoGitStatus, error) {
	status := repoGitStatus{
		Name:         repo.Name,
		Branch:       repo.Branch,
		BaseCommit:   repo.BaseCommit,
		ChangedFiles: []string{},
	}
	if status.BaseCommit == "" {
		status.BaseCommit = fallbackBase
	}
	if _, err := os.Stat(repo.WorktreePath); err != nil {
		return status, err
	}

	if branchOut, err := runGit(ctx, repo.WorktreePath, "branch", "--show-current"); err == nil && branchOut != "" {
		status.Branch = branchOut
	}
	if headOut, err := runGit(ctx, repo.WorktreePath, "rev-parse", "HEAD"); err == nil {
		status.HeadCommit = strings.TrimSpace(headOut)
	}

	porcelain, err := runGitRaw(ctx, repo.WorktreePath, "status", "--porcelain=v1", "-z")
	if err != nil {
		return status, err
	}
	staged, unstaged, untracked, changed := parsePorcelainZ(porcelain)
	status.Staged = staged
	status.Unstaged = unstaged
	status.Untracked = untracked
	status.Dirty = staged > 0 || unstaged > 0 || untracked > 0
	status.ChangedFiles = changed

	// Compute ahead/behind relative to upstream if configured, else relative to base commit.
	behind, ahead, hasCounts := gitAheadBehind(ctx, repo.WorktreePath, "@{u}")
	if !hasCounts {
		compareBase := status.BaseCommit
		if compareBase == "" && strings.TrimSpace(repo.SourcePath) != "" {
			if srcHead, headErr := gitResolveCommit(ctx, repo.SourcePath, "HEAD"); headErr == nil {
				compareBase = srcHead
			}
		}
		if compareBase != "" {
			behind, ahead, _ = gitAheadBehind(ctx, repo.WorktreePath, compareBase)
		}
	}
	status.Ahead = ahead
	status.Behind = behind
	return status, nil
}

func parsePorcelainZ(raw string) (staged, unstaged, untracked int, changedFiles []string) {
	changedFiles = []string{}
	if raw == "" {
		return 0, 0, 0, changedFiles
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
		changedFiles = append(changedFiles, p)
	}

	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		x := entry[0]
		y := entry[1]
		filePath := entry[3:]
		if x == '?' && y == '?' {
			untracked++
			addFile(filePath)
			continue
		}
		if x != ' ' && x != '?' {
			staged++
		}
		if y != ' ' && y != '?' {
			unstaged++
		}
		addFile(filePath)
		// Rename/copy entries carry an extra NUL-terminated original path right after.
		if x == 'R' || x == 'C' {
			i++
		}
	}
	sort.Strings(changedFiles)
	return staged, unstaged, untracked, changedFiles
}

func gitAheadBehind(ctx context.Context, repoPath string, ref string) (behind int, ahead int, ok bool) {
	out, err := runGit(ctx, repoPath, "rev-list", "--left-right", "--count", ref+"...HEAD")
	if err != nil {
		return 0, 0, false
	}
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

type repoDiffOutput struct {
	Branch     string `json:"branch"`
	BaseCommit string `json:"base_commit,omitempty"`
	Diff       string `json:"diff,omitempty"`
	Stat       string `json:"stat,omitempty"`
}

func computeRepoGitDiff(ctx context.Context, repo attachedRepo, fallbackBase string, statOnly bool) (repoDiffOutput, error) {
	out := repoDiffOutput{
		Branch:     repo.Branch,
		BaseCommit: repo.BaseCommit,
	}
	if out.BaseCommit == "" {
		out.BaseCommit = fallbackBase
	}
	if branchOut, err := runGit(ctx, repo.WorktreePath, "branch", "--show-current"); err == nil && branchOut != "" {
		out.Branch = branchOut
	}
	diffBase := out.BaseCommit
	if diffBase == "" {
		diffBase = "HEAD"
	}

	statOut, err := runGitRaw(ctx, repo.WorktreePath, "diff", "--stat", diffBase)
	if err != nil {
		return out, fmt.Errorf("git diff --stat for %s: %w", repo.Name, err)
	}
	out.Stat = statOut

	if !statOnly {
		diffOut, err := runGitRaw(ctx, repo.WorktreePath, "diff", diffBase)
		if err != nil {
			return out, fmt.Errorf("git diff for %s: %w", repo.Name, err)
		}
		out.Diff = diffOut
	}
	return out, nil
}

func deleteLocalGitBranch(ctx context.Context, sourceRepo string, branch string, force bool) error {
	if strings.TrimSpace(sourceRepo) == "" || strings.TrimSpace(branch) == "" {
		return nil
	}
	if _, err := os.Stat(sourceRepo); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !gitBranchExists(ctx, sourceRepo, branch) {
		return nil
	}
	flag := "-d"
	if force {
		flag = "-D"
	}
	_, err := runGit(ctx, sourceRepo, "branch", flag, branch)
	return err
}

func isGitRepoDir(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func discoverChildGitRepos(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read workspace directory %s: %w", root, err)
	}
	var repos []string
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		childPath := filepath.Join(root, name)
		if isGitRepoDir(childPath) {
			repos = append(repos, name)
			continue
		}
		// Also check one level deeper for grouped repo directories (e.g. apps/web).
		if name == ".pi" || strings.HasPrefix(name, ".") {
			continue
		}
		subEntries, subErr := os.ReadDir(childPath)
		if subErr != nil {
			continue
		}
		for _, sub := range subEntries {
			subName := sub.Name()
			if _, skip := skippedWorkspaceDirs[subName]; skip {
				continue
			}
			if sub.Type()&os.ModeSymlink != 0 || !sub.IsDir() {
				continue
			}
			subPath := filepath.Join(childPath, subName)
			if isGitRepoDir(subPath) {
				repos = append(repos, filepath.ToSlash(filepath.Join(name, subName)))
			}
		}
	}
	sort.Strings(repos)
	return repos, nil
}

func createSessionDirectories(stateRoot, projectKey, id string) (string, string, string, string, error) {
	projectRoot := filepath.Join(stateRoot, projectKey)
	if err := os.MkdirAll(projectRoot, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("create project state directory %s: %w", projectRoot, err)
	}
	if err := ensurePrivateDir(projectRoot, "project state directory"); err != nil {
		return "", "", "", "", err
	}
	sessionRoot := filepath.Join(projectRoot, id)
	if err := os.Mkdir(sessionRoot, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("create session directory %s: %w", sessionRoot, err)
	}
	if err := ensurePrivateDir(sessionRoot, "session directory"); err != nil {
		return "", "", "", "", removeSessionRootOnError(sessionRoot, err)
	}
	workspacePath := filepath.Join(sessionRoot, "workspace")
	homePath := filepath.Join(sessionRoot, "home")
	logsPath := filepath.Join(sessionRoot, "logs")
	for _, dir := range []struct {
		path  string
		label string
	}{
		{path: homePath, label: "session home directory"},
		{path: logsPath, label: "session logs directory"},
	} {
		if err := os.Mkdir(dir.path, 0o700); err != nil {
			return "", "", "", "", removeSessionRootOnError(sessionRoot, fmt.Errorf("create %s %s: %w", dir.label, dir.path, err))
		}
		if err := ensurePrivateDir(dir.path, dir.label); err != nil {
			return "", "", "", "", removeSessionRootOnError(sessionRoot, err)
		}
	}
	return sessionRoot, workspacePath, homePath, logsPath, nil
}

func removeSessionRootOnError(sessionRoot string, cause error) error {
	if removeErr := os.RemoveAll(sessionRoot); removeErr != nil {
		return errors.Join(cause, fmt.Errorf("remove incomplete session directory %s: %w", sessionRoot, removeErr))
	}
	return cause
}

func projectKeyForPath(path string) string {
	cleaned := filepath.Clean(path)
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, `\`) {
		cleaned = cleaned[1:]
	}
	replacer := strings.NewReplacer("/", "-", `\`, "-", ":", "-")
	return "--" + replacer.Replace(cleaned) + "--"
}

func slugifyName(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlphaNum {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "session"
	}
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	return slug
}

func defaultWorkBranch(name string, sessionID string) string {
	shortID := sessionID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	return "work/" + slugifyName(name) + "-" + shortID
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func evalSymlinksOrAbs(path string) (string, error) {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return absPath, nil
		}
		return absPath, nil
	}
	return resolved, nil
}
