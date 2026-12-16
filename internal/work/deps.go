package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

type depTargetSpec struct {
	ID             string
	Manager        string
	Dir            string // "." for repo root or slash-separated relative subdir
	Lockfile       string // slash-separated path relative to Dir
	Command        string
	Paths          []string // paths relative to Dir; empty means discoverNodeModulesPaths
	ExcludeSubdirs []string // relative subdirs (relative to Dir) excluded from node_modules discovery
	Trusted        bool     // whether the source repository was trusted when resolving this target
}

type depManifest struct {
	TargetID       string   `json:"target_id"`
	Dir            string   `json:"dir"`
	Lockfile       string   `json:"lockfile"`
	Command        string   `json:"command"`
	Hash           string   `json:"hash"`
	Paths          []string `json:"paths"`
	ExcludeSubdirs []string `json:"exclude_subdirs,omitempty"`
	CreatedAt      string   `json:"created_at"`
}

type builtinDepManager struct {
	name     string
	lockfile string
	command  string
	paths    []string
}

var builtinDepManagers = []builtinDepManager{
	{
		name:     "npm",
		lockfile: "package-lock.json",
		command:  "npm ci --ignore-scripts",
	},
	{
		name:     "pnpm",
		lockfile: "pnpm-lock.yaml",
		command:  "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
	},
	{
		name:     "uv",
		lockfile: "uv.lock",
		command:  "uv sync --frozen --no-install-project --no-install-workspace",
		paths:    []string{".venv"},
	},
}

func builtinDepCommand(mgr builtinDepManager, repoTrusted bool) string {
	if mgr.name == "uv" && !repoTrusted {
		return mgr.command + " --no-build"
	}
	return mgr.command
}

var depHashSiblingFiles = []string{
	"mise.toml",
	".mise.toml",
	".config/mise.toml",
	"mise.lock",
	".python-version",
	"package.json",
	"pyproject.toml",
}

var depHashRootToolchainFiles = []string{
	"mise.toml",
	".mise.toml",
	".config/mise.toml",
	"mise.lock",
	".python-version",
}

func cleanTargetRelDir(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return "."
	}
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." {
		return "."
	}
	return cleaned
}

func depTargetRootDir(repoRoot string, relDir string) string {
	if relDir == "" || relDir == "." {
		return repoRoot
	}
	return filepath.Join(repoRoot, filepath.FromSlash(relDir))
}

func containerRepoWorkdir(session sessionRecord, repo attachedRepo) string {
	if session.WorkspaceMode == workspaceModeWorktree {
		return session.ContainerProjectPath
	}
	return path.Join(session.ContainerProjectPath, repo.Name)
}

func containerDepTargetWorkdir(session sessionRecord, repo attachedRepo, relDir string) string {
	base := containerRepoWorkdir(session, repo)
	if relDir == "" || relDir == "." {
		return base
	}
	return path.Join(base, relDir)
}

type depFileSource interface {
	hasDir(relSlash string) bool
	hasRegularFile(relSlash string) bool
	readRegularFile(relSlash string) ([]byte, bool, error)
}

type fsDepFileSource struct {
	root string
}

func (s fsDepFileSource) openRoot() (*os.Root, error) {
	return os.OpenRoot(filepath.Clean(s.root))
}

func (s fsDepFileSource) openParentAndBase(relSlash string) (*os.Root, *os.Root, string, bool) {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return nil, nil, "", false
	}
	root, err := s.openRoot()
	if err != nil {
		return nil, nil, "", false
	}
	parentRel := path.Dir(cleaned)
	base := path.Base(cleaned)
	if parentRel == "." {
		return root, root, base, true
	}
	parentRoot, pErr := openRealSubpathRoot(root, parentRel, "dep path")
	if pErr != nil {
		_ = root.Close()
		return nil, nil, "", false
	}
	return root, parentRoot, base, true
}

func (s fsDepFileSource) hasDir(relSlash string) bool {
	cleaned := cleanTargetRelDir(relSlash)
	root, err := s.openRoot()
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	if cleaned == "." {
		info, statErr := root.Lstat(".")
		return statErr == nil && info.IsDir()
	}
	sub, subErr := openRealSubpathRoot(root, cleaned, "dep dir")
	if subErr != nil {
		return false
	}
	_ = sub.Close()
	return true
}

func (s fsDepFileSource) hasRegularFile(relSlash string) bool {
	root, parentRoot, base, ok := s.openParentAndBase(relSlash)
	if !ok {
		return false
	}
	defer func() {
		if parentRoot != root {
			_ = parentRoot.Close()
		}
		_ = root.Close()
	}()
	info, err := parentRoot.Lstat(base)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func (s fsDepFileSource) readRegularFile(relSlash string) ([]byte, bool, error) {
	root, parentRoot, base, ok := s.openParentAndBase(relSlash)
	if !ok {
		return nil, false, nil
	}
	defer func() {
		if parentRoot != root {
			_ = parentRoot.Close()
		}
		_ = root.Close()
	}()
	info, err := parentRoot.Lstat(base)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, readErr := readRegularFileInRoot(parentRoot, base)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, syscall.ELOOP) {
			return nil, false, nil
		}
		return nil, false, readErr
	}
	return data, true, nil
}

type gitDepFileSource struct {
	ctx       context.Context
	repoRoot  string
	commitSHA string
}

