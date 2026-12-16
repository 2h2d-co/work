package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	ifExistsError = "error"
	ifExistsReuse = "reuse"
)

type sessionJSONOutput struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Runtime       string            `json:"runtime"`
	Host          string            `json:"host"`
	WorkspaceMode string            `json:"workspace_mode"`
	ContainerName string            `json:"container_name"`
	ContainerPath string            `json:"container_path"`
	ContainerHome string            `json:"container_home"`
	WorkspacePath string            `json:"workspace_path"`
	Branch        string            `json:"branch"`
	BaseCommit    string            `json:"base_commit,omitempty"`
	Owner         string            `json:"owner,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Profile       string            `json:"profile,omitempty"`
	Offline       bool              `json:"offline,omitempty"`
	Image         string            `json:"image"`
	AttachedRepos []string          `json:"attached_repos"`
	Ports         []publishedPort   `json:"ports,omitempty"`
	Status        string            `json:"status"`
}

type pruneReportItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
	Pruned bool   `json:"pruned"`
}

type pruneJSONOutput struct {
	DryRun     bool              `json:"dry_run"`
	Items      []pruneReportItem `json:"items"`
	PrunedDeps []string          `json:"pruned_deps,omitempty"`
}

type purgeJSONOutput struct {
	Purged []string `json:"purged"`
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
		BaseCommit:    session.BaseCommit,
		Owner:         session.Owner,
		Labels:        maps.Clone(session.Labels),
		Profile:       session.Profile,
		Offline:       session.Offline,
		Image:         session.Image,
		AttachedRepos: repos,
		Status:        session.Status,
	}
}

func sessionsLockPath(stateRoot string) string {
	return filepath.Join(stateRoot, ".sessions.lock")
}

func sessionDirForRecord(stateRoot string, session sessionRecord) string {
	return filepath.Join(stateRoot, session.ProjectKey, session.ID)
}

func acquireSessionLockIfDirExists(stateRoot string, session sessionRecord) (func(), error) {
	dir := sessionDirForRecord(stateRoot, session)
	return acquireFileLockIfParentExists(filepath.Join(dir, ".session.lock"))
}

func acquireSessionLockNonBlockingIfDirExists(stateRoot string, session sessionRecord) (func(), bool, error) {
	dir := sessionDirForRecord(stateRoot, session)
	return acquireFileLockNonBlockingIfParentExists(filepath.Join(dir, ".session.lock"))
}

func parseLabelFlags(raw []string) (map[string]string, error) {
	labels := make(map[string]string, len(raw))
	for _, entry := range raw {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --label %q; expected KEY=VALUE", entry), nil)
		}
		key := strings.TrimSpace(entry[:eq])
		val := entry[eq+1:]
		if key == "" {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --label %q; label key must not be empty", entry), nil)
		}
		labels[key] = val
	}
	return labels, nil
}

func validateIfExistsPolicy(policy string) (string, error) {
	trimmed := strings.TrimSpace(policy)
	switch trimmed {
	case "", ifExistsError:
		return ifExistsError, nil
	case ifExistsReuse:
		return ifExistsReuse, nil
	default:
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("unsupported --if-exists policy %q; expected error or reuse", policy), nil)
	}
}

func resolveExecEnvFlags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	result := make([]string, 0, len(raw))
	for _, entry := range raw {
		if strings.TrimSpace(entry) == "" || strings.HasPrefix(entry, "=") {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --env %q; expected KEY=VALUE or KEY", entry), nil)
		}
		if eq := strings.IndexByte(entry, '='); eq > 0 {
			key := strings.TrimSpace(entry[:eq])
			if key == "" {
				return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --env %q; key must not be empty", entry), nil)
			}
			result = append(result, key+"="+entry[eq+1:])
			continue
		}
		key := strings.TrimSpace(entry)
		if val, ok := os.LookupEnv(key); ok {
			result = append(result, key+"="+val)
		}
	}
	return result, nil
}

func splitNameAndTrailingCommand(cmd *cobra.Command, args []string) (string, []string, error) {
	dash := cmd.ArgsLenAtDash()
	if dash == -1 {
		if len(args) != 1 {
			return "", nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("expected exactly 1 positional argument before `--`, got %d", len(args)), nil)
		}
		return args[0], nil, nil
	}
	if dash != 1 {
		return "", nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("expected exactly 1 positional argument before `--`, got %d", dash), nil)
	}
	return args[0], args[dash:], nil
}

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

func archivedSessionError(session sessionRecord) error {
	return newCLIError(
		ExitPolicyRefused,
		ErrCodePolicyRefused,
		fmt.Sprintf("session %q (%s) is archived; run `work restore %s` first", session.Name, session.ID, session.ID),
		nil,
	)
}

func (a *App) newOnCommand() *cobra.Command {
	var workspacePath string
	var workspaceRoot bool
	var repos []string
	var branch string
	var baseRef string
	var mountPath string
	var runtimeFlag string
	var copyEnv bool
	var noDeps bool
	var ifExists string
	var owner string
	var labelFlags []string
	var portFlags []string
	var profile string
	var offline bool
	var detach bool
	var plan bool
	var progressMode string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "on NAME [flags] [-- COMMAND [ARG...]]",
		Short: "Create and enter a new isolated work session",
		Long:  "Create a CoW-cloned private repository or whole-workspace session, start an isolated container at a canonical path, and enter an interactive shell (or run COMMAND). Supports configured workspace aliases (e.g. `work on 2h2d-co/fix-auth` or `--workspace 2h2d-co`) and remote SSH hosts (`--host`).",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedProgress, err := validateProgressMode(progressMode)
			if err != nil {
				return err
			}
			runErr := func() error {
				name, trailingCmd, err := splitNameAndTrailingCommand(cmd, args)
				if err != nil {
					return err
				}
				if detach && len(trailingCmd) > 0 {
					return newCLIError(
						ExitUsage,
						ErrCodeInvalidArgument,
						"--detach cannot be combined with a trailing command; omit --detach to run the command or run `work exec` after creating the session",
						nil,
					)
				}
				policy, err := validateIfExistsPolicy(ifExists)
				if err != nil {
					return err
				}
				labels, err := parseLabelFlags(labelFlags)
				if err != nil {
					return err
				}
				ports, err := parsePortFlags(portFlags)
				if err != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
				}

				optionalCfg := a.loadOptionalConfig()
				rName, rWS, rWSRoot, rRepos, rRuntime, _, _ := resolveOnAliases(
					optionalCfg, name, workspacePath, workspaceRoot, repos, runtimeFlag, "",
				)
				if err := validateSessionName(rName); err != nil {
					return err
				}
				if err := requireSupportedPlatform(); err != nil {
					return err
				}
				cfg, err := a.loadConfig()
				if err != nil {
					return err
				}
				workspaceExplicit := cmd.Flags().Changed("workspace") || (strings.TrimSpace(rWS) != "" && rWS != workspacePath)
				opts := sessionCreateOptions{
					Name:               rName,
					WorkspacePath:      rWS,
					ForceWorkspaceRoot: rWSRoot,
					Repos:              rRepos,
					Branch:             branch,
					BaseRef:            baseRef,
					MountPath:          mountPath,
					RuntimeOverride:    rRuntime,
					CopyEnv:            copyEnv,
					NoDeps:             noDeps,
					IfExists:           policy,
					Owner:              owner,
					Labels:             labels,
					Ports:              ports,
					Profile:            profile,
					Offline:            offline,
					WorkspaceExplicit:  workspaceExplicit,
					ProfileExplicit:    cmd.Flags().Changed("profile"),
					OfflineExplicit:    cmd.Flags().Changed("offline"),
				}
				if plan {
					return a.runOnPlanLocal(cmd.Context(), cfg, opts, jsonOutput)
				}
				return a.runOnLocal(cmd.Context(), cfg, opts, detach, jsonOutput, resolvedProgress, trailingCmd)
			}()
			if runErr != nil && !jsonOutput && resolvedProgress == progressModeJSON {
				return emitProgressTerminalError(a.errOut, runErr)
			}
			return runErr
		},
	}

	cmd.Flags().StringVar(&workspacePath, "workspace", "", "target repository, workspace directory, or configured workspace alias (defaults to current working directory)")
	cmd.Flags().BoolVar(&workspaceRoot, "workspace-root", false, "treat target directory as a whole workspace root even if inside a Git repository")
	cmd.Flags().StringSliceVar(&repos, "repos", nil, "comma-separated child repositories to lazily attach in whole-workspace mode")
	cmd.Flags().StringVar(&branch, "branch", "", "branch name to create or check out for session repositories")
	cmd.Flags().StringVar(&baseRef, "base", "", "Git ref or commit to start session repositories from (defaults to host HEAD)")
	cmd.Flags().StringVar(&mountPath, "mount-path", "", "override canonical container mount path (default <canonical_root>/<name>)")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from source into the session workspace")
	cmd.Flags().BoolVar(&noDeps, "no-deps", false, "skip copy-on-write dependency caching for attached repositories")
	cmd.Flags().StringVar(&ifExists, "if-exists", "", "behavior when a session with NAME already exists: error (default) or reuse")
	cmd.Flags().StringVar(&owner, "owner", "", "optional owner identifier stored on the session record")
	cmd.Flags().StringArrayVar(&labelFlags, "label", nil, "metadata label in KEY=VALUE form (may be repeated)")
	cmd.Flags().StringArrayVarP(&portFlags, "port", "p", nil, "publish container port on host loopback (PORT or NAME:PORT; may be repeated)")
	cmd.Flags().StringVar(&profile, "profile", "", "permission profile to apply (built-ins: trusted, restricted, review; or configured [profiles.<name>])")
	cmd.Flags().BoolVar(&offline, "offline", false, "disable container networking (forces --network none)")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start container in the background without attaching a shell")
	cmd.Flags().BoolVar(&plan, "plan", false, "preview session creation plan without creating workspaces, containers, or state records")
	cmd.Flags().StringVar(&progressMode, "progress", progressModeNone, "emit structured progress events to stderr: none (default) or json")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print session details as JSON (implies --detach unless a command is given)")
	return cmd
}

func (a *App) inspectSessionPublishedPorts(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
) []publishedPort {
	if rt == nil || strings.TrimSpace(session.ContainerName) == "" {
		return nil
	}
	live, err := rt.InspectPorts(ctx, session.ContainerName)
	if err != nil {
		a.verbosef("inspect ports for %s failed: %v", session.ContainerName, err)
		return nil
	}
	if len(live) == 0 {
		return nil
	}
	var specs []portSpec
	if cfg != nil {
		if stateRoot, rootErr := cfg.StateRootPath(); rootErr == nil {
			if loaded, loadErr := loadSessionPorts(sessionDirForRecord(stateRoot, session)); loadErr == nil {
				specs = loaded
			}
		}
	}
	return enrichPublishedPorts(live, specs)
}

func (a *App) printPublishedPorts(ports []publishedPort) {
	if len(ports) == 0 {
		return
	}
	_, _ = fmt.Fprintln(a.out, "Ports:")
	for _, p := range ports {
		label := fmt.Sprintf(":%d", p.ContainerPort)
		if p.Name != "" {
			label = fmt.Sprintf("%s (:%d)", p.Name, p.ContainerPort)
		}
		_, _ = fmt.Fprintf(a.out, "  %-20s -> %s:%d  %s\n", label, p.HostIP, p.HostPort, p.URL)
	}
}

func (a *App) finishOnSession(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	ports []publishedPort,
	reused bool,
	detach bool,
	jsonOutput bool,
	progress *progressEmitter,
	trailingCmd []string,
) error {
	if jsonOutput {
		if len(trailingCmd) > 0 {
			execCtx, stopExecSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
			defer stopExecSignals()
			relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
			defer stopRelay()
			cmdOut := a.errOut
			cmdErrOut := a.errOut
			if progress.Enabled() {
				// Keep stderr strictly valid NDJSON when --progress=json is active.
				cmdOut = io.Discard
				cmdErrOut = io.Discard
			}
			if err := rt.Exec(execCtx, containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       session.ContainerProjectPath,
				Env:           appendExecSSHEnv(cfg, rt, session, nil, relaySock),
				Command:       trailingCmd,
			}, nil, cmdOut, cmdErrOut); err != nil {
				return err
			}
			if store != nil {
				if refreshed, err := store.getSession(ctx, session.ID); err == nil {
					session = refreshed
				}
			}
		}
		out := sessionToJSON(session, "local")
		out.Ports = ports
		return json.NewEncoder(a.out).Encode(out)
	}
	if detach {
		verb := "Created"
		if reused {
			verb = "Reused"
		}
		_, _ = fmt.Fprintf(a.out, "%s session %s (%s)\n", verb, session.ID, session.Runtime)
		_, _ = fmt.Fprintf(a.out, "Workspace: %s\n", session.RepoPath)
		_, _ = fmt.Fprintf(a.out, "Container path: %s\n", session.ContainerProjectPath)
		a.printPublishedPorts(ports)
		return nil
	}

	execCtx, stopExecSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
	defer stopExecSignals()

	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	defer stopRelay()

	execCmd := trailingCmd
	if len(execCmd) == 0 {
		execCmd = []string{session.Shell, "-l"}
	}
	return rt.Exec(execCtx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       session.ContainerProjectPath,
		Env:           appendExecSSHEnv(cfg, rt, session, nil, relaySock),
		Command:       execCmd,
		Interactive:   true,
		TTY:           isTerminalReader(a.stdin),
	}, a.stdin, a.out, a.errOut)
}

func (a *App) withQuietErrOutIfProgress(progress *progressEmitter, fn func() error) error {
	if !progress.Enabled() {
		return fn()
	}
	orig := a.errOut
	a.errOut = io.Discard
	defer func() { a.errOut = orig }()
	return fn()
}

func hasHooksToRunOnCreate(ctx context.Context, projectCfg ProjectConfig, repos []attachedRepo) bool {
	if len(projectCfg.effectiveOnCreateHooks()) > 0 || len(projectCfg.effectiveOnStartHooks()) > 0 {
		return true
	}
	return hasOnAttachHooksForRepos(ctx, repos)
}

func hasOnAttachHooksForRepos(ctx context.Context, repos []attachedRepo) bool {
	for _, repo := range repos {
		if strings.TrimSpace(repo.SourcePath) == "" {
			continue
		}
		repoCfg, _, found, err := loadAttachedRepoProjectConfigWithRaw(ctx, repo)
		if err == nil && found && len(repoCfg.effectiveOnAttachHooks()) > 0 {
			return true
		}
	}
	return false
}

func validateReuseCompatibility(ctx context.Context, opts sessionCreateOptions, session sessionRecord) error {
	var mismatches []string

	var detectedMode string
	if strings.TrimSpace(opts.WorkspacePath) != "" || opts.WorkspaceExplicit {
		target, err := detectWorkspaceTarget(ctx, opts.WorkspacePath, opts.ForceWorkspaceRoot)
		if err != nil {
			return classifyWorkspaceTargetError(err)
		}
		detectedMode = target.Mode
		existingSource := strings.TrimSpace(session.SourcePath)
		if existingSource != "" {
			if canonicalExisting, evalErr := evalSymlinksOrAbs(existingSource); evalErr == nil {
				existingSource = canonicalExisting
			}
			if target.SourcePath != existingSource {
				mismatches = append(mismatches, fmt.Sprintf("workspace (existing %q, requested %q)", existingSource, target.SourcePath))
			}
		}
	} else if opts.ForceWorkspaceRoot {
		detectedMode = workspaceModeWorkspace
	}
	if detectedMode != "" {
		existingMode := strings.TrimSpace(session.WorkspaceMode)
		if existingMode != "" && detectedMode != existingMode {
			mismatches = append(mismatches, fmt.Sprintf("workspace mode (existing %q, requested %q)", existingMode, detectedMode))
		}
	}

	if reqMountPath := strings.TrimSpace(opts.MountPath); reqMountPath != "" {
		if err := validateContainerAbsPath("--mount-path", reqMountPath); err != nil {
			return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
		}
		cleanReq := path.Clean(reqMountPath)
		existingMount := strings.TrimSpace(session.ContainerProjectPath)
		if existingMount != "" && cleanReq != path.Clean(existingMount) {
			mismatches = append(mismatches, fmt.Sprintf("mount-path (existing %q, requested %q)", path.Clean(existingMount), cleanReq))
		}
	}

	if reqBranch := strings.TrimSpace(opts.Branch); reqBranch != "" {
		existingBranch := strings.TrimSpace(session.Branch)
		if existingBranch != "" && reqBranch != existingBranch {
			mismatches = append(mismatches, fmt.Sprintf("branch (existing %q, requested %q)", existingBranch, reqBranch))
		}
	}

	if reqBase := strings.TrimSpace(opts.BaseRef); reqBase != "" {
		existingBase := strings.TrimSpace(session.BaseCommit)
		if existingBase == "" && len(session.AttachedRepos) == 1 {
			existingBase = strings.TrimSpace(session.AttachedRepos[0].BaseCommit)
		}
		if existingBase != "" {
			resolvedReqBase := reqBase
			sourceRepo := strings.TrimSpace(session.SourcePath)
			if session.WorkspaceMode == workspaceModeWorktree && sourceRepo != "" {
				resolved, resolveErr := gitResolveCommit(ctx, sourceRepo, reqBase)
				if resolveErr != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, resolveErr)
				}
				resolvedReqBase = resolved
			} else if len(session.AttachedRepos) == 1 && strings.TrimSpace(session.AttachedRepos[0].SourcePath) != "" {
				resolved, resolveErr := gitResolveCommit(ctx, session.AttachedRepos[0].SourcePath, reqBase)
				if resolveErr != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, resolveErr)
				}
				resolvedReqBase = resolved
			}
			if resolvedReqBase != existingBase {
				mismatches = append(mismatches, fmt.Sprintf("base (existing %q, requested %q)", shortCommitSHA(existingBase), reqBase))
			}
		}
	}

	if strings.TrimSpace(opts.Profile) != "" || opts.ProfileExplicit {
		reqProfile := strings.TrimSpace(opts.Profile)
		if reqProfile == "" {
			reqProfile = profileTrusted
		}
		existingProfile := strings.TrimSpace(session.Profile)
		if existingProfile == "" {
			existingProfile = profileTrusted
		}
		if reqProfile != existingProfile {
			mismatches = append(mismatches, fmt.Sprintf("profile (existing %q, requested %q)", existingProfile, reqProfile))
		}
	}

	if opts.Offline || opts.OfflineExplicit {
		if opts.Offline != session.Offline {
			mismatches = append(mismatches, fmt.Sprintf("offline (existing %t, requested %t)", session.Offline, opts.Offline))
		}
	}

	if reqRuntime := strings.TrimSpace(opts.RuntimeOverride); reqRuntime != "" && reqRuntime != runtimeAuto {
		existingRuntime := strings.TrimSpace(session.Runtime)
		if existingRuntime != "" && reqRuntime != existingRuntime {
			mismatches = append(mismatches, fmt.Sprintf("runtime (existing %q, requested %q)", existingRuntime, reqRuntime))
		}
	}

	if len(mismatches) > 0 {
		return newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("cannot reuse session %q (%s): mismatched options: %s", session.Name, session.ID, strings.Join(mismatches, "; ")),
			nil,
		)
	}
	return nil
}

func (a *App) reuseExistingSession(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	existingID string,
	opts sessionCreateOptions,
	detach bool,
	jsonOutput bool,
	progress *progressEmitter,
	trailingCmd []string,
) error {
	buildOut := a.out
	if progress.Enabled() {
		buildOut = io.Discard
	} else if jsonOutput {
		buildOut = a.errOut
	}
	session, err := store.getSession(ctx, existingID)
	if err != nil {
		return err
	}
	unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
	if err != nil {
		return err
	}
	session, err = store.getSession(ctx, existingID)
	if err != nil {
		unlockSession()
		return err
	}
	if session.Status == sessionStatusArchived {
		unlockSession()
		return archivedSessionError(session)
	}
	if err := validateReuseCompatibility(ctx, opts, session); err != nil {
		unlockSession()
		return err
	}
	progress.Emit(progressPhaseContainerStart, progressStatusStarted, session.ContainerName)
	var rt containerRuntime
	err = a.withQuietErrOutIfProgress(progress, func() error {
		var ensureErr error
		rt, ensureErr = a.ensureSessionContainerRunning(ctx, cfg, store, &session, opts.RuntimeOverride, buildOut)
		return ensureErr
	})
	unlockSession()
	if err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return err
	}
	progress.Emit(progressPhaseContainerStart, progressStatusOK, session.ContainerName)
	ports := a.inspectSessionPublishedPorts(ctx, cfg, rt, session)
	progress.Emit(progressPhaseReady, progressStatusOK, session.ID)
	return a.finishOnSession(ctx, cfg, store, rt, session, ports, true, detach, jsonOutput, progress, trailingCmd)
}

type progressTerminalErrorEvent struct {
	TS       string `json:"ts"`
	Phase    string `json:"phase"`
	Status   string `json:"status"`
	Code     string `json:"code"`
	ExitCode int    `json:"exit_code"`
	Message  string `json:"message"`
}

// CommandRequestedProgressJSON reports whether --progress=json was requested on
// the executed command or in raw CLI arguments prior to any `--` separator.
func CommandRequestedProgressJSON(executed *cobra.Command, args []string) bool {
	if executed != nil {
		if flag := executed.Flags().Lookup("progress"); flag != nil && flag.Changed {
			return strings.EqualFold(strings.TrimSpace(flag.Value.String()), progressModeJSON)
		}
	}
	requested := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--progress" && i+1 < len(args) {
			i++
			requested = strings.EqualFold(strings.TrimSpace(args[i]), progressModeJSON)
			continue
		}
		if strings.HasPrefix(arg, "--progress=") {
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--progress="))
			requested = strings.EqualFold(val, progressModeJSON)
		}
	}
	return requested
}

// WriteProgressTerminalError writes a single structured NDJSON terminal error
// record to w when --progress=json is active without --json, returning
// ExitCodeForError(err).
func WriteProgressTerminalError(w io.Writer, err error) int {
	if err == nil {
		return ExitSuccess
	}
	exitCode := ExitCodeForError(err)
	if w == nil || IsAlreadyReportedError(err) {
		return exitCode
	}
	ev := progressTerminalErrorEvent{
		TS:       time.Now().UTC().Format(time.RFC3339Nano),
		Phase:    "error",
		Status:   progressStatusError,
		Code:     ErrorCodeForError(err),
		ExitCode: exitCode,
		Message:  err.Error(),
	}
	if payload, marshalErr := json.Marshal(ev); marshalErr == nil {
		_, _ = w.Write(append(payload, '\n'))
		return exitCode
	}
	_, _ = fmt.Fprintln(w, "Error:", err.Error())
	return exitCode
}

func emitProgressTerminalError(w io.Writer, err error) error {
	if err == nil || IsAlreadyReportedError(err) || w == nil {
		return err
	}
	WriteProgressTerminalError(w, err)
	return ReportedError{Err: err}
}

func appendRecoveryNoticesToError(err error, notices []string) error {
	if err == nil || len(notices) == 0 {
		return err
	}
	msg := fmt.Sprintf("%s (%s)", err.Error(), strings.Join(notices, "; "))
	return newCLIError(ExitCodeForError(err), ErrorCodeForError(err), msg, err)
}

func effectiveAttachBranch(branchOverride string, session sessionRecord) string {
	branch := strings.TrimSpace(branchOverride)
	if branch == "" {
		branch = strings.TrimSpace(session.Branch)
	}
	if branch == "" {
		branch = defaultWorkBranch(session.Name, session.ID)
	}
	return branch
}

func effectiveAttachConfigRef(ctx context.Context, sourceRepo string, branchOverride string, session sessionRecord) string {
	branch := effectiveAttachBranch(branchOverride, session)
	if branch != "" && gitBranchExists(ctx, sourceRepo, branch) {
		return "refs/heads/" + branch
	}
	return ""
}

func effectiveOnConfigRef(ctx context.Context, target workspaceTarget, opts sessionCreateOptions) string {
	trimmedBase := strings.TrimSpace(opts.BaseRef)
	if trimmedBase != "" || target.Mode != workspaceModeWorktree {
		return trimmedBase
	}
	trimmedBranch := strings.TrimSpace(opts.Branch)
	if trimmedBranch == "" {
		return ""
	}
	if gitBranchExists(ctx, target.SourcePath, trimmedBranch) {
		return "refs/heads/" + trimmedBranch
	}
	return ""
}

func (a *App) runOnLocal(ctx context.Context, cfg *Config, opts sessionCreateOptions, detach bool, jsonOutput bool, progressMode string, trailingCmd []string) error {
	setupCtx, stopSetupSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSetupSignals()

	progress := newProgressEmitter(progressMode, a.errOut)

	if _, err := resolveProfile(cfg, opts.Profile); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = store.close() }()

	if existing, found, err := store.findSessionByName(setupCtx, opts.Name); err != nil {
		return err
	} else if found {
		if opts.IfExists == ifExistsReuse {
			stopSetupSignals()
			return a.reuseExistingSession(ctx, cfg, store, stateRoot, existing.ID, opts, detach, jsonOutput, progress, trailingCmd)
		}
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to archive it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}

	target, err := detectWorkspaceTarget(setupCtx, opts.WorkspacePath, opts.ForceWorkspaceRoot)
	if err != nil {
		return classifyWorkspaceTargetError(err)
	}
	if target.Mode == workspaceModeWorktree {
		if err := validateBranchBaseConflict(setupCtx, target.SourcePath, opts.Branch, opts.BaseRef); err != nil {
			return err
		}
	}
	projectCfg, rawProjectCfg, hasProjectCfg, err := loadProjectConfigForTargetAndBaseWithRaw(setupCtx, target, effectiveOnConfigRef(setupCtx, target, opts))
	if err != nil {
		return err
	}
	if err := enforceProjectConfigTrustIfNeeded(setupCtx, store, cfg, target.SourcePath, projectCfg, rawProjectCfg); err != nil {
		return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
	}
	if target.Mode == workspaceModeWorkspace {
		selectedRepos, selErr := selectInitialWorkspaceRepos(target.SourcePath, opts.Repos)
		if selErr != nil {
			return classifyRepoPathError(selErr)
		}
		for _, relRepo := range selectedRepos {
			sourceRepo := filepath.Join(target.SourcePath, filepath.FromSlash(relRepo))
			if err := validateBranchBaseConflict(setupCtx, sourceRepo, opts.Branch, opts.BaseRef); err != nil {
				return err
			}
			childTarget := workspaceTarget{SourcePath: sourceRepo, Mode: workspaceModeWorktree}
			repoCfg, repoRaw, _, cfgErr := loadProjectConfigForTargetAndBaseWithRaw(setupCtx, childTarget, effectiveOnConfigRef(setupCtx, childTarget, opts))
			if cfgErr != nil {
				return cfgErr
			}
			if err := enforceChildRepoConfigTrustIfNeeded(setupCtx, store, cfg, sourceRepo, repoCfg, repoRaw); err != nil {
				return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
			}
		}
	}

	runtimeRequested, image, shell, _, _ := resolveEffectiveContainerSettings(cfg, projectCfg, opts.RuntimeOverride)
	rt, err := a.resolveRuntime(setupCtx, runtimeRequested)
	if err != nil {
		return classifyRuntimeResolveError(err)
	}
	if err := rt.Available(setupCtx); err != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}

	buildOut := a.out
	if progress.Enabled() {
		buildOut = io.Discard
	} else if jsonOutput {
		buildOut = a.errOut
	}
	progress.Emit(progressPhaseImageCheck, progressStatusStarted, image)
	needsBuild, containerfile, err := checkImageBuildNeeded(setupCtx, rt, image, target.SourcePath, projectCfg)
	if err != nil {
		progress.Emit(progressPhaseImageCheck, progressStatusError, err.Error())
		return err
	}
	progress.Emit(progressPhaseImageCheck, progressStatusOK, image)
	if !needsBuild {
		progress.Emit(progressPhaseImageBuild, progressStatusSkipped, "image ready")
	} else {
		progress.Emit(progressPhaseImageBuild, progressStatusStarted, image)
		a.verbosef("image %s not found locally; building with %s", image, rt.Name())
		var miseConfig string
		var miseExclude []string
		if cfg != nil {
			miseConfig = cfg.Container.MiseConfig
			miseExclude = cfg.Container.MiseExclude
		}
		buildErr := a.withQuietErrOutIfProgress(progress, func() error {
			if commitSHA, useCommit := resolveContainerfileBuildCommit(setupCtx, target.SourcePath, projectCfg.containerfileCommit, projectCfg); useCommit {
				return a.buildContainerImageForCommit(setupCtx, rt, image, target.SourcePath, commitSHA, projectCfg.Container.Containerfile, buildOut)
			}
			return a.buildContainerImage(setupCtx, rt, image, containerfile, miseConfig, miseExclude, buildOut)
		})
		if buildErr != nil {
			wrapped := wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, buildErr)
			progress.Emit(progressPhaseImageBuild, progressStatusError, wrapped.Error())
			return wrapped
		}
		progress.Emit(progressPhaseImageBuild, progressStatusOK, image)
	}

	cfgPorts, portErr := projectCfg.effectivePorts()
	if portErr != nil {
		wrapped := wrapCLIError(ExitUsage, ErrCodeConfigError, portErr)
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, wrapped.Error())
		return wrapped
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
		if opts.IfExists == ifExistsReuse {
			stopSetupSignals()
			return a.reuseExistingSession(ctx, cfg, store, stateRoot, existing.ID, opts, detach, jsonOutput, progress, trailingCmd)
		}
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to archive it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}

	session, project, sessionRoot, err := prepareSessionWorkspaceReservation(cfg, projectCfg, target, opts, rt.Name(), image, shell)
	if err != nil {
		unlockSessions()
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return classifyRepoPathError(err)
	}

	unlockSession, lockErr := acquireFileLock(filepath.Join(sessionRoot, ".session.lock"))
	if lockErr != nil {
		unlockSessions()
		cleanupSessionArtifacts(setupCtx, session, sessionRoot)
		cleanupSessionSSHRelayDir(stateRoot, session)
		return lockErr
	}

	if err := store.createSession(setupCtx, project, session); err != nil {
		unlockSession()
		unlockSessions()
		cleanupSessionArtifacts(setupCtx, session, sessionRoot)
		cleanupSessionSSHRelayDir(stateRoot, session)
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return err
	}
	unlockSessions()

	containerStarted := false
	cleanupOnFailure := func(cause error) error {
		cleanCtx, cancel := newRollbackContext(setupCtx)
		defer cancel()
		if containerStarted {
			_ = rt.Remove(cleanCtx, session.ContainerName)
		}
		_ = store.deleteSession(cleanCtx, session.ID)
		unlockSession()
		cleanupSessionArtifacts(cleanCtx, session, sessionRoot)
		cleanupSessionSSHRelayDir(stateRoot, session)
		return cause
	}

	progress.Emit(progressPhaseWorkspaceCreate, progressStatusStarted, target.Mode)
	hydrateDeps := func(stageCtx context.Context, stagedRepoPath string, repo attachedRepo) error {
		return a.withQuietErrOutIfProgress(progress, func() error {
			return a.hydrateRepoDepsInStage(stageCtx, cfg, store, rt, session, stagedRepoPath, repo, opts.NoDeps)
		})
	}
	verifyRepoConfig := func(sourceRepo string, pcfg ProjectConfig, raw []byte, _ bool) error {
		return enforceChildRepoConfigTrustIfNeeded(setupCtx, store, cfg, sourceRepo, pcfg, raw)
	}
	if err := populateSessionWorkspaceWithVerify(setupCtx, projectCfg, target, opts, &session, verifyRepoConfig, hydrateDeps); err != nil {
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return cleanupOnFailure(classifyRepoPathError(err))
	}

	mergedPorts := mergePortSpecs(opts.Ports, cfgPorts)
	if err := saveSessionPorts(sessionRoot, mergedPorts); err != nil {
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}
	if err := saveSessionVerifiedProjectConfigWithMeta(sessionRoot, projectCfg, rawProjectCfg, hasProjectCfg); err != nil {
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}

	if err := store.updateSessionWorkspaceMetadata(setupCtx, session); err != nil {
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}
	progress.Emit(progressPhaseWorkspaceCreate, progressStatusOK, fmt.Sprintf("%d repo(s)", len(session.AttachedRepos)))

	if _, blockedEnv := projectCfg.effectiveEnvPassthrough(cfg.Container.EnvPassthrough); len(blockedEnv) > 0 {
		a.verbosef("ignoring work.toml env_passthrough keys not allowlisted in config.toml: %s", strings.Join(blockedEnv, ", "))
	}

	progress.Emit(progressPhaseContainerStart, progressStatusStarted, session.ContainerName)
	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(setupCtx, cfg, projectCfg, session, hostHome)
	if err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}
	containerStarted = true
	if err := rt.StartContainer(setupCtx, spec); err != nil {
		wrapped := wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
		progress.Emit(progressPhaseContainerStart, progressStatusError, wrapped.Error())
		return cleanupOnFailure(wrapped)
	}
	progress.Emit(progressPhaseContainerStart, progressStatusOK, session.ContainerName)

	if !hasHooksToRunOnCreate(setupCtx, projectCfg, session.AttachedRepos) {
		progress.Emit(progressPhaseHooks, progressStatusSkipped, "no hooks configured")
	} else {
		progress.Emit(progressPhaseHooks, progressStatusStarted, "running lifecycle hooks")
		hookErr := a.withQuietErrOutIfProgress(progress, func() error {
			if err := a.runOnCreateHooksWithRaw(setupCtx, cfg, store, rt, session, projectCfg, rawProjectCfg, hasProjectCfg); err != nil {
				return err
			}
			if err := a.runOnAttachHooks(setupCtx, cfg, store, rt, session, session.AttachedRepos); err != nil {
				return err
			}
			return a.runOnStartHooksWithRaw(setupCtx, cfg, store, rt, session, projectCfg, rawProjectCfg, hasProjectCfg)
		})
		if hookErr != nil {
			wrapped := wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, hookErr)
			progress.Emit(progressPhaseHooks, progressStatusError, wrapped.Error())
			return cleanupOnFailure(wrapped)
		}
		progress.Emit(progressPhaseHooks, progressStatusOK, "completed")
	}

	session.Status = sessionStatusRunning
	session.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(setupCtx, session.ID, session.Status, session.UpdatedAt); err != nil {
		return cleanupOnFailure(err)
	}
	if _, err := store.appendEvent(setupCtx, session.ID, session.Name, eventSessionCreated, map[string]any{
		"runtime":        session.Runtime,
		"workspace_mode": session.WorkspaceMode,
		"branch":         session.Branch,
	}); err != nil {
		return cleanupOnFailure(err)
	}
	ports := a.inspectSessionPublishedPorts(setupCtx, cfg, rt, session)
	unlockSession()
	stopSetupSignals()
	progress.Emit(progressPhaseReady, progressStatusOK, session.ID)

	return a.finishOnSession(ctx, cfg, store, rt, session, ports, false, detach, jsonOutput, progress, trailingCmd)
}

func cleanupSessionArtifacts(ctx context.Context, session sessionRecord, sessionRoot string) {
	cleanCtx, cancel := newRollbackContext(ctx)
	defer cancel()
	for i := len(session.AttachedRepos) - 1; i >= 0; i-- {
		rollbackAttachedRepo(cleanCtx, session, session.AttachedRepos[i])
	}
	if sessionRoot != "" {
		_ = removeAllWithRetry(sessionRoot)
	}
}

func sanitizeQuarantineName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return "repo"
	}
	return res
}

// quarantineFailedAttachedRepo moves a repository that was already published
// into a live container workspace aside into <sessionDir>/.failed-attach-<repo>-<ts>
// instead of deleting it, preserving any writes performed by a running container.
// Uses FD-pinned O_NOFOLLOW directory descriptors and unix.Renameat so a running
// container cannot swap an intermediate workspace directory into a symlink
// escaping into host-private session directories (e.g. ../manifest).
func quarantineFailedAttachedRepo(sessionDir string, session sessionRecord, repo attachedRepo) (string, error) {
	if strings.TrimSpace(repo.WorktreePath) == "" || strings.TrimSpace(session.RepoPath) == "" {
		return "", nil
	}
	canonicalSessionDir, err := validateRealDirRoot(sessionDir)
	if err != nil {
		return "", err
	}
	canonicalWS, rel, err := resolveSessionWorktreeRel(session.RepoPath, repo.WorktreePath)
	if errors.Is(err, os.ErrNotExist) || rel == "." {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	wsDirName := filepath.Base(filepath.Clean(session.RepoPath))
	if err := validateRootEntryName(wsDirName); err != nil {
		return "", err
	}
	if canonicalWS != filepath.Join(canonicalSessionDir, wsDirName) {
		return "", fmt.Errorf("session workspace %s is outside session directory %s", session.RepoPath, canonicalSessionDir)
	}

	relSlash := path.Clean(filepath.ToSlash(rel))
	if relSlash == "" || relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "/") || strings.HasPrefix(relSlash, "../") {
		return "", fmt.Errorf("invalid attached repository relative path %q", rel)
	}
	parentRelInWS := path.Dir(relSlash)
	leafName := path.Base(relSlash)
	if err := validateRootEntryName(leafName); err != nil {
		return "", err
	}

	sessionFD, err := openNoFollowDirFD(canonicalSessionDir)
	if err != nil {
		return "", fmt.Errorf("open session directory: %w", err)
	}
	defer func() { _ = unix.Close(sessionFD) }()

	parentRelFromSession := wsDirName
	if parentRelInWS != "" && parentRelInWS != "." {
		parentRelFromSession = path.Join(wsDirName, parentRelInWS)
	}
	srcParentFD, err := openRealSubpathDirFD(canonicalSessionDir, parentRelFromSession, false, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open workspace parent directory %q: %w", parentRelFromSession, err)
	}
	defer func() { _ = unix.Close(srcParentFD) }()

	var st unix.Stat_t
	if statErr := unix.Fstatat(srcParentFD, leafName, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(statErr, unix.ENOENT) {
		return "", nil
	} else if statErr != nil {
		return "", fmt.Errorf("inspect attached repository %q: %w", relSlash, statErr)
	}
	if (st.Mode & unix.S_IFMT) == unix.S_IFLNK {
		return "", fmt.Errorf("refuse to quarantine symlink %q", relSlash)
	}

	dstName := fmt.Sprintf(".failed-attach-%s-%d", sanitizeQuarantineName(repo.Name), time.Now().UnixNano())
	if err := unix.Renameat(srcParentFD, leafName, sessionFD, dstName); err != nil {
		return "", err
	}
	return filepath.Join(canonicalSessionDir, dstName), nil
}

func (a *App) newAttachCommand() *cobra.Command {
	var branch string
	var copyEnv bool
	var noDeps bool
	var plan bool
	var progressMode string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "attach SESSION REPO...",
		Short: "Attach child repositories to an existing workspace session with zero container restart",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			repos := args[1:]
			resolvedProgress, err := validateProgressMode(progressMode)
			if err != nil {
				return err
			}

			runErr := func() error {
				if err := requireSupportedPlatform(); err != nil {
					return err
				}
				cfg, err := a.loadConfig()
				if err != nil {
					return err
				}
				if plan {
					return a.runAttachPlanLocal(cmd.Context(), cfg, sessionRef, repos, branch, noDeps, jsonOutput)
				}
				progress := newProgressEmitter(resolvedProgress, a.errOut)

				attachCtx, stopAttachSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
				defer stopAttachSignals()

				stateRoot, err := cfg.StateRootPath()
				if err != nil {
					return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
				}
				store, err := a.openConfiguredStateStore(cfg)
				if err != nil {
					return err
				}
				defer func() { _ = store.close() }()

				session, err := store.resolveSession(attachCtx, sessionRef)
				if err != nil {
					return formatSessionLookupError(sessionRef, err)
				}

				unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
				if err != nil {
					return err
				}
				defer unlockSession()

				session, err = store.getSession(attachCtx, session.ID)
				if err != nil {
					return formatSessionLookupError(sessionRef, err)
				}
				if session.Status == sessionStatusArchived {
					return archivedSessionError(session)
				}

				toAttach, _, err := planAttachRepos(session, repos)
				if err != nil {
					return err
				}

				for _, relRepo := range toAttach {
					sourceRepo := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
					childTarget := workspaceTarget{SourcePath: sourceRepo, Mode: workspaceModeWorktree}
					configRef := effectiveAttachConfigRef(attachCtx, sourceRepo, branch, session)
					if configRef == "" {
						if headSHA, headErr := gitResolveCommit(attachCtx, sourceRepo, "HEAD"); headErr == nil {
							if lsOut, _, lsErr := runGitCapture(attachCtx, sourceRepo, "ls-tree", headSHA, "--", "work.toml"); lsErr == nil && strings.TrimSpace(lsOut) != "" {
								configRef = headSHA
							}
						}
					}
					repoCfg, repoRaw, _, cfgErr := loadProjectConfigForTargetAndBaseWithRaw(attachCtx, childTarget, configRef)
					if cfgErr != nil {
						return cfgErr
					}
					if err := enforceChildRepoConfigTrustIfNeeded(attachCtx, store, cfg, sourceRepo, repoCfg, repoRaw); err != nil {
						return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
					}
				}

				type attachContainerLiveness int
				const (
					attachContainerUnknown attachContainerLiveness = iota
					attachContainerStopped
					attachContainerLive
				)

				var attachRT containerRuntime
				containerLiveness := attachContainerStopped
				if strings.TrimSpace(session.ContainerName) != "" {
					containerLiveness = attachContainerUnknown
				}
				if len(toAttach) > 0 && strings.TrimSpace(session.ContainerName) != "" {
					if rt, rtErr := a.resolveSessionRuntime(attachCtx, cfg, session, ""); rtErr == nil && rt.Available(attachCtx) == nil {
						attachRT = rt
						if state, stateErr := attachRT.InspectState(attachCtx, session.ContainerName); stateErr == nil {
							if state == containerStateRunning || state == containerStatePaused {
								containerLiveness = attachContainerLive
							} else {
								containerLiveness = attachContainerStopped
							}
						} else {
							containerLiveness = attachContainerUnknown
						}
					} else {
						containerLiveness = attachContainerUnknown
					}
				}

				sessionDir := sessionDirForRecord(stateRoot, session)
				origAttachedRepos := slices.Clone(session.AttachedRepos)
				var newlyAttached []attachedRepo
				rollbackNewlyAttached := func(refreshManifest bool, preservePublished bool) []string {
					cleanCtx, cancel := newRollbackContext(attachCtx)
					defer cancel()
					var notices []string
					for i := len(newlyAttached) - 1; i >= 0; i-- {
						repo := newlyAttached[i]
						if preservePublished {
							if recoveryPath, qErr := quarantineFailedAttachedRepo(sessionDir, session, repo); qErr == nil && recoveryPath != "" {
								msg := fmt.Sprintf("moved failed attach %s aside for recovery: %s", repo.Name, recoveryPath)
								switch {
								case progress.Enabled():
									progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, msg)
								case jsonOutput:
									notices = append(notices, msg)
								default:
									_, _ = fmt.Fprintf(a.errOut, "warning: %s\n", msg)
								}
								continue
							} else if qErr != nil {
								msg := fmt.Sprintf("could not move failed attach %s aside (%v); leaving in place at %s", repo.Name, qErr, repo.WorktreePath)
								switch {
								case progress.Enabled():
									progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, msg)
								case jsonOutput:
									notices = append(notices, msg)
								default:
									_, _ = fmt.Fprintf(a.errOut, "warning: %s\n", msg)
								}
								continue
							}
						}
						rollbackAttachedRepo(cleanCtx, session, repo)
					}
					session.AttachedRepos = slices.Clone(origAttachedRepos)
					if refreshManifest {
						_, _ = writeSessionManifest(stateRoot, cfg, session)
					}
					return notices
				}

				if len(toAttach) == 0 {
					progress.Emit(progressPhaseWorkspaceCreate, progressStatusSkipped, "already attached")
				} else {
					progress.Emit(progressPhaseWorkspaceCreate, progressStatusStarted, strings.Join(toAttach, ","))
					hydrateDeps := func(stageCtx context.Context, stagedRepoPath string, repo attachedRepo) error {
						return a.withQuietErrOutIfProgress(progress, func() error {
							return a.hydrateRepoDepsInStage(stageCtx, cfg, store, attachRT, session, stagedRepoPath, repo, noDeps)
						})
					}
					verifyRepoConfig := func(sourceRepo string, pcfg ProjectConfig, raw []byte, _ bool) error {
						return enforceChildRepoConfigTrustIfNeeded(attachCtx, store, cfg, sourceRepo, pcfg, raw)
					}
					newlyAttached, err = attachReposToSessionWithVerify(attachCtx, &session, toAttach, branch, copyEnv, verifyRepoConfig, hydrateDeps)
					if err != nil {
						notices := rollbackNewlyAttached(false, containerLiveness != attachContainerStopped)
						classified := appendRecoveryNoticesToError(classifyRepoPathError(err), notices)
						progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, classified.Error())
						return classified
					}
					progress.Emit(progressPhaseWorkspaceCreate, progressStatusOK, fmt.Sprintf("%d repo(s)", len(newlyAttached)))
				}

				if len(newlyAttached) > 0 {
					containerRunning := false
					if attachRT != nil {
						if state, stateErr := attachRT.InspectState(attachCtx, session.ContainerName); stateErr == nil {
							switch state {
							case containerStateRunning:
								containerRunning = true
								containerLiveness = attachContainerLive
							case containerStatePaused:
								containerLiveness = attachContainerLive
							default:
								containerLiveness = attachContainerStopped
							}
						} else {
							containerLiveness = attachContainerUnknown
						}
					}

					if hasOnAttachHooksForRepos(attachCtx, newlyAttached) {
						if !containerRunning {
							buildOut := a.out
							if progress.Enabled() {
								buildOut = io.Discard
							} else if jsonOutput {
								buildOut = a.errOut
							}
							var startedRT containerRuntime
							startErr := a.withQuietErrOutIfProgress(progress, func() error {
								var ensureErr error
								startedRT, ensureErr = a.ensureSessionContainerRunning(attachCtx, cfg, store, &session, "", buildOut)
								return ensureErr
							})
							if startErr != nil {
								notices := rollbackNewlyAttached(true, containerLiveness != attachContainerStopped)
								wrapped := appendRecoveryNoticesToError(wrapCLIError(
									ExitRuntimeUnavailable,
									ErrCodeRuntimeUnavailable,
									fmt.Errorf("cannot run on_attach hooks while session container is stopped: %w", startErr),
								), notices)
								progress.Emit(progressPhaseHooks, progressStatusError, wrapped.Error())
								return wrapped
							}
							attachRT = startedRT
							containerLiveness = attachContainerLive
						}

						progress.Emit(progressPhaseHooks, progressStatusStarted, "running attach hooks")
						hookErr := a.withQuietErrOutIfProgress(progress, func() error {
							return a.runOnAttachHooks(attachCtx, cfg, store, attachRT, session, newlyAttached)
						})
						if hookErr != nil {
							notices := rollbackNewlyAttached(true, true)
							wrapped := appendRecoveryNoticesToError(wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, hookErr), notices)
							progress.Emit(progressPhaseHooks, progressStatusError, wrapped.Error())
							return wrapped
						}
						progress.Emit(progressPhaseHooks, progressStatusOK, "completed")
					} else {
						progress.Emit(progressPhaseHooks, progressStatusSkipped, "no hooks configured")
					}

					session.UpdatedAt = time.Now()
					if err := store.updateSessionAttachedRepos(attachCtx, session.ID, session.AttachedRepos, session.UpdatedAt); err != nil {
						notices := rollbackNewlyAttached(true, containerLiveness != attachContainerStopped)
						return appendRecoveryNoticesToError(err, notices)
					}
					if _, err := writeSessionManifest(stateRoot, cfg, session); err != nil {
						cleanCtx, cancel := newRollbackContext(attachCtx)
						_ = store.updateSessionAttachedRepos(cleanCtx, session.ID, origAttachedRepos, time.Now())
						cancel()
						notices := rollbackNewlyAttached(true, containerLiveness != attachContainerStopped)
						return appendRecoveryNoticesToError(err, notices)
					}
					for _, repo := range newlyAttached {
						if _, err := store.appendEvent(attachCtx, session.ID, session.Name, eventRepoAttached, map[string]any{
							"repo":        repo.Name,
							"branch":      repo.Branch,
							"base_commit": repo.BaseCommit,
						}); err != nil {
							return err
						}
					}
				} else {
					progress.Emit(progressPhaseHooks, progressStatusSkipped, "no new repos")
				}

				progress.Emit(progressPhaseReady, progressStatusOK, session.ID)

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
			}()
			if runErr != nil && !jsonOutput && resolvedProgress == progressModeJSON {
				return emitProgressTerminalError(a.errOut, runErr)
			}
			return runErr
		},
	}

	cmd.Flags().StringVar(&branch, "branch", "", "branch name for newly attached repositories (defaults to session branch)")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from attached source repositories")
	cmd.Flags().BoolVar(&noDeps, "no-deps", false, "skip copy-on-write dependency caching for newly attached repositories")
	cmd.Flags().BoolVar(&plan, "plan", false, "preview attach plan without creating repositories or mutating state")
	cmd.Flags().StringVar(&progressMode, "progress", progressModeNone, "emit structured progress events to stderr: none (default) or json")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print updated session details as JSON")
	return cmd
}

func (a *App) newResumeCommand() *cobra.Command {
	var runtimeFlag string

	cmd := &cobra.Command{
		Use:   "resume SESSION [flags] [-- COMMAND [ARG...]]",
		Short: "Resume an existing work session",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef, trailingCmd, err := splitNameAndTrailingCommand(cmd, args)
			if err != nil {
				return err
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			stateRoot, err := cfg.StateRootPath()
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
			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			session, err = store.getSession(cmd.Context(), session.ID)
			if err != nil {
				unlockSession()
				return formatSessionLookupError(sessionRef, err)
			}
			if session.Status == sessionStatusArchived {
				unlockSession()
				return archivedSessionError(session)
			}
			rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, runtimeFlag, a.out)
			unlockSession()
			if err != nil {
				return err
			}
			if _, err := store.appendEvent(cmd.Context(), session.ID, session.Name, eventSessionResumed, map[string]any{
				"runtime": session.Runtime,
			}); err != nil {
				return err
			}

			execCtx, stopExecSignals := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGHUP)
			defer stopExecSignals()

			relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
			defer stopRelay()

			execCmd := trailingCmd
			if len(execCmd) == 0 {
				execCmd = []string{session.Shell, "-l"}
			}
			return rt.Exec(execCtx, containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       session.ContainerProjectPath,
				Env:           appendExecSSHEnv(cfg, rt, session, nil, relaySock),
				Command:       execCmd,
				Interactive:   true,
				TTY:           isTerminalReader(a.stdin),
			}, a.stdin, a.out, a.errOut)
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	return cmd
}

func (a *App) newStopCommand() *cobra.Command {
	var runtimeFlag string

	cmd := &cobra.Command{
		Use:   "stop SESSION",
		Short: "Stop a running work session container without removing its workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			stateRoot, err := cfg.StateRootPath()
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
			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			defer unlockSession()

			session, err = store.getSession(cmd.Context(), session.ID)
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			if session.Status == sessionStatusArchived {
				return archivedSessionError(session)
			}

			rt, err := a.resolveSessionRuntime(cmd.Context(), cfg, session, runtimeFlag)
			if err != nil {
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			// Stateless 2-state container lifecycle: stop removes the container cleanly;
			// the next resume/exec creates a fresh container from buildContainerStartSpec.
			if err := rt.Remove(cmd.Context(), session.ContainerName); err != nil {
				return err
			}
			removeExecActiveMarker(sessionDirForRecord(stateRoot, session))
			session.Status = sessionStatusStopped
			session.UpdatedAt = time.Now()
			if err := store.updateSessionStatus(cmd.Context(), session.ID, session.Status, session.UpdatedAt); err != nil {
				return err
			}
			if _, err := store.appendEvent(cmd.Context(), session.ID, session.Name, eventSessionStopped, map[string]any{
				"runtime": session.Runtime,
			}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(a.out, "Stopped session %s\n", session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	return cmd
}

type execStatusMessage struct {
	Kind            string `json:"kind"`
	CommandExitCode *int   `json:"command_exit_code,omitempty"`
	WorkExitCode    int    `json:"work_exit_code"`
	ErrorCode       string `json:"error_code,omitempty"`
	Message         string `json:"message,omitempty"`
}

func buildExecStatusMessage(ranCommand bool, err error) execStatusMessage {
	if ranCommand {
		code := ExitSuccess
		if err != nil {
			code = ExitCodeForError(err)
		}
		return execStatusMessage{
			Kind:            "command",
			CommandExitCode: &code,
			WorkExitCode:    ExitSuccess,
		}
	}
	var message string
	if err != nil {
		message = err.Error()
	}
	return execStatusMessage{
		Kind:         "work_error",
		WorkExitCode: ExitCodeForError(err),
		ErrorCode:    ErrorCodeForError(err),
		Message:      message,
	}
}

func writeRawExecStatusFD(fd int, msg execStatusMessage) error {
	payload, marshalErr := json.Marshal(msg)
	if marshalErr != nil {
		return marshalErr
	}
	payload = append(payload, '\n')
	for len(payload) > 0 {
		n, writeErr := syscall.Write(fd, payload)
		if errors.Is(writeErr, syscall.EINTR) {
			continue
		}
		if writeErr != nil {
			return writeErr
		}
		payload = payload[n:]
	}
	return nil
}

func writeExecStatusFD(fd int, ranCommand bool, err error) error {
	return writeRawExecStatusFD(fd, buildExecStatusMessage(ranCommand, err))
}

func writeExecStatusFile(filePath string, ranCommand bool, err error) error {
	payload, marshalErr := json.Marshal(buildExecStatusMessage(ranCommand, err))
	if marshalErr != nil {
		return marshalErr
	}
	payload = append(payload, '\n')
	return atomicWritePrivateFile(filepath.Clean(filePath), payload)
}

func validateAndPrepareStatusFD(fd int) error {
	if fd <= 0 {
		return nil
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		return newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("invalid --status-fd %d: %v", fd, err),
			err,
		)
	}
	if fd > 2 {
		unix.CloseOnExec(fd)
	}
	return nil
}

func (a *App) newExecCommand() *cobra.Command {
	var runtimeFlag string
	var workdir string
	var envFlags []string
	var stdinFlag bool
	var tty bool
	var leaseOwner string
	var killOnExit bool
	var cancelOnStdinEOF bool
	var statusFD int
	var remoteStatusFile string

	cmd := &cobra.Command{
		Use:   "exec SESSION [flags] -- COMMAND [ARG...]",
		Short: "Run a command inside a work session container",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if statusFD < 0 {
				err := newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --status-fd %d: must be >= 0", statusFD), nil)
				if strings.TrimSpace(remoteStatusFile) != "" {
					_ = writeExecStatusFile(remoteStatusFile, false, err)
				}
				return err
			}
			if err := validateAndPrepareStatusFD(statusFD); err != nil {
				if strings.TrimSpace(remoteStatusFile) != "" {
					_ = writeExecStatusFile(remoteStatusFile, false, err)
				}
				return err
			}

			var ranCommand bool
			var err error
			if len(args) < 2 {
				err = newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("requires at least 2 arg(s), only received %d", len(args)), nil)
			} else {
				ranCommand, err = a.runExecCommand(cmd, args, execCommandOptions{
					RuntimeFlag:      runtimeFlag,
					Workdir:          workdir,
					EnvFlags:         envFlags,
					StdinFlag:        stdinFlag,
					TTY:              tty,
					LeaseOwner:       leaseOwner,
					KillOnExit:       killOnExit,
					CancelOnStdinEOF: cancelOnStdinEOF,
				})
			}
			if statusFD > 0 {
				if writeErr := writeExecStatusFD(statusFD, ranCommand, err); writeErr != nil {
					if err == nil {
						err = newCLIError(ExitInternal, ErrCodeInternal, fmt.Sprintf("write --status-fd %d: %v", statusFD, writeErr), writeErr)
					} else {
						a.verbosef("write --status-fd %d failed: %v", statusFD, writeErr)
					}
				}
			}
			if strings.TrimSpace(remoteStatusFile) != "" {
				if writeErr := writeExecStatusFile(remoteStatusFile, ranCommand, err); writeErr != nil {
					a.verbosef("write --remote-status-file %s failed: %v", remoteStatusFile, writeErr)
				}
			}
			return err
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "override working directory inside the container")
	cmd.Flags().StringArrayVarP(&envFlags, "env", "e", nil, "set environment variable inside container (KEY=VAL or KEY); may be repeated")
	cmd.Flags().BoolVarP(&stdinFlag, "stdin", "i", false, "keep stdin open and attach stdin without requiring a TTY")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a TTY and attach stdin")
	cmd.Flags().StringVar(&leaseOwner, "lease", "", "acquire exclusive non-blocking exec lease for OWNER while command runs")
	cmd.Flags().BoolVar(&killOnExit, "kill-on-exit", false, "destroy the stateless container on exit so no background processes survive (defaults to true on cancellation when --lease is set)")
	cmd.Flags().BoolVar(&cancelOnStdinEOF, "cancel-on-stdin-eof", false, "cancel non-interactive exec when stdin reaches EOF")
	_ = cmd.Flags().MarkHidden("cancel-on-stdin-eof")
	cmd.Flags().IntVar(&statusFD, "status-fd", 0, "write structured JSON exit-status object to file descriptor N (0 disables)")
	cmd.Flags().StringVar(&remoteStatusFile, "remote-status-file", "", "write structured JSON exit-status object to a private file path")
	_ = cmd.Flags().MarkHidden("remote-status-file")
	return cmd
}

type execCommandOptions struct {
	RuntimeFlag      string
	Workdir          string
	EnvFlags         []string
	StdinFlag        bool
	TTY              bool
	LeaseOwner       string
	KillOnExit       bool
	CancelOnStdinEOF bool
}

func (a *App) runExecCommand(cmd *cobra.Command, args []string, opts execCommandOptions) (bool, error) {
	sessionRef := args[0]
	execCmd := args[1:]
	if len(execCmd) == 0 {
		return false, newCLIError(ExitUsage, ErrCodeInvalidArgument, "pass a command to execute", nil)
	}
	cleanLeaseOwner := strings.TrimSpace(opts.LeaseOwner)
	if cmd.Flags().Changed("lease") && cleanLeaseOwner == "" {
		return false, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--lease owner must not be empty", nil)
	}
	explicitKillOnExit := opts.KillOnExit
	effectiveKillOnExit := opts.KillOnExit
	if !cmd.Flags().Changed("kill-on-exit") && cleanLeaseOwner != "" {
		effectiveKillOnExit = true
	}
	resolvedEnv, err := resolveExecEnvFlags(opts.EnvFlags)
	if err != nil {
		return false, err
	}
	if err := requireSupportedPlatform(); err != nil {
		return false, err
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return false, err
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return false, err
	}
	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		return false, err
	}
	defer func() { _ = store.close() }()

	session, err := store.resolveSession(cmd.Context(), sessionRef)
	if err != nil {
		return false, formatSessionLookupError(sessionRef, err)
	}

	unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
	if err != nil {
		return false, err
	}
	session, err = store.getSession(cmd.Context(), session.ID)
	if err != nil {
		unlockSession()
		return false, formatSessionLookupError(sessionRef, err)
	}
	if session.Status == sessionStatusArchived {
		unlockSession()
		return false, archivedSessionError(session)
	}

	sessionDir := sessionDirForRecord(stateRoot, session)
	sessionLabel := strings.TrimSpace(session.Name)
	if sessionLabel == "" {
		sessionLabel = session.ID
	}
	needsExecLock := cleanLeaseOwner != "" || effectiveKillOnExit
	lockOwner := cleanLeaseOwner
	if lockOwner == "" && needsExecLock {
		lockOwner = fmt.Sprintf("kill-on-exit:%d", os.Getpid())
	}
	if needsExecLock {
		lease, leaseErr := acquireExecLease(sessionDir, sessionLabel, lockOwner)
		if leaseErr != nil {
			unlockSession()
			return false, leaseErr
		}
		defer lease.Release()

		// If a previous leased/kill-on-exit exec crashed or was SIGKILL'd, remove the
		// stateless container first so zero leftover background processes survive
		// (preserving any replacement container with a distinct instance ID).
		if recErr := a.recoverInterruptedExecContainer(cmd.Context(), cfg, session, sessionDir, opts.RuntimeFlag); recErr != nil {
			unlockSession()
			return false, recErr
		}
	}

	rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, opts.RuntimeFlag, a.errOut)
	var execInstanceID string
	if err == nil && effectiveKillOnExit {
		if id, supported, idErr := inspectContainerInstanceID(cmd.Context(), rt, session.ContainerName); supported {
			if idErr == nil {
				execInstanceID = id
			} else {
				a.verbosef("inspect container instance id for %s before exec failed: %v", session.ContainerName, idErr)
			}
		}
		err = writeExecActiveMarkerWithInstance(sessionDir, lockOwner, execInstanceID)
	}
	unlockSession()
	if err != nil {
		return false, err
	}

	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	defer stopRelay()

	targetDir := session.ContainerProjectPath
	if strings.TrimSpace(opts.Workdir) != "" {
		targetDir = strings.TrimSpace(opts.Workdir)
	}
	interactive := opts.StdinFlag || opts.TTY
	useTTY := opts.TTY && isTerminalReader(a.stdin)
	var stdin io.Reader
	if interactive {
		stdin = a.stdin
	}

	sigCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSignals()
	execCtx, cancelExec := context.WithCancel(sigCtx)
	defer cancelExec()

	if opts.CancelOnStdinEOF && !interactive && a.stdin != nil {
		go func(r io.Reader) {
			buf := make([]byte, 64)
			for {
				_, readErr := r.Read(buf)
				if readErr != nil {
					cancelExec()
					return
				}
			}
		}(a.stdin)
	}

	execErr := rt.Exec(execCtx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       targetDir,
		Env:           appendExecSSHEnv(cfg, rt, session, resolvedEnv, relaySock),
		Command:       execCmd,
		Interactive:   interactive,
		TTY:           useTTY,
	}, stdin, a.out, a.errOut)

	var teardownErr error
	shouldTeardown := explicitKillOnExit || (effectiveKillOnExit && execCtx.Err() != nil)
	if shouldTeardown {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), execKillCleanupTimeout)
		unlockCleanup, lockErr := acquireSessionLockIfDirExists(stateRoot, session)
		if lockErr != nil {
			a.verbosef("lock session %s for container teardown failed; retaining %s: %v", session.ID, execActiveFileName, lockErr)
			teardownErr = wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("lock session for container teardown after exec exit: %w", lockErr))
		} else {
			skipRemove := false
			containerReplaced := false
			if execInstanceID != "" {
				if currentID, supported, idErr := inspectContainerInstanceID(cleanupCtx, rt, session.ContainerName); supported {
					switch {
					case idErr != nil:
						a.verbosef("inspect container instance id for %s during teardown failed; retaining %s: %v", session.ContainerName, execActiveFileName, idErr)
						teardownErr = wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("inspect container %s before teardown after exec exit: %w", session.ContainerName, idErr))
						skipRemove = true
					case currentID == "":
						// Original container is already gone.
						skipRemove = true
					case currentID != execInstanceID:
						// Container was replaced by a different instance; do not remove it.
						a.verbosef("container %s was replaced during exec (was %s, now %s); skipping teardown remove", session.ContainerName, execInstanceID, currentID)
						skipRemove = true
						containerReplaced = true
					}
				}
			}
			if !skipRemove {
				if rmErr := rt.Remove(cleanupCtx, session.ContainerName); rmErr != nil {
					a.verbosef("cleanup remove of container %s after exec exit failed; retaining %s: %v", session.ContainerName, execActiveFileName, rmErr)
					teardownErr = wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("remove container %s after exec exit: %w", session.ContainerName, rmErr))
				}
			}
			if teardownErr == nil {
				removeExecActiveMarker(sessionDir)
				if !containerReplaced {
					if current, getErr := store.getSession(cleanupCtx, session.ID); getErr == nil && current.Status != sessionStatusArchived {
						_ = store.updateSessionStatus(cleanupCtx, session.ID, sessionStatusStopped, time.Now())
					}
				}
			}
			unlockCleanup()
		}
		cancel()
	} else if effectiveKillOnExit {
		removeExecActiveMarker(sessionDir)
	}

	if teardownErr != nil {
		return false, teardownErr
	}

	if execErr == nil {
		return true, nil
	}
	var exitErr ExitError
	if _, isCLI := extractCLIError(execErr); !isCLI && errors.As(execErr, &exitErr) && exitErr.Code > 0 {
		return true, execErr
	}
	return false, execErr
}

func (a *App) newListCommand() *cobra.Command {
	var allHosts bool
	var includeArchived bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List work sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if allHosts {
				return a.runAllHostsList(cmd.Context(), includeArchived, jsonOutput)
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
			sessions, err := store.listSessions(cmd.Context(), includeArchived)
			if err != nil {
				return err
			}
			sessions = a.reconcileSessionsLiveStatus(cmd.Context(), cfg, sessions)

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

	cmd.Flags().BoolVar(&allHosts, "all-hosts", false, "query local and all configured remote hosts in parallel")
	cmd.Flags().BoolVar(&includeArchived, "archived", false, "include archived sessions in the listing")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newPathCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "path SESSION",
		Short: "Print a work session path",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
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

	return cmd
}

// purgeSessionHoldingSessionLock removes the session's container, deletes its
// SQLite row + appends session.purged in a single transaction while holding
// .session.lock -> .sessions.lock, releases both locks, and only then removes
// the session directory and SSH relay directory. Because the SQLite row is
// deleted before .session.lock is released, concurrent waiters reload
// errSessionNotFound immediately.
func (a *App) purgeSessionHoldingSessionLock(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	runtimeOverride string,
	reason string,
	releaseSessionLock func(),
) error {
	if err := a.removeSessionContainer(ctx, cfg, session, runtimeOverride); err != nil {
		return err
	}

	unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if reason != "" {
		payload["reason"] = reason
	}
	delErr := store.deleteSessionWithEvent(ctx, session.ID, session.Name, eventSessionPurged, payload)
	unlockSessions()
	if delErr != nil {
		return delErr
	}

	// Release .session.lock AFTER the SQLite row is gone and BEFORE removing
	// the directory containing .session.lock.
	releaseSessionLock()

	sessionDir := sessionDirForRecord(stateRoot, session)
	if err := removeAllWithRetry(sessionDir); err != nil {
		return fmt.Errorf("remove session directory %s: %w", sessionDir, err)
	}
	cleanupSessionSSHRelayDir(stateRoot, session)
	return nil
}

func (a *App) newRemoveCommand() *cobra.Command {
	var runtimeFlag string
	var purge bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "rm SESSION",
		Aliases: []string{"remove"},
		Short:   "Archive a work session (reversibly frees its name; pass --purge to delete permanently)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			stateRoot, err := cfg.StateRootPath()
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

			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			sessionLocked := true
			releaseSessionLock := func() {
				if sessionLocked {
					unlockSession()
					sessionLocked = false
				}
			}
			defer releaseSessionLock()

			session, err = store.getSession(cmd.Context(), session.ID)
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}

			if purge {
				if err := a.purgeSessionHoldingSessionLock(cmd.Context(), cfg, store, stateRoot, session, runtimeFlag, "rm_purge", releaseSessionLock); err != nil {
					if errors.Is(err, errSessionNotFound) {
						return formatSessionLookupError(args[0], err)
					}
					return err
				}
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(purgeJSONOutput{Purged: []string{session.ID}})
				}
				_, _ = fmt.Fprintf(a.out, "Purged session %s\n", session.ID)
				return nil
			}

			if session.Status == sessionStatusArchived {
				return newCLIError(
					ExitPolicyRefused,
					ErrCodePolicyRefused,
					fmt.Sprintf("session %q (%s) is already archived; run `work purge %s` to delete permanently or `work restore %s` to restore", session.Name, session.ID, session.ID, session.ID),
					nil,
				)
			}

			if err := a.removeSessionContainer(cmd.Context(), cfg, session, runtimeFlag); err != nil {
				return err
			}

			now := time.Now()
			if err := store.archiveSessionWithEvent(cmd.Context(), session.ID, session.Name, now); err != nil {
				if errors.Is(err, errSessionNotFound) {
					return formatSessionLookupError(args[0], err)
				}
				return err
			}
			session.Status = sessionStatusArchived
			session.UpdatedAt = now
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(sessionToJSON(session, "local"))
			}
			_, _ = fmt.Fprintf(a.out, "Archived session %s (%s); run `work restore %s` to restore or `work purge %s` to delete permanently\n", session.ID, session.Name, session.ID, session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().BoolVar(&purge, "purge", false, "permanently delete the session workspace, home, and state record immediately")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newRestoreCommand() *cobra.Command {
	var newName string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "restore SESSION",
		Short: "Restore an archived work session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("name") {
				if err := validateSessionName(newName); err != nil {
					return err
				}
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			stateRoot, err := cfg.StateRootPath()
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

			// Enforce strict lock order: .session.lock BEFORE .sessions.lock.
			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			defer unlockSession()

			session, err = store.getSession(cmd.Context(), session.ID)
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			if session.Status != sessionStatusArchived {
				return newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("session %q (%s) is not archived (status: %s)", session.Name, session.ID, session.Status),
					nil,
				)
			}
			if info, statErr := os.Stat(session.RepoPath); statErr != nil || !info.IsDir() {
				return newCLIError(
					ExitPolicyRefused,
					ErrCodePolicyRefused,
					fmt.Sprintf("cannot restore session %q (%s): workspace directory %s is missing; run `work purge %s` to clean it up", session.Name, session.ID, session.RepoPath, session.ID),
					statErr,
				)
			}

			unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
			if err != nil {
				return err
			}
			restored, restoreErr := store.restoreSessionWithEvent(cmd.Context(), session.ID, newName, time.Now())
			unlockSessions()
			if restoreErr != nil {
				if errors.Is(restoreErr, errSessionNotFound) {
					return formatSessionLookupError(args[0], restoreErr)
				}
				return restoreErr
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(sessionToJSON(restored, "local"))
			}
			_, _ = fmt.Fprintf(a.out, "Restored session %s (%s)\n", restored.ID, restored.Name)
			return nil
		},
	}

	cmd.Flags().StringVar(&newName, "name", "", "override session name when restoring (required if original name is already in use)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) purgeArchivedSessionByID(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	reason string,
	skipIfNotArchivedOrMissing bool,
) (bool, error) {
	unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
	if err != nil {
		return false, err
	}
	sessionLocked := true
	releaseSessionLock := func() {
		if sessionLocked {
			unlockSession()
			sessionLocked = false
		}
	}
	defer releaseSessionLock()

	current, err := store.getSession(ctx, session.ID)
	if errors.Is(err, errSessionNotFound) {
		if skipIfNotArchivedOrMissing {
			return false, nil
		}
		return false, err
	}
	if err != nil {
		return false, err
	}
	if current.Status != sessionStatusArchived {
		if skipIfNotArchivedOrMissing {
			return false, nil
		}
		return false, newCLIError(
			ExitPolicyRefused,
			ErrCodePolicyRefused,
			fmt.Sprintf("session %q (%s) is not archived (status: %s); run `work rm %s` first or `work rm --purge %s`", current.Name, current.ID, current.Status, current.Name, current.Name),
			nil,
		)
	}
	if err := a.purgeSessionHoldingSessionLock(ctx, cfg, store, stateRoot, current, "", reason, releaseSessionLock); err != nil {
		if errors.Is(err, errSessionNotFound) && skipIfNotArchivedOrMissing {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (a *App) newPurgeCommand() *cobra.Command {
	var allArchived bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "purge [SESSION]",
		Short: "Permanently delete archived work session(s) from disk and state",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if allArchived && len(args) > 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--all-archived cannot be combined with a SESSION argument", nil)
			}
			if !allArchived && len(args) == 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "pass a SESSION ID or --all-archived", nil)
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			stateRoot, err := cfg.StateRootPath()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			purgedIDs := make([]string, 0)
			if allArchived {
				sessions, err := store.listSessions(cmd.Context(), true)
				if err != nil {
					return err
				}
				for _, session := range sessions {
					if session.Status != sessionStatusArchived {
						continue
					}
					purged, purgeErr := a.purgeArchivedSessionByID(cmd.Context(), cfg, store, stateRoot, session, "purge_all_archived", true)
					if purgeErr != nil {
						return purgeErr
					}
					if purged {
						purgedIDs = append(purgedIDs, session.ID)
					}
				}
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(purgeJSONOutput{Purged: purgedIDs})
				}
				if len(purgedIDs) == 0 {
					_, _ = fmt.Fprintln(a.out, "No archived sessions to purge.")
					return nil
				}
				for _, id := range purgedIDs {
					_, _ = fmt.Fprintf(a.out, "Purged session %s\n", id)
				}
				return nil
			}

			session, err := store.resolveSession(cmd.Context(), args[0])
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			if _, err := a.purgeArchivedSessionByID(cmd.Context(), cfg, store, stateRoot, session, "purge", false); err != nil {
				if errors.Is(err, errSessionNotFound) {
					return formatSessionLookupError(args[0], err)
				}
				return err
			}
			purgedIDs = append(purgedIDs, session.ID)
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(purgeJSONOutput{Purged: purgedIDs})
			}
			_, _ = fmt.Fprintf(a.out, "Purged session %s\n", session.ID)
			return nil
		},
	}

	cmd.Flags().BoolVar(&allArchived, "all-archived", false, "permanently delete all archived sessions")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newPruneCommand() *cobra.Command {
	var dryRun bool
	var jsonOutput bool
	var depsOlderThan string
	var archivedOlderThan string
	var allDeps bool

	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Clean up stale sessions, expired dependency caches, and optionally old archived sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			var olderThan time.Duration
			if strings.TrimSpace(depsOlderThan) != "" {
				olderThan, err = parseHumanDuration(depsOlderThan)
				if err != nil {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("--deps-older-than: %v", err), err)
				}
			} else {
				olderThan, err = cfg.Deps.EffectivePruneAfter()
				if err != nil {
					return newCLIError(ExitUsage, ErrCodeConfigError, fmt.Sprintf("deps.prune_after: %v", err), err)
				}
			}

			var archivedMaxAge time.Duration
			var reapArchived bool
			if strings.TrimSpace(archivedOlderThan) != "" {
				archivedMaxAge, err = parseHumanDuration(archivedOlderThan)
				if err != nil {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("--archived-older-than: %v", err), err)
				}
				reapArchived = true
			}

			stateRoot, err := cfg.StateRootPath()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			sessions, err := store.listSessions(cmd.Context(), reapArchived)
			if err != nil {
				return err
			}

			items := make([]pruneReportItem, 0)
			for _, candidate := range sessions {
				item, matched, pruneErr := a.pruneCandidateSession(cmd.Context(), cfg, store, stateRoot, candidate, reapArchived, archivedMaxAge, dryRun)
				if pruneErr != nil {
					return pruneErr
				}
				if matched {
					items = append(items, item)
				}
			}

			prunedDeps := pruneAllDeps(stateRoot, olderThan, allDeps, dryRun)

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(pruneJSONOutput{
					DryRun:     dryRun,
					Items:      items,
					PrunedDeps: prunedDeps,
				})
			}
			if len(items) == 0 && len(prunedDeps) == 0 {
				_, _ = fmt.Fprintln(a.out, "No stale sessions or cached dependencies found.")
				return nil
			}
			for _, item := range items {
				action := "Pruned"
				if dryRun {
					action = "Would prune"
				}
				_, _ = fmt.Fprintf(a.out, "%s %s (%s): %s\n", action, item.ID, item.Name, item.Reason)
			}
			for _, depPath := range prunedDeps {
				action := "Pruned dep cache"
				if dryRun {
					action = "Would prune dep cache"
				}
				_, _ = fmt.Fprintf(a.out, "%s %s\n", action, depPath)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview stale sessions and cached dependencies without deleting them")
	cmd.Flags().StringVar(&depsOlderThan, "deps-older-than", "", "override TTL for pruning cached dependencies (e.g. 14d, 72h, 30m)")
	cmd.Flags().StringVar(&archivedOlderThan, "archived-older-than", "", "permanently purge archived sessions older than DURATION (e.g. 30d, 72h)")
	cmd.Flags().BoolVar(&allDeps, "all-deps", false, "prune all cached dependency entries including the most recently used entry per target")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func detectStaleSessionReason(session sessionRecord) string {
	if _, err := os.Stat(session.RepoPath); errors.Is(err, os.ErrNotExist) {
		return "workspace directory missing"
	}
	return ""
}

func (a *App) pruneCandidateSession(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	candidate sessionRecord,
	reapArchived bool,
	archivedMaxAge time.Duration,
	dryRun bool,
) (pruneReportItem, bool, error) {
	unlockSession, acquired, err := acquireSessionLockNonBlockingIfDirExists(stateRoot, candidate)
	if err != nil {
		return pruneReportItem{}, false, err
	}
	if !acquired {
		return pruneReportItem{}, false, nil
	}
	sessionLocked := true
	releaseSessionLock := func() {
		if sessionLocked {
			unlockSession()
			sessionLocked = false
		}
	}
	defer releaseSessionLock()

	session, err := store.getSession(ctx, candidate.ID)
	if errors.Is(err, errSessionNotFound) {
		return pruneReportItem{}, false, nil
	}
	if err != nil {
		return pruneReportItem{}, false, err
	}

	var reason string
	if session.Status == sessionStatusArchived {
		if !reapArchived || time.Since(session.UpdatedAt) <= archivedMaxAge {
			return pruneReportItem{}, false, nil
		}
		reason = "archived session expired"
	} else {
		reason = detectStaleSessionReason(session)
		if reason == "" {
			return pruneReportItem{}, false, nil
		}
	}

	item := pruneReportItem{
		ID:     session.ID,
		Name:   session.Name,
		Reason: reason,
		Pruned: !dryRun,
	}
	if dryRun {
		return item, true, nil
	}

	if err := a.purgeSessionHoldingSessionLock(ctx, cfg, store, stateRoot, session, "", reason, releaseSessionLock); err != nil {
		if errors.Is(err, errSessionNotFound) {
			return pruneReportItem{}, false, nil
		}
		return pruneReportItem{}, false, err
	}
	return item, true, nil
}

func (a *App) removeSessionContainer(ctx context.Context, cfg *Config, session sessionRecord, runtimeOverride string) error {
	if strings.TrimSpace(session.ContainerName) == "" {
		return nil
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session, runtimeOverride)
	if err != nil {
		return classifyRuntimeResolveError(err)
	}
	if availErr := rt.Available(ctx); availErr != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	if stateRoot, srErr := cfg.StateRootPath(); srErr == nil {
		removeExecActiveMarker(sessionDirForRecord(stateRoot, session))
	}
	return nil
}

// ensureSessionContainerRunning implements the stateless 2-state container
// lifecycle: if the container is already running (or paused, which is unpaused
// cleanly without destroying processes), refresh its manifest and return;
// otherwise (missing or stopped), remove any stopped container and create a
// fresh container from buildContainerStartSpec.
func (a *App) ensureSessionContainerRunning(ctx context.Context, cfg *Config, store *stateStore, session *sessionRecord, runtimeOverride string, buildOut io.Writer) (containerRuntime, error) {
	rt, err := a.resolveSessionRuntime(ctx, cfg, *session, runtimeOverride)
	if err != nil {
		return nil, classifyRuntimeResolveError(err)
	}
	if err := rt.Available(ctx); err != nil {
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	hostHome, _ := os.UserHomeDir()

	if state == containerStatePaused {
		if pauser, ok := rt.(containerPauser); ok {
			if err := pauser.UnpauseContainer(ctx, session.ContainerName); err != nil {
				return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			state = containerStateRunning
		}
	}

	if state == containerStateRunning {
		session.UpdatedAt = time.Now()
		if _, err := writeSessionManifest(stateRoot, cfg, *session); err != nil {
			return nil, err
		}
		session.Status = sessionStatusRunning
		if err := store.updateSessionStatus(ctx, session.ID, session.Status, session.UpdatedAt); err != nil {
			return nil, err
		}
		return rt, nil
	}

	var projectCfg ProjectConfig
	var rawProjectCfg []byte
	var hasProjectCfg bool
	if strings.TrimSpace(session.SourcePath) != "" {
		projectCfg, rawProjectCfg, hasProjectCfg, err = loadProjectConfigForSessionWithRaw(ctx, *session)
		if err != nil {
			return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
		}
		if err := enforceProjectConfigTrustIfNeeded(ctx, store, cfg, session.SourcePath, projectCfg, rawProjectCfg); err != nil {
			return nil, wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
		}
	}
	if err := a.ensureImageReady(ctx, rt, cfg, session.Image, session.SourcePath, projectCfg, buildOut); err != nil {
		return nil, wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
	}
	session.UpdatedAt = time.Now()
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, *session, hostHome)
	if err != nil {
		return nil, err
	}
	if state == containerStateStopped || state == containerStatePaused {
		if err := rt.Remove(ctx, session.ContainerName); err != nil {
			return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
		}
		removeExecActiveMarker(sessionDirForRecord(stateRoot, *session))
	}
	if err := rt.StartContainer(ctx, spec); err != nil {
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}

	if err := a.runOnStartHooksWithRaw(ctx, cfg, store, rt, *session, projectCfg, rawProjectCfg, hasProjectCfg); err != nil {
		cleanCtx, cancel := newRollbackContext(ctx)
		_ = rt.Remove(cleanCtx, session.ContainerName)
		session.Status = sessionStatusStopped
		_ = store.updateSessionStatus(cleanCtx, session.ID, sessionStatusStopped, time.Now())
		cancel()
		return nil, wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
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
	if requested != "" {
		if err := validateRuntimeName(requested, false); err != nil {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, err.Error(), err)
		}
	}
	recorded := strings.TrimSpace(session.Runtime)
	if recorded != "" && recorded != runtimeAuto {
		if requested != "" && requested != runtimeAuto && requested != recorded {
			label := strings.TrimSpace(session.Name)
			if label == "" {
				label = session.ID
			}
			return nil, newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("session %q uses runtime %q, which conflicts with --runtime %q", label, recorded, requested),
				nil,
			)
		}
		return a.resolveRuntime(ctx, recorded)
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
	switch {
	case errors.Is(err, errSessionNotFound):
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", ref), err)
	case errors.Is(err, errSessionAmbiguous):
		return newCLIError(ExitConflict, ErrCodeConflict, err.Error(), err)
	default:
		return err
	}
}
