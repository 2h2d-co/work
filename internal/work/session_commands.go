package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

type sessionJSONOutput struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Runtime       string   `json:"runtime"`
	Host          string   `json:"host"`
	WorkspaceMode string   `json:"workspace_mode"`
	ContainerName string   `json:"container_name"`
	ContainerPath string   `json:"container_path"`
	ContainerHome string   `json:"container_home"`
	WorkspacePath string   `json:"workspace_path"`
	Branch        string   `json:"branch"`
	Image         string   `json:"image"`
	AttachedRepos []string `json:"attached_repos"`
	Status        string   `json:"status"`
}

type pruneReportItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
	Pruned bool   `json:"pruned"`
}

type pruneJSONOutput struct {
	DryRun      bool              `json:"dry_run"`
	Items       []pruneReportItem `json:"items"`
	PrunedSeeds []string          `json:"pruned_seeds,omitempty"`
}

func sessionToJSON(session sessionRecord, host string) sessionJSONOutput {
	if host == "" {
		host = "local"
	}
	repos := make([]string, 0, len(session.AttachedRepos))
	for _, repo := range session.AttachedRepos {
		repos = append(repos, repo.Name)
	}
	return sessionJSONOutput{
		ID:            session.ID,
		Name:          session.Name,
		Runtime:       session.Runtime,
		Host:          host,
		WorkspaceMode: session.WorkspaceMode,
		ContainerName: session.ContainerName,
		ContainerPath: session.ContainerProjectPath,
		ContainerHome: session.ContainerHome,
		WorkspacePath: session.RepoPath,
		Branch:        session.Branch,
		Image:         session.Image,
		AttachedRepos: repos,
		Status:        session.Status,
	}
}

func splitNameAndTrailingCommand(cmd *cobra.Command, args []string) (string, []string, error) {
	dash := cmd.ArgsLenAtDash()
	if dash == -1 {
		if len(args) != 1 {
			return "", nil, fmt.Errorf("expected exactly 1 positional argument before `--`, got %d", len(args))
		}
		return args[0], nil, nil
	}
	if dash != 1 {
		return "", nil, fmt.Errorf("expected exactly 1 positional argument before `--`, got %d", dash)
	}
	return args[0], args[dash:], nil
}

// resolveOnAliases expands workspace/host aliases from config.toml for `work on`.
// Supports both `--workspace <alias>` and `<workspace-alias>/<session-name>` shorthand.
func resolveOnAliases(
	cfg *Config,
	name string,
	workspacePath string,
	workspaceRoot bool,
	repos []string,
	runtimeFlag string,
	host string,
) (resolvedName, resolvedWorkspace string, resolvedWorkspaceRoot bool, resolvedRepos []string, resolvedRuntime, resolvedHost string, forwardAgent bool) {
	resolvedName = name
	resolvedWorkspace = workspacePath
	resolvedWorkspaceRoot = workspaceRoot
	resolvedRepos = repos
	resolvedRuntime = runtimeFlag
	resolvedHost = host

	var matchedWS WorkspaceAliasConfig
	var hasWS bool

	if cfg != nil {
		if resolvedWorkspace == "" {
			if slash := strings.IndexByte(resolvedName, '/'); slash > 0 && slash < len(resolvedName)-1 {
				alias := resolvedName[:slash]
				if ws, ok := cfg.ResolveWorkspaceAlias(alias); ok {
					resolvedName = resolvedName[slash+1:]
					matchedWS = ws
					hasWS = true
				}
			}
		} else if ws, ok := cfg.ResolveWorkspaceAlias(resolvedWorkspace); ok {
			matchedWS = ws
			hasWS = true
		}

		if hasWS {
			resolvedWorkspace = matchedWS.Path
			if !resolvedWorkspaceRoot && matchedWS.WorkspaceRoot {
				resolvedWorkspaceRoot = true
			}
			if len(resolvedRepos) == 0 && len(matchedWS.Repos) > 0 {
				resolvedRepos = append([]string(nil), matchedWS.Repos...)
			}
			if resolvedRuntime == "" && strings.TrimSpace(matchedWS.Runtime) != "" {
				resolvedRuntime = strings.TrimSpace(matchedWS.Runtime)
			}
			if resolvedHost == "" && strings.TrimSpace(matchedWS.Host) != "" {
				resolvedHost = strings.TrimSpace(matchedWS.Host)
			}
		}

		if isRemoteHost(resolvedHost) {
			sshTarget, fwd, hostRuntime := cfg.ResolveHostAlias(resolvedHost)
			resolvedHost = sshTarget
			forwardAgent = fwd
			if resolvedRuntime == "" && hostRuntime != "" {
				resolvedRuntime = hostRuntime
			}
		}
	}

	return resolvedName, resolvedWorkspace, resolvedWorkspaceRoot, resolvedRepos, resolvedRuntime, resolvedHost, forwardAgent
}

