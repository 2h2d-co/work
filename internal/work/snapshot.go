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
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

const (
	snapshotsDirName              = "snapshots"
	snapshotManifestFN            = "manifest.json"
	snapshotTreeDir               = "tree"
	snapshotIndexDir              = "git-index"
	snapshotManifestSchemaVersion = 2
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
	SchemaVersion int                  `json:"schema_version,omitempty"`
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

func resolveSnapshotWorktreeRel(sessionRoot string, worktreePath string) (string, error) {
	_, rel, err := resolveSessionWorktreeRel(sessionRoot, worktreePath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func resolveWorktreePathFromRel(repoRoot string, worktreeRel string) (string, error) {
	canonicalRoot, err := validateRealDirRoot(repoRoot)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(worktreeRel)
	if trimmed == "" || trimmed == "." {
		return canonicalRoot, nil
	}
	if strings.ContainsAny(trimmed, "\\\x00") || filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("invalid worktree relative path %q", worktreeRel)
	}
	native := filepath.Clean(filepath.FromSlash(trimmed))
	if native == ".." || strings.HasPrefix(native, ".."+string(filepath.Separator)) || filepath.IsAbs(native) {
		return "", fmt.Errorf("worktree relative path %q escapes session workspace", worktreeRel)
	}
	return validateSubpathNoSymlinks(canonicalRoot, native, false)
}

func sessionReposForSnapshot(session sessionRecord) []attachedRepo {
	if len(session.AttachedRepos) > 0 {
		return session.AttachedRepos
	}
	if session.WorkspaceMode != workspaceModeWorkspace && isGitRepoDir(session.RepoPath) {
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
		worktreeRel, relErr := resolveSnapshotWorktreeRel(session.RepoPath, repo.WorktreePath)
		if relErr != nil {
			return snapshotManifest{}, session, relErr
		}
		repoRels = append(repoRels, worktreeRel)

		pinned, boundaryErr := resolveValidatedSessionRepoGit(ctx, session, repo)
		if boundaryErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("validate git boundary for repo %q: %w", repo.Name, boundaryErr)
		}

		headSHA, headErr := pinned.resolveCommit(ctx, "HEAD")
		if headErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("resolve HEAD for repo %q: %w", repo.Name, headErr)
		}
		branchOut, _ := pinned.run(ctx, "branch", "--show-current")
		branch := strings.TrimSpace(branchOut)

		gitRoot, hasIndex, idxErr := openValidatedGitIndexRoot(ctx, pinned)
		if idxErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("validate git index for repo %q: %w", repo.Name, idxErr)
		}
		indexSaved := false
		if hasIndex {
			if mkErr := os.MkdirAll(indexDir, 0o700); mkErr != nil {
				_ = gitRoot.Close()
				return snapshotManifest{}, session, fmt.Errorf("create snapshot index directory: %w", mkErr)
			}
			idxDstRoot, rootErr := openRealDirRoot(indexDir, "snapshot index directory")
			if rootErr != nil {
				_ = gitRoot.Close()
				return snapshotManifest{}, session, fmt.Errorf("open snapshot index directory: %w", rootErr)
			}
			copyErr := cloneFileBetweenRoots(gitRoot, "index", idxDstRoot, snapshotRepoIndexFileName(repo.Name, worktreeRel), 0o600)
			_ = idxDstRoot.Close()
			if copyErr != nil {
				_ = gitRoot.Close()
				return snapshotManifest{}, session, fmt.Errorf("snapshot git index for repo %q: %w", repo.Name, copyErr)
			}
			indexSaved = true
		}
		_ = gitRoot.Close()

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
		SchemaVersion: snapshotManifestSchemaVersion,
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

	canonicalRepoRoot, err := evalSymlinksOrAbs(session.RepoPath)
	if err != nil {
		return snapshotManifest{}, session, err
	}

	postSnapshotNames, preservePaths := detectPostSnapshotAttachedRepos(session, manifest)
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
	if preservePaths == nil {
		preservePaths = make(map[string]struct{}, len(manifest.Repos))
	}

	// Pre-validate every recorded repo before mutating Git refs or workspace files.
	isolationMode := effectiveSessionIsolationMode(session)
	sessionRepos := sessionReposForSnapshot(session)
	attachedByName := make(map[string]attachedRepo, len(sessionRepos))
	attachedByWT := make(map[string]attachedRepo, len(sessionRepos))
	for _, r := range sessionRepos {
		if trimmed := strings.TrimSpace(r.Name); trimmed != "" {
			attachedByName[trimmed] = r
		}
		if canonicalWT, evalErr := evalSymlinksOrAbs(r.WorktreePath); evalErr == nil {
			attachedByWT[canonicalWT] = r
		}
	}

	type preparedRepo struct {
		record         snapshotRepoRecord
		pinned         pinnedSessionGit
		savedIndexPath string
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

		var expectedCommon string
		if attached, ok := attachedByName[strings.TrimSpace(repo.Name)]; ok {
			expectedCommon = expectedCommonGitDirForRepo(ctx, isolationMode, attached)
		} else if canonicalWT, evalErr := evalSymlinksOrAbs(wtPath); evalErr == nil {
			if attached, ok := attachedByWT[canonicalWT]; ok {
				expectedCommon = expectedCommonGitDirForRepo(ctx, isolationMode, attached)
			}
		}
		pinned, boundaryErr := resolveValidatedWorktreeGit(ctx, isolationMode, wtPath, expectedCommon)
		if boundaryErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("repo %q: validate git boundary: %w", repo.Name, boundaryErr)
		}
		gitRoot, _, idxErr := openValidatedGitIndexRoot(ctx, pinned)
		if idxErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("repo %q: validate git index: %w", repo.Name, idxErr)
		}
		_ = gitRoot.Close()

		if strings.TrimSpace(repo.HeadSHA) == "" {
			return snapshotManifest{}, session, fmt.Errorf("repo %q snapshot manifest is missing head_sha", repo.Name)
		}
		if _, commitErr := pinned.resolveCommit(ctx, repo.HeadSHA); commitErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("repo %q snapshot commit %s is unavailable: %w", repo.Name, repo.HeadSHA, commitErr)
		}
		if strings.TrimSpace(repo.Branch) != "" {
			ownerPath, ownerErr := findBranchOwnerWorktree(ctx, pinned, repo.Branch)
			if ownerErr != nil {
				return snapshotManifest{}, session, fmt.Errorf("repo %q: %w", repo.Name, ownerErr)
			}
			if ownerPath != "" {
				return snapshotManifest{}, session, newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("refusing to restore snapshot %q: repo %q branch %q is checked out in another worktree %s", manifest.ID, repo.Name, repo.Branch, ownerPath),
					nil,
				)
			}
		}
		preservePaths[filepath.Join(pinned.WorkTree, ".git")] = struct{}{}
		item := preparedRepo{
			record: repo,
			pinned: pinned,
		}
		if repo.IndexSaved {
			savedIdx := filepath.Clean(filepath.Join(snapDir, snapshotIndexDir, snapshotRepoIndexFileName(repo.Name, repo.WorktreeRel)))
			idxInfo, idxStatErr := os.Lstat(savedIdx)
			if idxStatErr != nil || idxInfo.Mode()&os.ModeSymlink != 0 || !idxInfo.Mode().IsRegular() {
				return snapshotManifest{}, session, fmt.Errorf("repo %q saved git index %s is missing or invalid", repo.Name, savedIdx)
			}
			item.savedIndexPath = savedIdx
		}
		prepared = append(prepared, item)
	}

	if manifest.SchemaVersion < snapshotManifestSchemaVersion {
		legacyGitPaths, legacyErr := collectLegacyPreservedNestedGitPaths(treeSrc, canonicalRepoRoot)
		if legacyErr != nil {
			return snapshotManifest{}, session, fmt.Errorf("inspect legacy snapshot git directories: %w", legacyErr)
		}
		for p := range legacyGitPaths {
			preservePaths[p] = struct{}{}
		}
	}

	// Step 1 & 2: Reset each attached repo's HEAD and restore its saved Git index
	// BEFORE syncing tree/ in-place, so working-tree files end up byte-for-byte
	// identical to the snapshot while HEAD and staged state match as well.
	for _, item := range prepared {
		if err := restoreRepoGitHeadAndIndex(ctx, item.pinned, item.record, item.savedIndexPath); err != nil {
			return snapshotManifest{}, session, fmt.Errorf("restore git state for repo %q: %w", item.record.Name, err)
		}
	}

	// Step 3: Sync tree/ into session.RepoPath in-place without ever removing or
	// renaming session.RepoPath itself (preserving bind-mount root inode) and
	// preserving known attached repo .git entries and post-snapshot attached repo subtrees intact.
	if err := syncTreeInPlacePreserving(treeSrc, canonicalRepoRoot, preservePaths); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("sync snapshot tree into %s: %w", session.RepoPath, err)
	}

	// Step 4: Refresh Git index stat caches against the newly cloned files so
	// plumbing commands see clean stat entries without altering staged state.
	for _, item := range prepared {
		_, _ = item.pinned.run(ctx, "update-index", "--refresh", "-q")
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

func findBranchOwnerWorktree(ctx context.Context, pinned pinnedSessionGit, branch string) (string, error) {
	trimmedBranch := strings.TrimSpace(branch)
	if trimmedBranch == "" {
		return "", nil
	}
	porcelain, err := pinned.runRaw(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("inspect git worktrees for %s: %w", pinned.WorkTree, err)
	}
	targetRef := "refs/heads/" + trimmedBranch
	var curPath string
	var curBranch string
	checkStanza := func() string {
		if curPath != "" && curBranch == targetRef {
			canonicalEntry, evalErr := evalSymlinksOrAbs(curPath)
			if evalErr != nil || canonicalEntry != pinned.WorkTree {
				return curPath
			}
		}
		return ""
	}
	for _, rawLine := range strings.Split(porcelain, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" {
			if owner := checkStanza(); owner != "" {
				return owner, nil
			}
			curPath = ""
			curBranch = ""
			continue
		}
		if pathVal, ok := strings.CutPrefix(line, "worktree "); ok {
			if owner := checkStanza(); owner != "" {
				return owner, nil
			}
			curPath = strings.TrimSpace(pathVal)
			curBranch = ""
			continue
		}
		if branchVal, ok := strings.CutPrefix(line, "branch "); ok {
			curBranch = strings.TrimSpace(branchVal)
		}
	}
	if owner := checkStanza(); owner != "" {
		return owner, nil
	}
	return "", nil
}

