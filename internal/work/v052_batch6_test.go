package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestV052Batch6RemoteExecStatusFDAndWatchdogStdin verifies Item #16:
//   - Remote `work exec` forwards `--remote-json-errors` so local `--status-fd`
//     distinguishes pre-exec remote CLI errors from in-container command exits.
//   - Remote `work exec --lease/--kill-on-exit` (non-stdin, non-TTY) forwards
//     `--watchdog-stdin`, maintains a keepalive pipe closed on local cancellation,
//     and remote `--watchdog-stdin` reacts to stdin EOF by cancelling the container
//     exec, cleaning up tracked PIDs, and releasing the exec lease.
func TestV052Batch6RemoteExecStatusFDAndWatchdogStdin(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repoDir := filepath.Join(t.TempDir(), "demo-repo")
	initTestGitRepoAt(t, repoDir)

	remoteRT := newCtxAwareFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: remoteRT}

	runLocal := func(stdin io.Reader, remoteFn remoteRunnerFunc, args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		if stdin != nil {
			app.stdin = stdin
		}
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runLocal(nil, nil, "init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runLocal(nil, nil, "on", "remote-exec-sess", "--workspace", repoDir, "--detach", "--json"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}

	// In-process remote dispatch that executes a real remote App using the forwarded args.
	inProcessRemote := func(ctx context.Context, _ string, _ bool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		var outBuf, errBuf bytes.Buffer
		remoteApp := newTestAppWithFakes(&outBuf, &errBuf, runtimes, nil)
		remoteApp.stdin = stdin
		remoteCmd := remoteApp.buildRootCommand()
		remoteCmd.SetArgs(append([]string{"--config", configPath}, args...))
		executed, err := remoteCmd.ExecuteContextC(ctx)
		code := ExitSuccess
		if err != nil {
			jsonMode := CommandRequestedJSON(executed, args)
			code = WriteCLIError(&errBuf, err, jsonMode)
		}
		if stdout != nil && outBuf.Len() > 0 {
			_, _ = stdout.Write(outBuf.Bytes())
		}
		if stderr != nil && errBuf.Len() > 0 {
			_, _ = stderr.Write(errBuf.Bytes())
		}
		if code != ExitSuccess {
			return ExitError{Code: code, Err: fmt.Errorf("ssh exited with exit status %d", code)}
		}
		return nil
	}

	runStatusFD := func(remoteFn remoteRunnerFunc, extraArgs ...string) (int, execStatusMessage) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		fdArg := strconv.FormatUint(uint64(w.Fd()), 10)
		code, _, errStr := runLocal(nil, remoteFn, append([]string{"exec", "--status-fd", fdArg}, extraArgs...)...)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		var status execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(raw), &status); err != nil {
			t.Fatalf("invalid status-fd JSON %q: %v (stderr=%q)", string(raw), err, errStr)
		}
		return code, status
	}

	// 1. Pre-exec remote failure (missing session -> exit 3) must be classified as
	//    work_error with error_code=not_found (not misclassified as command exit 3).
	code, status := runStatusFD(inProcessRemote, "--host", "remote-box", "nonexistent-sess", "--", "true")
	if code != ExitNotFound {
		t.Fatalf("missing remote session exit code = %d, want %d", code, ExitNotFound)
	}
	if status.Kind != "work_error" || status.CommandExitCode != nil || status.WorkExitCode != ExitNotFound || status.ErrorCode != ErrCodeNotFound {
		t.Fatalf("unexpected pre-exec remote status payload: %+v", status)
	}

	// 2. Remote in-container command runs and exits 3 -> classified as command exit 3
	//    (not work_error), proving --remote-json-errors does not emit an envelope when
	//    the command actually ran.
	remoteRT.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 3, Err: errors.New("container command exited with status 3")}
	}
	code, status = runStatusFD(inProcessRemote, "--host", "remote-box", "remote-exec-sess", "--", "sh", "-c", "exit 3")
	remoteRT.execHook = nil
	if code != 3 {
		t.Fatalf("remote command exit 3 code = %d, want 3", code)
	}
	if status.Kind != "command" || status.CommandExitCode == nil || *status.CommandExitCode != 3 || status.WorkExitCode != 0 {
		t.Fatalf("unexpected remote command-exit status payload: %+v", status)
	}

	// 3. Local remote dispatch with --lease creates a keepalive pipe for stdin and
	//    closes it (EOF) as soon as the local context is canceled.
	localCtx, cancelLocal := context.WithCancel(context.Background())
	defer cancelLocal()
	stdinEOFSeen := make(chan bool, 1)
	var forwarded []string
	var dispatchOut, dispatchErr bytes.Buffer
	localApp := newTestAppWithFakes(&dispatchOut, &dispatchErr, runtimes, func(ctx context.Context, _ string, _ bool, args []string, stdin io.Reader, _, _ io.Writer) error {
		forwarded = slices.Clone(args)
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancelLocal()
		}()
		buf := make([]byte, 1)
		_, readErr := stdin.Read(buf)
		stdinEOFSeen <- errors.Is(readErr, io.EOF)
		return ctx.Err()
	})
	rootCmd := localApp.buildRootCommand()
	rootCmd.SetArgs([]string{"--config", configPath, "exec", "--host", "remote-box", "--lease", "ci-bot", "remote-exec-sess", "--", "sleep", "60"})
	_ = rootCmd.ExecuteContext(localCtx)
	if !slices.Contains(forwarded, "--watchdog-stdin") || !slices.Contains(forwarded, "--remote-json-errors") {
		t.Fatalf("expected --watchdog-stdin and --remote-json-errors in forwarded args, got %v", forwarded)
	}
	select {
	case gotEOF := <-stdinEOFSeen:
		if !gotEOF {
			t.Fatal("expected keepalive pipe to deliver EOF on local context cancellation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for keepalive pipe EOF")
	}

	// 4. Remote --watchdog-stdin reacts to stdin EOF (SSH drop) by closing the container
	//    watchdog pipe, canceling rt.Exec, cleaning up the tracked PID, and releasing the lease.
	sshDropR, sshDropW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sshDropR.Close() }()

	execStarted := make(chan struct{})
	containerWatchdogEOF := make(chan bool, 1)
	cleanupCalled := make(chan bool, 1)

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.resolveSession(context.Background(), "remote-exec-sess")
	if err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	_ = store.close()
	execPIDsDir := sessionExecPIDsDir(stateRoot, sess)

	remoteRT.execHook = func(ctx context.Context, spec containerExecSpec, stdin io.Reader, _, _ io.Writer) error {
		if len(spec.Command) == 3 && strings.HasPrefix(spec.Command[2], "kill -TERM") {
			cleanupCalled <- true
			return nil
		}
		// Simulate container writing its PID file under /run/work-exec/<execID>.pid.
		if len(spec.Command) >= 5 && strings.Contains(spec.Command[2], "exec 3<&0") {
			pidFile := filepath.Join(execPIDsDir, filepath.Base(spec.Command[4]))
			_ = os.WriteFile(pidFile, []byte("42424\n"), 0o600)
		}
		close(execStarted)
		if stdin != nil {
			buf := make([]byte, 1)
			_, rerr := stdin.Read(buf)
			containerWatchdogEOF <- errors.Is(rerr, io.EOF)
		}
		<-ctx.Done()
		return ctx.Err()
	}

	execDone := make(chan int, 1)
	go func() {
		rc, _, _ := runLocal(sshDropR, nil, "exec", "--lease", "ci-bot", "--watchdog-stdin", "remote-exec-sess", "--", "sleep", "60")
		execDone <- rc
	}()

	select {
	case <-execStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for remote exec to start")
	}

	// Simulate SSH transport drop by closing the remote stdin pipe write end.
	if err := sshDropW.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case gotEOF := <-containerWatchdogEOF:
		if !gotEOF {
			t.Fatal("expected container watchdog stdin to receive EOF on SSH drop")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for container watchdog pipe EOF")
	}
	select {
	case <-cleanupCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for container process-group cleanup after SSH drop")
	}
	select {
	case <-execDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for remote exec to exit after SSH drop")
	}

	// Confirm the lease was released so a new --lease succeeds immediately.
	remoteRT.execHook = nil
	if rc, _, errStr := runLocal(nil, nil, "exec", "--lease", "next-owner", "remote-exec-sess", "--", "true"); rc != ExitSuccess {
		t.Fatalf("follow-up --lease after SSH drop failed (%d): %s", rc, errStr)
	}
}

