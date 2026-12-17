package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type sessionSummaryOutput struct {
	Name          string          `json:"name"`
	SessionID     string          `json:"session_id,omitempty"`
	ContainerName string          `json:"container_name"`
	Runtime       string          `json:"runtime"`
	Image         string          `json:"image"`
	Profile       string          `json:"profile"`
	Status        string          `json:"status"`
	WorkspacePath string          `json:"workspace_path"`
	ContainerPath string          `json:"container_path"`
	Ports         []publishedPort `json:"ports,omitempty"`
	Repos         []SessionRepo   `json:"repos"`
	ArchivedID    string          `json:"archived_id,omitempty"`
	ArchivedAt    *time.Time      `json:"archived_at,omitempty"`
}

func makeSessionSummary(spec SessionSpec, dir string, rtName string, status string, ports []publishedPort) sessionSummaryOutput {
	return sessionSummaryOutput{
		Name:          spec.Name,
		SessionID:     spec.SessionID,
		ContainerName: spec.ContainerName,
		Runtime:       rtName,
		Image:         spec.Image,
		Profile:       spec.Profile,
		Status:        status,
		WorkspacePath: filepath.Join(dir, "workspace"),
		ContainerPath: spec.ContainerProjectPath,
		Ports:         ports,
		Repos:         spec.Repos,
		ArchivedID:    spec.ArchivedID,
		ArchivedAt:    spec.ArchivedAt,
	}
}

// defaultSessionBranch returns a collision-free pinned branch name ("work/<name>")
// preserving '.', '_', and '-' so sibling sessions like "task_a" and "task-a"
// never collapse onto the same branch. Names ending in ".lock" (invalid in Git)
// or containing uppercase letters (which can collide on case-insensitive
// filesystems) receive a short deterministic SHA-256 suffix.
func defaultSessionBranch(sessionName string) string {
	trimmed := strings.TrimSpace(sessionName)
	if trimmed == "" {
		return defaultWorkBranch(sessionName)
	}
	needsHash := strings.HasSuffix(strings.ToLower(trimmed), ".lock")
	for _, r := range trimmed {
		if r >= 'A' && r <= 'Z' {
			needsHash = true
			break
		}
	}
	if needsHash {
		sum := sha256.Sum256([]byte(trimmed))
		return "work/" + trimmed + "-" + hex.EncodeToString(sum[:4])
	}
	candidate := "work/" + trimmed
	if candidate == defaultWorkBranch(trimmed) {
		return candidate
	}
	return candidate
}

func (a *App) resolveAvailableRuntime(ctx context.Context, cfg *Config, session SessionSpec) (containerRuntime, error) {
	rt, err := a.resolveSessionRuntime(ctx, cfg, session)
	if err != nil {
		return nil, classifyRuntimeResolveError(err)
	}
	if err := rt.Available(ctx); err != nil {
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	return rt, nil
}

func (a *App) resolveSessionRuntime(ctx context.Context, cfg *Config, session SessionSpec) (containerRuntime, error) {
	req := strings.TrimSpace(session.Runtime)
	if req == "" && cfg != nil {
		req = cfg.Container.EffectiveRuntime()
	}
	return a.resolveRuntime(ctx, req)
}

func verifyContainerOwnership(ctx context.Context, rt containerRuntime, stateRoot string, session SessionSpec) error {
	if strings.TrimSpace(session.SessionID) == "" {
		return newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("session %q lacks a session_id; refusing to operate on existing container %q without verified ownership", session.Name, session.ContainerName),
			errSessionConflict,
		)
	}
	expected := []struct {
		key  string
		want string
	}{
		{key: labelWorkSessionID, want: session.SessionID},
		{key: labelWorkSessionName, want: session.Name},
		{key: labelWorkStateRoot, want: hashStateRoot(stateRoot)},
	}
	for _, check := range expected {
		got, err := rt.InspectLabel(ctx, session.ContainerName, check.key)
		if err != nil {
			return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("inspect container %s ownership label %s: %w", session.ContainerName, check.key, err))
		}
		if got != check.want {
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("container %q is owned by another session (label %s=%q, expected %q)", session.ContainerName, check.key, got, check.want),
				errSessionConflict,
			)
		}
	}
	return nil
}

func removeOwnedSessionContainer(ctx context.Context, rt containerRuntime, stateRoot string, session SessionSpec) error {
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	if state == containerStateMissing {
		return nil
	}
	if err := verifyContainerOwnership(ctx, rt, stateRoot, session); err != nil {
		return err
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("remove container %s: %w", session.ContainerName, err))
	}
	return nil
}

