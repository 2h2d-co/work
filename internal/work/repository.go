package work

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "git", dir, args...)
	if err != nil {
		if stderr != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, stderr)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return stdout, nil
}

func gitTopLevel(ctx context.Context, dir string) (string, bool, error) {
	stdout, stderr, err := runProcessCapture(ctx, "git", dir, "rev-parse", "--show-toplevel")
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
	_, _, err := runProcessCapture(ctx, "git", repoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func createLinkedWorktree(ctx context.Context, repoName string, sourceRepo string, worktreePath string, branch string) (attachedRepo, error) {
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

	var args []string
	if gitBranchExists(ctx, canonicalSource, branch) {
		args = []string{"worktree", "add", canonicalWorktree, branch}
	} else {
		args = []string{"worktree", "add", "-b", branch, canonicalWorktree, "HEAD"}
	}
	if _, err := runGit(ctx, canonicalSource, args...); err != nil {
		return attachedRepo{}, fmt.Errorf("create git worktree for %s at %s: %w", canonicalSource, canonicalWorktree, err)
	}
	return attachedRepo{
		Name:         repoName,
		SourcePath:   canonicalSource,
		WorktreePath: canonicalWorktree,
		Branch:       branch,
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