// TestV052Batch6PruneSkipsBusySessionAndReloadsUnderLock verifies Item #17:
// `work prune` acquires `.session.lock` non-blockingly, skips busy sessions,
// reloads from SQLite under lock, rechecks staleness, and deletes stale rows
// cleanly under `.sessions.lock`.
func TestV052Batch6PruneSkipsBusySessionAndReloadsUnderLock(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repoDir := filepath.Join(t.TempDir(), "demo-repo")
	initTestGitRepoAt(t, repoDir)

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	runCLI := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}
	for _, name := range []string{"busy-stale", "idle-stale"} {
		if code, _, errStr := runCLI("on", name, "--workspace", repoDir, "--detach", "--json"); code != ExitSuccess {
			t.Fatalf("on %s failed (%d): %s", name, code, errStr)
		}
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	busySess, err := store.resolveSession(context.Background(), "busy-stale")
	if err != nil {
		t.Fatal(err)
	}
	idleSess, err := store.resolveSession(context.Background(), "idle-stale")
	if err != nil {
		t.Fatal(err)
	}

	// Make both sessions look stale (missing workspace directory on disk).
	if err := os.RemoveAll(busySess.RepoPath); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(idleSess.RepoPath); err != nil {
		t.Fatal(err)
	}

	// Hold .session.lock on busy-stale while pruning.
	unlockBusy, err := acquireSessionLockIfDirExists(stateRoot, busySess)
	if err != nil {
		t.Fatal(err)
	}

	code, outStr, errStr := runCLI("prune", "--json")
	if code != ExitSuccess {
		unlockBusy()
		t.Fatalf("prune failed (%d): %s", code, errStr)
	}

	var report pruneJSONOutput
	if err := json.Unmarshal([]byte(outStr), &report); err != nil {
		unlockBusy()
		t.Fatalf("decode prune report %q: %v", outStr, err)
	}
	if len(report.Items) != 1 || report.Items[0].ID != idleSess.ID || !report.Items[0].Pruned {
		unlockBusy()
		t.Fatalf("expected only idle-stale (%s) pruned, got %+v", idleSess.ID, report.Items)
	}

	// Verify busy-stale still exists in SQLite and on disk, while idle-stale is gone.
	if _, err := store.getSession(context.Background(), busySess.ID); err != nil {
		unlockBusy()
		t.Fatalf("expected locked busy-stale to survive prune, got %v", err)
	}
	if _, err := store.getSession(context.Background(), idleSess.ID); !errors.Is(err, errSessionNotFound) {
		unlockBusy()
		t.Fatalf("expected idle-stale deleted from SQLite, got %v", err)
	}

	// Restore busy-stale workspace before releasing its lock to verify prune reloads
	// and rechecks staleness under lock rather than pruning stale snapshots.
	if err := os.MkdirAll(busySess.RepoPath, 0o700); err != nil {
		unlockBusy()
		t.Fatal(err)
	}
	unlockBusy()

	code, outStr, errStr = runCLI("prune", "--json")
	if code != ExitSuccess {
		t.Fatalf("second prune failed (%d): %s", code, errStr)
	}
	var secondReport pruneJSONOutput
	if err := json.Unmarshal([]byte(outStr), &secondReport); err != nil {
		t.Fatalf("decode second prune report %q: %v", outStr, err)
	}
	if len(secondReport.Items) != 0 {
		t.Fatalf("expected restored busy-stale not to be pruned, got %+v", secondReport.Items)
	}
	if _, err := store.getSession(context.Background(), busySess.ID); err != nil {
		t.Fatalf("expected restored busy-stale to remain in SQLite, got %v", err)
	}
}