var gitTransientStateEntries = []string{
	"rebase-merge",
	"rebase-apply",
	"sequencer",
	"REBASE_HEAD",
	"AUTO_MERGE",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"MERGE_HEAD",
	"MERGE_MSG",
	"MERGE_MODE",
	"BISECT_LOG",
	"BISECT_NAMES",
	"BISECT_START",
	"BISECT_TERMS",
	"BISECT_ANCESTORS_OK",
	"BISECT_FIRST_PARENT",
	"BISECT_EXPECTED_REV",
	"BISECT_RUN",
}

func cleanGitTransientStateInRoot(gitRoot *os.Root) error {
	for _, entry := range gitTransientStateEntries {
		info, lstatErr := gitRoot.Lstat(entry)
		if errors.Is(lstatErr, os.ErrNotExist) {
			continue
		}
		if lstatErr != nil {
			return fmt.Errorf("stat git state entry %q: %w", entry, lstatErr)
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			if err := removeDirInRootForceWritable(gitRoot, entry); err != nil {
				return fmt.Errorf("remove git state directory %q: %w", entry, err)
			}
			continue
		}
		if err := gitRoot.Remove(entry); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove git state file %q: %w", entry, err)
		}
	}
	return nil
}

func collectLegacyPreservedNestedGitPaths(treeSrc string, dstDir string) (map[string]struct{}, error) {
	srcRoot, err := openRealDirRoot(treeSrc, "snapshot tree")
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := openRealDirRoot(dstDir, "session workspace")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dstRoot.Close() }()

	preserved := make(map[string]struct{})
	if err := collectLegacyPreservedNestedGitPathsInRoot(srcRoot, dstRoot, dstDir, "", preserved); err != nil {
		return nil, err
	}
	return preserved, nil
}

