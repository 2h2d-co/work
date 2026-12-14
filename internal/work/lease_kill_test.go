package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type ctxAwareFakeRuntime struct {
	*fakeRuntime
	mu       sync.Mutex
	calls    []recordedExecCall
	execHook func(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error
}

type recordedExecCall struct {
	spec       containerExecSpec
	ctxErr     error
	hasTimeout bool
}

func newCtxAwareFakeRuntime() *ctxAwareFakeRuntime {
	return &ctxAwareFakeRuntime{
		fakeRuntime: newFakeRuntime(),
	}
}

func (r *ctxAwareFakeRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error {
	_, hasDeadline := ctx.Deadline()
	r.mu.Lock()
	r.calls = append(r.calls, recordedExecCall{
		spec:       spec,
		ctxErr:     ctx.Err(),
		hasTimeout: hasDeadline,
	})
	hook := r.execHook
	r.mu.Unlock()

	if hook != nil {
		return hook(ctx, spec, stdin, stdout, stderr)
	}
	return r.fakeRuntime.Exec(ctx, spec, stdin, stdout, stderr)
}

func (r *ctxAwareFakeRuntime) recordedCalls() []recordedExecCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func setupLeaseKillTestSession(t *testing.T, rt containerRuntime) (configPath string, stateRoot string, session sessionRecord) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath = filepath.Join(home, "config", "work", "config.toml")

	repoDir := filepath.Join(t.TempDir(), "demo-repo")
	initTestGitRepoAt(t, repoDir)

	runtimes := map[string]containerRuntime{runtimeDocker: rt}
	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	onOut, err := runCLI("on", "lease-sess", "--workspace", repoDir, "--detach", "--json")
	if err != nil {
		t.Fatalf("on failed: %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatalf("decode on json %q: %v", onOut, err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err = cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	session, err = store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	return configPath, stateRoot, session
}

func TestExecLeaseAcquireContentionAndReleaseRace(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)
	leaseFile := sessionExecLeasePath(sessionDir)

	entered := make(chan struct{})
	release := make(chan struct{})

	rt.mu.Lock()
	rt.execHook = func(_ context.Context, spec containerExecSpec, _ io.Reader, stdout, _ io.Writer) error {
		if slices.Contains(spec.Command, "hold-task") {
			close(entered)
			<-release
		}
		if stdout != nil {
			_, _ = io.WriteString(stdout, "ok\n")
		}
		return nil
	}
	rt.mu.Unlock()

	runExec := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath, "exec", session.Name}, args...))
		err := root.Execute()
		return out.String(), err
	}

	// Empty --lease owner is rejected cleanly.
	if _, err := runExec("--lease", "   ", "--", "echo", "hi"); err == nil || !strings.Contains(err.Error(), "--lease owner must not be empty") {
		t.Fatalf("empty --lease error = %v", err)
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := runExec("--lease", "agent-alpha", "--", "hold-task")
		firstDone <- err
	}()

	<-entered

	// Verify exec-lease.json metadata while lease is held.
	meta, err := readExecLeaseMetadata(leaseFile)
	if err != nil {
		close(release)
		t.Fatalf("read exec-lease.json while held: %v", err)
	}
	if meta.Owner != "agent-alpha" || meta.HostPID != os.Getpid() || meta.ExecID == "" || meta.StartedAt == "" {
		close(release)
		t.Fatalf("unexpected lease metadata: %+v", meta)
	}

	// Verify default --kill-on-exit wrapped command recorded the matching exec ID.
	calls := rt.recordedCalls()
	if len(calls) == 0 {
		close(release)
		t.Fatal("expected at least one Exec call")
	}
	wantPIDArg := path.Join(containerExecPIDsDir, meta.ExecID+".pid")
	if !slices.Contains(calls[0].spec.Command, wantPIDArg) {
		close(release)
		t.Fatalf("expected wrapped exec command to reference %q, got %#v", wantPIDArg, calls[0].spec.Command)
	}

	// Concurrent second caller fails immediately (non-blocking) with holder details and exit 4 (conflict).
	_, contendErr := runExec("--lease", "agent-beta", "--", "other-task")
	wantErr := "session lease-sess exec lease already held by agent-alpha since " + meta.StartedAt
	if contendErr == nil || contendErr.Error() != wantErr {
		close(release)
		t.Fatalf("contention error = %v, want %q", contendErr, wantErr)
	}
	if gotCode := ExitCodeForError(contendErr); gotCode != ExitConflict {
		close(release)
		t.Fatalf("lease contention exit code = %d, want %d", gotCode, ExitConflict)
	}
	if gotErrCode := ErrorCodeForError(contendErr); gotErrCode != ErrCodeConflict {
		close(release)
		t.Fatalf("lease contention error code = %q, want %q", gotErrCode, ErrCodeConflict)
	}

	// Release first holder and verify clean exit + exec-lease.json removal.
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first leased exec failed: %v", err)
	}
	if _, statErr := os.Stat(leaseFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected exec-lease.json to be removed on exit, stat err = %v", statErr)
	}

	// Subsequent caller acquires the lease cleanly.
	out, err := runExec("--lease", "agent-beta", "--", "next-task")
	if err != nil {
		t.Fatalf("subsequent leased exec failed: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("subsequent exec output = %q, want ok", out)
	}
	if _, statErr := os.Stat(leaseFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected exec-lease.json removed after second exec, stat err = %v", statErr)
	}
}