// TestV052Batch6LinuxSSHRelayShortPathAndPerExecGitSign verifies Item #18:
//   - Linux SSH relay socket paths stay strictly under 100 bytes via
//     <stateRoot>/run/<shortID> with /tmp/work-ssh-<uid>/<shortID> fallback.
//   - dockerRunArgs omits the dangling static SSH_AUTH_SOCK=/run/work-ssh/agent.sock.
//   - Per-exec Linux GIT_CONFIG_PARAMETERS disables signing only when relay is absent.
func TestV052Batch6LinuxSSHRelayShortPathAndPerExecGitSign(t *testing.T) {
	sess := sessionRecord{ID: "12345678-90ab-cdef-1234-567890abcdef"}

	shortDir := sessionSSHRelayDirWithTemp("/var/state/work", sess, "/tmp", 1000)
	wantShort := filepath.Join("/var/state/work", "run", "1234567890ab")
	if shortDir != wantShort {
		t.Fatalf("short stateRoot relay dir = %q, want %q", shortDir, wantShort)
	}
	if sockLen := len(filepath.Join(shortDir, sampleSSHRelaySocketName)); sockLen >= maxSSHRelaySocketPathLen {
		t.Fatalf("short socket path len = %d, want < %d", sockLen, maxSSHRelaySocketPathLen)
	}

	// Long stateRoot (> 80 bytes) must fall back to <tempDir>/work-ssh-<uid>/<shortID>.
	longStateRoot := "/home/very-long-username-for-testing/.local/state/work/nested/deeply/directory/path"
	fallbackDir := sessionSSHRelayDirWithTemp(longStateRoot, sess, "/tmp", 1000)
	wantFallback := filepath.Join("/tmp", "work-ssh-1000", "1234567890ab")
	if fallbackDir != wantFallback {
		t.Fatalf("long stateRoot fallback dir = %q, want %q", fallbackDir, wantFallback)
	}
	if sockLen := len(filepath.Join(fallbackDir, sampleSSHRelaySocketName)); sockLen >= maxSSHRelaySocketPathLen {
		t.Fatalf("fallback socket path len = %d, want < %d", sockLen, maxSSHRelaySocketPathLen)
	}

	// When both stateRoot and tempDir are too long, fall back directly to /tmp/work-ssh-<uid>/<shortID>.
	longTempDir := "/var/folders/very-long-temporary-directory-prefix-exceeding-limit/T/nested/dir"
	hardFallback := sessionSSHRelayDirWithTemp(longStateRoot, sess, longTempDir, 1000)
	if hardFallback != wantFallback {
		t.Fatalf("long tempDir fallback dir = %q, want %q", hardFallback, wantFallback)
	}
	if sockLen := len(filepath.Join(hardFallback, sampleSSHRelaySocketName)); sockLen >= maxSSHRelaySocketPathLen {
		t.Fatalf("hard fallback socket path len = %d, want < %d", sockLen, maxSSHRelaySocketPathLen)
	}

	// dockerRunArgs must mount SSHRelayDir without injecting dangling static SSH_AUTH_SOCK.
	args := dockerRunArgs(containerStartSpec{
		Name:        "work-ssh-test",
		Image:       "work-base:debian13-mise",
		SSH:         true,
		SSHRelayDir: fallbackDir,
	}, "linux", "/tmp/host-agent.sock")
	if !containsFlagPair(args, "-v", fallbackDir+":"+containerSSHRelayDir) {
		t.Fatalf("expected SSHRelayDir mount in dockerRunArgs: %v", args)
	}
	for _, entry := range args {
		if strings.HasPrefix(entry, "SSH_AUTH_SOCK=") {
			t.Fatalf("dockerRunArgs must not inject static SSH_AUTH_SOCK when SSHRelayDir is set: %v", args)
		}
	}

	// Per-exec Linux GIT_CONFIG_PARAMETERS toggling based on relay availability.
	noRelayEnv := appendExecSSHEnvForOS("linux", runtimeDocker, true, nil, "")
	if !slices.Contains(noRelayEnv, "GIT_CONFIG_PARAMETERS="+linuxUnsignedGitConfigParameters) {
		t.Fatalf("expected unsigned commit override when Linux relay is absent, got %v", noRelayEnv)
	}
	withRelayEnv := appendExecSSHEnvForOS("linux", runtimeDocker, true, nil, "/run/work-ssh/agent-deadbeef.sock")
	if !slices.Contains(withRelayEnv, "SSH_AUTH_SOCK=/run/work-ssh/agent-deadbeef.sock") {
		t.Fatalf("expected active SSH_AUTH_SOCK in exec env, got %v", withRelayEnv)
	}
	if !slices.Contains(withRelayEnv, "GIT_CONFIG_PARAMETERS=") {
		t.Fatalf("expected empty GIT_CONFIG_PARAMETERS when Linux relay is active, got %v", withRelayEnv)
	}
	userOverride := appendExecSSHEnvForOS("linux", runtimeDocker, true, []string{"GIT_CONFIG_PARAMETERS='user.name=Custom'"}, "")
	if !slices.Contains(userOverride, "GIT_CONFIG_PARAMETERS='user.name=Custom'") || slices.Contains(userOverride, "GIT_CONFIG_PARAMETERS="+linuxUnsignedGitConfigParameters) {
		t.Fatalf("must preserve explicit user GIT_CONFIG_PARAMETERS, got %v", userOverride)
	}
	darwinEnv := appendExecSSHEnvForOS("darwin", runtimeDocker, true, nil, "")
	for _, entry := range darwinEnv {
		if strings.HasPrefix(entry, "GIT_CONFIG_PARAMETERS=") {
			t.Fatalf("darwin must not inject Linux GIT_CONFIG_PARAMETERS, got %v", darwinEnv)
		}
	}
}

