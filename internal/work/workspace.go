package work

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	lazyAutoAttachRepoLimit  = 4
	maxControlFileSizeBytes  = 16 * 1024 * 1024
	containerCacheMountPoint = "/cache"
	containerMiseDataDir     = "/mise"
	maxGitModulesWalkDepth   = 16
	maxGitModulesWalkEntries = 4096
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
	BaseRef            string
	MountPath          string
	RuntimeOverride    string
	IsolationOverride  string
	CopyEnv            bool
	NoDeps             bool
	IfExists           string
	Owner              string
	Labels             map[string]string
	Ports              []portSpec
	Pitchfork          bool
	Profile            string
	Offline            bool
	WorkspaceExplicit  bool
	ProfileExplicit    bool
	OfflineExplicit    bool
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

func resolveEffectiveContainerSettings(cfg *Config, projectCfg ProjectConfig, runtimeOverride string) (runtimeName, image, shell string, cpus int, memory string) {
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

	cpus = cfg.Container.CPUs
	if projectCfg.Container.CPUs > 0 {
		cpus = projectCfg.Container.CPUs
	}

	memory = cfg.Container.Memory
	if strings.TrimSpace(projectCfg.Container.Memory) != "" {
		memory = strings.TrimSpace(projectCfg.Container.Memory)
	}

	return runtimeName, image, shell, cpus, memory
}

func resolveEffectiveSSH(cfg *Config, projectCfg ProjectConfig, profile resolvedProfile) bool {
	if profile.SSHExplicit {
		if !profile.SSH {
			return false
		}
		if projectCfg.Container.SSH != nil && !*projectCfg.Container.SSH {
			return false
		}
		return true
	}
	sshEnabled := cfg != nil && cfg.Container.SSH
	if projectCfg.Container.SSH != nil && !*projectCfg.Container.SSH {
		sshEnabled = false
	}
	return sshEnabled
}

func prepareSessionWorkspaceReservation(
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
	canonicalRoot := cfg.Container.EffectiveCanonicalRoot()
	if strings.TrimSpace(projectCfg.Container.CanonicalRoot) != "" {
		canonicalRoot = path.Clean(strings.TrimSpace(projectCfg.Container.CanonicalRoot))
	}
	containerHome := resolveContainerHome(cfg, projectCfg)
	if err := validateContainerAbsPath("container.project_path", containerProjectPath); err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	if err := validateContainerHomePath("container.home", containerHome); err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	if err := validateContainerPathSeparation("container.project_path", containerProjectPath, "container.home", containerHome); err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	if err := validateContainerPathSeparation("container.canonical_root", canonicalRoot, "container.home", containerHome); err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}

	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = defaultWorkBranch(opts.Name, id)
	}
	profile, err := resolveProfile(cfg, opts.Profile)
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	isolationMode := resolveEffectiveIsolationModeWithProfile(cfg, profile, projectCfg, opts.IsolationOverride)

	sessionRoot, workspacePath, homePath, logsPath, err := createSessionDirectories(stateRoot, target.Key, id)
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	if canonicalHome, evalErr := evalSymlinksOrAbs(homePath); evalErr == nil {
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
		IsolationMode:        isolationMode,
		Image:                image,
		Shell:                shell,
		Branch:               branch,
		BaseCommit:           strings.TrimSpace(opts.BaseRef),
		Owner:                strings.TrimSpace(opts.Owner),
		Labels:               maps.Clone(opts.Labels),
		Profile:              strings.TrimSpace(opts.Profile),
		Offline:              opts.Offline || profile.Network == networkNone,
		Status:               sessionStatusStarting,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	return session, project, sessionRoot, nil
}

func populateSessionWorkspace(
	ctx context.Context,
	projectCfg ProjectConfig,
	target workspaceTarget,
	opts sessionCreateOptions,
	session *sessionRecord,
) error {
	workspacePath := session.RepoPath
	isolationMode := session.IsolationMode
	branch := session.Branch

	var attached []attachedRepo
	cleanupWorktrees := func(cause error) error {
		cleanupSession := sessionRecord{IsolationMode: isolationMode, RepoPath: workspacePath}
		for i := len(attached) - 1; i >= 0; i-- {
			rollbackAttachedRepo(ctx, cleanupSession, attached[i])
		}
		return cause
	}

	switch target.Mode {
	case workspaceModeWorktree:
		repo, wtErr := materializeAttachedRepo(ctx, isolationMode, target.Name, target.SourcePath, workspacePath, branch, opts.BaseRef)
		if wtErr != nil {
			return cleanupWorktrees(wtErr)
		}
		attached = append(attached, repo)
		workspacePath = repo.WorktreePath
		copied, err := copyIgnoredFilesTracked(target.SourcePath, workspacePath, opts.CopyEnv, projectCfg.effectiveCopyIgnored())
		if err != nil {
			return cleanupWorktrees(err)
		}
		if err := recordCopiedIgnoredFiles(filepath.Dir(workspacePath), ".", copied); err != nil {
			return cleanupWorktrees(err)
		}
	case workspaceModeWorkspace:
		if err := os.Mkdir(workspacePath, 0o700); err != nil {
			return cleanupWorktrees(fmt.Errorf("create session workspace %s: %w", workspacePath, err))
		}
		if err := materializeWorkspaceControlFiles(target.SourcePath, workspacePath); err != nil {
			return cleanupWorktrees(err)
		}
		rootCopied, err := copyIgnoredFilesTracked(target.SourcePath, workspacePath, opts.CopyEnv, projectCfg.effectiveCopyIgnored())
		if err != nil {
			return cleanupWorktrees(err)
		}
		sessionDir := filepath.Dir(workspacePath)
		if err := recordCopiedIgnoredFiles(sessionDir, ".", rootCopied); err != nil {
			return cleanupWorktrees(err)
		}
		if err := writeWorkspaceControlFilesManifest(sessionDir, workspacePath, nil); err != nil {
			return cleanupWorktrees(err)
		}
		reposToAttach, err := selectInitialWorkspaceRepos(target.SourcePath, opts.Repos)
		if err != nil {
			return cleanupWorktrees(err)
		}
		for _, relRepo := range reposToAttach {
			sourceRepo := filepath.Join(target.SourcePath, filepath.FromSlash(relRepo))
			repo, wtErr := materializeAttachedRepoInSession(ctx, isolationMode, sessionDir, workspacePath, relRepo, sourceRepo, branch, opts.BaseRef)
			if wtErr != nil {
				return cleanupWorktrees(wtErr)
			}
			attached = append(attached, repo)
			repoCopied, copyErr := copyIgnoredFilesTracked(sourceRepo, repo.WorktreePath, opts.CopyEnv, nil)
			if copyErr != nil {
				return cleanupWorktrees(copyErr)
			}
			if recErr := recordCopiedIgnoredFiles(sessionDir, relRepo, repoCopied); recErr != nil {
				return cleanupWorktrees(recErr)
			}
		}
	default:
		return cleanupWorktrees(fmt.Errorf("unsupported workspace mode %q", target.Mode))
	}

	baseCommit := strings.TrimSpace(opts.BaseRef)
	if len(attached) == 1 && attached[0].BaseCommit != "" {
		baseCommit = attached[0].BaseCommit
	}
	if canonicalWorkspace, err := evalSymlinksOrAbs(workspacePath); err == nil {
		workspacePath = canonicalWorkspace
	}

	session.RepoPath = workspacePath
	session.AttachedRepos = attached
	session.BaseCommit = baseCommit
	session.UpdatedAt = time.Now()
	return nil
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
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("invalid child repository path %q", rel)
	}
	cleaned := filepath.Clean(filepath.FromSlash(trimmed))
	if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid child repository path %q", rel)
	}
	canonicalRoot, err := evalSymlinksOrAbs(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root %s: %w", workspaceRoot, err)
	}
	full := filepath.Join(canonicalRoot, cleaned)
	info, err := os.Stat(full)
	if err != nil {
		return "", fmt.Errorf("child repository %q not found under %s: %w", rel, workspaceRoot, err)
	}
	canonicalFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", fmt.Errorf("resolve child repository %q under %s: %w", rel, workspaceRoot, err)
	}
	relToRoot, err := filepath.Rel(canonicalRoot, canonicalFull)
	if err != nil || relToRoot == "." || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("child repository %q resolves outside workspace root %s", rel, workspaceRoot)
	}
	if !info.IsDir() || !isGitRepoDir(canonicalFull) {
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

	sessionDir := filepath.Dir(filepath.Clean(session.RepoPath))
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
		repo, err := materializeAttachedRepoInSession(ctx, effectiveSessionIsolationMode(*session), sessionDir, session.RepoPath, relRepo, sourceRepo, branch, "")
		if err != nil {
			return newlyAttached, err
		}
		repoCopied, copyErr := copyIgnoredFilesTracked(sourceRepo, repo.WorktreePath, copyEnv, nil)
		if copyErr != nil {
			rollbackAttachedRepo(ctx, *session, repo)
			return newlyAttached, copyErr
		}
		if len(repoCopied) > 0 {
			if recErr := recordCopiedIgnoredFiles(sessionDir, relRepo, repoCopied); recErr != nil {
				rollbackAttachedRepo(ctx, *session, repo)
				return newlyAttached, recErr
			}
		}
		session.AttachedRepos = append(session.AttachedRepos, repo)
		existing[relRepo] = struct{}{}
		newlyAttached = append(newlyAttached, repo)
	}
	return newlyAttached, nil
}

