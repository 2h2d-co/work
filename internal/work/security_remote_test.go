package work

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGit256HookFilterDiffMergeNeutralization(t *testing.T) {
	keys := []string{
		"hook.x=y.command",
		"hook.x=y.event",
		"hook.MyHook=1.command",
		"hook.legacy",
		"filter.evil=1.clean",
		"diff.ext=1.command",
		"merge.drv=1.driver",
		"user.name",
	}
	pairs, err := buildGitNeutralizeConfigEntries(keys)
	if err != nil {
		t.Fatalf("buildGitNeutralizeConfigEntries: %v", err)
	}
	got := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		got[kv.Key] = kv.Value
	}
	want := map[string]string{
		"hook.x=y.command":      "",
		"hook.x=y.event":        "",
		"hook.x=y.enabled":      "false",
		"hook.MyHook=1.command": "",
		"hook.MyHook=1.event":   "",
		"hook.MyHook=1.enabled": "false",
		"hook.legacy":           "",
		"filter.evil=1.clean":   "",
		"filter.evil=1.smudge":  "",
		"filter.evil=1.process": "",
		"diff.ext=1.command":    "",
		"diff.ext=1.textconv":   "",
		"merge.drv=1.driver":    "",
	}
	for k, v := range want {
		if gv, ok := got[k]; !ok || gv != v {
			t.Errorf("neutralize[%q] = %q (present=%v), want %q", k, gv, ok, v)
		}
	}
	if _, ok := got["user.name"]; ok {
		t.Errorf("user.name must not be neutralized")
	}

	env, err := appendGitConfigEnv(safeGitEnv(), pairs)
	if err != nil {
		t.Fatalf("appendGitConfigEnv: %v", err)
	}
	if !slices.Contains(env, "GIT_NO_LAZY_FETCH=1") ||
		!slices.Contains(env, "GIT_PROTOCOL_FROM_USER=0") ||
		!slices.Contains(env, "GIT_NO_REPLACE_OBJECTS=1") ||
		!slices.Contains(env, "LC_ALL=C") {
		t.Errorf("safeGitEnv missing mandatory hardening vars: %v", env)
	}
	foundEqHook := false
	for _, e := range env {
		if strings.HasPrefix(e, "GIT_CONFIG_KEY_") && strings.HasSuffix(e, "=hook.x=y.command") {
			foundEqHook = true
		}
	}
	if !foundEqHook {
		t.Errorf("expected GIT_CONFIG_KEY_* preserving '=' in hook.x=y.command")
	}

	// Unrepresentable keys must fail closed.
	if _, err := buildGitNeutralizeConfigEntries([]string{"hook.bad\nkey.command"}); err == nil {
		t.Errorf("expected newline in hook key to fail closed")
	}

	// Live git command against repo with hostile hook/filter/diff/merge config must NOT execute canary.
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	canary := filepath.Join(tmp, "pwned")
	hostile := `
[hook "x=y"]
	command = touch ` + canary + `
	event = post-checkout
	event = pre-commit
[filter "evil=1"]
	clean = touch ` + canary + `
	smudge = touch ` + canary + `
[diff "evil=1"]
	command = touch ` + canary + `
	textconv = touch ` + canary + `
[diff]
	external = touch ` + canary + `
[merge "evil=1"]
	driver = touch ` + canary + `
`
	repoRoot, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repoRoot.Close() }()
	f, err := repoRoot.OpenFile(filepath.Join(".git", "config"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(hostile); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* filter=evil=1 diff=evil=1 merge=evil=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), repo, "checkout", "-B", "test-branch", "HEAD"); err != nil {
		t.Fatalf("hardened checkout failed: %v", err)
	}
	if _, err := runGitRaw(context.Background(), repo, "diff", "HEAD"); err != nil {
		t.Fatalf("hardened diff failed: %v", err)
	}
	if _, err := os.Lstat(canary); !os.IsNotExist(err) {
		t.Fatalf("HOSTILE CONFIG EXECUTED: canary %s exists", canary)
	}
}