// TestV052Batch6ControlWatcherHeartbeatSweepAndStaleMarker verifies Item #19:
//   - Dead-PID `*.alive` markers are swept on startup while live-PID markers stay.
//   - Active watcher refreshes its `.alive` marker mtime via os.Chtimes.
//   - `/run/work/work-attach` ignores `.alive` markers older than 10 seconds.
func TestV052Batch6ControlWatcherHeartbeatSweepAndStaleMarker(t *testing.T) {
	controlDir := filepath.Join(t.TempDir(), "control")
	reqDir := filepath.Join(controlDir, controlRequestsDirName)
	respDir := filepath.Join(controlDir, controlResponsesDirName)
	watchersDir := filepath.Join(controlDir, controlWatchersDirName)
	for _, d := range []string{reqDir, respDir, watchersDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Obtain a guaranteed-dead PID by spawning and waiting on `true`/`sh -c exit 0`.
	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	deadProc, err := os.StartProcess(shBin, []string{"sh", "-c", "exit 0"}, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadPID := deadProc.Pid
	if _, err := deadProc.Wait(); err != nil {
		t.Fatal(err)
	}

	deadMarker := filepath.Join(watchersDir, "dead.alive")
	liveMarker := filepath.Join(watchersDir, "live.alive")
	if err := os.WriteFile(deadMarker, []byte(strconv.Itoa(deadPID)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveMarker, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sweepDeadControlWatcherMarkers(watchersDir)
	if _, err := os.Stat(deadMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected dead-PID marker removed, stat err = %v", err)
	}
	if _, err := os.Stat(liveMarker); err != nil {
		t.Fatalf("expected live-PID marker preserved, stat err = %v", err)
	}

	// Test /run/work/work-attach rejecting a stale (>10s old) .alive marker fast.
	manifestDir := filepath.Join(t.TempDir(), "manifest")
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeControlAttachHelper(manifestDir, true); err != nil {
		t.Fatal(err)
	}
	helperPath := filepath.Join(manifestDir, controlAttachHelperFileName)

	staleTime := time.Now().Add(-20 * time.Second)
	if err := os.Chtimes(liveMarker, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, stderr, runErr := runWorkAttachHelper(context.Background(), helperPath, controlDir, "demo-repo")
	elapsed := time.Since(start)
	if runErr == nil {
		t.Fatal("expected work-attach to fail when only stale (>10s) .alive marker exists")
	}
	if !strings.Contains(stderr, "no active host watcher") {
		t.Fatalf("expected inactive watcher error for stale marker, got stderr=%q", stderr)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected stale marker rejection to fail fast, took %v", elapsed)
	}

	// Verify heartbeat loop refreshes a backdated marker's mtime via os.Root.Chtimes.
	watchersRoot, err := openRealDirRoot(watchersDir, "watchers")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &controlSpoolWatcher{
		watchersRoot:      watchersRoot,
		watcherMarkerName: filepath.Base(liveMarker),
		watcherMarkerPath: liveMarker,
		pollInterval:      50 * time.Millisecond,
		heartbeatInterval: 50 * time.Millisecond,
		cancel:            cancel,
		done:              make(chan struct{}),
	}
	go w.loop(ctx)

	deadline := time.Now().Add(2 * time.Second)
	refreshed := false
	for time.Now().Before(deadline) {
		info, statErr := os.Stat(liveMarker)
		if statErr == nil && time.Since(info.ModTime()) < 2*time.Second {
			refreshed = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	w.Stop()
	if !refreshed {
		t.Fatal("expected watcher heartbeat loop to refresh .alive marker mtime via os.Chtimes")
	}
}

// TestV052Batch6NoRestartStoppedContainerMountRecreateAndPendingPrep verifies Item #20:
//   - `work attach --no-restart` validates mounts on stopped containers and fails closed
//     if mounts are missing or the runtime is unavailable.
//   - `work attach` on a stopped container persists `PendingPrep = true` for repos with
//     deferred attach hooks/deps.
//   - `ensureSessionContainerRunning` recreates a stopped container missing required
//     `.git` mounts, completes `PendingPrep` hooks/deps once, and clears `PendingPrep`.
func TestV052Batch6NoRestartStoppedContainerMountRecreateAndPendingPrep(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsDir := filepath.Join(t.TempDir(), "ws")
	repoA := filepath.Join(wsDir, "repo-a")
	repoB := filepath.Join(wsDir, "repo-b")
	initTestGitRepoAt(t, repoA)

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	runCLI := func(args ...string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if code, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}
	if code, errStr := runCLI("on", "stopped-attach-sess", "--workspace", wsDir, "--repos", "repo-a", "--detach", "--json"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}
	if code, errStr := runCLI("stop", "stopped-attach-sess"); code != ExitSuccess {
		t.Fatalf("stop failed (%d): %s", code, errStr)
	}

	// Create repo-b AFTER the container was created so repo-b/.git is NOT pre-mounted
	// in the stopped container. Add an on_attach hook to verify PendingPrep deferral.
	initTestGitRepoAt(t, repoB)
	hookCmd := "echo repo-b-attach-hook-ran"
	if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = ["+strconv.Quote(hookCmd)+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, errStr := runCLI("trust", repoB); code != ExitSuccess {
		t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	// 1. --no-restart on stopped container missing repo-b's .git mount must fail closed (exit 7).
	code, errStr := runCLI("attach", "stopped-attach-sess", "repo-b", "--no-restart", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("attach --no-restart on stopped container exit = %d, want %d (stderr=%s)", code, ExitPolicyRefused, errStr)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(errStr)), &env); err != nil {
		t.Fatalf("expected JSON ErrorEnvelope, got %q: %v", errStr, err)
	}
	if env.Error.Code != ErrCodeRestartRequired {
		t.Fatalf("error code = %q, want %q", env.Error.Code, ErrCodeRestartRequired)
	}
	sessAfterRefusal, err := store.resolveSession(context.Background(), "stopped-attach-sess")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessAfterRefusal.AttachedRepos) != 1 {
		t.Fatalf("expected zero repo mutation after --no-restart refusal, got %+v", sessAfterRefusal.AttachedRepos)
	}

	// 2. --no-restart when runtime is unavailable must fail closed (exit 5).
	fakeDocker.availableErr = errors.New("docker daemon offline")
	code, errStr = runCLI("attach", "stopped-attach-sess", "repo-b", "--no-restart")
	fakeDocker.availableErr = nil
	if code != ExitRuntimeUnavailable {
		t.Fatalf("attach --no-restart with unavailable runtime exit = %d, want %d (stderr=%s)", code, ExitRuntimeUnavailable, errStr)
	}

	// 3. Normal attach (without --no-restart) while runtime is unavailable attaches repo-b
	//    on the host, leaves the stopped container un-recreated, marks PendingPrep=true,
	//    and defers repo-b's on_attach hook until the next container start.
	execCountBefore := len(fakeDocker.execSpecs)
	fakeDocker.availableErr = errors.New("docker daemon temporarily offline")
	code, errStr = runCLI("attach", "stopped-attach-sess", "repo-b", "--no-deps")
	fakeDocker.availableErr = nil
	if code != ExitSuccess {
		t.Fatalf("offline attach on stopped container failed (%d): %s", code, errStr)
	}
	if len(fakeDocker.execSpecs) != execCountBefore {
		t.Fatalf("expected on_attach hook deferred while container is stopped, got %d new execs", len(fakeDocker.execSpecs)-execCountBefore)
	}
	sessPending, err := store.resolveSession(context.Background(), "stopped-attach-sess")
	if err != nil {
		t.Fatal(err)
	}
	var foundPending bool
	for _, r := range sessPending.AttachedRepos {
		if r.Name == "repo-b" {
			foundPending = r.PendingPrep
		}
	}
	if !foundPending {
		t.Fatalf("expected PendingPrep=true on repo-b after stopped attach, got %+v", sessPending.AttachedRepos)
	}

	// 4. Next start (work exec) detects missing .git mount on stopped container,
	//    removes & recreates container, runs deferred on_attach hook, and clears PendingPrep.
	startsBefore := len(fakeDocker.startedSpecs)
	removesBefore := len(fakeDocker.removed)
	if code, errStr := runCLI("exec", "stopped-attach-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("exec starting stopped session failed (%d): %s", code, errStr)
	}
	if len(fakeDocker.removed) != removesBefore+1 || len(fakeDocker.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected stopped container with missing mount to be removed and recreated (removed=%d->%d, started=%d->%d)",
			removesBefore, len(fakeDocker.removed), startsBefore, len(fakeDocker.startedSpecs))
	}

	countAttachHookExecs := func() int {
		n := 0
		for _, spec := range fakeDocker.execSpecs {
			if strings.Contains(strings.Join(spec.Command, " "), hookCmd) {
				n++
			}
		}
		return n
	}
	if got := countAttachHookExecs(); got != 1 {
		t.Fatalf("expected deferred on_attach hook to run exactly once on start, ran %d times", got)
	}

	sessCleared, err := store.resolveSession(context.Background(), "stopped-attach-sess")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sessCleared.AttachedRepos {
		if r.PendingPrep {
			t.Fatalf("expected PendingPrep cleared after start, got %+v", sessCleared.AttachedRepos)
		}
	}

	// 5. Subsequent exec must NOT re-run the completed on_attach hook.
	if code, errStr := runCLI("exec", "stopped-attach-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("second exec failed (%d): %s", code, errStr)
	}
	if got := countAttachHookExecs(); got != 1 {
		t.Fatalf("expected on_attach hook not to re-run, ran %d times", got)
	}
}

// TestV052Batch6CancelledCtxRollbackRemovesNewlyCreatedBranchOnly verifies Item #21:
// rollback runs under fresh bounded context.WithoutCancel(ctx) and removes newly
// created branches if still at BaseCommit while preserving pre-existing or advanced branches.
func TestV052Batch6CancelledCtxRollbackRemovesNewlyCreatedBranchOnly(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "src-repo")
	initTestGitRepoAt(t, repoDir)

	// Create a pre-existing branch and an unmerged base branch.
	if _, err := runGit(ctx, repoDir, "branch", "existing-br"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "checkout", "-b", "unmerged-base"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "unmerged.txt"), []byte("branch commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "add", "unmerged.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "commit", "-m", "unmerged base commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "checkout", "-"); err != nil {
		t.Fatal(err)
	}

	wtRoot := t.TempDir()
	newUnmodified, err := createLinkedWorktree(ctx, "repo", repoDir, filepath.Join(wtRoot, "wt-new"), "work/new-unmodified", "unmerged-base")
	if err != nil {
		t.Fatal(err)
	}
	if newUnmodified.BranchCreated == nil || !*newUnmodified.BranchCreated {
		t.Fatal("expected BranchCreated=true for newly created branch")
	}

	existingAttached, err := createLinkedWorktree(ctx, "repo", repoDir, filepath.Join(wtRoot, "wt-existing"), "existing-br", "")
	if err != nil {
		t.Fatal(err)
	}
	if existingAttached.BranchCreated == nil || *existingAttached.BranchCreated {
		t.Fatal("expected BranchCreated=false for pre-existing branch")
	}

	newCommitted, err := createLinkedWorktree(ctx, "repo", repoDir, filepath.Join(wtRoot, "wt-committed"), "work/new-committed", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newCommitted.WorktreePath, "extra.txt"), []byte("saved work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, newCommitted.WorktreePath, "add", "extra.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, newCommitted.WorktreePath, "commit", "-m", "advance branch"); err != nil {
		t.Fatal(err)
	}

	// Pass an ALREADY-CANCELED parent context to verify rollback runs under WithoutCancel.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	sess := sessionRecord{IsolationMode: isolationWorktree}

	rollbackAttachedRepo(canceledCtx, sess, newUnmodified)
	rollbackAttachedRepo(canceledCtx, sess, existingAttached)
	rollbackAttachedRepo(canceledCtx, sess, newCommitted)

	for _, wt := range []string{newUnmodified.WorktreePath, existingAttached.WorktreePath, newCommitted.WorktreePath} {
		if _, statErr := os.Stat(wt); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected rolled-back worktree %s removed under canceled ctx, stat err = %v", wt, statErr)
		}
	}
	if gitBranchExists(ctx, repoDir, "work/new-unmodified") {
		t.Fatal("expected newly created unmodified branch (even from unmerged base) to be deleted on rollback")
	}
	if !gitBranchExists(ctx, repoDir, "existing-br") {
		t.Fatal("expected pre-existing branch to be preserved on rollback")
	}
	if !gitBranchExists(ctx, repoDir, "work/new-committed") {
		t.Fatal("expected newly created branch with commits past BaseCommit to be preserved on rollback")
	}
}

// TestV052Batch6RemoteJSONTransportExit255AndStderrBuffering verifies Item #22:
//   - Remote `--json` (without `--progress=json`) on non-exec commands buffers stderr,
//     suppresses SSH warning noise, and translates SSH exit 255 to ExitRuntimeUnavailable
//     (5, ErrCodeTransportError) with a single strictly valid JSON ErrorEnvelope.
//   - Remote `--json --progress=json` streams progress stderr without buffering while
//     still translating SSH exit 255 to exit 5.
func TestV052Batch6RemoteJSONTransportExit255AndStderrBuffering(t *testing.T) {
	if !shouldBufferRemoteStderr([]string{"list", "--json"}) {
		t.Fatal("expected list --json to buffer remote stderr")
	}
	if shouldBufferRemoteStderr([]string{"on", "s1", "--json", "--progress=json"}) {
		t.Fatal("expected --progress=json not to buffer remote stderr")
	}
	if shouldBufferRemoteStderr([]string{"exec", "s1", "--", "cmd", "--json"}) {
		t.Fatal("expected remote exec not to buffer remote stderr")
	}

	// 1. Non-exec --json SSH exit 255 -> exit 5 + single valid JSON ErrorEnvelope.
	var out, errOut bytes.Buffer
	app255 := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Warning: Permanently added 'remote-box' to the list of known hosts.\nssh: connect to host remote-box port 22: Operation timed out\n")
		return ExitError{Code: 255, Err: errors.New("ssh exited with exit status 255")}
	})
	code := app255.execute([]string{"status", "sess-1", "--host", "remote-box", "--json"})
	if code != ExitRuntimeUnavailable {
		t.Fatalf("SSH 255 exit code = %d, want %d", code, ExitRuntimeUnavailable)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(errOut.String())), &env); err != nil {
		t.Fatalf("expected strictly valid single JSON ErrorEnvelope, got %q: %v", errOut.String(), err)
	}
	if env.Error.Code != ErrCodeTransportError || env.Error.ExitCode != ExitRuntimeUnavailable {
		t.Fatalf("unexpected transport ErrorEnvelope: %+v", env)
	}
	if !strings.Contains(env.Error.Message, "Operation timed out") {
		t.Fatalf("expected SSH diagnostic in message, got %q", env.Error.Message)
	}

	// 2. Non-exec --json with SSH warning banner + remote JSON ErrorEnvelope -> only clean JSON on stderr.
	out.Reset()
	errOut.Reset()
	appBanner := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Warning: Permanently added 'remote-box'.\n")
		_, _ = io.WriteString(stderr, `{"error":{"code":"not_found","exit_code":3,"message":"session \"missing\" not found"}}`+"\n")
		return ExitError{Code: ExitNotFound, Err: errors.New("ssh exited with exit status 3")}
	})
	code = appBanner.execute([]string{"status", "missing", "--host", "remote-box", "--json"})
	if code != ExitNotFound {
		t.Fatalf("banner+envelope exit code = %d, want %d", code, ExitNotFound)
	}
	var bannerEnv ErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(errOut.String())), &bannerEnv); err != nil {
		t.Fatalf("expected clean single JSON ErrorEnvelope without leaked SSH banner, got %q: %v", errOut.String(), err)
	}
	if bannerEnv.Error.Code != ErrCodeNotFound || bannerEnv.Error.ExitCode != ExitNotFound {
		t.Fatalf("unexpected ErrorEnvelope: %+v", bannerEnv)
	}

	// 3. Non-exec --json --progress=json streams progress lines live and still maps SSH 255 -> exit 5.
	out.Reset()
	errOut.Reset()
	progressLine := `{"phase":"image_check","status":"started","message":"work-base"}` + "\n"
	sawLiveStream := false
	appProgress := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, progressLine)
		sawLiveStream = strings.Contains(errOut.String(), progressLine)
		return ExitError{Code: 255, Err: errors.New("ssh exited with exit status 255")}
	})
	code = appProgress.execute([]string{"on", "p-sess", "--host", "remote-box", "--detach", "--json", "--progress=json"})
	if code != ExitRuntimeUnavailable {
		t.Fatalf("progress+SSH 255 exit code = %d, want %d", code, ExitRuntimeUnavailable)
	}
	if !sawLiveStream {
		t.Fatal("expected --progress=json stderr to stream live without buffering")
	}
}

