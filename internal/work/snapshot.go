package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

const (
	snapshotsDirName   = "snapshots"
	snapshotManifestFN = "manifest.json"
	snapshotTreeDir    = "tree"
	snapshotIndexDir   = "git-index"
)

var (
	errSnapshotNotFound  = errors.New("snapshot not found")
	errSnapshotAmbiguous = errors.New("snapshot reference is ambiguous")
)

type snapshotRepoRecord struct {
	Name        string `json:"name"`
	WorktreeRel string `json:"worktree_rel"`
	Branch      string `json:"branch"`
	HeadSHA     string `json:"head_sha"`
	IndexSaved  bool   `json:"index_saved"`
}

type snapshotManifest struct {
	ID            string               `json:"id"`
	Label         string               `json:"label"`
	SessionID     string               `json:"session_id"`
	CreatedAt     time.Time            `json:"created_at"`
	WorkspaceMode string               `json:"workspace_mode"`
	Repos         []snapshotRepoRecord `json:"repos"`
}

type snapshotJSONOutput struct {
	ID            string               `json:"id"`
	Label         string               `json:"label"`
	SessionID     string               `json:"session_id"`
	SessionName   string               `json:"session_name"`
	Host          string               `json:"host"`
	CreatedAt     time.Time            `json:"created_at"`
	WorkspaceMode string               `json:"workspace_mode"`
	Repos         []snapshotRepoRecord `json:"repos"`
}

type snapshotRestoreJSONOutput struct {
	ID            string               `json:"id"`
	Label         string               `json:"label"`
	SessionID     string               `json:"session_id"`
	SessionName   string               `json:"session_name"`
	Host          string               `json:"host"`
	Restored      bool                 `json:"restored"`
	WorkspaceMode string               `json:"workspace_mode"`
	Repos         []snapshotRepoRecord `json:"repos"`
}

type snapshotRemoveJSONOutput struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	Host        string `json:"host"`
	Removed     bool   `json:"removed"`
}

func (a *App) newSnapshotCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "snapshot",
		Short:   "Save, restore, list, and remove session workspace snapshots",
		Long:    "Create instant copy-on-write checkpoints of a session workspace (including Git HEAD, index, tracked, untracked, and ignored files) and restore them in-place without recreating containers.",
		Example: "  work snapshot save fix-auth pre-refactor\n  work snapshot list fix-auth\n  work snapshot restore fix-auth pre-refactor\n  work snapshot rm fix-auth pre-refactor",
	}
	cmd.AddCommand(a.newSnapshotSaveCommand())
	cmd.AddCommand(a.newSnapshotRestoreCommand())
	cmd.AddCommand(a.newSnapshotListCommand())
	cmd.AddCommand(a.newSnapshotRemoveCommand())
	return cmd
}