func TestRemoteHostArgv64AndOptionalConfigSecurity(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("WORK_CONFIG", cfgPath)
	stateRoot := filepath.Join(tmp, "state")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"

[hosts.devbox]
target = "dev@remote-box"
forward_agent = true
`)

	// Adversarial argv containing single quotes, backslashes, bangs, newlines, $, spaces, empty string.
	adversarial := []string{
		"exec", "sess-1", "--", "sh", "-c",
		"echo 'it'\\''s' !hist $HOME `id`\nline2",
		"",
	}
	encoded, err := encodeArgv64(adversarial)
	if err != nil {
		t.Fatalf("encodeArgv64: %v", err)
	}
	for _, r := range encoded {
		isB64 := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '/' || r == '='
		if !isB64 {
			t.Fatalf("encoded argv64 contains non-base64 char %q in %q", r, encoded)
		}
	}
	decoded, err := decodeArgv64IfPresent([]string{"--argv64=" + encoded})
	if err != nil {
		t.Fatalf("decodeArgv64IfPresent: %v", err)
	}
	if !slices.Equal(decoded, adversarial) {
		t.Fatalf("decoded mismatch:\ngot:  %#v\nwant: %#v", decoded, adversarial)
	}

	// Verify --host alias resolution and verbatim forwarding through App.execute.
	var capturedHost string
	var capturedArgs []string
	var stdout, stderr bytes.Buffer
	app := &App{
		version:    "0.6.0-test",
		configPath: cfgPath,
		stdin:      strings.NewReader(""),
		out:        &stdout,
		errOut:     &stderr,
		remoteRunner: func(_ context.Context, host string, _ bool, args []string, _ io.Reader, _ io.Writer, _ io.Writer) error {
			capturedHost = host
			capturedArgs = slices.Clone(args)
			return nil
		},
	}
	rawArgs := append([]string{"--host", "devbox"}, adversarial...)
	if code := app.execute(rawArgs); code != ExitSuccess {
		t.Fatalf("--host devbox execute exit = %d, stderr=%s", code, stderr.String())
	}
	if capturedHost != "dev@remote-box" {
		t.Fatalf("capturedHost = %q, want dev@remote-box", capturedHost)
	}
	if !slices.Equal(capturedArgs, adversarial) {
		t.Fatalf("capturedArgs mismatch:\ngot:  %#v\nwant: %#v", capturedArgs, adversarial)
	}

	// Reject invalid --host values with ExitUsage (2).
	for _, badHost := range []string{"-oProxyCommand=evil", "bad host", "host\nname"} {
		stderr.Reset()
		if code := app.execute([]string{"--host", badHost, "list"}); code != ExitUsage {
			t.Errorf("--host %q exit = %d, want %d (stderr=%s)", badHost, code, ExitUsage, stderr.String())
		}
	}

	// Reject malformed --argv64 inputs with ExitUsage (2).
	for _, badArgs := range [][]string{
		{"--argv64"},
		{"--argv64", "!!!not-base64!!!"},
		{"--argv64", "bm90LWpzb24="},
		{"--argv64=W10=", "extra"},
	} {
		if _, err := decodeArgv64IfPresent(badArgs); err == nil || ExitCodeForError(err) != ExitUsage {
			t.Errorf("decodeArgv64IfPresent(%v) = %v, want ExitUsage", badArgs, err)
		}
	}

	// loadOptionalConfig MUST NOT swallow 0644 permissions or TOML syntax errors!
	cfgRoot, err := os.OpenRoot(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfgRoot.Close() }()
	if err := cfgRoot.Chmod("config.toml", 0o644); err != nil {
		t.Fatal(err)
	}
	if code := app.execute([]string{"--host", "devbox", "list"}); code != ExitUsage {
		t.Errorf("--host with 0644 config exit = %d, want %d", code, ExitUsage)
	}
	if code, _, _ := runTestApp(t, cfgPath, newFakeLifecycleRuntime(t), "image", "build"); code != ExitUsage {
		t.Errorf("image build with 0644 config exit = %d, want %d", code, ExitUsage)
	}

	// Restore 0600 and plant invalid TOML syntax -> must STILL return ExitUsage (2).
	if err := cfgRoot.Chmod("config.toml", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[container\nbroken = toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := app.execute([]string{"--host", "devbox", "list"}); code != ExitUsage {
		t.Errorf("--host with broken TOML config exit = %d, want %d", code, ExitUsage)
	}
	if code, _, _ := runTestApp(t, cfgPath, newFakeLifecycleRuntime(t), "image", "build"); code != ExitUsage {
		t.Errorf("image build with broken TOML config exit = %d, want %d", code, ExitUsage)
	}
}

func TestExtractHostAndConfigFlagEdgeCases(t *testing.T) {
	tmp := t.TempDir()
	customCfg := filepath.Join(tmp, "cfg", "custom.toml")
	stateRoot := filepath.Join(tmp, "state")
	writeTestWorkConfig(t, customCfg, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"

[hosts.custombox]
target = "alice@remote-box"
forward_agent = true
`)

	// Empty --host values must fail closed with ExitUsage (2), NEVER silently run locally.
	for _, argv := range [][]string{
		{"--host", "", "list"},
		{"--host=", "list"},
		{"--host", "   ", "list"},
		{"--host"},
		{"--config", "", "--host", "custombox", "list"},
		{"--config=", "--host", "custombox", "list"},
		{"--config"},
	} {
		var stdout, stderr bytes.Buffer
		ranRemote := false
		app := &App{
			version: "0.6.0-test",
			stdin:   strings.NewReader(""),
			out:     &stdout,
			errOut:  &stderr,
			remoteRunner: func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _ io.Writer, _ io.Writer) error {
				ranRemote = true
				return nil
			},
		}
		code := app.execute(argv)
		if code != ExitUsage {
			t.Errorf("execute(%v) exit = %d, want %d (stdout=%q stderr=%q)", argv, code, ExitUsage, stdout.String(), stderr.String())
		}
		if ranRemote {
			t.Errorf("execute(%v) unexpectedly invoked remoteRunner", argv)
		}
	}

	// Empty --host with --json emits a valid JSON error envelope.
	{
		var stdout, stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--host", "", "list", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != ExitUsage {
			t.Fatalf("--host '' --json exit = %d, want %d", code, ExitUsage)
		}
		var env ErrorEnvelope
		if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
			t.Fatalf("expected valid JSON error envelope on stderr, got %q: %v", stderr.String(), err)
		}
		if env.Error.ExitCode != ExitUsage {
			t.Fatalf("envelope exit_code = %d, want %d", env.Error.ExitCode, ExitUsage)
		}
	}

	// --config <path> --host <alias> resolves alias from custom config and strips --config from remote argv.
	for _, rawArgs := range [][]string{
		{"--config", customCfg, "--host", "custombox", "list", "--json"},
		{"--config=" + customCfg, "--host=custombox", "list", "--json"},
	} {
		var capturedHost string
		var capturedArgs []string
		var stdout, stderr bytes.Buffer
		app := &App{
			version: "0.6.0-test",
			stdin:   strings.NewReader(""),
			out:     &stdout,
			errOut:  &stderr,
			remoteRunner: func(_ context.Context, host string, _ bool, args []string, _ io.Reader, _ io.Writer, _ io.Writer) error {
				capturedHost = host
				capturedArgs = slices.Clone(args)
				return nil
			},
		}
		if code := app.execute(rawArgs); code != ExitSuccess {
			t.Fatalf("execute(%v) exit = %d, stderr=%s", rawArgs, code, stderr.String())
		}
		if capturedHost != "alice@remote-box" {
			t.Errorf("execute(%v) capturedHost = %q, want alice@remote-box", rawArgs, capturedHost)
		}
		if !slices.Equal(capturedArgs, []string{"list", "--json"}) {
			t.Errorf("execute(%v) capturedArgs = %#v, want [list --json]", rawArgs, capturedArgs)
		}
	}

	// Explicit missing --config with --host must fail closed with ExitUsage (2).
	{
		missingCfg := filepath.Join(tmp, "does-not-exist.toml")
		var stdout, stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--config", missingCfg, "--host", "custombox", "list", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != ExitUsage {
			t.Fatalf("missing explicit --config with --host exit = %d, want %d (stderr=%s)", code, ExitUsage, stderr.String())
		}
		var env ErrorEnvelope
		if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
			t.Fatalf("expected valid JSON error envelope, got %q: %v", stderr.String(), err)
		}
		if env.Error.Code != ErrCodeConfigError {
			t.Errorf("envelope code = %q, want %q", env.Error.Code, ErrCodeConfigError)
		}
	}

	// Do not consume --host or --config when passed as the value of another flag or after `--`.
	{
		host, hasHost, cfgP, hasCfg, rest, err := extractHostFlag([]string{"exec", "s1", "-e", "--host", "--", "--config", "foo"})
		if err != nil {
			t.Fatalf("extractHostFlag unexpected error: %v", err)
		}
		if hasHost || hasCfg || host != "" || cfgP != "" {
			t.Fatalf("unexpected extraction: host=%q hasHost=%v cfg=%q hasCfg=%v", host, hasHost, cfgP, hasCfg)
		}
		wantRest := []string{"exec", "s1", "-e", "--host", "--", "--config", "foo"}
		if !slices.Equal(rest, wantRest) {
			t.Fatalf("rest = %#v, want %#v", rest, wantRest)
		}
	}
	{
		host, hasHost, _, _, rest, err := extractHostFlag([]string{"fetch", "s1", "-f", "--host", "remote-box"})
		if err != nil {
			t.Fatalf("extractHostFlag fetch -f unexpected error: %v", err)
		}
		if !hasHost || host != "remote-box" {
			t.Fatalf("expected fetch -f not to swallow --host, got host=%q hasHost=%v", host, hasHost)
		}
		if !slices.Equal(rest, []string{"fetch", "s1", "-f"}) {
			t.Fatalf("rest = %#v, want [fetch s1 -f]", rest)
		}
	}
}