func (a *App) ensureSessionRunning(ctx context.Context, cfg *Config, rt containerRuntime, session SessionSpec, sessionDir string) error {
	stateRoot := filepath.Dir(filepath.Dir(filepath.Clean(sessionDir)))
	if cfg != nil {
		if configuredRoot, rootErr := cfg.StateRootPath(); rootErr == nil {
			if canon, canonErr := resolveCanonicalPathWithAncestor(configuredRoot); canonErr == nil {
				stateRoot = canon
			} else {
				stateRoot = configuredRoot
			}
		}
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return err
	}
	if state == containerStateRunning || state == containerStateStopped {
		if err := verifyContainerOwnership(ctx, rt, stateRoot, session); err != nil {
			return err
		}
	}
	if state == containerStateRunning {
		return nil
	}
	if state == containerStateStopped {
		if rmErr := rt.Remove(ctx, session.ContainerName); rmErr != nil {
			return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("remove stopped container %s: %w", session.ContainerName, rmErr))
		}
	}
	if err := a.ensureImageReady(ctx, rt, cfg, session.Image, a.errOut); err != nil {
		return err
	}
	hostHome, _ := os.UserHomeDir()
	spec, err := buildContainerStartSpec(cfg, session, sessionDir, hostHome)
	if err != nil {
		return err
	}
	return rt.StartContainer(ctx, spec)
}

func parseExecEnvFlags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	env := make([]string, 0, len(raw))
	for _, item := range raw {
		key, val, hasVal := strings.Cut(item, "=")
		if err := validateContainerEnvKey(key); err != nil {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("--env %q: %v", item, err), err)
		}
		if hasVal {
			env = append(env, key+"="+val)
			continue
		}
		if hostVal, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+hostVal)
		}
	}
	return env, nil
}