func isEnvSecretFile(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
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
		if isEnvSecretFile(name) {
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
		if isEnvSecretFile(name) {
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
		if isEnvSecretFile(name) {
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
	_, err := copyIgnoredFilesTracked(sourceRoot, destRoot, copyEnv, extraPatterns)
	return err
}

func copyIgnoredFilesTracked(sourceRoot string, destRoot string, copyEnv bool, extraPatterns []string) (map[string]string, error) {
	var patterns []string
	if copyEnv {
		patterns = append(patterns, ".env", ".env.local", ".env.development", ".env.test")
	}
	patterns = append(patterns, extraPatterns...)
	if len(patterns) == 0 {
		return map[string]string{}, nil
	}

	canonicalSourceRoot, err := evalSymlinksOrAbs(sourceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve source root %s: %w", sourceRoot, err)
	}
	canonicalDestRoot, err := validateRealDirRoot(destRoot)
	if err != nil {
		return nil, fmt.Errorf("validate destination root %s: %w", destRoot, err)
	}
	destFS, err := os.OpenRoot(canonicalDestRoot)
	if err != nil {
		return nil, fmt.Errorf("open destination root %s: %w", canonicalDestRoot, err)
	}
	defer func() { _ = destFS.Close() }()

	seen := make(map[string]struct{}, len(patterns))
	copied := make(map[string]string)
	for _, raw := range patterns {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
			continue
		}
		cleaned := filepath.Clean(filepath.FromSlash(trimmed))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		if !copyEnv && isEnvSecretFile(filepath.Base(cleaned)) {
			continue
		}

		recordAbsentIfMissingInDest := func() error {
			relSlash := filepath.ToSlash(cleaned)
			parentRel := path.Dir(relSlash)
			leafName := path.Base(relSlash)
			if err := validateRootEntryName(leafName); err != nil {
				return fmt.Errorf("refuse copy_ignored destination %q: %w", cleaned, err)
			}
			dstParentRoot := destFS
			var openedParent *os.Root
			if parentRel != "." {
				sub, subErr := openRealSubpathRoot(destFS, parentRel, "copy_ignored destination directory")
				if errors.Is(subErr, os.ErrNotExist) {
					copied[relSlash] = copiedIgnoredAbsentSentinel
					return nil
				}
				if subErr != nil {
					return subErr
				}
				openedParent = sub
				dstParentRoot = sub
				defer func() { _ = openedParent.Close() }()
			}
			dstInfo, dstStatErr := dstParentRoot.Lstat(leafName)
			if errors.Is(dstStatErr, os.ErrNotExist) {
				copied[relSlash] = copiedIgnoredAbsentSentinel
				return nil
			}
			if dstStatErr != nil {
				return dstStatErr
			}
			if dstInfo.Mode()&os.ModeSymlink == 0 && dstInfo.Mode().IsRegular() {
				sum, hashErr := sha256RegularFileInRoot(dstParentRoot, leafName)
				if hashErr != nil {
					return hashErr
				}
				copied[relSlash] = sum
			}
			return nil
		}

		// Source side (host-only): allow in-root symlinks, reject escapes outside sourceRoot.
		joinedSrc, valErr := validatePathInsideRoot(canonicalSourceRoot, cleaned, "copy_ignored")
		if valErr != nil {
			return nil, valErr
		}
		resolvedSrc, evalErr := filepath.EvalSymlinks(joinedSrc)
		if errors.Is(evalErr, os.ErrNotExist) {
			if recErr := recordAbsentIfMissingInDest(); recErr != nil {
				return nil, recErr
			}
			continue
		}
		if evalErr != nil {
			return nil, evalErr
		}
		relToSrc, relErr := filepath.Rel(canonicalSourceRoot, resolvedSrc)
		if relErr != nil || relToSrc == "." || relToSrc == ".." || strings.HasPrefix(relToSrc, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("copy_ignored %q resolves outside the project root", raw)
		}
		if !copyEnv && isEnvSecretFile(filepath.Base(resolvedSrc)) {
			continue
		}
		info, lstatErr := os.Lstat(resolvedSrc)
		if errors.Is(lstatErr, os.ErrNotExist) {
			if recErr := recordAbsentIfMissingInDest(); recErr != nil {
				return nil, recErr
			}
			continue
		}
		if lstatErr != nil {
			return nil, lstatErr
		}
		if !info.Mode().IsRegular() {
			continue
		}

		// Destination side (container-writable): pin every directory component
		// and file write strictly through *os.Root without ever following symlinks.
		relSlash := filepath.ToSlash(cleaned)
		parentRel := path.Dir(relSlash)
		leafName := path.Base(relSlash)
		if err := validateRootEntryName(leafName); err != nil {
			return nil, fmt.Errorf("refuse copy_ignored destination %q: %w", cleaned, err)
		}

		dstParentRoot := destFS
		var openedParent *os.Root
		if parentRel != "." {
			sub, subErr := ensureDirInRootMode(destFS, parentRel, 0o750)
			if subErr != nil {
				return nil, fmt.Errorf("refuse copy_ignored destination %q: %w", cleaned, subErr)
			}
			openedParent = sub
			dstParentRoot = sub
		}
		closeDstParent := func() {
			if openedParent != nil {
				_ = openedParent.Close()
			}
		}

		if existing, existErr := dstParentRoot.Lstat(leafName); existErr == nil {
			if existing.Mode()&os.ModeSymlink != 0 {
				closeDstParent()
				return nil, fmt.Errorf("refuse copy_ignored destination %q: traverses symlink component %q", cleaned, leafName)
			}
			if existing.IsDir() {
				closeDstParent()
				return nil, fmt.Errorf("refuse copy_ignored destination %q: destination is a directory", cleaned)
			}
		} else if !errors.Is(existErr, os.ErrNotExist) {
			closeDstParent()
			return nil, existErr
		}

		srcParentRoot, srcRootErr := os.OpenRoot(filepath.Dir(resolvedSrc))
		if srcRootErr != nil {
			closeDstParent()
			return nil, srcRootErr
		}
		cloneErr := cloneFileBetweenRoots(srcParentRoot, filepath.Base(resolvedSrc), dstParentRoot, leafName, info.Mode().Perm())
		_ = srcParentRoot.Close()
		if cloneErr != nil {
			closeDstParent()
			return nil, cloneErr
		}
		sum, hashErr := sha256RegularFileInRoot(dstParentRoot, leafName)
		closeDstParent()
		if hashErr != nil {
			return nil, hashErr
		}
		copied[relSlash] = sum
	}
	return copied, nil
}

var piAllowedEntries = []string{
	"auth.json",
	"settings.json",
	"models.json",
	"models-store.json",
	"keybindings.json",
	"mcp.json",
	"APPEND_SYSTEM.md",
	"SYSTEM.md",
	"extensions",
	"skills",
	"prompts",
	"themes",
	"packages",
}

var claudeAllowedEntries = []string{
	"settings.json",
	"CLAUDE.md",
	"CLAUDE.optimized.md",
	"keybindings.json",
	"skills",
	"plugins",
	"commands",
	"agents",
	".credentials.json",
}

type readOnlyOverlayEntry struct {
	name  string
	isDir bool
}

var codexReadOnlyOverlays = []readOnlyOverlayEntry{
	{name: "config.toml", isDir: false},
	{name: "hooks.json", isDir: false},
	{name: "AGENTS.md", isDir: false},
	{name: "skills", isDir: true},
	{name: "plugins", isDir: true},
	{name: "rules", isDir: true},
	{name: "automations", isDir: true},
}

var codexIsolatedFiles = []string{
	"auth.json",
	"config.toml",
	"AGENTS.md",
	"models_cache.json",
}

var agyReadOnlyOverlays = []readOnlyOverlayEntry{
	{name: "settings.json", isDir: false},
	{name: "statusline.sh", isDir: false},
	{name: "bin", isDir: true},
	{name: "builtin", isDir: true},
	{name: "updater", isDir: true},
}

var agyIsolatedGeminiFiles = []string{
	"oauth_creds.json",
	"google_accounts.json",
	"settings.json",
}

var agyIsolatedCLIFiles = []string{
	"settings.json",
}

// claudeProjectKeyForPath encodes a canonical project path the same way Claude
// Code names directories under ~/.claude/projects/ (replacing non-[A-Za-z0-9-]
// runes with '-').
func claudeProjectKeyForPath(p string) string {
	cleaned := path.Clean(strings.TrimSpace(p))
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		isSafe := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-'
		if isSafe {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func appendReadOnlyOverlays(mounts []mountSpec, hostDir string, containerDir string, entries []readOnlyOverlayEntry) []mountSpec {
	for _, entry := range entries {
		src := filepath.Join(hostDir, entry.name)
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			if !entry.isDir {
				continue
			}
			if mkErr := os.MkdirAll(src, 0o750); mkErr != nil {
				continue
			}
			info, err = os.Lstat(src)
			if err != nil {
				continue
			}
		} else if err != nil {
			continue
		}

		mountSrc := src
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, evalErr := filepath.EvalSymlinks(src)
			if evalErr != nil {
				continue
			}
			resolvedInfo, statErr := os.Stat(resolved)
			if statErr != nil {
				continue
			}
			info = resolvedInfo
			mountSrc = resolved
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		mounts = append(mounts, mountSpec{
			Source:   mountSrc,
			Target:   path.Join(containerDir, entry.name),
			ReadOnly: true,
		})
	}
	return mounts
}

func collectTranscriptContainerPaths(containerProjectPath string, childRepoNames []string) []string {
	root := path.Clean(strings.TrimSpace(containerProjectPath))
	paths := []string{root}
	seen := map[string]struct{}{root: {}}
	for _, raw := range childRepoNames {
		cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(raw)))
		if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
			continue
		}
		childPath := path.Join(root, cleaned)
		if _, dup := seen[childPath]; dup {
			continue
		}
		seen[childPath] = struct{}{}
		paths = append(paths, childPath)
	}
	return paths
}