func (s gitDepFileSource) lsTreeEntry(relSlash string) (mode string, objType string, ok bool, err error) {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return "040000", "tree", true, nil
	}
	out, _, lsErr := runGitCapture(s.ctx, s.repoRoot, "ls-tree", s.commitSHA, "--", cleaned)
	if lsErr != nil {
		return "", "", false, lsErr
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return "", "", false, nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return "", "", false, nil
	}
	return fields[0], fields[1], true, nil
}

func (s gitDepFileSource) hasDir(relSlash string) bool {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return true
	}
	_, objType, ok, err := s.lsTreeEntry(cleaned)
	return err == nil && ok && objType == "tree"
}

func (s gitDepFileSource) hasRegularFile(relSlash string) bool {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return false
	}
	mode, objType, ok, err := s.lsTreeEntry(cleaned)
	return err == nil && ok && objType == "blob" && (mode == "100644" || mode == "100755")
}

func (s gitDepFileSource) readRegularFile(relSlash string) ([]byte, bool, error) {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return nil, false, nil
	}
	mode, objType, ok, err := s.lsTreeEntry(cleaned)
	if err != nil {
		return nil, false, err
	}
	if !ok || objType != "blob" || (mode != "100644" && mode != "100755") {
		return nil, false, nil
	}
	raw, err := runGitRaw(s.ctx, s.repoRoot, "show", s.commitSHA+":"+cleaned)
	if err != nil {
		return nil, false, err
	}
	return []byte(raw), true, nil
}

func depRelPath(dir string, rel string) string {
	cleanedRel := cleanTargetRelDir(rel)
	cleanedDir := cleanTargetRelDir(dir)
	if cleanedRel == "." {
		return cleanedDir
	}
	if cleanedDir == "." {
		return cleanedRel
	}
	return path.Join(cleanedDir, cleanedRel)
}

func resolveRepoDepTargets(repoRoot string, projectCfg ProjectConfig) ([]depTargetSpec, error) {
	return resolveRepoDepTargetsFromSourceForTrust(repoRoot, fsDepFileSource{root: repoRoot}, projectCfg, false)
}

func resolveRepoDepTargetsForTrust(repoRoot string, projectCfg ProjectConfig, repoTrusted bool) ([]depTargetSpec, error) {
	return resolveRepoDepTargetsFromSourceForTrust(repoRoot, fsDepFileSource{root: repoRoot}, projectCfg, repoTrusted)
}

func resolveRepoDepTargetsFromSourceForTrust(repoRoot string, src depFileSource, projectCfg ProjectConfig, repoTrusted bool) ([]depTargetSpec, error) {
	if projectCfg.Deps.Enabled != nil && !*projectCfg.Deps.Enabled {
		return nil, nil
	}

	var specs []depTargetSpec

	// 1. Auto-detected root built-in managers (npm, pnpm, uv).
	for _, mgr := range builtinDepManagers {
		if override, hasOverride := projectCfg.Deps.Auto[mgr.name]; hasOverride && override.Enabled != nil && !*override.Enabled {
			continue
		}
		if !src.hasRegularFile(mgr.lockfile) {
			continue
		}
		specs = append(specs, depTargetSpec{
			ID:       "auto-" + mgr.name,
			Manager:  mgr.name,
			Dir:      ".",
			Lockfile: mgr.lockfile,
			Command:  builtinDepCommand(mgr, repoTrusted),
			Paths:    append([]string(nil), mgr.paths...),
			Trusted:  repoTrusted,
		})
	}

	// 2. Named monorepo subproject directories from [deps.targets.<name>].
	targetNames := make([]string, 0, len(projectCfg.Deps.Targets))
	for name := range projectCfg.Deps.Targets {
		targetNames = append(targetNames, name)
	}
	sort.Strings(targetNames)

	for _, name := range targetNames {
		tcfg := projectCfg.Deps.Targets[name]
		if tcfg.Enabled != nil && !*tcfg.Enabled {
			continue
		}
		relDir := cleanTargetRelDir(tcfg.Dir)
		if relDir != "." {
			if _, err := validatePathInsideRoot(repoRoot, relDir, "deps.targets."+name+".dir"); err != nil {
				return nil, err
			}
		}
		if !src.hasDir(relDir) {
			continue
		}
		var detected []depTargetSpec
		for _, mgr := range builtinDepManagers {
			if src.hasRegularFile(depRelPath(relDir, mgr.lockfile)) {
				detected = append(detected, depTargetSpec{
					ID:       "target-" + name,
					Manager:  mgr.name,
					Dir:      relDir,
					Lockfile: mgr.lockfile,
					Command:  builtinDepCommand(mgr, repoTrusted),
					Paths:    append([]string(nil), mgr.paths...),
					Trusted:  repoTrusted,
				})
			}
		}
		if len(detected) > 1 {
			for i := range detected {
				detected[i].ID = "target-" + name + "-" + detected[i].Manager
			}
		}
		specs = append(specs, detected...)
	}

	// Exclude child target dirs when discovering root/parent node_modules.
	allTargetDirs := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		if s.Dir != "." {
			allTargetDirs[s.Dir] = struct{}{}
		}
	}
	for i := range specs {
		var excludes []string
		parentDir := specs[i].Dir
		for sub := range allTargetDirs {
			if sub == parentDir {
				continue
			}
			if parentDir == "." {
				excludes = append(excludes, sub)
				continue
			}
			prefix := parentDir + "/"
			if strings.HasPrefix(sub, prefix) {
				excludes = append(excludes, strings.TrimPrefix(sub, prefix))
			}
		}
		sort.Strings(excludes)
		specs[i].ExcludeSubdirs = excludes
	}

	sort.Slice(specs, func(i, j int) bool {
		iRoot := specs[i].Dir == "."
		jRoot := specs[j].Dir == "."
		if iRoot != jRoot {
			return iRoot
		}
		if specs[i].ID != specs[j].ID {
			return specs[i].ID < specs[j].ID
		}
		return specs[i].Dir < specs[j].Dir
	})
	return specs, nil
}

