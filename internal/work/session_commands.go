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

func (a *App) newOnCommand() *cobra.Command {
	var workspacePath string
	var workspaceRoot bool
	var repos []string
	var branch string
	var mountPath string
	var runtimeFlag string
	var host string
	var copyEnv bool
	var detach bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "on NAME [flags] [-- COMMAND [ARG...]]",
		Short: "Create and enter a new isolated work session",
		Long:  "Create a lazy worktree or whole-workspace session, start an isolated container at a canonical path, and enter an interactive shell (or run COMMAND). Use --detach --json for non-interactive automation.",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, trailingCmd, err := splitNameAndTrailingCommand(cmd, args)
			if err != nil {
				return err
			}
			if isRemoteHost(host) {
				remoteArgs := buildOnRemoteArgs(name, workspacePath, workspaceRoot, repos, branch, mountPath, runtimeFlag, copyEnv, detach, jsonOutput, trailingCmd)
				interactive := !detach && !jsonOutput
				return a.dispatchRemote(cmd.Context(), host, interactive, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			return a.runOnLocal(cmd.Context(), cfg, sessionCreateOptions{
				Name:               name,
				WorkspacePath:      workspacePath,
				ForceWorkspaceRoot: workspaceRoot,
				Repos:              repos,
				Branch:             branch,
				MountPath:          mountPath,
				RuntimeOverride:    runtimeFlag,
				CopyEnv:            copyEnv,
			}, detach, jsonOutput, trailingCmd)
		},
	}

	cmd.Flags().StringVar(&workspacePath, "workspace", "", "target repository or workspace directory (defaults to current working directory)")
	cmd.Flags().BoolVar(&workspaceRoot, "workspace-root", false, "treat target directory as a whole workspace root even if inside a Git repository")
	cmd.Flags().StringSliceVar(&repos, "repos", nil, "comma-separated child repositories to lazily attach in whole-workspace mode")
	cmd.Flags().StringVar(&branch, "branch", "", "branch name to create or check out for linked worktrees")
	cmd.Flags().StringVar(&mountPath, "mount-path", "", "override canonical container mount path (default <canonical_root>/<name>)")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from source into the session workspace")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start container in the background without attaching a shell")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print session details as JSON (implies --detach unless a command is given)")
	return cmd
}

func buildOnRemoteArgs(name, workspacePath string, workspaceRoot bool, repos []string, branch, mountPath, runtimeFlag string, copyEnv, detach, jsonOutput bool, trailingCmd []string) []string {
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
	runtimeRequested, image, shell, _, _, _, _ := resolveEffectiveContainerSettings(cfg, projectCfg, opts.RuntimeOverride)
	rt, err := a.resolveRuntime(ctx, runtimeRequested)
	if err != nil {
		return err
	}
	if err := rt.Available(ctx); err != nil {
		return err
	}
	if err := a.ensureImageReady(ctx, rt, image, target.SourcePath, projectCfg); err != nil {
		return err
	}

	session, project, sessionRoot, err := materializeSessionWorkspace(ctx, cfg, projectCfg, target, opts, rt.Name(), image, shell)
	if err != nil {
		return err
	}

	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return err
	}
	defer func() { _ = store.close() }()

	if err := store.createSession(ctx, project, session); err != nil {
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return err
	}

	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(cfg, projectCfg, session, hostHome)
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
		_ = os.RemoveAll(sessionRoot)
	}
}

func (a *App) newAttachCommand() *cobra.Command {
	var branch string
	var copyEnv bool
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
				remoteArgs := []string{"attach", sessionRef}
				remoteArgs = append(remoteArgs, repos...)
				if branch != "" {
					remoteArgs = append(remoteArgs, "--branch", branch)
				}
				if copyEnv {
					remoteArgs = append(remoteArgs, "--copy-env")
				}
				if noRestart {
					remoteArgs = append(remoteArgs, "--no-restart")
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				return a.dispatchRemote(cmd.Context(), host, false, remoteArgs)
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
				if err := a.refreshRunningContainerMounts(cmd.Context(), cfg, &session); err != nil {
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
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "do not recreate a running container to add the new .git mounts")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print updated session details as JSON")
	return cmd
}

func (a *App) refreshRunningContainerMounts(ctx context.Context, cfg *Config, session *sessionRecord) error {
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
	projectCfg, _, err := loadProjectConfig(session.SourcePath)
	if err != nil {
		return err
	}
	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(cfg, projectCfg, *session, hostHome)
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
				remoteArgs := []string{"resume", sessionRef}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
				}
				if len(trailingCmd) > 0 {
					remoteArgs = append(remoteArgs, "--")
					remoteArgs = append(remoteArgs, trailingCmd...)
				}
				return a.dispatchRemote(cmd.Context(), host, true, remoteArgs)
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
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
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
				remoteArgs := []string{"exec", sessionRef}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
				}
				if workdir != "" {
					remoteArgs = append(remoteArgs, "--workdir", workdir)
				}
				if tty {
					remoteArgs = append(remoteArgs, "--tty")
				}
				remoteArgs = append(remoteArgs, "--")
				remoteArgs = append(remoteArgs, execCmd...)
				return a.dispatchRemote(cmd.Context(), host, tty, remoteArgs)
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
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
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
				remoteArgs := []string{"list"}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				return a.dispatchRemote(cmd.Context(), host, false, remoteArgs)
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

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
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
				return a.dispatchRemote(cmd.Context(), host, false, []string{"path", args[0]})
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

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
	return cmd
}

func (a *App) newRemoveCommand() *cobra.Command {
	var runtimeFlag string
	var host string
	var force bool

	cmd := &cobra.Command{
		Use:     "rm SESSION",
		Aliases: []string{"remove"},
		Short:   "Remove a work session",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if isRemoteHost(host) {
				remoteArgs := []string{"rm", args[0]}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
				}
				if force {
					remoteArgs = append(remoteArgs, "--force")
				}
				return a.dispatchRemote(cmd.Context(), host, false, remoteArgs)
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
			}

			stateRoot, err := cfg.StateRootPath()
			if err != nil {
				return err
			}
			sessionDir := filepath.Join(stateRoot, session.ProjectKey, session.ID)
			if err := os.RemoveAll(sessionDir); err != nil && !force {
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
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "ignore container or worktree cleanup errors")
	return cmd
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
		if err := a.ensureImageReady(ctx, rt, session.Image, session.SourcePath, projectCfg); err != nil {
			return nil, err
		}
		hostHome, _ := os.UserHomeDir()
		spec, err := buildContainerStartSpec(cfg, projectCfg, *session, hostHome)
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
