package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

const (
	snapshotsDirName   = "snapshots"
	snapshotManifestFN = "manifest.json"
	snapshotTreeDir    = "tree"
)

var (
	errSnapshotNotFound  = errors.New("snapshot not found")
	errSnapshotAmbiguous = errors.New("snapshot reference is ambiguous")
)

type snapshotRepoRecord struct {
	Name        string `json:"name"`
	SourcePath  string `json:"source_path,omitempty"`
	WorktreeRel string `json:"worktree_rel"`
	Branch      string `json:"branch"`
	BaseCommit  string `json:"base_commit,omitempty"`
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
		Long:    "Create instant copy-on-write whole-workspace checkpoints (including private .git state, index, working tree, untracked files, and cached dependencies) and restore them atomically.",
		Example: "  work snapshot save fix-auth pre-refactor\n  work snapshot list fix-auth\n  work snapshot restore fix-auth pre-refactor\n  work snapshot rm fix-auth pre-refactor",
	}
	cmd.AddCommand(a.newSnapshotSaveCommand())
	cmd.AddCommand(a.newSnapshotRestoreCommand())
	cmd.AddCommand(a.newSnapshotListCommand())
	cmd.AddCommand(a.newSnapshotRemoveCommand())
	return cmd
}

func (a *App) newSnapshotSaveCommand() *cobra.Command {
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
				validated, err := validateSnapshotName(args[1], "snapshot label")
				if err != nil {
					return err
				}
				label = validated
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

			sigCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stopSignals()

			session, err := store.resolveSession(sigCtx, sessionRef)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}

			manifest, updatedSession, err := a.saveSessionSnapshot(sigCtx, cfg, store, stateRoot, session, label)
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

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newSnapshotRestoreCommand() *cobra.Command {
	var force bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "restore SESSION SNAPSHOT",
		Short:   "Restore a session workspace atomically from a saved snapshot",
		Example: "  work snapshot restore fix-auth before-migration\n  work snapshot restore fix-auth before-migration --force",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			snapRef, err := validateSnapshotName(args[1], "snapshot name")
			if err != nil {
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

			sigCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stopSignals()

			session, err := store.resolveSession(sigCtx, sessionRef)
			if err != nil {
				return formatSessionLookupError(sessionRef, err)
			}

			manifest, updatedSession, err := a.restoreSessionSnapshot(sigCtx, cfg, store, stateRoot, session, snapRef, force)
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

	cmd.Flags().BoolVarP(&force, "force", "f", false, "allow restoring even when later-attached repositories would be removed from the workspace")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newSnapshotListCommand() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "list SESSION",
		Short:   "List saved snapshots for a session",
		Example: "  work snapshot list fix-auth --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]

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

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newSnapshotRemoveCommand() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "rm SESSION SNAPSHOT",
		Short:   "Remove a saved snapshot from a session",
		Example: "  work snapshot rm fix-auth before-migration",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionRef := args[0]
			snapRef, err := validateSnapshotName(args[1], "snapshot name")
			if err != nil {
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

			manifest, updatedSession, err := removeSessionSnapshot(cmd.Context(), store, stateRoot, session, snapRef)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(snapshotRemoveJSONOutput{
					ID:          manifest.ID,
					Label:       manifest.Label,
					SessionID:   updatedSession.ID,
					SessionName: updatedSession.Name,
					Host:        "local",
					Removed:     true,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Removed snapshot %s for session %s (%s)\n", manifest.ID, updatedSession.Name, updatedSession.ID)
			return nil
		},
	}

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

func validateSnapshotName(raw string, kind string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("%s must not be empty", kind), nil)
	}
	if len(trimmed) > 128 {
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid %s %q: exceeds 128 characters", kind, raw), nil)
	}
	if trimmed == "." || trimmed == ".." || strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "-") {
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid %s %q", kind, raw), nil)
	}
	if strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\\x00") {
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid %s %q: must not contain path separators or traversal", kind, raw), nil)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid %s %q: must not contain control characters", kind, raw), nil)
		}
	}
	return trimmed, nil
}

