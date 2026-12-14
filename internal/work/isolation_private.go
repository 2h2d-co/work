package work

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const rollbackCleanupTimeout = 15 * time.Second

const (
	isolationWorktree = "worktree"
	isolationPrivate  = "private"
)

var privateGitSkippedTopEntries = map[string]struct{}{
	"worktrees":        {},
	"hooks":            {},
	"index":            {},
	"index.lock":       {},
	"HEAD.lock":        {},
	"config.lock":      {},
	"commondir":        {},
	"gitdir":           {},
	"config.worktree":  {},
	"MERGE_HEAD":       {},
	"MERGE_MSG":        {},
	"MERGE_MODE":       {},
	"CHERRY_PICK_HEAD": {},
	"REBASE_HEAD":      {},
	"REVERT_HEAD":      {},
	"ORIG_HEAD":        {},
	"FETCH_HEAD":       {},
	"rebase-merge":     {},
	"rebase-apply":     {},
}

func validateIsolationMode(field string, mode string, allowEmpty bool) error {
	trimmed := strings.TrimSpace(mode)
	if trimmed == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%s is required", field)
	}
	switch trimmed {
	case isolationWorktree, isolationPrivate:
		return nil
	default:
		return fmt.Errorf("unsupported %s %q; expected worktree or private", field, trimmed)
	}
}

func effectiveSessionIsolationMode(session sessionRecord) string {
	trimmed := strings.TrimSpace(session.IsolationMode)
	if trimmed == "" {
		return isolationWorktree
	}
	return trimmed
}

func isPrivateIsolationSession(session sessionRecord) bool {
	return effectiveSessionIsolationMode(session) == isolationPrivate
}

// resolveEffectiveIsolationMode computes the Git isolation mode for a new session.
// Repo-owned work.toml may tighten isolation from worktree to private, but cannot
// weaken a host-level or profile-level private policy back to worktree; an explicit
// CLI --isolation override takes precedence over all.
func resolveEffectiveIsolationMode(cfg *Config, projectCfg ProjectConfig, cliOverride string) string {
	return resolveEffectiveIsolationModeWithProfile(cfg, resolvedProfile{}, projectCfg, cliOverride)
}

func resolveEffectiveIsolationModeWithProfile(cfg *Config, profile resolvedProfile, projectCfg ProjectConfig, cliOverride string) string {
	mode := isolationWorktree
	if cfg != nil {
		mode = cfg.Container.EffectiveIsolation()
	}
	if profIso := strings.TrimSpace(profile.Isolation); profIso != "" {
		mode = profIso
	}
	if strings.TrimSpace(projectCfg.Container.Isolation) == isolationPrivate {
		mode = isolationPrivate
	}
	if trimmed := strings.TrimSpace(cliOverride); trimmed != "" {
		mode = trimmed
	}
	return mode
}

func materializeAttachedRepo(
	ctx context.Context,
	isolationMode string,
	repoName string,
	sourceRepo string,
	destPath string,
	branch string,
	baseRef string,
) (attachedRepo, error) {
	if strings.TrimSpace(isolationMode) == isolationPrivate {
		return createPrivateGitRepo(ctx, repoName, sourceRepo, destPath, branch, baseRef)
	}
	return createLinkedWorktree(ctx, repoName, sourceRepo, destPath, branch, baseRef)
}

func createPrivateGitRepo(
	ctx context.Context,
	repoName string,
	sourceRepo string,
	destPath string,
	branch string,
	baseRef string,
) (attachedRepo, error) {
	canonicalSource, err := evalSymlinksOrAbs(sourceRepo)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("resolve source repo %s: %w", sourceRepo, err)
	}
	commonDir, err := gitCommonDir(ctx, canonicalSource)
	if err != nil {
		return attachedRepo{}, err
	}

	var baseCommit string
	switch {
	case strings.TrimSpace(baseRef) != "":
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, baseRef)
	case gitBranchExists(ctx, canonicalSource, branch):
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, "refs/heads/"+branch)
	default:
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, "")
	}
	if err != nil {
		return attachedRepo{}, err
	}

	if err := rejectSymlinkPathOrParent(destPath); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse private repo path %s: %w", destPath, err)
	}
	parentDir := filepath.Dir(destPath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return attachedRepo{}, fmt.Errorf("create private repo parent %s: %w", parentDir, err)
	}
	canonicalParent, err := evalSymlinksOrAbs(parentDir)
	if err != nil {
		return attachedRepo{}, err
	}
	canonicalDest := filepath.Join(canonicalParent, filepath.Base(destPath))
	if err := rejectSymlinkPathOrParent(canonicalDest); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse private repo path %s: %w", canonicalDest, err)
	}

	if err := os.Mkdir(canonicalDest, 0o750); err != nil {
		return attachedRepo{}, fmt.Errorf("create private repo directory %s: %w", canonicalDest, err)
	}
	cleanupOnErr := func(cause error) (attachedRepo, error) {
		_ = os.RemoveAll(canonicalDest)
		return attachedRepo{}, cause
	}

	destGitDir := filepath.Join(canonicalDest, ".git")
	if err := clonePrivateGitDir(commonDir, destGitDir); err != nil {
		return cleanupOnErr(fmt.Errorf("clone git metadata for %s: %w", canonicalSource, err))
	}
	if err := sanitizePrivateGitConfig(ctx, canonicalDest, destGitDir); err != nil {
		return cleanupOnErr(fmt.Errorf("sanitize private git config for %s: %w", canonicalDest, err))
	}
	if _, err := runGit(ctx, canonicalDest, "checkout", "--force", "-B", branch, baseCommit); err != nil {
		return cleanupOnErr(fmt.Errorf("checkout private branch %s at %s: %w", branch, canonicalDest, err))
	}

	return attachedRepo{
		Name:         repoName,
		SourcePath:   canonicalSource,
		WorktreePath: canonicalDest,
		Branch:       branch,
		BaseCommit:   baseCommit,
		GitDir:       "",
	}, nil
}