func TestExecLeaseAndKillOnExitRemoteForwarding(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	var calls [][]string
	runRemote := func(args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, remoteArgs []string, _ io.Reader, _, _ io.Writer) error {
			calls = append(calls, slices.Clone(remoteArgs))
			return nil
		})
		root := app.buildRootCommand()
		root.SetArgs(args)
		return root.Execute()
	}

	if err := runRemote("exec", "sess-1", "--host", "devbox", "--lease", "ci-bot", "--", "make", "test"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("exec", "sess-1", "--host", "devbox", "--lease", "ci-bot", "--kill-on-exit=false", "--", "make", "test"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("exec", "sess-1", "--host", "devbox", "--kill-on-exit", "--", "make", "test"); err != nil {
		t.Fatal(err)
	}

	want := [][]string{
		prependClientProtocolArgs([]string{"exec", "sess-1", "--lease", "ci-bot", "--remote-json-errors", "--watchdog-stdin", "--", "make", "test"}),
		prependClientProtocolArgs([]string{"exec", "sess-1", "--lease", "ci-bot", "--kill-on-exit=false", "--remote-json-errors", "--", "make", "test"}),
		prependClientProtocolArgs([]string{"exec", "sess-1", "--kill-on-exit", "--remote-json-errors", "--watchdog-stdin", "--", "make", "test"}),
	}
	if len(calls) != len(want) {
		t.Fatalf("got %d remote calls, want %d", len(calls), len(want))
	}
	for i := range want {
		if !slices.Equal(calls[i], want[i]) {
			t.Fatalf("call[%d] = %#v, want %#v", i, calls[i], want[i])
		}
	}
}

func TestBuildContainerStartSpecMountsExecPIDsRW(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	_, stateRoot, session := setupLeaseKillTestSession(t, rt)

	if len(rt.startedSpecs) != 1 {
		t.Fatalf("expected 1 started spec, got %d", len(rt.startedSpecs))
	}
	wantDir := sessionExecPIDsDir(stateRoot, session)
	if canonical, err := evalSymlinksOrAbs(wantDir); err == nil {
		wantDir = canonical
	}

	var found bool
	for _, m := range rt.startedSpecs[0].Mounts {
		if m.Target == containerExecPIDsDir {
			found = true
			if m.ReadOnly {
				t.Fatalf("%s mount must be RW, got ReadOnly=true", containerExecPIDsDir)
			}
			if m.Source != wantDir {
				t.Fatalf("%s mount source = %q, want %q", containerExecPIDsDir, m.Source, wantDir)
			}
		}
	}
	if !found {
		t.Fatalf("expected RW mount at %s in %+v", containerExecPIDsDir, rt.startedSpecs[0].Mounts)
	}
}

func TestWrapExecCommandForProcessGroupAndPOSIXShExecution(t *testing.T) {
	cmd := []string{"sh", "-c", "printf 'hello world'; exit 7"}
	nonTTY := wrapExecCommandForProcessGroup("exec-123", cmd, false)
	if len(nonTTY) != 5+len(cmd) || nonTTY[0] != "sh" || nonTTY[1] != "-c" || nonTTY[3] != "_" || nonTTY[4] != "/run/work-exec/exec-123.pid" {
		t.Fatalf("unexpected non-TTY wrapper: %#v", nonTTY)
	}
	if !strings.Contains(nonTTY[2], "setsid") || !strings.Contains(nonTTY[2], `exec "$@"`) {
		t.Fatalf("non-TTY wrapper script missing setsid/exec: %q", nonTTY[2])
	}
	if !slices.Equal(nonTTY[5:], cmd) {
		t.Fatalf("non-TTY wrapped command args = %#v, want %#v", nonTTY[5:], cmd)
	}

	ttyWrapped := wrapExecCommandForProcessGroup("exec-456", cmd, true)
	if ttyWrapped[4] != "/run/work-exec/exec-456.pid" {
		t.Fatalf("unexpected TTY wrapper pid file arg: %#v", ttyWrapped)
	}
	if strings.Contains(ttyWrapped[2], "setsid") {
		t.Fatalf("TTY wrapper should not detach controlling terminal via setsid: %q", ttyWrapped[2])
	}

	// Execute the generated POSIX sh script against a local throwaway PID file
	// and verify it writes a valid positive PID and preserves exit status.
	localPIDFile := filepath.Join(t.TempDir(), "local.pid")
	runArgs := slices.Clone(nonTTY[1:])
	runArgs[3] = localPIDFile
	var outBuf, errBuf bytes.Buffer
	err := runProcess(context.Background(), "sh", runArgs, processOptions{
		Stdout: &outBuf,
		Stderr: &errBuf,
	})
	var exitErr ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("wrapper exit error = %v, want ExitError{Code: 7}", err)
	}
	if outBuf.String() != "hello world" {
		t.Fatalf("wrapper stdout = %q, want %q", outBuf.String(), "hello world")
	}
	pid, pidErr := readTrackedPIDFile(localPIDFile)
	if pidErr != nil || pid <= 0 {
		t.Fatalf("readTrackedPIDFile = (%d, %v), want positive pid", pid, pidErr)
	}
}