func validateSnapshotID(id string) error {
	if _, err := validateSnapshotName(id, "snapshot id"); err != nil {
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
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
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

func resolveSnapshotWorktreeRel(sessionRoot string, worktreePath string) (string, error) {
	_, rel, err := resolveSessionWorktreeRel(sessionRoot, worktreePath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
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

// quiesceSessionContainer briefly pauses a running container (docker pause) or
// removes it on runtimes without pause support (Apple container) so a whole-tree
// CoW clone captures a consistent filesystem image. The returned cleanup
// function restores the container to its prior running state and propagates any
// unpause/restart failure.
func (a *App) quiesceSessionContainer(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	session sessionRecord,
) (func() error, error) {
	noop := func() error { return nil }
	if cfg == nil || strings.TrimSpace(session.ContainerName) == "" {
		return noop, nil
	}
	rt, rtErr := a.resolveSessionRuntime(ctx, cfg, session, "")
	if rtErr != nil {
		if session.Status == sessionStatusRunning {
			return nil, classifyRuntimeResolveError(rtErr)
		}
		return noop, nil
	}
	if availErr := rt.Available(ctx); availErr != nil {
		if session.Status == sessionStatusRunning {
			return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
		}
		return noop, nil
	}
	state, stateErr := rt.InspectState(ctx, session.ContainerName)
	if stateErr != nil {
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("inspect container %s before quiesce: %w", session.ContainerName, stateErr))
	}
	if state != containerStateRunning {
		return noop, nil
	}
	if pauser, ok := rt.(containerPauser); ok {
		pauseErr := pauser.PauseContainer(ctx, session.ContainerName)
		if pauseErr == nil {
			return func() error {
				unpauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				if err := pauser.UnpauseContainer(unpauseCtx, session.ContainerName); err != nil {
					return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("unpause container %s: %w", session.ContainerName, err))
				}
				return nil
			}, nil
		}
		if !errors.Is(pauseErr, errPauseUnsupported) {
			return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("pause running container %s: %w", session.ContainerName, pauseErr))
		}
	}
	stateRoot, stateErr := cfg.StateRootPath()
	if stateErr != nil {
		return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, stateErr)
	}
	sessionDir := sessionDirForRecord(stateRoot, session)
	unlockExec, execAcquired, lockErr := acquireFileLockNonBlockingIfParentExists(sessionExecLockPath(sessionDir))
	if lockErr != nil {
		return nil, lockErr
	}
	if !execAcquired {
		label := strings.TrimSpace(session.Name)
		if label == "" {
			label = session.ID
		}
		return nil, newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("cannot quiesce running container without pause support while an exclusive exec is active: %v", formatExecLeaseContentionError(label, sessionExecLeasePath(sessionDir))),
			nil,
		)
	}
	if err := rt.Remove(ctx, session.ContainerName); err != nil {
		unlockExec()
		return nil, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("quiesce running container %s: %w", session.ContainerName, err))
	}
	removeExecActiveMarker(sessionDir)
	return func() error {
		defer unlockExec()
		restartCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		sessCopy := session
		if _, err := a.ensureSessionContainerRunning(restartCtx, cfg, store, &sessCopy, "", io.Discard); err != nil {
			return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("restart container %s after quiesce: %w", session.ContainerName, err))
		}
		return nil
	}, nil
}

