package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestV051G4_SSHDropLeaseGuardAndWatchdog(t *testing.T) {
	t.Run("SIGHUP triggers kill-on-exit cleanup and removes PID file", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
		execPIDsDir := sessionExecPIDsDir(stateRoot, session)

		started := make(chan string, 1)
		rt.mu.Lock()
		rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if len(spec.Command) >= 5 && strings.HasPrefix(spec.Command[4], containerExecPIDsDir+"/") {
				hostPIDPath := filepath.Join(execPIDsDir, filepath.Base(spec.Command[4]))
				if err := os.WriteFile(hostPIDPath, []byte("5150\n"), 0o600); err != nil {
					return err
				}
				started <- hostPIDPath
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		rt.mu.Unlock()

		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root := app.buildRootCommand()
		root.SetArgs([]string{"--config", configPath, "exec", session.Name, "--kill-on-exit", "--", "sleep", "60"})

		done := make(chan error, 1)
		go func() {
			done <- root.Execute()
		}()

		hostPIDPath := <-started
		// execCtx registered signal.NotifyContext(..., syscall.SIGHUP) before rt.Exec started.
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP: %v", err)
		}

		execErr := <-done
		if !errors.Is(execErr, context.Canceled) {
			t.Fatalf("expected context.Canceled on SIGHUP, got %v", execErr)
		}
		if _, statErr := os.Stat(hostPIDPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected host pid file %s to be removed, stat err = %v", hostPIDPath, statErr)
		}

		calls := rt.recordedCalls()
		if len(calls) != 2 {
			t.Fatalf("expected 2 Exec calls (command + cleanup), got %d", len(calls))
		}
		cleanupCmd := strings.Join(calls[1].spec.Command, " ")
		if !strings.Contains(cleanupCmd, "kill -TERM -- -5150") {
			t.Fatalf("unexpected cleanup command after SIGHUP: %q", cleanupCmd)
		}
	})

	t.Run("live tracked PID blocks new lease with exit 4 and dead PID is cleaned up", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
		execPIDsDir := sessionExecPIDsDir(stateRoot, session)
		if err := os.MkdirAll(execPIDsDir, 0o700); err != nil {
			t.Fatal(err)
		}

		deadPIDFile := filepath.Join(execPIDsDir, "prior-dead.pid")
		livePIDFile := filepath.Join(execPIDsDir, "prior-live.pid")
		if err := os.WriteFile(deadPIDFile, []byte("99991\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(livePIDFile, []byte("77777\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var liveAliveMu sync.Mutex
		liveAlive := true
		rt.mu.Lock()
		rt.execHook = func(_ context.Context, spec containerExecSpec, _ io.Reader, stdout, _ io.Writer) error {
			cmdLine := strings.Join(spec.Command, " ")
			if strings.Contains(cmdLine, "kill -0") {
				if strings.Contains(cmdLine, "99991") {
					return ExitError{Code: 1, Err: errors.New("no such process")}
				}
				if strings.Contains(cmdLine, "77777") {
					liveAliveMu.Lock()
					alive := liveAlive
					liveAliveMu.Unlock()
					if alive {
						return nil
					}
					return ExitError{Code: 1, Err: errors.New("no such process")}
				}
			}
			if stdout != nil {
				_, _ = io.WriteString(stdout, "lease-ok\n")
			}
			return nil
		}
		rt.mu.Unlock()

		runLeaseExec := func(owner string) (string, error) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			root := app.buildRootCommand()
			root.SetArgs([]string{"--config", configPath, "exec", session.Name, "--lease", owner, "--", "echo", "hi"})
			err := root.Execute()
			return out.String(), err
		}

		// With 77777 still alive, acquiring --lease must fail with ExitConflict (4).
		_, err := runLeaseExec("agent-second")
		if err == nil {
			t.Fatal("expected conflict error when tracked PID 77777 is still alive")
		}
		if gotCode := ExitCodeForError(err); gotCode != ExitConflict {
			t.Fatalf("exit code = %d, want %d (err=%v)", gotCode, ExitConflict, err)
		}
		if gotErrCode := ErrorCodeForError(err); gotErrCode != ErrCodeConflict {
			t.Fatalf("error code = %q, want %q", gotErrCode, ErrCodeConflict)
		}
		if !strings.Contains(err.Error(), "77777") || !strings.Contains(err.Error(), "work kill "+session.Name) {
			t.Fatalf("conflict error should name live PID and suggest work kill: %v", err)
		}

		// Dead PID file was automatically cleaned up; live PID file remains; lease metadata was released.
		if _, statErr := os.Stat(deadPIDFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected dead PID file removed, stat err = %v", statErr)
		}
		if _, statErr := os.Stat(livePIDFile); statErr != nil {
			t.Fatalf("expected live PID file to remain, stat err = %v", statErr)
		}
		if _, statErr := os.Stat(sessionExecLeasePath(sessionDirForRecord(stateRoot, session))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected exec-lease.json to be released on rejection, stat err = %v", statErr)
		}

		// Once 77777 exits, acquiring --lease cleans the stale PID file and succeeds.
		liveAliveMu.Lock()
		liveAlive = false
		liveAliveMu.Unlock()

		out, err := runLeaseExec("agent-second")
		if err != nil {
			t.Fatalf("expected lease exec to succeed after live PID exited: %v", err)
		}
		if strings.TrimSpace(out) != "lease-ok" {
			t.Fatalf("output = %q, want lease-ok", out)
		}
		if _, statErr := os.Stat(livePIDFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected stale live PID file removed after process exited, stat err = %v", statErr)
		}
	})

	t.Run("stdin-EOF watchdog kills command on abrupt pipe close and preserves exit code on normal finish", func(t *testing.T) {
		tmpDir := t.TempDir()

		// 1. Normal completion with keepalive pipe still open preserves exit code and stdout without hanging.
		normalCmd := wrapExecCommandForProcessGroupWithWatchdog("wd-normal", []string{"sh", "-c", "printf 'watchdog-ok'; exit 7"})
		normalPIDFile := filepath.Join(tmpDir, "normal.pid")
		normalArgs := slices.Clone(normalCmd[1:])
		normalArgs[3] = normalPIDFile

		pr1, pw1, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pw1.Close() }()
		defer func() { _ = pr1.Close() }()

		var outBuf, errBuf bytes.Buffer
		start := time.Now()
		runErr := runProcess(context.Background(), "sh", normalArgs, processOptions{
			Stdin:  pr1,
			Stdout: &outBuf,
			Stderr: &errBuf,
		})
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("normal watchdog command took too long (%v); possible hang on open pipe", elapsed)
		}
		var exitErr ExitError
		if !errors.As(runErr, &exitErr) || exitErr.Code != 7 {
			t.Fatalf("normal watchdog exit error = %v, want ExitError{Code: 7}", runErr)
		}
		if outBuf.String() != "watchdog-ok" {
			t.Fatalf("stdout = %q, want watchdog-ok", outBuf.String())
		}
		if pid, pidErr := readTrackedPIDFile(normalPIDFile); pidErr != nil || pid <= 0 {
			t.Fatalf("readTrackedPIDFile = (%d, %v), want positive pid", pid, pidErr)
		}

		// 2. Closing the host pipe write end (simulating host SIGKILL / SSH drop) kills sleep immediately.
		sleepCmd := wrapExecCommandForProcessGroupWithWatchdog("wd-drop", []string{"sleep", "30"})
		sleepPIDFile := filepath.Join(tmpDir, "drop.pid")
		sleepArgs := slices.Clone(sleepCmd[1:])
		sleepArgs[3] = sleepPIDFile

		pr2, pw2, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr2.Close() }()

		doneCh := make(chan error, 1)
		go func() {
			doneCh <- runProcess(context.Background(), "sh", sleepArgs, processOptions{
				Stdin:  pr2,
				Stdout: io.Discard,
				Stderr: io.Discard,
			})
		}()

		var childPID int
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if pid, pidErr := readTrackedPIDFile(sleepPIDFile); pidErr == nil && pid > 0 {
				childPID = pid
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if childPID <= 0 {
			_ = pw2.Close()
			t.Fatal("timed out waiting for watchdog wrapper to write child PID file")
		}

		dropStart := time.Now()
		_ = pw2.Close()

		select {
		case dropErr := <-doneCh:
			if dropErr == nil {
				t.Fatal("expected non-zero exit when watchdog terminated sleep")
			}
			if elapsed := time.Since(dropStart); elapsed > 2*time.Second {
				t.Fatalf("watchdog took too long to terminate child (%v)", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stdin-EOF watchdog to terminate child")
		}

		// Verify child PID is actually gone.
		if killErr := syscall.Kill(childPID, 0); !errors.Is(killErr, syscall.ESRCH) {
			t.Fatalf("expected child PID %d to be dead (ESRCH), got %v", childPID, killErr)
		}
	})

	t.Run("stdin flag -i bypasses watchdog and delivers caller stdin without corruption", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, _, session := setupLeaseKillTestSession(t, rt)

		var gotStdinData string
		var gotStdinSpec containerExecSpec
		var gotWatchdogSpec containerExecSpec
		var gotWatchdogReader io.Reader

		rt.mu.Lock()
		rt.execHook = func(_ context.Context, spec containerExecSpec, stdin io.Reader, _, _ io.Writer) error {
			if slices.Contains(spec.Command, "read-stdin-cmd") {
				gotStdinSpec = spec
				if stdin != nil {
					data, readErr := io.ReadAll(stdin)
					if readErr != nil {
						return readErr
					}
					gotStdinData = string(data)
				}
				return nil
			}
			if slices.Contains(spec.Command, "non-stdin-cmd") {
				gotWatchdogSpec = spec
				gotWatchdogReader = stdin
				return nil
			}
			return nil
		}
		rt.mu.Unlock()

		// 1. With -i/--stdin, caller stdin flows untouched and watchdog script is NOT used.
		wantPayload := "line-1\nline-2\nexact-bytes\n"
		var out1, errOut1 bytes.Buffer
		app1 := newTestAppWithFakes(&out1, &errOut1, map[string]containerRuntime{runtimeDocker: rt}, nil)
		app1.stdin = strings.NewReader(wantPayload)
		root1 := app1.buildRootCommand()
		root1.SetArgs([]string{"--config", configPath, "exec", session.Name, "--lease", "agent-stdin", "-i", "--", "read-stdin-cmd"})
		if err := root1.Execute(); err != nil {
			t.Fatalf("exec -i --lease failed: %v", err)
		}
		if gotStdinData != wantPayload {
			t.Fatalf("stdin data = %q, want %q", gotStdinData, wantPayload)
		}
		if !gotStdinSpec.Interactive || gotStdinSpec.TTY {
			t.Fatalf("unexpected -i exec spec flags: Interactive=%v TTY=%v", gotStdinSpec.Interactive, gotStdinSpec.TTY)
		}
		if len(gotStdinSpec.Command) < 3 || strings.Contains(gotStdinSpec.Command[2], "exec 3<&0") {
			t.Fatalf("-i exec must not inject stdin watchdog wrapper: %#v", gotStdinSpec.Command)
		}

		// 2. Without -i and without TTY, watchdog pipe + watchdog wrapper ARE attached.
		var out2, errOut2 bytes.Buffer
		app2 := newTestAppWithFakes(&out2, &errOut2, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root2 := app2.buildRootCommand()
		root2.SetArgs([]string{"--config", configPath, "exec", session.Name, "--lease", "agent-wd", "--", "non-stdin-cmd"})
		if err := root2.Execute(); err != nil {
			t.Fatalf("exec --lease without -i failed: %v", err)
		}
		if !gotWatchdogSpec.Interactive || gotWatchdogSpec.TTY {
			t.Fatalf("expected watchdog exec Interactive=true TTY=false, got Interactive=%v TTY=%v", gotWatchdogSpec.Interactive, gotWatchdogSpec.TTY)
		}
		if gotWatchdogReader == nil {
			t.Fatal("expected watchdog pipe reader passed as stdin to rt.Exec")
		}
		if len(gotWatchdogSpec.Command) < 3 || !strings.Contains(gotWatchdogSpec.Command[2], "exec 3<&0") {
			t.Fatalf("expected watchdog wrapper script when !TTY && !Interactive, got %#v", gotWatchdogSpec.Command)
		}
	})
}

