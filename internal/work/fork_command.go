package work

import (
	"context"
	"encoding/json"
	"errors"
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
	Owner  string
	Labels map[string]string
}

type forkSessionJSONOutput struct {
	sessionJSONOutput
	SourceSessionID   string `json:"source_session_id"`
	SourceSessionName string `json:"source_session_name"`
}

func (a *App) newForkCommand() *cobra.Command {
	var dirty bool
	var owner string
	var labelFlags []string
	var detach bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "fork SRC NEW [flags]",
		Short: "Fork an existing work session into a new isolated session",
		Long:  "Create a new isolated session by copy-on-write cloning SRC's entire private workspace (including .git state, working tree, index, branches, and dependencies) with a fresh session home, preserving profile, network settings, runtime, image, shell, container paths, and published ports.",
		Example: "  work fork fix-auth fix-auth-alt\n" +
			"  work fork fix-auth fix-auth-exp --detach --json",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = dirty // Whole-workspace CoW fork always preserves exact workspace state.
			srcRef := strings.TrimSpace(args[0])
			newName := args[1]
			if srcRef == "" {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "source session reference is required", nil)
			}
			if err := validateSessionName(newName); err != nil {
				return err
			}
			labels, err := parseLabelFlags(labelFlags)
			if err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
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
				Owner:  owner,
				Labels: labels,
			}, detach, jsonOutput)
		},
	}

	cmd.Flags().BoolVar(&dirty, "dirty", false, "preserved for compatibility; whole-workspace CoW fork always clones exact state")
	cmd.Flags().StringVar(&owner, "owner", "", "owner identifier for the forked session (defaults to SRC owner)")
	cmd.Flags().StringArrayVar(&labelFlags, "label", nil, "metadata label in KEY=VALUE form (may be repeated; overrides SRC labels)")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start forked container in the background without attaching a shell")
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
		repoCfg, repoRaw, _, cfgErr := loadAttachedRepoProjectConfigWithRaw(ctx, repo)
		if cfgErr != nil {
			return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
		}
		if err := enforceChildRepoConfigTrustIfNeeded(ctx, store, cfg, sourceRepo, repoCfg, repoRaw); err != nil {
			return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
		}
	}
	return nil
}