func (a *App) newSnapshotSaveCommand() *cobra.Command {
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "save SESSION [LABEL]",
		Short:   "Save an instant copy-on-write snapshot of a session workspace",
		Example: "  work snapshot save fix-auth\n  work snapshot save fix-auth before-migration --json",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			var label string
			if len(args) == 2 {
				validated, err := validateSnapshotLabel(args[1])
				if err != nil {
					return err
				}
				label = validated
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"snapshot", "save", sessionRef}
				if label != "" {
					remoteArgs = append(remoteArgs, label)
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

			manifest, updatedSession, err := saveSessionSnapshot(cmd.Context(), store, stateRoot, session, label)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(snapshotToJSON(manifest, updatedSession, "local"))
			}
			if manifest.Label != "" {
				_, _ = fmt.Fprintf(a.out, "Saved snapshot %s (%s) for session %s (%s)\n", manifest.ID, manifest.Label, updatedSession.Name, updatedSession.ID)
			} else {
				_, _ = fmt.Fprintf(a.out, "Saved snapshot %s for session %s (%s)\n", manifest.ID, updatedSession.Name, updatedSession.ID)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

type snapshotRestoreOptions struct {
	PreserveAttached bool
	Force            bool
}

func (a *App) newSnapshotRestoreCommand() *cobra.Command {
	var host string
	var preserveAttached bool
	var force bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "restore SESSION SNAPSHOT",
		Short:   "Restore a session workspace in-place from a saved snapshot",
		Example: "  work snapshot restore fix-auth before-migration",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			snapRef, err := validateSnapshotRef(args[1])
			if err != nil {
				return err
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"snapshot", "restore", sessionRef, snapRef}
				if preserveAttached {
					remoteArgs = append(remoteArgs, "--preserve-attached")
				}
				if force {
					remoteArgs = append(remoteArgs, "--force")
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

			manifest, updatedSession, err := restoreSessionSnapshot(cmd.Context(), store, stateRoot, session, snapRef, snapshotRestoreOptions{
				PreserveAttached: preserveAttached,
				Force:            force,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(snapshotRestoreJSONOutput{
					ID:            manifest.ID,
					Label:         manifest.Label,
					SessionID:     updatedSession.ID,
					SessionName:   updatedSession.Name,
					Host:          "local",
					Restored:      true,
					WorkspaceMode: manifest.WorkspaceMode,
					Repos:         manifest.Repos,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Restored snapshot %s for session %s (%s)\n", manifest.ID, updatedSession.Name, updatedSession.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&preserveAttached, "preserve-attached", false, "preserve repositories attached after the snapshot was saved")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "restore snapshot even when repositories were attached after the snapshot (preserving their subtrees)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newSnapshotListCommand() *cobra.Command {
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "list SESSION",
		Short:   "List saved snapshots for a session",
		Example: "  work snapshot list fix-auth --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"snapshot", "list", sessionRef}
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

			manifests, err := listSessionSnapshots(stateRoot, session)
			if err != nil {
				return err
			}
			if jsonOutput {
				items := make([]snapshotJSONOutput, 0, len(manifests))
				for _, m := range manifests {
					items = append(items, snapshotToJSON(m, session, "local"))
				}
				return json.NewEncoder(a.out).Encode(items)
			}
			if len(manifests) == 0 {
				return nil
			}
			writer := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(writer, "ID\tLABEL\tCREATED\tREPOS")
			for _, m := range manifests {
				labelCol := m.Label
				if labelCol == "" {
					labelCol = "-"
				}
				_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%d\n",
					m.ID, labelCol, m.CreatedAt.UTC().Format(time.RFC3339), len(m.Repos))
			}
			return writer.Flush()
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newSnapshotRemoveCommand() *cobra.Command {
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "rm SESSION SNAPSHOT",
		Short:   "Remove a saved snapshot from a session",
		Example: "  work snapshot rm fix-auth before-migration",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			snapRef, err := validateSnapshotRef(args[1])
			if err != nil {
				return err
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"snapshot", "rm", sessionRef, snapRef}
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

			manifest, err := removeSessionSnapshot(stateRoot, session, snapRef)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(snapshotRemoveJSONOutput{
					ID:          manifest.ID,
					Label:       manifest.Label,
					SessionID:   session.ID,
					SessionName: session.Name,
					Host:        "local",
					Removed:     true,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Removed snapshot %s for session %s (%s)\n", manifest.ID, session.Name, session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func snapshotToJSON(m snapshotManifest, session sessionRecord, host string) snapshotJSONOutput {
	if host == "" {
		host = "local"
	}
	repos := m.Repos
	if repos == nil {
		repos = []snapshotRepoRecord{}
	}
	return snapshotJSONOutput{
		ID:            m.ID,
		Label:         m.Label,
		SessionID:     m.SessionID,
		SessionName:   session.Name,
		Host:          host,
		CreatedAt:     m.CreatedAt,
		WorkspaceMode: m.WorkspaceMode,
		Repos:         repos,
	}
}

func sessionSnapshotsDir(stateRoot string, session sessionRecord) string {
	return filepath.Join(sessionDirForRecord(stateRoot, session), snapshotsDirName)
}

func validateSnapshotLabel(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("snapshot label must not be empty")
	}
	if len(trimmed) > 128 {
		return "", fmt.Errorf("invalid snapshot label %q: exceeds 128 characters", raw)
	}
	if trimmed == "." || trimmed == ".." || strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("invalid snapshot label %q", raw)
	}
	if strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\\x00") {
		return "", fmt.Errorf("invalid snapshot label %q: must not contain path separators or traversal", raw)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid snapshot label %q: must not contain control characters", raw)
		}
	}
	return trimmed, nil
}

func validateSnapshotRef(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("snapshot name is required")
	}
	if len(trimmed) > 128 {
		return "", fmt.Errorf("invalid snapshot name %q: exceeds 128 characters", raw)
	}
	if trimmed == "." || trimmed == ".." || strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("invalid snapshot name %q", raw)
	}
	if strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\\x00") {
		return "", fmt.Errorf("invalid snapshot name %q: must not contain path separators or traversal", raw)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid snapshot name %q: must not contain control characters", raw)
		}
	}
	return trimmed, nil
}

func validateSnapshotID(id string) error {
	if _, err := validateSnapshotRef(id); err != nil {
		return err
	}
	for i, r := range id {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		isAllowedPunct := i > 0 && (r == '-' || r == '_' || r == '.')
		if !isAlphaNum && !isAllowedPunct {
			return fmt.Errorf("invalid snapshot id %q", id)
		}
	}
	return nil
}

func slugifySnapshotLabel(label string) string {
	lower := strings.ToLower(strings.TrimSpace(label))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlphaNum {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	return slug
}

func allocateSnapshotID(snapshotsDir string, label string, now time.Time) (string, error) {
	base := now.UTC().Format("20060102T150405Z")
	if label != "" {
		if slug := slugifySnapshotLabel(label); slug != "" {
			base = base + "-" + slug
		}
	}
	candidate := base
	for seq := 2; ; seq++ {
		if err := validateSnapshotID(candidate); err != nil {
			return "", err
		}
		_, err := os.Lstat(filepath.Join(snapshotsDir, candidate))
		if errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("check snapshot id %s: %w", candidate, err)
		}
		candidate = base + "-" + strconv.Itoa(seq)
	}
}

func snapshotRepoIndexFileName(repoName string, worktreeRel string) string {
	sum := sha256.Sum256([]byte(worktreeRel + "\x00" + repoName))
	return hex.EncodeToString(sum[:8]) + ".index"
}

func gitIndexPath(ctx context.Context, repoPath string) (string, error) {
	out, err := runGit(ctx, repoPath, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", fmt.Errorf("resolve git index path for %s: %w", repoPath, err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return "", fmt.Errorf("git returned empty index path for %s", repoPath)
	}
	if !filepath.IsAbs(trimmed) {
		trimmed = filepath.Join(repoPath, trimmed)
	}
	return filepath.Clean(trimmed), nil
}

func resolveSnapshotWorktreeRel(canonicalRepoRoot string, worktreePath string) (string, error) {
	canonicalWT, err := evalSymlinksOrAbs(worktreePath)
	if err != nil {
		return "", fmt.Errorf("resolve worktree path %s: %w", worktreePath, err)
	}
	rel, err := filepath.Rel(canonicalRepoRoot, canonicalWT)
	if err != nil {
		return "", fmt.Errorf("compute worktree path relative to %s: %w", canonicalRepoRoot, err)
	}
	cleaned := filepath.Clean(rel)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("worktree %s escapes session workspace %s", worktreePath, canonicalRepoRoot)
	}
	return filepath.ToSlash(cleaned), nil
}

func resolveWorktreePathFromRel(repoRoot string, worktreeRel string) (string, error) {
	trimmed := strings.TrimSpace(worktreeRel)
	if trimmed == "" || trimmed == "." {
		return filepath.Clean(repoRoot), nil
	}
	if strings.ContainsAny(trimmed, "\\\x00") || filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("invalid worktree relative path %q", worktreeRel)
	}
	native := filepath.Clean(filepath.FromSlash(trimmed))
	if native == ".." || strings.HasPrefix(native, ".."+string(filepath.Separator)) || filepath.IsAbs(native) {
		return "", fmt.Errorf("worktree relative path %q escapes session workspace", worktreeRel)
	}
	joined := filepath.Join(repoRoot, native)
	relCheck, err := filepath.Rel(filepath.Clean(repoRoot), joined)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("worktree relative path %q escapes session workspace", worktreeRel)
	}
	return joined, nil
}

