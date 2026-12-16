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
	"syscall"
	"time"
)

const (
	lazyAutoAttachRepoLimit  = 4
	maxControlFileSizeBytes  = 16 * 1024 * 1024
	containerCacheMountPoint = "/cache"
	containerMiseDataDir     = "/mise"
)

func validateSessionName(name string) error {
	if name == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "session name must not be empty", nil)
	}
	if name != strings.TrimSpace(name) {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid session name %q: must not have leading or trailing whitespace", name), nil)
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid session name %q: must not contain path traversal", name), nil)
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid session name %q: must not contain path separators or NUL", name), nil)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid session name %q: must not contain control characters", name), nil)
		}
	}
	return nil
}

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
	CopyEnv            bool
	NoDeps             bool
	IfExists           string
	Owner              string
	Labels             map[string]string
	Ports              []portSpec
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
		if out, _, revErr := runGitCapture(ctx, canonical, "rev-parse", "--is-bare-repository", "--is-inside-git-dir"); revErr == nil {
			fields := strings.Fields(out)
			isBare := len(fields) >= 1 && fields[0] == "true"
			isInsideGitDir := len(fields) >= 2 && fields[1] == "true"
			if isBare || isInsideGitDir {
				return workspaceTarget{}, newCLIError(
					ExitUsage,
					ErrCodeInvalidArgument,
					fmt.Sprintf("workspace path %s is a bare repository or .git directory; pass a repository working tree instead", canonical),
					nil,
				)
			}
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

func sanitizeImageTagSlug(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	prevDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "custom"
	}
	return slug
}

func deriveProjectContainerImageTag(projectCfg ProjectConfig) string {
	return deriveProjectContainerImageTagWithDigest(projectCfg, projectCfg.containerfileHash)
}

func deriveProjectContainerImageTagWithDigest(projectCfg ProjectConfig, contentDigest string) string {
	cfRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(projectCfg.Container.Containerfile))))
	root := strings.TrimSpace(projectCfg.sourceRoot)
	slug := "custom"
	if root != "" {
		slug = sanitizeImageTagSlug(filepath.Base(root))
	}
	seed := root + "\x00" + cfRel
	if trimmedDigest := strings.TrimSpace(contentDigest); trimmedDigest != "" {
		seed += "\x00" + trimmedDigest
	}
	digest := sha256Hex([]byte(seed))[:8]
	return fmt.Sprintf("work-project:%s-%s", slug, digest)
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
	} else if strings.TrimSpace(projectCfg.Container.Containerfile) != "" {
		image = deriveProjectContainerImageTag(projectCfg)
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

func resolveCanonicalPathWithAncestor(p string) (string, error) {
	absPath, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil {
		return resolved, nil
	}
	cur := absPath
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
	}
}

func hostPathsOverlap(a string, b string) (bool, error) {
	cleanA := strings.TrimSpace(a)
	cleanB := strings.TrimSpace(b)
	if cleanA == "" || cleanB == "" {
		return false, nil
	}
	canonA, err := resolveCanonicalPathWithAncestor(cleanA)
	if err != nil {
		return false, err
	}
	canonB, err := resolveCanonicalPathWithAncestor(cleanB)
	if err != nil {
		return false, err
	}
	if canonA == canonB {
		return true, nil
	}
	if rel, relErr := filepath.Rel(canonA, canonB); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true, nil
	}
	if rel, relErr := filepath.Rel(canonB, canonA); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true, nil
	}
	return false, nil
}

