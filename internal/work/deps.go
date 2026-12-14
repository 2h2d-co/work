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
	"sort"
	"strings"
	"time"
)

type depTargetSpec struct {
	ID             string
	Manager        string
	Dir            string // "." for repo root or slash-separated relative subdir
	Lockfile       string // slash-separated path relative to Dir
	Command        string
	Paths          []string // paths relative to Dir; empty means discoverNodeModulesPaths
	Explicit       bool
	ExcludeSubdirs []string // relative subdirs (relative to Dir) excluded from node_modules discovery
}

type depManifest struct {
	TargetID  string   `json:"target_id"`
	Dir       string   `json:"dir"`
	Lockfile  string   `json:"lockfile"`
	Command   string   `json:"command"`
	Hash      string   `json:"hash"`
	Paths     []string `json:"paths"`
	CreatedAt string   `json:"created_at"`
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
	"mise.lock",
	".python-version",
	"package.json",
	"pyproject.toml",
}

var depHashRootToolchainFiles = []string{
	"mise.toml",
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

func containerDepTargetWorkdir(session sessionRecord, repo attachedRepo, relDir string) string {
	base := containerRepoWorkdir(session, repo)
	if relDir == "" || relDir == "." {
		return base
	}
	return path.Join(base, relDir)
}

func inferBuiltinByLockfile(lockfile string) (builtinDepManager, bool) {
	base := path.Base(filepath.ToSlash(strings.TrimSpace(lockfile)))
	for _, mgr := range builtinDepManagers {
		if mgr.lockfile == base {
			return mgr, true
		}
	}
	return builtinDepManager{}, false
}

type depFileSource interface {
	hasDir(relSlash string) bool
	hasRegularFile(relSlash string) bool
	readRegularFile(relSlash string) ([]byte, bool, error)
}

type fsDepFileSource struct {
	root string
}

func (s fsDepFileSource) hasDir(relSlash string) bool {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		info, err := os.Stat(s.root)
		return err == nil && info.IsDir()
	}
	info, err := os.Stat(filepath.Join(s.root, filepath.FromSlash(cleaned)))
	return err == nil && info.IsDir()
}

func (s fsDepFileSource) hasRegularFile(relSlash string) bool {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return false
	}
	info, err := os.Stat(filepath.Join(s.root, filepath.FromSlash(cleaned)))
	return err == nil && info.Mode().IsRegular()
}

func (s fsDepFileSource) readRegularFile(relSlash string) ([]byte, bool, error) {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." {
		return nil, false, nil
	}
	fullPath := filepath.Join(s.root, filepath.FromSlash(cleaned))
	if info, sErr := os.Stat(fullPath); sErr == nil && info.Mode().IsRegular() {
		data, err := os.ReadFile(filepath.Clean(fullPath))
		if err != nil {
			return nil, false, err
		}
		return data, true, nil
	}
	return nil, false, nil
}

type gitRefDepFileSource struct {
	ctx      context.Context
	repoRoot string
	commit   string
}

func gitTreeEntryAtCommit(ctx context.Context, repoRoot string, commit string, relSlash string, dirOnly bool) (string, string, bool) {
	cleaned := cleanTargetRelDir(relSlash)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "", false
	}
	args := []string{"ls-tree"}
	if dirOnly {
		args = append(args, "-d")
	}
	args = append(args, commit, "--", cleaned)
	out, _, err := runGitCapture(ctx, repoRoot, args...)
	if err != nil || strings.TrimSpace(out) == "" {
		return "", "", false
	}
	line, _, _ := strings.Cut(out, "\n")
	meta, _, hasTab := strings.Cut(line, "\t")
	if !hasTab {
		return "", "", false
	}
	fields := strings.Fields(meta)
	if len(fields) < 2 {
		return "", "", false
	}
	return fields[0], fields[1], true
}

func (s gitRefDepFileSource) hasDir(relSlash string) bool {
	if cleanTargetRelDir(relSlash) == "." {
		return true
	}
	_, objType, ok := gitTreeEntryAtCommit(s.ctx, s.repoRoot, s.commit, relSlash, true)
	return ok && objType == "tree"
}

