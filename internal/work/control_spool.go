package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	controlDirName                   = "control"
	controlRequestsDirName           = "requests"
	controlResponsesDirName          = "responses"
	controlWatchersDirName           = "watchers"
	containerControlMountDir         = "/run/work-control"
	controlDirEnvName                = "WORK_CONTROL_DIR"
	controlAttachHelperFileName      = "work-attach"
	containerControlAttachHelperPath = containerManifestMountDir + "/" + controlAttachHelperFileName
	controlActionAttach              = "attach"

	maxControlRequestBytes          = 16 * 1024
	maxControlRequestIDLen          = 64
	maxControlAttachRepos           = 128
	controlSpoolPollInterval        = 100 * time.Millisecond
	controlWatcherHeartbeatInterval = 2 * time.Second
	controlWatcherStopGraceTimeout  = 30 * time.Second
)

var (
	errControlRequestSymlink  = errors.New("control request must not be a symlink")
	errControlRequestNotFile  = errors.New("control request must be a regular file")
	errControlRequestTooLarge = fmt.Errorf("control request exceeds maximum size of %d bytes", maxControlRequestBytes)
	errControlUnsafeSubdir    = errors.New("control spool directory failed safety check")
)

const controlAttachHelperScript = `#!/bin/sh
set -eu
LC_ALL=C
export LC_ALL

usage() {
	printf 'usage: %s REPO [REPO...]\n' "$0" >&2
}

if [ "$#" -eq 0 ]; then
	usage
	exit 2
fi

case "$1" in
	-h|--help)
		usage
		exit 0
		;;
esac

control_dir="${WORK_CONTROL_DIR:-/run/work-control}"
req_dir="${control_dir}/requests"
resp_dir="${control_dir}/responses"
watchers_dir="${control_dir}/watchers"

if [ ! -d "$req_dir" ] || [ ! -d "$resp_dir" ]; then
	printf 'work-attach: control spool unavailable at %s (requires a writable whole-workspace session)\n' "$control_dir" >&2
	exit 1
fi

watcher_mtime() {
	mtime=""
	if mtime=$(stat -c %Y "$1" 2>/dev/null); then
		case "$mtime" in
			""|*[!0-9]*) mtime="" ;;
		esac
	else
		mtime=""
	fi
	if [ -z "$mtime" ]; then
		if mtime=$(stat -f %m "$1" 2>/dev/null); then
			case "$mtime" in
				""|*[!0-9]*) mtime="" ;;
			esac
		else
			mtime=""
		fi
	fi
	printf '%s' "$mtime"
}

has_active_watcher() {
	[ -d "$watchers_dir" ] || return 1
	now=$(date +%s 2>/dev/null || true)
	case "$now" in
		""|*[!0-9]*) now="" ;;
	esac
	for f in "$watchers_dir"/*.alive; do
		if [ -f "$f" ]; then
			if [ -z "$now" ]; then
				return 0
			fi
			mtime=$(watcher_mtime "$f")
			if [ -z "$mtime" ]; then
				return 0
			fi
			age=$((now - mtime))
			if [ "$age" -le 10 ]; then
				return 0
			fi
		fi
	done
	return 1
}

repos_json=""
for repo in "$@"; do
	case "$repo" in
		""|-*|/*|.|..|../*|*/..|*/../*|*//*|*/)
			printf 'work-attach: invalid repository name: %s\n' "$repo" >&2
			exit 2
			;;
	esac
	case "$repo" in
		*[!A-Za-z0-9._/@+-]*)
			printf 'work-attach: invalid character in repository name: %s\n' "$repo" >&2
			exit 2
			;;
	esac
	if [ -n "$repos_json" ]; then
		repos_json="${repos_json},"
	fi
	repos_json="${repos_json}\"${repo}\""
done

if ! has_active_watcher; then
	grace_ticks=0
	while [ "$grace_ticks" -lt 10 ]; do
		if sleep 0.1 2>/dev/null; then
			grace_ticks=$((grace_ticks + 1))
		else
			sleep 1
			grace_ticks=10
		fi
		if has_active_watcher; then
			break
		fi
	done
	if ! has_active_watcher; then
		printf 'work-attach: no active host watcher connected to this session\n' >&2
		exit 1
	fi
fi

timeout_sec="${WORK_ATTACH_TIMEOUT:-60}"
case "$timeout_sec" in
	""|*[!0-9]*|0)
		timeout_sec=60
		;;
esac

rand_hex=""
if [ -r /dev/urandom ] && command -v od >/dev/null 2>&1; then
	rand_hex=$(od -An -tx1 -N4 /dev/urandom 2>/dev/null | tr -dc '0-9a-f' | cut -c1-8 || true)
fi
if [ -z "$rand_hex" ]; then
	rand_hex="00000000"
fi

req_id="attach-$(date +%s)-$$-${rand_hex}"
req_tmp="${req_dir}/${req_id}.json.tmp"
req_file="${req_dir}/${req_id}.json"
resp_file="${resp_dir}/${req_id}.json"

trap 'rm -f "$req_tmp" 2>/dev/null || true' EXIT
trap 'rm -f "$req_tmp" "$req_file" 2>/dev/null || true; exit 130' INT
trap 'rm -f "$req_tmp" "$req_file" 2>/dev/null || true; exit 143' TERM

printf '{"id":"%s","action":"attach","repos":[%s]}\n' "$req_id" "$repos_json" > "$req_tmp"
mv "$req_tmp" "$req_file"

deadline=$(( $(date +%s) + timeout_sec ))
while [ ! -f "$resp_file" ]; do
	now=$(date +%s)
	if [ "$now" -ge "$deadline" ]; then
		rm -f "$req_file" 2>/dev/null || true
		printf 'work-attach: timed out after %ss waiting for host session watcher\n' "$timeout_sec" >&2
		exit 124
	fi
	sleep 0.1 2>/dev/null || sleep 1
done

resp=$(cat "$resp_file")
rm -f "$resp_file" 2>/dev/null || true

compact=$(printf '%s' "$resp" | tr -d ' \t\r\n')
case "$compact" in
	'{"id":"'"$req_id"'","ok":true'*)
		printf '%s\n' "$resp"
		exit 0
		;;
	*)
		printf '%s\n' "$resp" >&2
		exit 1
		;;
esac
`

