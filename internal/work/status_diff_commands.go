package work

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

type sessionStatusOutput struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Runtime             string            `json:"runtime"`
	Host                string            `json:"host"`
	WorkspaceMode       string            `json:"workspace_mode"`
	ContainerName       string            `json:"container_name"`
	ContainerPath       string            `json:"container_path"`
	ContainerHome       string            `json:"container_home"`
	WorkspacePath       string            `json:"workspace_path"`
	Branch              string            `json:"branch"`
	BaseCommit          string            `json:"base_commit,omitempty"`
	Owner               string            `json:"owner,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
	Profile             string            `json:"profile,omitempty"`
	Offline             bool              `json:"offline,omitempty"`
	Image               string            `json:"image"`
	Status              string            `json:"status"`
	Ports               []publishedPort   `json:"ports,omitempty"`
	Repos               []repoGitStatus   `json:"repos"`
	ControlFilesDirty   bool              `json:"control_files_dirty,omitempty"`
	ChangedControlFiles []string          `json:"changed_control_files,omitempty"`
	ControlFilesError   string            `json:"control_files_error,omitempty"`
}

func (a *App) reconcileSessionsLiveStatus(ctx context.Context, cfg *Config, sessions []sessionRecord) []sessionRecord {
	if len(sessions) == 0 {
		return sessions
	}
	type rtEntry struct {
		rt    containerRuntime
		avail bool
	}
	cache := make(map[string]rtEntry)
	lookupRT := func(session sessionRecord) (containerRuntime, bool) {
		key := strings.TrimSpace(session.Runtime)
		if key == "" {
			key = cfg.Container.EffectiveRuntime()
		}
		if entry, ok := cache[key]; ok {
			return entry.rt, entry.avail
		}
		rt, err := a.resolveSessionRuntime(ctx, cfg, session, "")
		if err != nil {
			cache[key] = rtEntry{}
			return nil, false
		}
		avail := rt.Available(ctx) == nil
		cache[key] = rtEntry{rt: rt, avail: avail}
		return rt, avail
	}

	reconciled := make([]sessionRecord, len(sessions))
	copy(reconciled, sessions)
	for i := range reconciled {
		if reconciled[i].Status == sessionStatusArchived {
			continue
		}
		if strings.TrimSpace(reconciled[i].ContainerName) == "" {
			continue
		}
		rt, ok := lookupRT(reconciled[i])
		if !ok {
			continue
		}
		state, err := rt.InspectState(ctx, reconciled[i].ContainerName)
		if err != nil {
			continue
		}
		// Stateless 2-state containers are removed when stopped/killed; map an
		// absent container on an active session to "stopped" rather than "missing".
		if state == containerStateMissing {
			reconciled[i].Status = sessionStatusStopped
		} else {
			reconciled[i].Status = string(state)
		}
	}
	return reconciled
}

func (a *App) inspectPortsForSessionStatus(ctx context.Context, cfg *Config, session sessionRecord) []publishedPort {
	if session.Status != string(containerStateRunning) || strings.TrimSpace(session.ContainerName) == "" {
		return nil
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session, "")
	if err != nil || rt.Available(ctx) != nil {
		return nil
	}
	return a.inspectSessionPublishedPorts(ctx, cfg, rt, session)
}

func (a *App) buildSessionStatusOutput(ctx context.Context, cfg *Config, session sessionRecord, host string, ports []publishedPort) sessionStatusOutput {
	if host == "" {
		host = "local"
	}

	sessionRepos := sessionReposForSnapshot(session)
	var repos []repoGitStatus
	var controlFilesDirty bool
	var changedControlFiles []string
	var controlFilesError string

	image := strings.TrimSpace(session.Image)
	if image == "" && cfg != nil {
		image = cfg.Container.BaseImage
	}

	var inspectErr error
	if len(sessionRepos) > 0 || session.WorkspaceMode == workspaceModeWorkspace {
		rt, rtErr := a.resolveSessionRuntime(ctx, cfg, session, "")
		if rtErr != nil {
			inspectErr = rtErr
		} else if availErr := rt.Available(ctx); availErr != nil {
			inspectErr = availErr
		} else {
			res, sErr := inspectSessionWorkspaceInSandbox(ctx, rt, image, session)
			if sErr != nil {
				inspectErr = sErr
			} else {
				repos = res.Repos
				controlFilesDirty = res.ControlFilesDirty
				changedControlFiles = res.ChangedControlFiles
				controlFilesError = res.ControlFilesError
			}
		}
	}

	if inspectErr != nil {
		repos = make([]repoGitStatus, 0, len(sessionRepos))
		for _, repo := range sessionRepos {
			repos = append(repos, repoGitStatus{
				Name:            repo.Name,
				Branch:          repo.Branch,
				BaseCommit:      repo.BaseCommit,
				Status:          repoStatusUnknown,
				ChangedFiles:    []string{},
				InspectionError: inspectErr.Error(),
			})
		}
		if session.WorkspaceMode == workspaceModeWorkspace {
			controlFilesError = inspectErr.Error()
		}
	}
	if repos == nil {
		repos = []repoGitStatus{}
	}

	return sessionStatusOutput{
		ID:                  session.ID,
		Name:                session.Name,
		Runtime:             session.Runtime,
		Host:                host,
		WorkspaceMode:       session.WorkspaceMode,
		ContainerName:       session.ContainerName,
		ContainerPath:       session.ContainerProjectPath,
		ContainerHome:       session.ContainerHome,
		WorkspacePath:       session.RepoPath,
		Branch:              session.Branch,
		BaseCommit:          session.BaseCommit,
		Owner:               session.Owner,
		Labels:              maps.Clone(session.Labels),
		Profile:             session.Profile,
		Offline:             session.Offline,
		Image:               session.Image,
		Status:              session.Status,
		Ports:               ports,
		Repos:               repos,
		ControlFilesDirty:   controlFilesDirty,
		ChangedControlFiles: changedControlFiles,
		ControlFilesError:   controlFilesError,
	}
}

func (a *App) newStatusCommand() *cobra.Command {
	var allHosts bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "status [SESSION]",
		Short: "Show live container and Git status for one or all work sessions",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if allHosts {
				if len(args) > 0 {
					return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--all-hosts cannot be combined with a SESSION argument", nil)
				}
				return a.runAllHostsStatus(cmd.Context(), jsonOutput)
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

			if len(args) == 1 {
				session, err := store.resolveSession(cmd.Context(), args[0])
				if err != nil {
					return formatSessionLookupError(args[0], err)
				}
				reconciled := a.reconcileSessionsLiveStatus(cmd.Context(), cfg, []sessionRecord{session})
				ports := a.inspectPortsForSessionStatus(cmd.Context(), cfg, reconciled[0])
				out := a.buildSessionStatusOutput(cmd.Context(), cfg, reconciled[0], "local", ports)
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(out)
				}
				a.printSessionStatus(out)
				return nil
			}

			sessions, err := store.listSessions(cmd.Context(), false)
			if err != nil {
				return err
			}
			reconciled := a.reconcileSessionsLiveStatus(cmd.Context(), cfg, sessions)
			results := make([]sessionStatusOutput, 0, len(reconciled))
			for _, session := range reconciled {
				ports := a.inspectPortsForSessionStatus(cmd.Context(), cfg, session)
				results = append(results, a.buildSessionStatusOutput(cmd.Context(), cfg, session, "local", ports))
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(results)
			}
			if len(results) == 0 {
				return nil
			}
			for i, item := range results {
				if i > 0 {
					_, _ = fmt.Fprintln(a.out)
				}
				a.printSessionStatus(item)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&allHosts, "all-hosts", false, "query local and all configured remote hosts in parallel")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) printSessionStatus(s sessionStatusOutput) {
	a.printSessionStatusWithHost(s, "")
}

func (a *App) printSessionStatusWithHost(s sessionStatusOutput, hostPrefix string) {
	if hostPrefix != "" {
		_, _ = fmt.Fprintf(a.out, "[%s] Session: %s (%s) [%s]\n", hostPrefix, s.Name, s.ID, s.Status)
	} else {
		_, _ = fmt.Fprintf(a.out, "Session: %s (%s) [%s]\n", s.Name, s.ID, s.Status)
	}
	_, _ = fmt.Fprintf(a.out, "Runtime: %s  Branch: %s  Path: %s\n", s.Runtime, s.Branch, s.ContainerPath)
	if s.Owner != "" {
		_, _ = fmt.Fprintf(a.out, "Owner:   %s\n", s.Owner)
	}
	if len(s.Labels) > 0 {
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+s.Labels[k])
		}
		_, _ = fmt.Fprintf(a.out, "Labels:  %s\n", strings.Join(parts, ", "))
	}
	a.printPublishedPorts(s.Ports)
	for _, r := range s.Repos {
		var state string
		switch {
		case r.Status == repoStatusUnknown || r.InspectionError != "":
			if r.InspectionError != "" {
				state = fmt.Sprintf("unknown (%s)", r.InspectionError)
			} else {
				state = repoStatusUnknown
			}
		case r.Dirty:
			state = fmt.Sprintf("dirty (staged:%d unstaged:%d untracked:%d)", r.Staged, r.Unstaged, r.Untracked)
		default:
			state = repoStatusClean
		}
		branchLabel := r.Branch
		if branchLabel == "" {
			branchLabel = "(detached)"
		}
		_, _ = fmt.Fprintf(a.out, "  repo %-20s branch=%-24s ahead=%d behind=%d %s\n", r.Name, branchLabel, r.Ahead, r.Behind, state)
	}
	if s.ControlFilesError != "" {
		_, _ = fmt.Fprintf(a.out, "  control-files unknown (%s)\n", s.ControlFilesError)
	} else if s.ControlFilesDirty || len(s.ChangedControlFiles) > 0 {
		if len(s.ChangedControlFiles) > 0 {
			_, _ = fmt.Fprintf(a.out, "  control-files dirty (%d changed: %s)\n", len(s.ChangedControlFiles), strings.Join(s.ChangedControlFiles, ", "))
		} else {
			_, _ = fmt.Fprintln(a.out, "  control-files dirty")
		}
	}
}

func (a *App) newDiffCommand() *cobra.Command {
	var repoFilter []string
	var statOnly bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "diff SESSION",
		Short: "Show multi-repo Git diff across attached repositories in a session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]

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

			selected, err := selectReposForDiff(sessionReposForSnapshot(session), repoFilter)
			if err != nil {
				return err
			}

			rt, err := a.resolveSessionRuntime(cmd.Context(), cfg, session, "")
			if err != nil {
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			image := strings.TrimSpace(session.Image)
			if image == "" {
				image = cfg.Container.BaseImage
			}

			includeControl := len(parseRepoList(repoFilter)) == 0 && session.WorkspaceMode == workspaceModeWorkspace
			result, controlKey, err := diffSessionWorkspaceInSandbox(cmd.Context(), rt, image, session, selected, includeControl, statOnly)
			if err != nil {
				return err
			}

			names := make([]string, 0, len(result))
			for name := range result {
				names = append(names, name)
			}
			sort.Strings(names)

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(result)
			}

			for i, name := range names {
				entry := result[name]
				if len(names) > 1 || (controlKey != "" && name == controlKey) {
					if i > 0 {
						_, _ = fmt.Fprintln(a.out)
					}
					if controlKey != "" && name == controlKey {
						_, _ = fmt.Fprintln(a.out, "=== control-files ===")
					} else if entry.Branch != "" {
						_, _ = fmt.Fprintf(a.out, "=== %s (%s) ===\n", name, entry.Branch)
					} else {
						_, _ = fmt.Fprintf(a.out, "=== %s (detached HEAD) ===\n", name)
					}
				}
				if statOnly {
					_, _ = fmt.Fprint(a.out, entry.Stat)
				} else {
					_, _ = fmt.Fprint(a.out, entry.Diff)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&repoFilter, "repo", nil, "limit diff to specific attached repository name(s)")
	cmd.Flags().BoolVar(&statOnly, "stat", false, "show diffstat summary only")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output keyed by repository name")
	return cmd
}

func selectReposForDiff(attached []attachedRepo, filter []string) ([]attachedRepo, error) {
	wanted := parseRepoList(filter)
	if len(wanted) == 0 {
		return attached, nil
	}
	byName := make(map[string]attachedRepo, len(attached))
	for _, repo := range attached {
		byName[repo.Name] = repo
	}
	seen := make(map[string]struct{}, len(wanted))
	selected := make([]attachedRepo, 0, len(wanted))
	for _, name := range wanted {
		if _, dup := seen[name]; dup {
			continue
		}
		repo, ok := byName[name]
		if !ok {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("repository %q is not attached to this session", name), nil)
		}
		seen[name] = struct{}{}
		selected = append(selected, repo)
	}
	return selected, nil
}