func sessionReposForSnapshot(session sessionRecord) []attachedRepo {
	if len(session.AttachedRepos) > 0 {
		return session.AttachedRepos
	}
	if isGitRepoDir(session.RepoPath) {
		return []attachedRepo{{
			Name:         filepath.Base(session.RepoPath),
			SourcePath:   session.SourcePath,
			WorktreePath: session.RepoPath,
			Branch:       session.Branch,
			BaseCommit:   session.BaseCommit,
		}}
	}
	return nil
}

func saveSessionSnapshot(
	ctx context.Context,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	label string,
) (snapshotManifest, sessionRecord, error) {
	sessionDir := sessionDirForRecord(stateRoot, session)
	if err := ensurePrivateDir(sessionDir, "session directory"); err != nil {
		return snapshotManifest{}, session, err
	}
	unlockSession, err := acquireFileLock(filepath.Join(sessionDir, ".session.lock"))
	if err != nil {
		return snapshotManifest{}, session, err
	}
	defer unlockSession()

	// Reload session under lock so AttachedRepos reflects any concurrent `work attach`.
	current, err := store.getSession(ctx, session.ID)
	if err != nil {
		return snapshotManifest{}, session, formatSessionLookupError(session.ID, err)
	}
	session = current

	repoInfo, err := os.Lstat(filepath.Clean(session.RepoPath))
	if err != nil {
		return snapshotManifest{}, session, fmt.Errorf("stat session workspace %s: %w", session.RepoPath, err)
	}
	if repoInfo.Mode()&os.ModeSymlink != 0 || !repoInfo.IsDir() {
		return snapshotManifest{}, session, fmt.Errorf("session workspace %s is not a directory", session.RepoPath)
	}

	canonicalRepoRoot, err := evalSymlinksOrAbs(session.RepoPath)
	if err != nil {
		return snapshotManifest{}, session, err
	}

	snapshotsDir := sessionSnapshotsDir(stateRoot, session)
	if err := os.MkdirAll(snapshotsDir, 0o700); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("create snapshots directory %s: %w", snapshotsDir, err)
	}
	if err := ensurePrivateDir(snapshotsDir, "snapshots directory"); err != nil {
		return snapshotManifest{}, session, err
	}

	now := time.Now().UTC()
	snapID, err := allocateSnapshotID(snapshotsDir, label, now)
	if err != nil {
		return snapshotManifest{}, session, err
	}

	stagingDir, err := os.MkdirTemp(snapshotsDir, ".tmp-snapshot-*")
	if err != nil {
		return snapshotManifest{}, session, fmt.Errorf("create snapshot staging directory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = removeTreeForceWritable(stagingDir)
		}
	}()

	reposToCapture := sessionReposForSnapshot(session)
	repoRecords := make([]snapshotRepoRecord, 0, len(reposToCapture))
	repoRels := make([]string, 0, len(reposToCapture))
	indexDir := filepath.Join(stagingDir, snapshotIndexDir)

	for _, repo := range reposToCapture {
		worktreeRel, relErr := resolveSnapshotWorktreeRel(canonicalRepoRoot, repo.WorktreePath)
		if relErr != nil {
			return snapshotManifest{}, session, relErr
		}
		repoRels = append(repoRels, worktreeRel)

		if _, statErr := os.Stat(repo.WorktreePath); statErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("attached repo %q worktree %s: %w", repo.Name, repo.WorktreePath, statErr)
		}

		headSHA, headErr := gitResolveCommit(ctx, repo.WorktreePath, "HEAD")
		if headErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("resolve HEAD for repo %q: %w", repo.Name, headErr)
		}
		branchOut, _ := runGit(ctx, repo.WorktreePath, "branch", "--show-current")
		branch := strings.TrimSpace(branchOut)

		idxPath, idxErr := gitIndexPath(ctx, repo.WorktreePath)
		if idxErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("resolve git index for repo %q: %w", repo.Name, idxErr)
		}
		indexSaved := false
		if idxInfo, statErr := os.Stat(idxPath); statErr == nil && idxInfo.Mode().IsRegular() {
			if mkErr := os.MkdirAll(indexDir, 0o700); mkErr != nil {
				return snapshotManifest{}, session, fmt.Errorf("create snapshot index directory: %w", mkErr)
			}
			dstIdx := filepath.Join(indexDir, snapshotRepoIndexFileName(repo.Name, worktreeRel))
			if copyErr := cloneFileCoW(idxPath, dstIdx, 0o600); copyErr != nil {
				return snapshotManifest{}, session, fmt.Errorf("snapshot git index for repo %q: %w", repo.Name, copyErr)
			}
			indexSaved = true
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return snapshotManifest{}, session, fmt.Errorf("stat git index for repo %q: %w", repo.Name, statErr)
		}

		repoRecords = append(repoRecords, snapshotRepoRecord{
			Name:        repo.Name,
			WorktreeRel: worktreeRel,
			Branch:      branch,
			HeadSHA:     headSHA,
			IndexSaved:  indexSaved,
		})
	}

	treeDst := filepath.Join(stagingDir, snapshotTreeDir)
	if err := cloneSnapshotTree(session.RepoPath, treeDst, repoRels); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("clone session workspace into snapshot: %w", err)
	}

	manifest := snapshotManifest{
		ID:            snapID,
		Label:         label,
		SessionID:     session.ID,
		CreatedAt:     now,
		WorkspaceMode: session.WorkspaceMode,
		Repos:         repoRecords,
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return snapshotManifest{}, session, fmt.Errorf("encode snapshot manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := atomicWritePrivateFile(filepath.Join(stagingDir, snapshotManifestFN), manifestBytes); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("write snapshot manifest: %w", err)
	}

	finalDir := filepath.Join(snapshotsDir, snapID)
	if err := os.Rename(stagingDir, finalDir); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("finalize snapshot %s: %w", snapID, err)
	}
	committed = true
	if _, err := store.appendEvent(ctx, session.ID, session.Name, eventSnapshotSaved, map[string]any{
		"snapshot_id": manifest.ID,
		"label":       manifest.Label,
		"repo_count":  len(manifest.Repos),
	}); err != nil {
		return snapshotManifest{}, session, err
	}
	return manifest, session, nil
}

