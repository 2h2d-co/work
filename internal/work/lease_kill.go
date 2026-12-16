package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	execLockFileName       = "exec.lock"
	execLeaseFileName      = "exec-lease.json"
	execActiveFileName     = "exec.active"
	execKillCleanupTimeout = 15 * time.Second
)

type execLeaseMetadata struct {
	Owner     string `json:"owner"`
	HostPID   int    `json:"host_pid"`
	StartedAt string `json:"started_at"`
}

type execActiveMarker struct {
	Owner               string `json:"owner"`
	HostPID             int    `json:"host_pid"`
	StartedAt           string `json:"started_at"`
	ContainerInstanceID string `json:"container_instance_id,omitempty"`
}

type execLease struct {
	lockFile *os.File
	metaPath string
	meta     execLeaseMetadata
	once     sync.Once
}

func sessionExecLockPath(sessionDir string) string {
	return filepath.Join(sessionDir, execLockFileName)
}

func sessionExecLeasePath(sessionDir string) string {
	return filepath.Join(sessionDir, execLeaseFileName)
}

func sessionExecActivePath(sessionDir string) string {
	return filepath.Join(sessionDir, execActiveFileName)
}

func hasExecActiveMarker(sessionDir string) bool {
	if strings.TrimSpace(sessionDir) == "" {
		return false
	}
	_, err := os.Stat(sessionExecActivePath(sessionDir))
	return err == nil
}

func writeExecActiveMarker(sessionDir string, owner string) error {
	return writeExecActiveMarkerWithInstance(sessionDir, owner, "")
}

func writeExecActiveMarkerWithInstance(sessionDir string, owner string, containerInstanceID string) error {
	if strings.TrimSpace(sessionDir) == "" {
		return nil
	}
	marker := execActiveMarker{
		Owner:               strings.TrimSpace(owner),
		HostPID:             os.Getpid(),
		StartedAt:           time.Now().UTC().Format(time.RFC3339),
		ContainerInstanceID: strings.TrimSpace(containerInstanceID),
	}
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return fmt.Errorf("encode exec active marker: %w", err)
	}
	data = append(data, '\n')
	return atomicWritePrivateFile(sessionExecActivePath(sessionDir), data)
}

func readExecActiveMarker(sessionDir string) (execActiveMarker, bool) {
	if strings.TrimSpace(sessionDir) == "" {
		return execActiveMarker{}, false
	}
	data, err := os.ReadFile(filepath.Clean(sessionExecActivePath(sessionDir)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return execActiveMarker{}, false
		}
		return execActiveMarker{}, true
	}
	var marker execActiveMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		// Legacy plain-text marker: treat as active with unknown container instance ID.
		return execActiveMarker{}, true
	}
	marker.ContainerInstanceID = strings.TrimSpace(marker.ContainerInstanceID)
	return marker, true
}

func inspectContainerInstanceID(ctx context.Context, rt containerRuntime, containerName string) (string, bool, error) {
	inspector, ok := rt.(containerInstanceInspector)
	if !ok {
		return "", false, nil
	}
	id, err := inspector.ContainerInstanceID(ctx, containerName)
	if err != nil {
		return "", true, err
	}
	return strings.TrimSpace(id), true, nil
}

func (a *App) recoverInterruptedExecContainer(
	ctx context.Context,
	cfg *Config,
	session sessionRecord,
	sessionDir string,
	runtimeOverride string,
) error {
	marker, exists := readExecActiveMarker(sessionDir)
	if !exists {
		return nil
	}
	checkRT, rtErr := a.resolveSessionRuntime(ctx, cfg, session, runtimeOverride)
	if rtErr != nil {
		return classifyRuntimeResolveError(rtErr)
	}
	if availErr := checkRT.Available(ctx); availErr != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, availErr)
	}
	if marker.ContainerInstanceID != "" {
		currentID, supported, idErr := inspectContainerInstanceID(ctx, checkRT, session.ContainerName)
		if supported {
			if idErr != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("inspect container from prior unclean exec: %w", idErr))
			}
			if currentID == "" || currentID != marker.ContainerInstanceID {
				removeExecActiveMarker(sessionDir)
				return nil
			}
		}
	}
	if rmErr := checkRT.Remove(ctx, session.ContainerName); rmErr != nil {
		return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Errorf("clean up container from prior unclean exec: %w", rmErr))
	}
	removeExecActiveMarker(sessionDir)
	return nil
}

func removeExecActiveMarker(sessionDir string) {
	if strings.TrimSpace(sessionDir) == "" {
		return
	}
	_ = os.Remove(sessionExecActivePath(sessionDir))
}