func (a *App) newOnCommand() *cobra.Command {
	var repos []string
	var branch string
	var baseRef string
	var imageOverride string
	var profileName string
	var offline bool
	var portFlags []string
	var mountPath string
	var runtimeFlag string
	var copyEnv bool
	var detach bool
	var jsonOutput bool
	var forceWorkspaceRoot bool

	cmd := &cobra.Command{
		Use:     "on NAME [PATH|WORKSPACE] [-- COMMAND...]",
		Short:   "Create and start an isolated container session",
		Long:    "Create a new isolated session from a repository or multi-repo workspace directory using objects-only Git ingestion and a private session home.",
		Example: "  work on fix-auth\n  work on fix-auth ~/dev/my-repo --branch feat/auth\n  work on fix-auth platform --repo api,web -d --json",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			if err := validateSessionName(sessionName); err != nil {
				return err
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}

			dashIdx := cmd.ArgsLenAtDash()
			var targetArg string
			var trailingCmd []string
			if dashIdx >= 0 {
				if dashIdx > 2 {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, "accepts at most 2 positional arguments before '--'", nil)
				}
				if dashIdx == 2 {
					targetArg = args[1]
				}
				trailingCmd = args[dashIdx:]
			} else {
				if len(args) > 2 {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, "accepts at most 2 positional arguments (NAME [PATH|WORKSPACE])", nil)
				}
				if len(args) == 2 {
					targetArg = args[1]
				}
			}
			if (detach || jsonOutput) && len(trailingCmd) > 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--detach/--json cannot be combined with a trailing command", nil)
			}

			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}

			// Resolve host-only [workspaces.<alias>] by alias or canonical path.
			var wsCfg WorkspaceConfig
			var wsAlias string
			hasWSConfig := false
			resolvedTargetPath := targetArg
			if targetArg != "" {
				if matched, ok := cfg.ResolveWorkspaceAlias(targetArg); ok {
					wsCfg = matched
					wsAlias = targetArg
					hasWSConfig = true
					resolvedTargetPath = matched.Path
				}
			}
			target, err := detectWorkspaceTarget(resolvedTargetPath, forceWorkspaceRoot)
			if err != nil {
				return err
			}
			if !hasWSConfig {
				if alias, matched, ok := cfg.ResolveWorkspaceByPath(target.SourcePath); ok {
					wsCfg = matched
					wsAlias = alias
					hasWSConfig = true
				}
			}

			if err := validateWorkspaceStateSeparation(target.SourcePath, store.Root()); err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}

			// Resolve profile, runtime, image, shell, resources, ports, env_passthrough.
			effectiveProfile := strings.TrimSpace(profileName)
			if effectiveProfile == "" && hasWSConfig {
				effectiveProfile = strings.TrimSpace(wsCfg.Profile)
			}
			if effectiveProfile == "" {
				effectiveProfile = profileTrusted
			}
			profile, err := resolveProfile(cfg, effectiveProfile)
			if err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}

			reqRuntime := strings.TrimSpace(runtimeFlag)
			if reqRuntime == "" && hasWSConfig {
				reqRuntime = strings.TrimSpace(wsCfg.Runtime)
			}
			if reqRuntime == "" {
				reqRuntime = cfg.Container.EffectiveRuntime()
			}
			rt, err := a.resolveRuntime(cmd.Context(), reqRuntime)
			if err != nil {
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}

			effectiveImage := cfg.Container.BaseImage
			if hasWSConfig && strings.TrimSpace(wsCfg.Image) != "" {
				effectiveImage = strings.TrimSpace(wsCfg.Image)
			}
			if strings.TrimSpace(imageOverride) != "" {
				effectiveImage = strings.TrimSpace(imageOverride)
			}
			if err := validateContainerImageRef("image", effectiveImage); err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}

			effectiveShell := cfg.Container.Shell
			if hasWSConfig && strings.TrimSpace(wsCfg.Shell) != "" {
				effectiveShell = strings.TrimSpace(wsCfg.Shell)
			}

			effectiveCPUs := cfg.Container.CPUs
			if hasWSConfig && wsCfg.CPUs > 0 {
				effectiveCPUs = wsCfg.CPUs
			}
			effectiveMemory := cfg.Container.Memory
			if hasWSConfig && strings.TrimSpace(wsCfg.Memory) != "" {
				effectiveMemory = strings.TrimSpace(wsCfg.Memory)
			}

			cliPorts, err := parsePortFlags(portFlags)
			if err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}
			var wsPorts []portSpec
			if hasWSConfig {
				wsPorts, err = wsCfg.parsedPorts(wsAlias)
				if err != nil {
					return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
				}
			}
			mergedPorts := mergePortSpecs(cliPorts, wsPorts)

			envPassthrough := resolveSessionEnvPassthrough(cfg, profile, hasWSConfig, wsCfg)

			sshEnabled := cfg.Container.SSH
			if profile.SSHExplicit {
				sshEnabled = profile.SSH
			}
			readOnlyRoot := cfg.Container.ReadOnlyRoot
			if profile.ReadOnlyRoot != nil {
				readOnlyRoot = *profile.ReadOnlyRoot
			}

			containerHome := cfg.Container.EffectiveHome()
			containerProjectPath := path.Join(cfg.Container.EffectiveCanonicalRoot(), target.Name)
			if strings.TrimSpace(mountPath) != "" {
				if err := validateContainerAbsPath("--mount-path", mountPath); err != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
				}
				containerProjectPath = path.Clean(strings.TrimSpace(mountPath))
			}
			// Pre-publish validation: reject reserved /dev/* paths, colons, or home/project
			// overlaps BEFORE CreateStage so invalid paths never leave half-published sessions.
			if err := validateSessionContainerPaths(containerProjectPath, containerHome); err != nil {
				return err
			}

			effectiveBranch := strings.TrimSpace(branch)
			if effectiveBranch == "" {
				effectiveBranch = defaultSessionBranch(sessionName)
			}
			if err := validateBranchName(cmd.Context(), effectiveBranch); err != nil {
				return err
			}
			if err := validateBaseRef(baseRef); err != nil {
				return err
			}
			if cmd.Flags().Changed("repo") {
				if len(repos) == 0 {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--repo value must not be empty", nil)
				}
				for _, item := range repos {
					for _, part := range strings.Split(item, ",") {
						if strings.TrimSpace(part) == "" {
							return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--repo value must not be empty", nil)
						}
					}
				}
			}

			sessionID, err := newSessionID()
			if err != nil {
				return err
			}

			// Acquire store-level per-session lock during create/publish/start,
			// releasing before entering any interactive shell.
			unlock, err := store.LockSessionNameContext(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			if _, statErr := os.Lstat(store.SessionDir(sessionName)); statErr == nil {
				return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists", sessionName), errSessionConflict)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("stat session %q: %w", sessionName, statErr)
			}

			// Single build-and-publish pipeline: stage -> ingest -> atomic rename -> start.
			stageDir, err := store.CreateStage(sessionName)
			if err != nil {
				return err
			}
			published := false
			defer func() {
				if !published {
					_ = removeAllWithRetry(stageDir)
				}
			}()

			stageWorkspace := filepath.Join(stageDir, "workspace")
			stageReview := filepath.Join(stageDir, "review")
			var sessionRepos []SessionRepo

			if target.IsSingleRepo {
				repo, ingestErr := ingestPrivateRepo(cmd.Context(), ingestRepoOptions{
					SourceRepo: target.SourcePath,
					RelPath:    ".",
					RepoName:   target.Name,
					StageRepo:  stageWorkspace,
					ReviewDir:  stageReview,
					Branch:     effectiveBranch,
					BaseRef:    baseRef,
					CopyEnv:    copyEnv,
				})
				if ingestErr != nil {
					return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, ingestErr)
				}
				sessionRepos = append(sessionRepos, repo)
			} else {
				if err := copyWorkspaceScratchFiles(target.SourcePath, stageWorkspace, copyEnv); err != nil {
					return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, err)
				}
				requestedRepos := repos
				if len(requestedRepos) == 0 && hasWSConfig && len(wsCfg.Repos) > 0 {
					requestedRepos = wsCfg.Repos
				}
				selectedRels, selErr := selectInitialWorkspaceRepos(target.SourcePath, requestedRepos)
				if selErr != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, selErr)
				}
				type stagedChildTarget struct {
					cleanRel     string
					canonicalSrc string
				}
				childTargets := make([]stagedChildTarget, 0, len(selectedRels))
				for _, relRepo := range selectedRels {
					cleanRel, canonicalSrc, valErr := validateRelativeRepoPath(target.SourcePath, relRepo)
					if valErr != nil {
						return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, valErr)
					}
					for _, prev := range childTargets {
						if containerPathsOverlap("/"+prev.cleanRel, "/"+cleanRel) {
							return newCLIError(
								ExitUsage,
								ErrCodeInvalidArgument,
								fmt.Sprintf("overlapping child repository paths %q and %q are not allowed", prev.cleanRel, cleanRel),
								nil,
							)
						}
					}
					childTargets = append(childTargets, stagedChildTarget{cleanRel: cleanRel, canonicalSrc: canonicalSrc})
				}
				stageRoot, stageRootErr := openRealDirRoot(stageDir, "session stage directory")
				if stageRootErr != nil {
					return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, stageRootErr)
				}
				defer func() { _ = stageRoot.Close() }()
				for i, child := range childTargets {
					flatRel := fmt.Sprintf(".repo-stage-%d", i)
					flatAbs := filepath.Join(stageDir, flatRel)
					repo, ingestErr := ingestPrivateRepo(cmd.Context(), ingestRepoOptions{
						SourceRepo: child.canonicalSrc,
						RelPath:    child.cleanRel,
						RepoName:   child.cleanRel,
						StageRepo:  flatAbs,
						ReviewDir:  stageReview,
						Branch:     effectiveBranch,
						BaseRef:    baseRef,
						CopyEnv:    copyEnv,
					})
					if ingestErr != nil {
						return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, ingestErr)
					}
					dstRel := path.Join("workspace", child.cleanRel)
					parentRoot, mkErr := ensureDirInRoot(stageRoot, path.Dir(dstRel))
					if mkErr != nil {
						return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Errorf("prepare workspace parent for %s: %w", child.cleanRel, mkErr))
					}
					leaf := path.Base(dstRel)
					_, existErr := parentRoot.Lstat(leaf)
					_ = parentRoot.Close()
					if existErr == nil {
						return newCLIError(
							ExitConflict,
							ErrCodeConflict,
							fmt.Sprintf("cannot stage repo %s: destination %s already exists in workspace", child.cleanRel, dstRel),
							nil,
						)
					}
					if !errors.Is(existErr, os.ErrNotExist) {
						return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Errorf("stat staged destination %s: %w", dstRel, existErr))
					}
					if err := stageRoot.Rename(flatRel, dstRel); err != nil {
						return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Errorf("publish staged repo %s: %w", child.cleanRel, err))
					}
					sessionRepos = append(sessionRepos, repo)
				}
			}

			now := time.Now().UTC()
			spec := SessionSpec{
				Version:              sessionSpecVersion,
				Name:                 sessionName,
				SessionID:            sessionID,
				ContainerName:        containerNameForSession(store.Root(), sessionName, sessionID),
				Runtime:              rt.Name(),
				Image:                effectiveImage,
				Shell:                effectiveShell,
				SourcePath:           target.SourcePath,
				ContainerProjectPath: containerProjectPath,
				ContainerHome:        containerHome,
				Profile:              profile.Name,
				Offline:              offline || profile.Network == networkNone,
				SSH:                  sshEnabled,
				ReadOnlyRoot:         readOnlyRoot,
				CPUs:                 effectiveCPUs,
				Memory:               effectiveMemory,
				PidsLimit:            cfg.Container.PidsLimit,
				Ports:                mergedPorts,
				EnvPassthrough:       envPassthrough,
				TrustMise:            hasWSConfig && wsCfg.TrustMise,
				Repos:                sessionRepos,
				CreatedAt:            now,
				UpdatedAt:            now,
			}

			sessionDir, err := store.PublishStage(stageDir, spec)
			if err != nil {
				return err
			}
			published = true

			if err := a.ensureSessionRunning(cmd.Context(), cfg, rt, spec, sessionDir); err != nil {
				return err
			}
			unlock()

			if detach || jsonOutput {
				ports := a.inspectSessionPublishedPorts(cmd.Context(), rt, spec)
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(makeSessionSummary(spec, sessionDir, rt.Name(), string(containerStateRunning), ports))
				}
				_, _ = fmt.Fprintf(a.out, "Started session %s (%s)\n", spec.Name, spec.ContainerName)
				return nil
			}

			return a.execInSession(cmd.Context(), cfg, rt, spec, "", nil, trailingCmd)
		},
	}

	cmd.Flags().StringSliceVar(&repos, "repo", nil, "child repositories to ingest for a multi-repo workspace")
	cmd.Flags().StringVar(&branch, "branch", "", "session branch name (default work/<name>)")
	cmd.Flags().StringVar(&baseRef, "base", "", "base commit or ref to check out (default HEAD)")
	cmd.Flags().StringVar(&imageOverride, "image", "", "override container image")
	cmd.Flags().StringVar(&profileName, "profile", "", "permission profile (trusted, restricted, review, or custom)")
	cmd.Flags().BoolVar(&offline, "offline", false, "disable container networking (--network none)")
	cmd.Flags().StringSliceVarP(&portFlags, "port", "p", nil, "publish container port on host loopback (PORT or NAME:PORT)")
	cmd.Flags().StringVar(&mountPath, "mount-path", "", "override canonical container workspace path")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy top-level .env and .env.* regular files into staged repos")
	cmd.Flags().BoolVar(&forceWorkspaceRoot, "workspace-root", false, "treat target directory as a multi-repo workspace root")
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "start container and return without entering a shell")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output (implies --detach)")
	return cmd
}