func listSessionSnapshots(stateRoot string, session sessionRecord) ([]snapshotManifest, error) {
	snapshotsDir := sessionSnapshotsDir(stateRoot, session)
	entries, err := os.ReadDir(snapshotsDir)
	if errors.Is(err, os.ErrNotExist) {
		return []snapshotManifest{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read snapshots directory %s: %w", snapshotsDir, err)
	}

	manifests := make([]snapshotManifest, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if validateSnapshotID(name) != nil {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		m, readErr := readSnapshotManifest(filepath.Join(snapshotsDir, name))
		if readErr != nil {
			continue
		}
		manifests = append(manifests, m)
	}

	sort.Slice(manifests, func(i, j int) bool {
		if !manifests[i].CreatedAt.Equal(manifests[j].CreatedAt) {
			return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
		}
		return manifests[i].ID > manifests[j].ID
	})
	return manifests, nil
}

func readSnapshotManifest(snapDir string) (snapshotManifest, error) {
	manifestPath := filepath.Clean(filepath.Join(snapDir, snapshotManifestFN))
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return snapshotManifest{}, fmt.Errorf("read snapshot manifest %s: %w", manifestPath, err)
	}
	var m snapshotManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return snapshotManifest{}, fmt.Errorf("parse snapshot manifest %s: %w", manifestPath, err)
	}
	if err := validateSnapshotID(m.ID); err != nil {
		return snapshotManifest{}, fmt.Errorf("invalid snapshot manifest id in %s: %w", manifestPath, err)
	}
	if m.Repos == nil {
		m.Repos = []snapshotRepoRecord{}
	}
	return m, nil
}

