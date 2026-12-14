package work

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type sessionForkOptions struct {
	SrcRef string
	Name   string
	Dirty  bool
	Branch string
	Owner  string
	Labels map[string]string
	NoDeps bool
}

type forkSessionJSONOutput struct {
	sessionJSONOutput
	SourceSessionID   string `json:"source_session_id"`
	SourceSessionName string `json:"source_session_name"`
	Dirty             bool   `json:"dirty"`
}

type forkRemoteArgsSpec struct {
	SrcRef     string
	NewName    string
	Dirty      bool
	Branch     string
	Owner      string
	Labels     []string
	Detach     bool
	NoDeps     bool
	JSONOutput bool
}

func buildForkRemoteArgs(spec forkRemoteArgsSpec) []string {
	args := []string{"fork", spec.SrcRef, spec.NewName}
	if spec.Dirty {
		args = append(args, "--dirty")
	}
	if strings.TrimSpace(spec.Branch) != "" {
		args = append(args, "--branch", strings.TrimSpace(spec.Branch))
	}
	if strings.TrimSpace(spec.Owner) != "" {
		args = append(args, "--owner", strings.TrimSpace(spec.Owner))
	}
	for _, label := range spec.Labels {
		args = append(args, "--label", label)
	}
	if spec.Detach {
		args = append(args, "--detach")
	}
	if spec.NoDeps {
		args = append(args, "--no-deps")
	}
	if spec.JSONOutput {
		args = append(args, "--json")
	}
	return args
}

func (a *App) newForkCommand() *cobra.Command {
	var dirty bool
	var branch string
	var owner string
	var labelFlags []string
	var detach bool
	var noDeps bool
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "fork SRC NEW [flags]",
		Short: "Fork an existing work session into a new isolated session",
		Long:  "Create a new isolated session starting from SRC's current Git HEAD (or its uncommitted working tree and staged index with --dirty), preserving workspace mode, isolation mode, profile, network settings, runtime, image, shell, container paths, and published ports.",
		Example: "  work fork fix-auth fix-auth-alt\n" +
			"  work fork fix-auth fix-auth-exp --dirty --detach --json",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			srcRef := strings.TrimSpace(args[0])
			newName := strings.TrimSpace(args[1])
			if srcRef == "" {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "source session reference is required", nil)
			}
			if newName == "" {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "new session name is required", nil)
			}
			labels, err := parseLabelFlags(labelFlags)
			if err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := buildForkRemoteArgs(forkRemoteArgsSpec{
					SrcRef:     srcRef,
					NewName:    newName,
					Dirty:      dirty,
					Branch:     branch,
					Owner:      owner,
					Labels:     labelFlags,
					Detach:     detach,
					NoDeps:     noDeps,
					JSONOutput: jsonOutput,
				})
				if jsonOutput {
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), sshTarget, sshTarget, forwardAgent, remoteArgs)
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, !detach, forwardAgent, remoteArgs)
			}

			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			return a.runForkLocal(cmd.Context(), cfg, sessionForkOptions{
				SrcRef: srcRef,
				Name:   newName,
				Dirty:  dirty,
				Branch: branch,
				Owner:  owner,
				Labels: labels,
				NoDeps: noDeps,
			}, detach, jsonOutput)
		},
	}

	cmd.Flags().BoolVar(&dirty, "dirty", false, "CoW-clone uncommitted tracked/untracked files, staged Git index, and local dependencies from SRC")
	cmd.Flags().StringVar(&branch, "branch", "", "branch name to create or check out for forked repositories")
	cmd.Flags().StringVar(&owner, "owner", "", "owner identifier for the forked session (defaults to SRC owner)")
	cmd.Flags().StringArrayVar(&labelFlags, "label", nil, "metadata label in KEY=VALUE form (may be repeated; overrides SRC labels)")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start forked container in the background without attaching a shell")
	cmd.Flags().BoolVar(&noDeps, "no-deps", false, "skip copy-on-write dependency caching when forking cleanly")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print forked session details as JSON (implies --detach)")
	return cmd
}