func normalizeDepHashList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		cleaned := cleanTargetRelDir(raw)
		if cleaned == "" || cleaned == "." {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	sort.Strings(out)
	return out
}

func computeDepCacheHash(repoRoot string, spec depTargetSpec, containerWorkdir string, imageKey string) (string, error) {
	return computeDepCacheHashFromSource(fsDepFileSource{root: repoRoot}, spec, containerWorkdir, imageKey)
}

func computeDepCacheHashFromSource(src depFileSource, spec depTargetSpec, containerWorkdir string, imageKey string) (string, error) {
	lockRel := depRelPath(spec.Dir, spec.Lockfile)
	lockData, found, err := src.readRegularFile(lockRel)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("read lockfile %s: %w", lockRel, os.ErrNotExist)
	}

	h := sha256.New()
	writeKV := func(k string, v []byte) {
		_, _ = fmt.Fprintf(h, "%s:%d:", k, len(v))
		_, _ = h.Write(v)
		_, _ = h.Write([]byte{'\n'})
	}

	writeKV("version", []byte("deps-v3"))
	trustBoundary := "untrusted"
	if spec.Trusted {
		trustBoundary = "trusted"
	}
	writeKV("trust", []byte(trustBoundary))
	writeKV("platform", []byte(currentTargetLinuxPlatform()))
	writeKV("dir", []byte(spec.Dir))
	writeKV("workdir", []byte(containerWorkdir))
	writeKV("image", []byte(strings.TrimSpace(imageKey)))
	writeKV("manager", []byte(strings.TrimSpace(spec.Manager)))
	writeKV("command", []byte(strings.TrimSpace(spec.Command)))
	writeKV("paths", []byte(strings.Join(normalizeDepHashList(spec.Paths), "\x00")))
	writeKV("exclude_subdirs", []byte(strings.Join(normalizeDepHashList(spec.ExcludeSubdirs), "\x00")))
	writeKV("lockfile_path", []byte(spec.Lockfile))
	writeKV("lockfile", lockData)

	for _, name := range depHashSiblingFiles {
		sibRel := depRelPath(spec.Dir, name)
		data, ok, rErr := src.readRegularFile(sibRel)
		if rErr != nil {
			return "", fmt.Errorf("read sibling file %s: %w", sibRel, rErr)
		}
		if ok {
			writeKV("sibling:"+name, data)
		}
	}

	if spec.Dir != "." {
		for _, name := range depHashRootToolchainFiles {
			data, ok, rErr := src.readRegularFile(name)
			if rErr != nil {
				return "", fmt.Errorf("read root toolchain file %s: %w", name, rErr)
			}
			if ok {
				writeKV("root:"+name, data)
			}
		}
	}

	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8]), nil
}

// depsTargetCacheDir returns the flat immutable builder-cache directory:
// <state.root>/deps/<platform>/<repo-key>/<target-id>.
func depsTargetCacheDir(stateRoot string, linuxPlatform string, sourceRepoPath string, targetID string) string {
	return filepath.Join(stateRoot, "deps", linuxPlatform, uniquePathKey(sourceRepoPath), targetID)
}

func readDepManifest(entryDir string) (depManifest, error) {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(entryDir, "manifest.json")))
	if err != nil {
		return depManifest{}, err
	}
	var m depManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return depManifest{}, err
	}
	return m, nil
}

func depManifestCompatibleWithSpec(manifest depManifest, spec depTargetSpec) bool {
	if len(manifest.Paths) == 0 {
		return false
	}
	if cleanTargetRelDir(manifest.Dir) != cleanTargetRelDir(spec.Dir) {
		return false
	}
	if cleanTargetRelDir(manifest.Lockfile) != cleanTargetRelDir(spec.Lockfile) {
		return false
	}
	if strings.TrimSpace(manifest.Command) != strings.TrimSpace(spec.Command) {
		return false
	}
	specExcludes := normalizeDepHashList(spec.ExcludeSubdirs)
	if !slices.Equal(normalizeDepHashList(manifest.ExcludeSubdirs), specExcludes) {
		return false
	}

	allowedExplicit := normalizeDepHashList(spec.Paths)
	for _, raw := range manifest.Paths {
		relSlash, err := normalizeDepTreeRelPath(raw)
		if err != nil {
			return false
		}
		if len(allowedExplicit) > 0 {
			if !slices.Contains(allowedExplicit, relSlash) {
				return false
			}
			continue
		}
		if path.Base(relSlash) != "node_modules" {
			return false
		}
		for _, excl := range specExcludes {
			if relSlash == excl || strings.HasPrefix(relSlash, excl+"/") {
				return false
			}
		}
	}
	return true
}

func discoverNodeModulesPaths(rootDir string, excludeSubdirs []string) ([]string, error) {
	canonicalRoot, err := validateRealDirRoot(rootDir)
	if err != nil {
		return nil, err
	}
	rootFS, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", canonicalRoot, err)
	}
	defer func() { _ = rootFS.Close() }()
	return discoverNodeModulesPathsInRoot(rootFS, excludeSubdirs)
}

