package work

import (
	"bytes"
	"context"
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
