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
	"strings"
	"sync"
	"testing"
	"time"
)

type instanceTrackingFakeRuntime struct {
	*fakeRuntime
	mu          sync.Mutex
	nextInst    int
	instanceIDs map[string]string
	execHook    func(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error
	onStart     func(spec containerStartSpec)
	onRemove    func(name string)
	callLog     []string
}

func newInstanceTrackingFakeRuntime() *instanceTrackingFakeRuntime {
	return &instanceTrackingFakeRuntime{
		fakeRuntime: newFakeRuntime(),
		instanceIDs: make(map[string]string),
	}
}

func (r *instanceTrackingFakeRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	r.mu.Lock()
	r.callLog = append(r.callLog, "start:"+spec.Name)
	err := r.fakeRuntime.StartContainer(ctx, spec)
	var startHook func(containerStartSpec)
	if err == nil {
		r.nextInst++
		r.instanceIDs[spec.Name] = fmt.Sprintf("inst-%d", r.nextInst)
		startHook = r.onStart
	}
	r.mu.Unlock()
	if startHook != nil {
		startHook(spec)
	}
	return err
}

func (r *instanceTrackingFakeRuntime) Remove(ctx context.Context, name string) error {
	r.mu.Lock()
	r.callLog = append(r.callLog, "remove:"+name)
	removeHook := r.onRemove
	err := r.fakeRuntime.Remove(ctx, name)
	if err == nil {
		delete(r.instanceIDs, name)
	}
	r.mu.Unlock()
	if removeHook != nil {
		removeHook(name)
	}
	return err
}

func (r *instanceTrackingFakeRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fakeRuntime.InspectState(ctx, name)
}

func (r *instanceTrackingFakeRuntime) ContainerInstanceID(_ context.Context, name string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inspectStateErr != nil {
		return "", r.inspectStateErr
	}
	return r.instanceIDs[name], nil
}

func (r *instanceTrackingFakeRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error {
	r.mu.Lock()
	hook := r.execHook
	r.mu.Unlock()
	if hook != nil {
		return hook(ctx, spec, stdin, stdout, stderr)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fakeRuntime.Exec(ctx, spec, stdin, stdout, stderr)
}

func (r *instanceTrackingFakeRuntime) currentInstanceID(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.instanceIDs[name]
}

func (r *instanceTrackingFakeRuntime) currentState(name string) containerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.states[name]
	if !ok {
		return containerStateMissing
	}
	return st
}

func TestBatch3ExecKillOnExitRemoveFailureReportsWorkErrorAndExit5(t *testing.T) {
	rt := newInstanceTrackingFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)

	// Inject mandatory container removal failure during --kill-on-exit.
	rt.mu.Lock()
	rt.removeErr = errors.New("daemon remove failed")
	rt.mu.Unlock()

	statusR, statusW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = statusR.Close() }()

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	code := app.execute([]string{
		"--config", configPath,
		"exec", session.Name,
		"--kill-on-exit",
		"--status-fd", fmt.Sprintf("%d", statusW.Fd()),
		"--", "true",
	})
	_ = statusW.Close()

	statusBytes, readErr := io.ReadAll(statusR)
	if readErr != nil {
		t.Fatal(readErr)
	}

	if code != ExitRuntimeUnavailable {
		t.Fatalf("exec --kill-on-exit with remove failure exited %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, errOut.String())
	}
	var statusMsg execStatusMessage
	if err := json.Unmarshal(bytes.TrimSpace(statusBytes), &statusMsg); err != nil {
		t.Fatalf("decode status-fd json %q: %v", string(statusBytes), err)
	}
	if statusMsg.Kind != "work_error" {
		t.Fatalf("status-fd kind = %q, want work_error (raw=%q)", statusMsg.Kind, string(statusBytes))
	}
	if statusMsg.WorkExitCode != ExitRuntimeUnavailable || statusMsg.ErrorCode != ErrCodeRuntimeUnavailable {
		t.Fatalf("status-fd payload = %+v, want exit=%d code=%q", statusMsg, ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable)
	}
	if !hasExecActiveMarker(sessionDir) {
		t.Fatal("expected exec.active marker to be retained after mandatory teardown failure")
	}

	// Clearing removeErr allows a subsequent --kill-on-exit exec to recover and clear exec.active.
	rt.mu.Lock()
	rt.removeErr = nil
	rt.mu.Unlock()

	out.Reset()
	errOut.Reset()
	retryApp := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	if retryCode := retryApp.execute([]string{"--config", configPath, "exec", session.Name, "--kill-on-exit", "--", "true"}); retryCode != ExitSuccess {
		t.Fatalf("recovery exec exited %d, want 0 (stderr=%q)", retryCode, errOut.String())
	}
	if hasExecActiveMarker(sessionDir) {
		t.Fatal("expected exec.active marker to be cleared after successful recovery teardown")
	}
}

func TestBatch3AstraCRestoreRefusesActiveExecAndKillOnExitTracksInstanceID(t *testing.T) {
	rt := newInstanceTrackingFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)

	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI("snapshot", "save", session.Name, "snap1", "--json"); code != ExitSuccess {
		t.Fatalf("snapshot save failed: code=%d stderr=%q", code, errStr)
	}

	// Side 1: snapshot restore refuses with ExitConflict (4) while an exclusive exec.lock is held.
	entered := make(chan struct{})
	release := make(chan struct{})
	rt.mu.Lock()
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		close(entered)
		<-release
		return nil
	}
	rt.mu.Unlock()

	execDone := make(chan int, 1)
	go func() {
		code, _, _ := runCLI("exec", session.Name, "--kill-on-exit", "--", "hold-task")
		execDone <- code
	}()

	<-entered
	origInst := rt.currentInstanceID(session.ContainerName)
	restoreCode, _, restoreErr := runCLI("snapshot", "restore", session.Name, "snap1", "--json")
	if restoreCode != ExitConflict {
		close(release)
		<-execDone
		t.Fatalf("snapshot restore during active exec exited %d, want %d (stderr=%q)", restoreCode, ExitConflict, restoreErr)
	}
	if !strings.Contains(restoreErr, ErrCodeConflict) {
		close(release)
		<-execDone
		t.Fatalf("expected conflict error envelope on stderr, got %q", restoreErr)
	}
	if rt.currentInstanceID(session.ContainerName) != origInst {
		close(release)
		<-execDone
		t.Fatalf("container instance changed during refused restore: got %q, want %q", rt.currentInstanceID(session.ContainerName), origInst)
	}
	close(release)
	if code := <-execDone; code != ExitSuccess {
		t.Fatalf("first kill-on-exit exec exited %d, want 0", code)
	}

	// Side 2: even if the container is replaced externally during --kill-on-exit exec,
	// stale teardown checks ContainerInstanceID and NEVER removes the replacement container.
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	rt.mu.Lock()
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		close(entered2)
		<-release2
		return ExitError{Code: 137, Err: errors.New("killed")}
	}
	rt.mu.Unlock()

	execDone2 := make(chan int, 1)
	go func() {
		code, _, _ := runCLI("exec", session.Name, "--kill-on-exit", "--", "replaced-task")
		execDone2 <- code
	}()

	<-entered2
	oldInst := rt.currentInstanceID(session.ContainerName)
	if oldInst == "" {
		close(release2)
		<-execDone2
		t.Fatal("expected active container instance ID before replacement")
	}

	// Replace container externally with a fresh instance sharing the same container name.
	if err := rt.Remove(t.Context(), session.ContainerName); err != nil {
		close(release2)
		<-execDone2
		t.Fatal(err)
	}
	if err := rt.StartContainer(t.Context(), containerStartSpec{Name: session.ContainerName, Image: session.Image}); err != nil {
		close(release2)
		<-execDone2
		t.Fatal(err)
	}
	replacementInst := rt.currentInstanceID(session.ContainerName)
	if replacementInst == "" || replacementInst == oldInst {
		close(release2)
		<-execDone2
		t.Fatalf("expected distinct replacement instance ID, old=%q new=%q", oldInst, replacementInst)
	}

	close(release2)
	if code := <-execDone2; code != 137 {
		t.Fatalf("replaced exec exited %d, want 137", code)
	}

	if rt.currentState(session.ContainerName) != containerStateRunning {
		t.Fatalf("replacement container state = %q, want running", rt.currentState(session.ContainerName))
	}
	if rt.currentInstanceID(session.ContainerName) != replacementInst {
		t.Fatalf("replacement container instance = %q, want %q", rt.currentInstanceID(session.ContainerName), replacementInst)
	}
	if hasExecActiveMarker(sessionDir) {
		t.Fatal("expected exec.active marker to be cleared after confirming original instance was already gone")
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	reloaded, err := store.getSession(t.Context(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != sessionStatusRunning {
		t.Fatalf("SQLite status = %q, want running (must not overwrite replacement container status)", reloaded.Status)
	}
}

func TestBatch3ParseAppleContainerInstanceID(t *testing.T) {
	id1 := parseAppleContainerInstanceID(`[{"configuration":{"id":"work-abc"},"startedDate":755000001.25}]`)
	id2 := parseAppleContainerInstanceID(`[{"configuration":{"id":"work-abc"},"startedDate":755000099.5}]`)
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("expected distinct non-empty Apple instance IDs, got id1=%q id2=%q", id1, id2)
	}
	if single := parseAppleContainerInstanceID(`{"id":"work-abc","pid":4242}`); single == "" {
		t.Fatal("expected non-empty Apple instance ID from single object with pid")
	}
	if staticOnly := parseAppleContainerInstanceID(`[{"configuration":{"id":"work-abc"}}]`); staticOnly != "" {
		t.Fatalf("expected empty instance ID when no temporal/pid field is present, got %q", staticOnly)
	}
}

func TestBatch3SnapshotRestoreRollbackRemovesStartedContainerAndKeepsLiveMount(t *testing.T) {
	ctx := t.Context()
	rt := newInstanceTrackingFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)

	ws := session.RepoPath
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("v1-snapshot\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI("snapshot", "save", session.Name, "snap1"); code != ExitSuccess {
		t.Fatalf("snapshot save failed: code=%d stderr=%q", code, errStr)
	}
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("v2-current\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Part 1: Trigger fails snapshot.restored event insert (Carbon P1-5 & Daybreak P1-3).
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	var mountedFD *os.File
	defer func() {
		if mountedFD != nil {
			_ = mountedFD.Close()
		}
	}()
	rt.mu.Lock()
	rt.onStart = func(sp containerStartSpec) {
		if mountedFD != nil {
			_ = mountedFD.Close()
		}
		if len(sp.Mounts) > 0 {
			mountedFD, _ = os.Open(sp.Mounts[0].Source)
		}
	}
	rt.mu.Unlock()

	if _, err := store.db.Exec(`CREATE TEMP TRIGGER fail_snap_ev BEFORE INSERT ON session_events WHEN NEW.type='snapshot.restored' BEGIN SELECT RAISE(ABORT,'boom'); END;`); err != nil {
		t.Fatal(err)
	}
	app := &App{
		configPath:     configPath,
		out:            io.Discard,
		errOut:         io.Discard,
		runtimeFactory: func(string) (containerRuntime, error) { return rt, nil },
	}
	_, _, restoreErr := app.restoreSessionSnapshot(ctx, cfg, store, stateRoot, session, "snap1", false)
	if restoreErr == nil {
		t.Fatal("expected restore to fail on forced snapshot.restored event trigger")
	}

	// Workspace must be rolled back to v2-current, mountedFD must read live files (never ENOENT!),
	// and runtime state + SQLite status must match.
	wsData, err := os.ReadFile(filepath.Clean(filepath.Join(ws, "README.md")))
	if err != nil || string(wsData) != "v2-current\n" {
		t.Fatalf("workspace README.md after rollback = %q (err=%v), want v2-current\\n", string(wsData), err)
	}
	rec, err := store.getSession(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	liveState := rt.currentState(session.ContainerName)
	if liveState != containerStateRunning || rec.Status != sessionStatusRunning {
		t.Fatalf("state mismatch after rollback: runtime=%q sqlite=%q, want both running", liveState, rec.Status)
	}
	if mountedFD == nil {
		t.Fatal("expected rollback restart to mount live original workspace")
	}
	if names, readErr := mountedFD.Readdirnames(-1); readErr != nil || !slices.Contains(names, "README.md") {
		t.Fatalf("mounted workspace FD is stale/unlinked: names=%v err=%v", names, readErr)
	}

	// Drop the event trigger and test Part 2: StartContainer succeeds on restored workspace,
	// then status update fails inside ensureSessionContainerRunning; rollbackRestore must
	// remove that started container BEFORE swapping workspace back.
	if _, err := store.db.Exec(`DROP TRIGGER fail_snap_ev;`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TEMP TRIGGER fail_running_status BEFORE UPDATE OF status ON sessions WHEN NEW.status='running' BEGIN SELECT RAISE(ABORT,'status-boom'); END;`); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.callLog = nil
	rt.onStart = nil
	rt.mu.Unlock()

	_, _, restoreErr2 := app.restoreSessionSnapshot(ctx, cfg, store, stateRoot, session, "snap1", false)
	if restoreErr2 == nil {
		t.Fatal("expected restore to fail when status update to running fails")
	}
	rt.mu.Lock()
	calls := slices.Clone(rt.callLog)
	rt.mu.Unlock()
	// Expected sequence: remove (pre-swap), start (restored), remove (rollback before swap-back), start (rollback attempt).
	removeCount := 0
	for _, c := range calls {
		if c == "remove:"+session.ContainerName {
			removeCount++
		}
	}
	if removeCount < 2 {
		t.Fatalf("expected rollbackRestore to remove newly started container before swapping workspace back, calls=%v", calls)
	}
	wsData2, err := os.ReadFile(filepath.Clean(filepath.Join(ws, "README.md")))
	if err != nil || string(wsData2) != "v2-current\n" {
		t.Fatalf("workspace README.md after post-start rollback = %q (err=%v), want v2-current\\n", string(wsData2), err)
	}
}

func TestBatch3SnapshotSaveRefusesActiveGitIndexLockAndPreservesRebaseState(t *testing.T) {
	rt := newInstanceTrackingFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	ws := session.RepoPath

	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// Plant .git/index.lock to simulate an active Git commit/index transaction.
	indexLock := filepath.Join(ws, ".git", "index.lock")
	if err := os.WriteFile(indexLock, []byte("locked\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, _, errStr := runCLI("snapshot", "save", session.Name, "locked-snap", "--json")
	if code != ExitConflict {
		t.Fatalf("snapshot save with active index.lock exited %d, want %d (stderr=%q)", code, ExitConflict, errStr)
	}
	if !strings.Contains(errStr, "index.lock") {
		t.Fatalf("expected index.lock conflict message, got %q", errStr)
	}
	if rt.currentState(session.ContainerName) != containerStateRunning {
		t.Fatalf("container must be unpaused back to running after refused snapshot save, got %q", rt.currentState(session.ContainerName))
	}
	if _, err := os.Lstat(indexLock); err != nil {
		t.Fatalf("refused snapshot save must not disturb .git/index.lock: %v", err)
	}

	// Remove index.lock and plant legitimate rebase + split-index state: capture must succeed.
	if err := os.Remove(indexLock); err != nil {
		t.Fatal(err)
	}
	rebaseDir := filepath.Join(ws, ".git", "rebase-merge")
	if err := os.MkdirAll(rebaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rebaseDir, "msgnum"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "sharedindex.deadbeef"), []byte("split"), 0o600); err != nil {
		t.Fatal(err)
	}

	saveCode, outStr, errStr := runCLI("snapshot", "save", session.Name, "rebase-ok", "--json")
	if saveCode != ExitSuccess {
		t.Fatalf("snapshot save with rebase/split-index state exited %d, want 0 (stderr=%q)", saveCode, errStr)
	}
	var saved snapshotJSONOutput
	if err := json.Unmarshal([]byte(outStr), &saved); err != nil {
		t.Fatalf("decode saved snapshot json %q: %v", outStr, err)
	}
	snapTree := filepath.Join(sessionDirForRecord(stateRoot, session), "snapshots", saved.ID, "tree")
	if _, err := os.Stat(filepath.Join(snapTree, ".git", "rebase-merge", "msgnum")); err != nil {
		t.Fatalf("expected rebase state preserved in snapshot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(snapTree, ".git", "sharedindex.deadbeef")); err != nil {
		t.Fatalf("expected split-index state preserved in snapshot: %v", err)
	}
}

func TestBatch3SnapshotRemoveRefusesArchivedSession(t *testing.T) {
	rt := newInstanceTrackingFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)

	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	saveCode, outStr, errStr := runCLI("snapshot", "save", session.Name, "keep-me", "--json")
	if saveCode != ExitSuccess {
		t.Fatalf("snapshot save failed: code=%d stderr=%q", saveCode, errStr)
	}
	var saved snapshotJSONOutput
	if err := json.Unmarshal([]byte(outStr), &saved); err != nil {
		t.Fatal(err)
	}

	if code, _, errStr := runCLI("rm", session.Name); code != ExitSuccess {
		t.Fatalf("work rm (archive) failed: code=%d stderr=%q", code, errStr)
	}

	rmCode, _, rmErr := runCLI("snapshot", "rm", session.Name, "keep-me", "--json")
	if rmCode != ExitPolicyRefused {
		t.Fatalf("snapshot rm on archived session exited %d, want %d (stderr=%q)", rmCode, ExitPolicyRefused, rmErr)
	}
	if !strings.Contains(rmErr, ErrCodePolicyRefused) {
		t.Fatalf("expected policy_refused error envelope, got %q", rmErr)
	}
	snapDir := filepath.Join(sessionDirForRecord(stateRoot, session), "snapshots", saved.ID)
	if _, err := os.Stat(snapDir); err != nil {
		t.Fatalf("expected archived session snapshot %s to remain intact: %v", snapDir, err)
	}
}

func TestBatch3AttachTransientInspectQuarantineManifestRestoreAndProgressJSON(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "ws-b3")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "good"))

	badRepo := initTestGitRepoAt(t, filepath.Join(wsRoot, "bad"))
	if err := os.WriteFile(filepath.Join(badRepo, ".gitignore"), []byte("escape\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(t.Context(), badRepo, "add", ".gitignore"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(t.Context(), badRepo, "commit", "-m", "ignore escape"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRepo, "work.toml"), []byte("copy_ignored = [\"escape\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, "outside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(badRepo, "escape")); err != nil {
		t.Fatal(err)
	}

	webRepo := initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))
	if err := os.WriteFile(filepath.Join(webRepo, "work.toml"), []byte("[hooks]\non_attach = [\"exit 42\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}
	if code, _, errStr := runCLI("trust", badRepo); code != ExitSuccess {
		t.Fatalf("trust bad failed: code=%d stderr=%q", code, errStr)
	}
	if code, _, errStr := runCLI("trust", webRepo); code != ExitSuccess {
		t.Fatalf("trust web failed: code=%d stderr=%q", code, errStr)
	}
	onCode, onOut, errStr := runCLI("on", "grp", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json")
	if onCode != ExitSuccess {
		t.Fatalf("on failed: code=%d stderr=%q", onCode, errStr)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}
	sessionDir := filepath.Dir(sess.WorkspacePath)

	// Part 1 (Daybreak P1-2): transient InspectState error must treat container liveness as unknown
	// and quarantine already-published "good" instead of deleting it!
	fakeDocker.inspectStateErr = errors.New("transient inspect failure")
	attCode, _, _ := runCLI("attach", "grp", "good", "bad", "--no-deps")
	fakeDocker.inspectStateErr = nil
	if attCode == ExitSuccess {
		t.Fatal("expected attach of good + bad to fail on bad symlink escape")
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	foundGoodQuarantine := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".failed-attach-good-") {
			foundGoodQuarantine = true
			break
		}
	}
	if !foundGoodQuarantine {
		t.Fatalf("expected published 'good' repo to be quarantined on transient InspectState failure, entries=%v", entries)
	}

	// Part 2 (Astra G + Astra H): failed attach to stopped session with failing on_attach hook
	// restores manifest/session.json to ["api"] AND emits valid NDJSON on stderr under --progress=json!
	if code, _, errStr := runCLI("stop", "grp"); code != ExitSuccess {
		t.Fatalf("stop failed: code=%d stderr=%q", code, errStr)
	}
	fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if strings.Contains(strings.Join(spec.Command, " "), "exit 42") {
			return ExitError{Code: 42, Err: errors.New("hook failed")}
		}
		return nil
	}

	att2Code, _, att2Stderr := runCLI("attach", "grp", "web", "--no-deps", "--progress=json", "--json")
	if att2Code != ExitPrepFailed {
		t.Fatalf("failed attach to stopped session exited %d, want %d (stderr=%q)", att2Code, ExitPrepFailed, att2Stderr)
	}

	// Verify manifest/session.json was restored to ["api"] (matching SQLite).
	manifestBytes, err := os.ReadFile(filepath.Clean(filepath.Join(sessionDir, "manifest", "session.json")))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		AttachedRepos []struct {
			Name string `json:"name"`
		} `json:"attached_repos"`
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("decode session manifest: %v", err)
	}
	var manifestNames []string
	for _, r := range manifest.AttachedRepos {
		manifestNames = append(manifestNames, r.Name)
	}
	if !slices.Equal(manifestNames, []string{"api"}) {
		t.Fatalf("manifest attached_repos after failed stopped-session attach = %v, want [api]", manifestNames)
	}

	// Verify EVERY non-empty line on stderr is valid JSON (strict NDJSON) and includes recovery path.
	foundQuarantineJSON := false
	for _, line := range strings.Split(strings.TrimSpace(att2Stderr), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("non-JSON line leaked into --progress=json stderr: %q (err=%v)", line, err)
		}
		if detail, ok := obj["detail"].(string); ok && strings.Contains(detail, ".failed-attach-web-") {
			foundQuarantineJSON = true
		}
	}
	if !foundQuarantineJSON {
		t.Fatalf("expected structured NDJSON progress event containing .failed-attach-web- recovery path, stderr=%q", att2Stderr)
	}
}

func TestBatch3OnDetachWithTrailingCommandRejectedInHumanAndJSONModes(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo"))

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if code, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}

	humanCode, humanErr := runCLI("on", "detached-human", "--workspace", repoDir, "-d", "--no-deps", "--", "false")
	if humanCode != ExitUsage {
		t.Fatalf("human `on -d -- false` exited %d, want %d (stderr=%q)", humanCode, ExitUsage, humanErr)
	}
	jsonCode, jsonErr := runCLI("on", "detached-json", "--workspace", repoDir, "-d", "--no-deps", "--json", "--", "false")
	if jsonCode != ExitUsage {
		t.Fatalf("json `on -d --json -- false` exited %d, want %d (stderr=%q)", jsonCode, ExitUsage, jsonErr)
	}
	if !strings.Contains(jsonErr, ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument JSON error envelope, got %q", jsonErr)
	}
	if len(fakeDocker.startedSpecs) != 0 || len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("expected zero containers started or commands run, starts=%d execs=%d", len(fakeDocker.startedSpecs), len(fakeDocker.execSpecs))
	}
}

func TestBatch3OnExistingBranchLoadsTargetBranchWorkTOML(t *testing.T) {
	ctx := t.Context()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo"))
	// Create branch "old" at commit with no work.toml.
	if _, err := runGit(ctx, repoDir, "branch", "old"); err != nil {
		t.Fatal(err)
	}
	// Create branch "old-cfg" with cpus = 1.
	if _, err := runGit(ctx, repoDir, "checkout", "-b", "old-cfg"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("[container]\ncpus = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "commit", "-m", "old-cfg work.toml"); err != nil {
		t.Fatal(err)
	}

	// Switch back to main and commit a failing on_create hook + cpus = 4.
	if _, err := runGit(ctx, repoDir, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("[container]\ncpus = 4\n[hooks]\non_create = [\"exit 42\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "commit", "-m", "main work.toml with hook"); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if strings.Contains(strings.Join(spec.Command, " "), "exit 42") {
			return ExitError{Code: 42, Err: errors.New("hook failed")}
		}
		return nil
	}

	runCLI := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if code, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}
	if code, errStr := runCLI("trust", repoDir); code != ExitSuccess {
		t.Fatalf("trust failed: code=%d stderr=%q", code, errStr)
	}

	// 1. --branch old has no work.toml: must NOT run main's failing on_create hook!
	codeOld, errOld := runCLI("on", "bybranch-old", "--workspace", repoDir, "--branch", "old", "--no-deps", "--detach", "--json")
	if codeOld != ExitSuccess {
		t.Fatalf("on --branch old failed: code=%d stderr=%q", codeOld, errOld)
	}

	// 2. --branch old-cfg has cpus = 1: must load old-cfg's work.toml (cpus = 1), not main's (cpus = 4 + hook)!
	codeCfg, errCfg := runCLI("on", "bybranch-cfg", "--workspace", repoDir, "--branch", "old-cfg", "--no-deps", "--detach", "--json")
	if codeCfg != ExitSuccess {
		t.Fatalf("on --branch old-cfg failed: code=%d stderr=%q", codeCfg, errCfg)
	}
	lastSpec := fakeDocker.startedSpecs[len(fakeDocker.startedSpecs)-1]
	if lastSpec.CPUs != 1 {
		t.Fatalf("on --branch old-cfg started container with CPUs=%d, want 1", lastSpec.CPUs)
	}

	// 3. Default (main) still executes main's on_create hook and fails with ExitPrepFailed (6).
	codeMain, errMain := runCLI("on", "on-main", "--workspace", repoDir, "--no-deps", "--detach", "--json")
	if codeMain != ExitPrepFailed {
		t.Fatalf("on main exited %d, want %d (stderr=%q)", codeMain, ExitPrepFailed, errMain)
	}
}

func TestBatch3ReadOnlyStateStoreRetriesWALCheckpointRace(t *testing.T) {
	ctx := t.Context()
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	s0, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := s0.close(); err != nil {
		t.Fatal(err)
	}

	// Open writer and commit a session while WAL stays uncheckpointed.
	w, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := w.createSession(ctx, projectRecord{
		Key:        "--k--",
		SourcePath: "/tmp/r",
		CreatedAt:  now,
		UpdatedAt:  now,
	}, sessionRecord{
		ID:                   "11111111-2222-4333-8444-555555555555",
		ProjectKey:           "--k--",
		SourcePath:           "/tmp/r",
		Name:                 "committed-in-wal",
		RepoPath:             "/tmp/ws",
		HomePath:             "/tmp/h",
		LogsPath:             "/tmp/l",
		ContainerProjectPath: "/dev/r",
		ContainerHome:        "/home/work",
		ContainerName:        "work-1111",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
		Image:                "img",
		Shell:                "/bin/bash",
		Branch:               "b",
		Status:               sessionStatusRunning,
		CreatedAt:            now,
		UpdatedAt:            now,
	}); err != nil {
		_ = w.close()
		t.Fatal(err)
	}

	// Simulate store.close() (WAL checkpoint + unlink) firing right between WAL copy and DB copy on attempt 1.
	snapDB := filepath.Join(t.TempDir(), "work.db")
	attempts := 0
	if err := copyStateDBForReadOnlySnapshot(stateDBPath(stateRoot), snapDB, func() {
		attempts++
		if attempts == 1 {
			_ = w.close()
		}
	}); err != nil {
		t.Fatalf("copyStateDBForReadOnlySnapshot failed: %v", err)
	}
	if attempts < 2 {
		t.Fatalf("expected retry on mid-snapshot WAL checkpoint/unlink, got attempts=%d", attempts)
	}

	ro, err := openStateDB(stateSQLiteSnapshotDSN(snapDB))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.close() }()

	var integrity string
	if err := ro.db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q (err=%v), want ok", integrity, err)
	}
	_, found, err := ro.findSessionByName(ctx, "committed-in-wal")
	if err != nil || !found {
		t.Fatalf("expected committed-in-wal session to survive WAL checkpoint race: found=%v err=%v", found, err)
	}
}

func TestBatch3RemoteExecResolvesLocalEnvAndRedactsVerboseLog(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))
	t.Setenv("LOCAL_TOKEN", "s3cr3t-local-value")
	_ = os.Unsetenv("UNSET_BATCH3_VAR")

	var gotArgs []string
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, _, _ io.Writer) error {
		gotArgs = slices.Clone(args)
		return nil
	})
	code := app.execute([]string{
		"--verbose", "exec", "s1", "--host", "devbox",
		"-e", "LOCAL_TOKEN",
		"-e", "UNSET_BATCH3_VAR",
		"-e", "EXPLICIT=yes",
		"--", "env",
	})
	if code != ExitSuccess {
		t.Fatalf("remote exec exited %d, want 0 (stderr=%q)", code, errOut.String())
	}

	wantArgs := prependClientProtocolArgs([]string{
		"exec", "s1",
		"--env", "LOCAL_TOKEN=s3cr3t-local-value",
		"--env", "EXPLICIT=yes",
		"--", "env",
	})
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("remoteArgs = %#v, want %#v", gotArgs, wantArgs)
	}
	if strings.Contains(errOut.String(), "s3cr3t-local-value") {
		t.Fatalf("verbose log leaked resolved secret env value: %q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "LOCAL_TOKEN=<redacted>") {
		t.Fatalf("expected redacted env key in verbose log, got %q", errOut.String())
	}
}

func TestBatch3ParsePorcelainZWorktreeRenameAndCopy(t *testing.T) {
	staged, unstaged, untracked, changed := parsePorcelainZ(
		" R renamed.txt\x00original_name.txt\x00 C copied.txt\x00source_name.txt\x00 M after.txt\x00",
	)
	if staged != 0 || unstaged != 3 || untracked != 0 {
		t.Fatalf("counts = (staged=%d unstaged=%d untracked=%d), want (0, 3, 0)", staged, unstaged, untracked)
	}
	want := []string{"after.txt", "copied.txt", "renamed.txt"}
	if !slices.Equal(changed, want) {
		t.Fatalf("changed = %#v, want %#v", changed, want)
	}
}

func TestBatch3ContainerfilePrecreatesCacheDirs(t *testing.T) {
	docsData, err := os.ReadFile(filepath.Join("..", "..", "docs", "images", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(embeddedDefaultContainerfile, docsData) {
		t.Fatal("embedded debian13-mise.Containerfile drifted from docs/images/debian13-mise.Containerfile")
	}
	content := string(embeddedDefaultContainerfile)
	for _, want := range []string{
		"/cache/mise",
		"/cache/pnpm/store",
		"/cache/uv",
		"/cache/npm",
		"/cache/go/pkg/mod",
		"/cache/go/build",
		"chown -R 1000:1000 /cache /home/work",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("debian13-mise.Containerfile missing %q", want)
		}
	}
}