// TestV052Batch6RemovingStatusGuardLeaseTimeoutAndEOFWatchdogGrandchild verifies Item #23:
//   - `exec` and `resume` reload session under `.session.lock` and reject `"removing"` status.
//   - `checkNoLiveTrackedExecPIDs` and `work kill` preserve PID files on timeout/runtime error
//     and delete them only on clean non-zero `kill -0` exit (code 1).
//   - Real-process EOF watchdog test proves a `TERM`-ignoring grandchild is killed by `$wd`
//     when stdin EOF triggers cleanup even after the direct child exits on `TERM`.
func TestV052Batch6RemovingStatusGuardLeaseTimeoutAndEOFWatchdogGrandchild(t *testing.T) {
	// Part A: "removing" status guard on exec and resume.
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	runCLI := func(args ...string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	if err := store.updateSessionStatus(context.Background(), session.ID, sessionStatusRemoving, time.Now()); err != nil {
		t.Fatal(err)
	}
	callsBefore := len(rt.recordedCalls())
	if code, errStr := runCLI("exec", session.ID, "--", "true"); code != ExitNotFound {
		t.Fatalf("exec on removing session exit = %d, want %d (stderr=%s)", code, ExitNotFound, errStr)
	}
	if code, errStr := runCLI("resume", session.ID); code != ExitNotFound {
		t.Fatalf("resume on removing session exit = %d, want %d (stderr=%s)", code, ExitNotFound, errStr)
	}
	if len(rt.recordedCalls()) != callsBefore {
		t.Fatalf("expected zero runtime exec calls for removing session, got %d", len(rt.recordedCalls())-callsBefore)
	}

	// Restore running status for Part B.
	if err := store.updateSessionStatus(context.Background(), session.ID, sessionStatusRunning, time.Now()); err != nil {
		t.Fatal(err)
	}

	// Part B: checkNoLiveTrackedExecPIDs & work kill preserve PID files on timeout/runtime error.
	execPIDsDir := sessionExecPIDsDir(stateRoot, session)
	if err := os.MkdirAll(execPIDsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(execPIDsDir, "exec-timeout-1.pid")
	if err := os.WriteFile(pidFile, []byte("55555\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Timeout (context.DeadlineExceeded) must NOT delete PID file.
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return context.DeadlineExceeded
	}
	if checkErr := checkNoLiveTrackedExecPIDs(context.Background(), rt, session.ContainerName, execPIDsDir, session.Name); ExitCodeForError(checkErr) != ExitRuntimeUnavailable {
		t.Fatalf("checkNoLiveTrackedExecPIDs on timeout = %v (code=%d), want ExitRuntimeUnavailable", checkErr, ExitCodeForError(checkErr))
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("PID file must be preserved on timeout, stat err = %v", err)
	}

	// 2. Runtime daemon error (ExitError{Code: 125}) must NOT delete PID file in work kill either.
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 125, Err: errors.New("docker daemon error")}
	}
	if code, errStr := runCLI("kill", session.ID); code != ExitRuntimeUnavailable {
		t.Fatalf("work kill on daemon error exit = %d, want %d (stderr=%s)", code, ExitRuntimeUnavailable, errStr)
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("PID file must be preserved on work kill runtime error, stat err = %v", err)
	}

	// 3. Clean process-absent exit (ExitError{Code: 1}) removes the stale PID file cleanly.
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 1, Err: errors.New("kill -0 exited 1")}
	}
	if checkErr := checkNoLiveTrackedExecPIDs(context.Background(), rt, session.ContainerName, execPIDsDir, session.Name); checkErr != nil {
		t.Fatalf("checkNoLiveTrackedExecPIDs on clean exit 1 failed: %v", checkErr)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale PID file removed on clean exit 1, stat err = %v", err)
	}
	rt.execHook = nil

	// Part C: Real-process EOF watchdog test proving a TERM-ignoring grandchild is killed.
	verifyEOFWatchdogKillsTermIgnoringGrandchild(t)
}