func discoverNodeModulesPathsInRoot(rootFS *os.Root, excludeSubdirs []string) ([]string, error) {
	excluded := make(map[string]struct{}, len(excludeSubdirs))
	for _, raw := range excludeSubdirs {
		cleaned := cleanTargetRelDir(raw)
		if cleaned != "." {
			excluded[cleaned] = struct{}{}
		}
	}

	var paths []string
	var walk func(curRoot *os.Root, rel string) error
	walk = func(curRoot *os.Root, rel string) error {
		entries, err := readDirInRoot(curRoot)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == ".git" || name == ".venv" || name == "target" || name == "dist" || name == "build" {
				continue
			}
			if err := validateRootEntryName(name); err != nil {
				continue
			}
			info, lstatErr := curRoot.Lstat(name)
			if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				continue
			}
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			if _, skip := excluded[childRel]; skip {
				continue
			}
			if name == "node_modules" {
				paths = append(paths, childRel)
				continue
			}
			childRoot, openErr := openRealSubdirRoot(curRoot, name, "node_modules discovery directory")
			if openErr != nil {
				return openErr
			}
			walkErr := walk(childRoot, childRel)
			_ = childRoot.Close()
			if walkErr != nil {
				return walkErr
			}
		}
		return nil
	}
	if err := walk(rootFS, ""); err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

func normalizeDepTreeRelPath(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("invalid dep path %q", rel)
	}
	cleaned := path.Clean(filepath.ToSlash(trimmed))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("invalid dep path %q", rel)
	}
	if hasGitPathSegment(cleaned) {
		return "", fmt.Errorf("dep path %q must not reference .git", rel)
	}
	return cleaned, nil
}

func applyDepCacheToWorktree(entryDir string, manifest depManifest, targetRoot string) error {
	canonicalTargetRoot, err := validateRealDirRoot(targetRoot)
	if err != nil {
		return fmt.Errorf("validate dep target root %s: %w", targetRoot, err)
	}
	dstRootFS, err := os.OpenRoot(canonicalTargetRoot)
	if err != nil {
		return fmt.Errorf("open dep target root %s: %w", canonicalTargetRoot, err)
	}
	defer func() { _ = dstRootFS.Close() }()

	treeRootDir := filepath.Join(entryDir, "tree")
	treeRootFS, err := openRealDirRoot(treeRootDir, "dep cache tree")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open dep cache tree %s: %w", treeRootDir, err)
	}
	defer func() { _ = treeRootFS.Close() }()

	for _, rel := range manifest.Paths {
		relSlash, normErr := normalizeDepTreeRelPath(rel)
		if normErr != nil {
			if hasGitPathSegment(rel) {
				return fmt.Errorf("refuse dep target path %s: %w", rel, normErr)
			}
			continue
		}
		srcSubRoot, srcErr := openRealSubpathRoot(treeRootFS, relSlash, "cached dep path")
		if errors.Is(srcErr, os.ErrNotExist) {
			continue
		}
		if srcErr != nil {
			return fmt.Errorf("invalid cached dep path %s: %w", rel, srcErr)
		}
		applyErr := applySingleDepPathBetweenRoots(srcSubRoot, dstRootFS, relSlash)
		_ = srcSubRoot.Close()
		if applyErr != nil {
			return fmt.Errorf("apply cached dep path %s: %w", rel, applyErr)
		}
	}
	return nil
}

func removeDirInRootForceWritable(parent *os.Root, name string) error {
	if err := parent.RemoveAll(name); err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	} else if !errors.Is(err, os.ErrPermission) {
		return err
	}
	makeDirsWritableInRoot(parent, name)
	return parent.RemoveAll(name)
}

func applySingleDepPathBetweenRoots(srcSubRoot *os.Root, dstRootFS *os.Root, relSlash string) error {
	srcInfo, err := srcSubRoot.Lstat(".")
	if err != nil {
		return err
	}
	origMode := srcInfo.Mode().Perm()
	if origMode == 0 {
		origMode = 0o750
	}
	workMode := origMode | 0o700

	parentRel := path.Dir(relSlash)
	leafName := path.Base(relSlash)
	if err := validateRootEntryName(leafName); err != nil {
		return err
	}

	dstParentRoot := dstRootFS
	if parentRel != "." {
		sub, err := ensureDirInRootMode(dstRootFS, parentRel, 0o750)
		if err != nil {
			return fmt.Errorf("prepare parent for %s: %w", relSlash, err)
		}
		defer func() { _ = sub.Close() }()
		dstParentRoot = sub
	}

	if existing, lstatErr := dstParentRoot.Lstat(leafName); lstatErr == nil {
		if existing.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination %q traverses symlink component %q", relSlash, leafName)
		}
		if rmErr := removeDirInRootForceWritable(dstParentRoot, leafName); rmErr != nil {
			return fmt.Errorf("clear existing %q: %w", relSlash, rmErr)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}

	if err := dstParentRoot.Mkdir(leafName, workMode); err != nil {
		return fmt.Errorf("create %q: %w", relSlash, err)
	}
	dstLeafRoot, err := openRealSubdirRoot(dstParentRoot, leafName, "dep target directory")
	if err != nil {
		return err
	}
	defer func() { _ = dstLeafRoot.Close() }()

	if err := cloneTreeBetweenRootsWithOptions(srcSubRoot, dstLeafRoot, relSlash, true); err != nil {
		return err
	}
	if err := dstLeafRoot.Chmod(".", origMode); err != nil {
		return err
	}
	return nil
}

