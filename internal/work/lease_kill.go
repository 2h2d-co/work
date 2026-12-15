package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	execLockFileName       = "exec.lock"
	execLeaseFileName      = "exec-lease.json"
	sessionExecPIDsDirName = "exec-pids"
	containerExecPIDsDir   = "/run/work-exec"
	execCleanupTimeout     = 5 * time.Second
	maxTrackedPIDFileBytes = 64
)

type execLeaseMetadata struct {
	Owner     string `json:"owner"`
	HostPID   int    `json:"host_pid"`
	ExecID    string `json:"exec_id"`
	StartedAt string `json:"started_at"`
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

func sessionExecPIDsDir(stateRoot string, session sessionRecord) string {
	return filepath.Join(sessionDirForRecord(stateRoot, session), sessionExecPIDsDirName)
}

// prepareSessionExecPIDsDir provisions <sessionDir>/exec-pids (0700) for RW
// mounting at /run/work-exec inside the session container.
func prepareSessionExecPIDsDir(stateRoot string, session sessionRecord) (string, error) {
	if strings.TrimSpace(stateRoot) == "" {
		return "", errors.New("state root is required to prepare exec pids directory")
	}
	if strings.TrimSpace(session.ProjectKey) == "" || strings.TrimSpace(session.ID) == "" {
		return "", errors.New("session project key and id are required to prepare exec pids directory")
	}
	dir := sessionExecPIDsDir(stateRoot, session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create session exec pids directory %s: %w", dir, err)
	}
	if canonical, err := evalSymlinksOrAbs(dir); err == nil {
		dir = canonical
	}
	return dir, nil
}

// acquireExecLease takes a non-blocking exclusive advisory flock on
// <sessionDir>/exec.lock and records holder metadata in exec-lease.json.
func acquireExecLease(sessionDir string, sessionName string, owner string, execID string) (*execLease, error) {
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
		ExecID:    execID,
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

// wrapExecCommandForProcessGroup wraps command in a POSIX sh invocation that
// starts the target command in its own session/process group (via setsid when
// available and not attached to a TTY) and records its PGID into
// /run/work-exec/<execID>.pid before exec'ing the target command.
func wrapExecCommandForProcessGroup(execID string, command []string, useTTY bool) []string {
	pidFile := path.Join(containerExecPIDsDir, execID+".pid")
	var script string
	if useTTY {
		script = `echo $$ > "$1" 2>/dev/null || true; shift; exec "$@"`
	} else {
		script = `if command -v setsid >/dev/null 2>&1; then setsid sh -c 'echo $$ > "$1" 2>/dev/null || true; shift; exec "$@"' _ "$@"; rc=$?; exit $rc; else echo $$ > "$1" 2>/dev/null || true; shift; exec "$@"; fi`
	}
	wrapped := make([]string, 0, len(command)+5)
	wrapped = append(wrapped, "sh", "-c", script, "_", pidFile)
	wrapped = append(wrapped, command...)
	return wrapped
}

// wrapExecCommandForProcessGroupWithWatchdog wraps a non-TTY, non-stdin command
// in a POSIX sh invocation that starts the target command in its own process
// group (via setsid when available), records its PGID into
// /run/work-exec/<execID>.pid, redirects the command's stdin to /dev/null, and
// runs a background watchdog on fd 0 (duped to fd 3) so an abrupt host crash,
// SIGKILL, or SSH drop closes stdin and immediately terminates -$pgid.
func wrapExecCommandForProcessGroupWithWatchdog(execID string, command []string) []string {
	pidFile := path.Join(containerExecPIDsDir, execID+".pid")
	const script = `exec 3<&0
pidfile=$1
shift
wdflag="${pidfile}.eof"
rm -f "$wdflag" 2>/dev/null || true
if command -v setsid >/dev/null 2>&1; then
	setsid sh -c 'echo $$ > "$1" 2>/dev/null || true; shift; exec "$@"' _ "$pidfile" "$@" </dev/null 3<&- &
else
	sh -c 'echo $$ > "$1" 2>/dev/null || true; shift; exec "$@"' _ "$pidfile" "$@" </dev/null 3<&- &
fi
child=$!
(
	while IFS= read -r _ <&3; do :; done
	: > "$wdflag" 2>/dev/null || true
	p=$(cat "$pidfile" 2>/dev/null || echo "$child")
	case "$p" in ""|*[!0-9]*) p=$child ;; esac
	kill -TERM -- -"$p" 2>/dev/null || kill -TERM -"$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null || true
	if kill -0 -- -"$p" 2>/dev/null || kill -0 -"$p" 2>/dev/null || kill -0 "$p" 2>/dev/null; then
		sleep 0.5 2>/dev/null || sleep 1
		kill -KILL -- -"$p" 2>/dev/null || kill -KILL -"$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null || true
	fi
) >/dev/null 2>&1 &
wd=$!
exec 3<&-
wait "$child"
rc=$?
if [ ! -f "$wdflag" ]; then
	kill "$wd" 2>/dev/null || true
fi
wait "$wd" 2>/dev/null || true
rm -f "$wdflag" 2>/dev/null || true
exit "$rc"`
	wrapped := make([]string, 0, len(command)+5)
	wrapped = append(wrapped, "sh", "-c", script, "_", pidFile)
	wrapped = append(wrapped, command...)
	return wrapped
}

func readTrackedPIDFileInRoot(execRoot *os.Root, name string) (int, error) {
	if err := validateRootEntryName(name); err != nil {
		return 0, err
	}
	file, err := execRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("pid file %q is not a regular file", name)
	}
	if info.Size() > maxTrackedPIDFileBytes {
		return 0, fmt.Errorf("pid file %q exceeds %d bytes", name, maxTrackedPIDFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxTrackedPIDFileBytes+1))
	if err != nil {
		return 0, err
	}
	if len(data) > maxTrackedPIDFileBytes {
		return 0, fmt.Errorf("pid file %q exceeds %d bytes", name, maxTrackedPIDFileBytes)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0, errors.New("empty pid file")
	}
	pid, err := strconv.Atoi(trimmed)
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("invalid pid %q", trimmed)
	}
	return pid, nil
}