func TestG4Relay(t *testing.T) {
	baseDir := t.TempDir()

	upstreamSock := filepath.Join(baseDir, "u.sock")
	upstreamLn, err := net.Listen("unix", upstreamSock)
	if err != nil {
		t.Fatalf("listen upstream unix socket: %v", err)
	}
	defer func() { _ = upstreamLn.Close() }()

	var upstreamWG sync.WaitGroup
	upstreamWG.Add(1)
	go func() {
		defer upstreamWG.Done()
		for {
			conn, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			upstreamWG.Add(1)
			go func(c net.Conn) {
				defer upstreamWG.Done()
				defer func() { _ = c.Close() }()
				payload, readErr := io.ReadAll(c)
				if readErr != nil {
					return
				}
				_, _ = c.Write([]byte("echo:" + string(payload)))
			}(conn)
		}
	}()

	runDir := baseDir
	relay1, err := startSSHAgentRelay(runDir, upstreamSock)
	if err != nil {
		t.Fatalf("start relay1: %v", err)
	}
	relay2, err := startSSHAgentRelay(runDir, upstreamSock)
	if err != nil {
		_ = relay1.Stop()
		t.Fatalf("start relay2: %v", err)
	}

	if relay1.sockPath == relay2.sockPath {
		_ = relay1.Stop()
		_ = relay2.Stop()
		t.Fatalf("overlapping relays collided on host socket path %q", relay1.sockPath)
	}
	if relay1.containerSockPath == relay2.containerSockPath {
		_ = relay1.Stop()
		_ = relay2.Stop()
		t.Fatalf("overlapping relays collided on container socket path %q", relay1.containerSockPath)
	}
	for _, cp := range []string{relay1.containerSockPath, relay2.containerSockPath} {
		if !strings.HasPrefix(cp, containerSSHRelayDir+"/agent-") || !strings.HasSuffix(cp, ".sock") {
			t.Fatalf("unexpected container relay socket path %q", cp)
		}
	}

	roundTrip := func(sockPath string, payload string) error {
		conn, dialErr := net.Dial("unix", sockPath)
		if dialErr != nil {
			return dialErr
		}
		defer func() { _ = conn.Close() }()
		if _, wErr := conn.Write([]byte(payload)); wErr != nil {
			return wErr
		}
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		got, rErr := io.ReadAll(conn)
		if rErr != nil {
			return rErr
		}
		if string(got) != "echo:"+payload {
			return errors.New("unexpected reply: " + string(got))
		}
		return nil
	}

	// Both relays serve concurrently before either stops.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 4 {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if rtErr := roundTrip(relay1.sockPath, strings.Repeat("a", idx+1)); rtErr != nil {
				errCh <- rtErr
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if rtErr := roundTrip(relay2.sockPath, strings.Repeat("b", idx+1)); rtErr != nil {
				errCh <- rtErr
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for rtErr := range errCh {
		_ = relay1.Stop()
		_ = relay2.Stop()
		t.Fatalf("concurrent relay round-trip failed: %v", rtErr)
	}

	// Stopping relay1 removes ONLY relay1's socket; relay2 remains intact and serves requests.
	if err := relay1.Stop(); err != nil {
		_ = relay2.Stop()
		t.Fatalf("relay1.Stop() failed: %v", err)
	}
	if _, statErr := os.Stat(relay1.sockPath); !errors.Is(statErr, os.ErrNotExist) {
		_ = relay2.Stop()
		t.Fatalf("expected relay1 socket unlinked, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(relay2.sockPath); statErr != nil {
		_ = relay2.Stop()
		t.Fatalf("expected relay2 socket still present after relay1.Stop(), stat err = %v", statErr)
	}
	if err := roundTrip(relay2.sockPath, "still-alive"); err != nil {
		_ = relay2.Stop()
		t.Fatalf("relay2 failed after relay1.Stop(): %v", err)
	}

	if err := relay2.Stop(); err != nil {
		t.Fatalf("relay2.Stop() failed: %v", err)
	}
	if _, statErr := os.Stat(relay2.sockPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected relay2 socket unlinked, stat err = %v", statErr)
	}

	// Verify appendSSHAuthSockEnv injects the relay socket without overriding explicit user -e SSH_AUTH_SOCK.
	injected := appendSSHAuthSockEnv([]string{"FOO=bar"}, relay2.containerSockPath)
	if !slices.Contains(injected, "SSH_AUTH_SOCK="+relay2.containerSockPath) {
		t.Fatalf("expected SSH_AUTH_SOCK injected, got %v", injected)
	}
	preserved := appendSSHAuthSockEnv([]string{"SSH_AUTH_SOCK=/custom.sock"}, relay2.containerSockPath)
	if !slices.Equal(preserved, []string{"SSH_AUTH_SOCK=/custom.sock"}) {
		t.Fatalf("explicit SSH_AUTH_SOCK should be preserved, got %v", preserved)
	}

	_ = upstreamLn.Close()
	upstreamWG.Wait()
}

func TestV051G4_StateStoreWALEnabledAndReadOnlySafe(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatalf("openStateStore failed: %v", err)
	}

	var mode string
	if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		_ = store.close()
		t.Fatalf("query PRAGMA journal_mode: %v", err)
	}
	if strings.ToLower(strings.TrimSpace(mode)) != "wal" {
		_ = store.close()
		t.Fatalf("PRAGMA journal_mode = %q, want wal", mode)
	}
	if err := store.close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// openStateStoreReadOnly must remain strictly read-only on a WAL database.
	roStore, version, err := openStateStoreReadOnly(stateRoot)
	if err != nil {
		t.Fatalf("openStateStoreReadOnly failed: %v", err)
	}
	defer func() { _ = roStore.close() }()
	if version != stateDBVersion {
		t.Fatalf("read-only version = %d, want %d", version, stateDBVersion)
	}
	if _, writeErr := roStore.db.Exec(`CREATE TABLE should_fail (x INTEGER)`); writeErr == nil {
		t.Fatal("expected read-only store to reject writes")
	}
}

