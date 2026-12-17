package work

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
)

const (
	lazyAutoAttachRepoLimit  = 4
	maxScratchFileSizeBytes  = 16 * 1024 * 1024
	containerCacheMountPoint = "/cache"
	containerMiseDataDir     = "/mise"
)

type workspaceTarget struct {
	IsSingleRepo bool
	SourcePath   string
	Name         string
}

// detectWorkspaceTarget classifies targetDir purely via filesystem inspection
// (Lstat on .git) without executing unsafe host Git on untrusted directories.
func detectWorkspaceTarget(targetDir string, forceMultiRepo bool) (workspaceTarget, error) {
	dir := strings.TrimSpace(targetDir)
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return workspaceTarget{}, fmt.Errorf("get current directory: %w", err)
		}
		dir = cwd
	}
	expanded, err := expandPath(dir)
	if err != nil {
		return workspaceTarget{}, err
	}
	canonical, err := resolveCanonicalPathWithAncestor(expanded)
	if err != nil {
		return workspaceTarget{}, fmt.Errorf("resolve workspace path %s: %w", dir, err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return workspaceTarget{}, newCLIError(
				ExitNotFound,
				ErrCodeNotFound,
				fmt.Sprintf("workspace path %s not found", canonical),
				err,
			)
		}
		return workspaceTarget{}, fmt.Errorf("stat workspace path %s: %w", canonical, err)
	}
	if !info.IsDir() {
		return workspaceTarget{}, newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("workspace path %s is not a directory", canonical),
			nil,
		)
	}
	if isInsideGitDirOrBare(canonical) {
		return workspaceTarget{}, newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("workspace path %s is a bare repository or .git directory; pass a repository working tree instead", canonical),
			nil,
		)
	}

	if !forceMultiRepo {
		if root, ok := findEnclosingGitRepo(canonical); ok {
			if err := validateSourceGitRepo(root); err != nil {
				return workspaceTarget{}, newCLIError(ExitUsage, ErrCodeInvalidArgument, err.Error(), err)
			}
			return workspaceTarget{
				IsSingleRepo: true,
				SourcePath:   root,
				Name:         filepath.Base(root),
			}, nil
		}
	}

	return workspaceTarget{
		IsSingleRepo: false,
		SourcePath:   canonical,
		Name:         filepath.Base(canonical),
	}, nil
}

func findEnclosingGitRepo(startDir string) (string, bool) {
	cur := filepath.Clean(startDir)
	for {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func validateSessionContainerPaths(containerProjectPath string, containerHome string) error {
	if strings.TrimSpace(containerProjectPath) == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "container.project_path is required", nil)
	}
	if err := validateContainerAbsPath("container.project_path", containerProjectPath); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerHomePath("container.home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerPathSeparation("container.project_path", containerProjectPath, "container.home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	return nil
}

func validateWorkspaceStateSeparation(workspaceSource string, stateRoot string) error {
	overlap, err := hostPathsOverlap(workspaceSource, stateRoot)
	if err != nil {
		return err
	}
	if overlap {
		return fmt.Errorf("workspace path %s must not overlap state.root %s", workspaceSource, stateRoot)
	}
	return nil
}

func parseCommaList(raw []string) []string {
	var result []string
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" {
				result = append(result, trimmed)
			}
		}
	}
	return result
}

func validateRelativeRepoPath(workspaceRoot string, rel string) (string, string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", "", fmt.Errorf("invalid child repository path %q", rel)
	}
	cleaned := filepath.Clean(filepath.FromSlash(trimmed))
	if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("invalid child repository path %q", rel)
	}
	canonicalRoot, err := resolveCanonicalPathWithAncestor(workspaceRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace root %s: %w", workspaceRoot, err)
	}
	full := filepath.Join(canonicalRoot, cleaned)
	info, err := os.Stat(full)
	if err != nil {
		return "", "", fmt.Errorf("child repository %q not found under %s: %w", rel, workspaceRoot, err)
	}
	canonicalFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", "", fmt.Errorf("resolve child repository %q under %s: %w", rel, workspaceRoot, err)
	}
	relToRoot, err := filepath.Rel(canonicalRoot, canonicalFull)
	if err != nil || relToRoot == "." || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("child repository %q resolves outside workspace root %s", rel, workspaceRoot)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("child path %q under %s is not a directory", rel, workspaceRoot)
	}
	if err := validateSourceGitRepo(canonicalFull); err != nil {
		return "", "", err
	}
	return filepath.ToSlash(cleaned), canonicalFull, nil
}