func (a *App) loadOptionalConfig() *Config {
	cfg, err := LoadConfig(a.configPath)
	if err != nil || !cfg.Exists {
		return nil
	}
	return cfg
}

func (a *App) newOnCommand() *cobra.Command {
	var workspacePath string
	var workspaceRoot bool
	var repos []string
	var branch string
	var mountPath string
	var runtimeFlag string
	var host string
	var copyEnv bool
	var noSeed bool
	var detach bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "on NAME [flags] [-- COMMAND [ARG...]]",
		Short: "Create and enter a new isolated work session",
		Long:  "Create a lazy worktree or whole-workspace session, start an isolated container at a canonical path, and enter an interactive shell (or run COMMAND). Supports configured workspace aliases (e.g. `work on 2h2d-co/fix-auth` or `--workspace 2h2d-co`) and remote SSH hosts (`--host`).",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, trailingCmd, err := splitNameAndTrailingCommand(cmd, args)
			if err != nil {
				return err
			}
			optionalCfg := a.loadOptionalConfig()
			rName, rWS, rWSRoot, rRepos, rRuntime, rHost, forwardAgent := resolveOnAliases(
				optionalCfg, name, workspacePath, workspaceRoot, repos, runtimeFlag, host,
			)
			if isRemoteHost(rHost) {
				remoteArgs := buildOnRemoteArgs(rName, rWS, rWSRoot, rRepos, branch, mountPath, rRuntime, copyEnv, noSeed, detach, jsonOutput, trailingCmd)
				interactive := !detach && !jsonOutput
				return a.dispatchRemoteWithOptions(cmd.Context(), rHost, interactive, forwardAgent, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			return a.runOnLocal(cmd.Context(), cfg, sessionCreateOptions{
				Name:               rName,
				WorkspacePath:      rWS,
				ForceWorkspaceRoot: rWSRoot,
				Repos:              rRepos,
				Branch:             branch,
				MountPath:          mountPath,
				RuntimeOverride:    rRuntime,
				CopyEnv:            copyEnv,
				NoSeed:             noSeed,
			}, detach, jsonOutput, trailingCmd)
		},
	}

	cmd.Flags().StringVar(&workspacePath, "workspace", "", "target repository, workspace directory, or configured workspace alias (defaults to current working directory)")
	cmd.Flags().BoolVar(&workspaceRoot, "workspace-root", false, "treat target directory as a whole workspace root even if inside a Git repository")
	cmd.Flags().StringSliceVar(&repos, "repos", nil, "comma-separated child repositories to lazily attach in whole-workspace mode")
	cmd.Flags().StringVar(&branch, "branch", "", "branch name to create or check out for linked worktrees")
	cmd.Flags().StringVar(&mountPath, "mount-path", "", "override canonical container mount path (default <canonical_root>/<name>)")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from source into the session workspace")
	cmd.Flags().BoolVar(&noSeed, "no-seed", false, "skip copy-on-write dependency seeding for attached repositories")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start container in the background without attaching a shell")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print session details as JSON (implies --detach unless a command is given)")
	return cmd
}