func TestArgv64NonUTF8RoundTripAndV1Compat(t *testing.T) {
	// Arbitrary non-UTF-8 byte sequences must round-trip bit-for-bit without U+FFFD corruption.
	nonUTF8 := string([]byte{0xff, 0xfe, 0x80, 0x01, 'o', 'k', 0xc0, 0xaf})
	original := []string{"exec", "sess-1", "--", "printf", nonUTF8, ""}
	encoded, err := encodeArgv64(original)
	if err != nil {
		t.Fatalf("encodeArgv64: %v", err)
	}
	decoded, err := decodeArgv64IfPresent([]string{"--argv64", encoded})
	if err != nil {
		t.Fatalf("decodeArgv64IfPresent: %v", err)
	}
	if !slices.Equal(decoded, original) {
		t.Fatalf("non-UTF-8 round-trip mismatch:\ngot:  %x\nwant: %x", decoded, original)
	}
	if !bytes.Equal([]byte(decoded[4]), []byte(nonUTF8)) {
		t.Fatalf("raw bytes corrupted: got %x, want %x", []byte(decoded[4]), []byte(nonUTF8))
	}

	// Backward compatibility with v1 JSON []string payloads.
	v1Raw, err := json.Marshal([]string{"list", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	v1Encoded := base64.StdEncoding.EncodeToString(v1Raw)
	v1Decoded, err := decodeArgv64IfPresent([]string{"--argv64", v1Encoded})
	if err != nil {
		t.Fatalf("v1 decode failed: %v", err)
	}
	if !slices.Equal(v1Decoded, []string{"list", "--json"}) {
		t.Fatalf("v1 decoded = %#v, want [list --json]", v1Decoded)
	}

	// Invalid v2 payloads must fail closed with ExitUsage.
	for _, rawPayload := range []string{
		`{"v":99,"b":[]}`,
		`{"v":2}`,
		`{"v":2,"b":["!!!not-b64!!!"]}`,
		`{"v":2,"b":[],"extra":1}`,
		`{"v":2,"b":[]} trailing`,
	} {
		b64 := base64.StdEncoding.EncodeToString([]byte(rawPayload))
		if _, decErr := decodeArgv64IfPresent([]string{"--argv64", b64}); decErr == nil || ExitCodeForError(decErr) != ExitUsage {
			t.Errorf("expected ExitUsage for malformed payload %s, got %v", rawPayload, decErr)
		}
	}
}

func TestRemoteSSHTransportErrorsAndTTYAllocation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("WORK_CONFIG", filepath.Join(tmp, "cfg", "missing-config.toml"))

	// 1. Missing `ssh` on PATH -> exit 5 (ExitRuntimeUnavailable), code transport_error, valid JSON envelope with --json.
	emptyBin := filepath.Join(tmp, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Run("missing-ssh-json", func(t *testing.T) {
		t.Setenv("PATH", emptyBin)
		var stdout, stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--host", "remote-box", "list", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != ExitRuntimeUnavailable {
			t.Fatalf("missing ssh exit = %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, stderr.String())
		}
		var env ErrorEnvelope
		if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
			t.Fatalf("expected valid JSON error envelope on stderr, got %q: %v", stderr.String(), err)
		}
		if env.Error.Code != ErrCodeTransportError || env.Error.ExitCode != ExitRuntimeUnavailable {
			t.Fatalf("unexpected envelope: %+v", env)
		}
	})
	t.Run("missing-ssh-plain", func(t *testing.T) {
		t.Setenv("PATH", emptyBin)
		var stdout, stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--host", "remote-box", "list"}, strings.NewReader(""), &stdout, &stderr)
		if code != ExitRuntimeUnavailable {
			t.Fatalf("missing ssh plain exit = %d, want %d", code, ExitRuntimeUnavailable)
		}
		if !strings.Contains(stderr.String(), "ssh not found on PATH") {
			t.Fatalf("expected error message on stderr, got %q", stderr.String())
		}
	})

	// 2. Stub `ssh` exiting 255 -> exit 5, code transport_error, single valid JSON envelope when --json is set.
	t.Run("ssh-exit-255-json", func(t *testing.T) {
		fakeBin := filepath.Join(tmp, "bin-255")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho 'ssh: connect to host remote-box port 22: Connection refused' >&2\nexit 255\n"
		writeTestExecutable(t, fakeBin, "ssh", script)
		t.Setenv("PATH", fakeBin)
		var stdout, stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--host", "remote-box", "list", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != ExitRuntimeUnavailable {
			t.Fatalf("ssh exit 255 -> exit = %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, stderr.String())
		}
		var env ErrorEnvelope
		if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
			t.Fatalf("expected single valid JSON envelope on stderr, got %q: %v", stderr.String(), err)
		}
		if env.Error.Code != ErrCodeTransportError || env.Error.ExitCode != ExitRuntimeUnavailable {
			t.Fatalf("unexpected envelope: %+v", env)
		}
		if !strings.Contains(env.Error.Message, "Connection refused") {
			t.Errorf("expected stderr detail in JSON message, got %q", env.Error.Message)
		}
	})

	// 3. Stub `ssh` propagating remote `work` non-255 exit (e.g. exit 3) keeps remote JSON envelope intact.
	t.Run("ssh-remote-exit-3-json", func(t *testing.T) {
		fakeBin := filepath.Join(tmp, "bin-3")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nprintf '%s\\n' '{\"error\":{\"code\":\"not_found\",\"exit_code\":3,\"message\":\"missing\"}}' >&2\nexit 3\n"
		writeTestExecutable(t, fakeBin, "ssh", script)
		t.Setenv("PATH", fakeBin)
		var stdout, stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--host", "remote-box", "status", "missing", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != ExitNotFound {
			t.Fatalf("ssh remote exit 3 -> exit = %d, want %d (stderr=%q)", code, ExitNotFound, stderr.String())
		}
		var env ErrorEnvelope
		if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
			t.Fatalf("expected single valid remote JSON envelope on stderr, got %q: %v", stderr.String(), err)
		}
		if env.Error.Code != ErrCodeNotFound || env.Error.ExitCode != ExitNotFound {
			t.Fatalf("unexpected envelope: %+v", env)
		}
	})

	// 4. Redirected stdout MUST NOT pass `-t` to ssh even when stdin is a file/terminal.
	t.Run("ssh-no-tty-when-stdout-redirected", func(t *testing.T) {
		fakeBin := filepath.Join(tmp, "bin-args")
		if err := os.MkdirAll(fakeBin, 0o700); err != nil {
			t.Fatal(err)
		}
		argsLog := filepath.Join(tmp, "ssh-args.txt")
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsLog + "'\nexit 0\n"
		writeTestExecutable(t, fakeBin, "ssh", script)
		t.Setenv("PATH", fakeBin)

		// Redirected stdout (pipe/file/buffer) must never allocate -t.
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()
		defer func() { _ = pw.Close() }()

		var stderr bytes.Buffer
		code := Execute("0.6.0-test", []string{"--host", "remote-box", "path", "s1"}, strings.NewReader(""), pw, &stderr)
		if code != ExitSuccess {
			t.Fatalf("ssh stub exit = %d, stderr=%s", code, stderr.String())
		}
		loggedBytes := readTestFileInDir(t, tmp, "ssh-args.txt")
		loggedArgs := splitLines(strings.TrimSpace(string(loggedBytes)))
		if slices.Contains(loggedArgs, "-t") {
			t.Fatalf("ssh must not receive -t when stdout is redirected, got args: %v", loggedArgs)
		}

		// Also verify shouldAllocateRemoteTTY directly with a real PTY master/slave when available.
		if ptmx, openErr := os.OpenFile("/dev/ptmx", os.O_RDWR, 0); openErr == nil {
			defer func() { _ = ptmx.Close() }()
			if shouldAllocateRemoteTTY(ptmx, pw, []string{"path", "s1"}) {
				t.Errorf("shouldAllocateRemoteTTY(pty, pipe) = true, want false")
			}
		}
	})

	// 5. Cancelled context propagates cleanly into executeContext (matching signal.NotifyContext).
	t.Run("cancelled-context-propagates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var stdout, stderr bytes.Buffer
		var gotCtxErr error
		app := &App{
			version: "0.6.0-test",
			stdin:   strings.NewReader(""),
			out:     &stdout,
			errOut:  &stderr,
			remoteRunner: func(runCtx context.Context, _ string, _ bool, _ []string, _ io.Reader, _ io.Writer, _ io.Writer) error {
				gotCtxErr = runCtx.Err()
				return runCtx.Err()
			},
		}
		code := app.executeContext(ctx, []string{"--host", "remote-box", "list"})
		if code == ExitSuccess || gotCtxErr == nil {
			t.Fatalf("expected cancelled context failure, got code=%d gotCtxErr=%v", code, gotCtxErr)
		}
	})
}
