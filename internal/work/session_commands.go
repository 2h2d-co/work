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
	"runtime"
	"slices"
	"strings"
	"sync"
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
	IsolationMode string            `json:"isolation_mode,omitempty"`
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
		IsolationMode: effectiveSessionIsolationMode(session),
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
		if key == remoteErrorNonceEnv {
			continue
		}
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
	var baseRef string
	var mountPath string
	var runtimeFlag string
	var isolationFlag string
	var host string
	var copyEnv bool
	var noDeps bool
	var noSeedLegacy bool
	var ifExists string
	var owner string
	var labelFlags []string
	var portFlags []string
	var pitchforkProxy bool
	var profile string
	var offline bool
	var detach bool
	var plan bool
	var progressMode string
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
			if err := validateIsolationMode("--isolation", isolationFlag, true); err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}
			resolvedProgress, err := validateProgressMode(progressMode)
			if err != nil {
				return err
			}
			effectiveNoDeps := noDeps || noSeedLegacy

			optionalCfg := a.loadOptionalConfig()
			rName, rWS, rWSRoot, rRepos, rRuntime, rHost, forwardAgent := resolveOnAliases(
				optionalCfg, name, workspacePath, workspaceRoot, repos, runtimeFlag, host,
			)
			if isRemoteHost(rHost) {
				remoteArgs := buildOnRemoteArgs(onRemoteArgsSpec{
					Name:            rName,
					WorkspacePath:   rWS,
					WorkspaceRoot:   rWSRoot,
					Repos:           rRepos,
					Branch:          branch,
					BaseRef:         baseRef,
					MountPath:       mountPath,
					RuntimeFlag:     rRuntime,
					IsolationFlag:   strings.TrimSpace(isolationFlag),
					CopyEnv:         copyEnv,
					NoDeps:          effectiveNoDeps,
					IfExists:        ifExists,
					Owner:           owner,
					Labels:          labelFlags,
					Ports:           portFlags,
					Pitchfork:       pitchforkProxy,
					Profile:         profile,
					Offline:         offline,
					OfflineExplicit: cmd.Flags().Changed("offline"),
					Detach:          detach,
					Plan:            plan,
					Progress:        resolvedProgress,
					JSONOutput:      jsonOutput,
					TrailingCmd:     trailingCmd,
				})
				if jsonOutput {
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), rHost, rHost, forwardAgent, remoteArgs)
				}
				interactive := !detach && !plan
				return a.dispatchRemoteWithOptions(cmd.Context(), rHost, interactive, forwardAgent, remoteArgs)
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
				IsolationOverride:  strings.TrimSpace(isolationFlag),
				CopyEnv:            copyEnv,
				NoDeps:             effectiveNoDeps,
				IfExists:           policy,
				Owner:              owner,
				Labels:             labels,
				Ports:              ports,
				Pitchfork:          pitchforkProxy,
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
		},
	}

	cmd.Flags().StringVar(&workspacePath, "workspace", "", "target repository, workspace directory, or configured workspace alias (defaults to current working directory)")
	cmd.Flags().BoolVar(&workspaceRoot, "workspace-root", false, "treat target directory as a whole workspace root even if inside a Git repository")
	cmd.Flags().StringSliceVar(&repos, "repos", nil, "comma-separated child repositories to lazily attach in whole-workspace mode")
	cmd.Flags().StringVar(&branch, "branch", "", "branch name to create or check out for linked worktrees")
	cmd.Flags().StringVar(&baseRef, "base", "", "Git ref or commit to start new linked worktrees from (defaults to host HEAD)")
	cmd.Flags().StringVar(&mountPath, "mount-path", "", "override canonical container mount path (default <canonical_root>/<name>)")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&isolationFlag, "isolation", "", "Git isolation mode: worktree (default) or private (CoW-cloned .git with zero host .git mounts)")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from source into the session workspace")
	cmd.Flags().BoolVar(&noDeps, "no-deps", false, "skip copy-on-write dependency caching for attached repositories")
	cmd.Flags().BoolVar(&noSeedLegacy, "no-seed", false, "deprecated alias for --no-deps")
	_ = cmd.Flags().MarkHidden("no-seed")
	cmd.Flags().StringVar(&ifExists, "if-exists", "", "behavior when a session with NAME already exists: error (default) or reuse")
	cmd.Flags().StringVar(&owner, "owner", "", "optional owner identifier stored on the session record")
	cmd.Flags().StringArrayVar(&labelFlags, "label", nil, "metadata label in KEY=VALUE form (may be repeated)")
	cmd.Flags().StringArrayVarP(&portFlags, "port", "p", nil, "publish container port on host loopback (PORT or NAME:PORT; may be repeated)")
	cmd.Flags().BoolVar(&pitchforkProxy, "pitchfork", false, "register published ports with local pitchfork reverse proxy")
	cmd.Flags().StringVar(&profile, "profile", "", "permission profile to apply (built-ins: trusted, restricted, review; or configured [profiles.<name>])")
	cmd.Flags().BoolVar(&offline, "offline", false, "disable container networking (forces --network none)")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start container in the background without attaching a shell")
	cmd.Flags().BoolVar(&plan, "plan", false, "preview session creation plan without creating worktrees, containers, or state records")
	cmd.Flags().StringVar(&progressMode, "progress", progressModeNone, "emit structured progress events to stderr: none (default) or json")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print session details as JSON (implies --detach unless a command is given)")
	return cmd
}

type onRemoteArgsSpec struct {
	Name            string
	WorkspacePath   string
	WorkspaceRoot   bool
	Repos           []string
	Branch          string
	BaseRef         string
	MountPath       string
	RuntimeFlag     string
	IsolationFlag   string
	CopyEnv         bool
	NoDeps          bool
	IfExists        string
	Owner           string
	Labels          []string
	Ports           []string
	Pitchfork       bool
	Profile         string
	Offline         bool
	OfflineExplicit bool
	Detach          bool
	Plan            bool
	Progress        string
	JSONOutput      bool
	TrailingCmd     []string
}

func buildOnRemoteArgs(spec onRemoteArgsSpec) []string {
	args := []string{"on", spec.Name}
	if spec.WorkspacePath != "" {
		args = append(args, "--workspace", spec.WorkspacePath)
	}
	if spec.WorkspaceRoot {
		args = append(args, "--workspace-root")
	}
	if len(spec.Repos) > 0 {
		args = append(args, "--repos", strings.Join(spec.Repos, ","))
	}
	if spec.Branch != "" {
		args = append(args, "--branch", spec.Branch)
	}
	if spec.BaseRef != "" {
		args = append(args, "--base", spec.BaseRef)
	}
	if spec.MountPath != "" {
		args = append(args, "--mount-path", spec.MountPath)
	}
	if spec.RuntimeFlag != "" {
		args = append(args, "--runtime", spec.RuntimeFlag)
	}
	if spec.IsolationFlag != "" {
		args = append(args, "--isolation", spec.IsolationFlag)
	}
	if spec.CopyEnv {
		args = append(args, "--copy-env")
	}
	if spec.NoDeps {
		args = append(args, "--no-deps")
	}
	if strings.TrimSpace(spec.IfExists) != "" {
		args = append(args, "--if-exists", strings.TrimSpace(spec.IfExists))
	}
	if strings.TrimSpace(spec.Owner) != "" {
		args = append(args, "--owner", strings.TrimSpace(spec.Owner))
	}
	for _, label := range spec.Labels {
		args = append(args, "--label", label)
	}
	for _, port := range spec.Ports {
		args = append(args, "--port", port)
	}
	if spec.Pitchfork {
		args = append(args, "--pitchfork")
	}
	if strings.TrimSpace(spec.Profile) != "" {
		args = append(args, "--profile", strings.TrimSpace(spec.Profile))
	}
	if spec.Offline {
		args = append(args, "--offline")
	} else if spec.OfflineExplicit {
		args = append(args, "--offline=false")
	}
	if spec.Detach {
		args = append(args, "--detach")
	}
	if spec.Plan {
		args = append(args, "--plan")
	}
	if spec.Progress != "" && spec.Progress != progressModeNone {
		args = append(args, "--progress", spec.Progress)
	}
	if spec.JSONOutput {
		args = append(args, "--json")
	}
	if len(spec.TrailingCmd) > 0 {
		args = append(args, "--")
		args = append(args, spec.TrailingCmd...)
	}
	return args
}