func selectInitialWorkspaceRepos(workspaceRoot string, requested []string) ([]string, error) {
	parsed := parseCommaList(requested)
	if len(parsed) > 0 {
		validated := make([]string, 0, len(parsed))
		seen := make(map[string]struct{}, len(parsed))
		for _, repo := range parsed {
			cleanRel, _, err := validateRelativeRepoPath(workspaceRoot, repo)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[cleanRel]; dup {
				continue
			}
			seen[cleanRel] = struct{}{}
			validated = append(validated, cleanRel)
		}
		return validated, nil
	}

	discovered, err := discoverChildGitRepos(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if len(discovered) <= lazyAutoAttachRepoLimit {
		return discovered, nil
	}
	return nil, nil
}

func isEnvFileName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
}

// copyWorkspaceScratchFiles copies non-repo regular files from a multi-repo
// workspace root into the staged workspace directory strictly through *os.Root,
// skipping child git repositories, symlinks, oversized files, and .env/.env.*
// files at every depth unless copyEnv is true.
func copyWorkspaceScratchFiles(srcDir string, dstDir string, copyEnv bool) error {
	srcRoot, err := openRealDirRoot(srcDir, "workspace source directory")
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()

	cleanDst := filepath.Clean(dstDir)
	if _, err := os.Lstat(cleanDst); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(cleanDst, 0o700); mkErr != nil {
			return mkErr
		}
	}
	dstRoot, err := openRealDirRoot(cleanDst, "staged workspace directory")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	return copyWorkspaceScratchFilesInRoot(srcRoot, dstRoot, copyEnv)
}

