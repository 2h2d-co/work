package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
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
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return func() {}, nil
	}
	return acquireFileLock(filepath.Join(dir, ".session.lock"))
}

func parseLabelFlags(raw []string) (map[string]string, error) {
	labels := make(map[string]string, len(raw))
	for _, entry := range raw {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("invalid --label %q; expected KEY=VALUE", entry)
		}
		key := strings.TrimSpace(entry[:eq])
		val := entry[eq+1:]
		if key == "" {
			return nil, fmt.Errorf("invalid --label %q; label key must not be empty", entry)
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
		return "", fmt.Errorf("unsupported --if-exists policy %q; expected error or reuse", policy)
	}
}

func resolveExecEnvFlags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	result := make([]string, 0, len(raw))
	for _, entry := range raw {
		if strings.TrimSpace(entry) == "" || strings.HasPrefix(entry, "=") {
			return nil, fmt.Errorf("invalid --env %q; expected KEY=VALUE or KEY", entry)
		}
		if eq := strings.IndexByte(entry, '='); eq > 0 {
			key := strings.TrimSpace(entry[:eq])
			if key == "" {
				return nil, fmt.Errorf("invalid --env %q; key must not be empty", entry)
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
				return err
			}
			if err := validateIsolationMode("--isolation", isolationFlag, true); err != nil {
				return err
			}
			effectiveNoDeps := noDeps || noSeedLegacy

			optionalCfg := a.loadOptionalConfig()
			rName, rWS, rWSRoot, rRepos, rRuntime, rHost, forwardAgent := resolveOnAliases(
				optionalCfg, name, workspacePath, workspaceRoot, repos, runtimeFlag, host,
			)
			if isRemoteHost(rHost) {
				remoteArgs := buildOnRemoteArgs(onRemoteArgsSpec{
					Name:          rName,
					WorkspacePath: rWS,
					WorkspaceRoot: rWSRoot,
					Repos:         rRepos,
					Branch:        branch,
					BaseRef:       baseRef,
					MountPath:     mountPath,
					RuntimeFlag:   rRuntime,
					IsolationFlag: strings.TrimSpace(isolationFlag),
					CopyEnv:       copyEnv,
					NoDeps:        effectiveNoDeps,
					IfExists:      ifExists,
					Owner:         owner,
					Labels:        labelFlags,
					Ports:         portFlags,
					Pitchfork:     pitchforkProxy,
					Profile:       profile,
					Offline:       offline,
					Detach:        detach,
					JSONOutput:    jsonOutput,
					TrailingCmd:   trailingCmd,
				})
				if jsonOutput {
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), rHost, rHost, forwardAgent, remoteArgs)
				}
				interactive := !detach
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
			}, detach, jsonOutput, trailingCmd)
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
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print session details as JSON (implies --detach unless a command is given)")
	return cmd
}

type onRemoteArgsSpec struct {
	Name          string
	WorkspacePath string
	WorkspaceRoot bool
	Repos         []string
	Branch        string
	BaseRef       string
	MountPath     string
	RuntimeFlag   string
	IsolationFlag string
	CopyEnv       bool
	NoDeps        bool
	IfExists      string
	Owner         string
	Labels        []string
	Ports         []string
	Pitchfork     bool
	Profile       string
	Offline       bool
	Detach        bool
	JSONOutput    bool
	TrailingCmd   []string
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
	}
	if spec.Detach {
		args = append(args, "--detach")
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
			stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
			defer stopRelay()
			if err := rt.Exec(ctx, containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       session.ContainerProjectPath,
				Command:       trailingCmd,
			}, nil, a.errOut, a.errOut); err != nil {
				return err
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

	stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	defer stopRelay()

	execCmd := trailingCmd
	if len(execCmd) == 0 {
		execCmd = []string{session.Shell, "-l"}
	}
	return rt.Exec(ctx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       session.ContainerProjectPath,
		Command:       execCmd,
		Interactive:   true,
		TTY:           isTerminalReader(a.stdin),
	}, a.stdin, a.out, a.errOut)
}

