package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	planActionOn     = "on"
	planActionAttach = "attach"
)

type onPlanOutput struct {
	Host                  string        `json:"host"`
	Action                string        `json:"action"`
	Name                  string        `json:"name"`
	WorkspaceMode         string        `json:"workspace_mode"`
	SourcePath            string        `json:"source_path"`
	CanonicalPath         string        `json:"canonical_path"`
	Runtime               string        `json:"runtime"`
	Image                 string        `json:"image"`
	WillBuildImage        bool          `json:"will_build_image"`
	WillRecreateContainer bool          `json:"will_recreate_container,omitempty"`
	IsolationMode         string        `json:"isolation_mode"`
	Profile               string        `json:"profile"`
	Offline               bool          `json:"offline"`
	ReposToAttach         []string      `json:"repos_to_attach"`
	PendingPrepRepos      []string      `json:"pending_prep_repos,omitempty"`
	DepsPlan              []depPlanItem `json:"deps_plan"`
	Ports                 []portSpec    `json:"ports"`
	HooksConfigured       bool          `json:"hooks_configured"`
	TrustRequired         bool          `json:"trust_required"`
	Trusted               bool          `json:"trusted"`
}

type attachPlanOutput struct {
	Host                 string        `json:"host"`
	Action               string        `json:"action"`
	SessionID            string        `json:"session_id"`
	SessionName          string        `json:"session_name"`
	ReposToAttach        []string      `json:"repos_to_attach"`
	AlreadyAttached      []string      `json:"already_attached"`
	DepsPlan             []depPlanItem `json:"deps_plan"`
	WillRestartContainer bool          `json:"will_restart_container"`
	ContainerState       string        `json:"container_state"`
}

func openConfiguredStateStoreReadOnlyIfExists(stateRoot string) (*stateStore, bool, error) {
	dbPath := stateDBPath(stateRoot)
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	store, _, err := openStateStoreReadOnly(stateRoot)
	if err != nil {
		return nil, false, err
	}
	return store, true, nil
}

func classifyWorkspaceTargetError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return wrapCLIError(ExitNotFound, ErrCodeNotFound, err)
	}
	return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
}

func classifyRepoPathError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return wrapCLIError(ExitNotFound, ErrCodeNotFound, err)
	}
	return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
}

func classifyRuntimeResolveError(err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "unsupported container runtime") || strings.Contains(lower, "runtime is required") {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
}

// checkImageBuildNeeded determines whether image needs to be built locally
// without triggering any build.
func checkImageBuildNeeded(
	ctx context.Context,
	rt containerRuntime,
	image string,
	sourceRoot string,
	projectCfg ProjectConfig,
) (bool, string, error) {
	containerfile := ""
	if strings.TrimSpace(projectCfg.Container.Containerfile) != "" {
		resolved, err := validatePathInsideRoot(sourceRoot, projectCfg.Container.Containerfile, "container.containerfile")
		if err != nil {
			return false, "", wrapCLIError(ExitPolicyRefused, ErrCodePolicyRefused, err)
		}
		containerfile = resolved
	}
	if containerfile == "" && image != defaultBuiltImage {
		return false, "", nil
	}
	if rt == nil {
		return true, containerfile, nil
	}
	exists, err := rt.ImageExists(ctx, image)
	if err != nil {
		return false, containerfile, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	return !exists, containerfile, nil
}

// planAttachRepos validates requested repository names against a whole-workspace
// session and partitions them into repos to attach and already-attached repos
// without creating worktrees or mutating state.
func planAttachRepos(session sessionRecord, repoNames []string) ([]string, []string, error) {
	if session.WorkspaceMode != workspaceModeWorkspace {
		return nil, nil, newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("session %s is a single-repo session (%s); `work attach` applies to whole-workspace sessions", session.ID, session.WorkspaceMode),
			nil,
		)
	}
	if strings.TrimSpace(session.SourcePath) == "" {
		return nil, nil, newCLIError(
			ExitUsage,
			ErrCodeConfigError,
			fmt.Sprintf("session %s has no source workspace path recorded", session.ID),
			nil,
		)
	}

	requested := parseRepoList(repoNames)
	if len(requested) == 0 {
		return nil, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "at least one repository name is required", nil)
	}

	existing := make(map[string]struct{}, len(session.AttachedRepos))
	for _, repo := range session.AttachedRepos {
		existing[repo.Name] = struct{}{}
	}

	toAttach := make([]string, 0, len(requested))
	alreadyAttached := make([]string, 0)
	seenAttach := make(map[string]struct{}, len(requested))
	seenAlready := make(map[string]struct{})

	for _, raw := range requested {
		relRepo, err := validateRelativeRepoPath(session.SourcePath, raw)
		if err != nil {
			return nil, nil, classifyRepoPathError(err)
		}
		if _, ok := existing[relRepo]; ok {
			if _, dup := seenAlready[relRepo]; !dup {
				seenAlready[relRepo] = struct{}{}
				alreadyAttached = append(alreadyAttached, relRepo)
			}
			continue
		}
		if _, dup := seenAttach[relRepo]; !dup {
			seenAttach[relRepo] = struct{}{}
			toAttach = append(toAttach, relRepo)
		}
	}
	return toAttach, alreadyAttached, nil
}