func checkReposForActiveGitIndexLock(workspacePath string, repos []snapshotRepoRecord) error {
	wsRoot, err := openRealDirRoot(workspacePath, "session workspace")
	if err != nil {
		return err
	}
	defer func() { _ = wsRoot.Close() }()

	for _, repo := range repos {
		var repoRoot *os.Root
		closeRepoRoot := false
		if repo.WorktreeRel == "" || repo.WorktreeRel == "." {
			repoRoot = wsRoot
		} else {
			sub, subErr := openRealSubpathRoot(wsRoot, repo.WorktreeRel, "repository worktree")
			if errors.Is(subErr, os.ErrNotExist) {
				continue
			}
			if subErr != nil {
				return subErr
			}
			repoRoot = sub
			closeRepoRoot = true
		}

		gitRoot, gitErr := openRealSubdirRoot(repoRoot, ".git", "repository git directory")
		if gitErr == nil {
			_, lockErr := gitRoot.Lstat("index.lock")
			_ = gitRoot.Close()
			if closeRepoRoot {
				_ = repoRoot.Close()
			}
			if lockErr == nil {
				return newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("cannot capture snapshot while Git index lock is active in repository %q (.git/index.lock); wait for the in-progress Git command to finish and retry", repo.Name),
					nil,
				)
			}
			if !errors.Is(lockErr, os.ErrNotExist) {
				return fmt.Errorf("check Git index lock for %s: %w", repo.Name, lockErr)
			}
			continue
		}
		if closeRepoRoot {
			_ = repoRoot.Close()
		}
		if errors.Is(gitErr, os.ErrNotExist) {
			continue
		}
	}
	return nil
}