func resolveSnapshotInDir(snapshotsDir string, ref string) (string, snapshotManifest, error) {
	cleanRef, err := validateSnapshotRef(ref)
	if err != nil {
		return "", snapshotManifest{}, err
	}

	cleanRoot := filepath.Clean(snapshotsDir)
	if _, statErr := os.Stat(cleanRoot); errors.Is(statErr, os.ErrNotExist) {
		return "", snapshotManifest{}, fmt.Errorf("%w: %q", errSnapshotNotFound, cleanRef)
	} else if statErr != nil {
		return "", snapshotManifest{}, fmt.Errorf("stat snapshots directory %s: %w", cleanRoot, statErr)
	}

	// 1. Exact ID match.
	if validateSnapshotID(cleanRef) == nil {
		candidate := filepath.Join(cleanRoot, cleanRef)
		if rel, relErr := filepath.Rel(cleanRoot, candidate); relErr == nil && rel == cleanRef {
			if info, lstatErr := os.Lstat(candidate); lstatErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
				manifest, readErr := readSnapshotManifest(candidate)
				if readErr != nil {
					return "", snapshotManifest{}, readErr
				}
				return candidate, manifest, nil
			}
		}
	}

	// 2. Fall back to exact label match across stored snapshots.
	entries, err := os.ReadDir(cleanRoot)
	if err != nil {
		return "", snapshotManifest{}, fmt.Errorf("read snapshots directory %s: %w", cleanRoot, err)
	}
	type match struct {
		dir      string
		manifest snapshotManifest
	}
	var labelMatches []match
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || validateSnapshotID(name) != nil {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(cleanRoot, name)
		m, readErr := readSnapshotManifest(dir)
		if readErr != nil {
			continue
		}
		if m.Label != "" && m.Label == cleanRef {
			labelMatches = append(labelMatches, match{dir: dir, manifest: m})
		}
	}
	if len(labelMatches) == 1 {
		return labelMatches[0].dir, labelMatches[0].manifest, nil
	}
	if len(labelMatches) > 1 {
		return "", snapshotManifest{}, fmt.Errorf("%w: %q matches %d snapshots by label; pass the snapshot ID", errSnapshotAmbiguous, cleanRef, len(labelMatches))
	}
	return "", snapshotManifest{}, fmt.Errorf("%w: %q", errSnapshotNotFound, cleanRef)
}

func restoreSessionSnapshot(
	ctx context.Context,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	snapRef string,
	opts snapshotRestoreOptions,
) (snapshotManifest, sessionRecord, error) {
	sessionDir := sessionDirForRecord(stateRoot, session)
	if err := ensurePrivateDir(sessionDir, "session directory"); err != nil {
		return snapshotManifest{}, session, err
	}
	unlockSession, err := acquireFileLock(filepath.Join(sessionDir, ".session.lock"))
	if err != nil {
		return snapshotManifest{}, session, err
	}
	defer unlockSession()

	current, err := store.getSession(ctx, session.ID)
	if err != nil {
		return snapshotManifest{}, session, formatSessionLookupError(session.ID, err)
	}
	session = current

	snapshotsDir := sessionSnapshotsDir(stateRoot, session)
	snapDir, manifest, err := resolveSnapshotInDir(snapshotsDir, snapRef)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	if manifest.SessionID != "" && manifest.SessionID != session.ID {
		return snapshotManifest{}, session, fmt.Errorf("snapshot %q belongs to session %s, not %s", manifest.ID, manifest.SessionID, session.ID)
	}

	treeSrc := filepath.Join(snapDir, snapshotTreeDir)
	treeInfo, err := os.Lstat(treeSrc)
	if err != nil {
		return snapshotManifest{}, session, fmt.Errorf("stat snapshot tree %s: %w", treeSrc, err)
	}
	if treeInfo.Mode()&os.ModeSymlink != 0 || !treeInfo.IsDir() {
		return snapshotManifest{}, session, fmt.Errorf("snapshot tree %s is not a directory", treeSrc)
	}

	repoInfo, err := os.Lstat(filepath.Clean(session.RepoPath))
	if err != nil {
		return snapshotManifest{}, session, fmt.Errorf("stat session workspace %s: %w", session.RepoPath, err)
	}
	if repoInfo.Mode()&os.ModeSymlink != 0 || !repoInfo.IsDir() {
		return snapshotManifest{}, session, fmt.Errorf("session workspace %s is not a directory", session.RepoPath)
	}

	postSnapshotNames, preservePaths, err := detectPostSnapshotAttachedRepos(session, manifest)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	if len(postSnapshotNames) > 0 && !opts.PreserveAttached && !opts.Force {
		return snapshotManifest{}, session, newCLIError(
			ExitPolicyRefused,
			ErrCodePolicyRefused,
			fmt.Sprintf(
				"refusing to restore snapshot %q: repository %s attached after snapshot would be overwritten or removed; pass --preserve-attached (or --force) to keep post-snapshot attached repositories intact",
				manifest.ID,
				strings.Join(postSnapshotNames, ", "),
			),
			nil,
		)
	}

	// Pre-validate every recorded repo before mutating Git refs or workspace files.
	type preparedRepo struct {
		record         snapshotRepoRecord
		worktreePath   string
		savedIndexPath string
		liveIndexPath  string
	}
	prepared := make([]preparedRepo, 0, len(manifest.Repos))
	for _, repo := range manifest.Repos {
		wtPath, relErr := resolveWorktreePathFromRel(session.RepoPath, repo.WorktreeRel)
		if relErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("repo %q: %w", repo.Name, relErr)
		}
		if !isGitRepoDir(wtPath) {
			return snapshotManifest{}, session, fmt.Errorf("repo %q worktree %s is missing a .git entry", repo.Name, wtPath)
		}
		if strings.TrimSpace(repo.HeadSHA) == "" {
			return snapshotManifest{}, session, fmt.Errorf("repo %q snapshot manifest is missing head_sha", repo.Name)
		}
		if _, commitErr := gitResolveCommit(ctx, wtPath, repo.HeadSHA); commitErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("repo %q snapshot commit %s is unavailable: %w", repo.Name, repo.HeadSHA, commitErr)
		}
		item := preparedRepo{
			record:       repo,
			worktreePath: wtPath,
		}
		if repo.IndexSaved {
			savedIdx := filepath.Clean(filepath.Join(snapDir, snapshotIndexDir, snapshotRepoIndexFileName(repo.Name, repo.WorktreeRel)))
			idxInfo, idxStatErr := os.Lstat(savedIdx)
			if idxStatErr != nil || idxInfo.Mode()&os.ModeSymlink != 0 || !idxInfo.Mode().IsRegular() {
				return snapshotManifest{}, session, fmt.Errorf("repo %q saved git index %s is missing or invalid", repo.Name, savedIdx)
			}
			liveIdx, liveErr := gitIndexPath(ctx, wtPath)
			if liveErr != nil {
				return snapshotManifest{}, session, fmt.Errorf("repo %q: %w", repo.Name, liveErr)
			}
			item.savedIndexPath = savedIdx
			item.liveIndexPath = liveIdx
		}
		prepared = append(prepared, item)
	}

	// Step 1 & 2: Reset each attached repo's HEAD and restore its saved Git index
	// BEFORE syncing tree/ in-place, so working-tree files end up byte-for-byte
	// identical to the snapshot while HEAD and staged state match as well.
	for _, item := range prepared {
		if err := restoreRepoGitHeadAndIndex(ctx, item.worktreePath, item.record, item.savedIndexPath, item.liveIndexPath); err != nil {
			return snapshotManifest{}, session, fmt.Errorf("restore git state for repo %q: %w", item.record.Name, err)
		}
	}

	// Step 3: Sync tree/ into session.RepoPath in-place without ever removing or
	// renaming session.RepoPath itself (preserving bind-mount root inode) and
	// preserving all .git entries and post-snapshot attached repo subtrees intact.
	if err := syncTreeInPlacePreserving(treeSrc, session.RepoPath, preservePaths); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("sync snapshot tree into %s: %w", session.RepoPath, err)
	}

	// Step 4: Refresh Git index stat caches against the newly cloned files so
	// plumbing commands see clean stat entries without altering staged state.
	for _, item := range prepared {
		_, _ = runGit(ctx, item.worktreePath, "update-index", "--refresh", "-q")
	}

	if _, err := store.appendEvent(ctx, session.ID, session.Name, eventSnapshotRestored, map[string]any{
		"snapshot_id": manifest.ID,
		"label":       manifest.Label,
		"repo_count":  len(manifest.Repos),
	}); err != nil {
		return snapshotManifest{}, session, err
	}

	return manifest, session, nil
}