func (a *App) runForkLocal(
	ctx context.Context,
	cfg *Config,
	opts sessionForkOptions,
	detach bool,
	jsonOutput bool,
) error {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return err
	}
	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = store.close() }()

	// Fast-path validation before runtime/image checks.
	srcSession, err := store.resolveSession(ctx, opts.SrcRef)
	if err != nil {
		return formatSessionLookupError(opts.SrcRef, err)
	}
	if existing, found, err := store.findSessionByName(ctx, opts.Name); err != nil {
		return err
	} else if found {
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}
	if _, err := resolveProfile(cfg, srcSession.Profile); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}

	var projectCfg ProjectConfig
	if strings.TrimSpace(srcSession.SourcePath) != "" {
		var rawProjectCfg []byte
		projectCfg, rawProjectCfg, _, err = loadProjectConfigWithRaw(srcSession.SourcePath)
		if err != nil {
			return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
		}
		if err := enforceProjectConfigTrustIfNeeded(ctx, store, cfg, srcSession.SourcePath, projectCfg, rawProjectCfg); err != nil {
			return err
		}
	}

	rt, err := a.resolveSessionRuntime(ctx, cfg, srcSession, "")
	if err != nil {
		return classifyRuntimeResolveError(err)
	}
	if err := rt.Available(ctx); err != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}

	buildOut := a.out
	if jsonOutput {
		buildOut = a.errOut
	}
	if err := a.ensureImageReady(ctx, rt, cfg, srcSession.Image, srcSession.SourcePath, projectCfg, buildOut); err != nil {
		return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
	}

	// Hold global .sessions.lock only around fast name reservation and initial
	// SQLite row creation; acquire NEW's per-session lock before releasing
	// .sessions.lock so slow fork materialization and container startup run
	// without blocking unrelated sessions.
	unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
	if err != nil {
		return err
	}

	if existing, found, err := store.findSessionByName(ctx, opts.Name); err != nil {
		unlockSessions()
		return err
	} else if found {
		unlockSessions()
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}

	srcSession, err = store.resolveSession(ctx, opts.SrcRef)
	if err != nil {
		unlockSessions()
		return formatSessionLookupError(opts.SrcRef, err)
	}

	newSession, project, newSessionRoot, err := prepareForkSessionReservation(stateRoot, srcSession, opts, rt.Name())
	if err != nil {
		unlockSessions()
		return err
	}

	unlockNew, lockErr := acquireFileLock(filepath.Join(newSessionRoot, ".session.lock"))
	if lockErr != nil {
		unlockSessions()
		cleanupSessionArtifacts(ctx, newSession, newSessionRoot)
		return lockErr
	}

	if err := store.createSession(ctx, project, newSession); err != nil {
		unlockNew()
		unlockSessions()
		cleanupSessionArtifacts(ctx, newSession, newSessionRoot)
		return err
	}
	unlockSessions()

	containerStarted := false
	cleanupOnFailure := func(cause error) error {
		cleanCtx, cancel := newRollbackContext(ctx)
		defer cancel()
		if containerStarted {
			a.unregisterSessionPitchfork(cleanCtx, cfg, newSession)
			_ = rt.Remove(cleanCtx, newSession.ContainerName)
		}
		_ = store.deleteSession(cleanCtx, newSession.ID)
		unlockNew()
		cleanupSessionArtifacts(cleanCtx, newSession, newSessionRoot)
		cleanupSessionSSHRelayDir(stateRoot, newSession)
		return cause
	}

	unlockSrc, err := acquireSessionLockIfDirExists(stateRoot, srcSession)
	if err != nil {
		return cleanupOnFailure(err)
	}

	// Reload SRC under its per-session lock so AttachedRepos reflects concurrent attaches.
	srcSession, err = store.getSession(ctx, srcSession.ID)
	if err != nil {
		unlockSrc()
		return cleanupOnFailure(formatSessionLookupError(opts.SrcRef, err))
	}
	if srcSession.Status == sessionStatusRemoving {
		unlockSrc()
		return cleanupOnFailure(formatSessionLookupError(opts.SrcRef, errSessionNotFound))
	}

	if err := populateForkedWorkspace(ctx, projectCfg, srcSession, opts, &newSession); err != nil {
		unlockSrc()
		return cleanupOnFailure(err)
	}

	// Preserve SRC's declared ports by copying <srcSessionDir>/ports.json if present.
	srcSessionDir := sessionDirForRecord(stateRoot, srcSession)
	if newSession.WorkspaceMode == workspaceModeWorkspace {
		if err := preserveOrWriteWorkspaceControlFilesManifest(
			srcSessionDir,
			newSessionRoot,
			newSession.RepoPath,
			newSession.AttachedRepos,
			opts.Dirty,
		); err != nil {
			unlockSrc()
			return cleanupOnFailure(err)
		}
	}
	if opts.Dirty {
		if err := preserveCopiedIgnoredManifest(srcSessionDir, newSessionRoot); err != nil {
			unlockSrc()
			return cleanupOnFailure(err)
		}
	}
	srcPorts, portErr := loadSessionPorts(srcSessionDir)
	if portErr != nil {
		unlockSrc()
		return cleanupOnFailure(portErr)
	}
	if len(srcPorts) > 0 {
		if err := saveSessionPorts(newSessionRoot, srcPorts); err != nil {
			unlockSrc()
			return cleanupOnFailure(err)
		}
	}

	if err := store.updateSessionWorkspaceMetadata(ctx, newSession); err != nil {
		unlockSrc()
		return cleanupOnFailure(err)
	}
	unlockSrc()

	if _, blockedEnv := projectCfg.effectiveEnvPassthrough(cfg.Container.EnvPassthrough); len(blockedEnv) > 0 {
		a.verbosef("ignoring work.toml env_passthrough keys not allowlisted in config.toml: %s", strings.Join(blockedEnv, ", "))
	}

	// Clean fork runs host-first CoW deps + post-start deps; --dirty already cloned
	// SRC's working tree (including cached node_modules / .venv).
	var pendingDeps []pendingDepTarget
	if !opts.Dirty {
		pendingDeps, err = a.prepareHostDepsForAttachedReposWithStore(ctx, cfg, store, rt, newSession, newSession.AttachedRepos, opts.NoDeps)
		if err != nil {
			return cleanupOnFailure(err)
		}
	}

	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, newSession, hostHome)
	if err != nil {
		return cleanupOnFailure(err)
	}
	containerStarted = true
	if err := rt.StartContainer(ctx, spec); err != nil {
		return cleanupOnFailure(err)
	}

	if !opts.Dirty {
		if err := a.completeContainerDepsForSessionWithStore(ctx, cfg, store, rt, newSession, pendingDeps); err != nil {
			return cleanupOnFailure(err)
		}
	}

	if err := a.runOnCreateHooks(ctx, cfg, store, rt, newSession, projectCfg); err != nil {
		return cleanupOnFailure(err)
	}
	if err := a.runOnAttachHooks(ctx, cfg, store, rt, newSession, newSession.AttachedRepos); err != nil {
		return cleanupOnFailure(err)
	}
	if err := a.runOnStartHooks(ctx, cfg, store, rt, newSession, projectCfg); err != nil {
		return cleanupOnFailure(err)
	}

	newSession.Status = sessionStatusRunning
	newSession.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(ctx, newSession.ID, newSession.Status, newSession.UpdatedAt); err != nil {
		unlockNew()
		return err
	}
	if _, err := store.appendEvent(ctx, newSession.ID, newSession.Name, eventSessionForked, map[string]any{
		"source_session_id":   srcSession.ID,
		"source_session_name": srcSession.Name,
		"dirty":               opts.Dirty,
		"runtime":             newSession.Runtime,
		"workspace_mode":      newSession.WorkspaceMode,
		"isolation_mode":      effectiveSessionIsolationMode(newSession),
		"branch":              newSession.Branch,
	}); err != nil {
		unlockNew()
		return err
	}
	ports := a.inspectSessionPublishedPorts(ctx, cfg, rt, newSession, true, false)
	unlockNew()

	return a.finishForkSession(ctx, cfg, store, rt, srcSession, newSession, ports, opts.Dirty, detach, jsonOutput)
}

