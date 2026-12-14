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
	"strconv"
	"strings"
	"testing"
)

func TestV051ExecStatusFDDisambiguatesExitCodes(t *testing.T) {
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

	runCLI := func(remoteFn remoteRunnerFunc, args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI(nil, "init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runCLI(nil, "on", "status-sess", "--workspace", repoDir, "--detach", "--json"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}

	runExecWithStatusFD := func(remoteFn remoteRunnerFunc, extraArgs ...string) (int, execStatusMessage, string) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()

		fdArg := strconv.FormatUint(uint64(w.Fd()), 10)
		args := append([]string{"exec", "--status-fd", fdArg}, extraArgs...)
		code, _, _ := runCLI(remoteFn, args...)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		var status execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(raw), &status); err != nil {
			t.Fatalf("invalid status-fd JSON %q: %v", string(raw), err)
		}
		return code, status, string(raw)
	}

	// 1. Container command runs and exits 5 -> kind="command", command_exit_code=5, work_exit_code=0,
	//    while raw process exit code remains 5.
	fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 5, Err: errors.New("docker exited with exit status 5")}
	}
	exitCode, status, raw := runExecWithStatusFD(nil, "status-sess", "--", "sh", "-c", "exit 5")
	if exitCode != 5 {
		t.Fatalf("command exit 5 process code = %d, want 5", exitCode)
	}
	if status.Kind != "command" || status.CommandExitCode == nil || *status.CommandExitCode != 5 || status.WorkExitCode != 0 {
		t.Fatalf("unexpected command-exit status payload %s: %+v", raw, status)
	}
	if status.ErrorCode != "" || status.Message != "" {
		t.Fatalf("command status should not set error fields: %s", raw)
	}

	// 2. Container command runs and exits 0 -> kind="command", command_exit_code=0, work_exit_code=0.
	fakeDocker.execHandler = nil
	exitCode, status, raw = runExecWithStatusFD(nil, "status-sess", "--", "true")
	if exitCode != ExitSuccess {
		t.Fatalf("command exit 0 process code = %d, want 0", exitCode)
	}
	if status.Kind != "command" || status.CommandExitCode == nil || *status.CommandExitCode != 0 || status.WorkExitCode != 0 {
		t.Fatalf("unexpected success status payload %s: %+v", raw, status)
	}

	// 3. work fails before/outside the command with exit 5 (runtime_unavailable) ->
	//    kind="work_error", work_exit_code=5, error_code="runtime_unavailable", no command_exit_code.
	fakeDocker.availableErr = errors.New("docker daemon unavailable")
	exitCode, status, raw = runExecWithStatusFD(nil, "status-sess", "--", "true")
	fakeDocker.availableErr = nil
	if exitCode != ExitRuntimeUnavailable {
		t.Fatalf("runtime unavailable process code = %d, want %d", exitCode, ExitRuntimeUnavailable)
	}
	if status.Kind != "work_error" || status.CommandExitCode != nil || status.WorkExitCode != ExitRuntimeUnavailable || status.ErrorCode != ErrCodeRuntimeUnavailable {
		t.Fatalf("unexpected work_error status payload %s: %+v", raw, status)
	}
	if !strings.Contains(status.Message, "docker daemon unavailable") {
		t.Fatalf("expected runtime error message in status payload, got %q", status.Message)
	}

	// 4. Remote --host keeps --status-fd local (does not forward flag) and classifies remote outcomes.
	var forwardedArgs []string
	exitCode, status, raw = runExecWithStatusFD(func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, _, _ io.Writer) error {
		forwardedArgs = slices.Clone(args)
		return ExitError{Code: 5, Err: errors.New("ssh exited with exit status 5")}
	}, "--host", "remote-box", "status-sess", "--", "sh", "-c", "exit 5")
	if exitCode != 5 {
		t.Fatalf("remote command exit 5 code = %d, want 5", exitCode)
	}
	if slices.Contains(forwardedArgs, "--status-fd") {
		t.Fatalf("--status-fd must not be forwarded to remote host: %#v", forwardedArgs)
	}
	if status.Kind != "command" || status.CommandExitCode == nil || *status.CommandExitCode != 5 || status.WorkExitCode != 0 {
		t.Fatalf("unexpected remote command status payload %s: %+v", raw, status)
	}

	// 5. Negative --status-fd is rejected with ExitUsage.
	if code, _, _ := runCLI(nil, "exec", "--status-fd", "-1", "status-sess", "--", "true"); code != ExitUsage {
		t.Fatalf("negative --status-fd code = %d, want %d", code, ExitUsage)
	}
}