// requiredTranscriptMountTargetsForRepos returns the container mount target paths
// that prepareSessionHomeAndMounts requires for the given child repositories under
// session (Pi sessions/notes-telemetry and Claude projects dirs). Returns empty
// when both Pi and Claude are disabled in the session profile or their host
// configuration directories do not exist.
func requiredTranscriptMountTargetsForRepos(
	cfg *Config,
	session sessionRecord,
	hostHome string,
	childRepoNames []string,
) []string {
	if strings.TrimSpace(hostHome) == "" || len(childRepoNames) == 0 {
		return nil
	}
	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		profile, _ = builtinProfileBase(profileTrusted)
	}
	piEnabled := profile.Tools.PiEnabled()
	claudeEnabled := profile.Tools.ClaudeEnabled()
	if !piEnabled && !claudeEnabled {
		return nil
	}

	var hasHostPi, hasHostPiNotes, hasHostClaude bool
	if piEnabled {
		hostPiAgent := filepath.Join(hostHome, ".pi", "agent")
		if info, statErr := os.Stat(hostPiAgent); statErr == nil && info.IsDir() {
			hasHostPi = true
			if notesInfo, notesErr := os.Stat(filepath.Join(hostPiAgent, "notes-telemetry")); notesErr == nil && notesInfo.IsDir() {
				hasHostPiNotes = true
			}
		}
	}
	if claudeEnabled {
		hostClaudeDir := filepath.Join(hostHome, ".claude")
		if info, statErr := os.Stat(hostClaudeDir); statErr == nil && info.IsDir() {
			hasHostClaude = true
		}
	}
	if !hasHostPi && !hasHostClaude {
		return nil
	}

	containerHome := strings.TrimSpace(session.ContainerHome)
	if containerHome == "" {
		containerHome = defaultContainerHome
	}
	allPaths := collectTranscriptContainerPaths(session.ContainerProjectPath, childRepoNames)
	if len(allPaths) <= 1 {
		return nil
	}
	childPaths := allPaths[1:]

	var targets []string
	if hasHostPi {
		seenPi := make(map[string]struct{}, len(childPaths))
		for _, projectPath := range childPaths {
			piKey := projectKeyForPath(projectPath)
			if _, dup := seenPi[piKey]; dup {
				continue
			}
			seenPi[piKey] = struct{}{}
			targets = append(targets, path.Join(containerHome, ".pi", "agent", "sessions", piKey))
			if hasHostPiNotes {
				targets = append(targets, path.Join(containerHome, ".pi", "agent", "notes-telemetry", piKey))
			}
		}
	}
	if hasHostClaude {
		seenClaude := make(map[string]struct{}, len(childPaths))
		for _, projectPath := range childPaths {
			claudeKey := claudeProjectKeyForPath(projectPath)
			if _, dup := seenClaude[claudeKey]; dup {
				continue
			}
			seenClaude[claudeKey] = struct{}{}
			targets = append(targets, path.Join(containerHome, ".claude", "projects", claudeKey))
		}
	}
	return targets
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