// checkAttachReposNeedRestart inspects whether attaching reposToAttach requires
// recreating/restarting session's container to bind-mount a missing .git common
// dir or missing Pi/Claude transcript directory (across both worktree and
// private isolation modes).
func checkAttachReposNeedRestart(
	ctx context.Context,
	cfg *Config,
	rt containerRuntime,
	session sessionRecord,
	reposToAttach []string,
) (bool, containerState, string, string, error) {
	if rt == nil {
		return false, containerState(session.Status), "", "", nil
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return false, containerStateMissing, "", "", wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
	}
	if len(reposToAttach) == 0 || state == containerStateMissing {
		return false, state, "", "", nil
	}

	hostHome, _ := os.UserHomeDir()
	privateMode := isPrivateIsolationSession(session)
	needsRestart := false
	blockingRepo := ""
	missingMount := ""
	for _, relRepo := range reposToAttach {
		if !privateMode {
			sourceRepo := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
			commonDir, err := gitCommonDir(ctx, sourceRepo)
			if err != nil {
				return false, state, relRepo, "", err
			}
			mounted, mountErr := rt.HasMount(ctx, session.ContainerName, commonDir)
			if mountErr != nil || !mounted {
				needsRestart = true
				blockingRepo = relRepo
				missingMount = commonDir
				break
			}
			if gitDirHasWorktreeConfigEnabled(ctx, commonDir) {
				needsRestart = true
				blockingRepo = relRepo
				missingMount = filepath.Join(commonDir, "worktrees", "*", "config.worktree")
				break
			}
		}
		for _, target := range requiredTranscriptMountTargetsForRepos(cfg, session, hostHome, []string{relRepo}) {
			mounted, mountErr := rt.HasMount(ctx, session.ContainerName, target)
			if mountErr != nil || !mounted {
				needsRestart = true
				blockingRepo = relRepo
				missingMount = target
				break
			}
		}
		if needsRestart {
			break
		}
	}
	return needsRestart, state, blockingRepo, missingMount, nil
}