type controlRequest struct {
	ID     string   `json:"id"`
	Action string   `json:"action"`
	Repos  []string `json:"repos"`
}

type controlOKResponse struct {
	ID              string   `json:"id"`
	OK              bool     `json:"ok"`
	Attached        []string `json:"attached"`
	AlreadyAttached []string `json:"already_attached"`
}

type controlErrorResponse struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type controlResponse struct {
	ID              string   `json:"id"`
	OK              bool     `json:"ok"`
	Attached        []string `json:"attached,omitempty"`
	AlreadyAttached []string `json:"already_attached,omitempty"`
	Error           string   `json:"error,omitempty"`
}

// sessionControlEnabled reports whether a session should expose the in-container
// control spool (/run/work-control) and /run/work/work-attach helper.
// Control attach is strictly limited to whole-workspace sessions whose workspace
// is writable (read_only_workspace == false).
func sessionControlEnabled(cfg *Config, session sessionRecord) bool {
	if session.WorkspaceMode != workspaceModeWorkspace {
		return false
	}
	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return false
	}
	return !profile.ReadOnlyWorkspace
}

func sessionControlDir(stateRoot string, session sessionRecord) string {
	return filepath.Join(sessionDirForRecord(stateRoot, session), controlDirName)
}

// prepareSessionControlDir creates <sessionDir>/control/{requests,responses,watchers}
// with host-private 0700 permissions (writable by the container UID under Linux
// Docker --user uid:gid and macOS VirtioFS UID mapping) and returns the
// canonical control directory path for bind mounting at /run/work-control.
func prepareSessionControlDir(stateRoot string, session sessionRecord) (string, error) {
	if strings.TrimSpace(stateRoot) == "" {
		return "", errors.New("state root is required to prepare session control directory")
	}
	if strings.TrimSpace(session.ProjectKey) == "" || strings.TrimSpace(session.ID) == "" {
		return "", errors.New("session project key and id are required to prepare session control directory")
	}

	controlDir := sessionControlDir(stateRoot, session)
	if err := os.MkdirAll(controlDir, 0o700); err != nil {
		return "", fmt.Errorf("create session control directory %s: %w", controlDir, err)
	}
	if err := ensurePrivateDir(controlDir, "session control directory"); err != nil {
		return "", err
	}

	controlRoot, err := openRealDirRoot(controlDir, "session control directory")
	if err != nil {
		return "", err
	}
	defer func() { _ = controlRoot.Close() }()

	for _, item := range []struct {
		name  string
		label string
	}{
		{name: controlRequestsDirName, label: "session control requests directory"},
		{name: controlResponsesDirName, label: "session control responses directory"},
		{name: controlWatchersDirName, label: "session control watchers directory"},
	} {
		info, lstatErr := controlRoot.Lstat(item.name)
		if errors.Is(lstatErr, os.ErrNotExist) {
			if mkErr := controlRoot.Mkdir(item.name, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return "", fmt.Errorf("create %s %s: %w", item.label, filepath.Join(controlDir, item.name), mkErr)
			}
			info, lstatErr = controlRoot.Lstat(item.name)
		}
		if lstatErr != nil {
			return "", fmt.Errorf("stat %s %s: %w", item.label, filepath.Join(controlDir, item.name), lstatErr)
		}
		if err := ensurePrivateInfo(filepath.Join(controlDir, item.name), item.label, info, true, 0o700); err != nil {
			return "", err
		}
	}

	if watchersRoot, wErr := openRealSubdirRoot(controlRoot, controlWatchersDirName, "session control watchers directory"); wErr == nil {
		sweepDeadControlWatcherMarkersInRoot(watchersRoot)
		_ = watchersRoot.Close()
	}

	if canonical, err := evalSymlinksOrAbs(controlDir); err == nil {
		controlDir = canonical
	}
	return controlDir, nil
}