type lockProbeRuntime struct {
	*fakeRuntime
	onStart func(spec containerStartSpec) error
	onRm    func(name string) error
}

func (r *lockProbeRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	if r.onStart != nil {
		if err := r.onStart(spec); err != nil {
			return err
		}
	}
	return r.fakeRuntime.StartContainer(ctx, spec)
}

func (r *lockProbeRuntime) Remove(ctx context.Context, name string) error {
	if r.onRm != nil {
		if err := r.onRm(name); err != nil {
			return err
		}
	}
	return r.fakeRuntime.Remove(ctx, name)
}

func TestV051G4_SessionsLockNotHeldAcrossSlowOperations(t *testing.T) {
	configPath, stateRoot, baseRT := initTestConfigAndFakeRuntime(t)
	lockPath := sessionsLockPath(stateRoot)

	probeLockFree := func(phase string) error {
		unlock, acquired, err := acquireFileLockNonBlocking(lockPath)
		if err != nil {
			return err
		}
		if !acquired {
			return errors.New(".sessions.lock was still held during " + phase)
		}
		unlock()
		return nil
	}

	var startProbes int
	var rmProbes int
	rt := &lockProbeRuntime{
		fakeRuntime: baseRT,
		onStart: func(_ containerStartSpec) error {
			startProbes++
			return probeLockFree("StartContainer")
		},
		onRm: func(_ string) error {
			rmProbes++
			return probeLockFree("Remove")
		},
	}

	repoDir := filepath.Join(t.TempDir(), "lock-repo")
	initTestGitRepoAt(t, repoDir)

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	// 1. Probe .sessions.lock inside `git worktree add` during `work on` AND inside StartContainer.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git: %v", err)
	}
	gateDir := t.TempDir()
	startedMarker := filepath.Join(gateDir, "wt-started")
	proceedMarker := filepath.Join(gateDir, "wt-proceed")
	wrapperBinDir := filepath.Join(gateDir, "bin")
	if err := os.MkdirAll(wrapperBinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gitWrapper := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *\"worktree add\"*)\n" +
		"    : > '" + startedMarker + "'\n" +
		"    i=0\n" +
		"    while [ ! -f '" + proceedMarker + "' ] && [ \"$i\" -lt 100 ]; do\n" +
		"      sleep 0.05\n" +
		"      i=$((i + 1))\n" +
		"    done\n" +
		"    ;;\n" +
		"esac\n" +
		"exec '" + realGit + "' \"$@\"\n"
	wrapperPath := filepath.Join(wrapperBinDir, "git")
	execMode := os.FileMode(0o700)
	if err := atomicWriteFileWithMode(wrapperPath, []byte(gitWrapper), execMode); err != nil {
		t.Fatal(err)
	}

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", wrapperBinDir+string(os.PathListSeparator)+origPath)

	onDone := make(chan error, 1)
	go func() {
		_, onErr := runCLI("on", "sess-a", "--workspace", repoDir, "--no-deps", "--detach", "--json")
		onDone <- onErr
	}()

	waitStart := time.Now()
	for {
		if _, statErr := os.Stat(startedMarker); statErr == nil {
			break
		}
		if time.Since(waitStart) > 5*time.Second {
			_ = os.WriteFile(proceedMarker, []byte("go\n"), 0o600)
			t.Fatal("timed out waiting for git worktree add to start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// While `work on` is inside slow workspace materialization, .sessions.lock MUST be free.
	if probeErr := probeLockFree("work on workspace materialization"); probeErr != nil {
		_ = os.WriteFile(proceedMarker, []byte("go\n"), 0o600)
		onErr := <-onDone
		t.Fatalf("%v (work on err: %v)", probeErr, onErr)
	}
	if err := os.WriteFile(proceedMarker, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-onDone; err != nil {
		t.Fatalf("work on sess-a failed: %v", err)
	}

	// Restore PATH so subsequent git calls run directly without the gate.
	t.Setenv("PATH", origPath)

	// 2. `work fork` must not hold .sessions.lock during StartContainer.
	if _, err := runCLI("fork", "sess-a", "sess-b", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("work fork sess-b failed: %v", err)
	}
	if startProbes != 2 {
		t.Fatalf("startProbes = %d, want 2 (on + fork)", startProbes)
	}

	// 3. `work rm` must not hold .sessions.lock during Remove.
	if _, err := runCLI("rm", "sess-b"); err != nil {
		t.Fatalf("work rm sess-b failed: %v", err)
	}
	if rmProbes != 1 {
		t.Fatalf("rmProbes = %d, want 1", rmProbes)
	}

	// 4. Materialization failure must delete the reserved SQLite row cleanly so the name can be reused.
	if _, err := runCLI("on", "sess-fail", "--workspace", repoDir, "--base", "nonexistent-ref-v051", "--no-deps", "--detach"); err == nil {
		t.Fatal("expected work on with nonexistent --base to fail")
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	if _, found, err := store.findSessionByName(context.Background(), "sess-fail"); err != nil {
		t.Fatal(err)
	} else if found {
		t.Fatal("reserved SQLite row for failed sess-fail was not deleted on cleanup")
	}
	if _, err := runCLI("on", "sess-fail", "--workspace", repoDir, "--no-deps", "--detach"); err != nil {
		t.Fatalf("expected sess-fail name to be reusable after failed materialization: %v", err)
	}
}

func TestV051G4_ControlSpoolFailFastWithoutWatcher(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, _, session, spec := createWorkspaceSessionForControlTest(
		t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	)

	ctrlMount, ok := findMountByTarget(spec.Mounts, containerControlMountDir)
	if !ok {
		t.Fatal("missing control mount")
	}
	manifestMount, ok := findMountByTarget(spec.Mounts, containerManifestMountDir)
	if !ok {
		t.Fatal("missing manifest mount")
	}
	helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)
	watchersDir := filepath.Join(ctrlMount.Source, controlWatchersDirName)

	runHelperWithLongTimeout := func(repo string) (string, string, time.Duration, error) {
		var stdout, stderr bytes.Buffer
		env := append(os.Environ(),
			controlDirEnvName+"="+ctrlMount.Source,
			"WORK_ATTACH_TIMEOUT=60",
		)
		start := time.Now()
		err := runProcess(context.Background(), helperPath, []string{repo}, processOptions{
			Env:    env,
			Stdout: &stdout,
			Stderr: &stderr,
		})
		return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), time.Since(start), err
	}

	// 1. With NO watcher active, work-attach fails fast (< 2.5s) instead of waiting 60s.
	_, stderr, elapsed, err := runHelperWithLongTimeout("beta")
	if err == nil {
		t.Fatal("expected work-attach to fail when no watcher is active")
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("work-attach took %v without watcher, expected fail-fast < 2.5s", elapsed)
	}
	var exitErr ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 1 {
		t.Fatalf("work-attach exit error = %v, want ExitError{Code: 1}", err)
	}
	if !strings.Contains(stderr, "work-attach: no active host watcher connected to this session") {
		t.Fatalf("unexpected stderr: %q", stderr)
	}
	reqEntries, err := os.ReadDir(filepath.Join(ctrlMount.Source, controlRequestsDirName))
	if err != nil {
		t.Fatal(err)
	}
	if len(reqEntries) != 0 {
		t.Fatalf("expected no request files written when no watcher active, found %d", len(reqEntries))
	}

	// 2. Two concurrent watchers create distinct .alive markers; stopping #1 leaves #2 serving cleanly.
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
	w1, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
	if err != nil {
		t.Fatalf("start w1: %v", err)
	}
	w2, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
	if err != nil {
		w1.Stop()
		t.Fatalf("start w2: %v", err)
	}

	if w1.watcherMarkerPath == w2.watcherMarkerPath {
		w1.Stop()
		w2.Stop()
		t.Fatalf("concurrent watchers collided on marker path %q", w1.watcherMarkerPath)
	}
	entries, err := os.ReadDir(watchersDir)
	if err != nil {
		w1.Stop()
		w2.Stop()
		t.Fatal(err)
	}
	if len(entries) != 2 {
		w1.Stop()
		w2.Stop()
		t.Fatalf("expected 2 watcher markers, got %d", len(entries))
	}

	// Stop w1; w2's marker must stay intact and work-attach must succeed.
	w1.Stop()
	if _, statErr := os.Stat(w1.watcherMarkerPath); !errors.Is(statErr, os.ErrNotExist) {
		w2.Stop()
		t.Fatalf("expected w1 marker removed on Stop, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(w2.watcherMarkerPath); statErr != nil {
		w2.Stop()
		t.Fatalf("expected w2 marker intact after w1.Stop(), stat err = %v", statErr)
	}

	stdout, stderr, _, err := runHelperWithLongTimeout("beta")
	if err != nil {
		w2.Stop()
		t.Fatalf("work-attach with live watcher w2 failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var resp controlResponse
	if unmarshalErr := json.Unmarshal([]byte(stdout), &resp); unmarshalErr != nil {
		w2.Stop()
		t.Fatalf("decode response: %v\nstdout=%s", unmarshalErr, stdout)
	}
	if !resp.OK || !slices.Equal(resp.Attached, []string{"beta"}) {
		w2.Stop()
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Stop w2; all markers are gone and work-attach fails fast again.
	w2.Stop()
	entries, err = os.ReadDir(watchersDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 watcher markers after all watchers stopped, got %d", len(entries))
	}
	_, stderr, elapsed, err = runHelperWithLongTimeout("gamma")
	if err == nil || elapsed > 2500*time.Millisecond || !strings.Contains(stderr, "no active host watcher") {
		t.Fatalf("expected fail-fast after all watchers stopped; err=%v elapsed=%v stderr=%q", err, elapsed, stderr)
	}
}
