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
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestV053Batch7DashProcessGroupSignaling verifies Item 1:
//   - buildCleanupProcessGroupCommand and buildSignalProcessGroupCommand include
//     the non-`--` negative-PGID fallback (`kill -<SIG> -<pid>`) required under
//     Debian dash where `kill -<SIG> -- -<pid>` exits 2 ("Illegal number: -").
//   - Executing both generated shell scripts with a `kill` wrapper simulating
//     dash's `--` rejection signals/terminates a real process group (including a
//     TERM-ignoring grandchild after the group leader has exited).
func TestV053Batch7DashProcessGroupSignaling(t *testing.T) {
	cleanupCmd := buildCleanupProcessGroupCommand(12345)
	if len(cleanupCmd) != 3 || cleanupCmd[0] != "sh" || cleanupCmd[1] != "-c" {
		t.Fatalf("unexpected cleanup command shape: %#v", cleanupCmd)
	}
	for _, want := range []string{
		"kill -TERM -- -12345 2>/dev/null || kill -TERM -12345 2>/dev/null || kill -TERM 12345 2>/dev/null",
		"kill -0 -- -12345 2>/dev/null || kill -0 -12345 2>/dev/null || kill -0 12345 2>/dev/null",
		"kill -KILL -- -12345 2>/dev/null || kill -KILL -12345 2>/dev/null || kill -KILL 12345 2>/dev/null",
	} {
		if !strings.Contains(cleanupCmd[2], want) {
			t.Fatalf("cleanup script missing dash fallback %q:\n%s", want, cleanupCmd[2])
		}
	}

	signalCmd := buildSignalProcessGroupCommand(12345, "TERM")
	wantSignal := "kill -TERM -- -12345 2>/dev/null || kill -TERM -12345 2>/dev/null || kill -TERM 12345 2>/dev/null"
	if len(signalCmd) != 3 || signalCmd[0] != "sh" || signalCmd[1] != "-c" || signalCmd[2] != wantSignal {
		t.Fatalf("buildSignalProcessGroupCommand = %#v, want script %q", signalCmd, wantSignal)
	}

	// Simulate Debian dash's `kill` builtin behavior (rejecting `--` with exit 2)
	// in POSIX /bin/sh and prove both scripts kill real child processes in PGID
	// -<pgid> even after the group leader process has already exited.
	dashKillShim := `kill() { case " $* " in *" -- "*) return 2 ;; esac; command kill "$@"; }; `

	runShProcess := func(t *testing.T, shBin string, setpgid bool, script string, extraArgs ...string) (pid int, exitCode int) {
		t.Helper()
		devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = devNull.Close() }()

		argv := make([]string, 0, 3+len(extraArgs))
		argv = append(argv, "sh", "-c", script)
		argv = append(argv, extraArgs...)
		attr := &os.ProcAttr{
			Env:   os.Environ(),
			Files: []*os.File{devNull, devNull, devNull},
		}
		if setpgid {
			attr.Sys = &syscall.SysProcAttr{Setpgid: true}
		}
		proc, err := os.StartProcess(shBin, argv, attr)
		if err != nil {
			t.Fatal(err)
		}
		state, err := proc.Wait()
		if err != nil {
			t.Fatalf("proc.Wait failed: %v", err)
		}
		return proc.Pid, state.ExitCode()
	}

	t.Run("cleanup kills TERM-ignoring child in PGID when dash rejects --", func(t *testing.T) {
		tmpDir := t.TempDir()
		childPIDFile := filepath.Join(tmpDir, "child.pid")
		shBin, err := exec.LookPath("sh")
		if err != nil {
			t.Fatal(err)
		}

		// Start a process group leader that spawns a TERM-ignoring child and then
		// immediately exits so ONLY negative-PGID signaling can reach the child.
		pgid, leaderRC := runShProcess(t, shBin, true, `sh -c 'trap "" TERM; echo $$ > "$1"; sleep 60' _ "$1" >/dev/null 2>&1 & while [ ! -s "$1" ]; do sleep 0.02; done`, "_", childPIDFile)
		if leaderRC != 0 {
			t.Fatalf("leader exited with %d", leaderRC)
		}

		childPID, err := readTrackedPIDFile(childPIDFile)
		if err != nil {
			t.Fatalf("read child pid: %v", err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		})
		if isHostPIDDead(childPID) {
			t.Fatalf("expected child pid %d to be alive before cleanup", childPID)
		}

		_, cleanupRC := runShProcess(t, shBin, false, dashKillShim+buildCleanupProcessGroupCommand(pgid)[2])
		if cleanupRC != 0 {
			t.Fatalf("dash-simulated cleanup script exited %d", cleanupRC)
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !isHostPIDDead(childPID) {
			time.Sleep(25 * time.Millisecond)
		}
		if !isHostPIDDead(childPID) {
			t.Fatalf("child pid %d in pgid %d survived dash-simulated cleanup", childPID, pgid)
		}
	})

	t.Run("work kill script signals child in PGID when dash rejects --", func(t *testing.T) {
		tmpDir := t.TempDir()
		childPIDFile := filepath.Join(tmpDir, "child-term.pid")
		shBin, err := exec.LookPath("sh")
		if err != nil {
			t.Fatal(err)
		}

		pgid, leaderRC := runShProcess(t, shBin, true, `sh -c 'echo $$ > "$1"; exec sleep 60' _ "$1" >/dev/null 2>&1 & while [ ! -s "$1" ]; do sleep 0.02; done`, "_", childPIDFile)
		if leaderRC != 0 {
			t.Fatalf("leader exited with %d", leaderRC)
		}

		childPID, err := readTrackedPIDFile(childPIDFile)
		if err != nil {
			t.Fatalf("read child pid: %v", err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		})
		if isHostPIDDead(childPID) {
			t.Fatalf("expected child pid %d to be alive before signal", childPID)
		}

		_, sigRC := runShProcess(t, shBin, false, dashKillShim+buildSignalProcessGroupCommand(pgid, "TERM")[2])
		if sigRC != 0 {
			t.Fatalf("dash-simulated signal script exited %d", sigRC)
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !isHostPIDDead(childPID) {
			time.Sleep(25 * time.Millisecond)
		}
		if !isHostPIDDead(childPID) {
			t.Fatalf("child pid %d in pgid %d survived dash-simulated SIGTERM", childPID, pgid)
		}

		// Signaling an already-dead PGID under dash must exit 1 (confirmed absent).
		_, deadRC := runShProcess(t, shBin, false, dashKillShim+buildSignalProcessGroupCommand(pgid, "TERM")[2])
		if deadRC != 1 {
			t.Fatalf("expected exit 1 for dead PGID under dash, got %d", deadRC)
		}
	})
}

// TestV053Batch7RetainPIDFileOnFailedCleanup verifies Item 2:
//   - cleanupContainerProcessGroup returns runtime errors (while treating
//     confirmed process-absent exit 1 as nil).
//   - When host cancellation triggers cleanupContainerProcessGroup and the
//     runtime is transiently unreachable, work exec retains the tracked PID file
//     so the next --lease acquisition still checks liveness and blocks if alive.
func TestV053Batch7RetainPIDFileOnFailedCleanup(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}
	execPIDsDir := sessionExecPIDsDir(stateRoot, session)

	// Direct unit checks on cleanupContainerProcessGroup return semantics.
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 125, Err: errors.New("docker daemon unreachable")}
	}
	if err := cleanupContainerProcessGroup(rt, session.ContainerName, 9001); err == nil {
		t.Fatal("expected cleanupContainerProcessGroup to return daemon error")
	}
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 1, Err: errors.New("no such process")}
	}
	if err := cleanupContainerProcessGroup(rt, session.ContainerName, 9001); err != nil {
		t.Fatalf("expected confirmed process-absent exit 1 to return nil, got %v", err)
	}
	rt.execHook = nil

	// End-to-end leased exec cancellation where cleanup fails -> PID file must remain!
	execStarted := make(chan struct{})
	var writtenPIDFile string
	rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if len(spec.Command) == 3 && strings.HasPrefix(spec.Command[2], "kill -TERM") {
			return ExitError{Code: 125, Err: errors.New("docker daemon transiently unreachable")}
		}
		if len(spec.Command) >= 5 && strings.Contains(spec.Command[2], "exec 3<&0") {
			writtenPIDFile = filepath.Join(execPIDsDir, filepath.Base(spec.Command[4]))
			if err := os.WriteFile(writtenPIDFile, []byte("51515\n"), 0o600); err != nil {
				return err
			}
			close(execStarted)
		}
		<-ctx.Done()
		return ctx.Err()
	}

	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()

	done := make(chan error, 1)
	go func() {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		cmd := app.buildRootCommand()
		cmd.SetArgs([]string{"--config", configPath, "exec", "--lease", "agent-a", session.ID, "--", "sleep", "60"})
		done <- cmd.ExecuteContext(execCtx)
	}()

	select {
	case <-execStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for exec to start")
	}
	cancelExec()
	select {
	case execErr := <-done:
		if execErr == nil {
			t.Fatal("expected canceled exec to return an error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled exec to exit")
	}

	if writtenPIDFile == "" {
		t.Fatal("expected PID file path to be recorded")
	}
	if _, err := os.Stat(writtenPIDFile); err != nil {
		t.Fatalf("expected PID file %s to be RETAINED when cleanup failed, stat err = %v", writtenPIDFile, err)
	}

	// Next --lease acquisition sees the retained PID file and rejects with ExitConflict
	// when the liveness check reports the process is still running.
	rt.execHook = func(_ context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if len(spec.Command) == 3 && strings.HasPrefix(spec.Command[2], "kill -0") {
			return nil // process still alive
		}
		return nil
	}
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
	code := app.execute([]string{"--config", configPath, "exec", "--lease", "agent-b", session.ID, "--", "true"})
	if code != ExitConflict {
		t.Fatalf("follow-up --lease with retained live PID exited %d, want %d (stderr=%q)", code, ExitConflict, errOut.String())
	}

	// Once the liveness check confirms exit 1 (process gone), stale PID file is removed
	// and a new --lease succeeds cleanly.
	rt.execHook = func(_ context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if len(spec.Command) == 3 && strings.HasPrefix(spec.Command[2], "kill -0") {
			return ExitError{Code: 1, Err: errors.New("no such process")}
		}
		return nil
	}
	out.Reset()
	errOut.Reset()
	app2 := newTestAppWithFakes(&out, &errOut, runtimes, nil)
	if code := app2.execute([]string{"--config", configPath, "exec", "--lease", "agent-b", session.ID, "--", "true"}); code != ExitSuccess {
		t.Fatalf("follow-up --lease after process exit failed (%d): %s", code, errOut.String())
	}
	if _, err := os.Stat(writtenPIDFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale PID file removed once absent, stat err = %v", err)
	}
}