func (a *App) saveSessionSnapshot(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	label string,
) (snapshotManifest, sessionRecord, error) {
	sessionDir := sessionDirForRecord(stateRoot, session)
	unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	defer unlockSession()

	current, err := store.getSession(ctx, session.ID)
	if err != nil {
		return snapshotManifest{}, session, formatSessionLookupError(session.ID, err)
	}
	session = current
	if session.Status == sessionStatusArchived {
		return snapshotManifest{}, session, archivedSessionError(session)
	}
	if err := ensurePrivateDir(sessionDir, "session directory"); err != nil {
		return snapshotManifest{}, session, err
	}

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
			_ = removeAllWithRetry(stagingDir)
		}
	}()

	reposToCapture := sessionReposForSnapshot(session)
	repoRecords := make([]snapshotRepoRecord, 0, len(reposToCapture))
	for _, repo := range reposToCapture {
		worktreeRel, relErr := resolveSnapshotWorktreeRel(session.RepoPath, repo.WorktreePath)
		if relErr != nil {
			return snapshotManifest{}, session, relErr
		}
		repoRecords = append(repoRecords, snapshotRepoRecord{
			Name:        repo.Name,
			SourcePath:  repo.SourcePath,
			WorktreeRel: worktreeRel,
			Branch:      repo.Branch,
			BaseCommit:  repo.BaseCommit,
		})
	}

	resumeContainer, err := a.quiesceSessionContainer(ctx, cfg, store, session)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	resumed := false
	defer func() {
		if !resumed {
			_ = resumeContainer()
		}
	}()
	if indexLockErr := checkReposForActiveGitIndexLock(session.RepoPath, repoRecords); indexLockErr != nil {
		resumed = true
		if resumeErr := resumeContainer(); resumeErr != nil {
			return snapshotManifest{}, session, errors.Join(indexLockErr, resumeErr)
		}
		return snapshotManifest{}, session, indexLockErr
	}
	cloneErr := cloneTreeCoW(session.RepoPath, filepath.Join(stagingDir, snapshotTreeDir))
	resumed = true
	resumeErr := resumeContainer()
	if cloneErr != nil {
		return snapshotManifest{}, session, errors.Join(fmt.Errorf("clone session workspace into snapshot: %w", cloneErr), resumeErr)
	}
	if resumeErr != nil {
		return snapshotManifest{}, session, resumeErr
	}
	if err := ctx.Err(); err != nil {
		return snapshotManifest{}, session, err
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
		if strings.HasPrefix(name, ".") || validateSnapshotID(name) != nil {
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
	cleanRef, err := validateSnapshotName(ref, "snapshot name")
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

	// 2. Exact label match.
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

func attachedReposFromSnapshotManifest(session sessionRecord, manifest snapshotManifest) ([]attachedRepo, error) {
	canonicalWS, err := evalSymlinksOrAbs(session.RepoPath)
	if err != nil {
		return nil, err
	}
	attached := make([]attachedRepo, 0, len(manifest.Repos))
	for _, rec := range manifest.Repos {
		rel := strings.TrimSpace(rec.WorktreeRel)
		var wtPath string
		if rel == "" || rel == "." {
			wtPath = canonicalWS
		} else {
			if strings.ContainsAny(rel, "\\\x00") || filepath.IsAbs(rel) {
				return nil, fmt.Errorf("invalid snapshot worktree relative path %q", rec.WorktreeRel)
			}
			native := filepath.Clean(filepath.FromSlash(rel))
			if native == ".." || strings.HasPrefix(native, ".."+string(filepath.Separator)) || filepath.IsAbs(native) {
				return nil, fmt.Errorf("snapshot worktree relative path %q escapes workspace", rec.WorktreeRel)
			}
			wtPath = filepath.Join(canonicalWS, native)
		}
		srcPath := strings.TrimSpace(rec.SourcePath)
		if srcPath == "" && strings.TrimSpace(session.SourcePath) != "" {
			if rel == "" || rel == "." {
				srcPath = session.SourcePath
			} else {
				srcPath = filepath.Join(session.SourcePath, filepath.FromSlash(rel))
			}
		}
		attached = append(attached, attachedRepo{
			Name:         rec.Name,
			SourcePath:   srcPath,
			WorktreePath: wtPath,
			Branch:       rec.Branch,
			BaseCommit:   rec.BaseCommit,
		})
	}
	return attached, nil
}

// stageAndSwapWorkspaceFromSnapshotTree clones treeSrc into a sibling staging
// directory and atomically swaps it into workspacePath, returning the path to
// the displaced backup (.workspace-old-*) so the caller can roll back if
// subsequent SQLite, manifest, or container-restart steps fail.
func stageAndSwapWorkspaceFromSnapshotTree(treeSrc string, workspacePath string) (string, error) {
	cleanWS := filepath.Clean(workspacePath)
	wsParent := filepath.Dir(cleanWS)
	suffix, err := randomTempSuffix()
	if err != nil {
		return "", err
	}
	stagedWS := filepath.Join(wsParent, ".workspace-restore-"+suffix)
	backupWS := filepath.Join(wsParent, ".workspace-old-"+suffix)

	if err := cloneTreeCoW(treeSrc, stagedWS); err != nil {
		_ = removeAllWithRetry(stagedWS)
		return "", fmt.Errorf("clone snapshot tree: %w", err)
	}
	if err := os.Rename(cleanWS, backupWS); err != nil {
		_ = removeAllWithRetry(stagedWS)
		return "", fmt.Errorf("move existing workspace aside: %w", err)
	}
	if err := os.Rename(stagedWS, cleanWS); err != nil {
		_ = os.Rename(backupWS, cleanWS)
		_ = removeAllWithRetry(stagedWS)
		return "", fmt.Errorf("activate restored workspace: %w", err)
	}
	return backupWS, nil
}

func rollbackSwappedWorkspace(workspacePath string, backupWS string) {
	cleanWS := filepath.Clean(workspacePath)
	wsParent := filepath.Dir(cleanWS)
	suffix, err := randomTempSuffix()
	if err != nil {
		suffix = strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	failedWS := filepath.Join(wsParent, ".workspace-failed-"+suffix)
	if err := os.Rename(cleanWS, failedWS); err != nil {
		return
	}
	if err := os.Rename(backupWS, cleanWS); err != nil {
		_ = os.Rename(failedWS, cleanWS)
		return
	}
	_ = removeAllWithRetry(failedWS)
}

func (a *App) restoreSessionSnapshot(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	snapRef string,
	force bool,
) (snapshotManifest, sessionRecord, error) {
	sessionDir := sessionDirForRecord(stateRoot, session)
	unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	defer unlockSession()

	current, err := store.getSession(ctx, session.ID)
	if err != nil {
		return snapshotManifest{}, session, formatSessionLookupError(session.ID, err)
	}
	session = current
	if session.Status == sessionStatusArchived {
		return snapshotManifest{}, session, archivedSessionError(session)
	}
	if err := ensurePrivateDir(sessionDir, "session directory"); err != nil {
		return snapshotManifest{}, session, err
	}

	unlockExec, execAcquired, lockErr := acquireFileLockNonBlockingIfParentExists(sessionExecLockPath(sessionDir))
	if lockErr != nil {
		return snapshotManifest{}, session, lockErr
	}
	if !execAcquired {
		label := strings.TrimSpace(session.Name)
		if label == "" {
			label = session.ID
		}
		return snapshotManifest{}, session, newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("cannot restore snapshot while an exclusive exec is active: %v", formatExecLeaseContentionError(label, sessionExecLeasePath(sessionDir))),
			nil,
		)
	}
	defer unlockExec()

	snapshotsDir := sessionSnapshotsDir(stateRoot, session)
	snapDir, manifest, err := resolveSnapshotInDir(snapshotsDir, snapRef)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	if manifest.SessionID != "" && manifest.SessionID != session.ID {
		return snapshotManifest{}, session, fmt.Errorf("snapshot %q belongs to session %s, not %s", manifest.ID, manifest.SessionID, session.ID)
	}

	// Refuse silent loss of later-attached repositories unless --force is passed.
	snapRepoNames := make(map[string]struct{}, len(manifest.Repos))
	for _, r := range manifest.Repos {
		snapRepoNames[r.Name] = struct{}{}
	}
	var removedRepos []string
	for _, curRepo := range sessionReposForSnapshot(session) {
		if _, ok := snapRepoNames[curRepo.Name]; !ok {
			removedRepos = append(removedRepos, curRepo.Name)
		}
	}
	if len(removedRepos) > 0 && !force {
		sort.Strings(removedRepos)
		return snapshotManifest{}, session, newCLIError(
			ExitPolicyRefused,
			ErrCodePolicyRefused,
			fmt.Sprintf(
				"snapshot %q does not include later-attached repo(s) %s; restoring would remove them from the workspace — save a snapshot first or re-run with --force",
				manifest.ID,
				strings.Join(removedRepos, ", "),
			),
			nil,
		)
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

	restoredRepos, err := attachedReposFromSnapshotManifest(session, manifest)
	if err != nil {
		return snapshotManifest{}, session, err
	}

	// Require confirmed containerStateMissing or successful rt.Remove BEFORE
	// swapping workspace directories so bind-mount inodes are never orphaned.
	var restoreRT containerRuntime
	wasRunning := false
	containerRemoved := false
	if cfg != nil && strings.TrimSpace(session.ContainerName) != "" {
		rt, rtErr := a.resolveSessionRuntime(ctx, cfg, session, "")
		if rtErr != nil {
			return snapshotManifest{}, session, classifyRuntimeResolveError(rtErr)
		}
		if availErr := rt.Available(ctx); availErr != nil {
			return snapshotManifest{}, session, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
		}
		restoreRT = rt
		state, stErr := rt.InspectState(ctx, session.ContainerName)
		if stErr != nil {
			return snapshotManifest{}, session, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("inspect container %s before snapshot restore: %w", session.ContainerName, stErr))
		}
		if state != containerStateMissing {
			wasRunning = state == containerStateRunning || state == containerStatePaused
			if rmErr := rt.Remove(ctx, session.ContainerName); rmErr != nil {
				return snapshotManifest{}, session, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("remove container %s before snapshot restore: %w", session.ContainerName, rmErr))
			}
			removeExecActiveMarker(sessionDir)
			containerRemoved = true
		}
	}

	origAttachedRepos := slices.Clone(session.AttachedRepos)
	origUpdatedAt := session.UpdatedAt
	origStatus := session.Status

	backupWS, err := stageAndSwapWorkspaceFromSnapshotTree(treeSrc, session.RepoPath)
	if err != nil {
		if containerRemoved {
			cleanCtx, cancel := newRollbackContext(ctx)
			_ = store.updateSessionStatus(cleanCtx, session.ID, sessionStatusStopped, time.Now())
			cancel()
		}
		return snapshotManifest{}, session, fmt.Errorf("restore snapshot tree into %s: %w", session.RepoPath, err)
	}

	containerRestarted := false
	rollbackRestore := func() {
		cleanCtx, cancel := newRollbackContext(ctx)
		defer cancel()
		if containerRestarted && restoreRT != nil && strings.TrimSpace(session.ContainerName) != "" {
			_ = restoreRT.Remove(cleanCtx, session.ContainerName)
			containerRestarted = false
		}
		rollbackSwappedWorkspace(session.RepoPath, backupWS)
		session.AttachedRepos = slices.Clone(origAttachedRepos)
		session.UpdatedAt = origUpdatedAt
		_ = store.updateSessionAttachedRepos(cleanCtx, session.ID, origAttachedRepos, time.Now())
		if containerRemoved {
			session.Status = sessionStatusStopped
			_ = store.updateSessionStatus(cleanCtx, session.ID, sessionStatusStopped, time.Now())
		} else {
			session.Status = origStatus
			_ = store.updateSessionStatus(cleanCtx, session.ID, origStatus, time.Now())
		}
		if cfg != nil {
			_, _ = writeSessionManifest(stateRoot, cfg, session)
		}
		if wasRunning && cfg != nil && strings.TrimSpace(session.ContainerName) != "" {
			if _, restartErr := a.ensureSessionContainerRunning(cleanCtx, cfg, store, &session, "", io.Discard); restartErr != nil {
				a.verbosef("rollback restart of container %s after failed snapshot restore failed: %v", session.ContainerName, restartErr)
			}
		}
	}

	session.AttachedRepos = restoredRepos
	session.UpdatedAt = time.Now()
	if err := store.updateSessionAttachedRepos(ctx, session.ID, session.AttachedRepos, session.UpdatedAt); err != nil {
		rollbackRestore()
		return snapshotManifest{}, session, err
	}
	if !wasRunning && (containerRemoved || session.Status == sessionStatusRunning) {
		session.Status = sessionStatusStopped
		if err := store.updateSessionStatus(ctx, session.ID, sessionStatusStopped, session.UpdatedAt); err != nil {
			rollbackRestore()
			return snapshotManifest{}, session, err
		}
	}
	if cfg != nil {
		if _, err := writeSessionManifest(stateRoot, cfg, session); err != nil {
			rollbackRestore()
			return snapshotManifest{}, session, err
		}
	}

	if wasRunning {
		containerRestarted = true
		if _, err := a.ensureSessionContainerRunning(ctx, cfg, store, &session, "", io.Discard); err != nil {
			rollbackRestore()
			return snapshotManifest{}, session, wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("restart container after snapshot restore: %w", err))
		}
	}

	if _, err := store.appendEvent(ctx, session.ID, session.Name, eventSnapshotRestored, map[string]any{
		"snapshot_id": manifest.ID,
		"label":       manifest.Label,
		"repo_count":  len(manifest.Repos),
	}); err != nil {
		rollbackRestore()
		return snapshotManifest{}, session, err
	}

	_ = removeAllWithRetry(backupWS)
	return manifest, session, nil
}

func removeSessionSnapshot(
	ctx context.Context,
	store *stateStore,
	stateRoot string,
	session sessionRecord,
	snapRef string,
) (snapshotManifest, sessionRecord, error) {
	sessionDir := sessionDirForRecord(stateRoot, session)
	unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	defer unlockSession()

	if store != nil {
		current, getErr := store.getSession(ctx, session.ID)
		if getErr != nil {
			return snapshotManifest{}, session, formatSessionLookupError(session.ID, getErr)
		}
		session = current
		if session.Status == sessionStatusArchived {
			return snapshotManifest{}, session, archivedSessionError(session)
		}
	}
	if err := ensurePrivateDir(sessionDir, "session directory"); err != nil {
		return snapshotManifest{}, session, err
	}

	snapshotsDir := sessionSnapshotsDir(stateRoot, session)
	snapDir, manifest, err := resolveSnapshotInDir(snapshotsDir, snapRef)
	if err != nil {
		return snapshotManifest{}, session, err
	}
	if err := removeAllWithRetry(snapDir); err != nil {
		return snapshotManifest{}, session, fmt.Errorf("remove snapshot %s: %w", manifest.ID, err)
	}
	return manifest, session, nil
}