func (a *App) execInSession(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session SessionSpec,
	workdir string,
	extraEnv []string,
	command []string,
) error {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		wd = session.ContainerProjectPath
	}
	cmdArgs := command
	if len(cmdArgs) == 0 {
		sh := session.Shell
		if strings.TrimSpace(sh) == "" {
			sh = "/bin/bash"
		}
		cmdArgs = []string{sh, "-l"}
	}
	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	defer stopRelay()

	execEnv := appendExecSSHEnv(cfg, rt, session, extraEnv, relaySock)
	tty := isTerminalReader(a.stdin) && isTerminalWriter(a.out)
	err := rt.Exec(ctx, containerExecSpec{
		ContainerName: session.ContainerName,
		Workdir:       wd,
		Env:           execEnv,
		Command:       cmdArgs,
		Interactive:   true,
		TTY:           tty,
	}, a.stdin, a.out, a.errOut)
	if err != nil {
		var exitErr ExitError
		if errors.As(err, &exitErr) {
			return ReportedError{Err: err}
		}
		return err
	}
	return nil
}

func (a *App) newResumeCommand() *cobra.Command {
	var detach bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "resume SESSION [-- COMMAND...]",
		Short: "Resume a session, refreshing allowlisted agent auth files",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			var trailing []string
			if dashIdx := cmd.ArgsLenAtDash(); dashIdx >= 0 {
				trailing = args[dashIdx:]
			} else if len(args) > 1 {
				trailing = args[1:]
			}
			if (detach || jsonOutput) && len(trailing) > 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--detach/--json cannot be combined with a trailing command", nil)
			}

			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionNameContext(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, sessionDir, err := store.Get(sessionName)
			if err != nil {
				return err
			}
			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}

			// Refresh allowlisted auth/config files into <session>/home on resume,
			// propagating any failure (e.g., container-planted directory symlinks).
			hostHome, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("resolve host home directory: %w", err)
			}
			profile, err := resolveProfile(cfg, session.Profile)
			if err != nil {
				return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
			}
			if _, _, err := prepareSessionHomeAndMounts(
				profile.Tools,
				filepath.Join(sessionDir, "home"),
				session.ContainerHome,
				hostHome,
				collectWorkspaceSafeDirs(session),
			); err != nil {
				return fmt.Errorf("refresh session home: %w", err)
			}

			if err := a.ensureSessionRunning(cmd.Context(), cfg, rt, session, sessionDir); err != nil {
				return err
			}
			unlock()
			if detach || jsonOutput {
				ports := a.inspectSessionPublishedPorts(cmd.Context(), rt, session)
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(makeSessionSummary(session, sessionDir, rt.Name(), string(containerStateRunning), ports))
				}
				_, _ = fmt.Fprintf(a.out, "Resumed session %s\n", session.Name)
				return nil
			}
			return a.execInSession(cmd.Context(), cfg, rt, session, "", nil, trailing)
		},
	}
	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "ensure container is running without entering a shell")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output (implies --detach)")
	return cmd
}