func buildOnRemoteArgs(name, workspacePath string, workspaceRoot bool, repos []string, branch, mountPath, runtimeFlag string, copyEnv, noSeed, detach, jsonOutput bool, trailingCmd []string) []string {
	args := []string{"on", name}
	if workspacePath != "" {
		args = append(args, "--workspace", workspacePath)
	}
	if workspaceRoot {
		args = append(args, "--workspace-root")
	}
	if len(repos) > 0 {
		args = append(args, "--repos", strings.Join(repos, ","))
	}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	if mountPath != "" {
		args = append(args, "--mount-path", mountPath)
	}
	if runtimeFlag != "" {
		args = append(args, "--runtime", runtimeFlag)
	}
	if copyEnv {
		args = append(args, "--copy-env")
	}
	if noSeed {
		args = append(args, "--no-seed")
	}
	if detach {
		args = append(args, "--detach")
	}
	if jsonOutput {
		args = append(args, "--json")
	}
	if len(trailingCmd) > 0 {
		args = append(args, "--")
		args = append(args, trailingCmd...)
	}
	return args
}

func (a *App) runOnLocal(ctx context.Context, cfg *Config, opts sessionCreateOptions, detach bool, jsonOutput bool, trailingCmd []string) error {
	target, err := detectWorkspaceTarget(ctx, opts.WorkspacePath, opts.ForceWorkspaceRoot)
	if err != nil {
		return err
	}
	projectCfg, _, err := loadProjectConfig(target.SourcePath)
	if err != nil {
		return err
	}

	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = store.close() }()

	if existing, found, err := store.findSessionByName(ctx, opts.Name); err != nil {
		return err
	} else if found {
		return fmt.Errorf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name)
	}

	runtimeRequested, image, shell, _, _, _, _ := resolveEffectiveContainerSettings(cfg, projectCfg, opts.RuntimeOverride)
	rt, err := a.resolveRuntime(ctx, runtimeRequested)
	if err != nil {
		return err
	}
	if err := rt.Available(ctx); err != nil {
		return err
	}
	if err := a.ensureImageReady(ctx, rt, cfg, image, target.SourcePath, projectCfg); err != nil {
		return err
	}
	imageID, _ := rt.ImageID(ctx, image)

	session, project, sessionRoot, err := materializeSessionWorkspace(ctx, cfg, projectCfg, target, opts, rt.Name(), image, shell)
	if err != nil {
		return err
	}

	if err := store.createSession(ctx, project, session); err != nil {
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return err
	}

	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, session, hostHome, imageID)
	if err != nil {
		_ = store.deleteSession(ctx, session.ID)
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return err
	}
	if err := rt.StartContainer(ctx, spec); err != nil {
		_ = store.deleteSession(ctx, session.ID)
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return err
	}

	if err := a.seedAttachedRepos(ctx, cfg, rt, session, session.AttachedRepos, opts.NoSeed); err != nil {
		_ = rt.Remove(ctx, session.ContainerName)
		_ = store.deleteSession(ctx, session.ID)
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return err
	}

	for _, initCmd := range projectCfg.effectiveInit() {
		trimmed := strings.TrimSpace(initCmd)
		if trimmed == "" {
			continue
		}
		if err := rt.Exec(ctx, containerExecSpec{
			ContainerName: session.ContainerName,
			Workdir:       session.ContainerProjectPath,
			Command:       []string{session.Shell, "-lc", trimmed},
		}, nil, a.errOut, a.errOut); err != nil {
			_ = rt.Remove(ctx, session.ContainerName)
			_ = store.deleteSession(ctx, session.ID)
			cleanupSessionArtifacts(ctx, session, sessionRoot)
			return fmt.Errorf("work.toml init command %q failed: %w", trimmed, err)
		}
	}

	session.Status = sessionStatusRunning
	session.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(ctx, session.ID, session.Status, session.UpdatedAt); err != nil {
		return err
	}

	if jsonOutput {
		return json.NewEncoder(a.out).Encode(sessionToJSON(session, "local"))
	}
	if detach {
		_, _ = fmt.Fprintf(a.out, "Created session %s (%s)\n", session.ID, session.Runtime)
		_, _ = fmt.Fprintf(a.out, "Workspace: %s\n", session.RepoPath)
		_, _ = fmt.Fprintf(a.out, "Container path: %s\n", session.ContainerProjectPath)
		return nil
	}

	execCmd := trailingCmd
	if len(execCmd) == 0 {
		execCmd = []string{session.Shell, "-l"}
	}
	interactive := true
	tty := isTerminalReader(a.stdin)
	return rt.Exec(ctx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       session.ContainerProjectPath,
		Command:       execCmd,
		Interactive:   interactive,
		TTY:           tty,
	}, a.stdin, a.out, a.errOut)
}