func copyWorkspaceScratchFilesInRoot(srcRoot *os.Root, dstRoot *os.Root, copyEnv bool) error {
	entries, err := readDirInRoot(srcRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			continue
		}
		if _, skip := skippedWorkspaceDirs[name]; skip {
			continue
		}
		info, lstatErr := srcRoot.Lstat(name)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			childSrcRoot, openErr := openRealSubdirRoot(srcRoot, name, "workspace subdirectory")
			if openErr != nil {
				continue
			}
			if _, gitErr := childSrcRoot.Lstat(".git"); gitErr == nil {
				_ = childSrcRoot.Close()
				continue
			}
			childDstRoot, mkErr := ensureDirInRoot(dstRoot, name)
			if mkErr != nil {
				_ = childSrcRoot.Close()
				return mkErr
			}
			copyErr := copyWorkspaceScratchFilesInRoot(childSrcRoot, childDstRoot, copyEnv)
			_ = childDstRoot.Close()
			_ = childSrcRoot.Close()
			if copyErr != nil {
				return copyErr
			}
			continue
		}
		if !copyEnv && isEnvFileName(name) {
			continue
		}
		if info.Mode().IsRegular() && info.Size() <= maxScratchFileSizeBytes {
			if err := copyFileBetweenRoots(srcRoot, name, dstRoot, name, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

// Universal copy-only agent seeding table (Rule 1):
// ZERO host $HOME RW mounts, ZERO :ro overlay denylists, ZERO host placeholder files.
type agentExtraFileCopy struct {
	hostRel string
	dstRel  string
	perm    os.FileMode
}

type agentCopySpec struct {
	name            string
	enabled         func(ToolsConfig) bool
	hostBaseRel     string
	copyAllowlist   []string
	copyRegularOnly bool
	extraCopies     []agentExtraFileCopy
}

var codingAgentCopySpecs = []agentCopySpec{
	{
		name:        "pi",
		enabled:     func(t ToolsConfig) bool { return t.PiEnabled() },
		hostBaseRel: ".pi/agent",
		copyAllowlist: []string{
			"auth.json", "settings.json", "models.json", "models-store.json",
			"keybindings.json", "mcp.json", "APPEND_SYSTEM.md", "SYSTEM.md",
			"extensions", "skills", "prompts", "themes", "packages",
		},
	},
	{
		name:        "claude",
		enabled:     func(t ToolsConfig) bool { return t.ClaudeEnabled() },
		hostBaseRel: ".claude",
		copyAllowlist: []string{
			"settings.json", "CLAUDE.md", "CLAUDE.optimized.md", "keybindings.json",
			"skills", "plugins", "commands", "agents", ".credentials.json",
		},
		extraCopies: []agentExtraFileCopy{
			{hostRel: ".claude.json", dstRel: ".claude.json", perm: 0o600},
		},
	},
	{
		name:            "codex",
		enabled:         func(t ToolsConfig) bool { return t.CodexEnabled() },
		hostBaseRel:     ".codex",
		copyAllowlist:   []string{"auth.json", "config.toml", "AGENTS.md", "models_cache.json"},
		copyRegularOnly: true,
	},
	{
		name:            "agy",
		enabled:         func(t ToolsConfig) bool { return t.AgyEnabled() },
		hostBaseRel:     ".gemini/antigravity-cli",
		copyAllowlist:   []string{"settings.json"},
		copyRegularOnly: true,
		extraCopies: []agentExtraFileCopy{
			{hostRel: ".gemini/oauth_creds.json", dstRel: ".gemini/oauth_creds.json", perm: 0o600},
			{hostRel: ".gemini/google_accounts.json", dstRel: ".gemini/google_accounts.json", perm: 0o600},
			{hostRel: ".gemini/settings.json", dstRel: ".gemini/settings.json", perm: 0o600},
		},
	},
}

func openSessionHomeRoot(sessionHome string) (*os.Root, error) {
	clean := filepath.Clean(strings.TrimSpace(sessionHome))
	if clean == "" || clean == "." {
		return nil, errors.New("session home path is required")
	}
	if _, err := os.Lstat(clean); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(clean, 0o700); mkErr != nil {
			return nil, fmt.Errorf("create session home %s: %w", clean, mkErr)
		}
	}
	return openRealDirRoot(clean, "session home")
}

func ensureSessionHomeDir(root *os.Root, relDir string) error {
	sub, err := ensureDirInRoot(root, relDir)
	if err != nil {
		return err
	}
	return sub.Close()
}

// prepareSessionHomeAndMounts populates <session>/home strictly via allowlisted
// copies from hostHome and optionally mounts ~/.config/gh read-only.
// It NEVER returns a writable mount outside <state.root>.
func prepareSessionHomeAndMounts(
	tools ToolsConfig,
	sessionHome string,
	containerHome string,
	hostHome string,
	safeDirectories []string,
) ([]mountSpec, []gitConfigOverride, error) {
	var mounts []mountSpec

	homeRoot, err := openSessionHomeRoot(sessionHome)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = homeRoot.Close() }()

	gitOverrides, err := prepareGitAndSSHConfigInRoot(homeRoot, containerHome, hostHome, safeDirectories)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(hostHome) == "" {
		return mounts, gitOverrides, nil
	}

	for _, spec := range codingAgentCopySpecs {
		if !spec.enabled(tools) {
			if err := pruneAgentConfigCopies(spec, homeRoot); err != nil {
				return nil, nil, err
			}
			continue
		}
		if err := seedAgentConfigCopies(spec, homeRoot, hostHome); err != nil {
			return nil, nil, err
		}
	}

	// gh CLI configuration is strictly read-only.
	if tools.GHEnabled() {
		hostGHDir := filepath.Join(hostHome, ".config", "gh")
		if info, statErr := os.Stat(hostGHDir); statErr == nil && info.IsDir() {
			if err := ensureSessionHomeDir(homeRoot, ".config/gh"); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source:   hostGHDir,
				Target:   path.Join(containerHome, ".config/gh"),
				ReadOnly: true,
			})
		}
	}

	return mounts, gitOverrides, nil
}

func pruneAgentConfigCopies(spec agentCopySpec, homeRoot *os.Root) error {
	for _, name := range spec.copyAllowlist {
		if err := removePathInRootNoFollow(homeRoot, path.Join(spec.hostBaseRel, name)); err != nil {
			return fmt.Errorf("prune %s %s: %w", spec.name, name, err)
		}
	}
	for _, extra := range spec.extraCopies {
		if err := removePathInRootNoFollow(homeRoot, extra.dstRel); err != nil {
			return fmt.Errorf("prune %s %s: %w", spec.name, extra.dstRel, err)
		}
	}
	return nil
}

