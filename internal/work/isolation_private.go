package work

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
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

func effectiveRepoGitIsolationMode(session sessionRecord) string {
	if session.WorkspaceMode == workspaceModeClone {
		return isolationPrivate
	}
	return effectiveSessionIsolationMode(session)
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

// materializeAttachedRepoInSession stages repo creation inside a host-private
// directory under sessionDir (never mounted into the container), then moves
// the completed worktree or private repository into workspaceRoot/relRepo
// atomically through a kernel-pinned *os.Root on sessionDir. When sessionDir is
// not the parent directory of workspaceRoot, it falls back cleanly to validated
// direct materialization.
func materializeAttachedRepoInSession(
	ctx context.Context,
	isolationMode string,
	sessionDir string,
	workspaceRoot string,
	relRepo string,
	sourceRepo string,
	branch string,
	baseRef string,
) (attachedRepo, error) {
	cleanRel := path.Clean(filepath.ToSlash(strings.TrimSpace(relRepo)))
	if cleanRel == "" || cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "/") || strings.HasPrefix(cleanRel, "../") {
		return attachedRepo{}, fmt.Errorf("invalid repository relative path %q", relRepo)
	}

	canonicalWorkspace, err := validateRealDirRoot(workspaceRoot)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("validate session workspace %s: %w", workspaceRoot, err)
	}

	useStaged := false
	var canonicalSessionDir string
	if strings.TrimSpace(sessionDir) != "" {
		if resolved, sErr := validateRealDirRoot(sessionDir); sErr == nil && filepath.Dir(canonicalWorkspace) == resolved {
			canonicalSessionDir = resolved
			useStaged = true
		}
	}
	if !useStaged {
		destRepo, destErr := validateSubpathNoSymlinks(canonicalWorkspace, cleanRel, false)
		if destErr != nil {
			return attachedRepo{}, fmt.Errorf("refuse to attach %q: %w", relRepo, destErr)
		}
		if parentRel := path.Dir(cleanRel); parentRel != "." {
			if mkErr := mkdirAllInRoot(canonicalWorkspace, parentRel, 0o700); mkErr != nil {
				return attachedRepo{}, fmt.Errorf("create parent directory for %q: %w", relRepo, mkErr)
			}
		}
		return materializeAttachedRepo(ctx, isolationMode, cleanRel, sourceRepo, destRepo, branch, baseRef)
	}

	sessionRoot, err := os.OpenRoot(canonicalSessionDir)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("open session directory %s: %w", canonicalSessionDir, err)
	}
	defer func() { _ = sessionRoot.Close() }()

	workspaceDirName := filepath.Base(canonicalWorkspace)
	workspaceRel := path.Join(workspaceDirName, cleanRel)
	parentRel := path.Dir(workspaceRel)
	leafName := path.Base(workspaceRel)
	if err := validateRootEntryName(leafName); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse to attach %q: %w", relRepo, err)
	}

	dstParentRoot, err := ensureDirInRootMode(sessionRoot, parentRel, 0o700)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("refuse to attach %q: %w", relRepo, err)
	}
	defer func() { _ = dstParentRoot.Close() }()

	if _, lstatErr := dstParentRoot.Lstat(leafName); lstatErr == nil {
		return attachedRepo{}, fmt.Errorf("refuse to attach %q: destination already exists", relRepo)
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return attachedRepo{}, fmt.Errorf("inspect destination for %q: %w", relRepo, lstatErr)
	}

	stageDir, err := os.MkdirTemp(canonicalSessionDir, ".work-attach-stage-*")
	if err != nil {
		return attachedRepo{}, fmt.Errorf("create attach staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	stageName := filepath.Base(stageDir)
	stageRepoPath := filepath.Join(stageDir, leafName)
	stageRel := path.Join(stageName, leafName)

	repo, err := materializeAttachedRepo(ctx, isolationMode, cleanRel, sourceRepo, stageRepoPath, branch, baseRef)
	if err != nil {
		return attachedRepo{}, err
	}

	var worktreeAdminDir string
	if strings.TrimSpace(isolationMode) != isolationPrivate {
		worktreeAdminDir, err = resolveStagedWorktreeAdminDir(repo.WorktreePath, repo.GitDir)
		if err != nil {
			rollbackAttachedRepo(ctx, sessionRecord{IsolationMode: isolationMode}, repo)
			return attachedRepo{}, err
		}
	}

	if err := sessionRoot.Rename(filepath.FromSlash(stageRel), filepath.FromSlash(workspaceRel)); err != nil {
		rollbackAttachedRepo(ctx, sessionRecord{IsolationMode: isolationMode}, repo)
		return attachedRepo{}, fmt.Errorf("move staged repository %q into workspace: %w", relRepo, err)
	}

	finalWTPath := filepath.Join(canonicalWorkspace, filepath.FromSlash(cleanRel))
	repo.WorktreePath = finalWTPath
	if worktreeAdminDir != "" {
		if err := updateWorktreeAdminGitDir(worktreeAdminDir, finalWTPath); err != nil {
			rollbackAttachedRepo(ctx, sessionRecord{IsolationMode: isolationMode, RepoPath: canonicalWorkspace}, repo)
			return attachedRepo{}, err
		}
	}
	return repo, nil
}

func createPrivateGitRepo(
	ctx context.Context,
	repoName string,
	sourceRepo string,
	destPath string,
	branch string,
	baseRef string,
) (attachedRepo, error) {
	return createPrivateGitRepoWithOptions(ctx, repoName, sourceRepo, destPath, branch, baseRef, false)
}

func createPrivateGitRepoWithOptions(
	ctx context.Context,
	repoName string,
	sourceRepo string,
	destPath string,
	branch string,
	baseRef string,
	preserveStash bool,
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
	trimmedBase := strings.TrimSpace(baseRef)
	if gitBranchExists(ctx, canonicalSource, branch) {
		branchCommit, err := gitResolveCommit(ctx, canonicalSource, "refs/heads/"+branch)
		if err != nil {
			return attachedRepo{}, err
		}
		if trimmedBase != "" {
			resolvedBase, err := gitResolveCommit(ctx, canonicalSource, trimmedBase)
			if err != nil {
				return attachedRepo{}, err
			}
			if branchCommit != resolvedBase {
				return attachedRepo{}, newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf(
						"branch %q already exists at %s, which conflicts with --base %q (%s)",
						branch,
						shortCommitSHA(branchCommit),
						trimmedBase,
						shortCommitSHA(resolvedBase),
					),
					nil,
				)
			}
		}
		baseCommit = branchCommit
	} else {
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, trimmedBase)
		if err != nil {
			return attachedRepo{}, err
		}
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
	if !preserveStash {
		stripInheritedPrivateStash(ctx, canonicalDest, destGitDir)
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
			if err := cloneTreeCoWNoSymlinks(srcEntry, dstEntry); err != nil {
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
	if rawKeys, err := runGitRaw(ctx, repoDir, "--git-dir", destGitDir, "config", "--local", "--list", "--name-only", "-z"); err == nil {
		removedSections := make(map[string]struct{})
		unsetKeys := make(map[string]struct{})
		for _, key := range parseNullSeparatedGitConfigKeys(rawKeys) {
			if !strings.HasPrefix(strings.ToLower(key), "hook.") {
				continue
			}
			firstDot := strings.IndexByte(key, '.')
			lastDot := strings.LastIndexByte(key, '.')
			if firstDot > 0 && lastDot > firstDot {
				section := key[:lastDot]
				if _, done := removedSections[section]; !done {
					removedSections[section] = struct{}{}
					if _, _, rmErr := runGitCapture(ctx, repoDir, "--git-dir", destGitDir, "config", "--local", "--remove-section", section); rmErr == nil {
						continue
					}
				} else {
					continue
				}
			}
			if _, done := unsetKeys[key]; !done {
				unsetKeys[key] = struct{}{}
				_, _, _ = runGitCapture(ctx, repoDir, "--git-dir", destGitDir, "config", "--local", "--unset-all", key)
			}
		}
	}
	return nil
}

func stripInheritedPrivateStash(ctx context.Context, repoDir string, destGitDir string) {
	_, _, _ = runGitCapture(ctx, repoDir, "--git-dir", destGitDir, "update-ref", "-d", "refs/stash")
	_ = os.Remove(filepath.Join(destGitDir, "logs", "refs", "stash"))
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
	if repo.wasBranchCreated(session) && !isPrivateIsolationSession(session) &&
		strings.TrimSpace(repo.SourcePath) != "" &&
		strings.TrimSpace(repo.Branch) != "" &&
		strings.TrimSpace(repo.BaseCommit) != "" {
		if tip, err := gitResolveCommit(cleanCtx, repo.SourcePath, "refs/heads/"+repo.Branch); err == nil && tip == repo.BaseCommit {
			_ = deleteLocalGitBranch(cleanCtx, repo.SourcePath, repo.Branch, true)
		}
	}
}
