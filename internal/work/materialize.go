package work

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type stageRepoOptions struct {
	SessionDir       string
	WorkspaceRoot    string
	RelRepo          string // "" or "." for single-repo mode (replaces WorkspaceRoot); child rel path for workspace mode
	RepoName         string
	SourceRepo       string
	Branch           string
	BaseRef          string
	CopyEnv          bool
	ExtraCopyIgnored []string
	HydrateDeps      func(ctx context.Context, stagedRepoPath string, repo attachedRepo) error
}

// materializeRepoOffline prepares a private CoW Git repository 100% offline in
// a host-private staging directory (<sessionDir>/.stage-<rand>/, never mounted
// into the container):
//  1. Clone .git, sanitize .git/config, checkout branch at baseCommit.
//  2. Copy allowlisted ignored files (.env* / copy_ignored) statelessly.
//  3. Hydrate cached dependencies (or run credential-free builder on miss).
//  4. Publish atomically into <workspace> or <workspace>/<rel> via ONE
//     sessionRoot.Rename(stageRel, workspaceRel).
func materializeRepoOffline(ctx context.Context, opts stageRepoOptions) (attachedRepo, error) {
	cleanRel := strings.TrimSpace(opts.RelRepo)
	isRoot := cleanRel == "" || cleanRel == "."
	if !isRoot {
		cleanRel = path.Clean(filepath.ToSlash(cleanRel))
		if cleanRel == "" || cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "/") || strings.HasPrefix(cleanRel, "../") {
			return attachedRepo{}, fmt.Errorf("invalid repository relative path %q", opts.RelRepo)
		}
	}

	canonicalSessionDir, err := validateRealDirRoot(opts.SessionDir)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("validate session directory %s: %w", opts.SessionDir, err)
	}
	sessionRoot, err := os.OpenRoot(canonicalSessionDir)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("open session directory %s: %w", canonicalSessionDir, err)
	}
	defer func() { _ = sessionRoot.Close() }()

	workspaceDirName := filepath.Base(filepath.Clean(opts.WorkspaceRoot))
	if err := validateRootEntryName(workspaceDirName); err != nil {
		return attachedRepo{}, fmt.Errorf("invalid workspace directory name %q: %w", workspaceDirName, err)
	}

	var workspaceRel string
	var leafName string
	if isRoot {
		workspaceRel = workspaceDirName
		leafName = workspaceDirName
		if _, lstatErr := sessionRoot.Lstat(workspaceDirName); lstatErr == nil {
			return attachedRepo{}, fmt.Errorf("refuse to materialize workspace: destination %s already exists", opts.WorkspaceRoot)
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return attachedRepo{}, fmt.Errorf("inspect workspace destination: %w", lstatErr)
		}
	} else {
		workspaceRel = path.Join(workspaceDirName, cleanRel)
		parentRel := path.Dir(workspaceRel)
		leafName = path.Base(workspaceRel)
		if err := validateRootEntryName(leafName); err != nil {
			return attachedRepo{}, fmt.Errorf("refuse to attach %q: %w", opts.RelRepo, err)
		}
		dstParentRoot, parentErr := ensureDirInRootMode(sessionRoot, parentRel, 0o700)
		if parentErr != nil {
			return attachedRepo{}, fmt.Errorf("refuse to attach %q: %w", opts.RelRepo, parentErr)
		}
		_, lstatErr := dstParentRoot.Lstat(leafName)
		_ = dstParentRoot.Close()
		if lstatErr == nil {
			return attachedRepo{}, fmt.Errorf("refuse to attach %q: destination already exists", opts.RelRepo)
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return attachedRepo{}, fmt.Errorf("inspect destination for %q: %w", opts.RelRepo, lstatErr)
		}
	}

	stageDir, err := os.MkdirTemp(canonicalSessionDir, ".stage-*")
	if err != nil {
		return attachedRepo{}, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() { _ = removeAllWithRetry(stageDir) }()

	stageName := filepath.Base(stageDir)
	stageRepoPath := filepath.Join(stageDir, leafName)
	stageRel := path.Join(stageName, leafName)

	repoName := strings.TrimSpace(opts.RepoName)
	if repoName == "" {
		repoName = cleanRel
	}
	repo, err := createPrivateGitRepo(ctx, repoName, opts.SourceRepo, stageRepoPath, opts.Branch, opts.BaseRef)
	if err != nil {
		return attachedRepo{}, err
	}

	extraCopyIgnored := opts.ExtraCopyIgnored
	if extraCopyIgnored == nil {
		repoCfg, _, found, cfgErr := loadAttachedRepoProjectConfigWithRaw(ctx, repo)
		if cfgErr != nil {
			return attachedRepo{}, cfgErr
		}
		if found {
			extraCopyIgnored = repoCfg.effectiveCopyIgnored()
		}
	}
	if err := copyIgnoredFiles(opts.SourceRepo, stageRepoPath, opts.CopyEnv, extraCopyIgnored); err != nil {
		return attachedRepo{}, err
	}

	if opts.HydrateDeps != nil {
		if err := opts.HydrateDeps(ctx, stageRepoPath, repo); err != nil {
			return attachedRepo{}, err
		}
	}

	if err := sessionRoot.Rename(filepath.FromSlash(stageRel), filepath.FromSlash(workspaceRel)); err != nil {
		return attachedRepo{}, fmt.Errorf("publish staged repository %q into workspace: %w", repoName, err)
	}

	finalPath := filepath.Join(canonicalSessionDir, filepath.FromSlash(workspaceRel))
	repo.WorktreePath = finalPath
	return repo, nil
}