func (a *App) inspectSessionPublishedPorts(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	syncPitchfork bool,
	explicitPitchfork bool,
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
	enriched := enrichPublishedPorts(live, specs)
	if syncPitchfork {
		return a.syncSessionPitchfork(ctx, cfg, session, enriched, explicitPitchfork)
	}
	return a.resolveSessionPitchforkURLs(ctx, cfg, session, enriched)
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
	trailingCmd []string,
) error {
	if jsonOutput {
		if len(trailingCmd) > 0 {
			execCtx, stopExecSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
			defer stopExecSignals()
			relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
			defer stopRelay()
			stopWatcher := a.maybeStartControlSpoolWatcher(execCtx, cfg, store, rt, session)
			defer stopWatcher()
			if err := rt.Exec(execCtx, containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       session.ContainerProjectPath,
				Env:           appendExecSSHEnv(cfg, rt, session, nil, relaySock),
				Command:       trailingCmd,
			}, nil, a.errOut, a.errOut); err != nil {
				return err
			}
			stopWatcher()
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
	stopWatcher := a.maybeStartControlSpoolWatcher(execCtx, cfg, store, rt, session)
	defer stopWatcher()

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

	if reqIsolation := strings.TrimSpace(opts.IsolationOverride); reqIsolation != "" {
		existingIsolation := effectiveSessionIsolationMode(session)
		if reqIsolation != existingIsolation {
			mismatches = append(mismatches, fmt.Sprintf("isolation (existing %q, requested %q)", existingIsolation, reqIsolation))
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
	// Reload under the per-session lock in case the creator just finished setup.
	session, err = store.getSession(ctx, existingID)
	if err != nil {
		unlockSession()
		return err
	}
	if session.Status == sessionStatusRemoving {
		unlockSession()
		return formatSessionLookupError(existingID, errSessionNotFound)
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
	ports := a.inspectSessionPublishedPorts(ctx, cfg, rt, session, false, false)
	progress.Emit(progressPhaseReady, progressStatusOK, session.ID)
	return a.finishOnSession(ctx, cfg, store, rt, session, ports, true, detach, jsonOutput, trailingCmd)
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

	// Fast-path check for --if-exists reuse before workspace detection / image build.
	if existing, found, err := store.findSessionByName(setupCtx, opts.Name); err != nil {
		return err
	} else if found {
		if opts.IfExists == ifExistsReuse {
			stopSetupSignals()
			return a.reuseExistingSession(ctx, cfg, store, stateRoot, existing.ID, opts, detach, jsonOutput, progress, trailingCmd)
		}
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
	}

	target, err := detectWorkspaceTarget(setupCtx, opts.WorkspacePath, opts.ForceWorkspaceRoot)
	if err != nil {
		return classifyWorkspaceTargetError(err)
	}
	projectCfg, rawProjectCfg, hasProjectCfg, err := loadProjectConfigForTargetWithRaw(setupCtx, target, opts.BaseRef)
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
			repoCfg, repoRaw, _, cfgErr := loadProjectConfigWithRaw(sourceRepo)
			if cfgErr != nil {
				return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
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

	// Hold global .sessions.lock only around fast name reservation and initial
	// SQLite row creation; acquire the per-session lock before releasing
	// .sessions.lock so slow workspace materialization and container setup run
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
		if opts.IfExists == ifExistsReuse {
			stopSetupSignals()
			return a.reuseExistingSession(ctx, cfg, store, stateRoot, existing.ID, opts, detach, jsonOutput, progress, trailingCmd)
		}
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name), nil)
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
			a.unregisterSessionPitchfork(cleanCtx, cfg, session)
			_ = rt.Remove(cleanCtx, session.ContainerName)
		}
		_ = store.deleteSession(cleanCtx, session.ID)
		unlockSession()
		cleanupSessionArtifacts(cleanCtx, session, sessionRoot)
		cleanupSessionSSHRelayDir(stateRoot, session)
		return cause
	}

	progress.Emit(progressPhaseWorkspaceCreate, progressStatusStarted, target.Mode)
	if err := populateSessionWorkspace(setupCtx, projectCfg, target, opts, &session); err != nil {
		progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
		return cleanupOnFailure(classifyRepoPathError(err))
	}

	pfPorts, pfErr := discoverPitchforkPorts(collectSessionPitchforkSearchDirs(session)...)
	if pfErr != nil {
		a.verbosef("ignoring malformed pitchfork.toml during port discovery: %v", pfErr)
	}
	mergedPorts := mergePortSpecs(opts.Ports, cfgPorts, pfPorts)
	if err := saveSessionPorts(sessionRoot, mergedPorts); err != nil {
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

	// Phase 1 (Host-first): Resolve dep targets and CoW-clone exact cache hits
	// into the worktree before starting/mounting the container.
	var pendingDeps []pendingDepTarget
	if opts.NoDeps || !cfg.DepsAutoEnabled() || len(session.AttachedRepos) == 0 {
		progress.Emit(progressPhaseDepsHost, progressStatusSkipped, "disabled or no repos")
	} else {
		progress.Emit(progressPhaseDepsHost, progressStatusStarted, fmt.Sprintf("%d repo(s)", len(session.AttachedRepos)))
		pendingDeps, err = a.prepareHostDepsForAttachedReposWithStore(setupCtx, cfg, store, rt, session, session.AttachedRepos, opts.NoDeps)
		if err != nil {
			progress.Emit(progressPhaseDepsHost, progressStatusError, err.Error())
			return cleanupOnFailure(err)
		}
		progress.Emit(progressPhaseDepsHost, progressStatusOK, fmt.Sprintf("%d pending target(s)", len(pendingDeps)))
	}

	progress.Emit(progressPhaseContainerStart, progressStatusStarted, session.ContainerName)
	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(setupCtx, cfg, projectCfg, session, hostHome)
	if err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}
	containerStarted = true
	if err := startSessionContainer(setupCtx, rt, stateRoot, session, spec); err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}
	session.ContainerSpecVersion = currentContainerSpecVersion
	session.UpdatedAt = time.Now()
	if err := store.updateSessionContainerSpecVersion(setupCtx, session.ID, session.ContainerSpecVersion, session.UpdatedAt); err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return cleanupOnFailure(err)
	}
	progress.Emit(progressPhaseContainerStart, progressStatusOK, session.ContainerName)

	// Phase 2 (Post-start): Build and capture remaining cold-miss / near-hit
	// dependency targets inside the running container.
	if len(pendingDeps) == 0 {
		progress.Emit(progressPhaseDepsContainer, progressStatusSkipped, "no pending targets")
	} else {
		progress.Emit(progressPhaseDepsContainer, progressStatusStarted, fmt.Sprintf("%d target(s)", len(pendingDeps)))
		depErr := a.withQuietErrOutIfProgress(progress, func() error {
			return a.completeContainerDepsForSessionWithStore(setupCtx, cfg, store, rt, session, pendingDeps, true)
		})
		if depErr != nil {
			progress.Emit(progressPhaseDepsContainer, progressStatusError, depErr.Error())
			return cleanupOnFailure(depErr)
		}
		progress.Emit(progressPhaseDepsContainer, progressStatusOK, fmt.Sprintf("%d target(s)", len(pendingDeps)))
	}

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
		"isolation_mode": effectiveSessionIsolationMode(session),
		"branch":         session.Branch,
	}); err != nil {
		return cleanupOnFailure(err)
	}
	ports := a.inspectSessionPublishedPorts(setupCtx, cfg, rt, session, true, opts.Pitchfork)
	unlockSession()
	stopSetupSignals()
	progress.Emit(progressPhaseReady, progressStatusOK, session.ID)

	return a.finishOnSession(ctx, cfg, store, rt, session, ports, false, detach, jsonOutput, trailingCmd)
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