func captureDepCacheFromWorktree(targetCacheDir string, spec depTargetSpec, cacheHash string, targetRoot string) error {
	canonicalTargetRoot, err := validateRealDirRoot(targetRoot)
	if err != nil {
		return fmt.Errorf("validate dep target root %s: %w", targetRoot, err)
	}
	srcRootFS, err := os.OpenRoot(canonicalTargetRoot)
	if err != nil {
		return fmt.Errorf("open dep target root %s: %w", canonicalTargetRoot, err)
	}
	defer func() { _ = srcRootFS.Close() }()

	relPaths := spec.Paths
	if len(relPaths) == 0 {
		discovered, err := discoverNodeModulesPathsInRoot(srcRootFS, spec.ExcludeSubdirs)
		if err != nil {
			return fmt.Errorf("discover node_modules in %s: %w", targetRoot, err)
		}
		relPaths = discovered
	}
	if len(relPaths) == 0 {
		return nil
	}

	if err := os.MkdirAll(targetCacheDir, 0o700); err != nil {
		return fmt.Errorf("create dep cache directory %s: %w", targetCacheDir, err)
	}
	tmpDir, err := os.MkdirTemp(targetCacheDir, cacheHash+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp dep cache dir: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = removeAllWithRetry(tmpDir)
		}
	}()

	treeRootDir := filepath.Join(tmpDir, "tree")
	if err := os.MkdirAll(treeRootDir, 0o700); err != nil {
		return fmt.Errorf("create dep cache tree dir: %w", err)
	}
	dstTreeRootFS, err := openRealDirRoot(treeRootDir, "dep cache staging tree")
	if err != nil {
		return err
	}
	defer func() { _ = dstTreeRootFS.Close() }()

	var captured []string
	for _, rel := range relPaths {
		relSlash, normErr := normalizeDepTreeRelPath(rel)
		if normErr != nil {
			if hasGitPathSegment(rel) {
				return fmt.Errorf("refuse dep capture path %s: %w", rel, normErr)
			}
			continue
		}
		srcSubRoot, srcErr := openRealSubpathRoot(srcRootFS, relSlash, "dep capture path")
		if errors.Is(srcErr, os.ErrNotExist) {
			continue
		}
		if srcErr != nil {
			return fmt.Errorf("refuse dep capture path %s: %w", rel, srcErr)
		}
		snapErr := applySingleDepPathBetweenRoots(srcSubRoot, dstTreeRootFS, relSlash)
		_ = srcSubRoot.Close()
		if snapErr != nil {
			return fmt.Errorf("snapshot dep path %s: %w", rel, snapErr)
		}
		captured = append(captured, relSlash)
	}
	if len(captured) == 0 {
		return nil
	}

	manifest := depManifest{
		TargetID:       spec.ID,
		Dir:            spec.Dir,
		Lockfile:       spec.Lockfile,
		Command:        spec.Command,
		Hash:           cacheHash,
		Paths:          captured,
		ExcludeSubdirs: normalizeDepHashList(spec.ExcludeSubdirs),
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWritePrivateFile(filepath.Join(tmpDir, "manifest.json"), manifestData); err != nil {
		return err
	}

	finalDir := filepath.Join(targetCacheDir, cacheHash)
	if _, err := os.Stat(finalDir); err == nil {
		return nil
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return fmt.Errorf("promote dep cache %s: %w", finalDir, err)
	}
	cleanupTmp = false
	return nil
}

