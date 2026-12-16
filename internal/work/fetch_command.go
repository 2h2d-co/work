package work

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

type fetchRepoResult struct {
	Name           string `json:"name"`
	SourcePath     string `json:"source_path"`
	SourceBranch   string `json:"source_branch"`
	TargetBranch   string `json:"target_branch"`
	PreviousCommit string `json:"previous_commit,omitempty"`
	Commit         string `json:"commit"`
	Updated        bool   `json:"updated"`
}

type fetchSessionOutput struct {
	SessionID   string            `json:"session_id"`
	SessionName string            `json:"session_name"`
	Host        string            `json:"host"`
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
		Long:    "Fetch commits from a session's isolated repositories into host repository branches by streaming a Git bundle out of an airgapped read-only container and verifying objects with fetch.fsckObjects=true on the host.",
		Example: "  work fetch fix-auth\n  work fetch fix-auth --repo api --branch review/fix-auth\n  work fetch fix-auth --json",
		Args:    cobra.ExactArgs(1),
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

			selected, err := selectReposForDiff(session.AttachedRepos, repoFilter)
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

			results := make([]fetchRepoResult, 0, len(selected))
			for _, repo := range selected {
				res, fetchErr := fetchPrivateRepoViaBundle(cmd.Context(), rt, image, session, repo, targetBranch, force)
				if fetchErr != nil {
					return fetchErr
				}
				results = append(results, res)
			}
			sort.Slice(results, func(i, j int) bool {
				return results[i].Name < results[j].Name
			})

			out := fetchSessionOutput{
				SessionID:   session.ID,
				SessionName: session.Name,
				Host:        "local",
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
				_, _ = fmt.Fprintf(a.out, "Fetched %s: %s -> %s (%s)\n", r.Name, r.SourceBranch, r.TargetBranch, r.Commit)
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

func validateFetchBranchName(ctx context.Context, repoDir string, branch string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "branch name must not be empty", nil)
	}
	if trimmed == "@" || trimmed == "HEAD" || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, ": \t\r\n\x00") {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid branch name %q", branch), nil)
	}
	if _, err := runGit(ctx, repoDir, "check-ref-format", "refs/heads/"+trimmed); err != nil {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid branch name %q: %v", branch, err), err)
	}
	return nil
}