func (a *App) runOnPlanLocal(ctx context.Context, cfg *Config, opts sessionCreateOptions, jsonOutput bool) error {
	resolvedProf, err := resolveProfile(cfg, opts.Profile)
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}

	store, hasStore, err := openConfiguredStateStoreReadOnlyIfExists(stateRoot)
	if err != nil {
		return err
	}
	if hasStore {
		defer func() { _ = store.close() }()
		if existing, found, findErr := store.findSessionByName(ctx, opts.Name); findErr != nil {
			return findErr
		} else if found {
			if opts.IfExists != ifExistsReuse {
				return newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("session %q already exists (id %s); run `work resume %s` to enter it or `work rm %s` to remove it", opts.Name, existing.ID, opts.Name, opts.Name),
					nil,
				)
			}
			if err := validateReuseCompatibility(ctx, opts, existing); err != nil {
				return err
			}
			return a.runOnPlanReuseLocal(ctx, cfg, store, stateRoot, existing, opts, jsonOutput)
		}
	}

	target, err := detectWorkspaceTarget(ctx, opts.WorkspacePath, opts.ForceWorkspaceRoot)
	if err != nil {
		return classifyWorkspaceTargetError(err)
	}
	baseRef := strings.TrimSpace(opts.BaseRef)
	projectCfg, rawProjectCfg, _, err := loadProjectConfigForTargetWithRaw(ctx, target, baseRef)
	if err != nil {
		return err
	}

	canonicalPath, err := resolveContainerProjectPath(cfg, projectCfg, target, opts.MountPath)
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	canonicalRoot := cfg.Container.EffectiveCanonicalRoot()
	if strings.TrimSpace(projectCfg.Container.CanonicalRoot) != "" {
		canonicalRoot = path.Clean(strings.TrimSpace(projectCfg.Container.CanonicalRoot))
	}
	containerHome := resolveContainerHome(cfg, projectCfg)
	if err := validateContainerPathSeparation("container.project_path", canonicalPath, "container.home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerPathSeparation("container.canonical_root", canonicalRoot, "container.home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}

	runtimeRequested, image, _, _, _ := resolveEffectiveContainerSettings(cfg, projectCfg, opts.RuntimeOverride)
	if err := validateRuntimeName(runtimeRequested, false); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}

	var liveRT containerRuntime
	effectiveRuntime := runtimeRequested
	if resolvedRT, rtErr := a.resolveRuntime(ctx, runtimeRequested); rtErr == nil {
		effectiveRuntime = resolvedRT.Name()
		if resolvedRT.Available(ctx) == nil {
			liveRT = resolvedRT
		}
	}

	willBuildImage, _, err := checkImageBuildNeeded(ctx, liveRT, image, target.SourcePath, projectCfg)
	if err != nil {
		return err
	}

	isolationMode := resolveEffectiveIsolationModeWithProfile(cfg, resolvedProf, projectCfg, opts.IsolationOverride)
	offline := opts.Offline || resolvedProf.Network == networkNone

	reposToAttach := make([]string, 0)
	var plannedRepos []plannedDepRepo
	switch target.Mode {
	case workspaceModeWorktree:
		reposToAttach = append(reposToAttach, target.Name)
		plannedRepos = append(plannedRepos, plannedDepRepo{
			Name:             target.Name,
			SourcePath:       target.SourcePath,
			ContainerWorkdir: canonicalPath,
			BaseRef:          baseRef,
		})
	case workspaceModeWorkspace:
		selected, selErr := selectInitialWorkspaceRepos(target.SourcePath, opts.Repos)
		if selErr != nil {
			return classifyRepoPathError(selErr)
		}
		reposToAttach = append(reposToAttach, selected...)
		for _, relRepo := range selected {
			sourceRepo := filepath.Join(target.SourcePath, filepath.FromSlash(relRepo))
			plannedRepos = append(plannedRepos, plannedDepRepo{
				Name:             relRepo,
				SourcePath:       sourceRepo,
				ContainerWorkdir: path.Join(canonicalPath, relRepo),
				BaseRef:          baseRef,
			})
		}
	default:
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("unsupported workspace mode %q", target.Mode), nil)
	}

	imageKey := resolveImageKeyForDeps(ctx, liveRT, image)
	depsPlan, err := planDepsForRepos(ctx, cfg, store, stateRoot, resolvedProf, imageKey, plannedRepos, opts.NoDeps)
	if err != nil {
		return err
	}

	cfgPorts, portErr := projectCfg.effectivePorts()
	if portErr != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, portErr)
	}
	var pfPorts []portSpec
	if baseRef != "" {
		if target.Mode == workspaceModeWorktree {
			refPorts, refErr := discoverPitchforkPortsFromGitRef(ctx, target.SourcePath, baseRef)
			if refErr != nil {
				a.verbosef("ignoring malformed pitchfork.toml during port discovery: %v", refErr)
			} else {
				pfPorts = mergePortSpecs(pfPorts, refPorts)
			}
		} else {
			rootPorts, rootErr := discoverPitchforkPorts(target.SourcePath)
			if rootErr != nil {
				a.verbosef("ignoring malformed pitchfork.toml during port discovery: %v", rootErr)
			} else {
				pfPorts = mergePortSpecs(pfPorts, rootPorts)
			}
			for _, repo := range plannedRepos {
				refPorts, refErr := discoverPitchforkPortsFromGitRef(ctx, repo.SourcePath, baseRef)
				if refErr != nil {
					a.verbosef("ignoring malformed pitchfork.toml during port discovery: %v", refErr)
				} else {
					pfPorts = mergePortSpecs(pfPorts, refPorts)
				}
			}
		}
	} else {
		searchDirs := make([]string, 0, len(plannedRepos)+1)
		searchDirs = append(searchDirs, target.SourcePath)
		for _, repo := range plannedRepos {
			searchDirs = append(searchDirs, repo.SourcePath)
		}
		var pfErr error
		pfPorts, pfErr = discoverPitchforkPorts(searchDirs...)
		if pfErr != nil {
			a.verbosef("ignoring malformed pitchfork.toml during port discovery: %v", pfErr)
		}
	}
	mergedPorts := mergePortSpecs(opts.Ports, cfgPorts, pfPorts)
	if mergedPorts == nil {
		mergedPorts = []portSpec{}
	}

	type trustTarget struct {
		root     string
		rawBytes []byte
	}
	hooksConfigured := projectCfg.hasConfiguredHooks()
	trustRequired := projectConfigRequiresTrust(projectCfg)
	var requiredTrustTargets []trustTarget
	if trustRequired {
		requiredTrustTargets = append(requiredTrustTargets, trustTarget{root: target.SourcePath, rawBytes: rawProjectCfg})
	}
	if target.Mode == workspaceModeWorkspace {
		for _, repo := range plannedRepos {
			if repo.SourcePath == target.SourcePath {
				continue
			}
			var repoCfg ProjectConfig
			var repoRaw []byte
			var found bool
			var cfgErr error
			if baseRef != "" {
				repoCfg, repoRaw, found, cfgErr = loadProjectConfigFromGitRefWithRaw(ctx, repo.SourcePath, baseRef)
			} else {
				repoCfg, repoRaw, found, cfgErr = loadProjectConfigWithRaw(repo.SourcePath)
			}
			if cfgErr != nil {
				return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
			}
			if !found {
				continue
			}
			if len(repoCfg.effectiveOnAttachHooks()) > 0 {
				hooksConfigured = true
			}
			if childRepoConfigRequiresTrust(repoCfg) {
				trustRequired = true
				requiredTrustTargets = append(requiredTrustTargets, trustTarget{root: repo.SourcePath, rawBytes: repoRaw})
			}
		}
	}

	trusted := false
	switch {
	case trustRequired:
		trusted = true
		for _, tt := range requiredTrustTargets {
			ok, trustErr := isProjectConfigTrusted(ctx, store, cfg, tt.root, tt.rawBytes)
			if trustErr != nil {
				return trustErr
			}
			if !ok {
				trusted = false
				break
			}
		}
	case len(rawProjectCfg) > 0:
		ok, trustErr := isProjectConfigTrusted(ctx, store, cfg, target.SourcePath, rawProjectCfg)
		if trustErr != nil {
			return trustErr
		}
		trusted = ok
	}

	plan := onPlanOutput{
		Host:            "local",
		Action:          planActionOn,
		Name:            opts.Name,
		WorkspaceMode:   target.Mode,
		SourcePath:      target.SourcePath,
		CanonicalPath:   canonicalPath,
		Runtime:         effectiveRuntime,
		Image:           image,
		WillBuildImage:  willBuildImage,
		IsolationMode:   isolationMode,
		Profile:         resolvedProf.Name,
		Offline:         offline,
		ReposToAttach:   reposToAttach,
		DepsPlan:        depsPlan,
		Ports:           mergedPorts,
		HooksConfigured: hooksConfigured,
		TrustRequired:   trustRequired,
		Trusted:         trusted,
	}

	if jsonOutput {
		return json.NewEncoder(a.out).Encode(plan)
	}
	a.printOnPlan(plan)
	return nil
}