func (a *App) newAttachCommand() *cobra.Command {
	var branch string
	var copyEnv bool
	var noDeps bool
	var noSeedLegacy bool
	var noRestart bool
	var plan bool
	var progressMode string
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "attach SESSION REPO...",
		Short: "Lazily attach child repository worktrees to an existing workspace session",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			repos := args[1:]
			effectiveNoDeps := noDeps || noSeedLegacy
			resolvedProgress, err := validateProgressMode(progressMode)
			if err != nil {
				return err
			}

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
				if effectiveNoDeps {
					remoteArgs = append(remoteArgs, "--no-deps")
				}
				if noRestart {
					remoteArgs = append(remoteArgs, "--no-restart")
				}
				if plan {
					remoteArgs = append(remoteArgs, "--plan")
				}
				if resolvedProgress != "" && resolvedProgress != progressModeNone {
					remoteArgs = append(remoteArgs, "--progress", resolvedProgress)
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), sshTarget, sshTarget, forwardAgent, remoteArgs)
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
			if plan {
				return a.runAttachPlanLocal(cmd.Context(), cfg, sessionRef, repos, effectiveNoDeps, noRestart, jsonOutput)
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

			// Serialize per-session attach mutations and reload current AttachedRepos
			// under lock so concurrent `work attach` calls cannot overwrite each other.
			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			defer unlockSession()

			session, err = store.getSession(attachCtx, session.ID)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}
			if session.Status == sessionStatusRemoving {
				return formatSessionLookupError(sessionRef, errSessionNotFound)
			}

			toAttach, _, err := planAttachRepos(session, repos)
			if err != nil {
				return err
			}

			var attachRT containerRuntime
			var attachRTErr error
			if len(toAttach) > 0 {
				rt, rtErr := a.resolveSessionRuntime(attachCtx, cfg, session, "")
				if rtErr != nil {
					attachRTErr = classifyRuntimeResolveError(rtErr)
				} else if availErr := rt.Available(attachCtx); availErr != nil {
					attachRTErr = wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
				} else {
					attachRT = rt
				}
			}

			// Strict transactional --no-restart: refuse BEFORE creating any worktrees
			// or mutating SQLite if attaching requires restarting a running or stopped
			// container (for missing .git or Pi/Claude transcript mounts), or if the
			// runtime is unavailable to verify required mounts.
			hostHome, _ := os.UserHomeDir()
			requiresMountCheck := !isPrivateIsolationSession(session) ||
				len(requiredTranscriptMountTargetsForRepos(cfg, session, hostHome, toAttach)) > 0
			willRecreate := false
			if len(toAttach) > 0 && requiresMountCheck {
				if attachRT == nil {
					if noRestart {
						if attachRTErr != nil {
							return attachRTErr
						}
						return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, "container runtime unavailable to verify mounts for --no-restart", nil)
					}
				} else {
					needsRestart, state, blockingRepo, missingMount, checkErr := checkAttachReposNeedRestart(attachCtx, cfg, attachRT, session, toAttach)
					if checkErr != nil {
						return checkErr
					}
					if noRestart && (state == containerStateRunning || state == containerStateStopped) && needsRestart {
						return newCLIError(
							ExitPolicyRefused,
							ErrCodeRestartRequired,
							fmt.Sprintf("attaching %q to %s session %q requires restarting container %s to mount %s; omit --no-restart to allow container restart", blockingRepo, state, session.Name, session.ContainerName, missingMount),
							nil,
						)
					}
					willRecreate = !noRestart && state == containerStateRunning && needsRestart
				}
			}

			// Pre-check work.toml trust for every newly requested repository (and
			// workspace root if the container will be recreated) before creating
			// worktrees or recreating a live running container.
			for _, relRepo := range toAttach {
				sourceRepo := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
				repoCfg, repoRaw, _, cfgErr := loadProjectConfigWithRaw(sourceRepo)
				if cfgErr != nil {
					return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
				}
				if err := enforceChildRepoConfigTrustIfNeeded(attachCtx, store, cfg, sourceRepo, repoCfg, repoRaw); err != nil {
					return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
				}
			}
			if willRecreate && strings.TrimSpace(session.SourcePath) != "" {
				wsCfg, wsRaw, _, cfgErr := loadProjectConfigWithRaw(session.SourcePath)
				if cfgErr != nil {
					return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
				}
				if err := enforceProjectConfigTrustIfNeeded(attachCtx, store, cfg, session.SourcePath, wsCfg, wsRaw); err != nil {
					return wrapCLIError(ExitPolicyRefused, ErrCodeUntrustedConfig, err)
				}
			}

			copiedIgnoredSnap, snapErr := snapshotCopiedIgnoredManifest(filepath.Dir(filepath.Clean(session.RepoPath)))
			if snapErr != nil {
				return snapErr
			}

			origAttachedRepos := slices.Clone(session.AttachedRepos)
			var newlyAttached []attachedRepo
			rollbackNewlyAttached := func(refreshManifest bool) {
				cleanCtx, cancel := newRollbackContext(attachCtx)
				defer cancel()
				for i := len(newlyAttached) - 1; i >= 0; i-- {
					rollbackAttachedRepo(cleanCtx, session, newlyAttached[i])
				}
				_ = copiedIgnoredSnap.restore()
				session.AttachedRepos = slices.Clone(origAttachedRepos)
				if refreshManifest {
					_, _ = writeSessionManifest(stateRoot, cfg, session)
				}
			}
			if len(toAttach) == 0 {
				progress.Emit(progressPhaseWorkspaceCreate, progressStatusSkipped, "already attached")
			} else {
				progress.Emit(progressPhaseWorkspaceCreate, progressStatusStarted, strings.Join(toAttach, ","))
				newlyAttached, err = attachReposToSession(attachCtx, &session, toAttach, branch, copyEnv)
				if err != nil {
					rollbackNewlyAttached(false)
					progress.Emit(progressPhaseWorkspaceCreate, progressStatusError, err.Error())
					return classifyRepoPathError(err)
				}
				progress.Emit(progressPhaseWorkspaceCreate, progressStatusOK, fmt.Sprintf("%d repo(s)", len(newlyAttached)))
			}

			if len(newlyAttached) > 0 {
				// Phase 1 (Host-first): CoW-clone exact cache hits into newly attached
				// worktrees on the host immediately (even if the container is stopped
				// or before refreshing mounts).
				var pendingDeps []pendingDepTarget
				if effectiveNoDeps || !cfg.DepsAutoEnabled() {
					progress.Emit(progressPhaseDepsHost, progressStatusSkipped, "disabled")
				} else {
					progress.Emit(progressPhaseDepsHost, progressStatusStarted, fmt.Sprintf("%d repo(s)", len(newlyAttached)))
					pendingDeps, err = a.prepareHostDepsForAttachedReposWithRecreate(attachCtx, cfg, store, attachRT, session, newlyAttached, effectiveNoDeps, willRecreate)
					if err != nil {
						rollbackNewlyAttached(false)
						progress.Emit(progressPhaseDepsHost, progressStatusError, err.Error())
						return err
					}
					progress.Emit(progressPhaseDepsHost, progressStatusOK, fmt.Sprintf("%d pending target(s)", len(pendingDeps)))
				}

				var recreated bool
				var rtUnavailable bool
				if noRestart {
					progress.Emit(progressPhaseContainerStart, progressStatusSkipped, "no-restart")
				} else {
					recreated, rtUnavailable, err = a.refreshRunningContainerMountsIfNeeded(attachCtx, cfg, store, &session, newlyAttached, progress)
					if err != nil {
						rollbackNewlyAttached(true)
						return err
					}
				}

				containerRunning := false
				if attachRT != nil {
					if state, stateErr := attachRT.InspectState(attachCtx, session.ContainerName); stateErr == nil && state == containerStateRunning {
						containerRunning = true
					}
				}

				// Phase 2 (Post-start): Build and capture remaining cold-miss / near-hit
				// targets inside the running container when available.
				if len(pendingDeps) == 0 || !containerRunning {
					progress.Emit(progressPhaseDepsContainer, progressStatusSkipped, "no pending targets")
				} else {
					progress.Emit(progressPhaseDepsContainer, progressStatusStarted, fmt.Sprintf("%d target(s)", len(pendingDeps)))
					depErr := a.withQuietErrOutIfProgress(progress, func() error {
						return a.completeContainerDepsForSessionWithStore(attachCtx, cfg, store, attachRT, session, pendingDeps, false)
					})
					if depErr != nil {
						rollbackNewlyAttached(recreated)
						progress.Emit(progressPhaseDepsContainer, progressStatusError, depErr.Error())
						return depErr
					}
					progress.Emit(progressPhaseDepsContainer, progressStatusOK, fmt.Sprintf("%d target(s)", len(pendingDeps)))
				}

				hooksRun := false
				if containerRunning {
					var projectCfg ProjectConfig
					hasStartHooks := false
					if recreated && strings.TrimSpace(session.SourcePath) != "" {
						var cfgErr error
						projectCfg, _, cfgErr = loadProjectConfig(session.SourcePath)
						if cfgErr != nil {
							rollbackNewlyAttached(recreated)
							return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
						}
						hasStartHooks = len(projectCfg.effectiveOnStartHooks()) > 0
					}
					if hasOnAttachHooksForRepos(attachCtx, newlyAttached) || hasStartHooks {
						hooksRun = true
						progress.Emit(progressPhaseHooks, progressStatusStarted, "running attach hooks")
						hookErr := a.withQuietErrOutIfProgress(progress, func() error {
							if err := a.runOnAttachHooks(attachCtx, cfg, store, attachRT, session, newlyAttached); err != nil {
								return err
							}
							if recreated && hasStartHooks {
								return a.runOnStartHooks(attachCtx, cfg, store, attachRT, session, projectCfg)
							}
							return nil
						})
						if hookErr != nil {
							rollbackNewlyAttached(recreated)
							wrapped := wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, hookErr)
							progress.Emit(progressPhaseHooks, progressStatusError, wrapped.Error())
							return wrapped
						}
						progress.Emit(progressPhaseHooks, progressStatusOK, "completed")
					}
				}
				if !hooksRun {
					progress.Emit(progressPhaseHooks, progressStatusSkipped, "no hooks configured")
				}

				mountsDeferred := attachRT == nil || rtUnavailable
				if !containerRunning || mountsDeferred {
					readOnlyWorkspace := false
					if prof, profErr := resolveProfile(cfg, session.Profile); profErr == nil {
						readOnlyWorkspace = prof.ReadOnlyWorkspace
					}
					pendingDepRepoNames := make(map[string]struct{}, len(pendingDeps))
					for _, dep := range pendingDeps {
						pendingDepRepoNames[dep.repo.Name] = struct{}{}
					}
					deferredNames := make(map[string]struct{}, len(newlyAttached))
					newlyAttachedNames := make(map[string]struct{}, len(newlyAttached))
					for _, repo := range newlyAttached {
						newlyAttachedNames[repo.Name] = struct{}{}
						if !containerRunning {
							_, hasPendingDep := pendingDepRepoNames[repo.Name]
							needsDeps := (!effectiveNoDeps && cfg.DepsAutoEnabled() && !readOnlyWorkspace) && (hasPendingDep || attachRT == nil || rtUnavailable)
							needsHooks := hasOnAttachHooksForRepos(attachCtx, []attachedRepo{repo})
							if needsDeps || needsHooks {
								deferredNames[repo.Name] = struct{}{}
							}
						}
					}
					for i := range session.AttachedRepos {
						name := session.AttachedRepos[i].Name
						if _, ok := deferredNames[name]; ok {
							session.AttachedRepos[i].PendingPrep = true
							session.AttachedRepos[i].PendingNoDeps = effectiveNoDeps
						}
						if mountsDeferred {
							if _, ok := newlyAttachedNames[name]; ok {
								session.AttachedRepos[i].PendingMountCheck = true
							}
						}
					}
				}

				// Persist attached repos, refresh manifest, and emit repo.attached only
				// after mount refresh, dependency hydration, and attach hooks all succeed.
				session.UpdatedAt = time.Now()
				if err := store.updateSessionAttachedRepos(attachCtx, session.ID, session.AttachedRepos, session.UpdatedAt); err != nil {
					rollbackNewlyAttached(recreated)
					return err
				}
				if _, err := writeSessionManifest(stateRoot, cfg, session); err != nil {
					cleanCtx, cancel := newRollbackContext(attachCtx)
					_ = store.updateSessionAttachedRepos(cleanCtx, session.ID, origAttachedRepos, time.Now())
					cancel()
					rollbackNewlyAttached(true)
					return err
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
				progress.Emit(progressPhaseDepsHost, progressStatusSkipped, "no new repos")
				progress.Emit(progressPhaseContainerStart, progressStatusSkipped, "no new repos")
				progress.Emit(progressPhaseDepsContainer, progressStatusSkipped, "no new repos")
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
		},
	}

	cmd.Flags().StringVar(&branch, "branch", "", "branch name for newly attached worktrees (defaults to session branch)")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy .env* files from attached source repositories")
	cmd.Flags().BoolVar(&noDeps, "no-deps", false, "skip copy-on-write dependency caching for newly attached repositories")
	cmd.Flags().BoolVar(&noSeedLegacy, "no-seed", false, "deprecated alias for --no-deps")
	_ = cmd.Flags().MarkHidden("no-seed")
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "refuse to attach if a running container would need a restart to bind-mount a new .git directory")
	cmd.Flags().BoolVar(&plan, "plan", false, "preview attach plan without creating worktrees, mutating state, or restarting containers")
	cmd.Flags().StringVar(&progressMode, "progress", progressModeNone, "emit structured progress events to stderr: none (default) or json")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print updated session details as JSON")
	return cmd
}

