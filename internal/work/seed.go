package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	defaultSeedKeep = 2
)

// SeedConfig defines optional per-repository dependency seeding settings in work.toml.
type SeedConfig struct {
	Enabled  *bool    `toml:"enabled,omitempty"`
	Lockfile string   `toml:"lockfile,omitempty"`
	Command  string   `toml:"command,omitempty"`
	Paths    []string `toml:"paths,omitempty"`
	Keep     int      `toml:"keep,omitempty"`
}

type seedSpec struct {
	Lockfile string
	Command  string
	Paths    []string
	Keep     int
	Explicit bool
}

type seedManifest struct {
	Lockfile  string   `json:"lockfile"`
	Hash      string   `json:"hash"`
	Paths     []string `json:"paths"`
	CreatedAt string   `json:"created_at"`
}

// resolveRepoSeedSpec determines whether an attached repository should be seeded
// with lockfile-hashed Linux dependencies, honoring work.toml [seed] overrides
// or auto-detecting pnpm-lock.yaml / package-lock.json.
func resolveRepoSeedSpec(repoRoot string, projectCfg ProjectConfig) (seedSpec, bool) {
	if projectCfg.Seed.Enabled != nil && !*projectCfg.Seed.Enabled {
		return seedSpec{}, false
	}

	keep := projectCfg.Seed.Keep
	if keep <= 0 {
		keep = defaultSeedKeep
	}

	// Explicit work.toml [seed] configuration.
	if strings.TrimSpace(projectCfg.Seed.Lockfile) != "" || strings.TrimSpace(projectCfg.Seed.Command) != "" {
		lockfile := strings.TrimSpace(projectCfg.Seed.Lockfile)
		cmd := strings.TrimSpace(projectCfg.Seed.Command)
		if lockfile == "" || cmd == "" {
			return seedSpec{}, false
		}
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(lockfile))); err != nil {
			return seedSpec{}, false
		}
		return seedSpec{
			Lockfile: lockfile,
			Command:  cmd,
			Paths:    projectCfg.Seed.Paths,
			Keep:     keep,
			Explicit: true,
		}, true
	}

	// Auto-detect pnpm first, then npm (using safe non-script default matching 2h2d-co policy).
	if info, err := os.Stat(filepath.Join(repoRoot, "pnpm-lock.yaml")); err == nil && info.Mode().IsRegular() {
		return seedSpec{
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install --frozen-lockfile",
			Keep:     keep,
		}, true
	}
	if info, err := os.Stat(filepath.Join(repoRoot, "package-lock.json")); err == nil && info.Mode().IsRegular() {
		return seedSpec{
			Lockfile: "package-lock.json",
			Command:  "npm ci --ignore-scripts",
			Keep:     keep,
		}, true
	}
	return seedSpec{}, false
}

func hashFileShortSHA256(filePath string) (string, error) {
	data, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8]), nil
}

func seedsRepoDir(stateRoot string, linuxPlatform string, sourceRepoPath string) string {
	return filepath.Join(stateRoot, "seeds", linuxPlatform, projectKeyForPath(sourceRepoPath))
}

func readSeedManifest(seedDir string) (seedManifest, error) {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(seedDir, "manifest.json")))
	if err != nil {
		return seedManifest{}, err
	}
	var m seedManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return seedManifest{}, err
	}
	return m, nil
}

func findLatestSeedDir(repoSeedsDir string, excludeHash string) (string, seedManifest, bool) {
	entries, err := os.ReadDir(repoSeedsDir)
	if err != nil {
		return "", seedManifest{}, false
	}
	type candidate struct {
		dir     string
		modTime time.Time
		m       seedManifest
	}
	var found []candidate
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || strings.Contains(name, ".tmp-") || name == excludeHash {
			continue
		}
		dir := filepath.Join(repoSeedsDir, name)
		m, mErr := readSeedManifest(dir)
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
		return "", seedManifest{}, false
	}
	sort.Slice(found, func(i, j int) bool {
		return found[i].modTime.After(found[j].modTime)
	})
	return found[0].dir, found[0].m, true
}