func (a *App) runOnPlanReuseLocal(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	existing sessionRecord,
	opts sessionCreateOptions,
	jsonOutput bool,
) error {
	var projectCfg ProjectConfig
	var rawProjectCfg []byte
	if strings.TrimSpace(existing.SourcePath) != "" {
		var cfgErr error
		projectCfg, rawProjectCfg, _, cfgErr = loadProjectConfigWithRaw(existing.SourcePath)
		if cfgErr != nil {
			return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
		}
	}

	effectiveRuntime := strings.TrimSpace(existing.Runtime)
	var liveRT containerRuntime
	if resolvedRT, rtErr := a.resolveSessionRuntime(ctx, cfg, existing, opts.RuntimeOverride); rtErr == nil {
		if effectiveRuntime == "" {
			effectiveRuntime = resolvedRT.Name()
		}
		if resolvedRT.Available(ctx) == nil {
			liveRT = resolvedRT
		}
	}

	willRecreate := false
	willBuildImage := false
	hostHome, _ := os.UserHomeDir()
	if liveRT != nil {
		if state, stateErr := liveRT.InspectState(ctx, existing.ContainerName); stateErr == nil {
			switch state {
			case containerStateMissing:
				willRecreate = true
			case containerStateStopped:
				willRecreate = stoppedContainerNeedsRecreateForOS(ctx, runtime.GOOS, cfg, liveRT, existing, hostHome)
			}
		}
		if willRecreate {
			var buildErr error
			willBuildImage, _, buildErr = checkImageBuildNeeded(ctx, liveRT, existing.Image, existing.SourcePath, projectCfg)
			if buildErr != nil {
				return buildErr
			}
		}
	}

	ports := []portSpec{}
	if strings.TrimSpace(stateRoot) != "" && strings.TrimSpace(existing.ProjectKey) != "" && strings.TrimSpace(existing.ID) != "" {
		if loadedPorts, loadErr := loadSessionPorts(sessionDirForRecord(stateRoot, existing)); loadErr == nil && len(loadedPorts) > 0 {
			ports = loadedPorts
		}
	}

	existingProf, profErr := resolveProfile(cfg, existing.Profile)
	if profErr != nil {
		existingProf, _ = builtinProfileBase(profileTrusted)
	}

	var pendingPrepNames []string
	var pendingPlannedRepos []plannedDepRepo
	for _, repo := range existing.AttachedRepos {
		if !repo.PendingPrep {
			continue
		}
		pendingPrepNames = append(pendingPrepNames, repo.Name)
		if !repo.PendingNoDeps {
			pendingPlannedRepos = append(pendingPlannedRepos, plannedDepRepo{
				Name:             repo.Name,
				SourcePath:       repo.SourcePath,
				WorktreePath:     repo.WorktreePath,
				BaseCommit:       repo.BaseCommit,
				ContainerWorkdir: containerRepoWorkdir(existing, repo),
			})
		}
	}

	depsPlan := []depPlanItem{}
	if len(pendingPlannedRepos) > 0 {
		imageKey := resolveSessionImageKeyForDeps(ctx, liveRT, existing, willRecreate)
		planned, depErr := planDepsForRepos(ctx, cfg, store, stateRoot, existingProf, imageKey, pendingPlannedRepos, false)
		if depErr != nil {
			return depErr
		}
		depsPlan = planned
	}

	type reuseTrustTarget struct {
		root     string
		rawBytes []byte
	}
	hooksConfigured := projectCfg.hasConfiguredHooks()
	trustRequired := projectConfigRequiresTrust(projectCfg)
	var requiredTrustTargets []reuseTrustTarget
	if trustRequired && strings.TrimSpace(existing.SourcePath) != "" {
		requiredTrustTargets = append(requiredTrustTargets, reuseTrustTarget{root: existing.SourcePath, rawBytes: rawProjectCfg})
	}
	for _, repo := range existing.AttachedRepos {
		if !repo.PendingPrep || strings.TrimSpace(repo.SourcePath) == "" {
			continue
		}
		repoCfg, repoRaw, found, cfgErr := loadAttachedRepoProjectConfigWithRaw(ctx, repo)
		if cfgErr != nil {
			return wrapCLIError(ExitUsage, ErrCodeConfigError, cfgErr)
		}
		if !found {
			continue
		}
		repoNeedsTrust := false
		if len(repoCfg.effectiveOnAttachHooks()) > 0 {
			hooksConfigured = true
			repoNeedsTrust = true
		}
		if projectConfigHasCustomDepOverrides(repoCfg) {
			repoNeedsTrust = true
		}
		if repoNeedsTrust {
			trustRequired = true
			requiredTrustTargets = append(requiredTrustTargets, reuseTrustTarget{root: repo.SourcePath, rawBytes: repoRaw})
		}
	}

	trusted := false
	switch {
	case trustRequired:
		trusted = true
		for _, tt := range requiredTrustTargets {
			ok, trustErr := isProjectConfigTrusted(ctx, store, cfg, tt.root, tt.rawBytes)
			if trustErr != nil {
				return trustErr
			}
			if !ok {
				trusted = false
				break
			}
		}
	case len(rawProjectCfg) > 0 && strings.TrimSpace(existing.SourcePath) != "":
		ok, trustErr := isProjectConfigTrusted(ctx, store, cfg, existing.SourcePath, rawProjectCfg)
		if trustErr != nil {
			return trustErr
		}
		trusted = ok
	}

	profileName := strings.TrimSpace(existing.Profile)
	if profileName == "" {
		profileName = profileTrusted
	}

	plan := onPlanOutput{
		Host:                  "local",
		Action:                planActionOn,
		Name:                  existing.Name,
		WorkspaceMode:         existing.WorkspaceMode,
		SourcePath:            existing.SourcePath,
		CanonicalPath:         existing.ContainerProjectPath,
		Runtime:               effectiveRuntime,
		Image:                 existing.Image,
		WillBuildImage:        willBuildImage,
		WillRecreateContainer: willRecreate,
		IsolationMode:         effectiveSessionIsolationMode(existing),
		Profile:               profileName,
		Offline:               existing.Offline,
		ReposToAttach:         []string{},
		PendingPrepRepos:      pendingPrepNames,
		DepsPlan:              depsPlan,
		Ports:                 ports,
		HooksConfigured:       hooksConfigured,
		TrustRequired:         trustRequired,
		Trusted:               trusted,
	}

	if jsonOutput {
		return json.NewEncoder(a.out).Encode(plan)
	}
	a.printOnPlan(plan)
	return nil
}