func isHostPIDDead(pid int) bool {
	if pid <= 0 {
		return false
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func sweepDeadControlWatcherMarkers(watchersDir string) {
	watchersRoot, err := openRealDirRoot(watchersDir, "session control watchers directory")
	if err != nil {
		return
	}
	defer func() { _ = watchersRoot.Close() }()
	sweepDeadControlWatcherMarkersInRoot(watchersRoot)
}

func sweepDeadControlWatcherMarkersInRoot(watchersRoot *os.Root) {
	entries, err := readDirInRoot(watchersRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".alive") {
			continue
		}
		if err := validateRootEntryName(name); err != nil {
			continue
		}
		info, lerr := watchersRoot.Lstat(name)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		raw, rerr := readRegularFileInRoot(watchersRoot, name)
		if rerr != nil {
			continue
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if perr != nil || pid <= 0 {
			continue
		}
		if isHostPIDDead(pid) {
			_ = watchersRoot.Remove(name)
		}
	}
}

// writeControlAttachHelper writes (or removes when disabled) the POSIX sh
// helper at <manifestDir>/work-attach inside the read-only /run/work mount.
func writeControlAttachHelper(manifestDir string, enabled bool) error {
	helperPath := filepath.Join(manifestDir, controlAttachHelperFileName)
	if !enabled {
		if err := os.Remove(helperPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove disabled control attach helper %s: %w", helperPath, err)
		}
		return nil
	}
	execMode := os.FileMode(0o755)
	if err := atomicWriteFileWithMode(helperPath, []byte(controlAttachHelperScript), execMode); err != nil {
		return fmt.Errorf("write control attach helper %s: %w", helperPath, err)
	}
	return nil
}

func isValidControlRequestID(id string) bool {
	if len(id) == 0 || len(id) > maxControlRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

type controlSpoolWatcher struct {
	app               *App
	cfg               *Config
	store             *stateStore
	rt                containerRuntime
	session           sessionRecord
	stateRoot         string
	controlDir        string
	controlRoot       *os.Root
	watchersRoot      *os.Root
	watcherMarkerName string
	watcherMarkerPath string
	pollInterval      time.Duration
	heartbeatInterval time.Duration
	stopGraceTimeout  time.Duration
	stopCh            chan struct{}
	cancel            context.CancelFunc
	done              chan struct{}
	stopOnce          sync.Once
}

// startControlSpoolWatcher launches a daemonless host-side goroutine polling
// <sessionDir>/control/requests/ for container-initiated `attach` requests
// while a host command (`work on`, `work resume`, or `work exec`) is active.
func startControlSpoolWatcher(
	ctx context.Context,
	app *App,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
) (*controlSpoolWatcher, error) {
	if cfg == nil {
		return nil, errors.New("config is required to start control spool watcher")
	}
	if store == nil {
		return nil, errors.New("state store is required to start control spool watcher")
	}
	if !sessionControlEnabled(cfg, session) {
		return nil, errors.New("control spool is disabled for this session")
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	controlDir, err := prepareSessionControlDir(stateRoot, session)
	if err != nil {
		return nil, err
	}

	controlRoot, err := openRealDirRoot(controlDir, "session control directory")
	if err != nil {
		return nil, err
	}
	watchersRoot, err := openRealSubdirRoot(controlRoot, controlWatchersDirName, "session control watchers directory")
	if err != nil {
		_ = controlRoot.Close()
		return nil, err
	}
	sweepDeadControlWatcherMarkersInRoot(watchersRoot)
	watcherID, err := newUUIDv4()
	if err != nil {
		_ = watchersRoot.Close()
		_ = controlRoot.Close()
		return nil, err
	}
	markerName := watcherID + ".alive"
	markerMode := os.FileMode(0o644)
	if err := atomicWriteFileInRoot(watchersRoot, markerName, []byte(fmt.Sprintf("%d\n", os.Getpid())), markerMode); err != nil {
		_ = watchersRoot.Close()
		_ = controlRoot.Close()
		return nil, fmt.Errorf("create control watcher marker %s: %w", markerName, err)
	}

	var watcherApp *App
	if app != nil {
		cloned := *app
		cloned.errOut = io.Discard
		cloned.out = io.Discard
		watcherApp = &cloned
	} else {
		watcherApp = &App{out: io.Discard, errOut: io.Discard}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithCancel(ctx)
	w := &controlSpoolWatcher{
		app:               watcherApp,
		cfg:               cfg,
		store:             store,
		rt:                rt,
		session:           session,
		stateRoot:         stateRoot,
		controlDir:        controlDir,
		controlRoot:       controlRoot,
		watchersRoot:      watchersRoot,
		watcherMarkerName: markerName,
		watcherMarkerPath: filepath.Join(controlDir, controlWatchersDirName, markerName),
		pollInterval:      controlSpoolPollInterval,
		heartbeatInterval: controlWatcherHeartbeatInterval,
		stopGraceTimeout:  controlWatcherStopGraceTimeout,
		stopCh:            make(chan struct{}),
		cancel:            cancel,
		done:              make(chan struct{}),
	}
	go w.loop(reqCtx)
	return w, nil
}

func (w *controlSpoolWatcher) removeWatcherMarker() {
	if w == nil || w.watchersRoot == nil || strings.TrimSpace(w.watcherMarkerName) == "" {
		return
	}
	_ = w.watchersRoot.Remove(w.watcherMarkerName)
}

func (w *controlSpoolWatcher) closeRoots() {
	if w == nil {
		return
	}
	if w.watchersRoot != nil {
		_ = w.watchersRoot.Close()
		w.watchersRoot = nil
	}
	if w.controlRoot != nil {
		_ = w.controlRoot.Close()
		w.controlRoot = nil
	}
}

func (w *controlSpoolWatcher) stopping() bool {
	if w == nil || w.stopCh == nil {
		return false
	}
	select {
	case <-w.stopCh:
		return true
	default:
		return false
	}
}

// Stop stops polling for new requests immediately, waits (up to a bounded grace
// timeout) for any already-claimed in-flight request to finish under the parent
// context, and removes this watcher's .alive marker file.
func (w *controlSpoolWatcher) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		if w.stopCh != nil {
			close(w.stopCh)
			grace := w.stopGraceTimeout
			if grace <= 0 {
				grace = controlWatcherStopGraceTimeout
			}
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-w.done:
				if w.cancel != nil {
					w.cancel()
				}
				return
			case <-timer.C:
			}
		}
		if w.cancel != nil {
			w.cancel()
		}
		<-w.done
	})
}

func (a *App) maybeStartControlSpoolWatcher(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
) func() {
	if cfg == nil || store == nil || !sessionControlEnabled(cfg, session) {
		return func() {}
	}
	watcher, err := startControlSpoolWatcher(ctx, a, cfg, store, rt, session)
	if err != nil {
		a.verbosef("control spool watcher unavailable for %s: %v", session.ID, err)
		return func() {}
	}
	return watcher.Stop
}

func (w *controlSpoolWatcher) refreshWatcherMarker(now time.Time) {
	if w == nil || w.watchersRoot == nil || strings.TrimSpace(w.watcherMarkerName) == "" {
		return
	}
	info, err := w.watchersRoot.Lstat(w.watcherMarkerName)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return
	}
	_ = w.watchersRoot.Chtimes(w.watcherMarkerName, now, now)
}

