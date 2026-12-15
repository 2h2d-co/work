package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	SessionID     string            `json:"session_id"`
	SessionName   string            `json:"session_name"`
	Host          string            `json:"host"`
	IsolationMode string            `json:"isolation_mode"`
	Message       string            `json:"message,omitempty"`
	Repos         []fetchRepoResult `json:"repos"`
}

func (a *App) newFetchCommand() *cobra.Command {
	var repoFilter []string
	var targetBranch string
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "fetch SESSION",
		Short:   "Fetch commits from a private session into host repository branches",
		Long:    "Fetch commits from a private session's copy-on-write isolated repositories into host repository branches using host-side git fetch with fsck object verification and host hooks disabled.",
		Example: "  work fetch fix-auth\n  work fetch fix-auth --repo api --branch review/fix-auth\n  work fetch fix-auth --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"fetch", sessionRef}
				for _, r := range parseRepoList(repoFilter) {
					remoteArgs = append(remoteArgs, "--repo", r)
				}
				if strings.TrimSpace(targetBranch) != "" {
					remoteArgs = append(remoteArgs, "--branch", strings.TrimSpace(targetBranch))
				}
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

			session, err := store.resolveSession(cmd.Context(), sessionRef)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}

			isolationMode := effectiveSessionIsolationMode(session)
			if !isPrivateIsolationSession(session) {
				msg := fmt.Sprintf("session %q uses %s isolation; its branches are already local in the host repository (nothing to fetch)", session.Name, isolationMode)
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(fetchSessionOutput{
						SessionID:     session.ID,
						SessionName:   session.Name,
						Host:          "local",
						IsolationMode: isolationMode,
						Message:       msg,
						Repos:         []fetchRepoResult{},
					})
				}
				_, _ = fmt.Fprintln(a.out, msg)
				return nil
			}

			selected, err := selectReposForDiff(session.AttachedRepos, repoFilter)
			if err != nil {
				return err
			}

			results := make([]fetchRepoResult, 0, len(selected))
			for _, repo := range selected {
				res, fetchErr := fetchPrivateRepoInSession(cmd.Context(), session.RepoPath, repo, targetBranch)
				if fetchErr != nil {
					return fetchErr
				}
				results = append(results, res)
			}
			sort.Slice(results, func(i, j int) bool {
				return results[i].Name < results[j].Name
			})

			out := fetchSessionOutput{
				SessionID:     session.ID,
				SessionName:   session.Name,
				Host:          "local",
				IsolationMode: isolationMode,
				Repos:         results,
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
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func validateFetchBranchName(ctx context.Context, repoDir string, branch string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return errors.New("branch name must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, ": \t\r\n\x00") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if _, err := runGit(ctx, repoDir, "check-ref-format", "--branch", trimmed); err != nil {
		return fmt.Errorf("invalid branch name %q: %w", branch, err)
	}
	return nil
}

func validatePinnedFetchBranchName(ctx context.Context, pinned pinnedSessionGit, branch string) error {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return errors.New("branch name must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, ": \t\r\n\x00") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if _, err := pinned.run(ctx, "check-ref-format", "--branch", trimmed); err != nil {
		return fmt.Errorf("invalid branch name %q: %w", branch, err)
	}
	return nil
}

func fetchPrivateRepo(ctx context.Context, repo attachedRepo, targetBranchOverride string) (fetchRepoResult, error) {
	return fetchPrivateRepoInSession(ctx, "", repo, targetBranchOverride)
}

func fetchPrivateRepoInSession(ctx context.Context, sessionRoot string, repo attachedRepo, targetBranchOverride string) (fetchRepoResult, error) {
	if strings.TrimSpace(repo.SourcePath) == "" {
		return fetchRepoResult{}, fmt.Errorf("repository %q has no host source path recorded", repo.Name)
	}
	if _, err := os.Stat(repo.SourcePath); err != nil {
		return fetchRepoResult{}, fmt.Errorf("host repository %q missing at %s: %w", repo.Name, repo.SourcePath, err)
	}
	if strings.TrimSpace(repo.WorktreePath) == "" {
		return fetchRepoResult{}, fmt.Errorf("repository %q has no session repository path recorded", repo.Name)
	}
	wtPath := repo.WorktreePath
	if strings.TrimSpace(sessionRoot) != "" {
		canonicalRoot, rel, relErr := resolveSessionWorktreeRel(sessionRoot, wtPath)
		if relErr != nil {
			return fetchRepoResult{}, fmt.Errorf("validate private repository %q path: %w", repo.Name, relErr)
		}
		if rel == "." {
			wtPath = canonicalRoot
		} else {
			wtPath = filepath.Join(canonicalRoot, rel)
		}
	}
	if _, err := os.Stat(wtPath); err != nil {
		return fetchRepoResult{}, fmt.Errorf("private repository %q missing at %s: %w", repo.Name, wtPath, err)
	}
	pinned, err := resolveValidatedWorktreeGit(ctx, isolationPrivate, wtPath, "")
	if err != nil {
		return fetchRepoResult{}, fmt.Errorf("validate private repository %q git boundary: %w", repo.Name, err)
	}

	pinnedBranch := strings.TrimSpace(repo.Branch)
	targetBranch := strings.TrimSpace(targetBranchOverride)

	var sourceBranch string
	if pinnedBranch != "" && pinned.branchExists(ctx, pinnedBranch) {
		sourceBranch = pinnedBranch
		if targetBranch == "" {
			targetBranch = pinnedBranch
		}
	} else {
		if targetBranch == "" {
			return fetchRepoResult{}, newCLIError(
				ExitPolicyRefused,
				ErrCodePolicyRefused,
				fmt.Sprintf(
					"refusing to fetch %s: recorded session branch %q does not exist in private repo; pass --branch to specify an explicit destination branch on the host",
					repo.Name,
					pinnedBranch,
				),
				nil,
			)
		}
		if current, err := pinned.run(ctx, "branch", "--show-current"); err == nil && strings.TrimSpace(current) != "" {
			sourceBranch = strings.TrimSpace(current)
		}
	}
	if err := validatePinnedFetchBranchName(ctx, pinned, sourceBranch); err != nil {
		return fetchRepoResult{}, fmt.Errorf("resolve source branch for %s: %w", repo.Name, err)
	}
	if err := validateFetchBranchName(ctx, repo.SourcePath, targetBranch); err != nil {
		return fetchRepoResult{}, fmt.Errorf("validate target branch for %s: %w", repo.Name, err)
	}

	var prevCommit string
	if gitBranchExists(ctx, repo.SourcePath, targetBranch) {
		if sha, err := gitResolveCommit(ctx, repo.SourcePath, "refs/heads/"+targetBranch); err == nil {
			prevCommit = sha
		}
	}

	refspec := "refs/heads/" + sourceBranch + ":refs/heads/" + targetBranch
	args := []string{
		"-c", "fetch.fsckObjects=true",
		"fetch", "--no-tags",
		"--upload-pack=git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.alternateRefsCommand= upload-pack",
		pinned.WorkTree,
		refspec,
	}
	if _, stderr, err := runGitCapture(ctx, repo.SourcePath, args...); err != nil {
		if stderr != "" {
			return fetchRepoResult{}, fmt.Errorf("fetch %s (%s): %w: %s", repo.Name, refspec, err, stderr)
		}
		return fetchRepoResult{}, fmt.Errorf("fetch %s (%s): %w", repo.Name, refspec, err)
	}

	newCommit, err := gitResolveCommit(ctx, repo.SourcePath, "refs/heads/"+targetBranch)
	if err != nil {
		return fetchRepoResult{}, fmt.Errorf("resolve fetched branch %s in %s: %w", targetBranch, repo.SourcePath, err)
	}

	return fetchRepoResult{
		Name:           repo.Name,
		SourcePath:     repo.SourcePath,
		SourceBranch:   sourceBranch,
		TargetBranch:   targetBranch,
		PreviousCommit: prevCommit,
		Commit:         newCommit,
		Updated:        prevCommit != newCommit,
	}, nil
}