func prepareSessionHomeAndMounts(
	tools ToolsConfig,
	sessionHome string,
	containerHome string,
	containerProjectPath string,
	hostHome string,
	safeDirectories []string,
	childRepoNames []string,
	isolateAgentState bool,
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

	transcriptPaths := collectTranscriptContainerPaths(containerProjectPath, childRepoNames)

	// Pi agent: copy only allowlisted config/extension entries (including auth.json
	// on a fresh inode so proper-lockfile atomic renames never contend with host
	// auth.json.lock) and bind-mount only scoped sessions/ and notes-telemetry/
	// directories for the workspace root and child repositories.
	if tools.PiEnabled() {
		hostPiAgent := filepath.Join(hostHome, ".pi", "agent")
		if info, err := os.Stat(hostPiAgent); err == nil && info.IsDir() {
			destPiAgentRoot, err := ensureDirInRoot(homeRoot, ".pi/agent")
			if err != nil {
				return nil, nil, fmt.Errorf("prepare Pi agent config dir: %w", err)
			}
			defer func() { _ = destPiAgentRoot.Close() }()

			if err := copyAllowedEntriesInRoot(hostPiAgent, destPiAgentRoot, piAllowedEntries); err != nil {
				return nil, nil, fmt.Errorf("copy Pi agent config: %w", err)
			}
			for _, roSubdir := range []string{"npm", "git"} {
				hostSubdir := filepath.Join(hostPiAgent, roSubdir)
				if subInfo, subErr := os.Stat(hostSubdir); subErr == nil && subInfo.IsDir() {
					if err := ensureSessionHomeDir(destPiAgentRoot, roSubdir); err != nil {
						return nil, nil, err
					}
					mounts = append(mounts, mountSpec{
						Source:   hostSubdir,
						Target:   path.Join(containerHome, ".pi", "agent", roSubdir),
						ReadOnly: true,
					})
				}
			}
			hostNotesRoot := filepath.Join(hostPiAgent, "notes-telemetry")
			notesInfo, notesErr := os.Stat(hostNotesRoot)
			hasNotesRoot := notesErr == nil && notesInfo.IsDir()

			seenPiKeys := make(map[string]struct{}, len(transcriptPaths))
			for _, projectPath := range transcriptPaths {
				piKey := projectKeyForPath(projectPath)
				if _, dup := seenPiKeys[piKey]; dup {
					continue
				}
				seenPiKeys[piKey] = struct{}{}

				hostSessionsDir := filepath.Join(hostPiAgent, "sessions", piKey)
				if err := os.MkdirAll(hostSessionsDir, 0o700); err != nil {
					return nil, nil, fmt.Errorf("create host Pi sessions dir: %w", err)
				}
				if err := ensureSessionHomeDir(destPiAgentRoot, path.Join("sessions", piKey)); err != nil {
					return nil, nil, err
				}
				mounts = append(mounts, mountSpec{
					Source: hostSessionsDir,
					Target: path.Join(containerHome, ".pi", "agent", "sessions", piKey),
				})

				if hasNotesRoot {
					hostNotesDir := filepath.Join(hostNotesRoot, piKey)
					if err := os.MkdirAll(hostNotesDir, 0o700); err != nil {
						return nil, nil, fmt.Errorf("create host Pi notes-telemetry dir: %w", err)
					}
					if err := ensureSessionHomeDir(destPiAgentRoot, path.Join("notes-telemetry", piKey)); err != nil {
						return nil, nil, err
					}
					mounts = append(mounts, mountSpec{
						Source: hostNotesDir,
						Target: path.Join(containerHome, ".pi", "agent", "notes-telemetry", piKey),
					})
				}
			}
		}
	}

	// Antigravity CLI (agy): in isolated profiles (restricted/review), copy only safe
	// auth/config files into the disposable session home with zero host mounts. In
	// trusted mode, mount ~/.gemini/antigravity-cli writable so shared SQLite WAL/SHM
	// DBs, conversations/, and brain/ stay intact while overlaying host-executed
	// config/scripts read-only and copying oauth_creds.json into the session home.
	if tools.AgyEnabled() {
		hostGeminiDir := filepath.Join(hostHome, ".gemini")
		hostAgyDir := filepath.Join(hostGeminiDir, "antigravity-cli")
		if info, err := os.Stat(hostAgyDir); err == nil && info.IsDir() {
			destGeminiRoot, err := ensureDirInRoot(homeRoot, ".gemini")
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = destGeminiRoot.Close() }()

			destAgyRoot, err := ensureDirInRoot(destGeminiRoot, "antigravity-cli")
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = destAgyRoot.Close() }()

			if isolateAgentState {
				if err := copyAllowedRegularFilesInRoot(hostGeminiDir, destGeminiRoot, agyIsolatedGeminiFiles); err != nil {
					return nil, nil, fmt.Errorf("copy Antigravity gemini config: %w", err)
				}
				if err := copyAllowedRegularFilesInRoot(hostAgyDir, destAgyRoot, agyIsolatedCLIFiles); err != nil {
					return nil, nil, fmt.Errorf("copy Antigravity CLI config: %w", err)
				}
			} else {
				containerAgyDir := path.Join(containerHome, ".gemini", "antigravity-cli")
				mounts = append(mounts, mountSpec{
					Source: hostAgyDir,
					Target: containerAgyDir,
				})
				mounts = appendReadOnlyOverlays(mounts, hostAgyDir, containerAgyDir, agyReadOnlyOverlays)

				hostOAuth := filepath.Join(hostGeminiDir, "oauth_creds.json")
				if oInfo, oErr := os.Stat(hostOAuth); oErr == nil && oInfo.Mode().IsRegular() {
					if err := copyFileToRoot(hostOAuth, destGeminiRoot, "oauth_creds.json", 0o600); err != nil {
						return nil, nil, fmt.Errorf("copy Antigravity oauth_creds.json: %w", err)
					}
				}
				for _, extra := range []struct {
					name  string
					isDir bool
				}{
					{name: "google_accounts.json"},
					{name: "settings.json"},
					{name: "skills", isDir: true},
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
						if err := ensureSessionHomeDir(destGeminiRoot, extra.name); err != nil {
							return nil, nil, err
						}
					}
					mounts = append(mounts, mountSpec{
						Source:   src,
						Target:   path.Join(containerHome, ".gemini", extra.name),
						ReadOnly: true,
					})
				}
			}
		}
	}

	// OpenAI Codex CLI: in isolated profiles (restricted/review), copy only safe
	// auth/config files into the disposable session home with zero host mounts. In
	// trusted mode, mount ~/.codex writable so SQLite WAL/SHM databases and sessions/
	// stay consistent while overlaying host-executed entries read-only.
	if tools.CodexEnabled() {
		hostCodexDir := filepath.Join(hostHome, ".codex")
		if info, err := os.Stat(hostCodexDir); err == nil && info.IsDir() {
			destCodexRoot, err := ensureDirInRoot(homeRoot, ".codex")
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = destCodexRoot.Close() }()

			if isolateAgentState {
				if err := copyAllowedRegularFilesInRoot(hostCodexDir, destCodexRoot, codexIsolatedFiles); err != nil {
					return nil, nil, fmt.Errorf("copy Codex config: %w", err)
				}
			} else {
				containerCodexDir := path.Join(containerHome, ".codex")
				mounts = append(mounts, mountSpec{
					Source: hostCodexDir,
					Target: containerCodexDir,
				})
				mounts = appendReadOnlyOverlays(mounts, hostCodexDir, containerCodexDir, codexReadOnlyOverlays)
			}
		}
	}

	// Claude Code: copy only allowlisted ~/.claude config entries and ~/.claude.json
	// into the disposable session home, and bind-mount ONLY the scoped project
	// transcript dirs (~/.claude/projects/<key>) writable.
	if tools.ClaudeEnabled() {
		hostClaudeDir := filepath.Join(hostHome, ".claude")
		if info, err := os.Stat(hostClaudeDir); err == nil && info.IsDir() {
			destClaudeRoot, err := ensureDirInRoot(homeRoot, ".claude")
			if err != nil {
				return nil, nil, fmt.Errorf("prepare Claude Code config dir: %w", err)
			}
			defer func() { _ = destClaudeRoot.Close() }()

			if err := copyAllowedEntriesInRoot(hostClaudeDir, destClaudeRoot, claudeAllowedEntries); err != nil {
				return nil, nil, fmt.Errorf("copy Claude Code config: %w", err)
			}
			seenClaudeKeys := make(map[string]struct{}, len(transcriptPaths))
			for _, projectPath := range transcriptPaths {
				claudeKey := claudeProjectKeyForPath(projectPath)
				if _, dup := seenClaudeKeys[claudeKey]; dup {
					continue
				}
				seenClaudeKeys[claudeKey] = struct{}{}

				hostProjectDir := filepath.Join(hostClaudeDir, "projects", claudeKey)
				if err := os.MkdirAll(hostProjectDir, 0o700); err != nil {
					return nil, nil, fmt.Errorf("create host Claude project dir: %w", err)
				}
				if err := ensureSessionHomeDir(destClaudeRoot, path.Join("projects", claudeKey)); err != nil {
					return nil, nil, err
				}
				mounts = append(mounts, mountSpec{
					Source: hostProjectDir,
					Target: path.Join(containerHome, ".claude", "projects", claudeKey),
				})
			}
		}
		hostClaudeJSON := filepath.Join(hostHome, ".claude.json")
		if info, err := os.Stat(hostClaudeJSON); err == nil && info.Mode().IsRegular() {
			if err := copyFileToRoot(hostClaudeJSON, homeRoot, ".claude.json", 0o600); err != nil {
				return nil, nil, fmt.Errorf("copy .claude.json: %w", err)
			}
		}
	}

	// GitHub CLI (gh): mount ~/.config/gh read-only when present.
	if tools.GHEnabled() {
		hostGHDir := filepath.Join(hostHome, ".config", "gh")
		if info, err := os.Stat(hostGHDir); err == nil && info.IsDir() {
			if err := ensureSessionHomeDir(homeRoot, ".config/gh"); err != nil {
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
			if err := ensureSessionHomeDir(homeRoot, ".azure"); err != nil {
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
			if err := ensureSessionHomeDir(homeRoot, ".config/.wrangler"); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source: hostWranglerConfig,
				Target: path.Join(containerHome, ".config", ".wrangler"),
			})
		}
		hostWranglerHome := filepath.Join(hostHome, ".wrangler")
		if info, err := os.Stat(hostWranglerHome); err == nil && info.IsDir() {
			if err := ensureSessionHomeDir(homeRoot, ".wrangler"); err != nil {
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

type cacheMountOptions struct {
	HostHome          string
	CacheRootOverride string
	StateRoot         string
	GOOS              string
	Profile           resolvedProfile
	SessionHome       string
	ContainerHome     string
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

// discoverHostCacheMounts returns OS-safe package/download cache bind mounts.
// It deliberately never mounts host MISE_DATA_DIR (~/.local/share/mise) because
// installed tool binaries are OS/architecture-specific (e.g. macOS Mach-O vs Linux ELF).
// In review profiles (ReadOnlyWorkspace), discovered host caches are mounted read-only
// and XDG_CACHE_HOME/GOCACHE point into a per-session writable directory inside sessionHome.
// In restricted profiles, host-home caches, shared <state.root>/cache, and
// state.cache_root are never mounted RW; instead an isolated <state.root>/cache-isolated
// directory (or session-home .cache when stateRoot is unset) is used.
func discoverHostCacheMounts(opts cacheMountOptions) ([]mountSpec, []string) {
	readOnlyCaches := opts.Profile.ReadOnlyWorkspace
	isolateHostHomeCaches := !readOnlyCaches && profileIsolatesHostAgentState(opts.Profile)

	var mounts []mountSpec
	var env []string
	envKeys := make(map[string]struct{}, 8)
	addEnv := func(key string, val string) {
		if key == "" {
			return
		}
		if _, exists := envKeys[key]; exists {
			return
		}
		envKeys[key] = struct{}{}
		env = append(env, key+"="+val)
	}

	configureSessionHomeCache := func() {
		containerHome := strings.TrimSpace(opts.ContainerHome)
		if containerHome == "" {
			containerHome = defaultContainerHome
		}
		sessionCacheDir := path.Join(path.Clean(containerHome), ".cache")
		sessionGoBuildDir := path.Join(sessionCacheDir, "go-build")
		if strings.TrimSpace(opts.SessionHome) != "" {
			if homeRoot, err := openSessionHomeRoot(opts.SessionHome); err == nil {
				_ = ensureSessionHomeDir(homeRoot, ".cache/go-build")
				_ = homeRoot.Close()
			}
		}
		addEnv("XDG_CACHE_HOME", sessionCacheDir)
		addEnv("GOCACHE", sessionGoBuildDir)
		addEnv("UV_LINK_MODE", "copy")
	}

	if isolateHostHomeCaches {
		if strings.TrimSpace(opts.StateRoot) == "" {
			configureSessionHomeCache()
			return mounts, env
		}
		isolatedRoot := filepath.Join(filepath.Clean(opts.StateRoot), "cache-isolated")
		if err := os.MkdirAll(isolatedRoot, 0o750); err != nil {
			configureSessionHomeCache()
			return mounts, env
		}
		addEnv("XDG_CACHE_HOME", containerCacheMountPoint)
		addEnv("UV_LINK_MODE", "copy")
		mounts = append(mounts, mountSpec{
			Source:   isolatedRoot,
			Target:   containerCacheMountPoint,
			ReadOnly: false,
		})
		for _, e := range sharedCacheRootEntries {
			if err := os.MkdirAll(filepath.Join(isolatedRoot, e.sub), 0o750); err == nil {
				addEnv(e.envKey, e.target)
			}
		}
		return mounts, env
	}

	if readOnlyCaches {
		configureSessionHomeCache()
	} else {
		addEnv("XDG_CACHE_HOME", containerCacheMountPoint)
		addEnv("UV_LINK_MODE", "copy")
	}

	if strings.TrimSpace(opts.CacheRootOverride) != "" {
		root := filepath.Clean(strings.TrimSpace(opts.CacheRootOverride))
		if err := os.MkdirAll(root, 0o750); err != nil {
			return mounts, env
		}
		mounts = append(mounts, mountSpec{
			Source:   root,
			Target:   containerCacheMountPoint,
			ReadOnly: readOnlyCaches,
		})
		for _, e := range sharedCacheRootEntries {
			if readOnlyCaches && e.envKey == "GOCACHE" {
				continue
			}
			src := filepath.Join(root, e.sub)
			if err := os.MkdirAll(src, 0o750); err != nil {
				continue
			}
			addEnv(e.envKey, e.target)
		}
		return mounts, env
	}

	// Provision a writable container cache root under stateRoot so $XDG_CACHE_HOME (/cache),
	// Mise downloads, and Linux Go build caches stay writable under --read-only even without cache_root.
	// In review mode, XDG_CACHE_HOME and GOCACHE already point inside the disposable session home,
	// so we never mount <state.root>/cache writable.
	var stateCacheRoot string
	if !readOnlyCaches && strings.TrimSpace(opts.StateRoot) != "" {
		candidateRoot := filepath.Join(filepath.Clean(opts.StateRoot), "cache")
		if err := os.MkdirAll(candidateRoot, 0o750); err == nil {
			stateCacheRoot = candidateRoot
			mounts = append(mounts, mountSpec{Source: stateCacheRoot, Target: containerCacheMountPoint})
			if err := os.MkdirAll(filepath.Join(stateCacheRoot, "mise"), 0o750); err == nil {
				addEnv("MISE_CACHE_DIR", path.Join(containerCacheMountPoint, "mise"))
			}
			if err := os.MkdirAll(filepath.Join(stateCacheRoot, "go", "build"), 0o750); err == nil {
				addEnv("GOCACHE", path.Join(containerCacheMountPoint, "go", "build"))
			}
		}
	}

	if strings.TrimSpace(opts.HostHome) == "" {
		return mounts, env
	}

	addDirMount := func(candidates []string, relSubpath string, envKey string) {
		target := path.Join(containerCacheMountPoint, relSubpath)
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
				if stateCacheRoot != "" {
					_ = os.MkdirAll(filepath.Join(stateCacheRoot, filepath.FromSlash(relSubpath)), 0o750)
				}
				mounts = append(mounts, mountSpec{
					Source:   cleaned,
					Target:   target,
					ReadOnly: readOnlyCaches,
				})
				addEnv(envKey, target)
				return
			}
		}
	}

	var miseCacheCandidates []string
	if opts.GOOS == "darwin" {
		miseCacheCandidates = append(miseCacheCandidates, filepath.Join(opts.HostHome, "Library", "Caches", "mise"))
	}
	miseCacheCandidates = append(miseCacheCandidates, filepath.Join(opts.HostHome, ".cache", "mise"))

	var pnpmCandidates []string
	if opts.GOOS == "darwin" {
		pnpmCandidates = append(pnpmCandidates, filepath.Join(opts.HostHome, "Library", "pnpm", "store"))
	}
	pnpmCandidates = append(pnpmCandidates, filepath.Join(opts.HostHome, ".local", "share", "pnpm", "store"))

	var uvCandidates []string
	if opts.GOOS == "darwin" {
		uvCandidates = append(uvCandidates, filepath.Join(opts.HostHome, "Library", "Caches", "uv"))
	}
	uvCandidates = append(uvCandidates, filepath.Join(opts.HostHome, ".cache", "uv"))

	npmCandidates := []string{filepath.Join(opts.HostHome, ".npm")}
	goModCandidates := []string{filepath.Join(opts.HostHome, "go", "pkg", "mod")}

	addDirMount(miseCacheCandidates, "mise", "MISE_CACHE_DIR")
	addDirMount(pnpmCandidates, "pnpm/store", "PNPM_STORE_DIR")
	addDirMount(uvCandidates, "uv", "UV_CACHE_DIR")
	addDirMount(npmCandidates, "npm", "NPM_CONFIG_CACHE")
	addDirMount(goModCandidates, "go/pkg/mod", "GOMODCACHE")

	return mounts, env
}

func collectWorkspaceGitDirs(ctx context.Context, session sessionRecord, rtName string) ([]string, []string) {
	seenDirs := make(map[string]struct{}, len(session.AttachedRepos))
	var gitDirs []string
	addGitDir := func(gitDir string) {
		trimmed := strings.TrimSpace(gitDir)
		if trimmed == "" {
			return
		}
		if _, dup := seenDirs[trimmed]; dup {
			return
		}
		seenDirs[trimmed] = struct{}{}
		gitDirs = append(gitDirs, trimmed)
	}

	seenSafe := make(map[string]struct{})
	var safeDirs []string
	addSafeDir := func(dir string) {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return
		}
		if _, dup := seenSafe[trimmed]; dup {
			return
		}
		seenSafe[trimmed] = struct{}{}
		safeDirs = append(safeDirs, trimmed)
	}

	privateIsolation := isPrivateIsolationSession(session)
	addSafeDir(session.ContainerProjectPath)
	for _, repo := range session.AttachedRepos {
		if !privateIsolation {
			addGitDir(repo.GitDir)
		}
		addSafeDir(containerRepoWorkdir(session, repo))
	}

	// On Docker, pre-mount every discovered child repo's .git common dir (never working trees)
	// so `work attach` materializes new worktrees with zero container restart, and
	// pre-populate safe.directory for each child repo's canonical container path.
	if session.WorkspaceMode == workspaceModeWorkspace && strings.TrimSpace(session.SourcePath) != "" {
		if discovered, err := discoverChildGitRepos(session.SourcePath); err == nil {
			for _, relRepo := range discovered {
				addSafeDir(path.Join(session.ContainerProjectPath, relRepo))
				if rtName == runtimeDocker && !privateIsolation {
					repoPath := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
					if commonDir, err := gitCommonDir(ctx, repoPath); err == nil {
						addGitDir(commonDir)
					}
				}
			}
		}
	}
	for _, gitDir := range gitDirs {
		addSafeDir(gitDir)
	}
	sort.Strings(safeDirs)
	return gitDirs, safeDirs
}

func collectSessionChildRepoNames(session sessionRecord) []string {
	if session.WorkspaceMode != workspaceModeWorkspace {
		return nil
	}
	seen := make(map[string]struct{}, len(session.AttachedRepos))
	var names []string
	add := func(raw string) {
		cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(raw)))
		if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
			return
		}
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		names = append(names, cleaned)
	}
	for _, repo := range session.AttachedRepos {
		add(repo.Name)
	}
	if strings.TrimSpace(session.SourcePath) != "" {
		if discovered, err := discoverChildGitRepos(session.SourcePath); err == nil {
			for _, relRepo := range discovered {
				add(relRepo)
			}
		}
	}
	sort.Strings(names)
	return names
}