func (a *App) finishForkSession(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	srcSession sessionRecord,
	newSession sessionRecord,
	ports []publishedPort,
	dirty bool,
	detach bool,
	jsonOutput bool,
) error {
	if jsonOutput {
		base := sessionToJSON(newSession, "")
		base.Ports = ports
		return json.NewEncoder(a.out).Encode(forkSessionJSONOutput{
			sessionJSONOutput: base,
			SourceSessionID:   srcSession.ID,
			SourceSessionName: srcSession.Name,
			Dirty:             dirty,
		})
	}
	if detach {
		_, _ = fmt.Fprintf(a.out, "Forked session %s from %s (%s)\n", newSession.ID, srcSession.Name, newSession.Runtime)
		_, _ = fmt.Fprintf(a.out, "Workspace: %s\n", newSession.RepoPath)
		_, _ = fmt.Fprintf(a.out, "Container path: %s\n", newSession.ContainerProjectPath)
		a.printPublishedPorts(ports)
		return nil
	}

	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, newSession)
	defer stopRelay()
	stopWatcher := a.maybeStartControlSpoolWatcher(ctx, cfg, store, rt, newSession)
	defer stopWatcher()

	return rt.Exec(ctx, containerExecSpec{
		ContainerName: newSession.ContainerName,
		Workdir:       newSession.ContainerProjectPath,
		Env:           appendExecSSHEnv(cfg, rt, newSession, nil, relaySock),
		Command:       []string{newSession.Shell, "-l"},
		Interactive:   true,
		TTY:           isTerminalReader(a.stdin),
	}, a.stdin, a.out, a.errOut)
}