func restoreRepoGitHeadAndIndex(
	ctx context.Context,
	worktreePath string,
	record snapshotRepoRecord,
	savedIndexPath string,
	liveIndexPath string,
) error {
	curBranchOut, _ := runGit(ctx, worktreePath, "branch", "--show-current")
	curBranch := strings.TrimSpace(curBranchOut)

	switch {
	case record.Branch != "" && curBranch != record.Branch:
		if _, err := runGit(ctx, worktreePath, "update-ref", "refs/heads/"+record.Branch, record.HeadSHA); err != nil {
			return err
		}
		if _, err := runGit(ctx, worktreePath, "symbolic-ref", "HEAD", "refs/heads/"+record.Branch); err != nil {
			return err
		}
	case record.Branch == "" && curBranch != "":
		if _, err := runGit(ctx, worktreePath, "update-ref", "--no-deref", "HEAD", record.HeadSHA); err != nil {
			return err
		}
	}

	if _, err := runGit(ctx, worktreePath, "reset", "--mixed", record.HeadSHA); err != nil {
		return err
	}

	if record.IndexSaved {
		data, err := os.ReadFile(filepath.Clean(savedIndexPath))
		if err != nil {
			return fmt.Errorf("read saved git index: %w", err)
		}
		if err := atomicWritePrivateFile(liveIndexPath, data); err != nil {
			return fmt.Errorf("restore git index: %w", err)
		}
	}
	return nil
}

func removeSessionSnapshot(stateRoot string, session sessionRecord, snapRef string) (snapshotManifest, error) {
	sessionDir := sessionDirForRecord(stateRoot, session)
	if err := ensurePrivateDir(sessionDir, "session directory"); err != nil {
		return snapshotManifest{}, err
	}
	unlockSession, err := acquireFileLock(filepath.Join(sessionDir, ".session.lock"))
	if err != nil {
		return snapshotManifest{}, err
	}
	defer unlockSession()

	snapshotsDir := sessionSnapshotsDir(stateRoot, session)
	snapDir, manifest, err := resolveSnapshotInDir(snapshotsDir, snapRef)
	if err != nil {
		return snapshotManifest{}, err
	}
	if err := removeTreeForceWritable(snapDir); err != nil {
		return snapshotManifest{}, fmt.Errorf("remove snapshot %s: %w", manifest.ID, err)
	}
	return manifest, nil
}

// cloneSnapshotTree creates a CoW clone of srcDir at dstDir (which must not
// exist yet). Any .git directories at known repo roots (or encountered during
// fallback walk) are skipped, while regular .git worktree pointer files are
// preserved cleanly.
func cloneSnapshotTree(srcDir string, dstDir string, repoRels []string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	if err := os.MkdirAll(filepath.Dir(cleanDst), 0o700); err != nil {
		return fmt.Errorf("create parent for %s: %w", cleanDst, err)
	}
	if err := cloneDirNative(cleanSrc, cleanDst); err == nil {
		if err := pruneGitDirIfDirectory(filepath.Join(cleanDst, ".git")); err != nil {
			return err
		}
		for _, rel := range repoRels {
			if rel == "" || rel == "." {
				continue
			}
			if err := pruneGitDirIfDirectory(filepath.Join(cleanDst, filepath.FromSlash(rel), ".git")); err != nil {
				return err
			}
		}
		return nil
	}
	_ = removeTreeForceWritable(cleanDst)
	return cloneSnapshotTreeWalk(cleanSrc, cleanDst)
}