func collectLegacyPreservedNestedGitPathsInRoot(srcRoot *os.Root, dstRoot *os.Root, dstBase string, relDir string, preserved map[string]struct{}) error {
	dstEntries, err := readDirInRoot(dstRoot)
	if err != nil {
		return err
	}
	for _, entry := range dstEntries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			return err
		}
		dstInfo, lstatErr := dstRoot.Lstat(name)
		if lstatErr != nil || dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.IsDir() {
			continue
		}
		childRel := joinSyncRel(relDir, name)
		if name == ".git" {
			if _, srcErr := srcRoot.Lstat(name); errors.Is(srcErr, os.ErrNotExist) {
				preserved[filepath.Join(dstBase, filepath.FromSlash(childRel))] = struct{}{}
			}
			continue
		}
		srcInfo, srcErr := srcRoot.Lstat(name)
		if srcErr != nil || srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
			continue
		}
		srcChild, err := openRealSubdirRoot(srcRoot, name, "snapshot tree subdirectory")
		if err != nil {
			return err
		}
		dstChild, err := openRealSubdirRoot(dstRoot, name, "session workspace subdirectory")
		if err != nil {
			_ = srcChild.Close()
			return err
		}
		walkErr := collectLegacyPreservedNestedGitPathsInRoot(srcChild, dstChild, dstBase, childRel, preserved)
		_ = srcChild.Close()
		_ = dstChild.Close()
		if walkErr != nil {
			return walkErr
		}
	}
	return nil
}