func (a *App) printOnPlan(plan onPlanOutput) {
	_, _ = fmt.Fprintf(a.out, "Plan: work on %s (%s)\n", plan.Name, plan.WorkspaceMode)
	_, _ = fmt.Fprintf(a.out, "  Source:          %s\n", plan.SourcePath)
	_, _ = fmt.Fprintf(a.out, "  Canonical path:  %s\n", plan.CanonicalPath)
	_, _ = fmt.Fprintf(a.out, "  Runtime:         %s\n", plan.Runtime)
	_, _ = fmt.Fprintf(a.out, "  Image:           %s (will build: %v)\n", plan.Image, plan.WillBuildImage)
	if plan.WillRecreateContainer {
		_, _ = fmt.Fprintf(a.out, "  Recreate:        %v\n", plan.WillRecreateContainer)
	}
	_, _ = fmt.Fprintf(a.out, "  Isolation:       %s\n", plan.IsolationMode)
	_, _ = fmt.Fprintf(a.out, "  Profile:         %s (offline: %v)\n", plan.Profile, plan.Offline)
	if len(plan.ReposToAttach) > 0 {
		_, _ = fmt.Fprintf(a.out, "  Repos to attach: %s\n", strings.Join(plan.ReposToAttach, ", "))
	} else {
		_, _ = fmt.Fprintln(a.out, "  Repos to attach: (none)")
	}
	if len(plan.PendingPrepRepos) > 0 {
		_, _ = fmt.Fprintf(a.out, "  Pending prep:    %s\n", strings.Join(plan.PendingPrepRepos, ", "))
	}
	if len(plan.DepsPlan) > 0 {
		_, _ = fmt.Fprintln(a.out, "  Deps plan:")
		for _, item := range plan.DepsPlan {
			_, _ = fmt.Fprintf(a.out, "    - %s/%s: %s\n", item.Repo, item.Target, item.Status)
		}
	}
	if len(plan.Ports) > 0 {
		portLabels := make([]string, 0, len(plan.Ports))
		for _, p := range plan.Ports {
			if p.Name != "" {
				portLabels = append(portLabels, fmt.Sprintf("%s:%d", p.Name, p.ContainerPort))
			} else {
				portLabels = append(portLabels, fmt.Sprintf("%d", p.ContainerPort))
			}
		}
		_, _ = fmt.Fprintf(a.out, "  Ports:           %s\n", strings.Join(portLabels, ", "))
	}
	_, _ = fmt.Fprintf(a.out, "  Hooks:           %v (trust required: %v, trusted: %v)\n", plan.HooksConfigured, plan.TrustRequired, plan.Trusted)
}