func pruneGitDirIfDirectory(gitPath string) error {
	info, err := os.Lstat(gitPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		return removeTreeForceWritable(gitPath)
	}
	return nil
}

func cloneSnapshotTreeWalk(srcDir string, dstDir string) error {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	origMode := srcInfo.Mode().Perm()
	if origMode == 0 {
		origMode = 0o700
	}
	workMode := origMode | 0o700
	if err := os.MkdirAll(dstDir, workMode); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		info, lstatErr := os.Lstat(srcPath)
		if lstatErr != nil {
			return lstatErr
		}
		if name == ".git" && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			continue
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, linkErr := os.Readlink(srcPath)
			if linkErr != nil {
				return linkErr
			}
			if symErr := os.Symlink(target, dstPath); symErr != nil {
				return symErr
			}
		case info.IsDir():
			if dirErr := cloneSnapshotTreeWalk(srcPath, dstPath); dirErr != nil {
				return dirErr
			}
		case info.Mode().IsRegular():
			if fileErr := cloneFileCoW(srcPath, dstPath, info.Mode().Perm()); fileErr != nil {
				return fileErr
			}
		}
	}
	if origMode != workMode {
		if err := os.Chmod(dstDir, origMode); err != nil {
			return err
		}
	}
	return nil
}

func detectPostSnapshotAttachedRepos(session sessionRecord, manifest snapshotManifest) ([]string, map[string]struct{}, error) {
	if len(session.AttachedRepos) == 0 {
		return nil, nil, nil
	}
	canonicalRepoRoot, err := evalSymlinksOrAbs(session.RepoPath)
	if err != nil {
		return nil, nil, err
	}
	manifestByName := make(map[string]struct{}, len(manifest.Repos))
	manifestByRel := make(map[string]struct{}, len(manifest.Repos))
	for _, r := range manifest.Repos {
		if trimmed := strings.TrimSpace(r.Name); trimmed != "" {
			manifestByName[trimmed] = struct{}{}
		}
		if trimmed := strings.TrimSpace(r.WorktreeRel); trimmed != "" {
			manifestByRel[filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))] = struct{}{}
		}
	}

	var postNames []string
	preservePaths := make(map[string]struct{})
	for _, repo := range session.AttachedRepos {
		rel, relErr := resolveSnapshotWorktreeRel(canonicalRepoRoot, repo.WorktreePath)
		if _, inManifest := manifestByName[repo.Name]; inManifest {
			continue
		}
		if relErr == nil {
			if _, inManifest := manifestByRel[rel]; inManifest {
				continue
			}
		}
		postNames = append(postNames, repo.Name)
		if relErr == nil && rel != "" && rel != "." {
			if dstPath, dstErr := resolveWorktreePathFromRel(session.RepoPath, rel); dstErr == nil {
				preservePaths[filepath.Clean(dstPath)] = struct{}{}
				continue
			}
		}
		if strings.TrimSpace(repo.WorktreePath) != "" {
			preservePaths[filepath.Clean(repo.WorktreePath)] = struct{}{}
		}
	}
	sort.Strings(postNames)
	return postNames, preservePaths, nil
}

// syncTreeInPlace synchronizes the contents of srcDir into existing directory
// dstDir in-place without removing or renaming dstDir itself. All .git entries
// (both worktree pointer files and .git directories) in dstDir are preserved.
func syncTreeInPlace(srcDir string, dstDir string) error {
	return syncTreeInPlacePreserving(srcDir, dstDir, nil)
}

func syncTreeInPlacePreserving(srcDir string, dstDir string, preservePaths map[string]struct{}) error {
	return syncDirInPlace(filepath.Clean(srcDir), filepath.Clean(dstDir), preservePaths)
}

func isPreservedPath(path string, preservePaths map[string]struct{}) bool {
	if len(preservePaths) == 0 {
		return false
	}
	_, ok := preservePaths[filepath.Clean(path)]
	return ok
}