// checkSessionWorkspaceActiveGitIndexLock inspects every attached repository's
// .git directory inside session.RepoPath via FD-pinned *os.Root lookups and
// refuses capture with ExitConflict (4) if an active .git/index.lock exists,
// without disturbing legitimate rebase or split-index state.
func checkSessionWorkspaceActiveGitIndexLock(session sessionRecord) error {
	wsRoot, err := openRealDirRoot(session.RepoPath, "session workspace")
	if err != nil {
		return err
	}
	defer func() { _ = wsRoot.Close() }()

	for _, repo := range sessionReposForSnapshot(session) {
		rel, relErr := resolveSnapshotWorktreeRel(session.RepoPath, repo.WorktreePath)
		if relErr != nil {
			return relErr
		}
		var repoRoot *os.Root
		if rel == "." {
			repoRoot, err = wsRoot.OpenRoot(".")
		} else {
			repoRoot, err = openRealSubpathRoot(wsRoot, rel, "session repo")
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		gitRoot, gitErr := openRealSubdirRoot(repoRoot, ".git", "session repo .git")
		_ = repoRoot.Close()
		if gitErr != nil {
			continue
		}
		_, lockErr := gitRoot.Lstat("index.lock")
		_ = gitRoot.Close()
		if lockErr == nil {
			repoLabel := strings.TrimSpace(repo.Name)
			if repoLabel == "" {
				repoLabel = rel
			}
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("cannot fork session %s while git index transaction is active in %s (.git/index.lock exists); retry once git finishes", session.Name, repoLabel),
				nil,
			)
		}
		if !errors.Is(lockErr, os.ErrNotExist) {
			return fmt.Errorf("inspect %s/.git/index.lock: %w", repo.Name, lockErr)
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

	srcSession, err := store.resolveSession(setupCtx, opts.SrcRef)
	if err != nil {
		return formatSessionLookupError(opts.SrcRef, err)
	}
	if srcSession.Status == sessionStatusArchived {
		return archivedSessionError(srcSession)
	}
	srcSessionID := srcSession.ID

	if existing, found, err := store.findSessionByName(setupCtx, opts.Name); err != nil {
		return err
	} else if found {
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to archive it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}
	if _, err := resolveProfile(cfg, srcSession.Profile); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}

	var projectCfg ProjectConfig
	var rawProjectCfg []byte
	hasProjectCfg := false
	if strings.TrimSpace(srcSession.SourcePath) != "" {
		projectCfg, rawProjectCfg, hasProjectCfg, err = loadProjectConfigForSessionWithRaw(setupCtx, srcSession)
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
	if err := a.ensureImageReadyForCommit(setupCtx, rt, cfg, srcSession.Image, srcSession.SourcePath, srcSession.BaseCommit, projectCfg, buildOut); err != nil {
		return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
	}

	unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
	if err != nil {
		return err
	}

	if existing, found, err := store.findSessionByName(setupCtx, opts.Name); err != nil {
		unlockSessions()
		return err
	} else if found {
		unlockSessions()
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to archive it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}

	srcSession, err = store.getSession(setupCtx, srcSessionID)
	if err != nil {
		unlockSessions()
		return formatSessionLookupError(opts.SrcRef, err)
	}
	if srcSession.Status == sessionStatusArchived {
		unlockSessions()
		return archivedSessionError(srcSession)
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

	srcSession, err = store.getSession(setupCtx, srcSessionID)
	if err != nil {
		unlockSrc()
		return cleanupOnFailure(formatSessionLookupError(opts.SrcRef, err))
	}
	if srcSession.Status == sessionStatusArchived {
		unlockSrc()
		return cleanupOnFailure(archivedSessionError(srcSession))
	}
	if err := enforceChildReposTrustForSession(setupCtx, store, cfg, srcSession); err != nil {
		unlockSrc()
		return cleanupOnFailure(err)
	}

	resumeSrc, err := a.quiesceSessionContainer(setupCtx, cfg, store, srcSession)
	if err != nil {
		unlockSrc()
		return cleanupOnFailure(err)
	}
	var cloneErr error
	if lockErr := checkSessionWorkspaceActiveGitIndexLock(srcSession); lockErr != nil {
		cloneErr = lockErr
	} else {
		cloneErr = populateForkedWorkspace(srcSession, &newSession)
	}
	resumeErr := resumeSrc()
	if cloneErr != nil {
		unlockSrc()
		if resumeErr != nil {
			return cleanupOnFailure(errors.Join(cloneErr, resumeErr))
		}
		return cleanupOnFailure(cloneErr)
	}
	if resumeErr != nil {
		unlockSrc()
		return cleanupOnFailure(resumeErr)
	}

	srcSessionDir := sessionDirForRecord(stateRoot, srcSession)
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
	if strings.TrimSpace(srcSession.SourcePath) != "" {
		if err := saveSessionVerifiedProjectConfigWithMeta(newSessionRoot, projectCfg, rawProjectCfg, hasProjectCfg); err != nil {
			unlockSrc()
			return cleanupOnFailure(err)
		}
	}

	if err := store.updateSessionWorkspaceMetadata(setupCtx, newSession); err != nil {
		unlockSrc()
		return cleanupOnFailure(err)
	}
	unlockSrc()

	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(setupCtx, cfg, projectCfg, newSession, hostHome)
	if err != nil {
		return cleanupOnFailure(err)
	}
	containerStarted = true
	if err := rt.StartContainer(setupCtx, spec); err != nil {
		return cleanupOnFailure(wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err))
	}

	if err := a.runOnStartHooksWithRaw(setupCtx, cfg, store, rt, newSession, projectCfg, rawProjectCfg, hasProjectCfg); err != nil {
		return cleanupOnFailure(wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err))
	}

	newSession.Status = sessionStatusRunning
	newSession.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(setupCtx, newSession.ID, newSession.Status, newSession.UpdatedAt); err != nil {
		return cleanupOnFailure(err)
	}
	if _, err := store.appendEvent(setupCtx, newSession.ID, newSession.Name, eventSessionForked, map[string]any{
		"source_session_id":   srcSession.ID,
		"source_session_name": srcSession.Name,
		"runtime":             newSession.Runtime,
		"workspace_mode":      newSession.WorkspaceMode,
		"branch":              newSession.Branch,
	}); err != nil {
		return cleanupOnFailure(err)
	}
	ports := a.inspectSessionPublishedPorts(setupCtx, cfg, rt, newSession)
	unlockNew()
	stopSetupSignals()

	return a.finishForkSession(ctx, cfg, rt, srcSession, newSession, ports, detach, jsonOutput)
}

func (a *App) finishForkSession(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	srcSession sessionRecord,
	newSession sessionRecord,
	ports []publishedPort,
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

	return rt.Exec(execCtx, containerExecSpec{
		ContainerName: newSession.ContainerName,
		Workdir:       newSession.ContainerProjectPath,
		Env:           appendExecSSHEnv(cfg, rt, newSession, nil, relaySock),
		Command:       []string{newSession.Shell, "-l"},
		Interactive:   true,
		TTY:           isTerminalReader(a.stdin),
	}, a.stdin, a.out, a.errOut)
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
	branch := strings.TrimSpace(srcSession.Branch)
	if branch == "" {
		branch = defaultWorkBranch(opts.Name, newID)
	}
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
		Image:                srcSession.Image,
		Shell:                srcSession.Shell,
		Branch:               branch,
		BaseCommit:           srcSession.BaseCommit,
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

// populateForkedWorkspace CoW-clones SRC's entire self-contained private
// workspace directory into NEW's workspace without ever running host git on
// either session workspace, keeping branch names intact with zero conflicts.
func populateForkedWorkspace(srcSession sessionRecord, newSession *sessionRecord) error {
	srcInfo, err := os.Lstat(filepath.Clean(srcSession.RepoPath))
	if err != nil {
		return fmt.Errorf("stat source session workspace %s: %w", srcSession.RepoPath, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return fmt.Errorf("source session workspace %s is not a directory", srcSession.RepoPath)
	}

	if err := cloneTreeCoW(srcSession.RepoPath, newSession.RepoPath); err != nil {
		return fmt.Errorf("clone workspace from %s: %w", srcSession.Name, err)
	}
	canonicalWS := newSession.RepoPath
	if resolved, evalErr := evalSymlinksOrAbs(newSession.RepoPath); evalErr == nil {
		canonicalWS = resolved
	}

	srcRepos := sessionReposForSnapshot(srcSession)
	attached := make([]attachedRepo, 0, len(srcRepos))
	for _, srcRepo := range srcRepos {
		rel, relErr := resolveSnapshotWorktreeRel(srcSession.RepoPath, srcRepo.WorktreePath)
		if relErr != nil {
			return relErr
		}
		dstWT := canonicalWS
		if rel != "." {
			dstWT = filepath.Join(canonicalWS, filepath.FromSlash(rel))
		}
		repoBranch := strings.TrimSpace(srcRepo.Branch)
		if repoBranch == "" {
			repoBranch = newSession.Branch
		}
		attached = append(attached, attachedRepo{
			Name:         srcRepo.Name,
			SourcePath:   srcRepo.SourcePath,
			WorktreePath: dstWT,
			Branch:       repoBranch,
			BaseCommit:   srcRepo.BaseCommit,
		})
	}

	newSession.RepoPath = canonicalWS
	newSession.AttachedRepos = attached
	newSession.UpdatedAt = time.Now()
	return nil
}
