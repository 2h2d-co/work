package work

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	lazyAutoAttachRepoLimit  = 4
	maxControlFileSizeBytes  = 16 * 1024 * 1024
	containerCacheMountPoint = "/cache"
	containerMiseDataDir     = "/mise"
)

type workspaceTarget struct {
	Mode       string
	SourcePath string
	Name       string
	Key        string
}

type sessionCreateOptions struct {
	Name               string
	WorkspacePath      string
	ForceWorkspaceRoot bool
	Repos              []string
	Branch             string
	MountPath          string
	RuntimeOverride    string
	CopyEnv            bool
	NoSeed             bool
}

func detectWorkspaceTarget(ctx context.Context, targetDir string, forceWorkspaceRoot bool) (workspaceTarget, error) {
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
	canonical, err := evalSymlinksOrAbs(expanded)
	if err != nil {
		return workspaceTarget{}, fmt.Errorf("resolve workspace path %s: %w", dir, err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return workspaceTarget{}, fmt.Errorf("stat workspace path %s: %w", canonical, err)
	}
	if !info.IsDir() {
		return workspaceTarget{}, fmt.Errorf("workspace path %s is not a directory", canonical)
	}

	if !forceWorkspaceRoot {
		if gitRoot, ok, err := gitTopLevel(ctx, canonical); err != nil {
			return workspaceTarget{}, err
		} else if ok {
			return workspaceTarget{
				Mode:       workspaceModeWorktree,
				SourcePath: gitRoot,
				Name:       filepath.Base(gitRoot),
				Key:        projectKeyForPath(gitRoot),
			}, nil
		}
	}

	return workspaceTarget{
		Mode:       workspaceModeWorkspace,
		SourcePath: canonical,
		Name:       filepath.Base(canonical),
		Key:        projectKeyForPath(canonical),
	}, nil
}

func resolveContainerProjectPath(cfg *Config, projectCfg ProjectConfig, target workspaceTarget, mountPathOverride string) (string, error) {
	if strings.TrimSpace(mountPathOverride) != "" {
		if err := validateContainerAbsPath("--mount-path", mountPathOverride); err != nil {
			return "", err
		}
		return path.Clean(strings.TrimSpace(mountPathOverride)), nil
	}
	canonicalRoot := cfg.Container.EffectiveCanonicalRoot()
	if strings.TrimSpace(projectCfg.Container.CanonicalRoot) != "" {
		canonicalRoot = path.Clean(strings.TrimSpace(projectCfg.Container.CanonicalRoot))
	}
	return path.Join(canonicalRoot, target.Name), nil
}

func resolveContainerHome(cfg *Config, projectCfg ProjectConfig) string {
	if strings.TrimSpace(projectCfg.Container.Home) != "" {
		return path.Clean(strings.TrimSpace(projectCfg.Container.Home))
	}
	return cfg.Container.EffectiveHome()
}

func resolveEffectiveContainerSettings(cfg *Config, projectCfg ProjectConfig, runtimeOverride string) (runtimeName, image, shell string, sshEnabled, readOnlyRoot bool, cpus int, memory string) {
	runtimeName = cfg.Container.EffectiveRuntime()
	if strings.TrimSpace(projectCfg.Container.Runtime) != "" {
		runtimeName = strings.TrimSpace(projectCfg.Container.Runtime)
	}
	if strings.TrimSpace(runtimeOverride) != "" {
		runtimeName = strings.TrimSpace(runtimeOverride)
	}

	image = cfg.Container.BaseImage
	if strings.TrimSpace(projectCfg.Container.Image) != "" {
		image = strings.TrimSpace(projectCfg.Container.Image)
	}

	shell = cfg.Container.Shell
	if strings.TrimSpace(projectCfg.Container.Shell) != "" {
		shell = strings.TrimSpace(projectCfg.Container.Shell)
	}

	sshEnabled = cfg.Container.SSH
	if projectCfg.Container.SSH != nil {
		sshEnabled = *projectCfg.Container.SSH
	}

	readOnlyRoot = cfg.Container.ReadOnlyRoot
	if projectCfg.Container.ReadOnlyRoot != nil {
		readOnlyRoot = *projectCfg.Container.ReadOnlyRoot
	}

	cpus = cfg.Container.CPUs
	if projectCfg.Container.CPUs > 0 {
		cpus = projectCfg.Container.CPUs
	}

	memory = cfg.Container.Memory
	if strings.TrimSpace(projectCfg.Container.Memory) != "" {
		memory = strings.TrimSpace(projectCfg.Container.Memory)
	}

	return runtimeName, image, shell, sshEnabled, readOnlyRoot, cpus, memory
}

func materializeSessionWorkspace(
	ctx context.Context,
	cfg *Config,
	projectCfg ProjectConfig,
	target workspaceTarget,
	opts sessionCreateOptions,
	rtName string,
	image string,
	shell string,
) (sessionRecord, projectRecord, string, error) {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	id, err := newUUIDv4()
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	containerProjectPath, err := resolveContainerProjectPath(cfg, projectCfg, target, opts.MountPath)
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	containerHome := resolveContainerHome(cfg, projectCfg)

	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = defaultWorkBranch(opts.Name, id)
	}

	sessionRoot, workspacePath, homePath, logsPath, err := createSessionDirectories(stateRoot, target.Key, id)
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}

	var attached []attachedRepo
	cleanupWorktrees := func(cause error) (sessionRecord, projectRecord, string, error) {
		for _, repo := range attached {
			_ = removeLinkedWorktree(ctx, repo.SourcePath, repo.WorktreePath)
		}
		return sessionRecord{}, projectRecord{}, "", removeSessionRootOnError(sessionRoot, cause)
	}

	switch target.Mode {
	case workspaceModeWorktree:
		repo, wtErr := createLinkedWorktree(ctx, target.Name, target.SourcePath, workspacePath, branch)
		if wtErr != nil {
			return cleanupWorktrees(wtErr)
		}
		attached = append(attached, repo)
		workspacePath = repo.WorktreePath
		if err := copyIgnoredFiles(target.SourcePath, workspacePath, opts.CopyEnv, projectCfg.effectiveCopyIgnored()); err != nil {
			return cleanupWorktrees(err)
		}
	case workspaceModeWorkspace:
		if err := os.Mkdir(workspacePath, 0o700); err != nil {
			return cleanupWorktrees(fmt.Errorf("create session workspace %s: %w", workspacePath, err))
		}
		if err := materializeWorkspaceControlFiles(target.SourcePath, workspacePath); err != nil {
			return cleanupWorktrees(err)
		}
		if err := copyIgnoredFiles(target.SourcePath, workspacePath, opts.CopyEnv, projectCfg.effectiveCopyIgnored()); err != nil {
			return cleanupWorktrees(err)
		}
		reposToAttach, err := selectInitialWorkspaceRepos(target.SourcePath, opts.Repos)
		if err != nil {
			return cleanupWorktrees(err)
		}
		for _, relRepo := range reposToAttach {
			sourceRepo := filepath.Join(target.SourcePath, filepath.FromSlash(relRepo))
			destRepo := filepath.Join(workspacePath, filepath.FromSlash(relRepo))
			repo, wtErr := createLinkedWorktree(ctx, relRepo, sourceRepo, destRepo, branch)
			if wtErr != nil {
				return cleanupWorktrees(wtErr)
			}
			attached = append(attached, repo)
			if err := copyIgnoredFiles(sourceRepo, repo.WorktreePath, opts.CopyEnv, nil); err != nil {
				return cleanupWorktrees(err)
			}
		}
	default:
		return cleanupWorktrees(fmt.Errorf("unsupported workspace mode %q", target.Mode))
	}

	canonicalWorkspace, err := evalSymlinksOrAbs(workspacePath)
	if err == nil {
		workspacePath = canonicalWorkspace
	}
	canonicalHome, err := evalSymlinksOrAbs(homePath)
	if err == nil {
		homePath = canonicalHome
	}

	now := time.Now()
	project := projectRecord{
		Key:        target.Key,
		SourcePath: target.SourcePath,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	session := sessionRecord{
		ID:                   id,
		ProjectKey:           target.Key,
		SourcePath:           target.SourcePath,
		Name:                 opts.Name,
		RepoPath:             workspacePath,
		HomePath:             homePath,
		LogsPath:             logsPath,
		ContainerProjectPath: containerProjectPath,
		ContainerHome:        containerHome,
		ContainerName:        "work-" + id,
		Runtime:              rtName,
		WorkspaceMode:        target.Mode,
		AttachedRepos:        attached,
		Image:                image,
		Shell:                shell,
		Branch:               branch,
		Status:               sessionStatusStarting,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	return session, project, sessionRoot, nil
}

func selectInitialWorkspaceRepos(workspaceRoot string, requested []string) ([]string, error) {
	parsed := parseRepoList(requested)
	if len(parsed) > 0 {
		validated := make([]string, 0, len(parsed))
		seen := make(map[string]struct{}, len(parsed))
		for _, repo := range parsed {
			cleanRel, err := validateRelativeRepoPath(workspaceRoot, repo)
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

func parseRepoList(raw []string) []string {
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

func validateRelativeRepoPath(workspaceRoot string, rel string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rel))
	if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid child repository path %q", rel)
	}
	full := filepath.Join(workspaceRoot, cleaned)
	info, err := os.Stat(full)
	if err != nil {
		return "", fmt.Errorf("child repository %q not found under %s: %w", rel, workspaceRoot, err)
	}
	if !info.IsDir() || !isGitRepoDir(full) {
		return "", fmt.Errorf("child path %q under %s is not a git repository", rel, workspaceRoot)
	}
	return filepath.ToSlash(cleaned), nil
}

func attachReposToSession(ctx context.Context, session *sessionRecord, repoNames []string, branchOverride string, copyEnv bool) ([]attachedRepo, error) {
	if session.WorkspaceMode != workspaceModeWorkspace {
		return nil, fmt.Errorf("session %s is a single-repo session (%s); `work attach` applies to whole-workspace sessions", session.ID, session.WorkspaceMode)
	}
	if strings.TrimSpace(session.SourcePath) == "" {
		return nil, fmt.Errorf("session %s has no source workspace path recorded", session.ID)
	}

	existing := make(map[string]struct{}, len(session.AttachedRepos))
	for _, repo := range session.AttachedRepos {
		existing[repo.Name] = struct{}{}
	}

	branch := strings.TrimSpace(branchOverride)
	if branch == "" {
		branch = session.Branch
	}
	if branch == "" {
		branch = defaultWorkBranch(session.Name, session.ID)
	}

	requested := parseRepoList(repoNames)
	if len(requested) == 0 {
		return nil, errors.New("at least one repository name is required")
	}

	var newlyAttached []attachedRepo
	for _, raw := range requested {
		relRepo, err := validateRelativeRepoPath(session.SourcePath, raw)
		if err != nil {
			return newlyAttached, err
		}
		if _, ok := existing[relRepo]; ok {
			continue
		}
		sourceRepo := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
		destRepo := filepath.Join(session.RepoPath, filepath.FromSlash(relRepo))
		repo, err := createLinkedWorktree(ctx, relRepo, sourceRepo, destRepo, branch)
		if err != nil {
			return newlyAttached, err
		}
		if err := copyIgnoredFiles(sourceRepo, repo.WorktreePath, copyEnv, nil); err != nil {
			_ = removeLinkedWorktree(ctx, repo.SourcePath, repo.WorktreePath)
			return newlyAttached, err
		}
		session.AttachedRepos = append(session.AttachedRepos, repo)
		existing[relRepo] = struct{}{}
		newlyAttached = append(newlyAttached, repo)
	}
	return newlyAttached, nil
}

func materializeWorkspaceControlFiles(sourceRoot string, destRoot string) error {
	entries, err := os.ReadDir(sourceRoot)
	if err != nil {
		return fmt.Errorf("read workspace root %s: %w", sourceRoot, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip {
			continue
		}
		srcPath := filepath.Join(sourceRoot, name)
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		dstPath := filepath.Join(destRoot, name)
		if info.IsDir() {
			if isGitRepoDir(srcPath) {
				continue
			}
			if err := copyWorkspaceDirSkippingRepos(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		if info.Mode().IsRegular() && info.Size() <= maxControlFileSizeBytes {
			if err := cloneFileCoW(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyWorkspaceDirSkippingRepos(srcDir string, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	hasCopyableContent := false
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		info, lstatErr := os.Lstat(srcPath)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() && isGitRepoDir(srcPath) {
			continue
		}
		hasCopyableContent = true
		break
	}
	if !hasCopyableContent {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		dstPath := filepath.Join(dstDir, name)
		if info.IsDir() {
			if isGitRepoDir(srcPath) {
				continue
			}
			if err := copyWorkspaceDirSkippingRepos(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		if info.Mode().IsRegular() && info.Size() <= maxControlFileSizeBytes {
			if err := cloneFileCoW(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyIgnoredFiles(sourceRoot string, destRoot string, copyEnv bool, extraPatterns []string) error {
	var patterns []string
	if copyEnv {
		patterns = append(patterns, ".env", ".env.local", ".env.development", ".env.test")
	}
	patterns = append(patterns, extraPatterns...)
	seen := make(map[string]struct{}, len(patterns))
	for _, raw := range patterns {
		cleaned := filepath.Clean(strings.TrimSpace(raw))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		src := filepath.Join(sourceRoot, cleaned)
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		dst := filepath.Join(destRoot, cleaned)
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		if err := cloneFileCoW(src, dst, info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func prepareSessionHomeAndMounts(
	tools ToolsConfig,
	sessionHome string,
	containerHome string,
	containerProjectPath string,
	hostHome string,
) ([]mountSpec, []gitConfigOverride, error) {
	var mounts []mountSpec

	gitOverrides, err := prepareGitAndSSHConfig(sessionHome, containerHome, hostHome)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(hostHome) == "" {
		return mounts, gitOverrides, nil
	}

	// Pi agent: copy host ~/.pi/agent excluding sessions/ and notes-telemetry/,
	// and persist the current canonical project's session dir writable on the host.
	if tools.PiEnabled() {
		hostPiAgent := filepath.Join(hostHome, ".pi", "agent")
		if info, err := os.Stat(hostPiAgent); err == nil && info.IsDir() {
			destPiAgent := filepath.Join(sessionHome, ".pi", "agent")
			if err := copyDirExcluding(hostPiAgent, destPiAgent, map[string]struct{}{
				"sessions":        {},
				"notes-telemetry": {},
			}); err != nil {
				return nil, nil, fmt.Errorf("copy Pi agent config: %w", err)
			}
			piKey := projectKeyForPath(containerProjectPath)
			hostSessionsDir := filepath.Join(hostPiAgent, "sessions", piKey)
			if err := os.MkdirAll(hostSessionsDir, 0o700); err != nil {
				return nil, nil, fmt.Errorf("create host Pi sessions dir: %w", err)
			}
			destSessionsDir := filepath.Join(destPiAgent, "sessions", piKey)
			if err := os.MkdirAll(destSessionsDir, 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostSessionsDir,
				Target: path.Join(containerHome, ".pi", "agent", "sessions", piKey),
			})

			hostNotesRoot := filepath.Join(hostPiAgent, "notes-telemetry")
			if notesInfo, err := os.Stat(hostNotesRoot); err == nil && notesInfo.IsDir() {
				hostNotesDir := filepath.Join(hostNotesRoot, piKey)
				if err := os.MkdirAll(hostNotesDir, 0o700); err != nil {
					return nil, nil, fmt.Errorf("create host Pi notes-telemetry dir: %w", err)
				}
				destNotesDir := filepath.Join(destPiAgent, "notes-telemetry", piKey)
				if err := os.MkdirAll(destNotesDir, 0o700); err != nil {
					return nil, nil, err
				}
				mounts = append(mounts, mountSpec{
					Source: hostNotesDir,
					Target: path.Join(containerHome, ".pi", "agent", "notes-telemetry", piKey),
				})
			}
		}
	}

	// Antigravity CLI (agy): bind-mount ~/.gemini/antigravity-cli (plus OAuth/config files
	// under ~/.gemini when present) so auth and canonical-path conversations persist on the host.
	if tools.AgyEnabled() {
		hostGeminiDir := filepath.Join(hostHome, ".gemini")
		hostAgyDir := filepath.Join(hostGeminiDir, "antigravity-cli")
		if info, err := os.Stat(hostAgyDir); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".gemini", "antigravity-cli"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostAgyDir,
				Target: path.Join(containerHome, ".gemini", "antigravity-cli"),
			})
			for _, extra := range []struct {
				name     string
				readOnly bool
				isDir    bool
			}{
				{name: "oauth_creds.json", readOnly: false},
				{name: "google_accounts.json", readOnly: true},
				{name: "settings.json", readOnly: true},
				{name: "skills", readOnly: true, isDir: true},
			} {
				src := filepath.Join(hostGeminiDir, extra.name)
				eInfo, eErr := os.Stat(src)
				if eErr != nil {
					continue
				}
				if extra.isDir && !eInfo.IsDir() || !extra.isDir && !eInfo.Mode().IsRegular() {
					continue
				}
				if extra.isDir {
					if err := os.MkdirAll(filepath.Join(sessionHome, ".gemini", extra.name), 0o700); err != nil {
						return nil, nil, err
					}
				}
				mounts = append(mounts, mountSpec{
					Source:   src,
					Target:   path.Join(containerHome, ".gemini", extra.name),
					ReadOnly: extra.readOnly,
				})
			}
		}
	}

	// OpenAI Codex CLI: bind-mount ~/.codex when present so auth.json, sessions, and
	// global state persist across container sessions on the same host.
	if tools.CodexEnabled() {
		hostCodexDir := filepath.Join(hostHome, ".codex")
		if info, err := os.Stat(hostCodexDir); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".codex"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostCodexDir,
				Target: path.Join(containerHome, ".codex"),
			})
		}
	}

	// Claude Code: bind-mount ~/.claude and ~/.claude.json when present so Linux credentials,
	// settings, and project transcripts persist across container sessions on the same host.
	if tools.ClaudeEnabled() {
		hostClaudeDir := filepath.Join(hostHome, ".claude")
		if info, err := os.Stat(hostClaudeDir); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".claude"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostClaudeDir,
				Target: path.Join(containerHome, ".claude"),
			})
		}
		hostClaudeJSON := filepath.Join(hostHome, ".claude.json")
		if info, err := os.Stat(hostClaudeJSON); err == nil && info.Mode().IsRegular() {
			mounts = append(mounts, mountSpec{
				Source: hostClaudeJSON,
				Target: path.Join(containerHome, ".claude.json"),
			})
		}
	}

	// GitHub CLI (gh): mount ~/.config/gh read-only when present.
	if tools.GHEnabled() {
		hostGHDir := filepath.Join(hostHome, ".config", "gh")
		if info, err := os.Stat(hostGHDir); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".config", "gh"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source:   hostGHDir,
				Target:   path.Join(containerHome, ".config", "gh"),
				ReadOnly: true,
			})
		}
	}

	// Azure CLI (opt-in): mount ~/.azure when present.
	if tools.AzureEnabled() {
		hostAzureDir := filepath.Join(hostHome, ".azure")
		if info, err := os.Stat(hostAzureDir); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".azure"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostAzureDir,
				Target: path.Join(containerHome, ".azure"),
			})
		}
	}

	// Cloudflare Wrangler (opt-in): mount ~/.config/.wrangler and/or ~/.wrangler when present.
	if tools.CloudflareEnabled() {
		hostWranglerConfig := filepath.Join(hostHome, ".config", ".wrangler")
		if info, err := os.Stat(hostWranglerConfig); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".config", ".wrangler"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostWranglerConfig,
				Target: path.Join(containerHome, ".config", ".wrangler"),
			})
		}
		hostWranglerHome := filepath.Join(hostHome, ".wrangler")
		if info, err := os.Stat(hostWranglerHome); err == nil && info.IsDir() {
			if err := os.MkdirAll(filepath.Join(sessionHome, ".wrangler"), 0o700); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostWranglerHome,
				Target: path.Join(containerHome, ".wrangler"),
			})
		}
	}

	return mounts, gitOverrides, nil
}