func clonePrivateGitDir(commonDir string, destGitDir string) error {
	cleanSrc := filepath.Clean(commonDir)
	cleanDst := filepath.Clean(destGitDir)
	if err := os.Mkdir(cleanDst, 0o750); err != nil {
		return err
	}
	entries, err := os.ReadDir(cleanSrc)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := privateGitSkippedTopEntries[name]; skip {
			continue
		}
		srcEntry := filepath.Join(cleanSrc, name)
		dstEntry := filepath.Join(cleanDst, name)
		info, lstatErr := os.Lstat(srcEntry)
		if lstatErr != nil {
			return lstatErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		switch {
		case info.IsDir():
			if err := cloneTreeCoW(srcEntry, dstEntry); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := cloneFileCoW(srcEntry, dstEntry, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	// Create an empty hooks directory so tools expecting .git/hooks see a directory
	// without inheriting any host hook scripts.
	if err := os.Mkdir(filepath.Join(cleanDst, "hooks"), 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func sanitizePrivateGitConfig(ctx context.Context, repoDir string, destGitDir string) error {
	if _, err := runGit(ctx, repoDir, "--git-dir", destGitDir, "config", "--local", "core.bare", "false"); err != nil {
		return err
	}
	for _, key := range []string{"core.worktree", "core.hooksPath", "core.fsmonitor"} {
		_, _, _ = runGitCapture(ctx, repoDir, "--git-dir", destGitDir, "config", "--local", "--unset-all", key)
	}
	return nil
}

func removeAttachedRepo(ctx context.Context, session sessionRecord, repo attachedRepo) error {
	if strings.TrimSpace(repo.WorktreePath) == "" {
		return nil
	}
	if isPrivateIsolationSession(session) || strings.TrimSpace(repo.GitDir) == "" {
		if strings.TrimSpace(session.RepoPath) != "" {
			canonicalRoot, rel, err := resolveSessionWorktreeRel(session.RepoPath, repo.WorktreePath)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("refuse to remove attached repo %q: %w", repo.Name, err)
			}
			if rel == "." {
				return removeAllWithRetry(canonicalRoot)
			}
			return removeAllInRootWithRetry(canonicalRoot, rel)
		}
		if err := rejectSymlinkPathOrParent(filepath.Clean(repo.WorktreePath)); err != nil {
			return fmt.Errorf("refuse to remove attached repo %q: %w", repo.Name, err)
		}
		return removeAllWithRetry(repo.WorktreePath)
	}
	return removeLinkedWorktreeInRoot(ctx, repo.SourcePath, session.RepoPath, repo.WorktreePath)
}

func newRollbackContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), rollbackCleanupTimeout)
}

func rollbackAttachedRepo(ctx context.Context, session sessionRecord, repo attachedRepo) {
	cleanCtx, cancel := newRollbackContext(ctx)
	defer cancel()
	_ = removeAttachedRepo(cleanCtx, session, repo)
	if repo.BranchCreated && !isPrivateIsolationSession(session) &&
		strings.TrimSpace(repo.SourcePath) != "" &&
		strings.TrimSpace(repo.Branch) != "" &&
		strings.TrimSpace(repo.BaseCommit) != "" {
		if tip, err := gitResolveCommit(cleanCtx, repo.SourcePath, "refs/heads/"+repo.Branch); err == nil && tip == repo.BaseCommit {
			_ = deleteLocalGitBranch(cleanCtx, repo.SourcePath, repo.Branch, true)
		}
	}
}