func seedAgentConfigCopies(spec agentCopySpec, homeRoot *os.Root, hostHome string) error {
	hostBase := filepath.Join(hostHome, filepath.FromSlash(spec.hostBaseRel))
	if info, err := os.Stat(hostBase); err == nil && info.IsDir() {
		destBaseRoot, err := ensureDirInRoot(homeRoot, spec.hostBaseRel)
		if err != nil {
			return fmt.Errorf("prepare %s config dir: %w", spec.name, err)
		}
		var copyErr error
		if spec.copyRegularOnly {
			copyErr = copyAllowedRegularFilesInRoot(hostBase, destBaseRoot, spec.copyAllowlist)
		} else {
			copyErr = copyAllowedEntriesInRoot(hostBase, destBaseRoot, spec.copyAllowlist)
		}
		_ = destBaseRoot.Close()
		if copyErr != nil {
			return fmt.Errorf("copy %s config: %w", spec.name, copyErr)
		}
		for _, name := range spec.copyAllowlist {
			if _, statErr := os.Stat(filepath.Join(hostBase, name)); errors.Is(statErr, os.ErrNotExist) {
				if rmErr := removePathInRootNoFollow(homeRoot, path.Join(spec.hostBaseRel, name)); rmErr != nil {
					return fmt.Errorf("prune deleted %s %s: %w", spec.name, name, rmErr)
				}
			}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		for _, name := range spec.copyAllowlist {
			if rmErr := removePathInRootNoFollow(homeRoot, path.Join(spec.hostBaseRel, name)); rmErr != nil {
				return fmt.Errorf("prune deleted %s %s: %w", spec.name, name, rmErr)
			}
		}
	}

	for _, extra := range spec.extraCopies {
		src := filepath.Join(hostHome, filepath.FromSlash(extra.hostRel))
		eInfo, eErr := os.Stat(src)
		if errors.Is(eErr, os.ErrNotExist) {
			if rmErr := removePathInRootNoFollow(homeRoot, extra.dstRel); rmErr != nil {
				return fmt.Errorf("prune deleted %s %s: %w", spec.name, extra.hostRel, rmErr)
			}
			continue
		}
		if eErr != nil || !eInfo.Mode().IsRegular() {
			continue
		}
		dstParent := path.Dir(extra.dstRel)
		dstBase := path.Base(extra.dstRel)
		parentRoot := homeRoot
		var openedParent *os.Root
		if dstParent != "." && dstParent != "" {
			sub, subErr := ensureDirInRoot(homeRoot, dstParent)
			if subErr != nil {
				return subErr
			}
			openedParent = sub
			parentRoot = sub
		}
		copyErr := copyFileToRoot(src, parentRoot, dstBase, extra.perm)
		if openedParent != nil {
			_ = openedParent.Close()
		}
		if copyErr != nil {
			return fmt.Errorf("copy %s %s: %w", spec.name, extra.hostRel, copyErr)
		}
	}
	return nil
}

var sharedCacheRootEntries = []struct {
	sub    string
	target string
	envKey string
}{
	{sub: "mise", target: path.Join(containerCacheMountPoint, "mise"), envKey: "MISE_CACHE_DIR"},
	{sub: filepath.Join("pnpm", "store"), target: path.Join(containerCacheMountPoint, "pnpm", "store"), envKey: "PNPM_STORE_DIR"},
	{sub: "uv", target: path.Join(containerCacheMountPoint, "uv"), envKey: "UV_CACHE_DIR"},
	{sub: "npm", target: path.Join(containerCacheMountPoint, "npm"), envKey: "NPM_CONFIG_CACHE"},
	{sub: filepath.Join("go", "pkg", "mod"), target: path.Join(containerCacheMountPoint, "go", "pkg", "mod"), envKey: "GOMODCACHE"},
	{sub: filepath.Join("go", "build"), target: path.Join(containerCacheMountPoint, "go", "build"), envKey: "GOCACHE"},
}

// resolveContainerCacheRelPath validates that cacheRoot is a strict descendant
// of stateRoot and does not overlap host-private store directories (sessions,
// archive, locks, r, .store.lock, .stage-*). When cacheRoot points directly at
// <state.root>/cache, it resolves to "cache/shared" beneath the host-private
// 0700 cache parent so container chmod on /cache cannot brick host commands.
func resolveContainerCacheRelPath(stateRoot string, cacheRoot string) (string, error) {
	canonState, err := resolveCanonicalPathWithAncestor(filepath.Clean(strings.TrimSpace(stateRoot)))
	if err != nil {
		return "", fmt.Errorf("resolve state.root %s: %w", stateRoot, err)
	}
	canonCache, err := resolveCanonicalPathWithAncestor(filepath.Clean(strings.TrimSpace(cacheRoot)))
	if err != nil {
		return "", fmt.Errorf("resolve state.cache_root %s: %w", cacheRoot, err)
	}
	rel, err := filepath.Rel(canonState, canonCache)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", newCLIError(
			ExitPolicyRefused,
			ErrCodePolicyRefused,
			fmt.Sprintf("state.cache_root %q must be a subdirectory inside state.root %q", cacheRoot, canonState),
			nil,
		)
	}
	slashRel := filepath.ToSlash(rel)
	top := slashRel
	if idx := strings.IndexByte(top, '/'); idx >= 0 {
		top = top[:idx]
	}
	switch {
	case top == "sessions", top == "archive", top == "locks", top == "r", top == ".store.lock", strings.HasPrefix(top, ".stage-"):
		return "", newCLIError(
			ExitPolicyRefused,
			ErrCodePolicyRefused,
			fmt.Sprintf("state.cache_root %q must not overlap host-private state subdirectory %q", cacheRoot, top),
			nil,
		)
	}
	if slashRel == "cache" {
		return "cache/shared", nil
	}
	return slashRel, nil
}