func TestExecKillOnCancelInvokesContainerCleanupAndRemovesPIDFile(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	execPIDsDir := sessionExecPIDsDir(stateRoot, session)

	started := make(chan string, 1)
	rt.mu.Lock()
	rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if len(spec.Command) >= 5 && strings.HasPrefix(spec.Command[4], containerExecPIDsDir+"/") {
			pidBase := path.Base(spec.Command[4])
			hostPIDPath := filepath.Join(execPIDsDir, pidBase)
			if err := os.WriteFile(hostPIDPath, []byte("4242\n"), 0o600); err != nil {
				return err
			}
			started <- hostPIDPath
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	rt.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	root := app.buildRootCommand()
	root.SetArgs([]string{"--config", configPath, "exec", session.Name, "--kill-on-exit", "--", "sleep", "60"})

	done := make(chan error, 1)
	go func() {
		done <- root.ExecuteContext(ctx)
	}()

	hostPIDPath := <-started
	cancel()

	execErr := <-done
	if !errors.Is(execErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from cancelled exec, got %v", execErr)
	}

	// Host PID file must be cleaned up.
	if _, statErr := os.Stat(hostPIDPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected host pid file %s to be removed, stat err = %v", hostPIDPath, statErr)
	}

	calls := rt.recordedCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 Exec calls (command + cleanup), got %d: %+v", len(calls), calls)
	}
	cleanupCall := calls[1]
	if cleanupCall.ctxErr != nil {
		t.Fatalf("cleanup Exec must use a live background context, got ctxErr = %v", cleanupCall.ctxErr)
	}
	if !cleanupCall.hasTimeout {
		t.Fatal("cleanup Exec context must have a bounded timeout")
	}
	joinedCleanup := strings.Join(cleanupCall.spec.Command, " ")
	if !strings.Contains(joinedCleanup, "kill -TERM -- -4242") || !strings.Contains(joinedCleanup, "kill -KILL -- -4242") {
		t.Fatalf("unexpected cleanup command: %q", joinedCleanup)
	}
}