func (a *App) newExecCommand() *cobra.Command {
	var envFlags []string
	var workdir string

	cmd := &cobra.Command{
		Use:   "exec SESSION [-e KEY[=VAL]] [-w DIR] -- COMMAND...",
		Short: "Execute a command inside a running session container",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			command := args[1:]
			extraEnv, err := parseExecEnvFlags(envFlags)
			if err != nil {
				return err
			}
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionNameContext(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, sessionDir, err := store.Get(sessionName)
			if err != nil {
				return err
			}
			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}
			if err := a.ensureSessionRunning(cmd.Context(), cfg, rt, session, sessionDir); err != nil {
				return err
			}
			unlock()
			return a.execInSession(cmd.Context(), cfg, rt, session, workdir, extraEnv, command)
		},
	}
	cmd.Flags().StringArrayVarP(&envFlags, "env", "e", nil, "environment variable (KEY or KEY=VALUE; reserved work keys are rejected)")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "container working directory")
	return cmd
}

func (a *App) newStopCommand() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:     "stop SESSION",
		Aliases: []string{"kill"},
		Short:   "Stop and remove a session's container (keeping workspace and home)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionNameContext(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, _, err := store.Get(sessionName)
			if err != nil {
				return err
			}
			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}
			if err := removeOwnedSessionContainer(cmd.Context(), rt, store.Root(), session); err != nil {
				return err
			}
			cleanupSessionSSHRelayDir(store.Root(), session)
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{
					"name":   session.Name,
					"status": string(containerStateStopped),
				})
			}
			_, _ = fmt.Fprintf(a.out, "Stopped session %s\n", session.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newListCommand() *cobra.Command {
	var includeArchived bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List sessions and their live container status",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			sessions, err := store.List(includeArchived)
			if err != nil {
				return err
			}

			summaries := make([]sessionSummaryOutput, 0, len(sessions))
			for _, s := range sessions {
				dir := store.SessionDir(s.Name)
				if s.ArchivedAt != nil {
					dir = store.ArchiveEntryDir(s.ArchivedID)
				}
				summaries = append(summaries, makeSessionSummary(s, dir, s.Runtime, a.liveSessionStatus(cmd.Context(), cfg, store.Root(), s), nil))
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{"sessions": summaries})
			}
			if len(summaries) == 0 {
				_, _ = fmt.Fprintln(a.out, "No sessions.")
				return nil
			}
			for _, s := range summaries {
				idCol := s.Name
				if s.ArchivedID != "" {
					idCol = s.ArchivedID
				}
				_, _ = fmt.Fprintf(a.out, "%-24s %-10s %-10s %s\n", idCol, s.Status, s.Profile, s.ContainerPath)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&includeArchived, "archived", false, "include archived sessions")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newPathCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "path SESSION",
		Short: "Print the host workspace path for a session",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			_, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			_, sessionDir, err := store.Get(args[0])
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(a.out, filepath.Join(sessionDir, "workspace"))
			return nil
		},
	}
}