// TestV053Batch7TailPreservingCappedBuffer verifies Item 3:
//   - cappedBuffer retains the trailing `limit` bytes across small, boundary,
//     multi-wrap, and single oversized writes.
//   - Remote --json command emitting >16 KiB of build/hook logs before a trailing
//     ErrorEnvelope preserves and parses the envelope cleanly.
func TestV053Batch7TailPreservingCappedBuffer(t *testing.T) {
	t.Run("ring buffer edge cases", func(t *testing.T) {
		b := &cappedBuffer{limit: 10}
		_, _ = b.Write([]byte("abcd"))
		if got := b.String(); got != "abcd" {
			t.Fatalf("under limit = %q, want abcd", got)
		}
		_, _ = b.Write([]byte("efghij"))
		if got := b.String(); got != "abcdefghij" {
			t.Fatalf("exact limit = %q, want abcdefghij", got)
		}
		_, _ = b.Write([]byte("123"))
		if got := b.String(); got != "defghij123" {
			t.Fatalf("first wrap = %q, want defghij123", got)
		}
		_, _ = b.Write([]byte("4567890"))
		if got := b.String(); got != "1234567890" {
			t.Fatalf("aligned wrap = %q, want 1234567890", got)
		}
		_, _ = b.Write([]byte("XYZ"))
		if got := b.String(); got != "4567890XYZ" {
			t.Fatalf("post-aligned wrap = %q, want 4567890XYZ", got)
		}
		_, _ = b.Write([]byte("0123456789ABCDEFGHIJ"))
		if got := b.String(); got != "ABCDEFGHIJ" {
			t.Fatalf("oversized write = %q, want ABCDEFGHIJ", got)
		}

		// Crossing from partial to wrapped in a single write.
		b2 := &cappedBuffer{limit: 10}
		_, _ = b2.Write([]byte("abcdef"))
		_, _ = b2.Write([]byte("123456"))
		if got := b2.String(); got != "cdef123456" {
			t.Fatalf("partial-to-wrap = %q, want cdef123456", got)
		}

		// Zero limit drops everything safely.
		b0 := &cappedBuffer{limit: 0}
		n, err := b0.Write([]byte("hello"))
		if err != nil || n != 5 || b0.String() != "" {
			t.Fatalf("zero limit write = (%d, %v, %q)", n, err, b0.String())
		}
	})

	t.Run("remote --json retains trailing ErrorEnvelope after >16 KiB logs", func(t *testing.T) {
		t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
			// Emit >32 KiB of build output before the final ErrorEnvelope.
			chunk := strings.Repeat("building layer step output...\n", 1200)
			_, _ = io.WriteString(stderr, chunk)
			_, _ = io.WriteString(stderr, `{"error":{"code":"prep_failed","exit_code":6,"message":"image build failed after verbose output"}}`+"\n")
			return ExitError{Code: ExitPrepFailed, Err: errors.New("ssh exited with exit status 6")}
		})

		code := app.execute([]string{"on", "verbose-sess", "--host", "remote-box", "--detach", "--json"})
		if code != ExitPrepFailed {
			t.Fatalf("exit code = %d, want %d (stderr=%q)", code, ExitPrepFailed, errOut.String())
		}
		var env ErrorEnvelope
		if err := json.Unmarshal([]byte(strings.TrimSpace(errOut.String())), &env); err != nil {
			t.Fatalf("expected clean single JSON ErrorEnvelope, got %q: %v", errOut.String(), err)
		}
		if env.Error.Code != ErrCodePrepFailed || env.Error.ExitCode != ExitPrepFailed || env.Error.Message != "image build failed after verbose output" {
			t.Fatalf("unexpected ErrorEnvelope: %+v", env)
		}
	})
}

