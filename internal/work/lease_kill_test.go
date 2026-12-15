package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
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
	activeFile := sessionExecActivePath(sessionDir)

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

	// Verify exec-lease.json metadata and exec.active marker while lease is held.
	meta, err := readExecLeaseMetadata(leaseFile)
	if err != nil {
		close(release)
		t.Fatalf("read exec-lease.json while held: %v", err)
	}
	if meta.Owner != "agent-alpha" || meta.HostPID != os.Getpid() || meta.StartedAt == "" {
		close(release)
		t.Fatalf("unexpected lease metadata: %+v", meta)
	}
	if !hasExecActiveMarker(sessionDir) {
		close(release)
		t.Fatal("expected exec.active marker to exist while leased exec is running")
	}

	// Verify command runs directly with ZERO POSIX sh wrapper.
	calls := rt.recordedCalls()
	if len(calls) == 0 || !slices.Equal(calls[0].spec.Command, []string{"hold-task"}) {
		close(release)
		t.Fatalf("expected unwrapped exec command [hold-task], got %+v", calls)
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

	// Release first holder and verify clean exit + exec-lease.json & exec.active removal.
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first leased exec failed: %v", err)
	}
	if _, statErr := os.Stat(leaseFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected exec-lease.json to be removed on exit, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(activeFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected exec.active to be removed on clean exit, stat err = %v", statErr)
	}

	// Subsequent caller acquires the lease cleanly.
	out, err := runExec("--lease", "agent-beta", "--", "next-task")
	if err != nil {
		t.Fatalf("subsequent leased exec failed: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("subsequent exec output = %q, want ok", out)
	}
}

func TestExecLeaseCleansUpUncleanPreviousContainerViaExecActive(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)

	// Simulate an abrupt prior crash / SIGKILL that left exec.active behind.
	if err := writeExecActiveMarker(sessionDir, "crashed-agent"); err != nil {
		t.Fatal(err)
	}
	removesBefore := len(rt.removed)
	startsBefore := len(rt.startedSpecs)

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	root := app.buildRootCommand()
	root.SetArgs([]string{"--config", configPath, "exec", session.Name, "--lease", "new-agent", "--", "echo", "fresh"})
	if err := root.Execute(); err != nil {
		t.Fatalf("leased exec after unclean marker failed: %v", err)
	}

	// The stale container must be removed and a fresh stateless container started before exec.
	if len(rt.removed) != removesBefore+1 || rt.removed[len(rt.removed)-1] != session.ContainerName {
		t.Fatalf("expected stale container removal before fresh exec, removed=%v", rt.removed)
	}
	if len(rt.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected fresh container start after stale removal, starts=%d->%d", startsBefore, len(rt.startedSpecs))
	}
	if hasExecActiveMarker(sessionDir) {
		t.Fatal("expected exec.active to be removed after clean completion")
	}
}

func TestExecKillOnCancelRemovesStatelessContainer(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)

	execCtx, cancelExec := context.WithCancel(context.Background())
	rt.mu.Lock()
	rt.execHook = func(ctx context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		cancelExec()
		<-ctx.Done()
		return ctx.Err()
	}
	rt.mu.Unlock()

	removesBefore := len(rt.removed)
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	root := app.buildRootCommand()
	root.SetArgs([]string{"--config", configPath, "exec", session.Name, "--kill-on-exit", "--", "sleep", "60"})
	err := root.ExecuteContext(execCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled exec err = %v, want context.Canceled", err)
	}

	if len(rt.removed) != removesBefore+1 || rt.removed[len(rt.removed)-1] != session.ContainerName {
		t.Fatalf("expected container removal on cancelled --kill-on-exit, removed=%v", rt.removed)
	}
	if hasExecActiveMarker(sessionDir) {
		t.Fatal("expected exec.active to be cleared after container removal")
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	updated, err := store.getSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != sessionStatusStopped {
		t.Fatalf("session status after cancelled kill-on-exit = %q, want stopped", updated.Status)
	}
}

func TestBuildContainerStartSpecHasNoExecPIDsMount(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	_, _, _ = setupLeaseKillTestSession(t, rt)
	if len(rt.startedSpecs) == 0 {
		t.Fatal("expected container start spec")
	}
	for _, m := range rt.startedSpecs[0].Mounts {
		if m.Target == "/run/work-exec" {
			t.Fatalf("unexpected legacy /run/work-exec mount in %+v", rt.startedSpecs[0].Mounts)
		}
	}
}