func (a *App) reuseExistingSession(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	existingID string,
	runtimeOverride string,
	detach bool,
	jsonOutput bool,
	trailingCmd []string,
) error {
	buildOut := a.out
	if jsonOutput {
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
	rt, err := a.ensureSessionContainerRunning(ctx, cfg, store, &session, runtimeOverride, buildOut)
	unlockSession()
	if err != nil {
		return err
	}
	ports := a.inspectSessionPublishedPorts(ctx, cfg, rt, session, false, false)
	return a.finishOnSession(ctx, cfg, rt, session, ports, true, detach, jsonOutput, trailingCmd)
}

func (a *App) runOnLocal(ctx context.Context, cfg *Config, opts sessionCreateOptions, detach bool, jsonOutput bool, trailingCmd []string) error {
	if _, err := resolveProfile(cfg, opts.Profile); err != nil {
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

	// Fast-path check for --if-exists reuse before workspace detection / image build.
	if existing, found, err := store.findSessionByName(ctx, opts.Name); err != nil {
		return err
	} else if found {
		if opts.IfExists == ifExistsReuse {
			return a.reuseExistingSession(ctx, cfg, store, stateRoot, existing.ID, opts.RuntimeOverride, detach, jsonOutput, trailingCmd)
		}
		return fmt.Errorf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name)
	}

	target, err := detectWorkspaceTarget(ctx, opts.WorkspacePath, opts.ForceWorkspaceRoot)
	if err != nil {
		return err
	}
	projectCfg, rawProjectCfg, _, err := loadProjectConfigWithRaw(target.SourcePath)
	if err != nil {
		return err
	}
	if err := enforceProjectConfigTrustIfNeeded(ctx, store, cfg, target.SourcePath, projectCfg, rawProjectCfg); err != nil {
		return err
	}

	runtimeRequested, image, shell, _, _ := resolveEffectiveContainerSettings(cfg, projectCfg, opts.RuntimeOverride)
	rt, err := a.resolveRuntime(ctx, runtimeRequested)
	if err != nil {
		return err
	}
	if err := rt.Available(ctx); err != nil {
		return err
	}

	buildOut := a.out
	if jsonOutput {
		buildOut = a.errOut
	}
	if err := a.ensureImageReady(ctx, rt, cfg, image, target.SourcePath, projectCfg, buildOut); err != nil {
		return err
	}

	// Serialize name reservation and session creation via <stateRoot>/.sessions.lock.
	unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
	if err != nil {
		return err
	}

	if existing, found, err := store.findSessionByName(ctx, opts.Name); err != nil {
		unlockSessions()
		return err
	} else if found {
		unlockSessions()
		if opts.IfExists == ifExistsReuse {
			return a.reuseExistingSession(ctx, cfg, store, stateRoot, existing.ID, opts.RuntimeOverride, detach, jsonOutput, trailingCmd)
		}
		return fmt.Errorf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name)
	}

	session, project, sessionRoot, err := materializeSessionWorkspace(ctx, cfg, projectCfg, target, opts, rt.Name(), image, shell)
	if err != nil {
		unlockSessions()
		return err
	}

	cfgPorts, portErr := projectCfg.effectivePorts()
	if portErr != nil {
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		unlockSessions()
		return portErr
	}
	pfPorts, pfErr := discoverPitchforkPorts(collectSessionPitchforkSearchDirs(session)...)
	if pfErr != nil {
		a.verbosef("ignoring malformed pitchfork.toml during port discovery: %v", pfErr)
	}
	mergedPorts := mergePortSpecs(opts.Ports, cfgPorts, pfPorts)
	if err := saveSessionPorts(sessionRoot, mergedPorts); err != nil {
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		unlockSessions()
		return err
	}

	if err := store.createSession(ctx, project, session); err != nil {
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		unlockSessions()
		return err
	}

	// Acquire the per-session lock before releasing .sessions.lock so concurrent
	// `--if-exists reuse` or `work attach` callers wait until container setup finishes.
	unlockSession, lockErr := acquireFileLock(filepath.Join(sessionRoot, ".session.lock"))
	unlockSessions()
	if lockErr != nil {
		_ = store.deleteSession(ctx, session.ID)
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return lockErr
	}

	cleanupOnFailure := func(cause error) error {
		a.unregisterSessionPitchfork(ctx, cfg, session)
		_ = rt.Remove(ctx, session.ContainerName)
		_ = store.deleteSession(ctx, session.ID)
		unlockSession()
		cleanupSessionArtifacts(ctx, session, sessionRoot)
		return cause
	}

	if _, blockedEnv := projectCfg.effectiveEnvPassthrough(cfg.Container.EnvPassthrough); len(blockedEnv) > 0 {
		a.verbosef("ignoring work.toml env_passthrough keys not allowlisted in config.toml: %s", strings.Join(blockedEnv, ", "))
	}

	// Phase 1 (Host-first): Resolve dep targets and CoW-clone exact cache hits
	// into the worktree before starting/mounting the container.
	pendingDeps, err := a.prepareHostDepsForAttachedReposWithStore(ctx, cfg, store, rt, session, session.AttachedRepos, opts.NoDeps)
	if err != nil {
		return cleanupOnFailure(err)
	}

	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, session, hostHome)
	if err != nil {
		return cleanupOnFailure(err)
	}
	if err := rt.StartContainer(ctx, spec); err != nil {
		return cleanupOnFailure(err)
	}

	// Phase 2 (Post-start): Build and capture remaining cold-miss / near-hit
	// dependency targets inside the running container.
	if err := a.completeContainerDepsForSessionWithStore(ctx, cfg, store, rt, session, pendingDeps); err != nil {
		return cleanupOnFailure(err)
	}

	if err := a.runOnCreateHooks(ctx, cfg, store, rt, session, projectCfg); err != nil {
		return cleanupOnFailure(err)
	}
	if err := a.runOnAttachHooks(ctx, cfg, store, rt, session, session.AttachedRepos); err != nil {
		return cleanupOnFailure(err)
	}
	if err := a.runOnStartHooks(ctx, cfg, store, rt, session, projectCfg); err != nil {
		return cleanupOnFailure(err)
	}

	session.Status = sessionStatusRunning
	session.UpdatedAt = time.Now()
	if err := store.updateSessionStatus(ctx, session.ID, session.Status, session.UpdatedAt); err != nil {
		unlockSession()
		return err
	}
	ports := a.inspectSessionPublishedPorts(ctx, cfg, rt, session, true, opts.Pitchfork)
	unlockSession()

	return a.finishOnSession(ctx, cfg, rt, session, ports, false, detach, jsonOutput, trailingCmd)
}