func (a *App) refreshRunningContainerMountsIfNeeded(ctx context.Context, cfg *Config, store *stateStore, session *sessionRecord, newlyAttached []attachedRepo, progress *progressEmitter) (bool, bool, error) {
	rt, err := a.resolveSessionRuntime(ctx, cfg, *session, "")
	if err != nil {
		return false, false, classifyRuntimeResolveError(err)
	}
	if availErr := rt.Available(ctx); availErr != nil {
		a.verbosef("runtime %s unavailable during attach refresh: %v", rt.Name(), availErr)
		progress.Emit(progressPhaseContainerStart, progressStatusSkipped, "runtime unavailable")
		return false, true, nil
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return false, false, err
	}
	if state != containerStateRunning {
		reason := "container missing"
		if state == containerStateStopped {
			reason = "container stopped"
		}
		progress.Emit(progressPhaseContainerStart, progressStatusSkipped, reason)
		return false, false, nil
	}

	// Zero-restart fast path: if every newly attached repo's .git common dir (in
	// worktree mode) and required Pi/Claude transcript dirs (in both worktree and
	// private modes) are already bind-mounted in the container, keep it alive.
	needsRecreate := false
	newlyAttachedNames := make([]string, 0, len(newlyAttached))
	for _, repo := range newlyAttached {
		newlyAttachedNames = append(newlyAttachedNames, repo.Name)
		if strings.TrimSpace(repo.GitDir) == "" {
			continue
		}
		mounted, mountErr := rt.HasMount(ctx, session.ContainerName, repo.GitDir)
		if mountErr != nil || !mounted {
			needsRecreate = true
			break
		}
		if gitDirHasWorktreeConfigEnabled(ctx, repo.GitDir) {
			needsRecreate = true
			break
		}
	}
	hostHome, _ := os.UserHomeDir()
	if !needsRecreate {
		for _, target := range requiredTranscriptMountTargetsForRepos(cfg, *session, hostHome, newlyAttachedNames) {
			mounted, mountErr := rt.HasMount(ctx, session.ContainerName, target)
			if mountErr != nil || !mounted {
				needsRecreate = true
				break
			}
		}
	}
	if !needsRecreate {
		a.verbosef("all newly attached mounts are already present in %s; skipping container restart", session.ContainerName)
		progress.Emit(progressPhaseContainerStart, progressStatusSkipped, "mounts up to date")
		return false, false, nil
	}

	progress.Emit(progressPhaseContainerStart, progressStatusStarted, session.ContainerName)
	projectCfg, _, err := loadProjectConfig(session.SourcePath)
	if err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return false, false, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return false, false, err
	}
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, *session, hostHome)
	if err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return false, false, err
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return false, false, err
	}
	if err := startSessionContainer(ctx, rt, stateRoot, *session, spec); err != nil {
		progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
		return false, false, err
	}
	session.ContainerSpecVersion = currentContainerSpecVersion
	session.Status = sessionStatusRunning
	if store != nil {
		if err := store.updateSessionContainerSpecVersion(ctx, session.ID, session.ContainerSpecVersion, time.Now()); err != nil {
			progress.Emit(progressPhaseContainerStart, progressStatusError, err.Error())
			return false, false, err
		}
	}
	_ = a.inspectSessionPublishedPorts(ctx, cfg, rt, *session, true, false)
	progress.Emit(progressPhaseContainerStart, progressStatusOK, session.ContainerName)
	return true, false, nil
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
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"resume", sessionRef}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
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
			if session.Status == sessionStatusRemoving {
				unlockSession()
				return formatSessionLookupError(sessionRef, errSessionNotFound)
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
			stopWatcher := a.maybeStartControlSpoolWatcher(execCtx, cfg, store, rt, session)
			defer stopWatcher()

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
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"stop", args[0]}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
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
			if session.Status == sessionStatusRemoving {
				return formatSessionLookupError(args[0], errSessionNotFound)
			}

			rt, err := a.resolveSessionRuntime(cmd.Context(), cfg, session, runtimeFlag)
			if err != nil {
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			if err := rt.StopContainer(cmd.Context(), session.ContainerName); err != nil {
				return err
			}
			a.unregisterSessionPitchfork(cmd.Context(), cfg, session)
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
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	return cmd
}

type execStatusMessage struct {
	Kind            string `json:"kind"`
	CommandExitCode *int   `json:"command_exit_code,omitempty"`
	WorkExitCode    int    `json:"work_exit_code"`
	ErrorCode       string `json:"error_code,omitempty"`
	Message         string `json:"message,omitempty"`
}