func readTrackedPIDFile(pidPath string) (int, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(pidPath))
	execRoot, err := openRealDirRoot(filepath.Dir(cleanPath), "exec pids directory")
	if err != nil {
		return 0, err
	}
	defer func() { _ = execRoot.Close() }()
	return readTrackedPIDFileInRoot(execRoot, filepath.Base(cleanPath))
}

func removeTrackedPIDFileInDir(execPIDsDir string, name string) {
	if err := validateRootEntryName(name); err != nil {
		return
	}
	execRoot, err := openRealDirRoot(execPIDsDir, "exec pids directory")
	if err != nil {
		return
	}
	defer func() { _ = execRoot.Close() }()
	_ = execRoot.Remove(name)
}

func buildCleanupProcessGroupCommand(pid int) []string {
	p := strconv.Itoa(pid)
	script := fmt.Sprintf(
		"kill -TERM -- -%s 2>/dev/null || kill -TERM -%s 2>/dev/null || kill -TERM %s 2>/dev/null || true; "+
			"if kill -0 -- -%s 2>/dev/null || kill -0 -%s 2>/dev/null || kill -0 %s 2>/dev/null; then "+
			"sleep 0.5 2>/dev/null || sleep 1; "+
			"kill -KILL -- -%s 2>/dev/null || kill -KILL -%s 2>/dev/null || kill -KILL %s 2>/dev/null || true; "+
			"fi",
		p, p, p, p, p, p, p, p, p,
	)
	return []string{"sh", "-c", script}
}