func cleanupSessionArtifacts(ctx context.Context, session sessionRecord, sessionRoot string) {
	for _, repo := range session.AttachedRepos {
		_ = removeLinkedWorktree(ctx, repo.SourcePath, repo.WorktreePath)
	}
	if sessionRoot != "" {
		_ = removeAllWithRetry(sessionRoot)
	}
}

func (a *App) newAttachCommand() *cobra.Command {
	var branch string
	var copyEnv bool
	var noSeed bool
	var noRestart bool
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "attach SESSION REPO...",
		Short: "Lazily attach child repository worktrees to an existing workspace session",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			repos := args[1:]
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"attach", sessionRef}
				remoteArgs = append(remoteArgs, repos...)
				if branch != "" {
					remoteArgs = append(remoteArgs, "--branch", branch)
				}
				if copyEnv {
					remoteArgs = append(remoteArgs, "--copy-env")
				}
				if noSeed {
					remoteArgs = append(remoteArgs, "--no-seed")
				}
				if noRestart {
					remoteArgs = append(remoteArgs, "--no-restart")
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			session, err := store.resolveSession(cmd.Context(), sessionRef)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}
			newlyAttached, err := attachReposToSession(cmd.Context(), &session, repos, branch, copyEnv)
			if err != nil {
				return err
			}
			session.UpdatedAt = time.Now()
			if err := store.updateSessionAttachedRepos(cmd.Context(), session.ID, session.AttachedRepos, session.UpdatedAt); err != nil {
				return err
			}

			if len(newlyAttached) > 0 && !noRestart {
				if err := a.refreshRunningContainerMountsIfNeeded(cmd.Context(), cfg, &session, newlyAttached); err != nil {
					return err
				}
			}

			if len(newlyAttached) > 0 && !noSeed && cfg.Container.AutoSeedEnabled() {
				rt, rtErr := a.resolveSessionRuntime(cmd.Context(), cfg, session, "")
				if rtErr == nil && rt.Available(cmd.Context()) == nil {
					if err := a.seedAttachedRepos(cmd.Context(), cfg, rt, session, newlyAttached, noSeed); err != nil {
						return err
					}
				} else if err := a.seedAttachedRepos(cmd.Context(), cfg, nil, session, newlyAttached, noSeed); err != nil {
					return err
				}
			}

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(sessionToJSON(session, "local"))
			}
			for _, repo := range newlyAttached {
				_, _ = fmt.Fprintf(a.out, "Attached %s (%s) -> %s\n", repo.Name, repo.Branch, repo.WorktreePath)
			}
			if len(newlyAttached) == 0 {
				_, _ = fmt.Fprintln(a.out, "Requested repositories are already attached.")
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&branch, "branch", "", "branch name for newly attached worktrees (defaults to session branch)")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from attached source repositories")
	cmd.Flags().BoolVar(&noSeed, "no-seed", false, "skip copy-on-write dependency seeding for newly attached repositories")
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "do not recreate a running container if a new .git mount is missing")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print updated session details as JSON")
	return cmd
}