func writeExecStatusFD(fd int, ranCommand bool, err error) error {
	var msg execStatusMessage
	if ranCommand {
		code := ExitSuccess
		if err != nil {
			code = ExitCodeForError(err)
		}
		msg = execStatusMessage{
			Kind:            "command",
			CommandExitCode: &code,
			WorkExitCode:    ExitSuccess,
		}
	} else {
		var message string
		if err != nil {
			message = err.Error()
		}
		msg = execStatusMessage{
			Kind:         "work_error",
			WorkExitCode: ExitCodeForError(err),
			ErrorCode:    ErrorCodeForError(err),
			Message:      message,
		}
	}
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
	var host string
	var envFlags []string
	var stdinFlag bool
	var tty bool
	var leaseOwner string
	var killOnExit bool
	var statusFD int
	var remoteJSONErrors bool
	var watchdogStdin bool

	cmd := &cobra.Command{
		Use:   "exec SESSION [flags] -- COMMAND [ARG...]",
		Short: "Run a command inside a work session container",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			errorNonce := remoteErrorNonceFromContextOrEnv(cmd.Context())
			if statusFD < 0 {
				err := newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --status-fd %d: must be >= 0", statusFD), nil)
				if remoteJSONErrors {
					writeRemoteJSONError(a.errOut, err, errorNonce)
					return ReportedError{Err: err}
				}
				return err
			}
			if err := validateAndPrepareStatusFD(statusFD); err != nil {
				if remoteJSONErrors {
					writeRemoteJSONError(a.errOut, err, errorNonce)
					return ReportedError{Err: err}
				}
				return err
			}
			ranCommand, err := a.runExecCommand(cmd, args, execCommandOptions{
				RuntimeFlag:      runtimeFlag,
				Workdir:          workdir,
				Host:             host,
				EnvFlags:         envFlags,
				StdinFlag:        stdinFlag,
				TTY:              tty,
				LeaseOwner:       leaseOwner,
				KillOnExit:       killOnExit,
				RemoteJSONErrors: remoteJSONErrors,
				WatchdogStdin:    watchdogStdin,
			})
			if statusFD > 0 {
				if writeErr := writeExecStatusFD(statusFD, ranCommand, err); writeErr != nil {
					if err == nil {
						err = newCLIError(ExitInternal, ErrCodeInternal, fmt.Sprintf("write --status-fd %d: %v", statusFD, writeErr), writeErr)
						ranCommand = false
					} else {
						a.verbosef("write --status-fd %d failed: %v", statusFD, writeErr)
					}
				}
			}
			if !ranCommand && err != nil && remoteJSONErrors {
				writeRemoteJSONError(a.errOut, err, errorNonce)
				return ReportedError{Err: err}
			}
			return err
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "override working directory inside the container")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().StringArrayVarP(&envFlags, "env", "e", nil, "set environment variable inside container (KEY=VAL or KEY); may be repeated")
	cmd.Flags().BoolVarP(&stdinFlag, "stdin", "i", false, "keep stdin open and attach stdin without requiring a TTY")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a TTY and attach stdin")
	cmd.Flags().StringVar(&leaseOwner, "lease", "", "acquire exclusive non-blocking exec lease for OWNER while command runs")
	cmd.Flags().BoolVar(&killOnExit, "kill-on-exit", false, "track in-container process group and terminate it on host cancellation (defaults to true when --lease is set)")
	cmd.Flags().IntVar(&statusFD, "status-fd", 0, "write structured JSON exit-status object to file descriptor N (0 disables)")
	cmd.Flags().BoolVar(&remoteJSONErrors, "remote-json-errors", false, "emit structured JSON error envelope on stderr for pre-exec CLI failures")
	_ = cmd.Flags().MarkHidden("remote-json-errors")
	cmd.Flags().BoolVar(&watchdogStdin, "watchdog-stdin", false, "treat host stdin EOF as an immediate disconnect signal for --kill-on-exit")
	_ = cmd.Flags().MarkHidden("watchdog-stdin")
	return cmd
}

type execCommandOptions struct {
	RuntimeFlag      string
	Workdir          string
	Host             string
	EnvFlags         []string
	StdinFlag        bool
	TTY              bool
	LeaseOwner       string
	KillOnExit       bool
	RemoteJSONErrors bool
	WatchdogStdin    bool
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
	effectiveKillOnExit := opts.KillOnExit
	if !cmd.Flags().Changed("kill-on-exit") && cleanLeaseOwner != "" {
		effectiveKillOnExit = true
	}
	if isRemoteHost(opts.Host) {
		sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(opts.Host)
		remoteArgs := []string{"exec", sessionRef}
		if opts.RuntimeFlag != "" {
			remoteArgs = append(remoteArgs, "--runtime", opts.RuntimeFlag)
		}
		if opts.Workdir != "" {
			remoteArgs = append(remoteArgs, "--workdir", opts.Workdir)
		}
		for _, envEntry := range opts.EnvFlags {
			remoteArgs = append(remoteArgs, "--env", envEntry)
		}
		if opts.StdinFlag {
			remoteArgs = append(remoteArgs, "--stdin")
		}
		if opts.TTY {
			remoteArgs = append(remoteArgs, "--tty")
		}
		if cleanLeaseOwner != "" {
			remoteArgs = append(remoteArgs, "--lease", cleanLeaseOwner)
		}
		if cmd.Flags().Changed("kill-on-exit") {
			if opts.KillOnExit {
				remoteArgs = append(remoteArgs, "--kill-on-exit")
			} else {
				remoteArgs = append(remoteArgs, "--kill-on-exit=false")
			}
		}
		remoteArgs = append(remoteArgs, "--remote-json-errors")
		useWatchdogStdin := effectiveKillOnExit && !opts.StdinFlag && !opts.TTY
		if useWatchdogStdin {
			remoteArgs = append(remoteArgs, "--watchdog-stdin")
		}
		remoteArgs = append(remoteArgs, "--")
		remoteArgs = append(remoteArgs, execCmd...)

		dispatchCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stopSignals()

		remoteStdin := a.stdin
		if useWatchdogStdin {
			keepPr, keepPw, pipeErr := os.Pipe()
			if pipeErr != nil {
				return false, fmt.Errorf("create remote watchdog pipe: %w", pipeErr)
			}
			var closeKeepPwOnce sync.Once
			closeKeepPw := func() {
				closeKeepPwOnce.Do(func() {
					_ = keepPw.Close()
				})
			}
			dispatchDone := make(chan struct{})
			go func() {
				select {
				case <-dispatchCtx.Done():
					closeKeepPw()
				case <-dispatchDone:
				}
			}()
			defer func() {
				close(dispatchDone)
				closeKeepPw()
				_ = keepPr.Close()
			}()
			remoteStdin = keepPr
		}

		dispatchErr := a.dispatchRemoteWithOptionsIO(dispatchCtx, sshTarget, opts.TTY, forwardAgent, remoteArgs, remoteStdin, a.out)
		if dispatchErr == nil {
			return true, nil
		}
		var exitErr ExitError
		if _, isCLI := extractCLIError(dispatchErr); !isCLI && errors.As(dispatchErr, &exitErr) && exitErr.Code > 0 {
			return true, dispatchErr
		}
		return false, dispatchErr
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

	var execID string
	if cleanLeaseOwner != "" || effectiveKillOnExit {
		execID, err = newUUIDv4()
		if err != nil {
			return false, err
		}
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
	if session.Status == sessionStatusRemoving {
		unlockSession()
		return false, formatSessionLookupError(sessionRef, errSessionNotFound)
	}

	sessionDir := sessionDirForRecord(stateRoot, session)
	sessionLabel := strings.TrimSpace(session.Name)
	if sessionLabel == "" {
		sessionLabel = session.ID
	}
	if cleanLeaseOwner != "" {
		lease, leaseErr := acquireExecLease(sessionDir, sessionLabel, cleanLeaseOwner, execID)
		if leaseErr != nil {
			unlockSession()
			return false, leaseErr
		}
		defer lease.Release()
	}

	if cleanLeaseOwner != "" {
		execPIDsDir := sessionExecPIDsDir(stateRoot, session)
		tracked, _, scanErr := scanTrackedExecPIDs(execPIDsDir, "")
		if scanErr != nil {
			unlockSession()
			return false, scanErr
		}
		if len(tracked) > 0 {
			checkRT, rtErr := a.resolveSessionRuntime(cmd.Context(), cfg, session, opts.RuntimeFlag)
			if rtErr != nil {
				unlockSession()
				return false, classifyRuntimeResolveError(rtErr)
			}
			if availErr := checkRT.Available(cmd.Context()); availErr != nil {
				unlockSession()
				return false, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
			}
			if liveErr := checkNoLiveTrackedExecPIDs(cmd.Context(), checkRT, session.ContainerName, execPIDsDir, sessionLabel); liveErr != nil {
				unlockSession()
				return false, liveErr
			}
		}
	}
	rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, opts.RuntimeFlag, a.errOut)
	unlockSession()
	if err != nil {
		return false, err
	}

	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	defer stopRelay()
	stopWatcher := a.maybeStartControlSpoolWatcher(cmd.Context(), cfg, store, rt, session)
	defer stopWatcher()

	targetDir := session.ContainerProjectPath
	if strings.TrimSpace(opts.Workdir) != "" {
		targetDir = strings.TrimSpace(opts.Workdir)
	}
	interactive := opts.StdinFlag || opts.TTY
	useTTY := opts.TTY && isTerminalReader(a.stdin)
	execInteractive := interactive
	var stdin io.Reader
	if interactive {
		stdin = a.stdin
	}

	containerCmd := execCmd
	var execPIDsDir string
	var watchdogWritePipe *os.File
	var closeWatchdogOnce sync.Once
	closeWatchdogWrite := func() {
		closeWatchdogOnce.Do(func() {
			if watchdogWritePipe != nil {
				_ = watchdogWritePipe.Close()
			}
		})
	}
	if effectiveKillOnExit {
		execPIDsDir = sessionExecPIDsDir(stateRoot, session)
		if err := os.MkdirAll(execPIDsDir, 0o700); err != nil {
			return false, fmt.Errorf("create exec pids directory %s: %w", execPIDsDir, err)
		}
		if !interactive && !useTTY {
			pr, pw, pipeErr := os.Pipe()
			if pipeErr != nil {
				return false, fmt.Errorf("create exec watchdog pipe: %w", pipeErr)
			}
			watchdogWritePipe = pw
			defer func() {
				closeWatchdogWrite()
				_ = pr.Close()
			}()
			stdin = pr
			execInteractive = true
			containerCmd = wrapExecCommandForProcessGroupWithWatchdog(execID, execCmd)
		} else {
			containerCmd = wrapExecCommandForProcessGroup(execID, execCmd, useTTY)
		}
	}

	sigCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSignals()
	execCtx, cancelExec := context.WithCancel(sigCtx)
	defer cancelExec()

	execDone := make(chan struct{})
	if opts.WatchdogStdin && !opts.StdinFlag && !opts.TTY && a.stdin != nil {
		go func() {
			_, _ = io.Copy(io.Discard, a.stdin)
			select {
			case <-execDone:
				return
			default:
				closeWatchdogWrite()
				cancelExec()
			}
		}()
	}

	execErr := rt.Exec(execCtx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       targetDir,
		Env:           appendExecSSHEnv(cfg, rt, session, resolvedEnv, relaySock),
		Command:       containerCmd,
		Interactive:   execInteractive,
		TTY:           useTTY,
	}, stdin, a.out, a.errOut)
	close(execDone)

	if effectiveKillOnExit {
		pidName := execID + ".pid"
		if execRoot, rootErr := openRealDirRoot(execPIDsDir, "exec pids directory"); rootErr == nil {
			keepPIDFile := false
			if execCtx.Err() != nil {
				if pid, pidErr := readTrackedPIDFileInRoot(execRoot, pidName); pidErr == nil {
					if cleanupErr := cleanupContainerProcessGroup(rt, session.ContainerName, pid); cleanupErr != nil {
						keepPIDFile = true
						a.verbosef("cleanup of tracked exec process group %d failed; retaining pid file %s: %v", pid, filepath.Join(execPIDsDir, pidName), cleanupErr)
					}
				}
			}
			if !keepPIDFile {
				_ = execRoot.Remove(pidName)
			}
			_ = execRoot.Remove(pidName + ".eof")
			_ = execRoot.Close()
		}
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
	var host string
	var allHosts bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List work sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if allHosts {
				if cmd.Flags().Changed("host") || strings.TrimSpace(host) != "" {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--all-hosts cannot be combined with --host", nil)
				}
				return a.runAllHostsList(cmd.Context(), jsonOutput)
			}
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"list"}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), sshTarget, sshTarget, forwardAgent, remoteArgs)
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

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&allHosts, "all-hosts", false, "query local and all configured remote hosts in parallel")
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