// buildContainerCacheMounts mounts strictly container-owned cache directories
// beneath <state.root> (never host $HOME package caches), creating every cache
// subdirectory strictly through *os.Root so container-planted symlinks cannot
// escape <state.root>.
func buildContainerCacheMounts(
	stateRoot string,
	cacheRootOverride string,
	profile resolvedProfile,
	sessionHome string,
	containerHome string,
) ([]mountSpec, []string, error) {
	cleanStateRoot := filepath.Clean(strings.TrimSpace(stateRoot))
	if cleanStateRoot == "" || cleanStateRoot == "." {
		return nil, nil, errors.New("state.root is required")
	}
	if _, err := os.Lstat(cleanStateRoot); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(cleanStateRoot, 0o700); mkErr != nil {
			return nil, nil, fmt.Errorf("create state root %s: %w", cleanStateRoot, mkErr)
		}
	}
	canonicalStateRoot, err := validateRealDirRoot(cleanStateRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("validate state root %s: %w", cleanStateRoot, err)
	}
	stateRootFS, err := openRealDirRoot(canonicalStateRoot, "state root")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = stateRootFS.Close() }()

	readOnlyCache := profile.ReadOnlyWorkspace
	var relCacheDir string
	switch {
	case profile.IsolateCache && !readOnlyCache:
		relCacheDir = "cache-isolated"
	case strings.TrimSpace(cacheRootOverride) != "":
		rel, relErr := resolveContainerCacheRelPath(canonicalStateRoot, cacheRootOverride)
		if relErr != nil {
			return nil, nil, relErr
		}
		relCacheDir = rel
	default:
		relCacheDir = "cache/shared"
	}

	cacheRoot, err := ensureDirInRoot(stateRootFS, relCacheDir)
	if err != nil {
		return nil, nil, fmt.Errorf("create container cache dir %s: %w", relCacheDir, err)
	}
	defer func() { _ = cacheRoot.Close() }()

	for _, e := range sharedCacheRootEntries {
		subRoot, subErr := ensureDirInRoot(cacheRoot, filepath.ToSlash(e.sub))
		if subErr != nil {
			return nil, nil, fmt.Errorf("create container cache subdir %s: %w", e.sub, subErr)
		}
		_ = subRoot.Close()
	}

	cacheDir := filepath.Join(canonicalStateRoot, filepath.FromSlash(relCacheDir))
	mounts := []mountSpec{
		{
			Source:   cacheDir,
			Target:   containerCacheMountPoint,
			ReadOnly: readOnlyCache,
		},
	}

	var env []string
	if readOnlyCache {
		if containerHome == "" {
			containerHome = defaultContainerHome
		}
		sessionCacheDir := path.Join(path.Clean(containerHome), ".cache")
		if strings.TrimSpace(sessionHome) != "" {
			homeRoot, err := openSessionHomeRoot(sessionHome)
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = homeRoot.Close() }()
			if err := ensureSessionHomeDir(homeRoot, ".cache/go-build"); err != nil {
				return nil, nil, err
			}
			if err := ensureSessionHomeDir(homeRoot, ".cache/mise"); err != nil {
				return nil, nil, err
			}
		}
		env = append(env,
			"XDG_CACHE_HOME="+sessionCacheDir,
			"GOCACHE="+path.Join(sessionCacheDir, "go-build"),
			"MISE_CACHE_DIR="+path.Join(sessionCacheDir, "mise"),
			"UV_LINK_MODE=copy",
		)
		for _, e := range sharedCacheRootEntries {
			if e.envKey == "GOCACHE" || e.envKey == "MISE_CACHE_DIR" {
				continue
			}
			env = append(env, e.envKey+"="+e.target)
		}
		return mounts, env, nil
	}

	env = append(env,
		"XDG_CACHE_HOME="+containerCacheMountPoint,
		"UV_LINK_MODE=copy",
	)
	for _, e := range sharedCacheRootEntries {
		env = append(env, e.envKey+"="+e.target)
	}
	return mounts, env, nil
}