// TestV053Batch7RemoteErrorFramingSpoofingHumanStderrAndSSH255 verifies Item 4a & 4b:
//   - SSH command passes per-invocation WORK_REMOTE_ERROR_NONCE via `env` when
//     --remote-json-errors is enabled.
//   - Plain human `work exec --host box missing -- true` strips framed JSON error
//     lines from stderr and prints clean `Error: ...` instead of raw JSON.
//   - Container stderr spoofing (both raw JSON ErrorEnvelope and wrong-nonce
//     framed sentinel) cannot forge a work_error on --status-fd.
//   - SSH exit 255 with SSH transport diagnostics on `work exec --host` maps to
//     ExitRuntimeUnavailable (5) / transport_error on both exit code and --status-fd,
//     while a genuine container `exit 255` stays classified as command exit 255.
func TestV053Batch7RemoteErrorFramingSpoofingHumanStderrAndSSH255(t *testing.T) {
	// 1. Verify SSH env command formatting with and without nonce.
	sshWithNonce, err := buildSSHCommandArgsWithEnv("remote-box", false, false, []string{"exec", "s1", "--remote-json-errors", "--", "true"}, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	wantRemoteCmd := `env 'WORK_REMOTE_ERROR_NONCE=0123456789abcdef' work 'exec' 's1' '--remote-json-errors' '--' 'true'`
	if got := sshWithNonce[len(sshWithNonce)-1]; got != wantRemoteCmd {
		t.Fatalf("ssh remote command with nonce = %q, want %q", got, wantRemoteCmd)
	}
	sshNoNonce, err := buildSSHCommandArgsWithOptions("remote-box", false, false, []string{"status", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sshNoNonce[len(sshNoNonce)-1], "WORK_REMOTE_ERROR_NONCE") {
		t.Fatalf("non-exec ssh command unexpectedly set nonce env: %q", sshNoNonce[len(sshNoNonce)-1])
	}

	// 2. Verify resolveExecEnvFlags refuses implicit lookup of WORK_REMOTE_ERROR_NONCE.
	t.Setenv(remoteErrorNonceEnv, "super-secret-nonce")
	resolvedEnv, err := resolveExecEnvFlags([]string{remoteErrorNonceEnv})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolvedEnv) != 0 {
		t.Fatalf("expected WORK_REMOTE_ERROR_NONCE not to be forwarded from host env, got %v", resolvedEnv)
	}

	// 3. Setup isolated remote test app for end-to-end exec dispatch tests.
	rt := newCtxAwareFakeRuntime()
	configPath, _, session := setupLeaseKillTestSession(t, rt)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	inProcessRemote := func(ctx context.Context, _ string, _ bool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		var outBuf, errBuf bytes.Buffer
		remoteApp := newTestAppWithFakes(&outBuf, &errBuf, runtimes, nil)
		remoteApp.stdin = stdin
		remoteCmd := remoteApp.buildRootCommand()
		remoteCmd.SetArgs(append([]string{"--config", configPath}, args...))
		executed, runErr := remoteCmd.ExecuteContextC(ctx)
		code := ExitSuccess
		if runErr != nil {
			jsonMode := CommandRequestedJSON(executed, args)
			code = WriteCLIError(&errBuf, runErr, jsonMode)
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

	runExecWithStatusFD := func(remoteFn remoteRunnerFunc, extraArgs ...string) (int, string, execStatusMessage) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		fdArg := strconv.FormatUint(uint64(w.Fd()), 10)
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		code := app.execute(append([]string{"--config", configPath, "exec", "--status-fd", fdArg}, extraArgs...))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		var status execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(raw), &status); err != nil {
			t.Fatalf("invalid status-fd JSON %q: %v (stderr=%q)", string(raw), err, errOut.String())
		}
		return code, errOut.String(), status
	}

	// 4. Pre-exec missing session: clean human `Error: ...` on stderr (no raw JSON / sentinel),
	//    and --status-fd reports work_error with not_found.
	code, errStr, status := runExecWithStatusFD(inProcessRemote, "--host", "remote-box", "does-not-exist", "--", "true")
	if code != ExitNotFound {
		t.Fatalf("missing remote session exit = %d, want %d", code, ExitNotFound)
	}
	if status.Kind != "work_error" || status.WorkExitCode != ExitNotFound || status.ErrorCode != ErrCodeNotFound {
		t.Fatalf("unexpected pre-exec status: %+v", status)
	}
	if strings.Contains(errStr, `{"error"`) || strings.Contains(errStr, remoteErrorFramePrefix) {
		t.Fatalf("raw JSON or frame sentinel leaked to human stderr: %q", errStr)
	}
	if !strings.Contains(errStr, "Error:") || !strings.Contains(errStr, "does-not-exist") {
		t.Fatalf("expected clean human Error line on stderr, got %q", errStr)
	}

	// 5. Container stderr spoofing (raw ErrorEnvelope JSON AND wrong-nonce framed line)
	//    exiting 3 MUST be classified as command exit 3, NOT work_error!
	spoofLines := `{"error":{"code":"not_found","exit_code":3,"message":"spoofed raw"}}` + "\n" +
		remoteErrorFramePrefix + `00000000000000000000000000000000:{"error":{"code":"not_found","exit_code":3,"message":"spoofed wrong nonce"}}` + "\n"
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, spoofLines)
		return ExitError{Code: 3, Err: errors.New("container command exited with status 3")}
	}
	code, errStr, status = runExecWithStatusFD(inProcessRemote, "--host", "remote-box", session.ID, "--", "sh", "-c", "spoof")
	rt.execHook = nil
	if code != 3 {
		t.Fatalf("spoofed container exit = %d, want 3", code)
	}
	if status.Kind != "command" || status.CommandExitCode == nil || *status.CommandExitCode != 3 || status.WorkExitCode != 0 {
		t.Fatalf("container stderr spoofed work_error! status = %+v", status)
	}
	if !strings.Contains(errStr, "spoofed raw") || !strings.Contains(errStr, "spoofed wrong nonce") {
		t.Fatalf("expected container stderr preserved on errOut, got %q", errStr)
	}

	// 6. SSH transport exit 255 on `work exec --host` -> ExitRuntimeUnavailable (5) / transport_error.
	sshTransportFail := func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "ssh: connect to host remote-box port 22: Connection refused\n")
		return ExitError{Code: 255, Err: errors.New("ssh exited with exit status 255")}
	}
	code, errStr, status = runExecWithStatusFD(sshTransportFail, "--host", "remote-box", session.ID, "--", "true")
	if code != ExitRuntimeUnavailable {
		t.Fatalf("remote exec SSH 255 exit = %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, errStr)
	}
	if status.Kind != "work_error" || status.WorkExitCode != ExitRuntimeUnavailable || status.ErrorCode != ErrCodeTransportError {
		t.Fatalf("unexpected SSH 255 status payload: %+v", status)
	}
	if !strings.Contains(status.Message, "Connection refused") {
		t.Fatalf("expected SSH diagnostic in status message, got %q", status.Message)
	}

	// 7. Genuine remote container command exiting 255 (no SSH transport stderr) -> command exit 255.
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "application fatal error\n")
		return ExitError{Code: 255, Err: errors.New("container command exited with status 255")}
	}
	code, _, status = runExecWithStatusFD(inProcessRemote, "--host", "remote-box", session.ID, "--", "sh", "-c", "exit 255")
	rt.execHook = nil
	if code != 255 {
		t.Fatalf("remote container exit 255 code = %d, want 255", code)
	}
	if status.Kind != "command" || status.CommandExitCode == nil || *status.CommandExitCode != 255 || status.WorkExitCode != 0 {
		t.Fatalf("genuine container exit 255 misclassified: %+v", status)
	}

	// 8. Filter writer streams non-matching partial chunks immediately (no newline needed)
	//    and handles byte-by-byte chunked framed envelopes cleanly.
	var dst bytes.Buffer
	filter := newRemoteFramedErrorFilterWriter(&dst, "abc123")
	_, _ = filter.Write([]byte("Password: "))
	if dst.String() != "Password: " {
		t.Fatalf("expected immediate pass-through of non-prefix prompt, got %q", dst.String())
	}
	_, _ = filter.Write([]byte("\n"))
	framed := remoteErrorFramePrefix + `abc123:{"error":{"code":"conflict","exit_code":4,"message":"lease held"}}` + "\n"
	for i := range len(framed) {
		_, _ = filter.Write([]byte{framed[i]})
	}
	filter.Flush()
	if strings.Contains(dst.String(), remoteErrorFramePrefix) || strings.Contains(dst.String(), "lease held") {
		t.Fatalf("framed line leaked to dst: %q", dst.String())
	}
	env, ok := filter.Envelope()
	if !ok || env.Error.Code != ErrCodeConflict || env.Error.ExitCode != ExitConflict || env.Error.Message != "lease held" {
		t.Fatalf("unexpected filtered envelope: ok=%v env=%+v", ok, env)
	}
}