func (a *App) newAttachCommand() *cobra.Command {
	var branch string
	var baseRef string
	var copyEnv bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "attach SESSION REPO...",
		Short: "Attach additional child repositories to a multi-repo session",
		Long:  "Quiesce the session container if running, ingest additional child repositories via objects-only Git ingestion, and update session.json.",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			sessionName := args[0]
			requested := parseCommaList(args[1:])
			if len(requested) == 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "specify at least one repository to attach", nil)
			}

			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionNameContext(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, sessionDir, err := store.Get(sessionName)
			if err != nil {
				return err
			}
			for _, r := range session.Repos {
				if r.RelPath == "" || r.RelPath == "." {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("session %q is a single-repo session; work attach requires a multi-repo workspace session", sessionName), nil)
				}
			}
			effectiveBranch := strings.TrimSpace(branch)
			if effectiveBranch == "" {
				effectiveBranch = defaultSessionBranch(session.Name)
			}
			if err := validateBranchName(cmd.Context(), effectiveBranch); err != nil {
				return err
			}
			if err := validateBaseRef(baseRef); err != nil {
				return err
			}

			// Step 1: Check runtime availability and inspect container state FIRST.
			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}
			initialState, err := rt.InspectState(cmd.Context(), session.ContainerName)
			if err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			if initialState == containerStateRunning || initialState == containerStateStopped {
				if err := verifyContainerOwnership(cmd.Context(), rt, store.Root(), session); err != nil {
					return err
				}
			}

			// Step 2: Validate ALL requested repo paths and canonical SourcePaths
			// BEFORE staging, quiescing the container, or publishing any repo.
			existing := make(map[string]struct{}, len(session.Repos))
			for _, r := range session.Repos {
				existing[r.RelPath] = struct{}{}
			}
			type attachTarget struct {
				cleanRel     string
				canonicalSrc string
			}
			var targets []attachTarget
			seenReq := make(map[string]struct{}, len(requested))
			for _, rawRel := range requested {
				cleanRel, canonicalSrc, valErr := validateRelativeRepoPath(session.SourcePath, rawRel)
				if valErr != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, valErr)
				}
				if _, dup := existing[cleanRel]; dup {
					continue
				}
				if _, dup := seenReq[cleanRel]; dup {
					continue
				}
				for existingRel := range existing {
					if containerPathsOverlap("/"+existingRel, "/"+cleanRel) {
						return newCLIError(
							ExitUsage,
							ErrCodeInvalidArgument,
							fmt.Sprintf("cannot attach repo %q: overlaps existing repo %q", cleanRel, existingRel),
							nil,
						)
					}
				}
				for _, prev := range targets {
					if containerPathsOverlap("/"+prev.cleanRel, "/"+cleanRel) {
						return newCLIError(
							ExitUsage,
							ErrCodeInvalidArgument,
							fmt.Sprintf("overlapping repository paths %q and %q are not allowed", prev.cleanRel, cleanRel),
							nil,
						)
					}
				}
				seenReq[cleanRel] = struct{}{}
				targets = append(targets, attachTarget{cleanRel: cleanRel, canonicalSrc: canonicalSrc})
			}

			if len(targets) == 0 {
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(map[string]any{
						"name":     session.Name,
						"attached": []SessionRepo{},
						"repos":    session.Repos,
					})
				}
				_, _ = fmt.Fprintf(a.out, "Attached 0 repository(ies) to %s\n", session.Name)
				return nil
			}

			// Step 3: Open <session> via *os.Root and stage ALL repos BEFORE quiescing.
			sessRoot, err := openRealDirRoot(sessionDir, "session directory")
			if err != nil {
				return err
			}
			defer func() { _ = sessRoot.Close() }()

			stageSuffix, err := randomTempSuffix()
			if err != nil {
				return err
			}
			stageBaseRel := ".stage-attach-" + stageSuffix
			if err := sessRoot.Mkdir(stageBaseRel, 0o700); err != nil {
				return fmt.Errorf("create attach stage directory: %w", err)
			}
			defer func() {
				_ = removeAllInRootWithRetry(sessionDir, stageBaseRel)
			}()
			stageReviewRel := path.Join(stageBaseRel, "review")
			if err := sessRoot.Mkdir(stageReviewRel, 0o700); err != nil {
				return fmt.Errorf("create attach stage review directory: %w", err)
			}
			stageBasePath := filepath.Join(sessionDir, stageBaseRel)
			stageReviewPath := filepath.Join(stageBasePath, "review")

			type stagedAttach struct {
				cleanRel     string
				stageRepoRel string
				stageRevRel  string
				dstRepoRel   string
				dstRevRel    string
				repo         SessionRepo
			}
			staged := make([]stagedAttach, 0, len(targets))
			for i, target := range targets {
				stageRepoRel := path.Join(stageBaseRel, fmt.Sprintf("repo-%d", i))
				stageRepoPath := filepath.Join(stageBasePath, fmt.Sprintf("repo-%d", i))
				repo, ingestErr := ingestPrivateRepo(cmd.Context(), ingestRepoOptions{
					SourceRepo: target.canonicalSrc,
					RelPath:    target.cleanRel,
					RepoName:   target.cleanRel,
					StageRepo:  stageRepoPath,
					ReviewDir:  stageReviewPath,
					Branch:     effectiveBranch,
					BaseRef:    baseRef,
					CopyEnv:    copyEnv,
				})
				if ingestErr != nil {
					return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, ingestErr)
				}
				staged = append(staged, stagedAttach{
					cleanRel:     target.cleanRel,
					stageRepoRel: stageRepoRel,
					stageRevRel:  path.Join(stageReviewRel, repo.ReviewRepoKey+".git"),
					dstRepoRel:   path.Join("workspace", target.cleanRel),
					dstRevRel:    path.Join("review", repo.ReviewRepoKey+".git"),
					repo:         repo,
				})
			}

			// Step 4: Quiesce running container before publishing into workspace,
			// with transactional rollback and deferred container restart.
			state, err := rt.InspectState(cmd.Context(), session.ContainerName)
			if err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			wasRunning := false
			if state == containerStateRunning {
				if err := verifyContainerOwnership(cmd.Context(), rt, store.Root(), session); err != nil {
					return err
				}
				if rmErr := rt.Remove(cmd.Context(), session.ContainerName); rmErr != nil {
					return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, rmErr)
				}
				cleanupSessionSSHRelayDir(store.Root(), session)
				wasRunning = true
			}

			origSession := session
			origSession.Repos = slices.Clone(session.Repos)
			var publishedRepos []string
			var publishedReviews []string
			committed := false
			restarted := false
			defer func() {
				if !committed {
					for i := len(publishedRepos) - 1; i >= 0; i-- {
						_ = removeAllInRootWithRetry(sessionDir, publishedRepos[i])
					}
					for i := len(publishedReviews) - 1; i >= 0; i-- {
						_ = removeAllInRootWithRetry(sessionDir, publishedReviews[i])
					}
				}
				if wasRunning && !restarted {
					specToStart := origSession
					if committed {
						specToStart = session
					}
					restartCtx, cancelRestart := context.WithTimeout(context.WithoutCancel(cmd.Context()), 30*time.Second)
					defer cancelRestart()
					if restartErr := a.ensureSessionRunning(restartCtx, cfg, rt, specToStart, sessionDir); restartErr != nil {
						runErr = errors.Join(runErr, fmt.Errorf("restart session container: %w", restartErr))
					}
				}
			}()

			reviewRoot, err := ensureDirInRoot(sessRoot, "review")
			if err != nil {
				return fmt.Errorf("prepare session review directory: %w", err)
			}
			_ = reviewRoot.Close()

			added := make([]SessionRepo, 0, len(staged))
			for _, item := range staged {
				parentRel := path.Dir(item.dstRepoRel)
				parentRoot, err := ensureDirInRoot(sessRoot, parentRel)
				if err != nil {
					return fmt.Errorf("prepare workspace parent %s: %w", parentRel, err)
				}
				leafName := path.Base(item.dstRepoRel)
				_, existErr := parentRoot.Lstat(leafName)
				_ = parentRoot.Close()
				if existErr == nil {
					return newCLIError(
						ExitConflict,
						ErrCodeConflict,
						fmt.Sprintf("cannot attach repo %s: destination %s already exists in session workspace", item.cleanRel, item.dstRepoRel),
						nil,
					)
				}
				if !errors.Is(existErr, os.ErrNotExist) {
					return fmt.Errorf("stat destination %s: %w", item.dstRepoRel, existErr)
				}

				if err := sessRoot.Rename(item.stageRepoRel, item.dstRepoRel); err != nil {
					return fmt.Errorf("publish attached repo %s: %w", item.cleanRel, err)
				}
				publishedRepos = append(publishedRepos, item.dstRepoRel)

				if _, revExistErr := sessRoot.Lstat(item.dstRevRel); revExistErr == nil {
					if err := removeAllInRootWithRetry(sessionDir, item.dstRevRel); err != nil {
						return fmt.Errorf("replace stale review repo %s: %w", item.dstRevRel, err)
					}
				}
				if err := sessRoot.Rename(item.stageRevRel, item.dstRevRel); err != nil {
					return fmt.Errorf("publish review repo %s: %w", item.cleanRel, err)
				}
				publishedReviews = append(publishedReviews, item.dstRevRel)

				session.Repos = append(session.Repos, item.repo)
				added = append(added, item.repo)
			}

			if err := store.Save(session); err != nil {
				return err
			}
			committed = true

			if wasRunning {
				if err := a.ensureSessionRunning(cmd.Context(), cfg, rt, session, sessionDir); err != nil {
					restarted = true
					return err
				}
				restarted = true
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{
					"name":     session.Name,
					"attached": added,
					"repos":    session.Repos,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Attached %d repository(ies) to %s\n", len(added), session.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "branch name for attached repositories")
	cmd.Flags().StringVar(&baseRef, "base", "", "base commit or ref to check out")
	cmd.Flags().BoolVar(&copyEnv, "copy-env", false, "copy top-level .env and .env.* regular files")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newRemoveCommand() *cobra.Command {
	var purge bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "rm SESSION",
		Aliases: []string{"remove"},
		Short:   "Archive (or permanently purge) a session",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionNameContext(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, _, err := store.Get(sessionName)
			if err != nil {
				return err
			}
			expectedSessionID := session.SessionID

			// Fail closed with ExitRuntimeUnavailable (5) if runtime is unavailable
			// or container removal fails — never archive or purge while container
			// removal failed.
			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}
			if err := removeOwnedSessionContainer(cmd.Context(), rt, store.Root(), session); err != nil {
				return err
			}
			cleanupSessionSSHRelayDir(store.Root(), session)

			// Re-verify SessionID before archiving/purging in case state changed out-of-band.
			current, _, err := store.Get(sessionName)
			if err != nil {
				return err
			}
			if current.SessionID != expectedSessionID {
				return newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("session %q changed concurrently (session id mismatch)", sessionName),
					errSessionConflict,
				)
			}

			if purge {
				if err := store.PurgeActiveWithIDContext(cmd.Context(), sessionName, expectedSessionID); err != nil {
					return err
				}
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(map[string]any{"name": sessionName, "purged": true})
				}
				_, _ = fmt.Fprintf(a.out, "Purged session %s\n", sessionName)
				return nil
			}

			archived, _, err := store.ArchiveWithID(sessionName, expectedSessionID)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{
					"name":        archived.Name,
					"archived_id": archived.ArchivedID,
					"archived_at": archived.ArchivedAt,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Archived session %s as %s\n", archived.Name, archived.ArchivedID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "permanently delete the session instead of archiving it")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newRestoreCommand() *cobra.Command {
	var newName string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "restore ARCHIVED_ID",
		Short: "Restore an archived session back into active sessions",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			archivedID := args[0]
			_, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			targetName, err := store.PeekArchivedTargetName(archivedID, newName)
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionName(targetName)
			if err != nil {
				return err
			}
			defer unlock()

			spec, _, err := store.Restore(archivedID, targetName)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{
					"name":        spec.Name,
					"session_id":  spec.SessionID,
					"restored_id": archivedID,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Restored %s as %s\n", archivedID, spec.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&newName, "name", "", "restore under a new session name")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newPurgeCommand() *cobra.Command {
	var allArchived bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "purge [ARCHIVED_ID]",
		Short: "Permanently delete an archived session (or all archived sessions)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if allArchived && len(args) > 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--all-archived cannot be combined with an archived session ID", nil)
			}
			if !allArchived && len(args) != 1 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "specify an archived session ID or pass --all-archived", nil)
			}
			_, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			if allArchived {
				purged, err := store.PurgeAllArchivedContext(cmd.Context())
				if err != nil {
					return err
				}
				if purged == nil {
					purged = []string{}
				}
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(map[string]any{"purged": purged})
				}
				_, _ = fmt.Fprintf(a.out, "Purged %d archived session(s)\n", len(purged))
				return nil
			}
			archivedID := args[0]
			if err := store.PurgeArchivedContext(cmd.Context(), archivedID); err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{"archived_id": archivedID, "purged": true})
			}
			_, _ = fmt.Fprintf(a.out, "Purged archived session %s\n", archivedID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&allArchived, "all-archived", false, "permanently delete all archived sessions")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newPruneCommand() *cobra.Command {
	var olderThan string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Permanently delete expired archived sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(olderThan) == "" {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--archived-older-than is required (e.g. 14d, 72h)", nil)
			}
			dur, err := parseHumanDuration(olderThan)
			if err != nil {
				return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
			}
			_, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			purged, err := store.PruneArchivedContext(cmd.Context(), dur, time.Now().UTC())
			if err != nil {
				return err
			}
			if purged == nil {
				purged = []string{}
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{"purged": purged})
			}
			_, _ = fmt.Fprintf(a.out, "Pruned %d archived session(s)\n", len(purged))
			return nil
		},
	}
	cmd.Flags().StringVar(&olderThan, "archived-older-than", "", "purge archived sessions older than this duration (e.g. 14d, 72h)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}