func buildSignalProcessGroupCommand(pid int, sig string) []string {
	p := strconv.Itoa(pid)
	script := fmt.Sprintf("kill -%s -- -%s 2>/dev/null || kill -%s -%s 2>/dev/null || kill -%s %s 2>/dev/null", sig, p, sig, p, sig, p)
	return []string{"sh", "-c", script}
}

func buildCheckProcessGroupAliveCommand(pid int) []string {
	p := strconv.Itoa(pid)
	script := fmt.Sprintf("kill -0 -- -%s 2>/dev/null || kill -0 -%s 2>/dev/null || kill -0 %s 2>/dev/null", p, p, p)
	return []string{"sh", "-c", script}
}

func isConfirmedProcessAbsentError(callCtx context.Context, execErr error) bool {
	if execErr == nil {
		return false
	}
	if callCtx != nil && callCtx.Err() != nil {
		return false
	}
	if errors.Is(execErr, context.DeadlineExceeded) || errors.Is(execErr, context.Canceled) {
		return false
	}
	var exitErr ExitError
	return errors.As(execErr, &exitErr) && exitErr.Code == 1
}

// checkNoLiveTrackedExecPIDs inspects tracked PID files in execPIDsDir against
// a running container before granting a new --lease. Dead or stale PID files
// are removed automatically; any live tracked process group from a prior
// crashed or SIGKILL'd exec rejects the new lease with exit 4 (conflict).
func checkNoLiveTrackedExecPIDs(
	ctx context.Context,
	rt containerRuntime,
	containerName string,
	execPIDsDir string,
	sessionLabel string,
) error {
	tracked, _, err := scanTrackedExecPIDs(execPIDsDir, "")
	if err != nil {
		return err
	}
	if len(tracked) == 0 {
		return nil
	}

	state, err := rt.InspectState(ctx, containerName)
	if err != nil {
		return err
	}
	if state != containerStateRunning {
		for _, entry := range tracked {
			removeTrackedPIDFileInDir(execPIDsDir, entry.Name)
		}
		return nil
	}

	var live []trackedExecPID
	for _, entry := range tracked {
		checkCtx, cancel := context.WithTimeout(ctx, execCleanupTimeout)
		execErr := rt.Exec(checkCtx, containerExecSpec{
			ContainerName: containerName,
			Command:       buildCheckProcessGroupAliveCommand(entry.PID),
		}, nil, io.Discard, io.Discard)
		confirmedAbsent := isConfirmedProcessAbsentError(checkCtx, execErr)
		cancel()
		if execErr == nil {
			live = append(live, entry)
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if confirmedAbsent {
			removeTrackedPIDFileInDir(execPIDsDir, entry.Name)
			continue
		}
		return newCLIError(
			ExitRuntimeUnavailable,
			ErrCodeRuntimeUnavailable,
			fmt.Sprintf("unable to verify liveness of tracked exec %s (pid %d) in %s: %v", entry.ExecID, entry.PID, containerName, execErr),
			execErr,
		)
	}
	if len(live) == 0 {
		return nil
	}

	label := strings.TrimSpace(sessionLabel)
	if label == "" {
		label = "unknown"
	}
	parts := make([]string, 0, len(live))
	for _, entry := range live {
		parts = append(parts, fmt.Sprintf("%s (pid %d)", entry.ExecID, entry.PID))
	}
	return newCLIError(
		ExitConflict,
		ErrCodeConflict,
		fmt.Sprintf(
			"session %s still has active tracked exec process(es): %s; run `work kill %s` before acquiring a new --lease",
			label,
			strings.Join(parts, ", "),
			label,
		),
		nil,
	)
}

func cleanupContainerProcessGroup(rt containerRuntime, containerName string, pid int) error {
	if rt == nil || strings.TrimSpace(containerName) == "" || pid <= 0 {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), execCleanupTimeout)
	defer cancel()
	err := rt.Exec(cleanupCtx, containerExecSpec{
		ContainerName: containerName,
		Command:       buildCleanupProcessGroupCommand(pid),
	}, nil, io.Discard, io.Discard)
	if err != nil && isConfirmedProcessAbsentError(cleanupCtx, err) {
		return nil
	}
	return err
}