// discoverHostCacheMounts returns OS-safe package/download cache bind mounts.
// It deliberately never mounts host MISE_DATA_DIR (~/.local/share/mise) because
// installed tool binaries are OS/architecture-specific (e.g. macOS Mach-O vs Linux ELF).
func discoverHostCacheMounts(hostHome string, cacheRootOverride string, stateRoot string, goos string) ([]mountSpec, []string) {
	var mounts []mountSpec
	env := []string{
		"XDG_CACHE_HOME=" + containerCacheMountPoint,
		"UV_LINK_MODE=copy",
	}

	if strings.TrimSpace(cacheRootOverride) != "" {
		root := filepath.Clean(strings.TrimSpace(cacheRootOverride))
		entries := []struct {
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
		for _, e := range entries {
			src := filepath.Join(root, e.sub)
			if err := os.MkdirAll(src, 0o750); err != nil {
				continue
			}
			mounts = append(mounts, mountSpec{Source: src, Target: e.target})
			env = append(env, e.envKey+"="+e.target)
		}
		return mounts, env
	}

	// Provision a container-safe Go build cache under stateRoot so repeated `go test` / `go build`
	// runs across sessions reuse compiled packages without sharing macOS host build artifacts.
	if strings.TrimSpace(stateRoot) != "" {
		goBuildDir := filepath.Join(filepath.Clean(stateRoot), "cache", "go-build")
		if err := os.MkdirAll(goBuildDir, 0o750); err == nil {
			goBuildTarget := path.Join(containerCacheMountPoint, "go", "build")
			mounts = append(mounts, mountSpec{Source: goBuildDir, Target: goBuildTarget})
			env = append(env, "GOCACHE="+goBuildTarget)
		}
	}

	if strings.TrimSpace(hostHome) == "" {
		return mounts, env
	}

	addDirMount := func(candidates []string, target string, envKey string) {
		for _, candidate := range candidates {
			if strings.TrimSpace(candidate) == "" {
				continue
			}
			cleaned := filepath.Clean(candidate)
			if !filepath.IsAbs(cleaned) {
				continue
			}
			info, err := os.Stat(cleaned)
			if err == nil && info.IsDir() {
				mounts = append(mounts, mountSpec{
					Source: cleaned,
					Target: target,
				})
				if envKey != "" {
					env = append(env, envKey+"="+target)
				}
				return
			}
		}
	}

	var miseCacheCandidates []string
	if goos == "darwin" {
		miseCacheCandidates = append(miseCacheCandidates, filepath.Join(hostHome, "Library", "Caches", "mise"))
	}
	miseCacheCandidates = append(miseCacheCandidates, filepath.Join(hostHome, ".cache", "mise"))

	var pnpmCandidates []string
	if goos == "darwin" {
		pnpmCandidates = append(pnpmCandidates, filepath.Join(hostHome, "Library", "pnpm", "store"))
	}
	pnpmCandidates = append(pnpmCandidates, filepath.Join(hostHome, ".local", "share", "pnpm", "store"))

	var uvCandidates []string
	if goos == "darwin" {
		uvCandidates = append(uvCandidates, filepath.Join(hostHome, "Library", "Caches", "uv"))
	}
	uvCandidates = append(uvCandidates, filepath.Join(hostHome, ".cache", "uv"))

	npmCandidates := []string{filepath.Join(hostHome, ".npm")}
	goModCandidates := []string{filepath.Join(hostHome, "go", "pkg", "mod")}

	addDirMount(miseCacheCandidates, path.Join(containerCacheMountPoint, "mise"), "MISE_CACHE_DIR")
	addDirMount(pnpmCandidates, path.Join(containerCacheMountPoint, "pnpm", "store"), "PNPM_STORE_DIR")
	addDirMount(uvCandidates, path.Join(containerCacheMountPoint, "uv"), "UV_CACHE_DIR")
	addDirMount(npmCandidates, path.Join(containerCacheMountPoint, "npm"), "NPM_CONFIG_CACHE")
	addDirMount(goModCandidates, path.Join(containerCacheMountPoint, "go", "pkg", "mod"), "GOMODCACHE")

	return mounts, env
}

func miseVolumeNameForImage(imageID string) string {
	trimmed := strings.TrimSpace(imageID)
	trimmed = strings.TrimPrefix(trimmed, "sha256:")
	var hex strings.Builder
	for _, r := range strings.ToLower(trimmed) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			hex.WriteRune(r)
			if hex.Len() == 12 {
				break
			}
		}
	}
	if hex.Len() == 0 {
		return ""
	}
	return "work-mise-" + hex.String()
}