func (w *controlSpoolWatcher) loop(reqCtx context.Context) {
	heartbeatStop := make(chan struct{})
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		heartbeatInterval := w.heartbeatInterval
		if heartbeatInterval <= 0 {
			heartbeatInterval = controlWatcherHeartbeatInterval
		}
		heartbeatTicker := time.NewTicker(heartbeatInterval)
		defer heartbeatTicker.Stop()
		for {
			select {
			case <-heartbeatStop:
				return
			case <-reqCtx.Done():
				return
			case now := <-heartbeatTicker.C:
				w.refreshWatcherMarker(now)
			}
		}
	}()

	defer func() {
		close(heartbeatStop)
		<-heartbeatDone
		w.removeWatcherMarker()
		w.closeRoots()
		close(w.done)
	}()

	if w.stopping() || reqCtx.Err() != nil {
		return
	}
	w.pollOnce(reqCtx)
	if w.stopping() || reqCtx.Err() != nil {
		return
	}
	pollInterval := w.pollInterval
	if pollInterval <= 0 {
		pollInterval = controlSpoolPollInterval
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-reqCtx.Done():
			return
		case <-ticker.C:
			w.pollOnce(reqCtx)
		}
	}
}

func (w *controlSpoolWatcher) pollOnce(ctx context.Context) {
	if w.stopping() || ctx.Err() != nil || w.controlRoot == nil {
		return
	}
	requestsRoot, err := openRealSubdirRoot(w.controlRoot, controlRequestsDirName, "session control requests directory")
	if err != nil {
		return
	}
	defer func() { _ = requestsRoot.Close() }()

	entries, err := readDirInRoot(requestsRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if w.stopping() || ctx.Err() != nil {
			return
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		w.processRequestFile(ctx, requestsRoot, name)
	}
}

func (w *controlSpoolWatcher) processRequestFile(ctx context.Context, requestsRoot *os.Root, name string) {
	if w.stopping() || ctx.Err() != nil {
		return
	}
	if err := validateRootEntryName(name); err != nil {
		return
	}
	unlockSession, err := acquireSessionLockIfDirExists(w.stateRoot, w.session)
	if err != nil {
		return
	}
	defer unlockSession()

	if w.stopping() || ctx.Err() != nil {
		return
	}

	if info, lstatErr := w.controlRoot.Lstat(controlRequestsDirName); lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}

	filenameID := strings.TrimSuffix(name, ".json")

	info, err := requestsRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		_ = requestsRoot.Remove(name)
		w.writeControlErrorIfValidID(filenameID, errControlRequestSymlink.Error())
		return
	}
	if !info.Mode().IsRegular() {
		if !info.IsDir() {
			_ = requestsRoot.Remove(name)
		}
		w.writeControlErrorIfValidID(filenameID, errControlRequestNotFile.Error())
		return
	}

	defer func() {
		_ = requestsRoot.Remove(name)
	}()

	if info.Size() > maxControlRequestBytes {
		w.writeControlErrorIfValidID(filenameID, errControlRequestTooLarge.Error())
		return
	}

	raw, err := readBoundedControlRequestFileInRoot(requestsRoot, name, maxControlRequestBytes)
	if err != nil {
		w.writeControlErrorIfValidID(filenameID, err.Error())
		return
	}

	req, err := parseAndValidateControlRequest(raw, filenameID)
	if err != nil {
		w.writeControlErrorIfValidID(filenameID, err.Error())
		return
	}

	attached, alreadyAttached, err := w.executeControlAttachLocked(ctx, req.Repos)
	if err != nil {
		w.writeControlErrorIfValidID(req.ID, err.Error())
		return
	}
	w.writeControlOK(req.ID, attached, alreadyAttached)
}