func restoreRepoGitHeadAndIndex(
	ctx context.Context,
	pinned pinnedSessionGit,
	record snapshotRepoRecord,
	savedIndexPath string,
) error {
	curBranchOut, _ := pinned.run(ctx, "branch", "--show-current")
	curBranch := strings.TrimSpace(curBranchOut)

	switch {
	case record.Branch != "" && curBranch != record.Branch:
		if _, err := pinned.run(ctx, "update-ref", "refs/heads/"+record.Branch, record.HeadSHA); err != nil {
			return err
		}
		if _, err := pinned.run(ctx, "symbolic-ref", "HEAD", "refs/heads/"+record.Branch); err != nil {
			return err
		}
	case record.Branch == "" && curBranch != "":
		if _, err := pinned.run(ctx, "update-ref", "--no-deref", "HEAD", record.HeadSHA); err != nil {
			return err
		}
	}

	if _, err := pinned.run(ctx, "reset", "--mixed", record.HeadSHA); err != nil {
		return err
	}

	gitRoot, _, idxErr := openValidatedGitIndexRoot(ctx, pinned)
	if idxErr != nil {
		return fmt.Errorf("validate live git index: %w", idxErr)
	}
	defer func() { _ = gitRoot.Close() }()

	if err := cleanGitTransientStateInRoot(gitRoot); err != nil {
		return fmt.Errorf("clean transient git state: %w", err)
	}

	if record.IndexSaved {
		data, err := os.ReadFile(filepath.Clean(savedIndexPath))
		if err != nil {
			return fmt.Errorf("read saved git index: %w", err)
		}
		if err := atomicWritePrivateFileInRoot(gitRoot, "index", data); err != nil {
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
// exist yet). Any .git directories at known attached repo roots (repoRels) are
// skipped, while regular .git worktree pointer files and nested unmanaged Git
// repositories are preserved consistently across macOS and Linux.
func cloneSnapshotTree(srcDir string, dstDir string, repoRels []string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	if err := os.MkdirAll(filepath.Dir(cleanDst), 0o700); err != nil {
		return fmt.Errorf("create parent for %s: %w", cleanDst, err)
	}
	if err := cloneDirNative(cleanSrc, cleanDst); err == nil {
		dstRoot, rootErr := openRealDirRoot(cleanDst, "snapshot tree")
		if rootErr != nil {
			return rootErr
		}
		defer func() { _ = dstRoot.Close() }()

		for _, rel := range repoRels {
			trimmed := strings.TrimSpace(rel)
			if trimmed == "" || trimmed == "." {
				if err := pruneGitDirInRoot(dstRoot, ""); err != nil {
					return err
				}
				continue
			}
			cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
			if cleaned == "" || cleaned == "." {
				if err := pruneGitDirInRoot(dstRoot, ""); err != nil {
					return err
				}
				continue
			}
			if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
				continue
			}
			if err := pruneGitDirInRoot(dstRoot, cleaned); err != nil {
				return err
			}
		}
		return nil
	}
	_ = removeTreeForceWritable(cleanDst)
	return cloneSnapshotTreeWalk(cleanSrc, cleanDst, repoRels)
}

func buildKnownRepoGitRels(repoRels []string) map[string]struct{} {
	rels := make(map[string]struct{}, len(repoRels))
	for _, rel := range repoRels {
		trimmed := strings.TrimSpace(rel)
		if trimmed == "" || trimmed == "." {
			rels[".git"] = struct{}{}
			continue
		}
		cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
		if cleaned == "" || cleaned == "." {
			rels[".git"] = struct{}{}
			continue
		}
		if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			continue
		}
		rels[cleaned+"/.git"] = struct{}{}
	}
	return rels
}

func pruneGitDirInRoot(root *os.Root, relDir string) error {
	targetRoot := root
	ownsRoot := false
	closeTarget := func() {
		if ownsRoot && targetRoot != nil {
			_ = targetRoot.Close()
		}
	}
	defer closeTarget()

	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(relDir)))
	if cleaned != "" && cleaned != "." {
		if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return fmt.Errorf("invalid relative path %q", relDir)
		}
		for _, comp := range strings.Split(cleaned, "/") {
			next, err := openRealSubdirRoot(targetRoot, comp, "snapshot subdirectory")
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			closeTarget()
			targetRoot = next
			ownsRoot = true
		}
	}

	info, err := targetRoot.Lstat(".git")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		return removeDirInRootForceWritable(targetRoot, ".git")
	}
	return nil
}