func verifyEOFWatchdogKillsTermIgnoringGrandchild(t *testing.T) {
	t.Helper()

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "exec-real.pid")
	eofFlag := pidFile + ".eof"
	gcPIDFile := filepath.Join(tmpDir, "grandchild.pid")

	// Build a real setsid shim if the host OS (e.g., macOS) does not ship `setsid` in PATH.
	pathEnv := os.Getenv("PATH")
	if _, lookErr := exec.LookPath("setsid"); lookErr != nil {
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var shimBody string
		if perlPath, pErr := exec.LookPath("perl"); pErr == nil {
			shimBody = fmt.Sprintf("#!/bin/sh\nexec %s -MPOSIX -e 'POSIX::setsid(); exec @ARGV' -- \"$@\"\n", shellQuote(perlPath))
		} else if pyPath, pyErr := exec.LookPath("python3"); pyErr == nil {
			shimBody = fmt.Sprintf("#!/bin/sh\nexec %s -c 'import os,sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])' \"$@\"\n", shellQuote(pyPath))
		} else {
			t.Skip("no setsid, perl, or python3 available to isolate process group in real-process watchdog test")
		}
		shimPath := filepath.Join(binDir, "setsid")
		if err := atomicWriteFileWithMode(shimPath, []byte(shimBody), os.FileMode(0o700)); err != nil {
			t.Fatal(err)
		}
		pathEnv = binDir + string(os.PathListSeparator) + pathEnv
	}

	// The direct child spawns a grandchild that ignores SIGTERM, then waits without
	// trapping SIGTERM itself so it dies immediately on TERM while the grandchild survives TERM.
	childScript := `sh -c 'trap "" TERM; echo $$ > "$1"; sleep 60' _ "$1" & while [ ! -s "$1" ]; do sleep 0.02; done; wait`
	wrapped := wrapExecCommandForProcessGroupWithWatchdog("exec-real", []string{"sh", "-c", childScript, "_", gcPIDFile})
	// Redirect the container pidfile path to our host temp directory.
	wrapped[4] = pidFile

	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdinR.Close() }()

	var closeStdinWOnce sync.Once
	closeStdinW := func() {
		closeStdinWOnce.Do(func() {
			_ = stdinW.Close()
		})
	}
	defer closeStdinW()

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()

	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PATH=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "PATH="+pathEnv)

	proc, err := os.StartProcess(shBin, wrapped, &os.ProcAttr{
		Env:   env,
		Files: []*os.File{stdinR, devNull, devNull},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until both the session leader PID file and the TERM-ignoring grandchild PID file exist.
	var gcPID int
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		p1, err1 := readTrackedPIDFile(pidFile)
		p2, err2 := readTrackedPIDFile(gcPIDFile)
		if err1 == nil && p1 > 0 && err2 == nil && p2 > 0 {
			gcPID = p2
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gcPID <= 0 {
		_ = proc.Kill()
		_, _ = proc.Wait()
		t.Fatal("timed out waiting for wrapped child and grandchild PID files")
	}
	t.Cleanup(func() {
		_ = syscall.Kill(gcPID, syscall.SIGKILL)
	})

	if isHostPIDDead(gcPID) {
		t.Fatalf("expected TERM-ignoring grandchild pid %d to be alive before stdin EOF", gcPID)
	}

	// Trigger stdin EOF on fd 3.
	closeStdinW()

	waitDone := make(chan error, 1)
	go func() {
		_, werr := proc.Wait()
		waitDone <- werr
	}()
	select {
	case werr := <-waitDone:
		if werr != nil {
			t.Fatalf("proc.Wait failed: %v", werr)
		}
	case <-time.After(5 * time.Second):
		_ = proc.Kill()
		_ = syscall.Kill(gcPID, syscall.SIGKILL)
		t.Fatal("timed out waiting for EOF watchdog shell wrapper to exit")
	}

	// Verify the TERM-ignoring grandchild was escalated to SIGKILL and is dead.
	deadDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadDeadline) {
		if isHostPIDDead(gcPID) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !isHostPIDDead(gcPID) {
		_ = syscall.Kill(gcPID, syscall.SIGKILL)
		t.Fatalf("TERM-ignoring grandchild pid %d survived EOF watchdog escalation", gcPID)
	}

	if _, err := os.Stat(eofFlag); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected watchdog EOF flag %s cleaned up, stat err = %v", eofFlag, err)
	}
}