func syncDirInPlace(srcDir string, dstDir string, preservePaths map[string]struct{}) error {
	srcEntries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read snapshot directory %s: %w", srcDir, err)
	}
	srcByName := make(map[string]os.DirEntry, len(srcEntries))
	for _, entry := range srcEntries {
		name := entry.Name()
		if name == ".git" {
			continue
		}
		srcByName[name] = entry
	}

	// Ensure dstDir is writable while syncing its entries.
	dstInfo, err := os.Lstat(dstDir)
	if err != nil {
		return fmt.Errorf("stat destination directory %s: %w", dstDir, err)
	}
	if dstInfo.Mode().Perm()&0o200 == 0 {
		if chmodErr := os.Chmod(dstDir, dstInfo.Mode().Perm()|0o700); chmodErr != nil {
			return chmodErr
		}
	}

	// 1. Delete entries in dstDir that do not exist in srcDir (preserving .git and preserved repo subtrees).
	dstEntries, err := os.ReadDir(dstDir)
	if err != nil {
		return fmt.Errorf("read destination directory %s: %w", dstDir, err)
	}
	for _, entry := range dstEntries {
		name := entry.Name()
		if name == ".git" {
			continue
		}
		dstPath := filepath.Join(dstDir, name)
		if isPreservedPath(dstPath, preservePaths) {
			continue
		}
		if _, existsInSrc := srcByName[name]; existsInSrc {
			continue
		}
		if _, rmErr := removePathPreservingGitAndPaths(dstPath, preservePaths); rmErr != nil {
			return rmErr
		}
	}

	// 2. Copy/clone entries from srcDir into dstDir (preserving .git and preserved repo subtrees).
	for _, entry := range srcEntries {
		name := entry.Name()
		if name == ".git" {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		if isPreservedPath(dstPath, preservePaths) {
			continue
		}

		srcItemInfo, lstatErr := os.Lstat(srcPath)
		if lstatErr != nil {
			return lstatErr
		}

		switch {
		case srcItemInfo.Mode()&os.ModeSymlink != 0:
			if err := syncSymlinkInPlace(srcPath, dstPath, preservePaths); err != nil {
				return err
			}
		case srcItemInfo.IsDir():
			if err := syncSubdirInPlace(srcPath, dstPath, srcItemInfo.Mode().Perm(), preservePaths); err != nil {
				return err
			}
		case srcItemInfo.Mode().IsRegular():
			if err := syncRegularFileInPlace(srcPath, dstPath, srcItemInfo.Mode().Perm(), preservePaths); err != nil {
				return err
			}
		}
	}

	return nil
}

func syncSymlinkInPlace(srcPath string, dstPath string, preservePaths map[string]struct{}) error {
	target, err := os.Readlink(srcPath)
	if err != nil {
		return err
	}
	if existing, lstatErr := os.Lstat(dstPath); lstatErr == nil {
		if existing.Mode()&os.ModeSymlink == 0 && existing.IsDir() {
			kept, rmErr := removePathPreservingGitAndPaths(dstPath, preservePaths)
			if rmErr != nil {
				return rmErr
			}
			if kept {
				return fmt.Errorf("cannot replace protected directory %s with symlink", dstPath)
			}
		} else if rmErr := os.Remove(dstPath); rmErr != nil {
			return rmErr
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}
	return os.Symlink(target, dstPath)
}

func syncSubdirInPlace(srcPath string, dstPath string, mode os.FileMode, preservePaths map[string]struct{}) error {
	origMode := mode
	if origMode == 0 {
		origMode = 0o700
	}
	workMode := origMode | 0o700

	existing, lstatErr := os.Lstat(dstPath)
	switch {
	case errors.Is(lstatErr, os.ErrNotExist):
		if err := os.Mkdir(dstPath, workMode); err != nil {
			return err
		}
	case lstatErr != nil:
		return lstatErr
	case existing.Mode()&os.ModeSymlink != 0 || !existing.IsDir():
		if err := os.Remove(dstPath); err != nil {
			return err
		}
		if err := os.Mkdir(dstPath, workMode); err != nil {
			return err
		}
	}

	if err := syncDirInPlace(srcPath, dstPath, preservePaths); err != nil {
		return err
	}
	if origMode != workMode {
		if err := os.Chmod(dstPath, origMode); err != nil {
			return err
		}
	}
	return nil
}

func syncRegularFileInPlace(srcPath string, dstPath string, perm os.FileMode, preservePaths map[string]struct{}) error {
	if existing, lstatErr := os.Lstat(dstPath); lstatErr == nil {
		if existing.Mode()&os.ModeSymlink == 0 && existing.IsDir() {
			kept, rmErr := removePathPreservingGitAndPaths(dstPath, preservePaths)
			if rmErr != nil {
				return rmErr
			}
			if kept {
				return fmt.Errorf("cannot replace protected directory %s with regular file", dstPath)
			}
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}
	return cloneFileCoW(srcPath, dstPath, perm)
}

// removePathPreservingGitAndPaths removes path recursively unless it is (or
// contains) a .git entry or a preserved subtree path. Returns kept=true if
// path was preserved.
func removePathPreservingGitAndPaths(path string, preservePaths map[string]struct{}) (bool, error) {
	if filepath.Base(path) == ".git" || isPreservedPath(path, preservePaths) {
		return true, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return false, nil
	}

	if info.Mode().Perm()&0o200 == 0 {
		if chmodErr := os.Chmod(path, info.Mode().Perm()|0o700); chmodErr != nil {
			return false, chmodErr
		}
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	anyKept := false
	for _, entry := range entries {
		childKept, childErr := removePathPreservingGitAndPaths(filepath.Join(path, entry.Name()), preservePaths)
		if childErr != nil {
			return false, childErr
		}
		if childKept {
			anyKept = true
		}
	}
	if anyKept {
		return true, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return false, nil
}

// removeTreeForceWritable removes dir, making read-only subdirectories writable
// if a direct removal hits permission errors.
func removeTreeForceWritable(dir string) error {
	err := removeAllWithRetry(dir)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	makeDirsWritable(dir)
	return removeAllWithRetry(dir)
}

func makeDirsWritable(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o200 == 0 {
		_ = os.Chmod(path, info.Mode().Perm()|0o700)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeDirsWritable(filepath.Join(path, entry.Name()))
	}
}