func collectWorkspaceGitDirs(ctx context.Context, session sessionRecord, rtName string) []string {
	seen := make(map[string]struct{}, len(session.AttachedRepos))
	var dirs []string
	add := func(gitDir string) {
		trimmed := strings.TrimSpace(gitDir)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		seen[trimmed] = struct{}{}
		dirs = append(dirs, trimmed)
	}

	for _, repo := range session.AttachedRepos {
		add(repo.GitDir)
	}

	// On Docker, pre-mount every discovered child repo's .git common dir (never working trees)
	// so `work attach` materializes new worktrees with zero container restart.
	if rtName == runtimeDocker && session.WorkspaceMode == workspaceModeWorkspace && strings.TrimSpace(session.SourcePath) != "" {
		if discovered, err := discoverChildGitRepos(session.SourcePath); err == nil {
			for _, relRepo := range discovered {
				repoPath := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
				if commonDir, err := gitCommonDir(ctx, repoPath); err == nil {
					add(commonDir)
				}
			}
		}
	}
	return dirs
}

func buildContainerStartSpec(
	ctx context.Context,
	cfg *Config,
	projectCfg ProjectConfig,
	session sessionRecord,
	hostHome string,
	imageID string,
) (containerStartSpec, error) {
	rtName, _, _, sshEnabled, readOnlyRoot, cpus, memory := resolveEffectiveContainerSettings(cfg, projectCfg, session.Runtime)

	containerHome := session.ContainerHome
	if containerHome == "" {
		containerHome = resolveContainerHome(cfg, projectCfg)
	}
	canonicalRoot := cfg.Container.EffectiveCanonicalRoot()
	if strings.TrimSpace(projectCfg.Container.CanonicalRoot) != "" {
		canonicalRoot = path.Clean(strings.TrimSpace(projectCfg.Container.CanonicalRoot))
	}

	mounts := []mountSpec{
		{Source: session.RepoPath, Target: session.ContainerProjectPath},
		{Source: session.HomePath, Target: containerHome},
	}

	for _, gitDir := range collectWorkspaceGitDirs(ctx, session, rtName) {
		mounts = append(mounts, mountSpec{
			Source: gitDir,
			Target: gitDir,
		})
	}

	homeMounts, gitOverrides, err := prepareSessionHomeAndMounts(
		cfg.Tools,
		session.HomePath,
		containerHome,
		session.ContainerProjectPath,
		hostHome,
	)
	if err != nil {
		return containerStartSpec{}, err
	}
	mounts = append(mounts, homeMounts...)

	// On Docker, mount an image-ID-keyed named volume at /mise so Docker auto-populates
	// baked Mise tools on first mount, keeps /mise writable under --read-only, shares
	// lazily-installed project tools across sessions, and rotates cleanly on image rebuild.
	if rtName == runtimeDocker {
		if volName := miseVolumeNameForImage(imageID); volName != "" {
			mounts = append(mounts, mountSpec{
				Source:   volName,
				Target:   containerMiseDataDir,
				IsVolume: true,
			})
		}
	}

	cacheRoot, err := cfg.CacheRootPath()
	if err != nil {
		return containerStartSpec{}, err
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return containerStartSpec{}, err
	}
	cacheMounts, cacheEnv := discoverHostCacheMounts(hostHome, cacheRoot, stateRoot, runtime.GOOS)
	mounts = append(mounts, cacheMounts...)

	env := []string{
		"HOME=" + containerHome,
		"MISE_DATA_DIR=" + containerMiseDataDir,
		"MISE_STATE_DIR=" + path.Join(containerHome, ".local", "state", "mise"),
		"MISE_TRUSTED_CONFIG_PATHS=" + canonicalRoot + ":" + containerHome + ":" + containerMiseDataDir,
		"WORK_SESSION_ID=" + session.ID,
		"WORK_SESSION_NAME=" + session.Name,
	}
	env = append(env, formatGitConfigEnv(gitOverrides)...)
	env = append(env, cacheEnv...)

	for _, key := range projectCfg.effectiveEnvPassthrough(cfg.Container.EnvPassthrough) {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}

	var tmpfs []string
	if readOnlyRoot {
		tmpfs = []string{"/tmp", "/var/tmp"}
	}

	return containerStartSpec{
		Name:         session.ContainerName,
		Image:        session.Image,
		User:         containerUserForOS(rtName, runtime.GOOS, os.Getuid(), os.Getgid()),
		Workdir:      session.ContainerProjectPath,
		Home:         containerHome,
		ReadOnlyRoot: readOnlyRoot,
		SSH:          sshEnabled,
		CPUs:         cpus,
		Memory:       memory,
		Mounts:       mounts,
		Tmpfs:        tmpfs,
		Env:          env,
		Command:      []string{"sleep", "infinity"},
	}, nil
}

func copyDirExcluding(srcDir string, dstDir string, excludeTop map[string]struct{}) error {
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if _, excluded := excludeTop[name]; excluded {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		dstPath := filepath.Join(dstDir, name)
		if info.IsDir() {
			if err := copyDirExcluding(srcPath, dstPath, nil); err != nil {
				return err
			}
			continue
		}
		if info.Mode().IsRegular() {
			if err := cloneFileCoW(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(srcPath string, dstPath string, perm os.FileMode) (err error) {
	in, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	mode := perm
	if mode == 0 {
		mode = 0o600
	}
	out, err := os.OpenFile(filepath.Clean(dstPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		return errors.Join(copyErr, out.Close())
	}
	return out.Close()
}