func parseAndValidateControlRequest(raw []byte, filenameID string) (controlRequest, error) {
	var req controlRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return controlRequest{}, fmt.Errorf("invalid control request JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return controlRequest{}, errors.New("invalid control request JSON: trailing data")
	}

	if !isValidControlRequestID(req.ID) {
		return controlRequest{}, fmt.Errorf("invalid control request id %q; must match [a-zA-Z0-9_-]{1,%d}", req.ID, maxControlRequestIDLen)
	}
	if req.ID != filenameID {
		return controlRequest{}, fmt.Errorf("control request id %q does not match filename %q", req.ID, filenameID+".json")
	}
	if req.Action != controlActionAttach {
		return controlRequest{}, fmt.Errorf("unsupported control action %q; only %q is allowed", req.Action, controlActionAttach)
	}
	if len(req.Repos) == 0 {
		return controlRequest{}, errors.New("control attach request requires at least one repository")
	}
	if len(req.Repos) > maxControlAttachRepos {
		return controlRequest{}, fmt.Errorf("control attach request exceeds maximum of %d repositories", maxControlAttachRepos)
	}
	return req, nil
}

func (w *controlSpoolWatcher) executeControlAttachLocked(ctx context.Context, rawRepos []string) ([]string, []string, error) {
	latest, err := w.store.getSession(ctx, w.session.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("load session %s: %w", w.session.ID, err)
	}
	if latest.Status == sessionStatusRemoving {
		return nil, nil, fmt.Errorf("session %s is being removed", w.session.ID)
	}
	if !sessionControlEnabled(w.cfg, latest) {
		return nil, nil, errors.New("control attach is disabled for this session (requires whole-workspace mode with read_only_workspace = false)")
	}
	if strings.TrimSpace(latest.SourcePath) == "" {
		return nil, nil, fmt.Errorf("session %s has no source workspace path recorded", latest.ID)
	}

	existing := make(map[string]struct{}, len(latest.AttachedRepos))
	for _, repo := range latest.AttachedRepos {
		existing[repo.Name] = struct{}{}
	}

	var toAttach []string
	var alreadyAttached []string
	seen := make(map[string]struct{}, len(rawRepos))
	for _, raw := range rawRepos {
		if strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, ",\x00\r\n") {
			return nil, nil, fmt.Errorf("invalid child repository path %q", raw)
		}
		relRepo, valErr := validateRelativeRepoPath(latest.SourcePath, raw)
		if valErr != nil {
			return nil, nil, valErr
		}
		if _, dup := seen[relRepo]; dup {
			continue
		}
		seen[relRepo] = struct{}{}
		if _, ok := existing[relRepo]; ok {
			alreadyAttached = append(alreadyAttached, relRepo)
		} else {
			toAttach = append(toAttach, relRepo)
		}
	}

	if len(toAttach) == 0 {
		return []string{}, alreadyAttached, nil
	}

	attachRT := w.rt
	if attachRT == nil && w.app != nil {
		if resolved, rtErr := w.app.resolveSessionRuntime(ctx, w.cfg, latest, ""); rtErr == nil && resolved.Available(ctx) == nil {
			attachRT = resolved
		}
	}

	// In worktree mode, every newly requested repo's host .git common dir must
	// already be mounted in the running container. Never restart the container
	// out from under the running agent.
	if !isPrivateIsolationSession(latest) {
		if attachRT == nil {
			return nil, nil, errors.New("container runtime unavailable to verify mounted .git directories")
		}
		for _, relRepo := range toAttach {
			sourceRepo := filepath.Join(latest.SourcePath, filepath.FromSlash(relRepo))
			commonDir, dirErr := gitCommonDir(ctx, sourceRepo)
			if dirErr != nil {
				return nil, nil, dirErr
			}
			mounted, mountErr := attachRT.HasMount(ctx, latest.ContainerName, commonDir)
			if mountErr != nil {
				return nil, nil, fmt.Errorf("check .git mount for %q in %s: %w", relRepo, latest.ContainerName, mountErr)
			}
			if !mounted {
				return nil, nil, fmt.Errorf(
					"cannot attach %q in-container without restarting %s: %s is not mounted (run `work attach %s %s` on the host or use isolation = \"private\")",
					relRepo, latest.ContainerName, commonDir, latest.Name, relRepo,
				)
			}
			if gitDirHasWorktreeConfigEnabled(ctx, commonDir) {
				return nil, nil, fmt.Errorf(
					"cannot attach %q in-container without restarting %s: %s has extensions.worktreeConfig enabled (run `work attach %s %s` on the host or use isolation = \"private\")",
					relRepo, latest.ContainerName, commonDir, latest.Name, relRepo,
				)
			}
		}
	}

	// For both worktree and private isolation, verify required Pi/Claude
	// transcript mounts are present on the running container so agent
	// transcript persistence cannot silently break without a restart.
	hostHome, _ := os.UserHomeDir()
	for _, relRepo := range toAttach {
		transcriptTargets := requiredTranscriptMountTargetsForRepos(w.cfg, latest, hostHome, []string{relRepo})
		if len(transcriptTargets) == 0 {
			continue
		}
		if attachRT == nil {
			return nil, nil, errors.New("container runtime unavailable to verify mounted agent transcript directories")
		}
		for _, target := range transcriptTargets {
			mounted, mountErr := attachRT.HasMount(ctx, latest.ContainerName, target)
			if mountErr != nil {
				return nil, nil, fmt.Errorf("check transcript mount for %q in %s: %w", relRepo, latest.ContainerName, mountErr)
			}
			if !mounted {
				return nil, nil, fmt.Errorf(
					"cannot attach %q in-container without restarting %s: transcript directory %s is not mounted (run `work attach %s %s` on the host)",
					relRepo, latest.ContainerName, target, latest.Name, relRepo,
				)
			}
		}
	}

	for _, relRepo := range toAttach {
		sourceRepo := filepath.Join(latest.SourcePath, filepath.FromSlash(relRepo))
		repoCfg, repoRaw, _, cfgErr := loadProjectConfigWithRaw(sourceRepo)
		if cfgErr != nil {
			return nil, nil, cfgErr
		}
		if err := enforceChildRepoConfigTrustIfNeeded(ctx, w.store, w.cfg, sourceRepo, repoCfg, repoRaw); err != nil {
			return nil, nil, err
		}
	}

	copiedIgnoredSnap, snapErr := snapshotCopiedIgnoredManifest(filepath.Dir(filepath.Clean(latest.RepoPath)))
	if snapErr != nil {
		return nil, nil, snapErr
	}

	origAttachedRepos := slices.Clone(latest.AttachedRepos)
	newlyAttached, attachErr := attachReposToSession(ctx, &latest, toAttach, "", false)
	rollbackNewlyAttached := func() {
		cleanCtx, cancel := newRollbackContext(ctx)
		defer cancel()
		for i := len(newlyAttached) - 1; i >= 0; i-- {
			rollbackAttachedRepo(cleanCtx, latest, newlyAttached[i])
		}
		_ = copiedIgnoredSnap.restore()
		latest.AttachedRepos = slices.Clone(origAttachedRepos)
	}
	if attachErr != nil {
		rollbackNewlyAttached()
		return nil, nil, attachErr
	}

	// Phase 1 (Host-first): CoW-clone exact cached dependency hits before
	// advertising the newly attached repos to the container.
	var pendingDeps []pendingDepTarget
	if w.cfg.DepsAutoEnabled() {
		var depErr error
		pendingDeps, depErr = w.app.prepareHostDepsForAttachedReposWithStore(ctx, w.cfg, w.store, attachRT, latest, newlyAttached, false)
		if depErr != nil {
			rollbackNewlyAttached()
			return nil, nil, depErr
		}
	}

	if len(pendingDeps) > 0 && attachRT != nil {
		if err := w.app.completeContainerDepsForSessionWithStore(ctx, w.cfg, w.store, attachRT, latest, pendingDeps, false); err != nil {
			rollbackNewlyAttached()
			return nil, nil, err
		}
	}

	if attachRT != nil {
		if state, stateErr := attachRT.InspectState(ctx, latest.ContainerName); stateErr == nil && state == containerStateRunning {
			if err := w.app.runOnAttachHooks(ctx, w.cfg, w.store, attachRT, latest, newlyAttached); err != nil {
				rollbackNewlyAttached()
				return nil, nil, err
			}
		}
	}

	latest.UpdatedAt = time.Now()
	if err := w.store.updateSessionAttachedRepos(ctx, latest.ID, latest.AttachedRepos, latest.UpdatedAt); err != nil {
		rollbackNewlyAttached()
		return nil, nil, fmt.Errorf("persist attached repositories: %w", err)
	}
	if _, err := writeSessionManifest(w.stateRoot, w.cfg, latest); err != nil {
		cleanCtx, cancel := newRollbackContext(ctx)
		_ = w.store.updateSessionAttachedRepos(cleanCtx, latest.ID, origAttachedRepos, time.Now())
		cancel()
		rollbackNewlyAttached()
		return nil, nil, fmt.Errorf("refresh session manifest: %w", err)
	}
	for _, repo := range newlyAttached {
		if _, err := w.store.appendEvent(ctx, latest.ID, latest.Name, eventRepoAttached, map[string]any{
			"repo":        repo.Name,
			"branch":      repo.Branch,
			"base_commit": repo.BaseCommit,
			"via":         "control_spool",
		}); err != nil {
			return nil, nil, fmt.Errorf("record repo.attached event: %w", err)
		}
	}

	attachedNames := make([]string, 0, len(newlyAttached))
	for _, repo := range newlyAttached {
		attachedNames = append(attachedNames, repo.Name)
	}
	return attachedNames, alreadyAttached, nil
}