func TestWorkKillDestroysContainerClearsActiveAndEmitsEvent(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)

	if err := writeExecActiveMarker(sessionDir, "hung-agent"); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	root := app.buildRootCommand()
	root.SetArgs([]string{"--config", configPath, "kill", session.Name, "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("work kill failed: %v", err)
	}

	var res killJSONOutput
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode kill json %q: %v", out.String(), err)
	}
	if !res.Killed || res.Status != sessionStatusStopped || res.SessionID != session.ID || res.Host != "local" {
		t.Fatalf("unexpected kill json: %+v", res)
	}
	if !slices.Contains(rt.removed, session.ContainerName) {
		t.Fatalf("expected rt.Remove(%q), removed=%v", session.ContainerName, rt.removed)
	}
	if hasExecActiveMarker(sessionDir) {
		t.Fatal("expected work kill to remove exec.active marker")
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	updated, err := store.getSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != sessionStatusStopped {
		t.Fatalf("session status after kill = %q, want stopped", updated.Status)
	}
	events, err := store.listEvents(context.Background(), session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundKillEvent := false
	for _, ev := range events {
		if ev.Type == eventSessionKilled {
			foundKillEvent = true
			break
		}
	}
	if !foundKillEvent {
		t.Fatalf("expected %s event, got %+v", eventSessionKilled, events)
	}
}

func TestExecLeaseAndKillRemoteForwarding(t *testing.T) {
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
	if err := runRemote("kill", "demo", "--host", "devbox", "--json"); err != nil {
		t.Fatal(err)
	}

	want := [][]string{
		prependClientProtocolArgs([]string{"exec", "sess-1", "--lease", "ci-bot", "--cancel-on-stdin-eof", "--", "make", "test"}),
		prependClientProtocolArgs([]string{"exec", "sess-1", "--kill-on-exit=false", "--lease", "ci-bot", "--cancel-on-stdin-eof", "--", "make", "test"}),
		prependClientProtocolArgs([]string{"kill", "demo", "--json"}),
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

func TestRemoteClientProtocolHandshake(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	// 1. Remote dispatch prepends --client-protocol 2.
	var dispatchedArgs []string
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
		dispatchedArgs = slices.Clone(args)
		_, _ = io.WriteString(stdout, "[]\n")
		return nil
	})
	root := app.buildRootCommand()
	root.SetArgs([]string{"list", "--host", "devbox", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("remote list failed: %v", err)
	}
	if !slices.Equal(dispatchedArgs, []string{"--client-protocol", "2", "list", "--json"}) {
		t.Fatalf("dispatchedArgs = %#v, want [--client-protocol 2 list --json]", dispatchedArgs)
	}

	// 2. Older remote work binary rejecting --client-protocol produces actionable upgrade error.
	appLegacy := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Error: unknown flag: --client-protocol\n")
		return ExitError{Code: 1, Err: errors.New("exit status 1")}
	})
	rootLegacy := appLegacy.buildRootCommand()
	rootLegacy.SetArgs([]string{"list", "--host", "devbox"})
	legacyErr := rootLegacy.Execute()
	if legacyErr == nil || !strings.Contains(legacyErr.Error(), "does not support client protocol v2") {
		t.Fatalf("legacy remote error = %v, want upgrade message", legacyErr)
	}
	if got := ExitCodeForError(legacyErr); got != ExitRuntimeUnavailable {
		t.Fatalf("legacy remote exit code = %d, want %d", got, ExitRuntimeUnavailable)
	}
	if got := ErrorCodeForError(legacyErr); got != ErrCodeTransportError {
		t.Fatalf("legacy remote error code = %q, want %q", got, ErrCodeTransportError)
	}

	// 3. Receiving side rejects --client-protocol > currentClientProtocol with transport_error.
	receiver := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	receiver.SetArgs([]string{"--client-protocol", "3", "list"})
	higherErr := receiver.Execute()
	if higherErr == nil || !strings.Contains(higherErr.Error(), "client protocol v3 is newer than supported protocol v2") {
		t.Fatalf("higher protocol error = %v", higherErr)
	}
	if got := ExitCodeForError(higherErr); got != ExitRuntimeUnavailable {
		t.Fatalf("higher protocol exit code = %d, want %d", got, ExitRuntimeUnavailable)
	}

	// 4. Negative protocol version fails with ExitUsage.
	receiverNeg := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	receiverNeg.SetArgs([]string{"--client-protocol", "-1", "list"})
	negErr := receiverNeg.Execute()
	if negErr == nil || ExitCodeForError(negErr) != ExitUsage {
		t.Fatalf("negative protocol error = %v (exit %d), want ExitUsage", negErr, ExitCodeForError(negErr))
	}

	// 5. Receiving side rejects --client-protocol 1 (v0.5.x client) with ExitRuntimeUnavailable / protocol_mismatch.
	receiverOld := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	receiverOld.SetArgs([]string{"--client-protocol", "1", "completion", "bash"})
	oldErr := receiverOld.Execute()
	if oldErr == nil || !strings.Contains(oldErr.Error(), "client protocol v1 is older than required protocol v2") {
		t.Fatalf("v1 protocol error = %v, want protocol mismatch", oldErr)
	}
	if got := ExitCodeForError(oldErr); got != ExitRuntimeUnavailable {
		t.Fatalf("v1 protocol exit code = %d, want %d", got, ExitRuntimeUnavailable)
	}
	if got := ErrorCodeForError(oldErr); got != ErrCodeProtocolMismatch {
		t.Fatalf("v1 protocol error code = %q, want %q", got, ErrCodeProtocolMismatch)
	}

	// 6. Receiving side accepts --client-protocol 0 and 2.
	for _, proto := range []string{"0", "2"} {
		cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
		cmd.SetArgs([]string{"--client-protocol", proto, "completion", "bash"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--client-protocol %s unexpectedly failed: %v", proto, err)
		}
	}
}