func TestWorkKillSignalsTrackedProcessGroupsAndCleansStalePIDs(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	execPIDsDir := sessionExecPIDsDir(stateRoot, session)
	if err := os.MkdirAll(execPIDsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	writePID := func(execID string, content string) string {
		p := filepath.Join(execPIDsDir, execID+".pid")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	live1Path := writePID("exec-live-1", "1001\n")
	live2Path := writePID("exec-live-2", "1002\n")
	deadPath := writePID("exec-dead", "9999\n")
	corruptPath := writePID("exec-corrupt", "not-a-pid\n")

	rt.mu.Lock()
	rt.execHook = func(_ context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		cmdLine := strings.Join(spec.Command, " ")
		if strings.Contains(cmdLine, "-9999") {
			return ExitError{Code: 1, Err: errors.New("No such process")}
		}
		return nil
	}
	rt.mu.Unlock()

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	// Verify `kill` is registered in the `sessions` command group.
	rootCmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	killCmd, _, err := rootCmd.Find([]string{"kill"})
	if err != nil {
		t.Fatalf("kill command not registered: %v", err)
	}
	if killCmd.GroupID != commandGroupSessions {
		t.Fatalf("kill GroupID = %q, want %q", killCmd.GroupID, commandGroupSessions)
	}

	// Validation errors.
	if _, err := runCLI("kill", session.Name, "--signal", "HUP"); err == nil || !strings.Contains(err.Error(), "unsupported --signal") {
		t.Fatalf("invalid signal error = %v", err)
	}
	if _, err := runCLI("kill", session.Name, "--exec-id", "../escape"); err == nil || !strings.Contains(err.Error(), "invalid --exec-id") {
		t.Fatalf("invalid exec-id error = %v", err)
	}

	// 1. Targeted TERM by --exec-id signals only exec-live-1.
	termOut, err := runCLI("kill", session.Name, "--exec-id", "exec-live-1", "--signal", "TERM", "--json")
	if err != nil {
		t.Fatalf("kill --exec-id failed: %v", err)
	}
	var termRes killJSONOutput
	if err := json.Unmarshal([]byte(termOut), &termRes); err != nil {
		t.Fatalf("decode term kill json %q: %v", termOut, err)
	}
	if termRes.SessionID != session.ID || termRes.Signal != "TERM" || len(termRes.Killed) != 1 {
		t.Fatalf("unexpected term kill result: %+v", termRes)
	}
	if termRes.Killed[0] != (killExecResult{ExecID: "exec-live-1", PID: 1001, Signal: "TERM"}) {
		t.Fatalf("unexpected killed entry: %+v", termRes.Killed[0])
	}
	// PID file for live-2 is still intact.
	if _, err := os.Stat(live2Path); err != nil {
		t.Fatalf("expected %s to remain untouched: %v", live2Path, err)
	}

	// 2. Session-wide KILL signals live-1 and live-2, and removes stale dead & corrupt PID files.
	killOut, err := runCLI("kill", session.Name, "--signal", "KILL", "--json")
	if err != nil {
		t.Fatalf("kill --signal KILL failed: %v", err)
	}
	var killRes killJSONOutput
	if err := json.Unmarshal([]byte(killOut), &killRes); err != nil {
		t.Fatalf("decode kill json %q: %v", killOut, err)
	}
	if killRes.Signal != "KILL" || len(killRes.Killed) != 2 {
		t.Fatalf("unexpected kill result: %+v", killRes)
	}
	if killRes.Killed[0].ExecID != "exec-live-1" || killRes.Killed[1].ExecID != "exec-live-2" {
		t.Fatalf("unexpected killed list: %+v", killRes.Killed)
	}
	if !slices.Contains(killRes.RemovedStale, "exec-dead") || !slices.Contains(killRes.RemovedStale, "exec-corrupt") {
		t.Fatalf("expected exec-dead and exec-corrupt in RemovedStale, got %v", killRes.RemovedStale)
	}
	for _, removedPath := range []string{live1Path, live2Path, deadPath, corruptPath} {
		if _, err := os.Stat(removedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, stat err = %v", removedPath, err)
		}
	}

	// Verify work kill appended session.killed events to session_events.
	verifyStore, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	killEvents, err := verifyStore.listEvents(context.Background(), session.ID, 0, 0)
	_ = verifyStore.close()
	if err != nil {
		t.Fatalf("listEvents after kill: %v", err)
	}
	var killedEvents []sessionEvent
	for _, ev := range killEvents {
		if ev.Type == eventSessionKilled {
			killedEvents = append(killedEvents, ev)
		}
	}
	if len(killedEvents) != 2 {
		t.Fatalf("expected 2 session.killed events (TERM + KILL), got %d: %+v", len(killedEvents), killedEvents)
	}
	if killedEvents[0].Payload["signal"] != "TERM" || killedEvents[1].Payload["signal"] != "KILL" {
		t.Fatalf("unexpected session.killed payloads: %+v", killedEvents)
	}

	// 3. Text output when no tracked processes remain.
	emptyText, err := runCLI("kill", session.Name)
	if err != nil {
		t.Fatalf("kill empty failed: %v", err)
	}
	if !strings.Contains(emptyText, "No tracked exec processes found") {
		t.Fatalf("unexpected empty kill text: %q", emptyText)
	}

	// 4. Stopped container cleans up stale PID files without calling Exec.
	stoppedPID := writePID("exec-after-stop", "2002\n")
	rt.states[session.ContainerName] = containerStateStopped
	callsBefore := len(rt.recordedCalls())
	stoppedOut, err := runCLI("kill", session.Name, "--json")
	if err != nil {
		t.Fatalf("kill on stopped container failed: %v", err)
	}
	var stoppedRes killJSONOutput
	if err := json.Unmarshal([]byte(stoppedOut), &stoppedRes); err != nil {
		t.Fatal(err)
	}
	if len(stoppedRes.Killed) != 0 || !slices.Equal(stoppedRes.RemovedStale, []string{"exec-after-stop"}) {
		t.Fatalf("unexpected stopped kill result: %+v", stoppedRes)
	}
	if _, err := os.Stat(stoppedPID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale pid file removed for stopped container, err = %v", err)
	}
	if len(rt.recordedCalls()) != callsBefore {
		t.Fatalf("expected no Exec calls when container is stopped")
	}
}

func TestWorkKillRemoteForwarding(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	var gotHost string
	var gotArgs []string
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, host string, _ bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
		gotHost = host
		gotArgs = slices.Clone(args)
		_, _ = io.WriteString(stdout, `{"session_id":"s1","session_name":"demo","host":"local","signal":"KILL","killed":[]}`+"\n")
		return nil
	})
	root := app.buildRootCommand()
	root.SetArgs([]string{"kill", "demo", "--signal", "KILL", "--exec-id", "abc-1", "--host", "devbox", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("remote kill failed: %v", err)
	}
	if gotHost != "devbox" {
		t.Fatalf("gotHost = %q, want devbox", gotHost)
	}
	wantArgs := prependClientProtocolArgs([]string{"kill", "demo", "--signal", "KILL", "--exec-id", "abc-1", "--json"})
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("gotArgs = %#v, want %#v", gotArgs, wantArgs)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode remote kill json %q: %v", out.String(), err)
	}
	if decoded["host"] != "devbox" {
		t.Fatalf("rewritten host = %v, want devbox", decoded["host"])
	}
}