// discoverNodeModulesPaths finds all relative node_modules directories inside
// repoRoot (supporting pnpm/npm monorepos without recursing inside any
// node_modules directory itself).
func discoverNodeModulesPaths(repoRoot string) ([]string, error) {
	var paths []string
	var walk func(rel string) error
	walk = func(rel string) error {
		abs := repoRoot
		if rel != "" {
			abs = filepath.Join(repoRoot, filepath.FromSlash(rel))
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

func applySeedToWorktree(seedDir string, manifest seedManifest, worktreeRoot string) error {
	treeRoot := filepath.Join(seedDir, "tree")
	for _, rel := range manifest.Paths {
		cleaned := filepath.Clean(filepath.FromSlash(rel))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		src := filepath.Join(treeRoot, cleaned)
		if info, err := os.Stat(src); err != nil || !info.IsDir() {
			continue
		}
		dst := filepath.Join(worktreeRoot, cleaned)
		if err := os.RemoveAll(dst); err != nil {
			return fmt.Errorf("clear existing %s: %w", dst, err)
		}
		if err := cloneTreeCoW(src, dst); err != nil {
			return fmt.Errorf("clone seed path %s: %w", rel, err)
		}
	}
	return nil
}

func captureSeedFromWorktree(repoSeedsDir string, spec seedSpec, lockHash string, worktreeRoot string) error {
	relPaths := spec.Paths
	if len(relPaths) == 0 {
		discovered, err := discoverNodeModulesPaths(worktreeRoot)
		if err != nil {
			return fmt.Errorf("discover node_modules in %s: %w", worktreeRoot, err)
		}
		relPaths = discovered
	}
	if len(relPaths) == 0 {
		return nil
	}

	if err := os.MkdirAll(repoSeedsDir, 0o700); err != nil {
		return fmt.Errorf("create seed directory %s: %w", repoSeedsDir, err)
	}
	tmpDir, err := os.MkdirTemp(repoSeedsDir, lockHash+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp seed dir: %w", err)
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
		src := filepath.Join(worktreeRoot, cleaned)
		info, statErr := os.Stat(src)
		if statErr != nil || !info.IsDir() {
			continue
		}
		dst := filepath.Join(treeRoot, cleaned)
		if err := cloneTreeCoW(src, dst); err != nil {
			return fmt.Errorf("snapshot seed path %s: %w", rel, err)
		}
		captured = append(captured, filepath.ToSlash(cleaned))
	}
	if len(captured) == 0 {
		return nil
	}

	manifest := seedManifest{
		Lockfile:  spec.Lockfile,
		Hash:      lockHash,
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

	finalDir := filepath.Join(repoSeedsDir, lockHash)
	if _, err := os.Stat(finalDir); err == nil {
		// Another process already promoted this exact hash while we built; discard temp copy.
		return nil
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return fmt.Errorf("promote seed %s: %w", finalDir, err)
	}
	cleanupTmp = false

	pruneOldRepoSeeds(repoSeedsDir, spec.Keep, false)
	return nil
}

func pruneOldRepoSeeds(repoSeedsDir string, keep int, dryRun bool) []string {
	if keep <= 0 {
		keep = defaultSeedKeep
	}
	entries, err := os.ReadDir(repoSeedsDir)
	if err != nil {
		return nil
	}
	type seedEntry struct {
		path    string
		modTime time.Time
	}
	var valid []seedEntry
	var pruned []string
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(repoSeedsDir, name)
		if strings.Contains(name, ".tmp-") {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 10*time.Minute {
				if dryRun || os.RemoveAll(full) == nil {
					pruned = append(pruned, full)
				}
			}
			continue
		}
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		valid = append(valid, seedEntry{path: full, modTime: info.ModTime()})
	}
	if len(valid) <= keep {
		return pruned
	}
	sort.Slice(valid, func(i, j int) bool {
		return valid[i].modTime.After(valid[j].modTime)
	})
	for _, old := range valid[keep:] {
		if dryRun || os.RemoveAll(old.path) == nil {
			pruned = append(pruned, old.path)
		}
	}
	return pruned
}

func pruneAllSeeds(stateRoot string, keep int, dryRun bool) []string {
	seedsRoot := filepath.Join(stateRoot, "seeds")
	arches, err := os.ReadDir(seedsRoot)
	if err != nil {
		return nil
	}
	var pruned []string
	for _, archEntry := range arches {
		if !archEntry.IsDir() {
			continue
		}
		archDir := filepath.Join(seedsRoot, archEntry.Name())
		repos, rErr := os.ReadDir(archDir)
		if rErr != nil {
			continue
		}
		for _, repoEntry := range repos {
			if !repoEntry.IsDir() {
				continue
			}
			pruned = append(pruned, pruneOldRepoSeeds(filepath.Join(archDir, repoEntry.Name()), keep, dryRun)...)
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

// seedAttachedRepos applies CoW-backed Linux dependency seeds (or builds and
// captures them lazily inside the running container on a cold miss) for each
// newly attached repository when the state filesystem supports CoW.
func (a *App) seedAttachedRepos(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
	noSeed bool,
) error {
	if noSeed || !cfg.Container.AutoSeedEnabled() || len(repos) == 0 {
		return nil
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return err
	}
	if !supportsCoW(stateRoot) {
		a.verbosef("state root %s does not support copy-on-write; skipping CoW dependency seeding", stateRoot)
		return nil
	}

	linuxPlatform := targetLinuxPlatformForArch(runtime.GOARCH)
	for _, repo := range repos {
		repoProjectCfg, _, err := loadProjectConfig(repo.SourcePath)
		if err != nil {
			return err
		}
		spec, ok := resolveRepoSeedSpec(repo.WorktreePath, repoProjectCfg)
		if !ok {
			continue
		}
		lockHash, err := hashFileShortSHA256(filepath.Join(repo.WorktreePath, filepath.FromSlash(spec.Lockfile)))
		if err != nil {
			return fmt.Errorf("hash lockfile %s for %s: %w", spec.Lockfile, repo.Name, err)
		}

		repoSeedsDir := seedsRepoDir(stateRoot, linuxPlatform, repo.SourcePath)
		unlock, err := acquireFileLock(filepath.Join(repoSeedsDir, ".seed.lock"))
		if err != nil {
			return err
		}

		exactDir := filepath.Join(repoSeedsDir, lockHash)
		if manifest, mErr := readSeedManifest(exactDir); mErr == nil && len(manifest.Paths) > 0 {
			a.verbosef("seed hit for %s (%s); CoW-cloning into worktree", repo.Name, lockHash)
			applyErr := applySeedToWorktree(exactDir, manifest, repo.WorktreePath)
			unlock()
			if applyErr != nil {
				return fmt.Errorf("apply seed for %s: %w", repo.Name, applyErr)
			}
			continue
		}

		// Cold miss / near-hit requires a running container to build Linux dependencies.
		if rt == nil {
			unlock()
			continue
		}
		if state, stateErr := rt.InspectState(ctx, session.ContainerName); stateErr != nil || state != containerStateRunning {
			a.verbosef("container %s is not running; deferring cold seed build for %s", session.ContainerName, repo.Name)
			unlock()
			continue
		}

		// Near-hit: CoW-clone latest existing seed first so the container install only applies the delta.
		if prevDir, prevManifest, hasPrev := findLatestSeedDir(repoSeedsDir, lockHash); hasPrev {
			a.verbosef("seed near-hit for %s (%s -> %s); CoW-cloning base before delta install", repo.Name, prevManifest.Hash, lockHash)
			if err := applySeedToWorktree(prevDir, prevManifest, repo.WorktreePath); err != nil {
				a.verbosef("near-hit clone warning for %s: %v", repo.Name, err)
			}
		} else {
			a.verbosef("seed cold miss for %s (%s); running %q in container", repo.Name, lockHash, spec.Command)
		}

		execErr := rt.Exec(ctx, containerExecSpec{
			ContainerName: session.ContainerName,
			Workdir:       containerRepoWorkdir(session, repo),
			Command:       []string{session.Shell, "-lc", spec.Command},
		}, nil, a.errOut, a.errOut)
		if execErr != nil {
			unlock()
			if spec.Explicit {
				return fmt.Errorf("auto-seed install for %s (%q) failed: %w", repo.Name, spec.Command, execErr)
			}
			_, _ = fmt.Fprintf(a.errOut, "warning: auto-seed for %s (%q) failed (%v); continuing without cached seed\n", repo.Name, spec.Command, execErr)
			continue
		}

		if capErr := captureSeedFromWorktree(repoSeedsDir, spec, lockHash, repo.WorktreePath); capErr != nil {
			unlock()
			return fmt.Errorf("capture seed for %s: %w", repo.Name, capErr)
		}
		unlock()
	}
	return nil
}