func (s gitRefDepFileSource) hasRegularFile(relSlash string) bool {
	mode, objType, ok := gitTreeEntryAtCommit(s.ctx, s.repoRoot, s.commit, relSlash, false)
	return ok && objType == "blob" && mode != "120000"
}

func (s gitRefDepFileSource) readRegularFile(relSlash string) ([]byte, bool, error) {
	if !s.hasRegularFile(relSlash) {
		return nil, false, nil
	}
	cleaned := cleanTargetRelDir(relSlash)
	raw, err := runGitRaw(s.ctx, s.repoRoot, "show", s.commit+":"+cleaned)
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

// resolveRepoDepTargets resolves all dependency caching targets for an attached
// repository using untrusted safe defaults (e.g. `uv sync ... --no-build`).
func resolveRepoDepTargets(repoRoot string, projectCfg ProjectConfig) ([]depTargetSpec, error) {
	return resolveRepoDepTargetsFromSourceForTrust(repoRoot, fsDepFileSource{root: repoRoot}, projectCfg, false)
}

// resolveRepoDepTargetsForTrust resolves all dependency caching targets for an
// attached repository, supporting polyglot root lockfiles (pnpm, npm, uv) and
// custom or auto-detected subproject targets from work.toml [deps]. For
// untrusted repositories, built-in `uv` targets append `--no-build` so sdist
// build backends cannot execute arbitrary code during auto-hydration.
func resolveRepoDepTargetsForTrust(repoRoot string, projectCfg ProjectConfig, repoTrusted bool) ([]depTargetSpec, error) {
	return resolveRepoDepTargetsFromSourceForTrust(repoRoot, fsDepFileSource{root: repoRoot}, projectCfg, repoTrusted)
}

func resolveRepoDepTargetsFromSourceForTrust(repoRoot string, src depFileSource, projectCfg ProjectConfig, repoTrusted bool) ([]depTargetSpec, error) {
	if projectCfg.Deps.Enabled != nil && !*projectCfg.Deps.Enabled {
		return nil, nil
	}

	var specs []depTargetSpec

	// 1. Auto-detected root managers (pnpm, npm, uv), honoring [deps.auto.<mgr>].
	for _, mgr := range builtinDepManagers {
		override, hasOverride := projectCfg.Deps.Auto[mgr.name]
		if hasOverride && override.Enabled != nil && !*override.Enabled {
			continue
		}

		lockfile := mgr.lockfile
		command := builtinDepCommand(mgr, repoTrusted)
		paths := append([]string(nil), mgr.paths...)
		explicit := false

		if hasOverride {
			if strings.TrimSpace(override.Lockfile) != "" {
				lockfile = filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(override.Lockfile))))
				explicit = true
			}
			if strings.TrimSpace(override.Command) != "" {
				command = strings.TrimSpace(override.Command)
				explicit = true
			}
			if len(override.Paths) > 0 {
				paths = append([]string(nil), override.Paths...)
			}
		}

		if !src.hasRegularFile(lockfile) {
			continue
		}
		specs = append(specs, depTargetSpec{
			ID:       "auto-" + mgr.name,
			Manager:  mgr.name,
			Dir:      ".",
			Lockfile: lockfile,
			Command:  command,
			Paths:    paths,
			Explicit: explicit,
		})
	}

	// 2. Named targets from [deps.targets.<name>].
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

		lockfile := strings.TrimSpace(tcfg.Lockfile)
		command := strings.TrimSpace(tcfg.Command)

		if lockfile == "" && command == "" {
			// Auto-detect all matching lockfiles inside the subproject directory.
			var detected []depTargetSpec
			for _, mgr := range builtinDepManagers {
				if src.hasRegularFile(depRelPath(relDir, mgr.lockfile)) {
					paths := append([]string(nil), mgr.paths...)
					if len(tcfg.Paths) > 0 {
						paths = append([]string(nil), tcfg.Paths...)
					}
					detected = append(detected, depTargetSpec{
						ID:       "target-" + name,
						Manager:  mgr.name,
						Dir:      relDir,
						Lockfile: mgr.lockfile,
						Command:  builtinDepCommand(mgr, repoTrusted),
						Paths:    paths,
						Explicit: true,
					})
				}
			}
			if len(detected) > 1 {
				for i := range detected {
					detected[i].ID = "target-" + name + "-" + detected[i].Manager
				}
			}
			specs = append(specs, detected...)
			continue
		}

		if lockfile != "" && command == "" {
			mgr, known := inferBuiltinByLockfile(lockfile)
			if !known {
				continue
			}
			command = builtinDepCommand(mgr, repoTrusted)
			if len(tcfg.Paths) == 0 && len(mgr.paths) > 0 {
				tcfg.Paths = append([]string(nil), mgr.paths...)
			}
		}
		if lockfile == "" || command == "" {
			continue
		}
		cleanLock := filepath.ToSlash(filepath.Clean(filepath.FromSlash(lockfile)))
		if !src.hasRegularFile(depRelPath(relDir, cleanLock)) {
			continue
		}
		mgrName := "custom"
		if inferred, ok := inferBuiltinByLockfile(cleanLock); ok {
			mgrName = inferred.name
		}
		specs = append(specs, depTargetSpec{
			ID:       "target-" + name,
			Manager:  mgrName,
			Dir:      relDir,
			Lockfile: cleanLock,
			Command:  command,
			Paths:    append([]string(nil), tcfg.Paths...),
			Explicit: true,
		})
	}

	// Compute ExcludeSubdirs so parent targets (especially root pnpm/npm) do not
	// capture node_modules inside subdirectories owned by separate configured targets.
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

	// Deterministic execution order: root (".") targets first, then subdirs,
	// sorted alphabetically by target ID.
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

