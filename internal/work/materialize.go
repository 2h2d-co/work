package work

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func openNoFollowDirFD(dirPath string) (int, error) {
	fd, err := unix.Open(filepath.Clean(dirPath), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	return fd, nil
}

// openRealSubpathDirFD opens relDir beneath baseRootDir component-by-component
// with O_NOFOLLOW|O_DIRECTORY via unix.Openat, rejecting any symlink component
// along the path. When create is true, missing intermediate components are
// created with perm before being opened with O_NOFOLLOW.
func openRealSubpathDirFD(baseRootDir string, relDir string, create bool, perm uint32) (int, error) {
	baseFD, err := openNoFollowDirFD(baseRootDir)
	if err != nil {
		return -1, err
	}
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(relDir)))
	if cleaned == "" || cleaned == "." {
		return baseFD, nil
	}
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		_ = unix.Close(baseFD)
		return -1, fmt.Errorf("invalid relative directory %q", relDir)
	}

	curFD := baseFD
	for _, comp := range strings.Split(cleaned, "/") {
		if err := validateRootEntryName(comp); err != nil {
			_ = unix.Close(curFD)
			return -1, err
		}
		if create {
			if mkErr := unix.Mkdirat(curFD, comp, perm); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(curFD)
				return -1, fmt.Errorf("create directory %q: %w", comp, mkErr)
			}
		}
		nextFD, openErr := unix.Openat(curFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(curFD)
		if openErr != nil {
			if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
				return -1, fmt.Errorf("directory component %q must be a real directory, not a symlink: %w", comp, openErr)
			}
			return -1, fmt.Errorf("open directory %q: %w", comp, openErr)
		}
		curFD = nextFD
	}
	return curFD, nil
}

// renameStageChildIntoWorkspace publishes a single-component staged entry from
// host-private stageDir into canonicalSessionDir/(workspaceDirName[/parentRel])/leafName
// using FD-pinned O_NOFOLLOW directory descriptors and unix.Renameat so a
// running container cannot swap an intermediate workspace directory into a
// symlink escaping into host-private session directories (e.g. ../manifest).
func renameStageChildIntoWorkspace(
	canonicalSessionDir string,
	workspaceDirName string,
	stageDir string,
	parentRelInWorkspace string,
	leafName string,
	isRoot bool,
) error {
	if err := validateRootEntryName(leafName); err != nil {
		return err
	}
	stageFD, err := openNoFollowDirFD(stageDir)
	if err != nil {
		return fmt.Errorf("open staging directory: %w", err)
	}
	defer func() { _ = unix.Close(stageFD) }()

	var dstParentFD int
	if isRoot {
		dstParentFD, err = openNoFollowDirFD(canonicalSessionDir)
		if err != nil {
			return fmt.Errorf("open session directory: %w", err)
		}
	} else {
		wsFD, wsErr := openRealSubpathDirFD(canonicalSessionDir, workspaceDirName, false, 0)
		if wsErr != nil {
			return fmt.Errorf("open workspace directory %q: %w", workspaceDirName, wsErr)
		}
		cleanedParent := path.Clean(filepath.ToSlash(strings.TrimSpace(parentRelInWorkspace)))
		if cleanedParent == "" || cleanedParent == "." {
			dstParentFD = wsFD
		} else {
			if strings.HasPrefix(cleanedParent, "/") || cleanedParent == ".." || strings.HasPrefix(cleanedParent, "../") {
				_ = unix.Close(wsFD)
				return fmt.Errorf("invalid destination parent %q", parentRelInWorkspace)
			}
			curFD := wsFD
			for _, comp := range strings.Split(cleanedParent, "/") {
				if vErr := validateRootEntryName(comp); vErr != nil {
					_ = unix.Close(curFD)
					return vErr
				}
				if mkErr := unix.Mkdirat(curFD, comp, 0o700); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
					_ = unix.Close(curFD)
					return fmt.Errorf("create directory %q: %w", comp, mkErr)
				}
				nextFD, openErr := unix.Openat(curFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				_ = unix.Close(curFD)
				if openErr != nil {
					if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
						return fmt.Errorf("directory component %q must be a real directory, not a symlink: %w", comp, openErr)
					}
					return fmt.Errorf("open directory %q: %w", comp, openErr)
				}
				curFD = nextFD
			}
			dstParentFD = curFD
		}
	}
	defer func() { _ = unix.Close(dstParentFD) }()

	var st unix.Stat_t
	if statErr := unix.Fstatat(dstParentFD, leafName, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil {
		return fmt.Errorf("destination %q already exists", leafName)
	} else if !errors.Is(statErr, unix.ENOENT) {
		return fmt.Errorf("inspect destination %q: %w", leafName, statErr)
	}

	if err := unix.Renameat(stageFD, leafName, dstParentFD, leafName); err != nil {
		return err
	}
	return nil
}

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
	VerifyRepoConfig func(sourceRepo string, pcfg ProjectConfig, raw []byte, found bool) error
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
	var parentRelInWorkspace string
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
		parentRelInWorkspace = path.Dir(cleanRel)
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

	stageRepoPath := filepath.Join(stageDir, leafName)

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
		repoCfg, repoRaw, found, cfgErr := loadAttachedRepoProjectConfigWithRaw(ctx, repo)
		if cfgErr != nil {
			return attachedRepo{}, cfgErr
		}
		if found {
			extraCopyIgnored = repoCfg.effectiveCopyIgnored()
			if len(extraCopyIgnored) > 0 && opts.VerifyRepoConfig != nil {
				if err := opts.VerifyRepoConfig(opts.SourceRepo, repoCfg, repoRaw, found); err != nil {
					return attachedRepo{}, err
				}
			}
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

	if err := renameStageChildIntoWorkspace(canonicalSessionDir, workspaceDirName, stageDir, parentRelInWorkspace, leafName, isRoot); err != nil {
		return attachedRepo{}, fmt.Errorf("publish staged repository %q into workspace: %w", repoName, err)
	}

	finalPath := filepath.Join(canonicalSessionDir, filepath.FromSlash(workspaceRel))
	repo.WorktreePath = finalPath
	return repo, nil
}