// hydrateRepoDepsInStage hydrates dependencies into a host-private staged
// repository directory BEFORE atomic publication into <session>/workspace:
//   - On an exact cache hit, CoW-clones straight from <state.root>/deps.
//   - On a cache miss (when online, writable profile, and runtime available),
//     runs the install in a credential-free throwaway builder container via
//     rt.RunEphemeral, atomically promotes the output into <state.root>/deps,
//     and CoW-clones into the staged repo.
//
// Interactive session containers NEVER write back into <state.root>/deps.
func (a *App) hydrateRepoDepsInStage(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	stagedRepoPath string,
	repo attachedRepo,
	noDeps bool,
) error {
	if noDeps || !cfg.DepsAutoEnabled() {
		return nil
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return err
	}
	if !supportsCoW(stateRoot) {
		a.verbosef("state root %s does not support copy-on-write; skipping CoW dependency caching", stateRoot)
		return nil
	}

	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return err
	}
	stagedRepo := repo
	stagedRepo.WorktreePath = stagedRepoPath
	repoProjectCfg, rawBytes, _, err := loadAttachedRepoProjectConfigWithRaw(ctx, stagedRepo)
	if err != nil {
		return err
	}
	repoTrusted, err := isRepoTrustedForDeps(ctx, store, cfg, repo.SourcePath, rawBytes)
	if err != nil {
		return err
	}
	specs, err := resolveRepoDepTargetsForTrust(stagedRepoPath, repoProjectCfg, repoTrusted)
	if err != nil {
		return fmt.Errorf("resolve dependency targets for %s: %w", repo.Name, err)
	}
	if len(specs) == 0 {
		return nil
	}

	imageKey := resolveImageKeyForDeps(ctx, rt, session.Image)
	linuxPlatform := currentTargetLinuxPlatform()
	canBuild := !profile.ReadOnlyWorkspace && !session.Offline && profile.Network != networkNone && rt != nil

	for _, spec := range specs {
		if err := a.hydrateSingleDepTargetInStage(ctx, cfg, rt, profile, stateRoot, linuxPlatform, imageKey, session, stagedRepoPath, repo, spec, repoTrusted, canBuild); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) hydrateSingleDepTargetInStage(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	profile resolvedProfile,
	stateRoot string,
	linuxPlatform string,
	imageKey string,
	session sessionRecord,
	stagedRepoPath string,
	repo attachedRepo,
	spec depTargetSpec,
	repoTrusted bool,
	canBuild bool,
) error {
	targetRoot := depTargetRootDir(stagedRepoPath, spec.Dir)
	if spec.Dir != "" && spec.Dir != "." {
		if hasGitPathSegment(spec.Dir) {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("validate dep target dir %s for %s: path must not reference .git", spec.Dir, repo.Name), nil)
		}
		validatedTargetRoot, targetErr := validateSubpathNoSymlinks(stagedRepoPath, spec.Dir, true)
		if targetErr != nil {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("validate dep target dir %s for %s: %v", spec.Dir, repo.Name, targetErr), targetErr)
		}
		targetRoot = validatedTargetRoot
	}

	containerWorkdir := containerDepTargetWorkdir(session, repo, spec.Dir)
	cacheHash, err := computeDepCacheHash(stagedRepoPath, spec, containerWorkdir, imageKey)
	if err != nil {
		return fmt.Errorf("hash dep target %s (%s) for %s: %w", spec.ID, spec.Lockfile, repo.Name, err)
	}

	targetCacheDir := depsTargetCacheDir(stateRoot, linuxPlatform, repo.SourcePath, spec.ID)
	unlock, err := acquireFileLock(filepath.Join(targetCacheDir, ".deps.lock"))
	if err != nil {
		return err
	}
	defer unlock()

	exactDir := filepath.Join(targetCacheDir, cacheHash)
	if manifest, mErr := readDepManifest(exactDir); mErr == nil && depManifestCompatibleWithSpec(manifest, spec) {
		a.verbosef("deps hit for %s/%s (%s); CoW-cloning into staging", repo.Name, spec.ID, cacheHash)
		if applyErr := applyDepCacheToWorktree(exactDir, manifest, targetRoot); applyErr != nil {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("apply cached deps %s for %s: %v", spec.ID, repo.Name, applyErr), applyErr)
		}
		now := time.Now()
		_ = os.Chtimes(exactDir, now, now)
		return nil
	}

	if !canBuild {
		a.verbosef("deps miss for %s/%s (%s); skipping builder container (offline, read-only, or runtime unavailable)", repo.Name, spec.ID, cacheHash)
		return nil
	}

	a.verbosef("deps miss for %s/%s (%s); building in credential-free throwaway container", repo.Name, spec.ID, cacheHash)
	if buildErr := a.buildDepTargetInEphemeralBuilder(ctx, cfg, rt, profile, stateRoot, session, stagedRepoPath, repo, spec, targetCacheDir, cacheHash, repoTrusted); buildErr != nil {
		_, _ = fmt.Fprintf(a.errOut, "warning: dependency caching for %s/%s (%q) failed (%v); continuing without cache\n", repo.Name, spec.ID, spec.Command, buildErr)
		return nil
	}

	if manifest, mErr := readDepManifest(exactDir); mErr == nil && depManifestCompatibleWithSpec(manifest, spec) {
		if applyErr := applyDepCacheToWorktree(exactDir, manifest, targetRoot); applyErr != nil {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("apply built deps %s for %s: %v", spec.ID, repo.Name, applyErr), applyErr)
		}
		now := time.Now()
		_ = os.Chtimes(exactDir, now, now)
	}
	return nil
}