func validateWorkspaceStateSeparation(workspaceSource string, stateOrSessionDir string, label string) error {
	overlap, err := hostPathsOverlap(workspaceSource, stateOrSessionDir)
	if err != nil {
		return err
	}
	if overlap {
		return fmt.Errorf("workspace path %s must not overlap %s %s", workspaceSource, label, stateOrSessionDir)
	}
	return nil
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
	if err := validateWorkspaceStateSeparation(target.SourcePath, stateRoot, "state.root"); err != nil {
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
	hydrateDeps func(ctx context.Context, stagedRepoPath string, repo attachedRepo) error,
) error {
	return populateSessionWorkspaceWithVerify(ctx, projectCfg, target, opts, session, nil, hydrateDeps)
}

func populateSessionWorkspaceWithVerify(
	ctx context.Context,
	projectCfg ProjectConfig,
	target workspaceTarget,
	opts sessionCreateOptions,
	session *sessionRecord,
	verifyRepoConfig func(sourceRepo string, pcfg ProjectConfig, raw []byte, found bool) error,
	hydrateDeps func(ctx context.Context, stagedRepoPath string, repo attachedRepo) error,
) error {
	workspacePath := session.RepoPath
	sessionDir := filepath.Dir(filepath.Clean(workspacePath))
	if err := validateWorkspaceStateSeparation(target.SourcePath, sessionDir, "state.root"); err != nil {
		return err
	}
	branch := session.Branch

	var attached []attachedRepo
	cleanupWorktrees := func(cause error) error {
		cleanupSession := sessionRecord{RepoPath: workspacePath}
		for i := len(attached) - 1; i >= 0; i-- {
			rollbackAttachedRepo(ctx, cleanupSession, attached[i])
		}
		return cause
	}

	switch target.Mode {
	case workspaceModeWorktree:
		repo, wtErr := materializeRepoOffline(ctx, stageRepoOptions{
			SessionDir:       sessionDir,
			WorkspaceRoot:    workspacePath,
			RelRepo:          ".",
			RepoName:         target.Name,
			SourceRepo:       target.SourcePath,
			Branch:           branch,
			BaseRef:          opts.BaseRef,
			CopyEnv:          opts.CopyEnv,
			ExtraCopyIgnored: projectCfg.effectiveCopyIgnored(),
			VerifyRepoConfig: verifyRepoConfig,
			HydrateDeps:      hydrateDeps,
		})
		if wtErr != nil {
			return cleanupWorktrees(wtErr)
		}
		attached = append(attached, repo)
		workspacePath = repo.WorktreePath
	case workspaceModeWorkspace:
		if err := stageWholeWorkspaceRoot(ctx, sessionDir, workspacePath, target.SourcePath, opts.CopyEnv, projectCfg.effectiveCopyIgnored()); err != nil {
			return cleanupWorktrees(err)
		}
		reposToAttach, err := selectInitialWorkspaceRepos(target.SourcePath, opts.Repos)
		if err != nil {
			return cleanupWorktrees(err)
		}
		for _, relRepo := range reposToAttach {
			sourceRepo := filepath.Join(target.SourcePath, filepath.FromSlash(relRepo))
			repo, wtErr := materializeRepoOffline(ctx, stageRepoOptions{
				SessionDir:       sessionDir,
				WorkspaceRoot:    workspacePath,
				RelRepo:          relRepo,
				RepoName:         relRepo,
				SourceRepo:       sourceRepo,
				Branch:           branch,
				BaseRef:          opts.BaseRef,
				CopyEnv:          opts.CopyEnv,
				VerifyRepoConfig: verifyRepoConfig,
				HydrateDeps:      hydrateDeps,
			})
			if wtErr != nil {
				return cleanupWorktrees(wtErr)
			}
			attached = append(attached, repo)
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

func stageWholeWorkspaceRoot(
	ctx context.Context,
	sessionDir string,
	workspacePath string,
	sourceRoot string,
	copyEnv bool,
	extraCopyIgnored []string,
) error {
	canonicalSessionDir, err := validateRealDirRoot(sessionDir)
	if err != nil {
		return fmt.Errorf("validate session directory %s: %w", sessionDir, err)
	}
	sessionRoot, err := os.OpenRoot(canonicalSessionDir)
	if err != nil {
		return fmt.Errorf("open session directory %s: %w", canonicalSessionDir, err)
	}
	defer func() { _ = sessionRoot.Close() }()

	wsName := filepath.Base(filepath.Clean(workspacePath))
	if err := validateRootEntryName(wsName); err != nil {
		return err
	}

	stageDir, err := os.MkdirTemp(canonicalSessionDir, ".stage-ws-*")
	if err != nil {
		return fmt.Errorf("create workspace staging directory: %w", err)
	}
	defer func() { _ = removeAllWithRetry(stageDir) }()

	stageWS := filepath.Join(stageDir, wsName)
	if err := os.Mkdir(stageWS, 0o700); err != nil {
		return fmt.Errorf("create staged workspace %s: %w", stageWS, err)
	}
	if err := materializeWorkspaceControlFiles(sourceRoot, stageWS); err != nil {
		return err
	}
	if err := copyIgnoredFiles(sourceRoot, stageWS, copyEnv, extraCopyIgnored); err != nil {
		return err
	}
	discovered, err := discoverChildGitRepos(sourceRoot)
	if err != nil {
		return err
	}
	if err := initWorkspaceControlGitBaseline(ctx, stageWS, discovered); err != nil {
		return err
	}

	stageRel := path.Join(filepath.Base(stageDir), wsName)
	if err := sessionRoot.Rename(filepath.FromSlash(stageRel), wsName); err != nil {
		return fmt.Errorf("publish staged workspace %s: %w", workspacePath, err)
	}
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

func attachReposToSession(
	ctx context.Context,
	session *sessionRecord,
	repoNames []string,
	branchOverride string,
	copyEnv bool,
	hydrateDeps func(ctx context.Context, stagedRepoPath string, repo attachedRepo) error,
) ([]attachedRepo, error) {
	return attachReposToSessionWithVerify(ctx, session, repoNames, branchOverride, copyEnv, nil, hydrateDeps)
}

func attachReposToSessionWithVerify(
	ctx context.Context,
	session *sessionRecord,
	repoNames []string,
	branchOverride string,
	copyEnv bool,
	verifyRepoConfig func(sourceRepo string, pcfg ProjectConfig, raw []byte, found bool) error,
	hydrateDeps func(ctx context.Context, stagedRepoPath string, repo attachedRepo) error,
) ([]attachedRepo, error) {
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
		repo, err := materializeRepoOffline(ctx, stageRepoOptions{
			SessionDir:       sessionDir,
			WorkspaceRoot:    session.RepoPath,
			RelRepo:          relRepo,
			RepoName:         relRepo,
			SourceRepo:       sourceRepo,
			Branch:           branch,
			CopyEnv:          copyEnv,
			VerifyRepoConfig: verifyRepoConfig,
			HydrateDeps:      hydrateDeps,
		})
		if err != nil {
			return newlyAttached, err
		}
		session.AttachedRepos = append(session.AttachedRepos, repo)
		existing[relRepo] = struct{}{}
		newlyAttached = append(newlyAttached, repo)
	}
	return newlyAttached, nil
}

func isEnvSecretFile(name string) bool {
	lower := strings.ToLower(name)
	return lower == ".env" || strings.HasPrefix(lower, ".env.")
}

func materializeWorkspaceControlFiles(sourceRoot string, destRoot string) error {
	entries, err := os.ReadDir(sourceRoot)
	if err != nil {
		return fmt.Errorf("read workspace root %s: %w", sourceRoot, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip || hasGitPathSegment(name) || hasReservedWorkSegment(name) {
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
		if _, skip := skippedWorkspaceDirs[name]; skip || hasGitPathSegment(name) || hasReservedWorkSegment(name) {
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
		if _, skip := skippedWorkspaceDirs[name]; skip || hasGitPathSegment(name) || hasReservedWorkSegment(name) {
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

// Declarative 2-tier coding-agent integration table:
//   - isolated mode (restricted, review, or isolate_agent_state = true):
//     copies only allowlisted auth/config files into <session>/home with ZERO
//     host RW mounts.
//   - trusted mode: mounts static parent transcript/state directories RW and
//     overlays existing host-executed config/scripts read-only.
type agentStaticMount struct {
	relSubpath string // "" mounts hostDir itself; non-empty mounts hostDir/<relSubpath>
	createHost bool   // create host dir if missing when hostDir exists
}

type agentExtraFileCopy struct {
	hostRel string // relative to hostHome
	dstRel  string // relative to sessionHome
	perm    os.FileMode
}

type agentExtraROMount struct {
	hostRel string // relative to hostHome
	dstRel  string // relative to containerHome
	isDir   bool
}

type agentROOverlay struct {
	name  string
	isDir bool
}

type agentToolSpec struct {
	name                string
	enabled             func(ToolsConfig) bool
	hostBaseRel         string // relative to hostHome
	copyAllowlist       []string
	copyRegularOnly     bool
	isolatedExtraCopies []agentExtraFileCopy
	trustedCopyAll      bool // true for pi/claude (copy allowlist + mount parent transcript dir)
	trustedRWMounts     []agentStaticMount
	trustedROOverlays   []agentROOverlay // static :ro overlays on host-executed files/dirs under hostBaseRel
	trustedExtraCopies  []agentExtraFileCopy
	trustedExtraRO      []agentExtraROMount
}

var codingAgentToolSpecs = []agentToolSpec{
	{
		name:        "pi",
		enabled:     func(t ToolsConfig) bool { return t.PiEnabled() },
		hostBaseRel: ".pi/agent",
		copyAllowlist: []string{
			"auth.json", "settings.json", "models.json", "models-store.json",
			"keybindings.json", "mcp.json", "APPEND_SYSTEM.md", "SYSTEM.md",
			"extensions", "skills", "prompts", "themes", "packages",
		},
		trustedCopyAll: true,
		trustedRWMounts: []agentStaticMount{
			{relSubpath: "sessions", createHost: true},
			{relSubpath: "notes-telemetry", createHost: false},
		},
		trustedExtraRO: []agentExtraROMount{
			{hostRel: ".pi/agent/npm", dstRel: ".pi/agent/npm", isDir: true},
			{hostRel: ".pi/agent/git", dstRel: ".pi/agent/git", isDir: true},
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
		isolatedExtraCopies: []agentExtraFileCopy{
			{hostRel: ".claude.json", dstRel: ".claude.json", perm: 0o600},
		},
		trustedCopyAll: true,
		trustedRWMounts: []agentStaticMount{
			{relSubpath: "projects", createHost: true},
		},
		trustedExtraCopies: []agentExtraFileCopy{
			{hostRel: ".claude.json", dstRel: ".claude.json", perm: 0o600},
		},
	},
	{
		name:            "codex",
		enabled:         func(t ToolsConfig) bool { return t.CodexEnabled() },
		hostBaseRel:     ".codex",
		copyAllowlist:   []string{"auth.json", "config.toml", "AGENTS.md", "models_cache.json"},
		copyRegularOnly: true,
		trustedRWMounts: []agentStaticMount{
			{relSubpath: ""},
		},
		trustedROOverlays: []agentROOverlay{
			{name: "config.toml", isDir: false},
			{name: "hooks.json", isDir: false},
			{name: "AGENTS.md", isDir: false},
			{name: "skills", isDir: true},
			{name: "plugins", isDir: true},
			{name: "rules", isDir: true},
			{name: "automations", isDir: true},
		},
	},
	{
		name:            "agy",
		enabled:         func(t ToolsConfig) bool { return t.AgyEnabled() },
		hostBaseRel:     ".gemini/antigravity-cli",
		copyAllowlist:   []string{"settings.json"},
		copyRegularOnly: true,
		isolatedExtraCopies: []agentExtraFileCopy{
			{hostRel: ".gemini/oauth_creds.json", dstRel: ".gemini/oauth_creds.json", perm: 0o600},
			{hostRel: ".gemini/google_accounts.json", dstRel: ".gemini/google_accounts.json", perm: 0o600},
			{hostRel: ".gemini/settings.json", dstRel: ".gemini/settings.json", perm: 0o600},
		},
		trustedRWMounts: []agentStaticMount{
			{relSubpath: ""},
		},
		trustedROOverlays: []agentROOverlay{
			{name: "settings.json", isDir: false},
			{name: "statusline.sh", isDir: false},
			{name: "bin", isDir: true},
			{name: "builtin", isDir: true},
			{name: "updater", isDir: true},
		},
		trustedExtraCopies: []agentExtraFileCopy{
			{hostRel: ".gemini/oauth_creds.json", dstRel: ".gemini/oauth_creds.json", perm: 0o600},
		},
		trustedExtraRO: []agentExtraROMount{
			{hostRel: ".gemini/google_accounts.json", dstRel: ".gemini/google_accounts.json", isDir: false},
			{hostRel: ".gemini/settings.json", dstRel: ".gemini/settings.json", isDir: false},
			{hostRel: ".gemini/skills", dstRel: ".gemini/skills", isDir: true},
		},
	},
}

func applyAgentToolSpec(
	spec agentToolSpec,
	homeRoot *os.Root,
	hostHome string,
	containerHome string,
	isolateAgentState bool,
	mounts []mountSpec,
) ([]mountSpec, error) {
	effectiveIsolate := isolateAgentState
	hostBase := filepath.Join(hostHome, filepath.FromSlash(spec.hostBaseRel))
	info, err := os.Stat(hostBase)
	if err == nil && info.IsDir() {
		destBaseRoot, err := ensureDirInRoot(homeRoot, spec.hostBaseRel)
		if err != nil {
			return nil, fmt.Errorf("prepare %s config dir: %w", spec.name, err)
		}
		defer func() { _ = destBaseRoot.Close() }()

		containerBase := path.Join(containerHome, spec.hostBaseRel)
		var overlayMounts []mountSpec
		if !effectiveIsolate && len(spec.trustedROOverlays) > 0 {
			hostBaseRoot, openErr := os.OpenRoot(hostBase)
			if openErr != nil {
				return nil, fmt.Errorf("open host %s dir: %w", spec.name, openErr)
			}
			// Read-only pre-pass over every protected :ro overlay entry BEFORE
			// creating any missing placeholders so fallback never mutates hostBase.
			for _, overlay := range spec.trustedROOverlays {
				oInfo, oErr := hostBaseRoot.Lstat(overlay.name)
				if errors.Is(oErr, os.ErrNotExist) {
					continue
				}
				if oErr != nil ||
					oInfo.Mode()&os.ModeSymlink != 0 ||
					(overlay.isDir && !oInfo.IsDir()) ||
					(!overlay.isDir && !oInfo.Mode().IsRegular()) {
					effectiveIsolate = true
					break
				}
			}
			if !effectiveIsolate {
				for _, overlay := range spec.trustedROOverlays {
					src := filepath.Join(hostBase, overlay.name)
					oInfo, oErr := hostBaseRoot.Lstat(overlay.name)
					if errors.Is(oErr, os.ErrNotExist) {
						if overlay.isDir {
							if mkErr := hostBaseRoot.Mkdir(overlay.name, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
								_ = hostBaseRoot.Close()
								return nil, fmt.Errorf("prepare %s %s overlay dir: %w", spec.name, overlay.name, mkErr)
							}
						} else {
							var placeholder []byte
							if strings.HasSuffix(overlay.name, ".json") {
								placeholder = []byte("{}\n")
							}
							f, createErr := hostBaseRoot.OpenFile(overlay.name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
							if createErr != nil && !errors.Is(createErr, os.ErrExist) {
								_ = hostBaseRoot.Close()
								return nil, fmt.Errorf("prepare %s %s overlay file: %w", spec.name, overlay.name, createErr)
							}
							if createErr == nil {
								if len(placeholder) > 0 {
									if _, wErr := f.Write(placeholder); wErr != nil {
										_ = f.Close()
										_ = hostBaseRoot.Close()
										return nil, fmt.Errorf("write %s %s overlay placeholder: %w", spec.name, overlay.name, wErr)
									}
								}
								if cErr := f.Close(); cErr != nil {
									_ = hostBaseRoot.Close()
									return nil, fmt.Errorf("close %s %s overlay placeholder: %w", spec.name, overlay.name, cErr)
								}
							}
						}
						oInfo, oErr = hostBaseRoot.Lstat(overlay.name)
					}
					// Fail closed: never mount the parent host dir RW if any
					// protected :ro overlay entry is missing/unreadable, a symlink
					// (valid or dangling), or not the expected regular file/dir.
					if oErr != nil ||
						oInfo.Mode()&os.ModeSymlink != 0 ||
						(overlay.isDir && !oInfo.IsDir()) ||
						(!overlay.isDir && !oInfo.Mode().IsRegular()) {
						effectiveIsolate = true
						overlayMounts = nil
						break
					}
					overlayMounts = append(overlayMounts, mountSpec{
						Source:   src,
						Target:   path.Join(containerBase, overlay.name),
						ReadOnly: true,
					})
				}
			}
			_ = hostBaseRoot.Close()
		}

		if effectiveIsolate || spec.trustedCopyAll {
			if spec.copyRegularOnly {
				if err := copyAllowedRegularFilesInRoot(hostBase, destBaseRoot, spec.copyAllowlist); err != nil {
					return nil, fmt.Errorf("copy %s config: %w", spec.name, err)
				}
			} else {
				if err := copyAllowedEntriesInRoot(hostBase, destBaseRoot, spec.copyAllowlist); err != nil {
					return nil, fmt.Errorf("copy %s config: %w", spec.name, err)
				}
			}
		}

		if !effectiveIsolate {
			for _, rw := range spec.trustedRWMounts {
				hostTarget := hostBase
				containerTarget := containerBase
				if rw.relSubpath != "" {
					hostTarget = filepath.Join(hostBase, filepath.FromSlash(rw.relSubpath))
					containerTarget = path.Join(containerBase, rw.relSubpath)
					if rw.createHost {
						if mkErr := os.MkdirAll(hostTarget, 0o700); mkErr != nil {
							return nil, fmt.Errorf("create host %s dir: %w", spec.name, mkErr)
						}
					}
				}
				tInfo, statErr := os.Stat(hostTarget)
				if statErr != nil || !tInfo.IsDir() {
					continue
				}
				if rw.relSubpath != "" {
					if err := ensureSessionHomeDir(destBaseRoot, rw.relSubpath); err != nil {
						return nil, err
					}
				}
				mounts = append(mounts, mountSpec{
					Source: hostTarget,
					Target: containerTarget,
				})
			}
			mounts = append(mounts, overlayMounts...)

			for _, extraRO := range spec.trustedExtraRO {
				src := filepath.Join(hostHome, filepath.FromSlash(extraRO.hostRel))
				eInfo, eErr := os.Stat(src)
				if eErr != nil {
					continue
				}
				if (extraRO.isDir && !eInfo.IsDir()) || (!extraRO.isDir && !eInfo.Mode().IsRegular()) {
					continue
				}
				if extraRO.isDir {
					if err := ensureSessionHomeDir(homeRoot, extraRO.dstRel); err != nil {
						return nil, err
					}
				}
				mounts = append(mounts, mountSpec{
					Source:   src,
					Target:   path.Join(containerHome, extraRO.dstRel),
					ReadOnly: true,
				})
			}
		}
	}

	extraCopies := spec.trustedExtraCopies
	if effectiveIsolate {
		extraCopies = spec.isolatedExtraCopies
	}
	for _, extra := range extraCopies {
		src := filepath.Join(hostHome, filepath.FromSlash(extra.hostRel))
		eInfo, eErr := os.Stat(src)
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
				return nil, subErr
			}
			openedParent = sub
			parentRoot = sub
		}
		copyErr := copyFileToRoot(src, parentRoot, dstBase, extra.perm)
		if openedParent != nil {
			_ = openedParent.Close()
		}
		if copyErr != nil {
			return nil, fmt.Errorf("copy %s %s: %w", spec.name, extra.hostRel, copyErr)
		}
	}

	return mounts, nil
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
	hostHome string,
	safeDirectories []string,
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

	for _, spec := range codingAgentToolSpecs {
		if !spec.enabled(tools) {
			continue
		}
		mounts, err = applyAgentToolSpec(spec, homeRoot, hostHome, containerHome, isolateAgentState, mounts)
		if err != nil {
			return nil, nil, err
		}
	}

	// Non-agent CLI integrations: gh (:ro), opt-in azure, opt-in cloudflare.
	type cliDirMount struct {
		enabled  bool
		rel      string
		readOnly bool
	}
	for _, cli := range []cliDirMount{
		{enabled: tools.GHEnabled(), rel: ".config/gh", readOnly: true},
		{enabled: tools.AzureEnabled(), rel: ".azure", readOnly: false},
		{enabled: tools.CloudflareEnabled(), rel: ".config/.wrangler", readOnly: false},
		{enabled: tools.CloudflareEnabled(), rel: ".wrangler", readOnly: false},
	} {
		if !cli.enabled {
			continue
		}
		hostDir := filepath.Join(hostHome, filepath.FromSlash(cli.rel))
		if info, statErr := os.Stat(hostDir); statErr == nil && info.IsDir() {
			if err := ensureSessionHomeDir(homeRoot, cli.rel); err != nil {
				return nil, nil, err
			}
			mounts = append(mounts, mountSpec{
				Source:   hostDir,
				Target:   path.Join(containerHome, cli.rel),
				ReadOnly: cli.readOnly,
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
		sessionMiseCacheDir := path.Join(sessionCacheDir, "mise")
		if strings.TrimSpace(opts.SessionHome) != "" {
			if homeRoot, err := openSessionHomeRoot(opts.SessionHome); err == nil {
				_ = ensureSessionHomeDir(homeRoot, ".cache/go-build")
				_ = ensureSessionHomeDir(homeRoot, ".cache/mise")
				_ = homeRoot.Close()
			}
		}
		addEnv("XDG_CACHE_HOME", sessionCacheDir)
		addEnv("GOCACHE", sessionGoBuildDir)
		addEnv("MISE_CACHE_DIR", sessionMiseCacheDir)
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
			if readOnlyCaches && (e.envKey == "GOCACHE" || e.envKey == "MISE_CACHE_DIR") {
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

	if !readOnlyCaches {
		addDirMount(miseCacheCandidates, "mise", "MISE_CACHE_DIR")
	}
	addDirMount(pnpmCandidates, "pnpm/store", "PNPM_STORE_DIR")
	addDirMount(uvCandidates, "uv", "UV_CACHE_DIR")
	addDirMount(npmCandidates, "npm", "NPM_CONFIG_CACHE")
	addDirMount(goModCandidates, "go/pkg/mod", "GOMODCACHE")

	return mounts, env
}

func collectWorkspaceSafeDirs(session sessionRecord) []string {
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
	for _, repo := range session.AttachedRepos {
		add(containerRepoWorkdir(session, repo))
	}
	if session.WorkspaceMode == workspaceModeWorkspace && strings.TrimSpace(session.SourcePath) != "" {
		if discovered, err := discoverChildGitRepos(session.SourcePath); err == nil {
			for _, relRepo := range discovered {
				add(path.Join(session.ContainerProjectPath, relRepo))
			}
		}
	}
	sort.Strings(safeDirs)
	return safeDirs
}

func buildContainerStartSpec(
	_ context.Context,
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

	safeDirs := collectWorkspaceSafeDirs(session)
	homeMounts, gitOverrides, err := prepareSessionHomeAndMounts(
		profile.Tools,
		session.HomePath,
		containerHome,
		hostHome,
		safeDirs,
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
			// Follow user-owned regular-file symlinks (Stow/Nix/chezmoi dotfiles),
			// matching ~/.config/git/* and ~/.ssh/*.pub.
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