func (a *App) refreshRunningContainerMountsIfNeeded(ctx context.Context, cfg *Config, session *sessionRecord, newlyAttached []attachedRepo) error {
	rt, err := a.resolveSessionRuntime(ctx, cfg, *session, "")
	if err != nil {
		return err
	}
	if availErr := rt.Available(ctx); availErr != nil {
		a.verbosef("runtime %s unavailable during attach refresh: %v", rt.Name(), availErr)
		return nil
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return err
	}
	if state == containerStateMissing {
		return nil
	}

	// Zero-restart fast path: if every newly attached repo's .git common dir is already
	// bind-mounted in the running container (e.g. pre-mounted at session start), keep
	// the running container and all its processes/agents alive untouched.
	needsRecreate := false
	for _, repo := range newlyAttached {
		if strings.TrimSpace(repo.GitDir) == "" {
			continue
		}
		mounted, mountErr := rt.HasMount(ctx, session.ContainerName, repo.GitDir)
		if mountErr != nil || !mounted {
			needsRecreate = true
			break
		}
	}
	if !needsRecreate {
		a.verbosef("all newly attached .git directories are already mounted in %s; skipping container restart", session.ContainerName)
		return nil
	}

	projectCfg, _, err := loadProjectConfig(session.SourcePath)
	if err != nil {
		return err
	}
	imageID, _ := rt.ImageID(ctx, session.Image)
	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, *session, hostHome, imageID)
	if err != nil {
		return err
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil {
		return err
	}
	if err := rt.StartContainer(ctx, spec); err != nil {
		return err
	}
	session.Status = sessionStatusRunning
	return nil
}

func (a *App) newResumeCommand() *cobra.Command {
	var runtimeFlag string
	var host string

	cmd := &cobra.Command{
		Use:   "resume SESSION [flags] [-- COMMAND [ARG...]]",
		Short: "Resume an existing work session",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef, trailingCmd, err := splitNameAndTrailingCommand(cmd, args)
			if err != nil {
				return err
			}
			if isRemoteHost(host) {
				sshTarget, forwardAgent, hostRuntime := a.loadOptionalConfig().ResolveHostAlias(host)
				effectiveRuntime := runtimeFlag
				if effectiveRuntime == "" {
					effectiveRuntime = hostRuntime
				}
				remoteArgs := []string{"resume", sessionRef}
				if effectiveRuntime != "" {
					remoteArgs = append(remoteArgs, "--runtime", effectiveRuntime)
				}
				if len(trailingCmd) > 0 {
					remoteArgs = append(remoteArgs, "--")
					remoteArgs = append(remoteArgs, trailingCmd...)
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, true, forwardAgent, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			session, err := store.resolveSession(cmd.Context(), sessionRef)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}
			rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, runtimeFlag)
			if err != nil {
				return err
			}

			execCmd := trailingCmd
			if len(execCmd) == 0 {
				execCmd = []string{session.Shell, "-l"}
			}
			return rt.Exec(cmd.Context(), containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       session.ContainerProjectPath,
				Command:       execCmd,
				Interactive:   true,
				TTY:           isTerminalReader(a.stdin),
			}, a.stdin, a.out, a.errOut)
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	return cmd
}