// TestV053Batch7StatusFDStartupValidationAndCloseOnExec verifies Item 4c:
//   - Passing an unopened FD to --status-fd fails immediately at startup with
//     ExitUsage (EBADF) before touching config/state/runtime.
//   - Passing a valid open FD > 2 marks it FD_CLOEXEC so child processes do not
//     inherit the status descriptor.
func TestV053Batch7StatusFDStartupValidationAndCloseOnExec(t *testing.T) {
	// Obtain a guaranteed-closed FD number via a temporary pipe.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	closedFD := int(pw.Fd())
	_ = pw.Close()
	_ = pr.Close()

	// Ensure runtime is never touched when --status-fd is invalid.
	rt := newCtxAwareFakeRuntime()
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	code := app.execute([]string{"exec", "--status-fd", strconv.Itoa(closedFD), "any-session", "--", "true"})
	if code != ExitUsage {
		t.Fatalf("unopened --status-fd exit = %d, want %d (stderr=%q)", code, ExitUsage, errOut.String())
	}
	if !strings.Contains(errOut.String(), "invalid --status-fd") {
		t.Fatalf("expected invalid --status-fd error message, got %q", errOut.String())
	}
	if len(rt.recordedCalls()) != 0 {
		t.Fatalf("expected zero runtime calls on invalid --status-fd, got %d", len(rt.recordedCalls()))
	}

	// Open a valid pipe FD > 2 without CLOEXEC, validate it, and confirm CLOEXEC is set.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close() }()
	defer func() { _ = w2.Close() }()

	fd := int(w2.Fd())
	if fd <= 2 {
		t.Fatalf("unexpected pipe fd %d <= 2", fd)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		t.Fatalf("clear FD_CLOEXEC for test setup: %v", err)
	}
	if err := validateAndPrepareStatusFD(fd); err != nil {
		t.Fatalf("validateAndPrepareStatusFD(%d) failed: %v", fd, err)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("F_GETFD failed: %v", err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("expected FD_CLOEXEC set on status-fd %d, flags = %#x", fd, flags)
	}
}

// TestV053Batch7RemoteOnTrailingCmdAllHostsAndNDJSON verifies Item 5:
//   - Successful `work on --host --json -- CMD` preserves trailing command output
//     written to stderr while keeping stdout valid rewritten JSON.
//   - `--all-hosts` never appends duplicate raw ErrorEnvelope JSON to host_errors
//     or stderr warnings when a remote host fails with a structured CLIError.
//   - `--host --json --progress=json` filters plain-text SSH warnings/errors out
//     of the NDJSON stderr stream while capturing them for the final ErrorEnvelope.
func TestV053Batch7RemoteOnTrailingCmdAllHostsAndNDJSON(t *testing.T) {
	t.Run("work on --host --json -- CMD preserves trailing command stderr", func(t *testing.T) {
		t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))
		if shouldBufferRemoteStderr([]string{"on", "s1", "--json", "--", "echo", "hello"}) {
			t.Fatal("expected work on --json -- CMD not to buffer/suppress stderr")
		}
		if !shouldBufferRemoteStderr([]string{"on", "s1", "--detach", "--json"}) {
			t.Fatal("expected work on --detach --json without trailing command to keep buffering stderr")
		}

		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, stdout, stderr io.Writer) error {
			if !slices.Contains(args, "--") || !slices.Contains(args, "echo") {
				return fmt.Errorf("expected trailing command in args: %v", args)
			}
			// Remote `work on --json -- echo hello` routes command output to stderr and JSON to stdout.
			_, _ = io.WriteString(stderr, "hello from trailing command\n")
			_, _ = io.WriteString(stdout, `{"id":"sess-1","name":"s1","host":"local","status":"running"}`+"\n")
			return nil
		})
		code := app.execute([]string{"on", "s1", "--host", "remote-box", "--json", "--", "echo", "hello"})
		if code != ExitSuccess {
			t.Fatalf("work on --host --json -- echo failed (%d): %s", code, errOut.String())
		}
		if !strings.Contains(errOut.String(), "hello from trailing command") {
			t.Fatalf("expected trailing command output preserved on stderr, got %q", errOut.String())
		}
		var got map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &got); err != nil {
			t.Fatalf("invalid stdout JSON %q: %v", out.String(), err)
		}
		if got["host"] != "remote-box" {
			t.Fatalf("expected rewritten host=remote-box, got %v", got["host"])
		}
	})

	t.Run("--all-hosts does not duplicate JSON ErrorEnvelope in host_errors or warnings", func(t *testing.T) {
		hostsTOML := `
[hosts.broken-box]
ssh = "ssh-broken.invalid"
`
		configPath, rt := setupAllHostsTestEnv(t, hostsTOML)
		runtimes := map[string]containerRuntime{runtimeDocker: rt}

		remoteFn := func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, `{"error":{"code":"config_error","exit_code":2,"message":"work config not found; run work init"}}`+"\n")
			return ExitError{Code: ExitUsage, Err: errors.New("ssh exited with exit status 2")}
		}

		// JSON mode.
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		if code := app.execute([]string{"--config", configPath, "list", "--all-hosts", "--json"}); code != ExitSuccess {
			t.Fatalf("list --all-hosts --json failed (%d): %s", code, errOut.String())
		}
		var listOut allHostsListOutput
		if err := json.Unmarshal(out.Bytes(), &listOut); err != nil {
			t.Fatalf("unmarshal list --all-hosts --json: %v", err)
		}
		gotErr := listOut.HostErrors["broken-box"]
		if gotErr != "work config not found; run work init" {
			t.Fatalf("host_errors[broken-box] = %q, want exact message without duplicated JSON", gotErr)
		}
		if strings.Contains(gotErr, `{"error"`) {
			t.Fatalf("host_errors[broken-box] leaked duplicate JSON envelope: %q", gotErr)
		}

		// Text mode warning.
		out.Reset()
		errOut.Reset()
		appText := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		if code := appText.execute([]string{"--config", configPath, "list", "--all-hosts"}); code != ExitSuccess {
			t.Fatalf("list --all-hosts failed (%d): %s", code, errOut.String())
		}
		if strings.Contains(errOut.String(), `{"error"`) {
			t.Fatalf("text warning leaked duplicate JSON envelope: %q", errOut.String())
		}
		if !strings.Contains(errOut.String(), "broken-box") || !strings.Contains(errOut.String(), "work config not found; run work init") {
			t.Fatalf("unexpected text warning: %q", errOut.String())
		}
	})

	t.Run("--host --json --progress=json keeps stderr strictly valid NDJSON", func(t *testing.T) {
		t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, "Warning: Permanently added 'remote-box' (ED25519) to the list of known hosts.\n")
			_, _ = io.WriteString(stderr, `{"ts":"2026-12-15T00:00:00Z","phase":"image.check","status":"started","detail":"work-base"}`+"\n")
			_, _ = io.WriteString(stderr, "ssh: connect to host remote-box port 22: Operation timed out\n")
			return ExitError{Code: 255, Err: errors.New("ssh exited with exit status 255")}
		})

		code := app.execute([]string{"on", "p-sess", "--host", "remote-box", "--detach", "--json", "--progress=json"})
		if code != ExitRuntimeUnavailable {
			t.Fatalf("exit code = %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, errOut.String())
		}

		rawLines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
		if len(rawLines) != 2 {
			t.Fatalf("expected exactly 2 NDJSON lines (progress + error envelope), got %d:\n%s", len(rawLines), errOut.String())
		}
		var ev progressEvent
		if err := json.Unmarshal([]byte(rawLines[0]), &ev); err != nil {
			t.Fatalf("line 1 is not valid NDJSON progress event (%v): %q", err, rawLines[0])
		}
		if ev.Phase != progressPhaseImageCheck || ev.Status != progressStatusStarted {
			t.Fatalf("unexpected progress event: %+v", ev)
		}
		var env ErrorEnvelope
		if err := json.Unmarshal([]byte(rawLines[1]), &env); err != nil {
			t.Fatalf("line 2 is not valid NDJSON ErrorEnvelope (%v): %q", err, rawLines[1])
		}
		if env.Error.Code != ErrCodeTransportError || env.Error.ExitCode != ExitRuntimeUnavailable {
			t.Fatalf("unexpected ErrorEnvelope: %+v", env)
		}
		if !strings.Contains(env.Error.Message, "Operation timed out") {
			t.Fatalf("expected SSH diagnostic preserved in ErrorEnvelope message, got %q", env.Error.Message)
		}

		// Successful --progress=json with SSH Warning banner emits only valid JSON lines.
		out.Reset()
		errOut.Reset()
		appOK := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, "Warning: Permanently added 'remote-box'.\n")
			_, _ = io.WriteString(stderr, `{"ts":"2026-12-15T00:00:01Z","phase":"ready","status":"ok"}`+"\n")
			_, _ = io.WriteString(stdout, `{"id":"sess-2","name":"p-sess","host":"local","status":"running"}`+"\n")
			return nil
		})
		if code := appOK.execute([]string{"on", "p-sess", "--host", "remote-box", "--detach", "--json", "--progress=json"}); code != ExitSuccess {
			t.Fatalf("expected success, got %d (stderr=%q)", code, errOut.String())
		}
		okLines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
		if len(okLines) != 1 {
			t.Fatalf("expected 1 NDJSON line on success, got %d:\n%s", len(okLines), errOut.String())
		}
		if !json.Valid([]byte(okLines[0])) {
			t.Fatalf("stderr line is not valid JSON: %q", okLines[0])
		}
	})
}