func buildContainerStartSpec(
	ctx context.Context,
	cfg *Config,
	projectCfg ProjectConfig,
	session sessionRecord,
	hostHome string,
) (containerStartSpec, error) {
	rtName, _, effectiveShell, cpus, memory := resolveEffectiveContainerSettings(cfg, projectCfg, session.Runtime)

	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return containerStartSpec{}, err
	}

	sshEnabled := resolveEffectiveSSH(cfg, projectCfg, profile)

	readOnlyRoot := cfg.Container.ReadOnlyRoot
	if profile.ReadOnlyRoot != nil {
		readOnlyRoot = *profile.ReadOnlyRoot
	}
	if projectCfg.Container.ReadOnlyRoot != nil && *projectCfg.Container.ReadOnlyRoot {
		readOnlyRoot = true
	}

	networkMode := profile.Network
	if session.Offline {
		networkMode = networkNone
	}

	pidsLimit := cfg.Container.PidsLimit
	if profile.PidsLimit > 0 {
		pidsLimit = profile.PidsLimit
	}
	if pidsLimit <= 0 {
		pidsLimit = defaultPidsLimit
	}

	readOnlyWorkspace := profile.ReadOnlyWorkspace

	containerHome := session.ContainerHome
	if containerHome == "" {
		containerHome = resolveContainerHome(cfg, projectCfg)
	}
	canonicalRoot := cfg.Container.EffectiveCanonicalRoot()
	if strings.TrimSpace(projectCfg.Container.CanonicalRoot) != "" {
		canonicalRoot = path.Clean(strings.TrimSpace(projectCfg.Container.CanonicalRoot))
	}
	if err := validateContainerAbsPath("container.project_path", session.ContainerProjectPath); err != nil {
		return containerStartSpec{}, err
	}
	if err := validateContainerAbsPath("container.canonical_root", canonicalRoot); err != nil {
		return containerStartSpec{}, err
	}
	if err := validateContainerHomePath("container.home", containerHome); err != nil {
		return containerStartSpec{}, err
	}
	if err := validateContainerPathSeparation("container.project_path", session.ContainerProjectPath, "container.home", containerHome); err != nil {
		return containerStartSpec{}, err
	}
	if err := validateContainerPathSeparation("container.canonical_root", canonicalRoot, "container.home", containerHome); err != nil {
		return containerStartSpec{}, err
	}

	mounts := []mountSpec{
		{Source: session.RepoPath, Target: session.ContainerProjectPath, ReadOnly: readOnlyWorkspace},
		{Source: session.HomePath, Target: containerHome},
	}

	gitDirs, safeDirs := collectWorkspaceGitDirs(ctx, session, rtName)
	for _, gitDir := range gitDirs {
		mounts = append(mounts, mountSpec{
			Source:   gitDir,
			Target:   gitDir,
			ReadOnly: readOnlyWorkspace,
		})
		// Protect host Git hooks and repo/worktree/submodule config from in-container
		// modification across both Docker and Apple container runtimes.
		if !readOnlyWorkspace {
			mounts = appendGitDirReadOnlyOverlays(ctx, mounts, gitDir)
		}
	}

	childRepoNames := collectSessionChildRepoNames(session)
	homeMounts, gitOverrides, err := prepareSessionHomeAndMounts(
		profile.Tools,
		session.HomePath,
		containerHome,
		session.ContainerProjectPath,
		hostHome,
		safeDirs,
		childRepoNames,
		profileIsolatesHostAgentState(profile),
	)
	if err != nil {
		return containerStartSpec{}, err
	}
	mounts = append(mounts, homeMounts...)

	cacheRoot, err := cfg.CacheRootPath()
	if err != nil {
		return containerStartSpec{}, err
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return containerStartSpec{}, err
	}
	cacheMounts, cacheEnv := discoverHostCacheMounts(cacheMountOptions{
		HostHome:          hostHome,
		CacheRootOverride: cacheRoot,
		StateRoot:         stateRoot,
		GOOS:              runtime.GOOS,
		Profile:           profile,
		SessionHome:       session.HomePath,
		ContainerHome:     containerHome,
	})
	mounts = append(mounts, cacheMounts...)

	var controlMounted bool
	if strings.TrimSpace(stateRoot) != "" && strings.TrimSpace(session.ProjectKey) != "" && strings.TrimSpace(session.ID) != "" {
		manifestDir, err := writeSessionManifest(stateRoot, cfg, session)
		if err != nil {
			return containerStartSpec{}, err
		}
		mounts = append(mounts, mountSpec{
			Source:   manifestDir,
			Target:   containerManifestMountDir,
			ReadOnly: true,
		})
		if sessionControlEnabled(cfg, session) {
			controlDir, err := prepareSessionControlDir(stateRoot, session)
			if err != nil {
				return containerStartSpec{}, err
			}
			mounts = append(mounts, mountSpec{
				Source:   controlDir,
				Target:   containerControlMountDir,
				ReadOnly: false,
			})
			controlMounted = true
		}
		execPIDsDir, err := prepareSessionExecPIDsDir(stateRoot, session)
		if err != nil {
			return containerStartSpec{}, err
		}
		mounts = append(mounts, mountSpec{
			Source: execPIDsDir,
			Target: containerExecPIDsDir,
		})
	}

	sessionDir := sessionDirForRecord(stateRoot, session)
	if strings.TrimSpace(session.Shell) != "" {
		effectiveShell = session.Shell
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

	sshRelayDir, err := prepareLinuxSSHRelayDir(runtime.GOOS, rtName, sshEnabled, stateRoot, session)
	if err != nil {
		return containerStartSpec{}, err
	}

	if !isLinuxDockerSSHRelay(runtime.GOOS, rtName, sshEnabled) {
		hasActiveSSHAgent := sshEnabled && strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK")) != ""
		gitOverrides = appendUnsignedCommitOverrides(gitOverrides, hasActiveSSHAgent)
	}

	sessionMiseDataDir := path.Join(containerHome, ".local", "share", "mise")
	env := []string{
		"HOME=" + containerHome,
		"MISE_SYSTEM_DATA_DIR=" + containerMiseDataDir,
		"MISE_DATA_DIR=" + sessionMiseDataDir,
		"MISE_STATE_DIR=" + path.Join(containerHome, ".local", "state", "mise"),
		"MISE_TRUSTED_CONFIG_PATHS=" + canonicalRoot + ":" + containerHome + ":" + containerMiseDataDir,
		"PATH=" + path.Join(sessionMiseDataDir, "shims") + ":" + path.Join(containerMiseDataDir, "shims") + ":/usr/local/bin:/usr/bin:/bin",
		"WORK_SESSION_ID=" + session.ID,
		"WORK_SESSION_NAME=" + session.Name,
	}
	if controlMounted {
		env = append(env, controlDirEnvName+"="+containerControlMountDir)
	}
	env = append(env, formatGitConfigEnv(gitOverrides)...)
	env = append(env, cacheEnv...)

	baseEnvPassthrough := cfg.Container.EnvPassthrough
	if profile.EnvPassthrough != nil {
		baseEnvPassthrough = profile.EnvPassthrough
	}
	allowedEnv, _ := projectCfg.effectiveEnvPassthrough(baseEnvPassthrough)
	for _, key := range allowedEnv {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}

	var tmpfs []string
	if readOnlyRoot {
		tmpfs = []string{"/tmp", "/var/tmp"}
	}

	var ports []portSpec
	if strings.TrimSpace(stateRoot) != "" && strings.TrimSpace(session.ProjectKey) != "" && strings.TrimSpace(session.ID) != "" {
		loadedPorts, loadErr := loadSessionPorts(sessionDirForRecord(stateRoot, session))
		if loadErr != nil {
			return containerStartSpec{}, loadErr
		}
		ports = loadedPorts
	}
	if len(ports) == 0 {
		cfgPorts, portErr := projectCfg.effectivePorts()
		if portErr != nil {
			return containerStartSpec{}, portErr
		}
		ports = cfgPorts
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
		CPUs:         cpus,
		Memory:       memory,
		Mounts:       mounts,
		Ports:        ports,
		Tmpfs:        tmpfs,
		Env:          env,
		Command:      []string{"sleep", "infinity"},
	}, nil
}

