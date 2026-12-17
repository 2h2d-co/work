package work

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

type sessionStatusOutput struct {
	Name          string            `json:"name"`
	Runtime       string            `json:"runtime"`
	ContainerName string            `json:"container_name"`
	ContainerPath string            `json:"container_path"`
	ContainerHome string            `json:"container_home"`
	WorkspacePath string            `json:"workspace_path"`
	Profile       string            `json:"profile"`
	Offline       bool              `json:"offline,omitempty"`
	Image         string            `json:"image"`
	Status        string            `json:"status"`
	Labels        map[string]string `json:"labels,omitempty"`
	Ports         []publishedPort   `json:"ports,omitempty"`
	Repos         []repoGitStatus   `json:"repos"`
}

func (a *App) liveSessionStatus(ctx context.Context, cfg *Config, stateRoot string, session SessionSpec) string {
	if session.ArchivedAt != nil {
		return "archived"
	}
	rt, err := a.resolveSessionRuntime(ctx, cfg, session)
	if err != nil || rt.Available(ctx) != nil {
		return "unknown"
	}
	state, err := rt.InspectState(ctx, session.ContainerName)
	if err != nil {
		return "unknown"
	}
	if state == containerStateRunning {
		if verifyContainerOwnership(ctx, rt, stateRoot, session) != nil {
			return "unknown"
		}
		return string(containerStateRunning)
	}
	return string(containerStateStopped)
}

func (a *App) inspectSessionPublishedPorts(ctx context.Context, rt containerRuntime, session SessionSpec) []publishedPort {
	if rt == nil || strings.TrimSpace(session.ContainerName) == "" {
		return nil
	}
	live, err := rt.InspectPorts(ctx, session.ContainerName)
	if err != nil || len(live) == 0 {
		return nil
	}
	return enrichPublishedPorts(live, session.Ports)
}

func selectReposByFilter(repos []SessionRepo, filter []string, filterChanged bool) ([]SessionRepo, error) {
	if !filterChanged && len(filter) == 0 {
		out := make([]SessionRepo, len(repos))
		copy(out, repos)
		return out, nil
	}
	if len(filter) == 0 {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--repo value must not be empty", nil)
	}
	wanted := make([]string, 0, len(filter))
	for _, item := range filter {
		for _, part := range strings.Split(item, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--repo value must not be empty", nil)
			}
			wanted = append(wanted, trimmed)
		}
	}
	if len(wanted) == 0 {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--repo value must not be empty", nil)
	}

	byName := make(map[string]SessionRepo, len(repos))
	for _, r := range repos {
		byName[r.Name] = r
		if r.RelPath != "" && r.RelPath != "." {
			byName[r.RelPath] = r
		}
	}
	seen := make(map[string]struct{}, len(wanted))
	selected := make([]SessionRepo, 0, len(wanted))
	for _, name := range wanted {
		repo, ok := byName[name]
		if !ok {
			return nil, newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("repository %q is not attached to this session", name), nil)
		}
		if _, dup := seen[repo.RelPath]; dup {
			continue
		}
		seen[repo.RelPath] = struct{}{}
		selected = append(selected, repo)
	}
	return selected, nil
}

func formatRepoBranchDisplay(branch string, detached bool, headCommit string) string {
	if detached {
		if headCommit != "" {
			return "detached at " + shortCommitSHA(headCommit)
		}
		return "detached HEAD"
	}
	return sanitizeTerminalText(branch)
}