func TestV051SSHControlMasterMultiplexing(t *testing.T) {
	args, err := buildSSHCommandArgsWithOptions("remote-box", true, true, []string{"status", "--json"})
	if err != nil {
		t.Fatalf("buildSSHCommandArgsWithOptions failed: %v", err)
	}

	wantPrefix := []string{"-o", "ControlMaster=auto", "-o", "ControlPersist=60s", "-o"}
	if len(args) < 6 || !slices.Equal(args[:5], wantPrefix) {
		t.Fatalf("unexpected ssh multiplexing prefix in %#v", args)
	}
	controlOpt := args[5]
	if !strings.HasPrefix(controlOpt, "ControlPath=") || !strings.HasSuffix(controlOpt, string(filepath.Separator)+"%C") {
		t.Fatalf("unexpected ControlPath option %q", controlOpt)
	}
	controlPath := strings.TrimPrefix(controlOpt, "ControlPath=")
	controlDir := filepath.Dir(controlPath)

	// Verify directory permissions and ownership via Lstat and ensurePrivateDir.
	info, err := os.Lstat(controlDir)
	if err != nil {
		t.Fatalf("lstat ssh control dir %s: %v", controlDir, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("ssh control dir %s must be a real directory, mode=%v", controlDir, info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("ssh control dir %s perm = %04o, want 0700", controlDir, perm)
	}
	if err := ensurePrivateDir(controlDir, "ssh control directory"); err != nil {
		t.Fatalf("ensurePrivateDir(%s) failed: %v", controlDir, err)
	}

	// Verify expanded OpenSSH control socket path (+ 40-char %C + 17-char OpenSSH mux suffix)
	// fits well within macOS's 104-byte sockaddr_un.sun_path limit.
	if maxSocketLen := len(controlDir) + 1 + 40 + 17; maxSocketLen >= 104 {
		t.Fatalf("ssh control socket path too long for macOS sun_path: dir=%q expanded_len=%d", controlDir, maxSocketLen)
	}

	// Verify host options follow the ControlMaster options.
	wantTail := []string{"-t", "-A", "--", "remote-box", "work 'status' '--json'"}
	if !slices.Equal(args[6:], wantTail) {
		t.Fatalf("ssh args tail = %#v, want %#v", args[6:], wantTail)
	}
}

func TestV051RemoteJSONErrorNoDoubleEnvelope(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	remotePayload := `{"error":{"code":"not_found","exit_code":3,"message":"session \"missing\" not found"}}` + "\n"

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, remotePayload)
		return ExitError{Code: ExitNotFound, Err: errors.New("ssh exited with exit status 3")}
	})

	exitCode := app.execute([]string{"status", "missing", "--host", "remote-box", "--json"})
	if exitCode != ExitNotFound {
		t.Fatalf("exitCode = %d, want %d", exitCode, ExitNotFound)
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on remote error, got %q", out.String())
	}

	// Verify stderr contains EXACTLY ONE valid JSON ErrorEnvelope (json.Unmarshal rejects two objects).
	rawErr := strings.TrimSpace(errOut.String())
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(rawErr), &env); err != nil {
		t.Fatalf("stderr is not a single valid JSON ErrorEnvelope (%v):\n%s", err, errOut.String())
	}
	if env.Error.Code != ErrCodeNotFound || env.Error.ExitCode != ExitNotFound || env.Error.Message != `session "missing" not found` {
		t.Fatalf("unexpected ErrorEnvelope: %+v", env)
	}

	// Also confirm ExecuteC returns an IsAlreadyReportedError sentinel (the guard used by main.go).
	out.Reset()
	errOut.Reset()
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{"status", "missing", "--host", "remote-box", "--json"})
	_, cmdErr := cmd.ExecuteC()
	if !IsAlreadyReportedError(cmdErr) {
		t.Fatalf("expected IsAlreadyReportedError(cmdErr) == true, got %T: %v", cmdErr, cmdErr)
	}
	if ExitCodeForError(cmdErr) != ExitNotFound {
		t.Fatalf("ExitCodeForError(cmdErr) = %d, want %d", ExitCodeForError(cmdErr), ExitNotFound)
	}

	// Verify plain SSH transport failure (exit 255, no remote ErrorEnvelope) exits 5
	// with a single strictly valid JSON ErrorEnvelope and no raw SSH noise on stderr.
	out.Reset()
	errOut.Reset()
	appTransport := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "ssh: connect to host remote-box: Connection refused\n")
		return ExitError{Code: 255, Err: errors.New("ssh exited with exit status 255")}
	})
	transportCode := appTransport.execute([]string{"list", "--host", "remote-box", "--json"})
	if transportCode != ExitRuntimeUnavailable {
		t.Fatalf("transportCode = %d, want %d", transportCode, ExitRuntimeUnavailable)
	}
	var transportEnv ErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(errOut.String())), &transportEnv); err != nil {
		t.Fatalf("expected strictly valid single JSON ErrorEnvelope on SSH 255 (%v), got %q", err, errOut.String())
	}
	if transportEnv.Error.Code != ErrCodeTransportError || transportEnv.Error.ExitCode != ExitRuntimeUnavailable {
		t.Fatalf("unexpected transport ErrorEnvelope: %+v", transportEnv)
	}
	if !strings.Contains(transportEnv.Error.Message, "Connection refused") {
		t.Fatalf("expected SSH diagnostic in transport ErrorEnvelope message, got %q", transportEnv.Error.Message)
	}
}