func removeDirInRootForceWritable(parent *os.Root, name string) error {
	if err := parent.RemoveAll(name); err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	} else if !errors.Is(err, os.ErrPermission) {
		return err
	}
	makeDirsWritableInRoot(parent, name)
	return parent.RemoveAll(name)
}

func cloneSnapshotTreeWalk(srcDir string, dstDir string, repoRels []string) error {
	srcRoot, err := openRealDirRoot(srcDir, "snapshot source")
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()

	srcInfo, err := srcRoot.Lstat(".")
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
	dstRoot, err := openRealDirRoot(dstDir, "snapshot destination")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	skipGitRels := buildKnownRepoGitRels(repoRels)
	if err := cloneSnapshotTreeWalkRoot(srcRoot, dstRoot, "", skipGitRels); err != nil {
		return err
	}
	if origMode != workMode {
		if err := dstRoot.Chmod(".", origMode); err != nil {
			return err
		}
	}
	return nil
}

func cloneSnapshotTreeWalkRoot(srcRoot *os.Root, dstRoot *os.Root, relDir string, skipGitRels map[string]struct{}) error {
	entries, err := readDirInRoot(srcRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			return err
		}
		info, lstatErr := srcRoot.Lstat(name)
		if lstatErr != nil {
			return lstatErr
		}
		childRel := joinSyncRel(relDir, name)
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			if _, skip := skipGitRels[childRel]; skip {
				continue
			}
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, linkErr := srcRoot.Readlink(name)
			if linkErr != nil {
				return linkErr
			}
			if symErr := dstRoot.Symlink(target, name); symErr != nil {
				return symErr
			}
		case info.IsDir():
			origMode := info.Mode().Perm()
			if origMode == 0 {
				origMode = 0o700
			}
			workMode := origMode | 0o700
			if err := dstRoot.Mkdir(name, workMode); err != nil {
				return err
			}
			srcChild, err := openRealSubdirRoot(srcRoot, name, "snapshot source subdirectory")
			if err != nil {
				return err
			}
			dstChild, err := openRealSubdirRoot(dstRoot, name, "snapshot destination subdirectory")
			if err != nil {
				_ = srcChild.Close()
				return err
			}
			walkErr := cloneSnapshotTreeWalkRoot(srcChild, dstChild, childRel, skipGitRels)
			if walkErr == nil && origMode != workMode {
				walkErr = dstChild.Chmod(".", origMode)
			}
			_ = srcChild.Close()
			_ = dstChild.Close()
			if walkErr != nil {
				return walkErr
			}
		case info.Mode().IsRegular():
			if fileErr := cloneFileBetweenRoots(srcRoot, name, dstRoot, name, info.Mode().Perm()); fileErr != nil {
				return fileErr
			}
		}
	}
	return nil
}

