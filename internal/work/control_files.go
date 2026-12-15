package work

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	workspaceControlGitDirRel = ".work/control.git"
	controlFilesDiffKey       = "control-files"
	controlFilesReservedKey   = ".work/control-files"
)

// initWorkspaceControlGitBaseline creates a detached Git repository at
// <workspaceDir>/.work/control.git (never creating <workspaceDir>/.git) and
// commits the initial non-repo workspace control files so status/diff can
// inspect changes inside an airgapped container without host-side tracking.
// This runs strictly inside a host-private staging directory before publication.
func initWorkspaceControlGitBaseline(ctx context.Context, workspaceDir string, discoveredChildRepos []string) error {
	cleanWS := filepath.Clean(workspaceDir)
	controlGitDir := filepath.Join(cleanWS, ".work", "control.git")
	if err := os.MkdirAll(filepath.Dir(controlGitDir), 0o750); err != nil {
		return fmt.Errorf("create workspace control dir: %w", err)
	}
	if _, err := runGit(ctx, cleanWS, "--git-dir", controlGitDir, "--work-tree", cleanWS, "init"); err != nil {
		return fmt.Errorf("init workspace control git baseline: %w", err)
	}
	_, _, _ = runGitCapture(ctx, cleanWS, "--git-dir", controlGitDir, "config", "--local", "--unset-all", "core.worktree")

	excludeLines := make([]string, 0, len(discoveredChildRepos)+1)
	excludeLines = append(excludeLines, "/.work/")
	seen := map[string]struct{}{".work": {}}
	for _, raw := range discoveredChildRepos {
		cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(raw)))
		if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		excludeLines = append(excludeLines, "/"+cleaned+"/")
	}
	sort.Strings(excludeLines[1:])

	excludePath := filepath.Join(controlGitDir, "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(excludePath), 0o750); err != nil {
		return fmt.Errorf("create control git info dir: %w", err)
	}
	if err := os.WriteFile(excludePath, []byte(strings.Join(excludeLines, "\n")+"\n"), 0o600); err != nil {
		return fmt.Errorf("write control git exclude: %w", err)
	}

	var stagedFiles []string
	if err := filepath.WalkDir(cleanWS, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == cleanWS {
			return nil
		}
		rel, err := filepath.Rel(cleanWS, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == ".work" || strings.HasPrefix(relSlash, ".work/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.Type().IsRegular() {
			stagedFiles = append(stagedFiles, relSlash)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("enumerate workspace control files: %w", err)
	}
	sort.Strings(stagedFiles)

	const addBatchSize = 500
	for start := 0; start < len(stagedFiles); start += addBatchSize {
		end := min(start+addBatchSize, len(stagedFiles))
		addArgs := make([]string, 0, 9+(end-start))
		addArgs = append(addArgs,
			"-c", "core.excludesFile=/dev/null",
			"--git-dir", controlGitDir,
			"--work-tree", cleanWS,
			"add", "-f", "--",
		)
		addArgs = append(addArgs, stagedFiles[start:end]...)
		if _, err := runGit(ctx, cleanWS, addArgs...); err != nil {
			return fmt.Errorf("stage workspace control baseline: %w", err)
		}
	}

	if _, err := runGit(
		ctx,
		cleanWS,
		"-c", "core.excludesFile=/dev/null",
		"-c", "user.name=work",
		"-c", "user.email=work@local",
		"-c", "commit.gpgsign=false",
		"--git-dir", controlGitDir,
		"--work-tree", cleanWS,
		"commit", "--allow-empty", "-m", "work baseline",
	); err != nil {
		return fmt.Errorf("commit workspace control baseline: %w", err)
	}
	return nil
}

// copyIgnoredFiles performs a stateless, FD-pinned (*os.Root) copy of
// allowlisted ignored files (all regular non-symlink .env / .env.* files when
// copyEnv is enabled plus project copy_ignored patterns) from the host source
// root into a host-private staging destination directory, rejecting any symlink
// component in destination paths on both CoW and non-CoW filesystems.
func copyIgnoredFiles(sourceRoot string, destRoot string, copyEnv bool, extraPatterns []string) error {
	canonicalSource, err := evalSymlinksOrAbs(sourceRoot)
	if err != nil {
		return fmt.Errorf("resolve source root %s: %w", sourceRoot, err)
	}

	var patterns []string
	if copyEnv {
		entries, readErr := os.ReadDir(canonicalSource)
		if readErr != nil {
			return fmt.Errorf("read source root %s: %w", canonicalSource, readErr)
		}
		var envFiles []string
		for _, entry := range entries {
			name := entry.Name()
			if !isEnvSecretFile(name) {
				continue
			}
			if entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			info, lstatErr := os.Lstat(filepath.Join(canonicalSource, name))
			if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				continue
			}
			envFiles = append(envFiles, name)
		}
		sort.Strings(envFiles)
		patterns = append(patterns, envFiles...)
	}
	patterns = append(patterns, extraPatterns...)
	if len(patterns) == 0 {
		return nil
	}

	srcRootFS, err := openRealDirRoot(canonicalSource, "copy_ignored source")
	if err != nil {
		return err
	}
	defer func() { _ = srcRootFS.Close() }()

	dstRootFS, err := openRealDirRoot(destRoot, "copy_ignored destination")
	if err != nil {
		return err
	}
	defer func() { _ = dstRootFS.Close() }()

	seen := make(map[string]struct{}, len(patterns))
	for _, raw := range patterns {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
			continue
		}
		cleaned := filepath.Clean(filepath.FromSlash(trimmed))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		if hasGitPathSegment(cleaned) {
			return fmt.Errorf("copy_ignored %q must not reference .git", raw)
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		if !copyEnv && isEnvSecretFile(filepath.Base(cleaned)) {
			continue
		}

		joinedSrc, valErr := validatePathInsideRoot(canonicalSource, cleaned, "copy_ignored")
		if valErr != nil {
			return valErr
		}
		resolvedSrc, evalErr := filepath.EvalSymlinks(joinedSrc)
		if errors.Is(evalErr, os.ErrNotExist) {
			continue
		}
		if evalErr != nil {
			return evalErr
		}
		relToSrc, relErr := filepath.Rel(canonicalSource, resolvedSrc)
		if relErr != nil || relToSrc == "." || relToSrc == ".." || strings.HasPrefix(relToSrc, ".."+string(filepath.Separator)) {
			return fmt.Errorf("copy_ignored %q resolves outside the project root", raw)
		}
		if !copyEnv && isEnvSecretFile(filepath.Base(resolvedSrc)) {
			continue
		}
		info, statErr := os.Lstat(resolvedSrc)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() {
			continue
		}

		srcSlash := filepath.ToSlash(relToSrc)
		srcParentRel := path.Dir(srcSlash)
		srcBase := path.Base(srcSlash)
		srcParentRoot, srcOpenErr := openRealSubpathRoot(srcRootFS, srcParentRel, "copy_ignored source")
		if srcOpenErr != nil {
			return fmt.Errorf("open source directory for %s: %w", cleaned, srcOpenErr)
		}

		dstSlash := filepath.ToSlash(cleaned)
		dstParentRel := path.Dir(dstSlash)
		dstBase := path.Base(dstSlash)
		dstParentRoot, dstOpenErr := ensureDirInRootMode(dstRootFS, dstParentRel, 0o750)
		if dstOpenErr != nil {
			_ = srcParentRoot.Close()
			return fmt.Errorf("prepare destination for %s: %w", cleaned, dstOpenErr)
		}

		copyErr := cloneFileBetweenRoots(srcParentRoot, srcBase, dstParentRoot, dstBase, info.Mode().Perm())
		_ = srcParentRoot.Close()
		_ = dstParentRoot.Close()
		if copyErr != nil {
			return fmt.Errorf("copy ignored file %s: %w", cleaned, copyErr)
		}
	}
	return nil
}