func (a *App) newStatusCommand() *cobra.Command {
	var repoFilter []string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "status SESSION",
		Short:   "Inspect container and Git status for a session",
		Long:    "Inspect live container status and verified Git status for a session via the airgapped exporter and host-private review repository.",
		Example: "  work status fix-auth\n  work status fix-auth --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionName(sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, sessionDir, err := store.Get(sessionName)
			if err != nil {
				return err
			}

			selected, err := selectReposByFilter(session.Repos, repoFilter, cmd.Flags().Changed("repo"))
			if err != nil {
				return err
			}

			rt, rtErr := a.resolveSessionRuntime(cmd.Context(), cfg, session)
			liveStatus := string(containerStateStopped)
			var ports []publishedPort
			var inspectErr error
			if rtErr != nil {
				liveStatus = "unknown"
				inspectErr = rtErr
			} else if availErr := rt.Available(cmd.Context()); availErr != nil {
				liveStatus = "unknown"
				inspectErr = availErr
			} else {
				state, stateErr := rt.InspectState(cmd.Context(), session.ContainerName)
				if stateErr != nil {
					liveStatus = "unknown"
				} else if state == containerStateRunning {
					if verifyContainerOwnership(cmd.Context(), rt, store.Root(), session) != nil {
						liveStatus = "unknown"
					} else {
						liveStatus = string(containerStateRunning)
						ports = a.inspectSessionPublishedPorts(cmd.Context(), rt, session)
					}
				}
			}

			image := strings.TrimSpace(session.Image)
			if image == "" {
				image = cfg.Container.BaseImage
			}

			unknownRepoStatus := func(repo SessionRepo, cause error) repoGitStatus {
				return repoGitStatus{
					Name:            repo.Name,
					Branch:          repo.Branch,
					BaseCommit:      repo.BaseCommit,
					Status:          repoStatusUnknown,
					ChangedFiles:    []string{},
					InspectionError: sanitizeTerminalText(cause.Error()),
				}
			}
			repoStatuses := make([]repoGitStatus, 0, len(selected))
			for _, repo := range selected {
				if inspectErr != nil {
					repoStatuses = append(repoStatuses, unknownRepoStatus(repo, inspectErr))
					continue
				}
				st := func() repoGitStatus {
					expState, expErr := exportRepoToReviewRepo(cmd.Context(), rt, image, sessionDir, repo)
					if expErr != nil {
						return unknownRepoStatus(repo, expErr)
					}
					defer expState.Cleanup()
					inspected, stErr := inspectRepoStatusFromReview(cmd.Context(), repo, expState)
					if stErr != nil {
						return unknownRepoStatus(repo, stErr)
					}
					return inspected
				}()
				repoStatuses = append(repoStatuses, st)
			}
			sort.Slice(repoStatuses, func(i, j int) bool {
				return repoStatuses[i].Name < repoStatuses[j].Name
			})

			out := sessionStatusOutput{
				Name:          session.Name,
				Runtime:       session.Runtime,
				ContainerName: session.ContainerName,
				ContainerPath: session.ContainerProjectPath,
				ContainerHome: session.ContainerHome,
				WorkspacePath: filepath.Join(sessionDir, "workspace"),
				Profile:       session.Profile,
				Offline:       session.Offline,
				Image:         image,
				Status:        liveStatus,
				Labels:        maps.Clone(session.Labels),
				Ports:         ports,
				Repos:         repoStatuses,
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(out)
			}
			_, _ = fmt.Fprintf(a.out, "Session: %s (%s)\n", sanitizeTerminalText(out.Name), out.Status)
			_, _ = fmt.Fprintf(a.out, "Runtime: %s  Image: %s  Profile: %s\n", out.Runtime, sanitizeTerminalText(out.Image), sanitizeTerminalText(out.Profile))
			_, _ = fmt.Fprintf(a.out, "Workspace: %s -> %s\n", sanitizeTerminalText(out.WorkspacePath), sanitizeTerminalText(out.ContainerPath))
			for _, p := range out.Ports {
				label := fmt.Sprintf("%d", p.ContainerPort)
				if p.Name != "" {
					label = sanitizeTerminalText(p.Name) + ":" + label
				}
				_, _ = fmt.Fprintf(a.out, "Port: %s -> %s\n", label, sanitizeTerminalText(p.URL))
			}
			for _, r := range out.Repos {
				branchLabel := formatRepoBranchDisplay(r.Branch, r.DetachedHead, r.HeadCommit)
				if r.InspectionError != "" {
					_, _ = fmt.Fprintf(a.out, "Repo %s [%s]: error: %s\n", sanitizeTerminalText(r.Name), branchLabel, sanitizeTerminalText(r.InspectionError))
					continue
				}
				_, _ = fmt.Fprintf(a.out, "Repo %s [%s]: %s (ahead %d, behind %d, +%d ~%d -%d)\n",
					sanitizeTerminalText(r.Name), branchLabel, r.Status, r.Ahead, r.Behind, r.Added, r.Modified, r.Deleted)
				if len(r.SkippedNested) > 0 {
					sanitizedNested := make([]string, len(r.SkippedNested))
					for i, n := range r.SkippedNested {
						sanitizedNested[i] = sanitizeTerminalText(n)
					}
					_, _ = fmt.Fprintf(a.out, "  Skipped unborn/nested git repositories: %s\n", strings.Join(sanitizedNested, ", "))
				}
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&repoFilter, "repo", nil, "limit status to specific attached repository name(s)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newDiffCommand() *cobra.Command {
	var repoFilter []string
	var statOnly bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "diff SESSION",
		Short:   "Show verified Git diff for a session against its base commit",
		Long:    "Show the verified Git diff for a session's repositories via the airgapped exporter and host-private review repository, separating committed changes (imported by work fetch) from uncommitted worktree changes.",
		Example: "  work diff fix-auth\n  work diff fix-auth --stat\n  work diff fix-auth --repo api --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionName := args[0]
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}
			unlock, err := store.LockSessionName(sessionName)
			if err != nil {
				return err
			}
			defer unlock()

			session, sessionDir, err := store.Get(sessionName)
			if err != nil {
				return err
			}

			selected, err := selectReposByFilter(session.Repos, repoFilter, cmd.Flags().Changed("repo"))
			if err != nil {
				return err
			}

			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}
			image := strings.TrimSpace(session.Image)
			if image == "" {
				image = cfg.Container.BaseImage
			}

			outputs := make([]repoDiffOutput, 0, len(selected))
			for _, repo := range selected {
				diffOut, diffErr := func() (repoDiffOutput, error) {
					expState, expErr := exportRepoToReviewRepo(cmd.Context(), rt, image, sessionDir, repo)
					if expErr != nil {
						return repoDiffOutput{}, expErr
					}
					defer expState.Cleanup()
					return diffRepoFromReview(cmd.Context(), repo, expState, statOnly)
				}()
				if diffErr != nil {
					return diffErr
				}
				outputs = append(outputs, diffOut)
			}

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(map[string]any{
					"session_name": session.Name,
					"repos":        outputs,
				})
			}

			writeTextBlock := func(text string) {
				sanitized := sanitizeTerminalText(text)
				_, _ = fmt.Fprint(a.out, sanitized)
				if !strings.HasSuffix(sanitized, "\n") {
					_, _ = fmt.Fprintln(a.out)
				}
			}

			for i, out := range outputs {
				branchLabel := formatRepoBranchDisplay(out.Branch, out.DetachedHead, out.HeadCommit)
				if len(outputs) > 1 {
					if i > 0 {
						_, _ = fmt.Fprintln(a.out)
					}
					_, _ = fmt.Fprintf(a.out, "==> %s (%s)\n", sanitizeTerminalText(out.Name), branchLabel)
				} else if out.DetachedHead {
					_, _ = fmt.Fprintf(a.out, "Note: %s is on a detached HEAD (%s); pass --branch when running `work fetch`\n",
						sanitizeTerminalText(out.Name), branchLabel)
				}

				committedText := out.CommittedDiff
				uncommittedText := out.UncommittedDiff
				if statOnly {
					committedText = out.CommittedStat
					uncommittedText = out.UncommittedStat
				}

				if committedText == "" && !out.WorktreeDiffers {
					continue
				}

				_, _ = fmt.Fprintln(a.out, "--- Committed changes (base..HEAD, imported by `work fetch`) ---")
				if committedText != "" {
					writeTextBlock(committedText)
				} else {
					_, _ = fmt.Fprintln(a.out, "(none)")
				}

				if out.WorktreeDiffers {
					_, _ = fmt.Fprintln(a.out)
					_, _ = fmt.Fprintln(a.out, "--- Uncommitted worktree changes (HEAD..worktree, NOT imported by `work fetch`) ---")
					if uncommittedText != "" {
						writeTextBlock(uncommittedText)
					}
					if len(out.SkippedNested) > 0 {
						sanitizedNested := make([]string, len(out.SkippedNested))
						for j, n := range out.SkippedNested {
							sanitizedNested[j] = sanitizeTerminalText(n)
						}
						_, _ = fmt.Fprintf(a.out, "Note: skipped unborn/nested git repositories: %s\n", strings.Join(sanitizedNested, ", "))
					}
				}
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&repoFilter, "repo", nil, "limit diff to specific attached repository name(s)")
	cmd.Flags().BoolVar(&statOnly, "stat", false, "show diffstat summary only")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}