type trackedExecPID struct {
	ExecID string
	PID    int
	Name   string
	Path   string
}

type killExecResult struct {
	ExecID string `json:"exec_id"`
	PID    int    `json:"pid"`
	Signal string `json:"signal"`
}

type killJSONOutput struct {
	SessionID    string           `json:"session_id"`
	SessionName  string           `json:"session_name"`
	Host         string           `json:"host"`
	Signal       string           `json:"signal"`
	Killed       []killExecResult `json:"killed"`
	RemovedStale []string         `json:"removed_stale,omitempty"`
}

func normalizeKillSignal(raw string) (string, error) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	upper = strings.TrimPrefix(upper, "SIG")
	switch upper {
	case "", "TERM":
		return "TERM", nil
	case "KILL":
		return "KILL", nil
	default:
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("unsupported --signal %q; expected TERM or KILL", raw), nil)
	}
}

func validateExecIDFilter(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if trimmed == "." || trimmed == ".." || strings.ContainsAny(trimmed, `/\`) || filepath.Base(trimmed) != trimmed {
		return "", newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --exec-id %q", raw), nil)
	}
	return trimmed, nil
}

func readValidTrackedPIDInRoot(execRoot *os.Root, name string) (int, bool) {
	pid, err := readTrackedPIDFileInRoot(execRoot, name)
	if err != nil {
		return 0, false
	}
	return pid, true
}

func scanTrackedExecPIDs(dir string, filterExecID string) ([]trackedExecPID, []string, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if _, err := os.Lstat(cleanDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	execRoot, err := openRealDirRoot(cleanDir, "exec pids directory")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = execRoot.Close() }()

	if filterExecID != "" {
		name := filterExecID + ".pid"
		if err := validateRootEntryName(name); err != nil {
			return nil, nil, err
		}
		info, lstatErr := execRoot.Lstat(name)
		if errors.Is(lstatErr, os.ErrNotExist) {
			return nil, nil, nil
		}
		if lstatErr != nil {
			return nil, nil, lstatErr
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			return nil, nil, nil
		}
		if pid, ok := readValidTrackedPIDInRoot(execRoot, name); ok {
			return []trackedExecPID{{ExecID: filterExecID, PID: pid, Name: name, Path: filepath.Join(cleanDir, name)}}, nil, nil
		}
		_ = execRoot.Remove(name)
		return nil, []string{filterExecID}, nil
	}

	dirEntries, err := readDirInRoot(execRoot)
	if err != nil {
		return nil, nil, err
	}

	var tracked []trackedExecPID
	var stale []string
	for _, entry := range dirEntries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".pid") {
			continue
		}
		if err := validateRootEntryName(name); err != nil {
			continue
		}
		info, lstatErr := execRoot.Lstat(name)
		if errors.Is(lstatErr, os.ErrNotExist) {
			continue
		}
		if lstatErr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			continue
		}
		execID := strings.TrimSuffix(name, ".pid")
		pid, ok := readValidTrackedPIDInRoot(execRoot, name)
		if !ok {
			_ = execRoot.Remove(name)
			stale = append(stale, execID)
			continue
		}
		tracked = append(tracked, trackedExecPID{
			ExecID: execID,
			PID:    pid,
			Name:   name,
			Path:   filepath.Join(cleanDir, name),
		})
	}
	return tracked, stale, nil
}

func (a *App) newKillCommand() *cobra.Command {
	var signalFlag string
	var execIDFlag string
	var runtimeFlag string
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "kill SESSION",
		Short: "Signal tracked exec process groups inside a running work session",
		Example: "  work kill fix-auth\n" +
			"  work kill fix-auth --signal KILL --json",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sig, err := normalizeKillSignal(signalFlag)
			if err != nil {
				return err
			}
			cleanExecID, err := validateExecIDFilter(execIDFlag)
			if err != nil {
				return err
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"kill", args[0]}
				if runtimeFlag != "" {
					remoteArgs = append(remoteArgs, "--runtime", runtimeFlag)
				}
				if cmd.Flags().Changed("signal") || sig != "TERM" {
					remoteArgs = append(remoteArgs, "--signal", sig)
				}
				if cleanExecID != "" {
					remoteArgs = append(remoteArgs, "--exec-id", cleanExecID)
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), sshTarget, sshTarget, forwardAgent, remoteArgs)
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}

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
			rt, err := a.resolveSessionRuntime(cmd.Context(), cfg, session, runtimeFlag)
			if err != nil {
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}

			state, err := rt.InspectState(cmd.Context(), session.ContainerName)
			if err != nil {
				return err
			}

			execPIDsDir := sessionExecPIDsDir(stateRoot, session)
			tracked, stale, err := scanTrackedExecPIDs(execPIDsDir, cleanExecID)
			if err != nil {
				return err
			}

			killed := make([]killExecResult, 0, len(tracked))
			if state != containerStateRunning {
				for _, entry := range tracked {
					removeTrackedPIDFileInDir(execPIDsDir, entry.Name)
					stale = append(stale, entry.ExecID)
				}
			} else {
				for _, entry := range tracked {
					execErr := rt.Exec(cmd.Context(), containerExecSpec{
						ContainerName: session.ContainerName,
						Command:       buildSignalProcessGroupCommand(entry.PID, sig),
					}, nil, io.Discard, io.Discard)
					if execErr != nil {
						if isConfirmedProcessAbsentError(cmd.Context(), execErr) {
							removeTrackedPIDFileInDir(execPIDsDir, entry.Name)
							stale = append(stale, entry.ExecID)
							continue
						}
						if cmd.Context().Err() != nil {
							return cmd.Context().Err()
						}
						return newCLIError(
							ExitRuntimeUnavailable,
							ErrCodeRuntimeUnavailable,
							fmt.Sprintf("failed to signal tracked exec %s (pid %d) with SIG%s: %v", entry.ExecID, entry.PID, sig, execErr),
							execErr,
						)
					}
					killed = append(killed, killExecResult{
						ExecID: entry.ExecID,
						PID:    entry.PID,
						Signal: sig,
					})
					if sig == "KILL" {
						removeTrackedPIDFileInDir(execPIDsDir, entry.Name)
					}
				}
			}

			if len(killed) > 0 {
				execIDs := make([]string, 0, len(killed))
				pids := make([]int, 0, len(killed))
				for _, item := range killed {
					execIDs = append(execIDs, item.ExecID)
					pids = append(pids, item.PID)
				}
				if _, err := store.appendEvent(cmd.Context(), session.ID, session.Name, eventSessionKilled, map[string]any{
					"signal":       sig,
					"killed_count": len(killed),
					"exec_ids":     execIDs,
					"pids":         pids,
				}); err != nil {
					return err
				}
			}

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(killJSONOutput{
					SessionID:    session.ID,
					SessionName:  session.Name,
					Host:         "local",
					Signal:       sig,
					Killed:       killed,
					RemovedStale: stale,
				})
			}

			if len(killed) == 0 && len(stale) == 0 {
				_, _ = fmt.Fprintf(a.out, "No tracked exec processes found for session %s.\n", session.Name)
				return nil
			}
			for _, item := range killed {
				_, _ = fmt.Fprintf(a.out, "Signaled exec %s (pgid %d) with SIG%s\n", item.ExecID, item.PID, item.Signal)
			}
			for _, staleID := range stale {
				_, _ = fmt.Fprintf(a.out, "Removed stale pid file for exec %s\n", staleID)
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&signalFlag, "signal", "s", "TERM", "signal to send to tracked process groups: TERM or KILL")
	cmd.Flags().StringVar(&execIDFlag, "exec-id", "", "limit signaling to a specific tracked exec ID")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}