func appendGitDirReadOnlyOverlays(ctx context.Context, mounts []mountSpec, gitDir string) []mountSpec {
	addDirOverlay := func(p string) {
		info, err := os.Lstat(p)
		if err == nil && info.IsDir() {
			mounts = append(mounts, mountSpec{Source: p, Target: p, ReadOnly: true})
		}
	}
	addFileOverlay := func(p string) {
		info, err := os.Lstat(p)
		if err == nil && info.Mode().IsRegular() {
			mounts = append(mounts, mountSpec{Source: p, Target: p, ReadOnly: true})
		}
	}

	hooksDir := filepath.Join(gitDir, "hooks")
	if _, err := os.Lstat(hooksDir); errors.Is(err, os.ErrNotExist) {
		_ = os.MkdirAll(hooksDir, 0o750)
	}
	addDirOverlay(hooksDir)
	addFileOverlay(filepath.Join(gitDir, "config"))

	worktreeConfigEnabled := gitDirHasWorktreeConfigEnabled(ctx, gitDir)
	commonWorktreeCfg := filepath.Join(gitDir, "config.worktree")
	if worktreeConfigEnabled {
		_ = createEmptyRegularFileIfNotExist(commonWorktreeCfg)
	}
	addFileOverlay(commonWorktreeCfg)

	worktreesDir := filepath.Join(gitDir, "worktrees")
	if info, err := os.Lstat(worktreesDir); err == nil && info.IsDir() {
		if entries, readErr := os.ReadDir(worktreesDir); readErr == nil {
			for _, entry := range entries {
				wtDir := filepath.Join(worktreesDir, entry.Name())
				wtInfo, lerr := os.Lstat(wtDir)
				if lerr != nil || !wtInfo.IsDir() {
					continue
				}
				wtCfg := filepath.Join(wtDir, "config.worktree")
				if worktreeConfigEnabled {
					_ = createEmptyRegularFileIfNotExist(wtCfg)
				}
				addFileOverlay(wtCfg)
			}
		}
	}

	modulesDir := filepath.Join(gitDir, "modules")
	if info, err := os.Lstat(modulesDir); err == nil && info.IsDir() {
		visited := 0
		walkGitModulesForOverlays(modulesDir, 0, &visited, &mounts)
	}

	return mounts
}

