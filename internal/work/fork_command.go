package work

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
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

func enforceChildReposTrustForSession(ctx context.Context, store *stateStore, cfg *Config, session sessionRecord) error {
	if session.WorkspaceMode != workspaceModeWorkspace {
		return nil
	}
	rootSource := strings.TrimSpace(session.SourcePath)
	for _, repo := range session.AttachedRepos {
		sourceRepo := strings.TrimSpace(repo.SourcePath)
		if sourceRepo == "" || sourceRepo == rootSource {
			continue
		}
		repoCfg, repoRaw, _, cfgErr := loadProjectConfigWithRaw(sourceRepo)
		if cfgErr != nil {
			return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
		}
		if err := enforceChildRepoConfigTrustIfNeeded(ctx, store, cfg, sourceRepo, repoCfg, repoRaw); err != nil {
			return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
		}
	}
	return nil
}

func (a *App) runForkLocal(
	ctx context.Context,
	cfg *Config,
	opts sessionForkOptions,
	detach bool,
	jsonOutput bool,
) error {
	setupCtx, stopSetupSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSetupSignals()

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
	srcSession, err := store.resolveSession(setupCtx, opts.SrcRef)
	if err != nil {
		return formatSessionLookupError(opts.SrcRef, err)
	}
	if srcSession.Status == sessionStatusRemoving {
		return formatSessionLookupError(opts.SrcRef, errSessionNotFound)
	}
	srcSessionID := srcSession.ID

	if existing, found, err := store.findSessionByName(setupCtx, opts.Name); err != nil {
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
		if err := enforceProjectConfigTrustIfNeeded(setupCtx, store, cfg, srcSession.SourcePath, projectCfg, rawProjectCfg); err != nil {
			return err
		}
	}
	if err := enforceChildReposTrustForSession(setupCtx, store, cfg, srcSession); err != nil {
		return err
	}

	rt, err := a.resolveSessionRuntime(setupCtx, cfg, srcSession, "")
	if err != nil {
		return classifyRuntimeResolveError(err)
	}
	if err := rt.Available(setupCtx); err != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}

	buildOut := a.out
	if jsonOutput {
		buildOut = a.errOut
	}
	if err := a.ensureImageReady(setupCtx, rt, cfg, srcSession.Image, srcSession.SourcePath, projectCfg, buildOut); err != nil {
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

	if existing, found, err := store.findSessionByName(setupCtx, opts.Name); err != nil {
		unlockSessions()
		return err
	} else if found {
		unlockSessions()
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}

	srcSession, err = store.getSession(setupCtx, srcSessionID)
	if err != nil {
		unlockSessions()
		return formatSessionLookupError(opts.SrcRef, err)
	}
	if srcSession.Status == sessionStatusRemoving {
		unlockSessions()
		return formatSessionLookupError(opts.SrcRef, errSessionNotFound)
	}

	newSession, project, newSessionRoot, err := prepareForkSessionReservation(stateRoot, srcSession, opts, rt.Name())
	if err != nil {
		unlockSessions()
		return err
	}

	unlockNew, lockErr := acquireFileLock(filepath.Join(newSessionRoot, ".session.lock"))
	if lockErr != nil {
		unlockSessions()
		cleanupSessionArtifacts(setupCtx, newSession, newSessionRoot)
		return lockErr
	}

	if err := store.createSession(setupCtx, project, newSession); err != nil {
		unlockNew()
		unlockSessions()
		cleanupSessionArtifacts(setupCtx, newSession, newSessionRoot)
		return err
	}
	unlockSessions()

	containerStarted := false
	cleanupOnFailure := func(cause error) error {
		cleanCtx, cancel := newRollbackContext(setupCtx)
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

	// Reload SRC by pinned UUID under its per-session lock so AttachedRepos reflects concurrent attaches.
	srcSession, err = store.getSession(setupCtx, srcSessionID)
	if err != nil {
		unlockSrc()
		return cleanupOnFailure(formatSessionLookupError(opts.SrcRef, err))
	}
	if srcSession.Status == sessionStatusRemoving {
		unlockSrc()
		return cleanupOnFailure(formatSessionLookupError(opts.SrcRef, errSessionNotFound))
	}
	if err := enforceChildReposTrustForSession(setupCtx, store, cfg, srcSession); err != nil {
		unlockSrc()
		return cleanupOnFailure(err)
	}

	if err := populateForkedWorkspace(setupCtx, projectCfg, srcSession, opts, &newSession); err != nil {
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

	if err := store.updateSessionWorkspaceMetadata(setupCtx, newSession); err != nil {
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
		pendingDeps, err = a.prepareHostDepsForAttachedReposWithStore(setupCtx, cfg, store, rt, newSession, newSession.AttachedRepos, opts.NoDeps)
		if err != nil {
			return cleanupOnFailure(err)
		}
	}

	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(setupCtx, cfg, projectCfg, newSession, hostHome)
	if err != nil {
		return cleanupOnFailure(err)
	}
	containerStarted = true
	if err := startSessionContainer(setupCtx, rt, stateRoot, newSession, spec); err != nil {
		return cleanupOnFailure(err)
	}
	newSession.ContainerSpecVersion = currentContainerSpecVersion
	newSession.UpdatedAt = time.Now()
	if err := store.updateSessionContainerSpecVersion(setupCtx, newSession.ID, newSession.ContainerSpecVersion, newSession.UpdatedAt); err != nil {
		return cleanupOnFailure(err)
	}

	if !opts.Dirty {
		if err := a.completeContainerDepsForSessionWithStore(setupCtx, cfg, store, rt, newSession, pendingDeps, false); err != nil {
			return cleanupOnFailure(err)
		}
	}

	if err := a.runOnCreateHooks(setupCtx, cfg, store, rt, newSession, projectCfg); err != nil {
		return cleanupOnFailure(err)
	}
	if err := a.runOnAttachHooks(setupCtx, cfg, store, rt, newSession, newSession.AttachedRepos); err != nil {
		return cleanupOnFailure(err)
	}
	if err := a.runOnStartHooks(setupCtx, cfg, store, rt, newSession, projectCfg); err != nil {
		return cleanupOnFailure(err)
	}

	newSession.Status = sessionStatusRunning
	newSession.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(setupCtx, newSession.ID, newSession.Status, newSession.UpdatedAt); err != nil {
		return cleanupOnFailure(err)
	}
	if _, err := store.appendEvent(setupCtx, newSession.ID, newSession.Name, eventSessionForked, map[string]any{
		"source_session_id":   srcSession.ID,
		"source_session_name": srcSession.Name,
		"dirty":               opts.Dirty,
		"runtime":             newSession.Runtime,
		"workspace_mode":      newSession.WorkspaceMode,
		"isolation_mode":      effectiveSessionIsolationMode(newSession),
		"branch":              newSession.Branch,
	}); err != nil {
		return cleanupOnFailure(err)
	}
	ports := a.inspectSessionPublishedPorts(setupCtx, cfg, rt, newSession, true, false)
	unlockNew()
	stopSetupSignals()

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

	execCtx, stopExecSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
	defer stopExecSignals()

	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, newSession)
	defer stopRelay()
	stopWatcher := a.maybeStartControlSpoolWatcher(execCtx, cfg, store, rt, newSession)
	defer stopWatcher()

	return rt.Exec(execCtx, containerExecSpec{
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
		if _, _, relErr := resolveSessionWorktreeRel(srcSession.RepoPath, srcRepo.WorktreePath); relErr != nil {
			return cleanupWorktrees(relErr)
		}
		newRepo, matErr := materializeForkedRepoWithOptions(ctx, isolationMode, srcRepo, workspacePath, branch, opts.Dirty)
		if matErr != nil {
			return cleanupWorktrees(matErr)
		}
		attached = append(attached, newRepo)
		pairs = append(pairs, forkedRepoPair{src: srcRepo, dst: newRepo})
		workspacePath = newRepo.WorktreePath
		if !opts.Dirty {
			var copied map[string]string
			if strings.TrimSpace(srcSession.SourcePath) != "" {
				var copyErr error
				copied, copyErr = copyIgnoredFilesTracked(srcSession.SourcePath, workspacePath, false, projectCfg.effectiveCopyIgnored())
				if copyErr != nil {
					return cleanupWorktrees(copyErr)
				}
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
		if !opts.Dirty {
			var rootCopied map[string]string
			if strings.TrimSpace(srcSession.SourcePath) != "" {
				if err := materializeWorkspaceControlFiles(srcSession.SourcePath, workspacePath); err != nil {
					return cleanupWorktrees(err)
				}
				var err error
				rootCopied, err = copyIgnoredFilesTracked(srcSession.SourcePath, workspacePath, false, projectCfg.effectiveCopyIgnored())
				if err != nil {
					return cleanupWorktrees(err)
				}
			}
			if err := recordCopiedIgnoredFiles(sessionDir, ".", rootCopied); err != nil {
				return cleanupWorktrees(err)
			}
		}
		for _, srcRepo := range srcRepos {
			rel, relErr := resolveSnapshotWorktreeRel(srcSession.RepoPath, srcRepo.WorktreePath)
			if relErr != nil {
				return cleanupWorktrees(relErr)
			}
			destRepo, destErr := resolveWorktreePathFromRel(workspacePath, rel)
			if destErr != nil {
				return cleanupWorktrees(destErr)
			}
			newRepo, matErr := materializeForkedRepoWithOptions(ctx, isolationMode, srcRepo, destRepo, branch, opts.Dirty)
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
	return materializeForkedRepoWithOptions(ctx, isolationMode, srcRepo, destPath, branch, false)
}

func materializeForkedRepoWithOptions(
	ctx context.Context,
	isolationMode string,
	srcRepo attachedRepo,
	destPath string,
	branch string,
	preserveStash bool,
) (attachedRepo, error) {
	pinned, err := resolveValidatedWorktreeGit(ctx, isolationMode, srcRepo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, srcRepo))
	if err != nil {
		return attachedRepo{}, fmt.Errorf("validate git boundary for repo %q in %s: %w", srcRepo.Name, srcRepo.WorktreePath, err)
	}
	headSHA, err := pinned.resolveCommit(ctx, "HEAD")
	if err != nil {
		return attachedRepo{}, fmt.Errorf("resolve HEAD for repo %q in %s: %w", srcRepo.Name, srcRepo.WorktreePath, err)
	}

	if strings.TrimSpace(isolationMode) == isolationPrivate {
		// In private isolation, commits created inside SRC exist only in SRC's private .git,
		// so clone from SRC's worktree and preserve the original host SourcePath metadata.
		repo, err := createPrivateGitRepoWithOptions(ctx, srcRepo.Name, pinned.WorkTree, destPath, branch, headSHA, preserveStash)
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
		sourceRepo = pinned.WorkTree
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
	dstPinnedList := make([]pinnedSessionGit, 0, len(pairs))
	for _, pair := range pairs {
		if _, _, relErr := resolveSessionWorktreeRel(srcWorkspaceRoot, pair.src.WorktreePath); relErr != nil {
			return fmt.Errorf("validate source repo %q path: %w", pair.src.Name, relErr)
		}
		if _, _, relErr := resolveSessionWorktreeRel(dstWorkspaceRoot, pair.dst.WorktreePath); relErr != nil {
			return fmt.Errorf("validate destination repo %q path: %w", pair.dst.Name, relErr)
		}
		dstPinned, err := copyRepoGitIndexPinned(ctx, isolationMode, pair.src, pair.dst)
		if err != nil {
			return fmt.Errorf("copy git index for repo %q: %w", pair.src.Name, err)
		}
		dstPinnedList = append(dstPinnedList, dstPinned)
	}

	// Step 2: CoW-clone SRC's working tree into NEW in-place while preserving
	// NEW's attached repository .git entries (worktree pointer files or private
	// .git directories) and allowing nested unmanaged repositories to carry over.
	canonicalDstRoot, err := evalSymlinksOrAbs(dstWorkspaceRoot)
	if err != nil {
		return fmt.Errorf("resolve destination workspace %s: %w", dstWorkspaceRoot, err)
	}
	preservePaths := make(map[string]struct{}, len(dstPinnedList))
	for _, dstPinned := range dstPinnedList {
		preservePaths[filepath.Join(dstPinned.WorkTree, ".git")] = struct{}{}
	}
	if err := syncTreeInPlacePreserving(srcWorkspaceRoot, canonicalDstRoot, preservePaths); err != nil {
		return fmt.Errorf("clone dirty workspace from %s to %s: %w", srcWorkspaceRoot, dstWorkspaceRoot, err)
	}

	// Step 3: Refresh each repo's Git index stat cache against the cloned files
	// without altering staged changes, and verify the copied index is readable.
	for i, dstPinned := range dstPinnedList {
		_, _ = dstPinned.run(ctx, "update-index", "--refresh", "-q")
		if _, err := dstPinned.run(ctx, "diff-index", "--cached", "--name-only", "HEAD"); err != nil {
			return fmt.Errorf("verify forked git index for repo %q: %w", pairs[i].dst.Name, err)
		}
	}
	return nil
}

func copyRepoGitIndex(ctx context.Context, isolationMode string, srcRepo attachedRepo, dstRepo attachedRepo) error {
	_, err := copyRepoGitIndexPinned(ctx, isolationMode, srcRepo, dstRepo)
	return err
}

func copyRepoGitIndexPinned(ctx context.Context, isolationMode string, srcRepo attachedRepo, dstRepo attachedRepo) (pinnedSessionGit, error) {
	srcPinned, err := resolveValidatedWorktreeGit(ctx, isolationMode, srcRepo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, srcRepo))
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("validate source git boundary for %s: %w", srcRepo.WorktreePath, err)
	}
	dstPinned, err := resolveValidatedWorktreeGit(ctx, isolationMode, dstRepo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, dstRepo))
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("validate destination git boundary for %s: %w", dstRepo.WorktreePath, err)
	}
	srcGitRoot, hasIndex, err := openValidatedGitIndexRoot(ctx, srcPinned)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("validate source git index: %w", err)
	}
	defer func() { _ = srcGitRoot.Close() }()
	if !hasIndex {
		return dstPinned, nil
	}

	dstGitRoot, _, err := openValidatedGitIndexRoot(ctx, dstPinned)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("validate destination git index: %w", err)
	}
	defer func() { _ = dstGitRoot.Close() }()

	// If the source index uses Git's split-index format, copy its validated
	// companion sharedindex.<oid> file alongside index inside *os.Root so the
	// forked worktree's index remains self-contained and readable.
	sharedIdxOut, err := srcPinned.run(ctx, "rev-parse", "--shared-index-path")
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("inspect source git shared index: %w", err)
	}
	if sharedPath := strings.TrimSpace(sharedIdxOut); sharedPath != "" {
		if !filepath.IsAbs(sharedPath) {
			sharedPath = filepath.Join(srcPinned.WorkTree, sharedPath)
		}
		sharedName := filepath.Base(sharedPath)
		if !strings.HasPrefix(sharedName, "sharedindex.") || validateRootEntryName(sharedName) != nil {
			return pinnedSessionGit{}, fmt.Errorf("unexpected source shared index filename %q", sharedName)
		}
		canonicalSharedParent, evalErr := filepath.EvalSymlinks(filepath.Dir(sharedPath))
		if evalErr != nil {
			return pinnedSessionGit{}, fmt.Errorf("resolve source shared index parent for %s: %w", srcRepo.WorktreePath, evalErr)
		}
		if canonicalSharedParent != srcPinned.GitDir {
			return pinnedSessionGit{}, fmt.Errorf("source shared index %s escapes validated git dir %s", sharedPath, srcPinned.GitDir)
		}
		sharedData, readErr := readRegularFileInRoot(srcGitRoot, sharedName)
		if readErr != nil {
			return pinnedSessionGit{}, fmt.Errorf("read source shared git index %q: %w", sharedName, readErr)
		}
		if writeErr := atomicWritePrivateFileInRoot(dstGitRoot, sharedName, sharedData); writeErr != nil {
			return pinnedSessionGit{}, fmt.Errorf("write forked shared git index %q: %w", sharedName, writeErr)
		}
	}

	data, err := readRegularFileInRoot(srcGitRoot, "index")
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("read source git index: %w", err)
	}
	if err := atomicWritePrivateFileInRoot(dstGitRoot, "index", data); err != nil {
		return pinnedSessionGit{}, fmt.Errorf("write forked git index: %w", err)
	}
	return dstPinned, nil
}