func (w *controlSpoolWatcher) writeControlOK(id string, attached []string, alreadyAttached []string) {
	if !isValidControlRequestID(id) {
		return
	}
	if attached == nil {
		attached = []string{}
	}
	if alreadyAttached == nil {
		alreadyAttached = []string{}
	}
	data, err := json.Marshal(controlOKResponse{
		ID:              id,
		OK:              true,
		Attached:        attached,
		AlreadyAttached: alreadyAttached,
	})
	if err != nil {
		return
	}
	data = append(data, '\n')
	w.writeControlResponseBytes(id, data)
}

func (w *controlSpoolWatcher) writeControlErrorIfValidID(id string, errMsg string) {
	if !isValidControlRequestID(id) {
		return
	}
	data, err := json.Marshal(controlErrorResponse{
		ID:    id,
		OK:    false,
		Error: errMsg,
	})
	if err != nil {
		return
	}
	data = append(data, '\n')
	w.writeControlResponseBytes(id, data)
}

func (w *controlSpoolWatcher) writeControlResponseBytes(id string, data []byte) {
	if !isValidControlRequestID(id) || w.controlRoot == nil {
		return
	}
	responsesRoot, err := openRealSubdirRoot(w.controlRoot, controlResponsesDirName, "session control responses directory")
	if err != nil {
		return
	}
	defer func() { _ = responsesRoot.Close() }()

	respMode := os.FileMode(0o644)
	_ = atomicWriteFileInRoot(responsesRoot, id+".json", data, respMode)
}