func detectPostSnapshotAttachedRepos(session sessionRecord, manifest snapshotManifest) ([]string, map[string]struct{}) {
	if len(session.AttachedRepos) == 0 {
		return nil, nil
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
		rel, relErr := resolveSnapshotWorktreeRel(session.RepoPath, repo.WorktreePath)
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
			if canonicalWT, evalErr := evalSymlinksOrAbs(repo.WorktreePath); evalErr == nil {
				preservePaths[filepath.Clean(canonicalWT)] = struct{}{}
			} else {
				preservePaths[filepath.Clean(repo.WorktreePath)] = struct{}{}
			}
		}
	}
	sort.Strings(postNames)
	return postNames, preservePaths
}

// syncTreeInPlacePreserving synchronizes the contents of srcDir into existing
// directory dstDir in-place without removing or renaming dstDir itself. Entries
// listed in preservePaths (such as attached repo .git entries and post-snapshot
// attached repo subtrees) are kept untouched.
func syncTreeInPlacePreserving(srcDir string, dstDir string, preservePaths map[string]struct{}) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	srcRoot, err := openRealDirRoot(cleanSrc, "sync source")
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()

	dstRoot, err := openRealDirRoot(cleanDst, "sync destination")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	preserveRels := buildPreservedRelSet(cleanDst, preservePaths)
	return syncDirInPlaceRoot(srcRoot, dstRoot, "", preserveRels)
}

func buildPreservedRelSet(dstDir string, preservePaths map[string]struct{}) map[string]struct{} {
	if len(preservePaths) == 0 {
		return nil
	}
	canonicalDst, _ := evalSymlinksOrAbs(dstDir)
	rels := make(map[string]struct{}, len(preservePaths))
	for raw := range preservePaths {
		cleaned := filepath.Clean(raw)
		if rel, err := filepath.Rel(dstDir, cleaned); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			rels[filepath.ToSlash(rel)] = struct{}{}
			continue
		}
		if canonicalDst != "" {
			if canonicalRaw, evalErr := evalSymlinksOrAbs(cleaned); evalErr == nil {
				if rel, err := filepath.Rel(canonicalDst, canonicalRaw); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
					rels[filepath.ToSlash(rel)] = struct{}{}
				}
			}
		}
	}
	return rels
}