func cleanupSessionArtifacts(ctx context.Context, session sessionRecord, sessionRoot string) {
	for _, repo := range session.AttachedRepos {
		_ = removeAttachedRepo(ctx, session, repo)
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

			// Serialize per-session attach mutations and reload current AttachedRepos
			// under lock so concurrent `work attach` calls cannot overwrite each other.
			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			defer unlockSession()

			session, err = store.getSession(cmd.Context(), session.ID)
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
			if _, err := writeSessionManifest(stateRoot, session); err != nil {
				return err
			}

			if len(newlyAttached) > 0 {
				var attachRT containerRuntime
				if rt, rtErr := a.resolveSessionRuntime(cmd.Context(), cfg, session, ""); rtErr == nil && rt.Available(cmd.Context()) == nil {
					attachRT = rt
				}

				// Phase 1 (Host-first): CoW-clone exact cache hits into newly attached
				// worktrees on the host immediately (even if the container is stopped
				// or before refreshing mounts).
				var pendingDeps []pendingDepTarget
				if !effectiveNoDeps && cfg.DepsAutoEnabled() {
					pendingDeps, err = a.prepareHostDepsForAttachedReposWithStore(cmd.Context(), cfg, store, attachRT, session, newlyAttached, effectiveNoDeps)
					if err != nil {
						return err
					}
				}

				var recreated bool
				if !noRestart {
					recreated, err = a.refreshRunningContainerMountsIfNeeded(cmd.Context(), cfg, &session, newlyAttached)
					if err != nil {
						return err
					}
				}

				// Phase 2 (Post-start): Build and capture remaining cold-miss / near-hit
				// targets inside the running container when available.
				if len(pendingDeps) > 0 && attachRT != nil {
					if err := a.completeContainerDepsForSessionWithStore(cmd.Context(), cfg, store, attachRT, session, pendingDeps); err != nil {
						return err
					}
				}

				if attachRT != nil {
					if state, stateErr := attachRT.InspectState(cmd.Context(), session.ContainerName); stateErr == nil && state == containerStateRunning {
						if err := a.runOnAttachHooks(cmd.Context(), cfg, store, attachRT, session, newlyAttached); err != nil {
							return err
						}
						if recreated && strings.TrimSpace(session.SourcePath) != "" {
							projectCfg, _, cfgErr := loadProjectConfig(session.SourcePath)
							if cfgErr != nil {
								return cfgErr
							}
							if err := a.runOnStartHooks(cmd.Context(), cfg, store, attachRT, session, projectCfg); err != nil {
								return err
							}
						}
					}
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
	cmd.Flags().BoolVar(&noDeps, "no-deps", false, "skip copy-on-write dependency caching for newly attached repositories")
	cmd.Flags().BoolVar(&noSeedLegacy, "no-seed", false, "deprecated alias for --no-deps")
	_ = cmd.Flags().MarkHidden("no-seed")
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "do not recreate a running container if a new .git mount is missing")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print updated session details as JSON")
	return cmd
}

func (a *App) refreshRunningContainerMountsIfNeeded(ctx context.Context, cfg *Config, session *sessionRecord, newlyAttached []attachedRepo) (bool, error) {
	rt, err := a.resolveSessionRuntime(ctx, cfg, *session, "")
	if err != nil {
		return false, err
	}
	if availErr := rt.Available(ctx); availErr != nil {
		a.verbosef("runtime %s unavailable during attach refresh: %v", rt.Name(), availErr)
		return false, nil
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return false, err
	}
	if state == containerStateMissing {
		return false, nil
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
		return false, nil
	}

	projectCfg, _, err := loadProjectConfig(session.SourcePath)
	if err != nil {
		return false, err
	}
	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, *session, hostHome)
	if err != nil {
		return false, err
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil {
		return false, err
	}
	if err := rt.StartContainer(ctx, spec); err != nil {
		return false, err
	}
	session.Status = sessionStatusRunning
	_ = a.inspectSessionPublishedPorts(ctx, cfg, rt, *session, true, false)
	return true, nil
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
			rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, runtimeFlag, a.out)
			unlockSession()
			if err != nil {
				return err
			}

			stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
			defer stopRelay()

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
			a.unregisterSessionPitchfork(cmd.Context(), cfg, session)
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
	var envFlags []string
	var stdinFlag bool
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
				for _, envEntry := range envFlags {
					remoteArgs = append(remoteArgs, "--env", envEntry)
				}
				if stdinFlag {
					remoteArgs = append(remoteArgs, "--stdin")
				}
				if tty {
					remoteArgs = append(remoteArgs, "--tty")
				}
				remoteArgs = append(remoteArgs, "--")
				remoteArgs = append(remoteArgs, execCmd...)
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, tty, forwardAgent, remoteArgs)
			}
			resolvedEnv, err := resolveExecEnvFlags(envFlags)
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
			rt, err := a.ensureSessionContainerRunning(cmd.Context(), cfg, store, &session, runtimeFlag, a.errOut)
			unlockSession()
			if err != nil {
				return err
			}

			stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
			defer stopRelay()

			targetDir := session.ContainerProjectPath
			if strings.TrimSpace(workdir) != "" {
				targetDir = strings.TrimSpace(workdir)
			}
			interactive := stdinFlag || tty
			useTTY := tty && isTerminalReader(a.stdin)
			var stdin io.Reader
			if interactive {
				stdin = a.stdin
			}
			return rt.Exec(cmd.Context(), containerExecSpec{
				ContainerName: session.ContainerName,
				Workdir:       targetDir,
				Env:           resolvedEnv,
				Command:       execCmd,
				Interactive:   interactive,
				TTY:           useTTY,
			}, stdin, a.out, a.errOut)
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "override working directory inside the container")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().StringArrayVarP(&envFlags, "env", "e", nil, "set environment variable inside container (KEY=VAL or KEY); may be repeated")
	cmd.Flags().BoolVarP(&stdinFlag, "stdin", "i", false, "keep stdin open and attach stdin without requiring a TTY")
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
	var reasons []string
	for _, repo := range session.AttachedRepos {
		if _, err := os.Stat(repo.WorktreePath); errors.Is(err, os.ErrNotExist) {
			continue
		}
		st, err := inspectRepoGitStatus(ctx, repo, session.BaseCommit)
		if err != nil {
			continue
		}
		var repoReasons []string
		if st.Dirty {
			repoReasons = append(repoReasons, fmt.Sprintf("uncommitted changes (staged:%d unstaged:%d untracked:%d)", st.Staged, st.Unstaged, st.Untracked))
		}
		if st.Ahead > 0 {
			repoReasons = append(repoReasons, fmt.Sprintf("%d unpushed commit(s)", st.Ahead))
		}
		if len(repoReasons) > 0 {
			reasons = append(reasons, fmt.Sprintf("%s: %s", repo.Name, strings.Join(repoReasons, ", ")))
		}
	}
	if len(reasons) > 0 {
		return fmt.Errorf("refusing to remove session %q with unsaved work (%s); commit/push or pass --force to remove anyway", session.Name, strings.Join(reasons, "; "))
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
			stateRoot, err := cfg.StateRootPath()
			if err != nil {
				return err
			}
			unlockSessions, err := acquireFileLock(sessionsLockPath(stateRoot))
			if err != nil {
				return err
			}
			defer unlockSessions()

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

			if !force {
				if err := checkSessionSafeToRemove(cmd.Context(), session); err != nil {
					return err
				}
			}

			if err := a.removeSessionContainer(cmd.Context(), cfg, session, runtimeFlag, force); err != nil {
				return err
			}
			a.unregisterSessionPitchfork(cmd.Context(), cfg, session)

			for _, repo := range session.AttachedRepos {
				if err := removeAttachedRepo(cmd.Context(), session, repo); err != nil && !force {
					return fmt.Errorf("remove worktree %s: %w", repo.WorktreePath, err)
				}
				if deleteBranch && !isPrivateIsolationSession(session) {
					if err := deleteLocalGitBranch(cmd.Context(), repo.SourcePath, repo.Branch, force); err != nil && !force {
						return fmt.Errorf("delete branch %s in %s: %w", repo.Branch, repo.SourcePath, err)
					}
				}
			}

			sessionDir := sessionDirForRecord(stateRoot, session)
			// Release per-session lock file before removing the session directory.
			releaseSessionLock()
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
					return fmt.Errorf("--deps-older-than: %w", err)
				}
			} else {
				olderThan, err = cfg.Deps.EffectivePruneAfter()
				if err != nil {
					return fmt.Errorf("deps.prune_after: %w", err)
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
			for _, session := range sessions {
				reason := detectStaleSessionReason(session)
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
					a.unregisterSessionPitchfork(cmd.Context(), cfg, session)
					for _, repo := range session.AttachedRepos {
						_ = removeAttachedRepo(cmd.Context(), session, repo)
					}
					sessionDir := sessionDirForRecord(stateRoot, session)
					_ = removeAllWithRetry(sessionDir)
					if delErr := store.deleteSession(cmd.Context(), session.ID); delErr != nil {
						return delErr
					}
				}
				items = append(items, item)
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

func (a *App) ensureSessionContainerRunning(ctx context.Context, cfg *Config, store *stateStore, session *sessionRecord, runtimeOverride string, buildOut io.Writer) (containerRuntime, error) {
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
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}

	var started bool
	var projectCfg ProjectConfig
	var projectCfgLoaded bool
	switch state {
	case containerStateRunning:
		// Ready.
	case containerStateStopped:
		session.UpdatedAt = time.Now()
		if _, err := writeSessionManifest(stateRoot, *session); err != nil {
			return nil, err
		}
		if err := rt.EnsureStarted(ctx, session.ContainerName); err != nil {
			return nil, err
		}
		started = true
	default:
		var rawProjectCfg []byte
		if strings.TrimSpace(session.SourcePath) != "" {
			projectCfg, rawProjectCfg, _, err = loadProjectConfigWithRaw(session.SourcePath)
			if err != nil {
				return nil, err
			}
			projectCfgLoaded = true
			if err := enforceProjectConfigTrustIfNeeded(ctx, store, cfg, session.SourcePath, projectCfg, rawProjectCfg); err != nil {
				return nil, err
			}
		}
		if err := a.ensureImageReady(ctx, rt, cfg, session.Image, session.SourcePath, projectCfg, buildOut); err != nil {
			return nil, err
		}
		session.UpdatedAt = time.Now()
		hostHome, _ := os.UserHomeDir()
		spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, *session, hostHome)
		if err != nil {
			return nil, err
		}
		if err := rt.StartContainer(ctx, spec); err != nil {
			return nil, err
		}
		started = true
	}

	if started {
		if !projectCfgLoaded && strings.TrimSpace(session.SourcePath) != "" {
			projectCfg, _, err = loadProjectConfig(session.SourcePath)
			if err != nil {
				return nil, err
			}
		}
		if err := a.runOnStartHooks(ctx, cfg, store, rt, *session, projectCfg); err != nil {
			return nil, err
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