type forkedRepoPair struct {
	src attachedRepo
	dst attachedRepo
}

func prepareForkSessionReservation(
	stateRoot string,
	srcSession sessionRecord,
	opts sessionForkOptions,
	rtName string,
) (sessionRecord, projectRecord, string, error) {
	newID, err := newUUIDv4()
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}

	projectKey := strings.TrimSpace(srcSession.ProjectKey)
	if projectKey == "" {
		projectKey = projectKeyForPath(srcSession.SourcePath)
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = defaultWorkBranch(opts.Name, newID)
	}
	isolationMode := effectiveSessionIsolationMode(srcSession)
	containerHome := strings.TrimSpace(srcSession.ContainerHome)
	if containerHome == "" {
		containerHome = defaultContainerHome
	}
	workspaceMode := strings.TrimSpace(srcSession.WorkspaceMode)
	if workspaceMode == "" {
		workspaceMode = workspaceModeWorktree
	}

	sessionRoot, workspacePath, homePath, logsPath, err := createSessionDirectories(stateRoot, projectKey, newID)
	if err != nil {
		return sessionRecord{}, projectRecord{}, "", err
	}
	if canonicalHome, evalErr := evalSymlinksOrAbs(homePath); evalErr == nil {
		homePath = canonicalHome
	}

	owner := srcSession.Owner
	if strings.TrimSpace(opts.Owner) != "" {
		owner = strings.TrimSpace(opts.Owner)
	}
	labels := maps.Clone(srcSession.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range opts.Labels {
		labels[k] = v
	}

	now := time.Now()
	project := projectRecord{
		Key:        projectKey,
		SourcePath: srcSession.SourcePath,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	newSession := sessionRecord{
		ID:                   newID,
		ProjectKey:           projectKey,
		SourcePath:           srcSession.SourcePath,
		Name:                 opts.Name,
		RepoPath:             workspacePath,
		HomePath:             homePath,
		LogsPath:             logsPath,
		ContainerProjectPath: srcSession.ContainerProjectPath,
		ContainerHome:        containerHome,
		ContainerName:        "work-" + newID,
		Runtime:              rtName,
		WorkspaceMode:        workspaceMode,
		IsolationMode:        isolationMode,
		Image:                srcSession.Image,
		Shell:                srcSession.Shell,
		Branch:               branch,
		Owner:                owner,
		Labels:               labels,
		Profile:              srcSession.Profile,
		Offline:              srcSession.Offline,
		Status:               sessionStatusStarting,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	return newSession, project, sessionRoot, nil
}

func populateForkedWorkspace(
	ctx context.Context,
	projectCfg ProjectConfig,
	srcSession sessionRecord,
	opts sessionForkOptions,
	newSession *sessionRecord,
) error {
	srcInfo, err := os.Lstat(filepath.Clean(srcSession.RepoPath))
	if err != nil {
		return fmt.Errorf("stat source session workspace %s: %w", srcSession.RepoPath, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return fmt.Errorf("source session workspace %s is not a directory", srcSession.RepoPath)
	}
	canonicalSrcRoot, err := evalSymlinksOrAbs(srcSession.RepoPath)
	if err != nil {
		return err
	}

	workspacePath := newSession.RepoPath
	isolationMode := newSession.IsolationMode
	workspaceMode := newSession.WorkspaceMode
	branch := newSession.Branch

	var attached []attachedRepo
	cleanupWorktrees := func(cause error) error {
		cleanupSession := sessionRecord{IsolationMode: isolationMode, RepoPath: workspacePath}
		for i := len(attached) - 1; i >= 0; i-- {
			rollbackAttachedRepo(ctx, cleanupSession, attached[i])
		}
		return cause
	}

	srcRepos := sessionReposForSnapshot(srcSession)
	pairs := make([]forkedRepoPair, 0, len(srcRepos))

	switch workspaceMode {
	case workspaceModeWorktree, workspaceModeClone:
		if len(srcRepos) == 0 {
			return cleanupWorktrees(fmt.Errorf("source session %q has no Git repository to fork", srcSession.Name))
		}
		srcRepo := srcRepos[0]
		newRepo, matErr := materializeForkedRepo(ctx, isolationMode, srcRepo, workspacePath, branch)
		if matErr != nil {
			return cleanupWorktrees(matErr)
		}
		attached = append(attached, newRepo)
		pairs = append(pairs, forkedRepoPair{src: srcRepo, dst: newRepo})
		workspacePath = newRepo.WorktreePath
		if !opts.Dirty && strings.TrimSpace(srcSession.SourcePath) != "" {
			copied, copyErr := copyIgnoredFilesTracked(srcSession.SourcePath, workspacePath, false, projectCfg.effectiveCopyIgnored())
			if copyErr != nil {
				return cleanupWorktrees(copyErr)
			}
			if recErr := recordCopiedIgnoredFiles(filepath.Dir(workspacePath), ".", copied); recErr != nil {
				return cleanupWorktrees(recErr)
			}
		}
	case workspaceModeWorkspace:
		if err := os.Mkdir(workspacePath, 0o700); err != nil {
			return cleanupWorktrees(fmt.Errorf("create forked workspace %s: %w", workspacePath, err))
		}
		sessionDir := filepath.Dir(workspacePath)
		if !opts.Dirty && strings.TrimSpace(srcSession.SourcePath) != "" {
			if err := materializeWorkspaceControlFiles(srcSession.SourcePath, workspacePath); err != nil {
				return cleanupWorktrees(err)
			}
			rootCopied, err := copyIgnoredFilesTracked(srcSession.SourcePath, workspacePath, false, projectCfg.effectiveCopyIgnored())
			if err != nil {
				return cleanupWorktrees(err)
			}
			if err := recordCopiedIgnoredFiles(sessionDir, ".", rootCopied); err != nil {
				return cleanupWorktrees(err)
			}
		}
		for _, srcRepo := range srcRepos {
			rel, relErr := resolveSnapshotWorktreeRel(canonicalSrcRoot, srcRepo.WorktreePath)
			if relErr != nil {
				return cleanupWorktrees(relErr)
			}
			destRepo, destErr := resolveWorktreePathFromRel(workspacePath, rel)
			if destErr != nil {
				return cleanupWorktrees(destErr)
			}
			if rel != "." {
				if _, subErr := validateSubpathNoSymlinks(workspacePath, rel, false); subErr != nil {
					return cleanupWorktrees(fmt.Errorf("refuse forked repo path %q: %w", rel, subErr))
				}
			}
			newRepo, matErr := materializeForkedRepo(ctx, isolationMode, srcRepo, destRepo, branch)
			if matErr != nil {
				return cleanupWorktrees(matErr)
			}
			attached = append(attached, newRepo)
			pairs = append(pairs, forkedRepoPair{src: srcRepo, dst: newRepo})
			if !opts.Dirty && strings.TrimSpace(srcRepo.SourcePath) != "" {
				repoCopied, copyErr := copyIgnoredFilesTracked(srcRepo.SourcePath, newRepo.WorktreePath, false, nil)
				if copyErr != nil {
					return cleanupWorktrees(copyErr)
				}
				if recErr := recordCopiedIgnoredFiles(sessionDir, rel, repoCopied); recErr != nil {
					return cleanupWorktrees(recErr)
				}
			}
		}
	default:
		return cleanupWorktrees(fmt.Errorf("unsupported workspace mode %q", workspaceMode))
	}

	if opts.Dirty {
		if err := applyDirtyForkOverlay(ctx, isolationMode, canonicalSrcRoot, workspacePath, pairs); err != nil {
			return cleanupWorktrees(err)
		}
	}

	baseCommit := ""
	if len(attached) == 1 && attached[0].BaseCommit != "" {
		baseCommit = attached[0].BaseCommit
	}
	if canonicalWorkspace, evalErr := evalSymlinksOrAbs(workspacePath); evalErr == nil {
		workspacePath = canonicalWorkspace
	}

	newSession.RepoPath = workspacePath
	newSession.AttachedRepos = attached
	newSession.BaseCommit = baseCommit
	newSession.UpdatedAt = time.Now()
	return nil
}

func materializeForkedRepo(
	ctx context.Context,
	isolationMode string,
	srcRepo attachedRepo,
	destPath string,
	branch string,
) (attachedRepo, error) {
	if err := validateWorktreeGitBoundary(ctx, isolationMode, srcRepo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, srcRepo)); err != nil {
		return attachedRepo{}, fmt.Errorf("validate git boundary for repo %q in %s: %w", srcRepo.Name, srcRepo.WorktreePath, err)
	}
	headSHA, err := gitResolveCommit(ctx, srcRepo.WorktreePath, "HEAD")
	if err != nil {
		return attachedRepo{}, fmt.Errorf("resolve HEAD for repo %q in %s: %w", srcRepo.Name, srcRepo.WorktreePath, err)
	}

	if strings.TrimSpace(isolationMode) == isolationPrivate {
		// In private isolation, commits created inside SRC exist only in SRC's private .git,
		// so clone from SRC's worktree and preserve the original host SourcePath metadata.
		repo, err := createPrivateGitRepo(ctx, srcRepo.Name, srcRepo.WorktreePath, destPath, branch, headSHA)
		if err != nil {
			return attachedRepo{}, err
		}
		if strings.TrimSpace(srcRepo.SourcePath) != "" {
			repo.SourcePath = srcRepo.SourcePath
		}
		return repo, nil
	}

	sourceRepo := srcRepo.SourcePath
	if strings.TrimSpace(sourceRepo) == "" {
		sourceRepo = srcRepo.WorktreePath
	}
	if gitBranchExists(ctx, sourceRepo, branch) {
		existingSHA, resolveErr := gitResolveCommit(ctx, sourceRepo, "refs/heads/"+branch)
		if resolveErr != nil {
			return attachedRepo{}, resolveErr
		}
		if existingSHA != headSHA {
			return attachedRepo{}, newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf(
					"refusing to fork repo %q onto existing branch %q: branch points to %s instead of source HEAD %s",
					srcRepo.Name,
					branch,
					shortCommitSHA(existingSHA),
					shortCommitSHA(headSHA),
				),
				nil,
			)
		}
	}
	return createLinkedWorktree(ctx, srcRepo.Name, sourceRepo, destPath, branch, headSHA)
}

func applyDirtyForkOverlay(
	ctx context.Context,
	isolationMode string,
	srcWorkspaceRoot string,
	dstWorkspaceRoot string,
	pairs []forkedRepoPair,
) error {
	// Step 1: Copy each attached repo's Git index before syncing working-tree files
	// so staged changes carry over while NEW keeps its own branch and HEAD ref.
	for _, pair := range pairs {
		if err := copyRepoGitIndex(ctx, isolationMode, pair.src, pair.dst); err != nil {
			return fmt.Errorf("copy git index for repo %q: %w", pair.src.Name, err)
		}
	}

	// Step 2: CoW-clone SRC's working tree into NEW in-place while preserving
	// NEW's attached repository .git entries (worktree pointer files or private
	// .git directories) and allowing nested unmanaged repositories to carry over.
	canonicalDstRoot, err := evalSymlinksOrAbs(dstWorkspaceRoot)
	if err != nil {
		return fmt.Errorf("resolve destination workspace %s: %w", dstWorkspaceRoot, err)
	}
	preservePaths := make(map[string]struct{}, len(pairs))
	for _, pair := range pairs {
		canonicalWT, evalErr := evalSymlinksOrAbs(pair.dst.WorktreePath)
		if evalErr != nil {
			return fmt.Errorf("resolve forked worktree %s: %w", pair.dst.WorktreePath, evalErr)
		}
		preservePaths[filepath.Join(canonicalWT, ".git")] = struct{}{}
	}
	if err := syncTreeInPlacePreserving(srcWorkspaceRoot, canonicalDstRoot, preservePaths); err != nil {
		return fmt.Errorf("clone dirty workspace from %s to %s: %w", srcWorkspaceRoot, dstWorkspaceRoot, err)
	}

	// Step 3: Refresh each repo's Git index stat cache against the cloned files
	// without altering staged changes.
	for _, pair := range pairs {
		_, _ = runGit(ctx, pair.dst.WorktreePath, "update-index", "--refresh", "-q")
	}
	return nil
}

func copyRepoGitIndex(ctx context.Context, isolationMode string, srcRepo attachedRepo, dstRepo attachedRepo) error {
	srcGitDir, err := resolveValidatedWorktreeGitDir(ctx, isolationMode, srcRepo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, srcRepo))
	if err != nil {
		return fmt.Errorf("validate source git boundary for %s: %w", srcRepo.WorktreePath, err)
	}
	dstGitDir, err := resolveValidatedWorktreeGitDir(ctx, isolationMode, dstRepo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, dstRepo))
	if err != nil {
		return fmt.Errorf("validate destination git boundary for %s: %w", dstRepo.WorktreePath, err)
	}
	srcGitRoot, hasIndex, err := openValidatedGitIndexRoot(ctx, srcRepo.WorktreePath, srcGitDir)
	if err != nil {
		return fmt.Errorf("validate source git index: %w", err)
	}
	defer func() { _ = srcGitRoot.Close() }()
	if !hasIndex {
		return nil
	}

	dstGitRoot, _, err := openValidatedGitIndexRoot(ctx, dstRepo.WorktreePath, dstGitDir)
	if err != nil {
		return fmt.Errorf("validate destination git index: %w", err)
	}
	defer func() { _ = dstGitRoot.Close() }()

	data, err := readRegularFileInRoot(srcGitRoot, "index")
	if err != nil {
		return fmt.Errorf("read source git index: %w", err)
	}
	if err := atomicWritePrivateFileInRoot(dstGitRoot, "index", data); err != nil {
		return fmt.Errorf("write forked git index: %w", err)
	}
	return nil
}