func joinSyncRel(parent string, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func isPreservedRel(relPath string, preserveRels map[string]struct{}) bool {
	if len(preserveRels) == 0 {
		return false
	}
	_, ok := preserveRels[relPath]
	return ok
}

func syncDirInPlaceRoot(srcRoot *os.Root, dstRoot *os.Root, relDir string, preserveRels map[string]struct{}) error {
	srcEntries, err := readDirInRoot(srcRoot)
	if err != nil {
		return fmt.Errorf("read source directory %q: %w", relDir, err)
	}
	srcByName := make(map[string]os.DirEntry, len(srcEntries))
	for _, entry := range srcEntries {
		srcByName[entry.Name()] = entry
	}

	// Ensure dstRoot is writable while syncing its entries.
	dstInfo, err := dstRoot.Lstat(".")
	if err != nil {
		return fmt.Errorf("stat destination directory %q: %w", relDir, err)
	}
	if dstInfo.Mode().Perm()&0o200 == 0 {
		if chmodErr := dstRoot.Chmod(".", dstInfo.Mode().Perm()|0o700); chmodErr != nil {
			return chmodErr
		}
	}

	// 1. Delete entries in dstRoot that do not exist in srcRoot (preserving explicit preserveRels).
	dstEntries, err := readDirInRoot(dstRoot)
	if err != nil {
		return fmt.Errorf("read destination directory %q: %w", relDir, err)
	}
	for _, entry := range dstEntries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			return err
		}
		childRel := joinSyncRel(relDir, name)
		if isPreservedRel(childRel, preserveRels) {
			continue
		}
		if _, existsInSrc := srcByName[name]; existsInSrc {
			continue
		}
		if _, rmErr := removeEntryInRootPreserving(dstRoot, name, childRel, preserveRels); rmErr != nil {
			return rmErr
		}
	}

	// 2. Copy/clone entries from srcRoot into dstRoot (preserving explicit preserveRels).
	for _, entry := range srcEntries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			return err
		}
		childRel := joinSyncRel(relDir, name)
		if isPreservedRel(childRel, preserveRels) {
			continue
		}

		srcItemInfo, lstatErr := srcRoot.Lstat(name)
		if lstatErr != nil {
			return lstatErr
		}

		switch {
		case srcItemInfo.Mode()&os.ModeSymlink != 0:
			if err := syncSymlinkInRoot(srcRoot, dstRoot, name, childRel, preserveRels); err != nil {
				return err
			}
		case srcItemInfo.IsDir():
			if err := syncSubdirInRoot(srcRoot, dstRoot, name, childRel, srcItemInfo.Mode().Perm(), preserveRels); err != nil {
				return err
			}
		case srcItemInfo.Mode().IsRegular():
			if err := syncRegularFileInRoot(srcRoot, dstRoot, name, childRel, srcItemInfo.Mode().Perm(), preserveRels); err != nil {
				return err
			}
		}
	}

	return nil
}