func walkGitModulesForOverlays(dir string, depth int, visited *int, out *[]mountSpec) {
	if depth > maxGitModulesWalkDepth || *visited >= maxGitModulesWalkEntries {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	_, headErr := os.Lstat(filepath.Join(dir, "HEAD"))
	inSubmoduleGitDir := headErr == nil

	for _, entry := range entries {
		if *visited >= maxGitModulesWalkEntries {
			return
		}
		*visited++
		name := entry.Name()
		full := filepath.Join(dir, name)
		info, lerr := os.Lstat(full)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if (name == "config" || name == "config.worktree") && info.Mode().IsRegular() {
			*out = append(*out, mountSpec{Source: full, Target: full, ReadOnly: true})
			continue
		}
		if name == "hooks" && info.IsDir() {
			*out = append(*out, mountSpec{Source: full, Target: full, ReadOnly: true})
			continue
		}
		if !info.IsDir() {
			continue
		}
		if inSubmoduleGitDir && (name == "objects" || name == "refs" || name == "logs" || name == "info") {
			continue
		}
		walkGitModulesForOverlays(full, depth+1, visited, out)
	}
}

func copyAllowedRegularFilesInRoot(srcDir string, dstRoot *os.Root, allowed []string) error {
	for _, name := range allowed {
		srcPath := filepath.Join(srcDir, name)
		info, err := os.Lstat(srcPath)
		if errors.Is(err, os.ErrNotExist) {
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
			continue
		}
		if info.IsDir() {
			childRoot, mkErr := ensureDirInRoot(dstRoot, name)
			if mkErr != nil {
				return mkErr
			}
			copyErr := copyDirExcludingInRoot(srcPath, childRoot, nil)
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

func copyDirExcluding(srcDir string, dstDir string, excludeTop map[string]struct{}) error {
	cleanDst := filepath.Clean(dstDir)
	if _, err := os.Lstat(cleanDst); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(cleanDst, 0o700); mkErr != nil {
			return mkErr
		}
	}
	dstRoot, err := openRealDirRoot(cleanDst, "destination directory")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return copyDirExcludingInRoot(srcDir, dstRoot, excludeTop)
}

func copyDirExcludingInRoot(srcDir string, dstRoot *os.Root, excludeTop map[string]struct{}) error {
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
		if info.IsDir() {
			childRoot, mkErr := ensureDirInRoot(dstRoot, name)
			if mkErr != nil {
				return mkErr
			}
			copyErr := copyDirExcludingInRoot(srcPath, childRoot, nil)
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

func copyFile(srcPath string, dstPath string, perm os.FileMode) error {
	cleanDst := filepath.Clean(dstPath)
	parentRoot, err := openRealDirRoot(filepath.Dir(cleanDst), "destination directory")
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	return copyFileToRoot(srcPath, parentRoot, filepath.Base(cleanDst), perm)
}