func (a *App) newStopCommand() *cobra.Command {
	var runtimeFlag string
	var host string

	cmd := &cobra.Command{
		Use:   "stop SESSION",
		Short: "Stop a running work session container without removing its workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, hostRuntime := a.loadOptionalConfig().ResolveHostAlias(host)
				effectiveRuntime := runtimeFlag
				if effectiveRuntime == "" {
					effectiveRuntime = hostRuntime
				}
				remoteArgs := []string{"stop", args[0]}
				if effectiveRuntime != "" {
					remoteArgs = append(remoteArgs, "--runtime", effectiveRuntime)
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			session, err := store.resolveSession(cmd.Context(), args[0])
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			rt, err := a.resolveSessionRuntime(cmd.Context(), cfg, session, runtimeFlag)
			if err != nil {
				return err
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return err
			}
			if err := rt.StopContainer(cmd.Context(), session.ContainerName); err != nil {
				return err
			}
			session.Status = sessionStatusStopped
			session.UpdatedAt = time.Now()
			if err := store.updateSessionStatus(cmd.Context(), session.ID, session.Status, session.UpdatedAt); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(a.out, "Stopped session %s\n", session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	return cmd
}

func (a *App) newExecCommand() *cobra.Command {
	var runtimeFlag string
	var workdir string
	var host string
	var tty bool

	cmd := &cobra.Command{
		Use:   "exec SESSION [flags] -- COMMAND [ARG...]",
		Short: "Run a command inside a work session container",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			execCmd := args[1:]
			if len(execCmd) == 0 {
				return errors.New("pass a command to execute")
			}
			if isRemoteHost(host) {
				sshTarget, forwardAgent, hostRuntime := a.loadOptionalConfig().ResolveHostAlias(host)
				effectiveRuntime := runtimeFlag
				if effectiveRuntime == "" {
					effectiveRuntime = hostRuntime
				}
				remoteArgs := []string{"exec", sessionRef}
				if effectiveRuntime != "" {
					remoteArgs = append(remoteArgs, "--runtime", effectiveRuntime)
				}
				if workdir != "" {
					remoteArgs = append(remoteArgs, "--workdir", workdir)
				}
				if tty {
					remoteArgs = append(remoteArgs, "--tty")
				}
				remoteArgs = append(remoteArgs, "--")
				remoteArgs = append(remoteArgs, execCmd...)
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, tty, forwardAgent, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			session, err := store.resolveSession(cmd.Context(), sessionRef)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}
			rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, runtimeFlag)
			if err != nil {
				return err
			}

			targetDir := session.ContainerProjectPath
			if strings.TrimSpace(workdir) != "" {
				targetDir = strings.TrimSpace(workdir)
			}
			useTTY := tty && isTerminalReader(a.stdin)
			var stdin io.Reader
			if tty {
				stdin = a.stdin
			}
			return rt.Exec(cmd.Context(), containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       targetDir,
				Command:       execCmd,
				Interactive:   tty,
				TTY:           useTTY,
			}, stdin, a.out, a.errOut)
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "override working directory inside the container")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a TTY and attach stdin")
	return cmd
}

func (a *App) newListCommand() *cobra.Command {
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List work sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"list"}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()
			sessions, err := store.listSessions(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOutput {
				items := make([]sessionJSONOutput, 0, len(sessions))
				for _, session := range sessions {
					items = append(items, sessionToJSON(session, "local"))
				}
				return json.NewEncoder(a.out).Encode(items)
			}
			if len(sessions) == 0 {
				return nil
			}
			writer := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(writer, "ID\tNAME\tRUNTIME\tMODE\tSTATUS\tBRANCH\tCONTAINER_PATH\tWORKSPACE")
			for _, session := range sessions {
				rtName := session.Runtime
				if rtName == "" {
					rtName = "-"
				}
				mode := session.WorkspaceMode
				if mode == "" {
					mode = "-"
				}
				_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					session.ID, session.Name, rtName, mode, session.Status, session.Branch, session.ContainerProjectPath, session.RepoPath)
			}
			return writer.Flush()
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newPathCommand() *cobra.Command {
	var host string

	cmd := &cobra.Command{
		Use:   "path SESSION",
		Short: "Print a work session path",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, []string{"path", args[0]})
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()
			session, err := store.resolveSession(cmd.Context(), args[0])
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			_, _ = fmt.Fprintln(a.out, session.RepoPath)
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	return cmd
}

func (a *App) newRemoveCommand() *cobra.Command {
	var runtimeFlag string
	var host string
	var force bool
	var deleteBranch bool

	cmd := &cobra.Command{
		Use:     "rm SESSION",
		Aliases: []string{"remove"},
		Short:   "Remove a work session",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, hostRuntime := a.loadOptionalConfig().ResolveHostAlias(host)
				effectiveRuntime := runtimeFlag
				if effectiveRuntime == "" {
					effectiveRuntime = hostRuntime
				}
				remoteArgs := []string{"rm", args[0]}
				if effectiveRuntime != "" {
					remoteArgs = append(remoteArgs, "--runtime", effectiveRuntime)
				}
				if force {
					remoteArgs = append(remoteArgs, "--force")
				}
				if deleteBranch {
					remoteArgs = append(remoteArgs, "--delete-branch")
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			session, err := store.resolveSession(cmd.Context(), args[0])
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}

			if err := a.removeSessionContainer(cmd.Context(), cfg, session, runtimeFlag, force); err != nil {
				return err
			}

			for _, repo := range session.AttachedRepos {
				if err := removeLinkedWorktree(cmd.Context(), repo.SourcePath, repo.WorktreePath); err != nil && !force {
					return fmt.Errorf("remove worktree %s: %w", repo.WorktreePath, err)
				}
				if deleteBranch {
					if err := deleteLocalGitBranch(cmd.Context(), repo.SourcePath, repo.Branch, force); err != nil && !force {
						return fmt.Errorf("delete branch %s in %s: %w", repo.Branch, repo.SourcePath, err)
					}
				}
			}

			stateRoot, err := cfg.StateRootPath()
			if err != nil {
				return err
			}
			sessionDir := filepath.Join(stateRoot, session.ProjectKey, session.ID)
			if err := removeAllWithRetry(sessionDir); err != nil && !force {
				return fmt.Errorf("remove session directory %s: %w", sessionDir, err)
			}
			if err := store.deleteSession(cmd.Context(), session.ID); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(a.out, "Removed session %s\n", session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "ignore container or worktree cleanup errors (and force-delete branches with --delete-branch)")
	cmd.Flags().BoolVar(&deleteBranch, "delete-branch", false, "delete local Git branches created for attached worktrees")
	return cmd
}

func (a *App) newPruneCommand() *cobra.Command {
	var host string
	var dryRun bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Clean up stale sessions whose workspace directory or container is missing",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"prune"}
				if dryRun {
					remoteArgs = append(remoteArgs, "--dry-run")
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			sessions, err := store.listSessions(cmd.Context())
			if err != nil {
				return err
			}
			stateRoot, err := cfg.StateRootPath()
			if err != nil {
				return err
			}

			items := make([]pruneReportItem, 0)
			for _, session := range sessions {
				reason := a.detectStaleSessionReason(cmd.Context(), cfg, session)
				if reason == "" {
					continue
				}
				item := pruneReportItem{
					ID:     session.ID,
					Name:   session.Name,
					Reason: reason,
					Pruned: !dryRun,
				}
				if !dryRun {
					_ = a.removeSessionContainer(cmd.Context(), cfg, session, "", true)
					for _, repo := range session.AttachedRepos {
						_ = removeLinkedWorktree(cmd.Context(), repo.SourcePath, repo.WorktreePath)
					}
					sessionDir := filepath.Join(stateRoot, session.ProjectKey, session.ID)
					_ = removeAllWithRetry(sessionDir)
					if delErr := store.deleteSession(cmd.Context(), session.ID); delErr != nil {
						return delErr
					}
				}
				items = append(items, item)
			}

			prunedSeeds := pruneAllSeeds(stateRoot, defaultSeedKeep, dryRun)

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(pruneJSONOutput{
					DryRun:      dryRun,
					Items:       items,
					PrunedSeeds: prunedSeeds,
				})
			}
			if len(items) == 0 && len(prunedSeeds) == 0 {
				_, _ = fmt.Fprintln(a.out, "No stale sessions or seeds found.")
				return nil
			}
			for _, item := range items {
				action := "Pruned"
				if dryRun {
					action = "Would prune"
				}
				_, _ = fmt.Fprintf(a.out, "%s %s (%s): %s\n", action, item.ID, item.Name, item.Reason)
			}
			for _, seedPath := range prunedSeeds {
				action := "Pruned seed"
				if dryRun {
					action = "Would prune seed"
				}
				_, _ = fmt.Fprintf(a.out, "%s %s\n", action, seedPath)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview stale sessions without deleting them")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) detectStaleSessionReason(ctx context.Context, cfg *Config, session sessionRecord) string {
	if _, err := os.Stat(session.RepoPath); errors.Is(err, os.ErrNotExist) {
		return "workspace directory missing"
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session, "")
	if err != nil {
		return ""
	}
	if err := rt.Available(ctx); err != nil {
		return ""
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return ""
	}
	if state == containerStateMissing {
		return "container missing"
	}
	return ""
}

func (a *App) removeSessionContainer(ctx context.Context, cfg *Config, session sessionRecord, runtimeOverride string, force bool) error {
	if strings.TrimSpace(session.ContainerName) == "" {
		return nil
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session, runtimeOverride)
	if err != nil {
		if force {
			return nil
		}
		return err
	}
	if availErr := rt.Available(ctx); availErr != nil {
		if force || session.Runtime == "" {
			return nil
		}
		return availErr
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil && !force {
		return err
	}
	return nil
}

func (a *App) ensureSessionContainerRunning(ctx context.Context, cfg *Config, store *stateStore, session *sessionRecord, runtimeOverride string) (containerRuntime, error) {
	rt, err := a.resolveSessionRuntime(ctx, cfg, *session, runtimeOverride)
	if err != nil {
		return nil, err
	}
	if err := rt.Available(ctx); err != nil {
		return nil, err
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return nil, err
	}
	switch state {
	case containerStateRunning:
		// Ready.
	case containerStateStopped:
		if err := rt.EnsureStarted(ctx, session.ContainerName); err != nil {
			return nil, err
		}
	default:
		projectCfg, _, err := loadProjectConfig(session.SourcePath)
		if err != nil {
			return nil, err
		}
		if err := a.ensureImageReady(ctx, rt, cfg, session.Image, session.SourcePath, projectCfg); err != nil {
			return nil, err
		}
		imageID, _ := rt.ImageID(ctx, session.Image)
		hostHome, _ := os.UserHomeDir()
		spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, *session, hostHome, imageID)
		if err != nil {
			return nil, err
		}
		if err := rt.StartContainer(ctx, spec); err != nil {
			return nil, err
		}
	}
	session.Status = sessionStatusRunning
	session.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(ctx, session.ID, session.Status, session.UpdatedAt); err != nil {
		return nil, err
	}
	return rt, nil
}

func (a *App) resolveSessionRuntime(ctx context.Context, cfg *Config, session sessionRecord, runtimeOverride string) (containerRuntime, error) {
	requested := strings.TrimSpace(runtimeOverride)
	if requested == "" {
		requested = strings.TrimSpace(session.Runtime)
	}
	if requested == "" {
		requested = cfg.Container.EffectiveRuntime()
	}
	return a.resolveRuntime(ctx, requested)
}

func (a *App) openConfiguredStateStore(cfg *Config) (*stateStore, error) {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	return openStateStore(stateRoot)
}

func formatSessionLookupError(ref string, err error) error {
	if errors.Is(err, errSessionNotFound) {
		return fmt.Errorf("session %q not found", ref)
	}
	return err
}