func TestRemoteClientProtocolHandshake(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	// 1. Remote dispatch prepends --client-protocol 1.
	var dispatchedArgs []string
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, _, _ io.Writer) error {
		dispatchedArgs = slices.Clone(args)
		return nil
	})
	root := app.buildRootCommand()
	root.SetArgs([]string{"list", "--host", "build-box", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("remote list failed: %v", err)
	}
	if !slices.Equal(dispatchedArgs, []string{"--client-protocol", "1", "list", "--json"}) {
		t.Fatalf("dispatchedArgs = %#v, want [--client-protocol 1 list --json]", dispatchedArgs)
	}

	// 2. Older remote work binary rejecting --client-protocol produces actionable upgrade error.
	out.Reset()
	errOut.Reset()
	appLegacy := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Error: unknown flag: --client-protocol\n")
		return ExitError{Code: 1, Err: errors.New("ssh exited with exit status 1")}
	})
	rootLegacy := appLegacy.buildRootCommand()
	rootLegacy.SetArgs([]string{"list", "--host", "legacy-box"})
	legacyErr := rootLegacy.Execute()
	wantLegacyMsg := "remote work on legacy-box does not support client protocol v1 (older work version installed); upgrade work on legacy-box to match local version"
	if legacyErr == nil || legacyErr.Error() != wantLegacyMsg {
		t.Fatalf("legacy protocol error = %v, want %q", legacyErr, wantLegacyMsg)
	}
	if ExitCodeForError(legacyErr) != ExitRuntimeUnavailable || ErrorCodeForError(legacyErr) != ErrCodeTransportError {
		t.Fatalf("legacy protocol classification = (%d, %q), want (%d, %q)", ExitCodeForError(legacyErr), ErrorCodeForError(legacyErr), ExitRuntimeUnavailable, ErrCodeTransportError)
	}

	// 3. Receiving side rejects --client-protocol > currentClientProtocol with exit 5 (transport_error).
	out.Reset()
	errOut.Reset()
	receiver := newRootCommand("test", &out, &errOut)
	receiver.SetArgs([]string{"--client-protocol", "2", "list"})
	higherErr := receiver.Execute()
	if higherErr == nil || !strings.Contains(higherErr.Error(), "client protocol v2 is newer than supported protocol v1") {
		t.Fatalf("higher protocol error = %v", higherErr)
	}
	if ExitCodeForError(higherErr) != ExitRuntimeUnavailable || ErrorCodeForError(higherErr) != ErrCodeTransportError {
		t.Fatalf("higher protocol classification = (%d, %q), want (%d, %q)", ExitCodeForError(higherErr), ErrorCodeForError(higherErr), ExitRuntimeUnavailable, ErrCodeTransportError)
	}

	// 4. Receiving side rejects negative protocol version with exit 2 (invalid_argument).
	receiverNeg := newRootCommand("test", &out, &errOut)
	receiverNeg.SetArgs([]string{"--client-protocol", "-1", "list"})
	negErr := receiverNeg.Execute()
	if negErr == nil || !strings.Contains(negErr.Error(), "must be >= 0") {
		t.Fatalf("negative protocol error = %v", negErr)
	}
	if ExitCodeForError(negErr) != ExitUsage || ErrorCodeForError(negErr) != ErrCodeInvalidArgument {
		t.Fatalf("negative protocol classification = (%d, %q), want (%d, %q)", ExitCodeForError(negErr), ErrorCodeForError(negErr), ExitUsage, ErrCodeInvalidArgument)
	}

	// 5. Receiving side accepts --client-protocol 0 and --client-protocol 1.
	for _, proto := range []string{"0", "1"} {
		var hOut, hErr bytes.Buffer
		cmd := newRootCommand("test", &hOut, &hErr)
		cmd.SetArgs([]string{"--client-protocol", proto, "completion", "bash"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--client-protocol %s unexpectedly failed: %v", proto, err)
		}
	}

	// 6. Caller side translates a remote protocol-mismatch error cleanly with exit 5 (transport_error).
	appMismatch := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Error: client protocol v2 is newer than supported protocol v1 on this host; upgrade work on this host to match the client version\n")
		return ExitError{Code: 1, Err: errors.New("ssh exited with exit status 1")}
	})
	rootMismatch := appMismatch.buildRootCommand()
	rootMismatch.SetArgs([]string{"list", "--host", "older-box"})
	mismatchErr := rootMismatch.Execute()
	if mismatchErr == nil || !strings.Contains(mismatchErr.Error(), "remote work on older-box rejected client protocol v1") {
		t.Fatalf("mismatch error = %v", mismatchErr)
	}
	if ExitCodeForError(mismatchErr) != ExitRuntimeUnavailable || ErrorCodeForError(mismatchErr) != ErrCodeTransportError {
		t.Fatalf("mismatch classification = (%d, %q), want (%d, %q)", ExitCodeForError(mismatchErr), ErrorCodeForError(mismatchErr), ExitRuntimeUnavailable, ErrCodeTransportError)
	}
}