func checkSessionSafeToRemove(ctx context.Context, session sessionRecord) error {
	return checkSessionSafeToRemoveInDir(ctx, "", session)
}

func checkSessionSafeToRemoveInDir(ctx context.Context, sessionDir string, session sessionRecord) error {
	isolationMode := effectiveRepoGitIsolationMode(session)
	var reasons []string
	for _, repo := range sessionReposForSnapshot(session) {
		checkedRepo := repo
		if strings.TrimSpace(session.RepoPath) != "" && strings.TrimSpace(repo.WorktreePath) != "" {
			canonicalRoot, rel, err := resolveSessionWorktreeRel(session.RepoPath, repo.WorktreePath)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					reasons = append(reasons, fmt.Sprintf("%s: unsafe worktree path (%v)", repo.Name, err))
					continue
				}
			} else if rel == "." {
				checkedRepo.WorktreePath = canonicalRoot
			} else {
				checkedRepo.WorktreePath = filepath.Join(canonicalRoot, rel)
			}
		}
		if _, err := os.Stat(checkedRepo.WorktreePath); errors.Is(err, os.ErrNotExist) {
			continue
		}
		st, err := inspectRepoGitStatus(ctx, isolationMode, checkedRepo, session.BaseCommit)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: unable to inspect git status (%v)", repo.Name, err))
			continue
		}
		var repoReasons []string
		if st.Dirty {
			repoReasons = append(repoReasons, fmt.Sprintf("uncommitted changes (staged:%d unstaged:%d untracked:%d)", st.Staged, st.Unstaged, st.Untracked))
		}
		if st.Ahead > 0 {
			repoReasons = append(repoReasons, fmt.Sprintf("%d unpushed commit(s)", st.Ahead))
		}
		if isolationMode == isolationPrivate {
			repoReasons = append(repoReasons, inspectPrivateRepoUnsavedRefs(ctx, checkedRepo, session.BaseCommit, st)...)
		}
		if len(repoReasons) > 0 {
			reasons = append(reasons, fmt.Sprintf("%s: %s", repo.Name, strings.Join(repoReasons, ", ")))
		}
	}
	if strings.TrimSpace(sessionDir) != "" && session.WorkspaceMode == workspaceModeWorkspace {
		cfChanges, cfErr := inspectWorkspaceControlFileChanges(sessionDir, session)
		if cfErr != nil {
			reasons = append(reasons, fmt.Sprintf("workspace control files: unable to inspect (%v)", cfErr))
		} else if cfChanges.Dirty() {
			var parts []string
			if len(cfChanges.Added) > 0 {
				parts = append(parts, fmt.Sprintf("added:%d", len(cfChanges.Added)))
			}
			if len(cfChanges.Modified) > 0 {
				parts = append(parts, fmt.Sprintf("modified:%d", len(cfChanges.Modified)))
			}
			if len(cfChanges.Deleted) > 0 {
				parts = append(parts, fmt.Sprintf("deleted:%d", len(cfChanges.Deleted)))
			}
			reasons = append(reasons, fmt.Sprintf("workspace control files (%s: %s)", strings.Join(parts, " "), strings.Join(cfChanges.AllChanged(), ", ")))
		}
	}
	if strings.TrimSpace(sessionDir) != "" {
		ciChanges, ciErr := inspectCopiedIgnoredFileChanges(ctx, sessionDir, session)
		if ciErr != nil {
			reasons = append(reasons, fmt.Sprintf("copied ignored files: unable to inspect (%v)", ciErr))
		} else if ciChanges.Dirty() {
			var parts []string
			if len(ciChanges.Added) > 0 {
				parts = append(parts, fmt.Sprintf("added:%d", len(ciChanges.Added)))
			}
			if len(ciChanges.Modified) > 0 {
				parts = append(parts, fmt.Sprintf("modified:%d", len(ciChanges.Modified)))
			}
			if len(ciChanges.Deleted) > 0 {
				parts = append(parts, fmt.Sprintf("deleted:%d", len(ciChanges.Deleted)))
			}
			reasons = append(reasons, fmt.Sprintf("copied ignored files (%s: %s)", strings.Join(parts, " "), strings.Join(ciChanges.AllChanged(), ", ")))
		}
	}
	if len(reasons) > 0 {
		return newCLIError(ExitPolicyRefused, ErrCodeDirtyWorktree, fmt.Sprintf("refusing to remove session %q with unsaved work (%s); commit/push or pass --force to remove anyway", session.Name, strings.Join(reasons, "; ")), nil)
	}
	return nil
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
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"rm", args[0]}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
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

			// Reload under per-session lock so AttachedRepos and existence reflect
			// any concurrent attaches or removals.
			session, err = store.getSession(cmd.Context(), session.ID)
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			resumingRemoval := session.Status == sessionStatusRemoving

			sessionDir := sessionDirForRecord(stateRoot, session)
			if !force && !resumingRemoval {
				if err := checkSessionSafeToRemoveInDir(cmd.Context(), sessionDir, session); err != nil {
					return err
				}
				// Stop a running container before removing it, then re-verify the
				// now-quiescent workspace so edits flushed during shutdown are never lost.
				stopped, stopRT, stopErr := a.stopSessionContainerIfRunning(cmd.Context(), cfg, session, runtimeFlag)
				if stopErr != nil {
					return stopErr
				}
				if stopped {
					if recheckErr := checkSessionSafeToRemoveInDir(cmd.Context(), sessionDir, session); recheckErr != nil {
						_ = store.updateSessionStatus(cmd.Context(), session.ID, sessionStatusStopped, time.Now())
						return recheckErr
					}
				}
				if stopRT != nil {
					if err := stopRT.Remove(cmd.Context(), session.ContainerName); err != nil {
						return err
					}
				}
			} else {
				if err := a.removeSessionContainer(cmd.Context(), cfg, session, runtimeFlag, force || resumingRemoval); err != nil {
					return err
				}
			}
			a.unregisterSessionPitchfork(cmd.Context(), cfg, session)

			for _, repo := range session.AttachedRepos {
				if err := removeAttachedRepo(cmd.Context(), session, repo); err != nil && !force {
					return fmt.Errorf("remove worktree %s: %w", repo.WorktreePath, err)
				}
				if deleteBranch && !isPrivateIsolationSession(session) {
					branchCreated := repo.wasBranchCreated(session)
					if !branchCreated && !force {
						_, _ = fmt.Fprintf(a.errOut, "Skipping deletion of pre-existing branch %q in %s (not created by this session; pass --force to delete)\n", repo.Branch, repo.Name)
					} else {
						forceDeleteBranch := force
						if !forceDeleteBranch && branchCreated {
							baseCommit := strings.TrimSpace(repo.BaseCommit)
							if baseCommit == "" && len(session.AttachedRepos) == 1 {
								baseCommit = strings.TrimSpace(session.BaseCommit)
							}
							if baseCommit != "" && strings.TrimSpace(repo.SourcePath) != "" && strings.TrimSpace(repo.Branch) != "" {
								if tip, tipErr := gitResolveCommit(cmd.Context(), repo.SourcePath, "refs/heads/"+repo.Branch); tipErr == nil && tip == baseCommit {
									forceDeleteBranch = true
								}
							}
						}
						if err := deleteLocalGitBranch(cmd.Context(), repo.SourcePath, repo.Branch, forceDeleteBranch); err != nil && !force {
							_, _ = fmt.Fprintf(a.errOut, "Warning: kept branch %q in %s (%v); delete it manually with git branch -D %s if no longer needed\n", repo.Branch, repo.Name, err, repo.Branch)
						}
					}
				}
			}

			// Mark status = "removing" in SQLite BEFORE releasing .session.lock so any
			// concurrent exec/resume/attach waiting on .session.lock immediately sees
			// the session is gone upon reloading under lock without lock-order inversion.
			if !resumingRemoval {
				if err := store.updateSessionStatus(cmd.Context(), session.ID, sessionStatusRemoving, time.Now()); err != nil && !errors.Is(err, errSessionNotFound) {
					return err
				}
			}
			// Release per-session lock file before removing the session directory
			// and before acquiring global .sessions.lock for final row deletion.
			releaseSessionLock()
			if err := removeAllWithRetry(sessionDir); err != nil && !force {
				return fmt.Errorf("remove session directory %s: %w", sessionDir, err)
			}
			cleanupSessionSSHRelayDir(stateRoot, session)

			unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
			if err != nil {
				return err
			}
			delErr := store.deleteSession(cmd.Context(), session.ID)
			if delErr == nil {
				_, delErr = store.appendEvent(cmd.Context(), session.ID, session.Name, eventSessionRemoved, map[string]any{
					"force":         force,
					"delete_branch": deleteBranch,
				})
			}
			unlockSessions()
			if delErr != nil {
				if errors.Is(delErr, errSessionNotFound) {
					return formatSessionLookupError(args[0], delErr)
				}
				return delErr
			}
			_, _ = fmt.Fprintf(a.out, "Removed session %s\n", session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "remove even with uncommitted changes/unpushed commits and ignore cleanup errors (also force-deletes branches with --delete-branch)")
	cmd.Flags().BoolVar(&deleteBranch, "delete-branch", false, "delete local Git branches created for attached worktrees")
	return cmd
}