func (a *App) buildDepTargetInEphemeralBuilder(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	profile resolvedProfile,
	stateRoot string,
	session sessionRecord,
	stagedRepoPath string,
	repo attachedRepo,
	spec depTargetSpec,
	targetCacheDir string,
	cacheHash string,
	repoTrusted bool,
) error {
	depsRoot := filepath.Join(stateRoot, "deps")
	if err := os.MkdirAll(depsRoot, 0o700); err != nil {
		return fmt.Errorf("create deps root: %w", err)
	}
	buildBase, err := os.MkdirTemp(depsRoot, ".build-*")
	if err != nil {
		return fmt.Errorf("create dep builder temp dir: %w", err)
	}
	defer func() { _ = removeAllWithRetry(buildBase) }()

	buildRepoPath := filepath.Join(buildBase, "repo")
	if err := cloneTreeCoW(stagedRepoPath, buildRepoPath); err != nil {
		return fmt.Errorf("stage builder checkout: %w", err)
	}

	containerRepoPath := containerRepoWorkdir(session, repo)
	containerWorkdir := containerDepTargetWorkdir(session, repo, spec.Dir)
	containerHome := strings.TrimSpace(session.ContainerHome)
	if containerHome == "" {
		containerHome = defaultContainerHome
	}
	shell := strings.TrimSpace(session.Shell)
	if shell == "" {
		shell = "/bin/bash"
	}
	image := strings.TrimSpace(session.Image)
	if image == "" && cfg != nil {
		image = cfg.Container.BaseImage
	}

	mounts := []mountSpec{
		{Source: buildRepoPath, Target: containerRepoPath, ReadOnly: false},
	}

	// Mount ONLY OS-safe package caches (zero SSH, zero host home, zero agent mounts).
	var cacheRoot string
	if cfg != nil {
		cacheRoot, _ = cfg.CacheRootPath()
	}
	builderProfile := profile
	if !repoTrusted {
		builderProfile.IsolateHostAgentState = true
	}
	hostHome, _ := os.UserHomeDir()
	cacheMounts, cacheEnv := discoverHostCacheMounts(cacheMountOptions{
		HostHome:          hostHome,
		CacheRootOverride: cacheRoot,
		StateRoot:         stateRoot,
		GOOS:              runtime.GOOS,
		Profile:           builderProfile,
		ContainerHome:     containerHome,
	})
	mounts = append(mounts, cacheMounts...)

	sessionMiseDataDir := path.Join(containerHome, ".local", "share", "mise")
	env := []string{
		"HOME=" + containerHome,
		"MISE_SYSTEM_DATA_DIR=" + containerMiseDataDir,
		"MISE_DATA_DIR=" + sessionMiseDataDir,
		"MISE_STATE_DIR=" + path.Join(containerHome, ".local", "state", "mise"),
		"PATH=" + path.Join(sessionMiseDataDir, "shims") + ":" + path.Join(containerMiseDataDir, "shims") + ":/usr/local/bin:/usr/bin:/bin",
	}
	if repoTrusted {
		env = append(env, "MISE_TRUSTED_CONFIG_PATHS="+containerRepoPath+":"+containerHome+":"+containerMiseDataDir)
	} else {
		env = append(env,
			"MISE_TRUSTED_CONFIG_PATHS="+containerHome+":"+containerMiseDataDir,
			"MISE_IGNORED_CONFIG_PATHS="+containerRepoPath,
		)
	}
	env = append(env, cacheEnv...)

	builderSpec := containerEphemeralSpec{
		Image:        image,
		User:         containerUserForOS(rt.Name(), runtime.GOOS, os.Getuid(), os.Getgid()),
		Workdir:      containerWorkdir,
		Network:      networkDefault,
		ReadOnlyRoot: true,
		PidsLimit:    defaultPidsLimit,
		Mounts:       mounts,
		Tmpfs:        []string{"/tmp", "/var/tmp", containerHome},
		Env:          env,
		Command:      []string{shell, "-lc", spec.Command},
	}

	if err := rt.RunEphemeral(ctx, builderSpec, a.errOut, a.errOut); err != nil {
		return err
	}

	builtTargetRoot := buildRepoPath
	if spec.Dir != "" && spec.Dir != "." {
		validatedTargetRoot, targetErr := validateSubpathNoSymlinks(buildRepoPath, spec.Dir, true)
		if targetErr != nil {
			return fmt.Errorf("validate built dep target dir %s: %w", spec.Dir, targetErr)
		}
		builtTargetRoot = validatedTargetRoot
	}
	return captureDepCacheFromWorktree(targetCacheDir, spec, cacheHash, builtTargetRoot)
}

// pruneTargetDepCache removes abandoned temp dirs (>10m old) and cached entries
// older than olderThan while preserving the most recently used entry per target
// unless allDeps is true.
func pruneTargetDepCache(targetCacheDir string, olderThan time.Duration, allDeps bool, dryRun bool) []string {
	entries, err := os.ReadDir(targetCacheDir)
	if err != nil {
		return nil
	}
	type depEntry struct {
		path    string
		modTime time.Time
	}
	var valid []depEntry
	var pruned []string
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(targetCacheDir, name)
		if strings.Contains(name, ".tmp-") {
			if info, infoErr := entry.Info(); infoErr == nil && time.Since(info.ModTime()) > 10*time.Minute {
				if dryRun || removeAllWithRetry(full) == nil {
					pruned = append(pruned, full)
				}
			}
			continue
		}
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		valid = append(valid, depEntry{path: full, modTime: info.ModTime()})
	}
	if len(valid) == 0 {
		return pruned
	}
	sort.Slice(valid, func(i, j int) bool {
		return valid[i].modTime.After(valid[j].modTime)
	})

	startIdx := 1
	if allDeps {
		startIdx = 0
	}
	for _, candidate := range valid[startIdx:] {
		if allDeps || time.Since(candidate.modTime) > olderThan {
			if dryRun || removeAllWithRetry(candidate.path) == nil {
				pruned = append(pruned, candidate.path)
			}
		}
	}
	return pruned
}

// pruneAllDeps walks flat <stateRoot>/deps/<platform>/<repo-key>/<target-id>/
// entries, pruning expired entries and abandoned temp/build directories.
func pruneAllDeps(stateRoot string, olderThan time.Duration, allDeps bool, dryRun bool) []string {
	depsRoot := filepath.Join(stateRoot, "deps")
	archEntries, err := os.ReadDir(depsRoot)
	if err != nil {
		return nil
	}
	var pruned []string
	for _, archEntry := range archEntries {
		name := archEntry.Name()
		full := filepath.Join(depsRoot, name)
		if strings.HasPrefix(name, ".build-") {
			if info, infoErr := archEntry.Info(); infoErr == nil && time.Since(info.ModTime()) > 10*time.Minute {
				if dryRun || removeAllWithRetry(full) == nil {
					pruned = append(pruned, full)
				}
			}
			continue
		}
		if !archEntry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		repos, rErr := os.ReadDir(full)
		if rErr != nil {
			continue
		}
		for _, repoEntry := range repos {
			if !repoEntry.IsDir() {
				continue
			}
			repoDir := filepath.Join(full, repoEntry.Name())
			targets, tErr := os.ReadDir(repoDir)
			if tErr != nil {
				continue
			}
			for _, targetEntry := range targets {
				if !targetEntry.IsDir() {
					continue
				}
				targetDir := filepath.Join(repoDir, targetEntry.Name())
				unlock, lockErr := acquireFileLock(filepath.Join(targetDir, ".deps.lock"))
				if lockErr == nil {
					pruned = append(pruned, pruneTargetDepCache(targetDir, olderThan, allDeps, dryRun)...)
					unlock()
				}
			}
		}
	}
	sort.Strings(pruned)
	return pruned
}