// acquireExecLease takes a non-blocking exclusive advisory flock on
// <sessionDir>/exec.lock and records holder metadata in exec-lease.json.
func acquireExecLease(sessionDir string, sessionName string, owner string) (*execLease, error) {
	cleanOwner := strings.TrimSpace(owner)
	if cleanOwner == "" {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--lease owner must not be empty", nil)
	}
	lockPath := filepath.Clean(sessionExecLockPath(sessionDir))
	metaPath := filepath.Clean(sessionExecLeasePath(sessionDir))

	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create exec lease directory %s: %w", filepath.Dir(lockPath), err)
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open exec lease lock %s: %w", lockPath, err)
	}

	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, formatExecLeaseContentionError(sessionName, metaPath)
		}
		return nil, fmt.Errorf("acquire exec lease lock %s: %w", lockPath, err)
	}

	meta := execLeaseMetadata{
		Owner:     cleanOwner,
		HostPID:   os.Getpid(),
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
		return nil, fmt.Errorf("encode exec lease metadata: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWritePrivateFile(metaPath, data); err != nil {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
		return nil, fmt.Errorf("write exec lease metadata %s: %w", metaPath, err)
	}

	return &execLease{
		lockFile: file,
		metaPath: metaPath,
		meta:     meta,
	}, nil
}

// Release removes exec-lease.json while holding the advisory lock, then unlocks
// and closes exec.lock.
func (l *execLease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.metaPath != "" {
			_ = os.Remove(l.metaPath)
		}
		if l.lockFile != nil {
			_ = unix.Flock(int(l.lockFile.Fd()), unix.LOCK_UN)
			_ = l.lockFile.Close()
		}
	})
}

func formatExecLeaseContentionError(sessionName string, metaPath string) error {
	label := strings.TrimSpace(sessionName)
	if label == "" {
		label = "unknown"
	}
	if holder, ok := readExecLeaseMetadataWithRetry(metaPath); ok {
		if holder.Owner != "" && holder.StartedAt != "" {
			return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %s exec lease already held by %s since %s", label, holder.Owner, holder.StartedAt), nil)
		}
		if holder.Owner != "" {
			return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %s exec lease already held by %s", label, holder.Owner), nil)
		}
	}
	return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %s exec lease already held", label), nil)
}

func readExecLeaseMetadata(metaPath string) (execLeaseMetadata, error) {
	data, err := os.ReadFile(filepath.Clean(metaPath))
	if err != nil {
		return execLeaseMetadata{}, err
	}
	var meta execLeaseMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return execLeaseMetadata{}, err
	}
	return meta, nil
}

func readExecLeaseMetadataWithRetry(metaPath string) (execLeaseMetadata, bool) {
	for attempt := range 10 {
		meta, err := readExecLeaseMetadata(metaPath)
		if err == nil && strings.TrimSpace(meta.Owner) != "" {
			return meta, true
		}
		if attempt < 9 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return execLeaseMetadata{}, false
}

type killJSONOutput struct {
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	Host        string `json:"host"`
	Killed      bool   `json:"killed"`
	Status      string `json:"status"`
}

func (a *App) newKillCommand() *cobra.Command {
	var runtimeFlag string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "kill SESSION",
		Short: "Destroy a session's stateless container and every process inside it",
		Long:  "Remove the session's stateless container so the kernel immediately tears down its entire PID namespace (including detached daemons) while preserving the private workspace and home on disk.",
		Example: "  work kill fix-auth\n" +
			"  work kill fix-auth --json",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireSupportedPlatform(); err != nil {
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

			session, err := store.resolveSession(cmd.Context(), args[0])
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}

			unlockSession, err := acquireSessionLockIfDirExists(stateRoot, session)
			if err != nil {
				return err
			}
			defer unlockSession()

			session, err = store.getSession(cmd.Context(), session.ID)
			if err != nil {
				return formatSessionLookupError(args[0], err)
			}
			if session.Status == sessionStatusArchived {
				return archivedSessionError(session)
			}

			rt, err := a.resolveSessionRuntime(cmd.Context(), cfg, session, runtimeFlag)
			if err != nil {
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}

			if err := rt.Remove(cmd.Context(), session.ContainerName); err != nil {
				return err
			}
			removeExecActiveMarker(sessionDirForRecord(stateRoot, session))

			now := time.Now()
			session.Status = sessionStatusStopped
			session.UpdatedAt = now
			if err := store.updateSessionStatus(cmd.Context(), session.ID, session.Status, now); err != nil {
				return err
			}
			if _, err := store.appendEvent(cmd.Context(), session.ID, session.Name, eventSessionKilled, map[string]any{
				"runtime": session.Runtime,
			}); err != nil {
				return err
			}

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(killJSONOutput{
					SessionID:   session.ID,
					SessionName: session.Name,
					Host:        "local",
					Killed:      true,
					Status:      session.Status,
				})
			}
			_, _ = fmt.Fprintf(a.out, "Killed session %s (%s)\n", session.Name, session.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}