func isNpmCleanInstallCommand(command string) bool {
	fields := strings.Fields(strings.TrimSpace(command))
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "npm" && fields[i+1] == "ci" {
			return true
		}
	}
	return false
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

// computeDepCacheHash hashes every input that affects installed dependency
// artifacts: lockfile contents, relative target dir, canonical container
// workdir (important for Python .venv shebangs/.pth), image ID or image name,
// install command, target paths, excluded subdirs, and sibling
// toolchain/manifest files when present.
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

	writeKV("version", []byte("deps-v2"))
	writeKV("dir", []byte(spec.Dir))
	writeKV("workdir", []byte(containerWorkdir))
	writeKV("image", []byte(strings.TrimSpace(imageKey)))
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

func findLatestDepDir(targetCacheDir string, excludeHash string) (string, depManifest, bool) {
	entries, err := os.ReadDir(targetCacheDir)
	if err != nil {
		return "", depManifest{}, false
	}
	type candidate struct {
		dir     string
		modTime time.Time
		m       depManifest
	}
	var found []candidate
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || strings.Contains(name, ".tmp-") || name == excludeHash {
			continue
		}
		dir := filepath.Join(targetCacheDir, name)
		m, mErr := readDepManifest(dir)
		if mErr != nil || len(m.Paths) == 0 {
			continue
		}
		info, iErr := entry.Info()
		if iErr != nil {
			continue
		}
		found = append(found, candidate{dir: dir, modTime: info.ModTime(), m: m})
	}
	if len(found) == 0 {
		return "", depManifest{}, false
	}
	sort.Slice(found, func(i, j int) bool {
		return found[i].modTime.After(found[j].modTime)
	})
	return found[0].dir, found[0].m, true
}