const (
	depPlanStatusHit               = "hit"
	depPlanStatusColdMiss          = "cold_miss"
	depPlanStatusDisabled          = "disabled"
	depPlanStatusUnsupported       = "unsupported"
	depPlanStatusReadOnlyWorkspace = "readonly_workspace"
)

type depPlanItem struct {
	Repo   string `json:"repo"`
	Target string `json:"target"`
	Status string `json:"status"`
}

type plannedDepRepo struct {
	Name               string
	SourcePath         string
	ContainerWorkdir   string
	BaseCommit         string
	HasPreloadedConfig bool
	ProjectCfg         ProjectConfig
	RawProjectCfg      []byte
}

func currentTargetLinuxPlatform() string {
	return targetLinuxPlatformForArch(runtime.GOARCH)
}

func resolveImageKeyForDeps(ctx context.Context, rt containerRuntime, image string) string {
	imageKey := strings.TrimSpace(image)
	if rt != nil && imageKey != "" {
		if id, err := rt.ImageID(ctx, imageKey); err == nil && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return imageKey
}

func planDepsForRepos(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	profile resolvedProfile,
	imageKey string,
	repos []plannedDepRepo,
	noDeps bool,
) ([]depPlanItem, error) {
	items := make([]depPlanItem, 0)
	if len(repos) == 0 {
		return items, nil
	}
	globalDisabled := noDeps || !cfg.DepsAutoEnabled()
	cowSupported := false
	if !globalDisabled {
		cowSupported = supportsCoWReadOnly(stateRoot)
	}
	linuxPlatform := currentTargetLinuxPlatform()

	for _, repo := range repos {
		var src depFileSource = fsDepFileSource{root: repo.SourcePath}
		baseCommit := strings.TrimSpace(repo.BaseCommit)
		if baseCommit != "" {
			resolvedCommit, revErr := gitResolveCommit(ctx, repo.SourcePath, baseCommit)
			if revErr != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeInvalidArgument, revErr)
			}
			baseCommit = resolvedCommit
			src = gitDepFileSource{
				ctx:       ctx,
				repoRoot:  repo.SourcePath,
				commitSHA: baseCommit,
			}
		}
		var repoProjectCfg ProjectConfig
		var rawBytes []byte
		if repo.HasPreloadedConfig {
			repoProjectCfg = repo.ProjectCfg
			rawBytes = repo.RawProjectCfg
		} else if baseCommit != "" {
			var err error
			repoProjectCfg, rawBytes, _, err = loadProjectConfigFromGitCommitWithRaw(ctx, repo.SourcePath, baseCommit)
			if err != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
			}
		} else {
			var err error
			repoProjectCfg, rawBytes, _, err = loadProjectConfigWithRaw(repo.SourcePath)
			if err != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
			}
		}

		repoTrusted, err := isRepoTrustedForDeps(ctx, store, cfg, repo.SourcePath, rawBytes)
		if err != nil {
			return nil, err
		}
		repoDisabled := globalDisabled || (repoProjectCfg.Deps.Enabled != nil && !*repoProjectCfg.Deps.Enabled)
		inspectCfg := repoProjectCfg
		if repoDisabled {
			inspectCfg.Deps.Enabled = nil
		}
		specs, err := resolveRepoDepTargetsFromSourceForTrust(repo.SourcePath, src, inspectCfg, repoTrusted)
		if err != nil {
			return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, fmt.Errorf("resolve dependency targets for %s: %w", repo.Name, err))
		}
		for _, spec := range specs {
			status := depPlanStatusColdMiss
			switch {
			case repoDisabled:
				status = depPlanStatusDisabled
			case !cowSupported:
				status = depPlanStatusUnsupported
			default:
				targetWorkdir := repo.ContainerWorkdir
				if spec.Dir != "" && spec.Dir != "." {
					targetWorkdir = path.Join(targetWorkdir, spec.Dir)
				}
				cacheHash, hashErr := computeDepCacheHashFromSource(src, spec, targetWorkdir, imageKey)
				if hashErr == nil {
					targetCacheDir := depsTargetCacheDir(stateRoot, linuxPlatform, repo.SourcePath, spec.ID)
					exactDir := filepath.Join(targetCacheDir, cacheHash)
					if manifest, mErr := readDepManifest(exactDir); mErr == nil && depManifestCompatibleWithSpec(manifest, spec) {
						status = depPlanStatusHit
					} else if profile.ReadOnlyWorkspace {
						status = depPlanStatusReadOnlyWorkspace
					}
				} else if profile.ReadOnlyWorkspace {
					status = depPlanStatusReadOnlyWorkspace
				}
			}
			items = append(items, depPlanItem{
				Repo:   repo.Name,
				Target: spec.ID,
				Status: status,
			})
		}
	}
	return items, nil
}