func syncSymlinkInRoot(srcRoot *os.Root, dstRoot *os.Root, name string, relPath string, preserveRels map[string]struct{}) error {
	target, err := srcRoot.Readlink(name)
	if err != nil {
		return err
	}
	if existing, lstatErr := dstRoot.Lstat(name); lstatErr == nil {
		if existing.Mode()&os.ModeSymlink == 0 && existing.IsDir() {
			kept, rmErr := removeEntryInRootPreserving(dstRoot, name, relPath, preserveRels)
			if rmErr != nil {
				return rmErr
			}
			if kept {
				return fmt.Errorf("cannot replace protected directory %q with symlink", relPath)
			}
		} else if rmErr := dstRoot.Remove(name); rmErr != nil {
			return rmErr
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}
	return dstRoot.Symlink(target, name)
}

func syncSubdirInRoot(srcRoot *os.Root, dstRoot *os.Root, name string, relPath string, mode os.FileMode, preserveRels map[string]struct{}) error {
	origMode := mode
	if origMode == 0 {
		origMode = 0o700
	}
	workMode := origMode | 0o700

	existing, lstatErr := dstRoot.Lstat(name)
	switch {
	case errors.Is(lstatErr, os.ErrNotExist):
		if err := dstRoot.Mkdir(name, workMode); err != nil {
			return err
		}
	case lstatErr != nil:
		return lstatErr
	case existing.Mode()&os.ModeSymlink != 0 || !existing.IsDir():
		if err := dstRoot.Remove(name); err != nil {
			return err
		}
		if err := dstRoot.Mkdir(name, workMode); err != nil {
			return err
		}
	default:
		if existing.Mode().Perm()&0o500 != 0o500 {
			if err := dstRoot.Chmod(name, existing.Mode().Perm()|0o700); err != nil {
				return err
			}
		}
	}

	srcChild, err := openRealSubdirRoot(srcRoot, name, "sync source subdirectory")
	if err != nil {
		return err
	}
	defer func() { _ = srcChild.Close() }()

	dstChild, err := openRealSubdirRoot(dstRoot, name, "sync destination subdirectory")
	if err != nil {
		return err
	}
	defer func() { _ = dstChild.Close() }()

	if err := syncDirInPlaceRoot(srcChild, dstChild, relPath, preserveRels); err != nil {
		return err
	}
	if origMode != workMode {
		if err := dstChild.Chmod(".", origMode); err != nil {
			return err
		}
	}
	return nil
}

func syncRegularFileInRoot(srcRoot *os.Root, dstRoot *os.Root, name string, relPath string, perm os.FileMode, preserveRels map[string]struct{}) error {
	if existing, lstatErr := dstRoot.Lstat(name); lstatErr == nil {
		if existing.Mode()&os.ModeSymlink == 0 && existing.IsDir() {
			kept, rmErr := removeEntryInRootPreserving(dstRoot, name, relPath, preserveRels)
			if rmErr != nil {
				return rmErr
			}
			if kept {
				return fmt.Errorf("cannot replace protected directory %q with regular file", relPath)
			}
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}
	return cloneFileBetweenRoots(srcRoot, name, dstRoot, name, perm)
}

// removeEntryInRootPreserving removes name inside parentRoot recursively unless
// it is (or contains) a path explicitly listed in preserveRels. Returns kept=true
// if the entry was preserved.
func removeEntryInRootPreserving(parentRoot *os.Root, name string, relPath string, preserveRels map[string]struct{}) (bool, error) {
	if isPreservedRel(relPath, preserveRels) {
		return true, nil
	}
	info, err := parentRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if err := parentRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return false, nil
	}

	if info.Mode().Perm()&0o500 != 0o500 {
		if chmodErr := parentRoot.Chmod(name, info.Mode().Perm()|0o700); chmodErr != nil {
			return false, chmodErr
		}
	}
	childRoot, err := openRealSubdirRoot(parentRoot, name, "sync destination subdirectory")
	if err != nil {
		return false, err
	}
	if info.Mode().Perm()&0o200 == 0 {
		if chmodErr := childRoot.Chmod(".", info.Mode().Perm()|0o700); chmodErr != nil {
			_ = childRoot.Close()
			return false, chmodErr
		}
	}
	entries, err := readDirInRoot(childRoot)
	if err != nil {
		_ = childRoot.Close()
		return false, err
	}
	anyKept := false
	for _, entry := range entries {
		childName := entry.Name()
		childKept, childErr := removeEntryInRootPreserving(childRoot, childName, joinSyncRel(relPath, childName), preserveRels)
		if childErr != nil {
			_ = childRoot.Close()
			return false, childErr
		}
		if childKept {
			anyKept = true
		}
	}
	if closeErr := childRoot.Close(); closeErr != nil {
		return false, closeErr
	}
	if anyKept {
		return true, nil
	}
	if err := parentRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	return err
}