// discoverNodeModulesPaths finds all relative node_modules directories inside
// rootDir (supporting pnpm/npm monorepos without recursing inside any
// node_modules directory or inside subdirectories owned by separate targets).
func discoverNodeModulesPaths(rootDir string, excludeSubdirs []string) ([]string, error) {
	excluded := make(map[string]struct{}, len(excludeSubdirs))
	for _, raw := range excludeSubdirs {
		cleaned := cleanTargetRelDir(raw)
		if cleaned != "." {
			excluded[cleaned] = struct{}{}
		}
	}

	var paths []string
	var walk func(rel string) error
	walk = func(rel string) error {
		abs := rootDir
		if rel != "" {
			abs = filepath.Join(rootDir, filepath.FromSlash(rel))
		}
		entries, err := os.ReadDir(abs)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == ".git" || name == ".venv" || name == "target" || name == "dist" || name == "build" {
				continue
			}
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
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
			if err := walk(childRel); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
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

	treeRoot := filepath.Join(entryDir, "tree")
	for _, rel := range manifest.Paths {
		cleaned := filepath.Clean(filepath.FromSlash(rel))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		src, srcErr := validateSubpathNoSymlinks(treeRoot, cleaned, true)
		if errors.Is(srcErr, os.ErrNotExist) {
			continue
		}
		if srcErr != nil {
			return fmt.Errorf("invalid cached dep path %s: %w", rel, srcErr)
		}
		dst, dstErr := validateSubpathNoSymlinks(canonicalTargetRoot, cleaned, false)
		if dstErr != nil {
			return fmt.Errorf("refuse dep target path %s: %w", rel, dstErr)
		}
		if err := dstRootFS.RemoveAll(cleaned); err != nil {
			return fmt.Errorf("clear existing %s: %w", dst, err)
		}
		if parentRel := filepath.Dir(cleaned); parentRel != "." {
			if mkErr := dstRootFS.MkdirAll(parentRel, 0o750); mkErr != nil {
				return fmt.Errorf("create parent for %s: %w", dst, mkErr)
			}
		}
		if err := cloneTreeCoW(src, dst); err != nil {
			return fmt.Errorf("clone cached dep path %s: %w", rel, err)
		}
	}
	return nil
}

func captureDepCacheFromWorktree(targetCacheDir string, spec depTargetSpec, cacheHash string, targetRoot string) error {
	canonicalTargetRoot, err := validateRealDirRoot(targetRoot)
	if err != nil {
		return fmt.Errorf("validate dep target root %s: %w", targetRoot, err)
	}
	relPaths := spec.Paths
	if len(relPaths) == 0 {
		discovered, err := discoverNodeModulesPaths(canonicalTargetRoot, spec.ExcludeSubdirs)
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
			_ = os.RemoveAll(tmpDir)
		}
	}()

	treeRoot := filepath.Join(tmpDir, "tree")
	var captured []string
	for _, rel := range relPaths {
		cleaned := filepath.Clean(filepath.FromSlash(rel))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		src, srcErr := validateSubpathNoSymlinks(canonicalTargetRoot, cleaned, true)
		if errors.Is(srcErr, os.ErrNotExist) {
			continue
		}
		if srcErr != nil {
			return fmt.Errorf("refuse dep capture path %s: %w", rel, srcErr)
		}
		dst := filepath.Join(treeRoot, cleaned)
		if err := cloneTreeCoW(src, dst); err != nil {
			return fmt.Errorf("snapshot dep path %s: %w", rel, err)
		}
		captured = append(captured, filepath.ToSlash(cleaned))
	}
	if len(captured) == 0 {
		return nil
	}

	manifest := depManifest{
		TargetID:  spec.ID,
		Dir:       spec.Dir,
		Lockfile:  spec.Lockfile,
		Command:   spec.Command,
		Hash:      cacheHash,
		Paths:     captured,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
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
		// Another process already promoted this exact hash while we built; discard temp copy.
		return nil
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return fmt.Errorf("promote dep cache %s: %w", finalDir, err)
	}
	cleanupTmp = false
	return nil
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
				if dryRun || os.RemoveAll(full) == nil {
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
			if dryRun || os.RemoveAll(candidate.path) == nil {
				pruned = append(pruned, candidate.path)
			}
		}
	}
	return pruned
}