// ensureControlSubdirSafe verifies that neither controlDir nor its expected
// child subdirectory has been replaced with a symlink or non-directory.
func ensureControlSubdirSafe(controlDir string, subdir string, expectedName string) error {
	parentInfo, err := os.Lstat(filepath.Clean(controlDir))
	if err != nil {
		return err
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return errControlUnsafeSubdir
	}
	subInfo, err := os.Lstat(filepath.Clean(subdir))
	if err != nil {
		return err
	}
	if subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
		return errControlUnsafeSubdir
	}
	canonicalParent, err := evalSymlinksOrAbs(controlDir)
	if err != nil {
		return err
	}
	canonicalSub, err := evalSymlinksOrAbs(subdir)
	if err != nil {
		return err
	}
	if canonicalSub != filepath.Join(canonicalParent, expectedName) {
		return errControlUnsafeSubdir
	}
	return nil
}

func readBoundedControlRequestFileInRoot(requestsRoot *os.Root, name string, limit int64) ([]byte, error) {
	if err := validateRootEntryName(name); err != nil {
		return nil, err
	}
	file, err := requestsRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errControlRequestSymlink
		}
		return nil, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errControlRequestNotFile
	}
	if info.Size() > limit {
		return nil, errControlRequestTooLarge
	}

	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errControlRequestTooLarge
	}
	return data, nil
}