func (a *App) runAttachPlanLocal(
	ctx context.Context,
	cfg *Config,
	sessionRef string,
	repos []string,
	noDeps bool,
	noRestart bool,
	jsonOutput bool,
) error {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	store, hasStore, err := openConfiguredStateStoreReadOnlyIfExists(stateRoot)
	if err != nil {
		return err
	}
	if !hasStore {
		return formatSessionLookupError(sessionRef, errSessionNotFound)
	}
	defer func() { _ = store.close() }()

	session, err := store.resolveSession(ctx, sessionRef)
	if err != nil {
		return formatSessionLookupError(sessionRef, err)
	}

	toAttach, alreadyAttached, err := planAttachRepos(session, repos)
	if err != nil {
		return err
	}

	var liveRT containerRuntime
	if rt, rtErr := a.resolveSessionRuntime(ctx, cfg, session, ""); rtErr == nil && rt.Available(ctx) == nil {
		liveRT = rt
	}

	needsRestart, liveState, _, _, err := checkAttachReposNeedRestart(ctx, cfg, liveRT, session, toAttach)
	if err != nil {
		return err
	}
	containerStateStr := string(liveState)
	if strings.TrimSpace(containerStateStr) == "" {
		containerStateStr = string(containerStateMissing)
	}

	plannedRepos := make([]plannedDepRepo, 0, len(toAttach))
	for _, relRepo := range toAttach {
		sourceRepo := filepath.Join(session.SourcePath, filepath.FromSlash(relRepo))
		plannedRepos = append(plannedRepos, plannedDepRepo{
			Name:             relRepo,
			SourcePath:       sourceRepo,
			ContainerWorkdir: path.Join(session.ContainerProjectPath, relRepo),
		})
	}
	resolvedProf, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	willRestart := needsRestart && !noRestart && liveState == containerStateRunning
	imageKey := resolveSessionImageKeyForDeps(ctx, liveRT, session, willRestart || liveState == containerStateMissing || (liveState == containerStateStopped && needsRestart))
	depsPlan, err := planDepsForRepos(ctx, cfg, store, stateRoot, resolvedProf, imageKey, plannedRepos, noDeps)
	if err != nil {
		return err
	}

	plan := attachPlanOutput{
		Host:                 "local",
		Action:               planActionAttach,
		SessionID:            session.ID,
		SessionName:          session.Name,
		ReposToAttach:        toAttach,
		AlreadyAttached:      alreadyAttached,
		DepsPlan:             depsPlan,
		WillRestartContainer: willRestart,
		ContainerState:       containerStateStr,
	}

	if jsonOutput {
		return json.NewEncoder(a.out).Encode(plan)
	}
	a.printAttachPlan(plan)
	return nil
}

func (a *App) printAttachPlan(plan attachPlanOutput) {
	_, _ = fmt.Fprintf(a.out, "Plan: work attach %s (%s)\n", plan.SessionName, plan.SessionID)
	_, _ = fmt.Fprintf(a.out, "  Container state:        %s\n", plan.ContainerState)
	_, _ = fmt.Fprintf(a.out, "  Will restart container: %v\n", plan.WillRestartContainer)
	if len(plan.ReposToAttach) > 0 {
		_, _ = fmt.Fprintf(a.out, "  Repos to attach:        %s\n", strings.Join(plan.ReposToAttach, ", "))
	} else {
		_, _ = fmt.Fprintln(a.out, "  Repos to attach:        (none)")
	}
	if len(plan.AlreadyAttached) > 0 {
		_, _ = fmt.Fprintf(a.out, "  Already attached:       %s\n", strings.Join(plan.AlreadyAttached, ", "))
	}
	if len(plan.DepsPlan) > 0 {
		_, _ = fmt.Fprintln(a.out, "  Deps plan:")
		for _, item := range plan.DepsPlan {
			_, _ = fmt.Fprintf(a.out, "    - %s/%s: %s\n", item.Repo, item.Target, item.Status)
		}
	}
}