func (a *App) newPruneCommand() *cobra.Command {
	var host string
	var dryRun bool
	var jsonOutput bool
	var depsOlderThan string
	var allDeps bool

	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Clean up stale sessions whose workspace directory is missing and expired dependency caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"prune"}
				if dryRun {
					remoteArgs = append(remoteArgs, "--dry-run")
				}
				if strings.TrimSpace(depsOlderThan) != "" {
					remoteArgs = append(remoteArgs, "--deps-older-than", strings.TrimSpace(depsOlderThan))
				}
				if allDeps {
					remoteArgs = append(remoteArgs, "--all-deps")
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

			stateRoot, err := cfg.StateRootPath()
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

			items := make([]pruneReportItem, 0)
			for _, candidate := range sessions {
				item, matched, pruneErr := a.pruneCandidateSession(cmd.Context(), cfg, store, stateRoot, candidate, dryRun)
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

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview stale sessions and cached dependencies without deleting them")
	cmd.Flags().StringVar(&depsOlderThan, "deps-older-than", "", "override TTL for pruning cached dependencies (e.g. 14d, 72h, 30m)")
	cmd.Flags().BoolVar(&allDeps, "all-deps", false, "prune all cached dependency entries including the most recently used entry per target")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

// detectStaleSessionReason treats only sessions whose host workspace directory
// is missing as stale. A missing container is NOT stale because `work resume`
// recreates it on demand without losing worktree changes.
func detectStaleSessionReason(session sessionRecord) string {
	if _, err := os.Stat(session.RepoPath); errors.Is(err, os.ErrNotExist) {
		return "workspace directory missing"
	}
	return ""
}

func (a *App) stopSessionContainerIfRunning(
	ctx context.Context,
	cfg *Config,
	session sessionRecord,
	runtimeOverride string,
) (bool, containerRuntime, error) {
	if strings.TrimSpace(session.ContainerName) == "" {
		return false, nil, nil
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session, runtimeOverride)
	if err != nil {
		return false, nil, classifyRuntimeResolveError(err)
	}
	if availErr := rt.Available(ctx); availErr != nil {
		if session.Runtime == "" {
			return false, nil, nil
		}
		return false, nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return false, rt, err
	}
	if state == containerStateRunning {
		if err := rt.StopContainer(ctx, session.ContainerName); err != nil {
			return false, rt, err
		}
		return true, rt, nil
	}
	return false, rt, nil
}

func (a *App) pruneCandidateSession(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	candidate sessionRecord,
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
	if session.Status == sessionStatusRemoving {
		reason = "interrupted_removal"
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

	if session.Status != sessionStatusRemoving {
		if err := store.updateSessionStatus(ctx, session.ID, sessionStatusRemoving, time.Now()); err != nil && !errors.Is(err, errSessionNotFound) {
			return pruneReportItem{}, false, err
		}
	}
	_ = a.removeSessionContainer(ctx, cfg, session, "", true)
	a.unregisterSessionPitchfork(ctx, cfg, session)
	for _, repo := range session.AttachedRepos {
		_ = removeAttachedRepo(ctx, session, repo)
	}

	sessionDir := sessionDirForRecord(stateRoot, session)
	releaseSessionLock()
	_ = removeAllWithRetry(sessionDir)
	cleanupSessionSSHRelayDir(stateRoot, session)

	unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
	if err != nil {
		return pruneReportItem{}, false, err
	}
	delErr := store.deleteSession(ctx, session.ID)
	if errors.Is(delErr, errSessionNotFound) {
		unlockSessions()
		return pruneReportItem{}, false, nil
	}
	if delErr == nil {
		_, delErr = store.appendEvent(ctx, session.ID, session.Name, eventSessionRemoved, map[string]any{
			"pruned": true,
			"reason": reason,
		})
	}
	unlockSessions()
	if delErr != nil {
		return pruneReportItem{}, false, delErr
	}
	return item, true, nil
}

func (a *App) removeSessionContainer(ctx context.Context, cfg *Config, session sessionRecord, runtimeOverride string, force bool) error {
	if strings.TrimSpace(session.ContainerName) == "" {
		return nil
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session, runtimeOverride)
	if err != nil {
		classified := classifyRuntimeResolveError(err)
		if force && ExitCodeForError(classified) == ExitRuntimeUnavailable {
			return nil
		}
		return classified
	}
	if availErr := rt.Available(ctx); availErr != nil {
		if force || session.Runtime == "" {
			return nil
		}
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil && !force {
		return err
	}
	return nil
}

func stoppedContainerNeedsRecreateForOS(
	ctx context.Context,
	goos string,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	hostHome string,
) bool {
	if session.ContainerSpecVersion < currentContainerSpecVersion {
		return true
	}
	if !isPrivateIsolationSession(session) {
		for _, repo := range session.AttachedRepos {
			if strings.TrimSpace(repo.GitDir) == "" {
				continue
			}
			if rt.Name() == runtimeApple {
				return true
			}
			mounted, mountErr := rt.HasMount(ctx, session.ContainerName, repo.GitDir)
			if mountErr != nil || !mounted {
				return true
			}
		}
	}
	if isLinuxDockerSSHRelay(goos, rt.Name(), sessionSSHEnabled(cfg, session)) {
		mounted, mountErr := rt.HasMount(ctx, session.ContainerName, containerSSHRelayDir)
		if mountErr != nil || !mounted {
			return true
		}
	}
	if session.WorkspaceMode == workspaceModeWorkspace && len(session.AttachedRepos) > 0 {
		repoNames := make([]string, 0, len(session.AttachedRepos))
		for _, repo := range session.AttachedRepos {
			repoNames = append(repoNames, repo.Name)
		}
		for _, target := range requiredTranscriptMountTargetsForRepos(cfg, session, hostHome, repoNames) {
			mounted, mountErr := rt.HasMount(ctx, session.ContainerName, target)
			if mountErr != nil || !mounted {
				return true
			}
		}
	}
	return false
}

func (a *App) ensureSessionContainerRunning(ctx context.Context, cfg *Config, store *stateStore, session *sessionRecord, runtimeOverride string, buildOut io.Writer) (containerRuntime, error) {
	return a.ensureSessionContainerRunningForOS(ctx, runtime.GOOS, cfg, store, session, runtimeOverride, buildOut)
}

func (a *App) ensureSessionContainerRunningForOS(ctx context.Context, goos string, cfg *Config, store *stateStore, session *sessionRecord, runtimeOverride string, buildOut io.Writer) (containerRuntime, error) {
	rt, err := a.resolveSessionRuntime(ctx, cfg, *session, runtimeOverride)
	if err != nil {
		return nil, classifyRuntimeResolveError(err)
	}
	if err := rt.Available(ctx); err != nil {
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return nil, err
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	hostHome, _ := os.UserHomeDir()

	sessionDir := sessionDirForRecord(stateRoot, *session)
	detachedOverlays, overlayErr := detectDetachedReadOnlyOverlays(sessionDir)
	if overlayErr != nil {
		a.verbosef("read-only overlay inode check failed for %s: %v", session.ID, overlayErr)
	}

	var started bool
	var recreateContainer bool
	var removeBeforeRecreate bool
	var projectCfg ProjectConfig
	var projectCfgLoaded bool
	switch state {
	case containerStateRunning:
		if session.ContainerSpecVersion < currentContainerSpecVersion {
			label := strings.TrimSpace(session.Name)
			if label == "" {
				label = session.ID
			}
			return nil, newCLIError(
				ExitPolicyRefused,
				ErrCodeRestartRequired,
				fmt.Sprintf(
					"running container %s for session %q was created with an older container spec (v%d < v%d); run `work stop %s && work resume %s` to recreate it with current security mounts",
					session.ContainerName,
					label,
					session.ContainerSpecVersion,
					currentContainerSpecVersion,
					label,
					label,
				),
				nil,
			)
		}
		needsRecreate := false
		var pendingMountRepoNames []string
		for _, repo := range session.AttachedRepos {
			if !repo.PendingMountCheck {
				continue
			}
			pendingMountRepoNames = append(pendingMountRepoNames, repo.Name)
			if isPrivateIsolationSession(*session) || strings.TrimSpace(repo.GitDir) == "" {
				continue
			}
			if rt.Name() == runtimeApple {
				needsRecreate = true
				break
			}
			mounted, mountErr := rt.HasMount(ctx, session.ContainerName, repo.GitDir)
			if mountErr != nil || !mounted {
				needsRecreate = true
				break
			}
			if gitDirHasWorktreeConfigEnabled(ctx, repo.GitDir) {
				needsRecreate = true
				break
			}
		}
		if !needsRecreate && len(pendingMountRepoNames) > 0 {
			for _, target := range requiredTranscriptMountTargetsForRepos(cfg, *session, hostHome, pendingMountRepoNames) {
				mounted, mountErr := rt.HasMount(ctx, session.ContainerName, target)
				if mountErr != nil || !mounted {
					needsRecreate = true
					break
				}
			}
		}
		if !needsRecreate && len(detachedOverlays) > 0 {
			sessionLabel := strings.TrimSpace(session.Name)
			if sessionLabel == "" {
				sessionLabel = session.ID
			}
			execPIDsDir := sessionExecPIDsDir(stateRoot, *session)
			if liveErr := checkNoLiveTrackedExecPIDs(ctx, rt, session.ContainerName, execPIDsDir, sessionLabel); liveErr != nil {
				_, _ = fmt.Fprintf(
					a.errOut,
					"warning: read-only overlay changed on host and detached (%s); active execs are running so container %s was not restarted (run 'work stop %s && work resume %s' when idle to re-apply)\n",
					strings.Join(detachedOverlays, ", "),
					session.ContainerName,
					sessionLabel,
					sessionLabel,
				)
			} else {
				a.verbosef("read-only overlay changed on host (%s); recreating container %s", strings.Join(detachedOverlays, ", "), session.ContainerName)
				needsRecreate = true
			}
		}
		if needsRecreate {
			removeBeforeRecreate = true
			recreateContainer = true
		} else {
			session.UpdatedAt = time.Now()
			if _, err := writeSessionManifest(stateRoot, cfg, *session); err != nil {
				return nil, err
			}
		}
	case containerStateStopped:
		needsRecreate := len(detachedOverlays) > 0 || stoppedContainerNeedsRecreateForOS(ctx, goos, cfg, rt, *session, hostHome)
		if needsRecreate {
			removeBeforeRecreate = true
			recreateContainer = true
		} else {
			session.UpdatedAt = time.Now()
			if _, err := writeSessionManifest(stateRoot, cfg, *session); err != nil {
				return nil, err
			}
			// Prepare Linux SSH relay dir BEFORE docker start so the Docker daemon
			// never auto-creates a missing /tmp/work-ssh-<uid>/<shortID> as root:root
			// after a host reboot.
			if _, err := prepareLinuxSSHRelayDir(goos, rt.Name(), sessionSSHEnabled(cfg, *session), stateRoot, *session); err != nil {
				return nil, err
			}
			if err := rt.EnsureStarted(ctx, session.ContainerName); err != nil {
				return nil, err
			}
			started = true
		}
	default:
		recreateContainer = true
	}

	if recreateContainer {
		var rawProjectCfg []byte
		if strings.TrimSpace(session.SourcePath) != "" {
			projectCfg, rawProjectCfg, _, err = loadProjectConfigWithRaw(session.SourcePath)
			if err != nil {
				return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
			}
			projectCfgLoaded = true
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
		if removeBeforeRecreate {
			if err := rt.Remove(ctx, session.ContainerName); err != nil {
				return nil, err
			}
		}
		if err := startSessionContainer(ctx, rt, stateRoot, *session, spec); err != nil {
			return nil, err
		}
		session.ContainerSpecVersion = currentContainerSpecVersion
		session.UpdatedAt = time.Now()
		if err := store.updateSessionContainerSpecVersion(ctx, session.ID, session.ContainerSpecVersion, session.UpdatedAt); err != nil {
			return nil, err
		}
		started = true
	}

	rollbackStartedContainer := func() {
		if !started {
			return
		}
		cleanCtx, cancel := newRollbackContext(ctx)
		defer cancel()
		_ = rt.StopContainer(cleanCtx, session.ContainerName)
		session.Status = sessionStatusStopped
		_ = store.updateSessionStatus(cleanCtx, session.ID, sessionStatusStopped, time.Now())
	}

	var pendingPrepRepos []attachedRepo
	var pendingDepsRepos []attachedRepo
	hasPendingMountCheck := false
	for _, repo := range session.AttachedRepos {
		if repo.PendingPrep {
			pendingPrepRepos = append(pendingPrepRepos, repo)
			if !repo.PendingNoDeps {
				pendingDepsRepos = append(pendingDepsRepos, repo)
			}
		}
		if repo.PendingMountCheck {
			hasPendingMountCheck = true
		}
	}
	if len(pendingPrepRepos) > 0 {
		if len(pendingDepsRepos) > 0 {
			if err := a.cacheDepsForAttachedReposWithStore(ctx, cfg, store, rt, *session, pendingDepsRepos, false, false); err != nil {
				rollbackStartedContainer()
				return nil, wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
			}
		}
		if err := a.runOnAttachHooks(ctx, cfg, store, rt, *session, pendingPrepRepos); err != nil {
			rollbackStartedContainer()
			return nil, wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
		}
		for i := range session.AttachedRepos {
			session.AttachedRepos[i].PendingPrep = false
			session.AttachedRepos[i].PendingNoDeps = false
			session.AttachedRepos[i].PendingMountCheck = false
		}
		session.UpdatedAt = time.Now()
		if err := store.updateSessionAttachedRepos(ctx, session.ID, session.AttachedRepos, session.UpdatedAt); err != nil {
			rollbackStartedContainer()
			return nil, err
		}
	} else if hasPendingMountCheck {
		for i := range session.AttachedRepos {
			session.AttachedRepos[i].PendingMountCheck = false
		}
		session.UpdatedAt = time.Now()
		if err := store.updateSessionAttachedRepos(ctx, session.ID, session.AttachedRepos, session.UpdatedAt); err != nil {
			rollbackStartedContainer()
			return nil, err
		}
	}

	if started {
		if !projectCfgLoaded && strings.TrimSpace(session.SourcePath) != "" {
			projectCfg, _, err = loadProjectConfig(session.SourcePath)
			if err != nil {
				rollbackStartedContainer()
				return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
			}
		}
		if err := a.runOnStartHooks(ctx, cfg, store, rt, *session, projectCfg); err != nil {
			rollbackStartedContainer()
			return nil, wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
		}
	}

	session.Status = sessionStatusRunning
	session.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(ctx, session.ID, session.Status, session.UpdatedAt); err != nil {
		return nil, err
	}
	_ = a.inspectSessionPublishedPorts(ctx, cfg, rt, *session, true, false)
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
	if errors.Is(err, errSessionNotFound) {
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", ref), err)
	}
	if errors.Is(err, errSessionAmbiguous) {
		return newCLIError(ExitConflict, ErrCodeConflict, err.Error(), err)
	}
	return err
}