// pruneAllDeps walks <stateRoot>/deps/<platform>/<repo-key>/<target-id>/ and
// prunes expired entries and abandoned temp directories.
func pruneAllDeps(stateRoot string, olderThan time.Duration, allDeps bool, dryRun bool) []string {
	depsRoot := filepath.Join(stateRoot, "deps")
	arches, err := os.ReadDir(depsRoot)
	if err != nil {
		return nil
	}
	var pruned []string
	for _, archEntry := range arches {
		if !archEntry.IsDir() {
			continue
		}
		archDir := filepath.Join(depsRoot, archEntry.Name())
		repos, rErr := os.ReadDir(archDir)
		if rErr != nil {
			continue
		}
		for _, repoEntry := range repos {
			if !repoEntry.IsDir() {
				continue
			}
			repoDir := filepath.Join(archDir, repoEntry.Name())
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

func containerRepoWorkdir(session sessionRecord, repo attachedRepo) string {
	if session.WorkspaceMode == workspaceModeWorktree {
		return session.ContainerProjectPath
	}
	return path.Join(session.ContainerProjectPath, repo.Name)
}

type pendingDepTarget struct {
	repo             attachedRepo
	spec             depTargetSpec
	targetRoot       string
	containerWorkdir string
	cacheHash        string
	targetCacheDir   string
	cfg              *Config
	stateRoot        string
}

// prepareHostDepsForAttachedRepos runs Phase 1 (host-first) of CoW dependency
// hydration before container startup or mount refresh: it resolves dependency
// targets and lockfile/toolchain hashes, acquires per-target locks, and
// CoW-clones exact cache hits directly into the worktree on the host. Any
// cold-miss or near-hit targets are returned for Phase 2 after container start.
func (a *App) prepareHostDepsForAttachedRepos(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
	noDeps bool,
) ([]pendingDepTarget, error) {
	return a.prepareHostDepsForAttachedReposWithStore(ctx, cfg, nil, rt, session, repos, noDeps)
}

func (a *App) prepareHostDepsForAttachedReposWithStore(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
	noDeps bool,
) ([]pendingDepTarget, error) {
	return a.prepareHostDepsForAttachedReposWithRecreate(ctx, cfg, store, rt, session, repos, noDeps, false)
}

func (a *App) prepareHostDepsForAttachedReposWithRecreate(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
	noDeps bool,
	willRecreate bool,
) ([]pendingDepTarget, error) {
	if noDeps || !cfg.DepsAutoEnabled() || len(repos) == 0 {
		return nil, nil
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	if !supportsCoW(stateRoot) {
		a.verbosef("state root %s does not support copy-on-write; skipping CoW dependency caching", stateRoot)
		return nil, nil
	}

	imageKey := resolveSessionImageKeyForDeps(ctx, rt, session, willRecreate)

	var openedStore *stateStore
	defer func() {
		if openedStore != nil {
			_ = openedStore.close()
		}
	}()

	linuxPlatform := currentTargetLinuxPlatform()
	var pending []pendingDepTarget
	for _, repo := range repos {
		repoProjectCfg, rawBytes, _, err := loadProjectConfigWithRaw(repo.SourcePath)
		if err != nil {
			return nil, err
		}
		activeStore := store
		if activeStore == nil && len(rawBytes) > 0 {
			if openedStore == nil {
				openedStore, err = openStateStore(stateRoot)
				if err != nil {
					return nil, err
				}
			}
			activeStore = openedStore
		}
		if projectConfigHasCustomDepCommands(repoProjectCfg) {
			if err := requireTrustedProjectConfig(ctx, activeStore, cfg, repo.SourcePath, rawBytes); err != nil {
				return nil, wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
			}
		}
		repoTrusted, err := isRepoTrustedForDeps(ctx, activeStore, cfg, repo.SourcePath, rawBytes)
		if err != nil {
			return nil, err
		}
		specs, err := resolveRepoDepTargetsForTrust(repo.WorktreePath, repoProjectCfg, repoTrusted)
		if err != nil {
			return nil, fmt.Errorf("resolve dependency targets for %s: %w", repo.Name, err)
		}
		for _, spec := range specs {
			item, hit, err := a.prepareHostDepTarget(stateRoot, linuxPlatform, imageKey, session, repo, spec)
			if err != nil {
				return nil, err
			}
			if !hit {
				item.cfg = cfg
				item.stateRoot = stateRoot
				pending = append(pending, item)
			}
		}
	}
	return pending, nil
}

func (a *App) prepareHostDepTarget(
	stateRoot string,
	linuxPlatform string,
	imageKey string,
	session sessionRecord,
	repo attachedRepo,
	spec depTargetSpec,
) (pendingDepTarget, bool, error) {
	targetRoot := depTargetRootDir(repo.WorktreePath, spec.Dir)
	if spec.Dir != "" && spec.Dir != "." {
		validatedTargetRoot, targetErr := validateSubpathNoSymlinks(repo.WorktreePath, spec.Dir, true)
		if targetErr != nil {
			return pendingDepTarget{}, false, newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("validate dep target dir %s for %s: %v", spec.Dir, repo.Name, targetErr), targetErr)
		}
		targetRoot = validatedTargetRoot
	}
	containerWorkdir := containerDepTargetWorkdir(session, repo, spec.Dir)
	cacheHash, err := computeDepCacheHash(repo.WorktreePath, spec, containerWorkdir, imageKey)
	if err != nil {
		return pendingDepTarget{}, false, fmt.Errorf("hash dep target %s (%s) for %s: %w", spec.ID, spec.Lockfile, repo.Name, err)
	}

	targetCacheDir := depsTargetCacheDir(stateRoot, linuxPlatform, repo.SourcePath, spec.ID)
	unlock, err := acquireFileLock(filepath.Join(targetCacheDir, ".deps.lock"))
	if err != nil {
		return pendingDepTarget{}, false, err
	}
	defer unlock()

	exactDir := filepath.Join(targetCacheDir, cacheHash)
	if manifest, mErr := readDepManifest(exactDir); mErr == nil && len(manifest.Paths) > 0 {
		a.verbosef("deps hit for %s/%s (%s); CoW-cloning into worktree", repo.Name, spec.ID, cacheHash)
		if applyErr := applyDepCacheToWorktree(exactDir, manifest, targetRoot); applyErr != nil {
			return pendingDepTarget{}, false, newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("apply cached deps %s for %s: %v", spec.ID, repo.Name, applyErr), applyErr)
		}
		// Touch cached entry mtime so host-level TTL reflects last-used time.
		now := time.Now()
		_ = os.Chtimes(exactDir, now, now)
		return pendingDepTarget{}, true, nil
	}

	return pendingDepTarget{
		repo:             repo,
		spec:             spec,
		targetRoot:       targetRoot,
		containerWorkdir: containerWorkdir,
		cacheHash:        cacheHash,
		targetCacheDir:   targetCacheDir,
	}, false, nil
}

// completeContainerDepsForSession runs Phase 2 (post-start) of CoW dependency
// hydration for targets that missed the host-side exact cache check: it
// performs near-hit pre-cloning (except `npm ci`), executes the install command
// inside the running container, and atomically captures the resulting cache.
func (a *App) completeContainerDepsForSession(
	ctx context.Context,
	rt containerRuntime,
	session sessionRecord,
	pending []pendingDepTarget,
) error {
	return a.completeContainerDepsForSessionWithStore(ctx, nil, nil, rt, session, pending)
}

func (a *App) completeContainerDepsForSessionWithStore(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	pending []pendingDepTarget,
) error {
	if len(pending) == 0 || rt == nil {
		return nil
	}
	if state, stateErr := rt.InspectState(ctx, session.ContainerName); stateErr != nil || state != containerStateRunning {
		for _, item := range pending {
			a.verbosef("container %s is not running; deferring cold dep build for %s/%s", session.ContainerName, item.repo.Name, item.spec.ID)
		}
		return nil
	}

	var openedStore *stateStore
	defer func() {
		if openedStore != nil {
			_ = openedStore.close()
		}
	}()

	for _, item := range pending {
		effectiveCfg := cfg
		if effectiveCfg == nil {
			effectiveCfg = item.cfg
		}
		repoProjectCfg, rawBytes, _, err := loadProjectConfigWithRaw(item.repo.SourcePath)
		if err != nil {
			return err
		}
		if projectConfigHasCustomDepCommands(repoProjectCfg) {
			activeStore := store
			if activeStore == nil {
				if openedStore == nil {
					stateRoot := item.stateRoot
					if stateRoot == "" && effectiveCfg != nil {
						stateRoot, err = effectiveCfg.StateRootPath()
						if err != nil {
							return err
						}
					}
					if stateRoot != "" {
						openedStore, err = openStateStore(stateRoot)
						if err != nil {
							return err
						}
					}
				}
				activeStore = openedStore
			}
			if err := requireTrustedProjectConfig(ctx, activeStore, effectiveCfg, item.repo.SourcePath, rawBytes); err != nil {
				return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
			}
		}
		if err := a.completeSingleContainerDepTarget(ctx, effectiveCfg, rt, session, item); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) completeSingleContainerDepTarget(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	item pendingDepTarget,
) error {
	unlock, err := acquireFileLock(filepath.Join(item.targetCacheDir, ".deps.lock"))
	if err != nil {
		return err
	}
	defer unlock()

	// Re-check exact hit under lock in case a concurrent session populated the
	// cache while this container was starting.
	exactDir := filepath.Join(item.targetCacheDir, item.cacheHash)
	if manifest, mErr := readDepManifest(exactDir); mErr == nil && len(manifest.Paths) > 0 {
		a.verbosef("deps hit for %s/%s (%s); CoW-cloning into worktree", item.repo.Name, item.spec.ID, item.cacheHash)
		if applyErr := applyDepCacheToWorktree(exactDir, manifest, item.targetRoot); applyErr != nil {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("apply cached deps %s for %s: %v", item.spec.ID, item.repo.Name, applyErr), applyErr)
		}
		now := time.Now()
		_ = os.Chtimes(exactDir, now, now)
		return nil
	}

	// Near-hit: CoW-clone latest existing cache first so incremental installers
	// (pnpm, uv) only apply the delta. Skip for `npm ci`, which wipes node_modules first.
	if !isNpmCleanInstallCommand(item.spec.Command) {
		if prevDir, prevManifest, hasPrev := findLatestDepDir(item.targetCacheDir, item.cacheHash); hasPrev {
			a.verbosef("deps near-hit for %s/%s (%s -> %s); CoW-cloning base before delta install", item.repo.Name, item.spec.ID, prevManifest.Hash, item.cacheHash)
			if err := applyDepCacheToWorktree(prevDir, prevManifest, item.targetRoot); err != nil {
				a.verbosef("near-hit clone warning for %s/%s: %v", item.repo.Name, item.spec.ID, err)
			}
		} else {
			a.verbosef("deps cold miss for %s/%s (%s); running %q in container", item.repo.Name, item.spec.ID, item.cacheHash, item.spec.Command)
		}
	} else {
		a.verbosef("deps miss for %s/%s (%s); running %q in container", item.repo.Name, item.spec.ID, item.cacheHash, item.spec.Command)
	}

	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	execEnv := appendExecSSHEnv(cfg, rt, session, nil, relaySock)
	execErr := rt.Exec(ctx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       item.containerWorkdir,
		Env:           execEnv,
		Command:       []string{session.Shell, "-lc", item.spec.Command},
	}, nil, a.errOut, a.errOut)
	stopRelay()
	if execErr != nil {
		if item.spec.Explicit {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("dependency install for %s/%s (%q) failed: %v", item.repo.Name, item.spec.ID, item.spec.Command, execErr), execErr)
		}
		_, _ = fmt.Fprintf(a.errOut, "warning: dependency caching for %s/%s (%q) failed (%v); continuing without cache\n", item.repo.Name, item.spec.ID, item.spec.Command, execErr)
		return nil
	}

	if item.spec.Dir != "" && item.spec.Dir != "." {
		validatedTargetRoot, targetErr := validateSubpathNoSymlinks(item.repo.WorktreePath, item.spec.Dir, true)
		if targetErr != nil {
			return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("validate dep target dir %s for %s: %v", item.spec.Dir, item.repo.Name, targetErr), targetErr)
		}
		item.targetRoot = validatedTargetRoot
	}

	if capErr := captureDepCacheFromWorktree(item.targetCacheDir, item.spec, item.cacheHash, item.targetRoot); capErr != nil {
		return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("capture dep cache %s for %s: %v", item.spec.ID, item.repo.Name, capErr), capErr)
	}
	return nil
}

