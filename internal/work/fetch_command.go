package work

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

type fetchSessionOutput struct {
	SessionName string            `json:"session_name"`
	Message     string            `json:"message,omitempty"`
	Repos       []fetchRepoResult `json:"repos"`
}

func (a *App) newFetchCommand() *cobra.Command {
	var repoFilter []string
	var targetBranch string
	var force bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "fetch SESSION",
		Short:   "Fetch commits from a session into host repository branches",
		Long:    "Fetch commits from a session's isolated repositories into host repository branches by streaming a Git bundle out of an airgapped read-only container, verifying objects with fsckObjects=true, and applying pure Git plumbing on the host.",
		Example: "  work fetch fix-auth\n  work fetch fix-auth --repo api --branch review/fix-auth\n  work fetch fix-auth --json",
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
			if cmd.Flags().Changed("branch") && strings.TrimSpace(targetBranch) == "" {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--branch value must not be empty", nil)
			}
			if len(selected) > 1 && strings.TrimSpace(targetBranch) != "" {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--branch requires selecting a single repository (use --repo)", nil)
			}

			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, session)
			if err != nil {
				return err
			}
			image := strings.TrimSpace(session.Image)
			if image == "" {
				image = cfg.Container.BaseImage
			}

			results, err := fetchReposViaExporter(cmd.Context(), rt, image, sessionDir, selected, targetBranch, force)
			if err != nil {
				return err
			}
			sort.Slice(results, func(i, j int) bool {
				return results[i].Name < results[j].Name
			})

			for _, r := range results {
				if r.WorktreeDiffers {
					_, _ = fmt.Fprintf(a.errOut, "Warning: %s has uncommitted worktree changes not included in fetched commit %s (run `work diff %s` to inspect)\n",
						sanitizeTerminalText(r.Name), r.Commit, sanitizeTerminalText(session.Name))
				}
			}

			out := fetchSessionOutput{
				SessionName: session.Name,
				Repos:       results,
			}
			if len(results) == 0 {
				out.Message = fmt.Sprintf("no repositories attached to session %q", session.Name)
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(out)
			}
			if len(results) == 0 {
				_, _ = fmt.Fprintln(a.out, out.Message)
				return nil
			}
			for _, r := range results {
				_, _ = fmt.Fprintf(a.out, "Fetched %s: %s -> %s (%s)\n",
					sanitizeTerminalText(r.Name), sanitizeTerminalText(r.SourceBranch), sanitizeTerminalText(r.TargetBranch), r.Commit)
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&repoFilter, "repo", nil, "limit fetch to specific attached repository name(s)")
	cmd.Flags().StringVar(&targetBranch, "branch", "", "override destination branch name in the host repository (defaults to session branch)")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "force-update destination branch even if not a fast-forward")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}