// resolveSessionEnvPassthrough returns the effective host environment variable
// names permitted for a session: empty in restricted/review profiles, and
// otherwise only variables requested in [workspaces.<alias>].env_passthrough
// intersected with the global [container].env_passthrough (or custom profile)
// allowlist.
func resolveSessionEnvPassthrough(cfg *Config, profile resolvedProfile, hasWSConfig bool, wsCfg WorkspaceConfig) []string {
	var globalAllow []string
	if profile.EnvPassthrough != nil {
		if len(profile.EnvPassthrough) == 0 {
			return nil
		}
		globalAllow = profile.EnvPassthrough
	} else if cfg != nil {
		globalAllow = cfg.Container.EnvPassthrough
	}
	if len(globalAllow) == 0 || !hasWSConfig || len(wsCfg.EnvPassthrough) == 0 {
		return nil
	}
	allowedSet := make(map[string]struct{}, len(globalAllow))
	for _, k := range globalAllow {
		allowedSet[k] = struct{}{}
	}
	seen := make(map[string]struct{}, len(wsCfg.EnvPassthrough))
	out := make([]string, 0, len(wsCfg.EnvPassthrough))
	for _, k := range wsCfg.EnvPassthrough {
		if _, ok := allowedSet[k]; !ok {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// intersectLiveSessionEnvPassthrough re-intersects a session's recorded
// env_passthrough keys against the current resolved profile, global
// [container].env_passthrough, and matching [workspaces.*].env_passthrough
// policy so revoking a variable in config.toml immediately takes effect on
// existing sessions at every container start.
func intersectLiveSessionEnvPassthrough(cfg *Config, profile resolvedProfile, session SessionSpec) []string {
	if len(session.EnvPassthrough) == 0 {
		return nil
	}
	_, wsCfg, hasWSConfig := cfg.ResolveWorkspaceByPath(session.SourcePath)
	currentAllowed := resolveSessionEnvPassthrough(cfg, profile, hasWSConfig, wsCfg)
	if len(currentAllowed) == 0 {
		return nil
	}
	allowedSet := make(map[string]struct{}, len(currentAllowed))
	for _, k := range currentAllowed {
		allowedSet[k] = struct{}{}
	}
	seen := make(map[string]struct{}, len(session.EnvPassthrough))
	out := make([]string, 0, len(session.EnvPassthrough))
	for _, k := range session.EnvPassthrough {
		if _, ok := allowedSet[k]; !ok {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// validateWritableMountRule enforces Rule 1 by construction: every container
// mount MUST be read-only OR strictly beneath canonicalStateRoot.
func validateWritableMountRule(mounts []mountSpec, stateRoot string) error {
	canonicalStateRoot, err := resolveCanonicalPathWithAncestor(stateRoot)
	if err != nil {
		return fmt.Errorf("resolve state.root %s: %w", stateRoot, err)
	}
	for _, m := range mounts {
		if m.ReadOnly {
			continue
		}
		if !isPathWithin(m.Source, canonicalStateRoot) {
			return newCLIError(
				ExitPolicyRefused,
				ErrCodePolicyRefused,
				fmt.Sprintf("refuse writable container mount %q -> %q outside state.root %q", m.Source, m.Target, canonicalStateRoot),
				nil,
			)
		}
	}
	return nil
}

func collectWorkspaceSafeDirs(session SessionSpec) []string {
	seen := make(map[string]struct{})
	var safeDirs []string
	add := func(dir string) {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		seen[trimmed] = struct{}{}
		safeDirs = append(safeDirs, trimmed)
	}
	add(session.ContainerProjectPath)
	for _, repo := range session.Repos {
		if repo.RelPath == "" || repo.RelPath == "." {
			add(session.ContainerProjectPath)
		} else {
			add(path.Join(session.ContainerProjectPath, repo.RelPath))
		}
	}
	sort.Strings(safeDirs)
	return safeDirs
}

func hashStateRoot(stateRoot string) string {
	canonical := filepath.Clean(strings.TrimSpace(stateRoot))
	if resolved, err := resolveCanonicalPathWithAncestor(canonical); err == nil {
		canonical = resolved
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func buildContainerStartSpec(
	cfg *Config,
	session SessionSpec,
	sessionDir string,
	hostHome string,
) (containerStartSpec, error) {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return containerStartSpec{}, err
	}
	cacheRoot, err := cfg.CacheRootPath()
	if err != nil {
		return containerStartSpec{}, err
	}
	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return containerStartSpec{}, err
	}

	rtName := strings.TrimSpace(session.Runtime)
	if rtName == "" {
		rtName = cfg.Container.EffectiveRuntime()
	}
	sshEnabled := sessionSSHEnabled(cfg, session)
	readOnlyRoot := session.ReadOnlyRoot
	if profile.ReadOnlyRoot != nil {
		readOnlyRoot = *profile.ReadOnlyRoot
	}
	networkMode := profile.Network
	if session.Offline {
		networkMode = networkNone
	}
	pidsLimit := session.PidsLimit
	if pidsLimit <= 0 {
		pidsLimit = cfg.Container.PidsLimit
	}
	if profile.PidsLimit > 0 {
		pidsLimit = profile.PidsLimit
	}
	if pidsLimit <= 0 {
		pidsLimit = defaultPidsLimit
	}

	containerHome := session.ContainerHome
	if containerHome == "" {
		containerHome = cfg.Container.EffectiveHome()
	}
	if err := validateSessionContainerPaths(session.ContainerProjectPath, containerHome); err != nil {
		return containerStartSpec{}, err
	}

	workspacePath := filepath.Join(sessionDir, "workspace")
	homePath := filepath.Join(sessionDir, "home")

	mounts := []mountSpec{
		{Source: workspacePath, Target: session.ContainerProjectPath, ReadOnly: profile.ReadOnlyWorkspace},
		{Source: homePath, Target: containerHome, ReadOnly: false},
	}

	homeMounts, gitOverrides, err := prepareSessionHomeAndMounts(
		profile.Tools,
		homePath,
		containerHome,
		hostHome,
		collectWorkspaceSafeDirs(session),
	)
	if err != nil {
		return containerStartSpec{}, err
	}
	mounts = append(mounts, homeMounts...)

	cacheMounts, cacheEnv, err := buildContainerCacheMounts(stateRoot, cacheRoot, profile, homePath, containerHome)
	if err != nil {
		return containerStartSpec{}, err
	}
	mounts = append(mounts, cacheMounts...)

	effectiveShell := session.Shell
	if strings.TrimSpace(effectiveShell) == "" {
		effectiveShell = cfg.Container.Shell
	}
	identityMounts, err := prepareLinuxIdentityMounts(
		runtime.GOOS,
		rtName,
		os.Getuid(),
		os.Getgid(),
		sessionDir,
		containerHome,
		effectiveShell,
	)
	if err != nil {
		return containerStartSpec{}, err
	}
	mounts = append(mounts, identityMounts...)

	// Enforce Rule 1 by construction before ever invoking the container runtime.
	if err := validateWritableMountRule(mounts, stateRoot); err != nil {
		return containerStartSpec{}, err
	}

	sshRelayDir, err := prepareLinuxSSHRelayDir(runtime.GOOS, rtName, sshEnabled, stateRoot, session)
	if err != nil {
		return containerStartSpec{}, err
	}
	if !isLinuxDockerSSHRelay(runtime.GOOS, rtName, sshEnabled) {
		hasActiveSSHAgent := sshEnabled && strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK")) != ""
		gitOverrides = appendUnsignedCommitOverrides(gitOverrides, hasActiveSSHAgent)
	}

	sessionMiseDataDir := path.Join(containerHome, ".local", "share", "mise")
	miseTrusted := containerHome + ":" + containerMiseDataDir
	env := []string{
		"HOME=" + containerHome,
		"MISE_SYSTEM_DATA_DIR=" + containerMiseDataDir,
		"MISE_DATA_DIR=" + sessionMiseDataDir,
		"MISE_STATE_DIR=" + path.Join(containerHome, ".local", "state", "mise"),
		"PATH=" + path.Join(sessionMiseDataDir, "shims") + ":" + path.Join(containerMiseDataDir, "shims") + ":/usr/local/bin:/usr/bin:/bin",
		"WORK_SESSION_NAME=" + session.Name,
	}
	if session.TrustMise {
		env = append(env, "MISE_TRUSTED_CONFIG_PATHS="+session.ContainerProjectPath+":"+miseTrusted)
	} else {
		env = append(env,
			"MISE_TRUSTED_CONFIG_PATHS="+miseTrusted,
			"MISE_IGNORED_CONFIG_PATHS="+session.ContainerProjectPath,
		)
	}
	env = append(env, formatGitConfigEnv(gitOverrides)...)
	env = append(env, cacheEnv...)

	effectiveEnvPassthrough := intersectLiveSessionEnvPassthrough(cfg, profile, session)
	for _, key := range effectiveEnvPassthrough {
		if err := validateContainerEnvKey(key); err != nil {
			continue
		}
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}

	var tmpfs []string
	if readOnlyRoot {
		tmpfs = []string{"/tmp:rw,exec,nosuid,nodev", "/var/tmp:rw,exec,nosuid,nodev"}
	}

	labels := map[string]string{
		labelWorkSessionName: session.Name,
		labelWorkStateRoot:   hashStateRoot(stateRoot),
	}
	if strings.TrimSpace(session.SessionID) != "" {
		labels[labelWorkSessionID] = session.SessionID
	}

	return containerStartSpec{
		Name:         session.ContainerName,
		Image:        session.Image,
		User:         containerUserForOS(rtName, runtime.GOOS, os.Getuid(), os.Getgid()),
		Workdir:      session.ContainerProjectPath,
		Home:         containerHome,
		ReadOnlyRoot: readOnlyRoot,
		SSH:          sshEnabled,
		SSHRelayDir:  sshRelayDir,
		Network:      networkMode,
		PidsLimit:    pidsLimit,
		CPUs:         session.CPUs,
		Memory:       session.Memory,
		Mounts:       mounts,
		Ports:        session.Ports,
		Tmpfs:        tmpfs,
		Labels:       labels,
		Env:          env,
		Command:      []string{"sleep", "infinity"},
	}, nil
}

func copyAllowedRegularFilesInRoot(srcDir string, dstRoot *os.Root, allowed []string) error {
	for _, name := range allowed {
		srcPath := filepath.Join(srcDir, name)
		info, err := os.Stat(srcPath)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := copyFileToRoot(srcPath, dstRoot, name, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func copyAllowedEntriesInRoot(srcDir string, dstRoot *os.Root, allowed []string) error {
	for _, name := range allowed {
		srcPath := filepath.Join(srcDir, name)
		info, err := os.Lstat(srcPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			targetInfo, statErr := os.Stat(srcPath)
			if statErr != nil || !targetInfo.Mode().IsRegular() {
				continue
			}
			if err := copyFileToRoot(srcPath, dstRoot, name, targetInfo.Mode().Perm()); err != nil {
				return err
			}
			continue
		}
		if info.IsDir() {
			childRoot, mkErr := ensureDirInRoot(dstRoot, name)
			if mkErr != nil {
				return mkErr
			}
			copyErr := copyDirNoSymlinksInRoot(srcPath, childRoot)
			_ = childRoot.Close()
			if copyErr != nil {
				return copyErr
			}
			continue
		}
		if info.Mode().IsRegular() {
			if err := copyFileToRoot(srcPath, dstRoot, name, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}