const (
	depPlanStatusHit         = "hit"
	depPlanStatusNearHit     = "near_hit"
	depPlanStatusColdMiss    = "cold_miss"
	depPlanStatusDisabled    = "disabled"
	depPlanStatusUnsupported = "unsupported"
)

type depPlanItem struct {
	Repo   string `json:"repo"`
	Target string `json:"target"`
	Status string `json:"status"`
}

type plannedDepRepo struct {
	Name             string
	SourcePath       string
	ContainerWorkdir string
	BaseRef          string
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

func resolveSessionImageKeyForDeps(ctx context.Context, rt containerRuntime, session sessionRecord, willRecreate bool) string {
	if rt != nil && !willRecreate && strings.TrimSpace(session.ContainerName) != "" {
		if id, err := rt.ContainerImageID(ctx, session.ContainerName); err == nil && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return resolveImageKeyForDeps(ctx, rt, session.Image)
}

// planDepsForRepos inspects each planned repository's dependency targets and
// classifies cache state without creating directories, lockfiles, or worktrees.
func planDepsForRepos(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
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
		var repoProjectCfg ProjectConfig
		var rawBytes []byte
		if baseRef := strings.TrimSpace(repo.BaseRef); baseRef != "" {
			commit, refErr := gitResolveCommit(ctx, repo.SourcePath, baseRef)
			if refErr != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeInvalidArgument, refErr)
			}
			gitSrc := gitRefDepFileSource{ctx: ctx, repoRoot: repo.SourcePath, commit: commit}
			src = gitSrc
			if rawTOML, foundTOML, readErr := gitSrc.readRegularFile("work.toml"); readErr != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, readErr)
			} else if foundTOML {
				parsedCfg, parseErr := parseProjectConfigBytes(repo.SourcePath, baseRef+":work.toml", rawTOML)
				if parseErr != nil {
					return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, parseErr)
				}
				repoProjectCfg = parsedCfg
				rawBytes = rawTOML
			}
		} else {
			loadedCfg, loadedRaw, _, err := loadProjectConfigWithRaw(repo.SourcePath)
			if err != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
			}
			repoProjectCfg = loadedCfg
			rawBytes = loadedRaw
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
				if hashErr != nil {
					return nil, fmt.Errorf("hash dep target %s (%s) for %s: %w", spec.ID, spec.Lockfile, repo.Name, hashErr)
				}
				targetCacheDir := depsTargetCacheDir(stateRoot, linuxPlatform, repo.SourcePath, spec.ID)
				exactDir := filepath.Join(targetCacheDir, cacheHash)
				if manifest, mErr := readDepManifest(exactDir); mErr == nil && len(manifest.Paths) > 0 {
					status = depPlanStatusHit
				} else if !isNpmCleanInstallCommand(spec.Command) {
					if _, _, hasPrev := findLatestDepDir(targetCacheDir, cacheHash); hasPrev {
						status = depPlanStatusNearHit
					}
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

// cacheDepsForAttachedRepos applies CoW-backed Linux dependency caches (or
// builds and captures them lazily inside the running container on a cold miss)
// for each target in each newly attached repository when state.root supports CoW.
func (a *App) cacheDepsForAttachedRepos(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
	noDeps bool,
) error {
	return a.cacheDepsForAttachedReposWithStore(ctx, cfg, nil, rt, session, repos, noDeps)
}

func (a *App) cacheDepsForAttachedReposWithStore(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
	noDeps bool,
) error {
	pending, err := a.prepareHostDepsForAttachedReposWithStore(ctx, cfg, store, rt, session, repos, noDeps)
	if err != nil {
		return err
	}
	return a.completeContainerDepsForSessionWithStore(ctx, cfg, store, rt, session, pending)
}
