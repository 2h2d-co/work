package work

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiscoverHostCacheMountsNeverMountsHostMiseDataDir(t *testing.T) {
	home := t.TempDir()
	for _, sub := range []string{
		filepath.Join(".local", "share", "mise"),
		filepath.Join("Library", "Caches", "mise"),
		filepath.Join("Library", "pnpm", "store"),
		filepath.Join("Library", "Caches", "uv"),
		".npm",
		filepath.Join("go", "pkg", "mod"),
	} {
		if err := os.MkdirAll(filepath.Join(home, sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	stateRoot := filepath.Join(t.TempDir(), "state")
	mounts, env := discoverHostCacheMounts(cacheMountOptions{HostHome: home, StateRoot: stateRoot, GOOS: "darwin"})
	for _, m := range mounts {
		if strings.Contains(m.Source, filepath.Join(".local", "share", "mise")) {
			t.Fatalf("host MISE_DATA_DIR must never be mounted into Linux containers: %+v", m)
		}
	}
	for _, e := range env {
		if strings.HasPrefix(e, "MISE_DATA_DIR=") {
			t.Fatalf("discoverHostCacheMounts must not override MISE_DATA_DIR: %v", env)
		}
	}
	if !slices.Contains(env, "MISE_CACHE_DIR=/cache/mise") ||
		!slices.Contains(env, "PNPM_STORE_DIR=/cache/pnpm/store") ||
		!slices.Contains(env, "GOMODCACHE=/cache/go/pkg/mod") ||
		!slices.Contains(env, "GOCACHE=/cache/go/build") ||
		!slices.Contains(env, "UV_LINK_MODE=copy") {
		t.Fatalf("expected OS-safe cache env vars, got %v", env)
	}
}

func TestDiscoverHostCacheMountsUsesExplicitCacheRoot(t *testing.T) {
	cacheRoot := filepath.Join(t.TempDir(), "srv-cache")
	mounts, env := discoverHostCacheMounts(cacheMountOptions{HostHome: "/ignored", CacheRootOverride: cacheRoot, GOOS: "linux"})
	if len(mounts) != 1 || mounts[0].Source != cacheRoot || mounts[0].Target != containerCacheMountPoint || mounts[0].ReadOnly {
		t.Fatalf("expected writable root cache mount at %s, got %+v", containerCacheMountPoint, mounts)
	}
	for _, sub := range []string{
		"mise",
		filepath.Join("pnpm", "store"),
		"uv",
		"npm",
		filepath.Join("go", "pkg", "mod"),
		filepath.Join("go", "build"),
	} {
		if info, err := os.Stat(filepath.Join(cacheRoot, sub)); err != nil || !info.IsDir() {
			t.Fatalf("expected subdir %s under cache_root: err=%v", sub, err)
		}
	}
	if !slices.Contains(env, "MISE_CACHE_DIR=/cache/mise") ||
		!slices.Contains(env, "PNPM_STORE_DIR=/cache/pnpm/store") ||
		!slices.Contains(env, "UV_CACHE_DIR=/cache/uv") ||
		!slices.Contains(env, "NPM_CONFIG_CACHE=/cache/npm") ||
		!slices.Contains(env, "GOMODCACHE=/cache/go/pkg/mod") ||
		!slices.Contains(env, "GOCACHE=/cache/go/build") ||
		!slices.Contains(env, "UV_LINK_MODE=copy") {
		t.Fatalf("env = %v", env)
	}
}

func TestContainerUserForOS(t *testing.T) {
	if got := containerUserForOS(runtimeDocker, "linux", 1000, 1000); got != "1000:1000" {
		t.Fatalf("linux docker user = %q, want 1000:1000", got)
	}
	if got := containerUserForOS(runtimeDocker, "darwin", 501, 20); got != "" {
		t.Fatalf("darwin docker user = %q, want empty", got)
	}
	if got := containerUserForOS(runtimeApple, "darwin", 501, 20); got != "" {
		t.Fatalf("apple user = %q, want empty", got)
	}
}

func TestSanitizeGitConfigAndSSHPublicKeysOnly(t *testing.T) {
	hostHome := t.TempDir()
	sessionHome := t.TempDir()

	sshDir := filepath.Join(hostHome, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "git_signing.pub"), []byte("ssh-ed25519 AAAA test@example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte("github.com ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("PRIVATE KEY MUST NOT BE COPIED\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitDir := filepath.Join(hostHome, ".config", "git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hostGitCfg := `[user]
	name = Test User
	signingkey = ` + hostHome + `/.ssh/git_signing.pub
[core]
	excludesfile = ` + hostHome + `/.config/git/ignore
[gpg]
	format = ssh
[gpg "ssh"]
	program = /Applications/1Password.app/Contents/MacOS/op-ssh-sign
	allowedSignersFile = ` + hostHome + `/.config/git/allowed_signers
[credential "https://github.com"]
	helper = !` + hostHome + `/.local/share/mise/shims/gh auth git-credential
[hook "hk-pre-commit"]
	command = ~/.local/bin/mise x hk -- hk run pre-commit
`
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(hostGitCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "allowed_signers"), []byte("test@example ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	overrides, err := prepareGitAndSSHConfig(sessionHome, "/home/work", hostHome, []string{"/dev/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".ssh", "git_signing.pub")); err != nil {
		t.Fatalf("missing copied .pub key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".ssh", "known_hosts")); err != nil {
		t.Fatalf("missing copied known_hosts: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".ssh", "id_ed25519")); !os.IsNotExist(err) {
		t.Fatalf("private SSH key must NEVER be copied into session home")
	}

	sanitizedBytes, err := os.ReadFile(filepath.Clean(filepath.Join(sessionHome, ".config", "git", "config")))
	if err != nil {
		t.Fatal(err)
	}
	sanitized := string(sanitizedBytes)
	if strings.Contains(sanitized, hostHome) {
		t.Fatalf("sanitized git config still references host home:\n%s", sanitized)
	}
	if !strings.Contains(sanitized, "signingkey = /home/work/.ssh/git_signing.pub") {
		t.Fatalf("missing rewritten signingkey:\n%s", sanitized)
	}
	if !strings.Contains(sanitized, "allowedSignersFile = /home/work/.config/git/allowed_signers") {
		t.Fatalf("missing rewritten allowedSignersFile:\n%s", sanitized)
	}
	if !strings.Contains(sanitized, "helper = !gh auth git-credential") {
		t.Fatalf("missing rewritten gh credential helper:\n%s", sanitized)
	}
	if !strings.Contains(sanitized, "/usr/local/bin/mise x hk") {
		t.Fatalf("missing rewritten mise hook path:\n%s", sanitized)
	}
	if strings.Contains(sanitized, "op-ssh-sign") {
		t.Fatalf("macOS op-ssh-sign was not stripped:\n%s", sanitized)
	}
	env := formatGitConfigEnv(overrides)
	if !slices.Contains(env, "GIT_CONFIG_KEY_1=gpg.ssh.program") || !slices.Contains(env, "GIT_CONFIG_VALUE_1=ssh-keygen") {
		t.Fatalf("expected gpg.ssh.program=ssh-keygen override, got %v", env)
	}
}

func TestPrepareSessionHomeCreatesPiSessionsAndMountsTools(t *testing.T) {
	hostHome := t.TempDir()
	sessionHome := t.TempDir()

	for _, dir := range []string{
		filepath.Join(hostHome, ".pi", "agent"),
		filepath.Join(hostHome, ".gemini", "antigravity-cli", "bin"),
		filepath.Join(hostHome, ".codex", "skills"),
		filepath.Join(hostHome, ".claude", "projects", "-other-project"),
		filepath.Join(hostHome, ".claude", "sessions"),
		filepath.Join(hostHome, ".config", "gh"),
		filepath.Join(hostHome, ".azure"),
		filepath.Join(hostHome, ".config", ".wrangler"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []struct {
		path string
		body string
	}{
		{filepath.Join(hostHome, ".gemini", "oauth_creds.json"), `{"token":"ok"}`},
		{filepath.Join(hostHome, ".gemini", "antigravity-cli", "settings.json"), `{}`},
		{filepath.Join(hostHome, ".gemini", "antigravity-cli", "statusline.sh"), "#!/bin/sh\n"},
		{filepath.Join(hostHome, ".codex", "config.toml"), "model = \"x\"\n"},
		{filepath.Join(hostHome, ".codex", "hooks.json"), `{}`},
		{filepath.Join(hostHome, ".claude", "settings.json"), `{"theme":"dark"}`},
		{filepath.Join(hostHome, ".claude", "history.jsonl"), "secret\n"},
		{filepath.Join(hostHome, ".claude.json"), `{"ok":true}`},
		{filepath.Join(hostHome, ".pi", "agent", "settings.json"), `{"ok":true}`},
	} {
		if err := os.WriteFile(f.path, []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	enable := true
	tools := ToolsConfig{Azure: &enable, Cloudflare: &enable}
	mounts, _, err := prepareSessionHomeAndMounts(tools, sessionHome, "/home/work", "/dev/brand-new-ws", hostHome, []string{"/dev/brand-new-ws"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	piKey := projectKeyForPath("/dev/brand-new-ws")
	wantHostPiSessions := filepath.Join(hostHome, ".pi", "agent", "sessions", piKey)
	if _, err := os.Stat(wantHostPiSessions); err != nil {
		t.Fatalf("expected brand-new host Pi sessions dir to be created: %v", err)
	}
	claudeKey := claudeProjectKeyForPath("/dev/brand-new-ws")
	if claudeKey != "-dev-brand-new-ws" {
		t.Fatalf("claudeKey = %q, want -dev-brand-new-ws", claudeKey)
	}
	wantHostClaudeProj := filepath.Join(hostHome, ".claude", "projects", claudeKey)
	if _, err := os.Stat(wantHostClaudeProj); err != nil {
		t.Fatalf("expected host Claude project dir to be created: %v", err)
	}

	// Verify copied files (NOT single-file bind-mounted) and excluded Claude ephemeral state.
	if _, err := os.Stat(filepath.Join(sessionHome, ".gemini", "oauth_creds.json")); err != nil {
		t.Fatalf("expected copied oauth_creds.json in session home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".claude.json")); err != nil {
		t.Fatalf("expected copied .claude.json in session home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".claude", "settings.json")); err != nil {
		t.Fatalf("expected copied ~/.claude/settings.json in session home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".claude", "history.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("Claude history.jsonl must not be copied into session home")
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".claude", "projects", "-other-project")); !os.IsNotExist(err) {
		t.Fatalf("other Claude project sessions must not be copied into session home")
	}

	targets := make(map[string]mountSpec, len(mounts))
	for _, m := range mounts {
		targets[m.Target] = m
	}
	if _, ok := targets["/home/work/.pi/agent/sessions/"+piKey]; !ok {
		t.Fatalf("missing Pi sessions mount: %+v", mounts)
	}
	if agyMount, ok := targets["/home/work/.gemini/antigravity-cli"]; !ok || agyMount.ReadOnly {
		t.Fatalf("expected writable agy mount for SQLite WAL, got %+v", mounts)
	}
	for _, roTarget := range []string{
		"/home/work/.gemini/antigravity-cli/settings.json",
		"/home/work/.gemini/antigravity-cli/statusline.sh",
		"/home/work/.gemini/antigravity-cli/bin",
	} {
		if m, ok := targets[roTarget]; !ok || !m.ReadOnly {
			t.Fatalf("expected read-only agy overlay %s, got %+v", roTarget, mounts)
		}
	}
	if _, ok := targets["/home/work/.gemini/oauth_creds.json"]; ok {
		t.Fatalf("oauth_creds.json must be copied, not single-file bind-mounted: %+v", mounts)
	}
	if codexMount, ok := targets["/home/work/.codex"]; !ok || codexMount.ReadOnly {
		t.Fatalf("expected writable codex mount for SQLite WAL, got %+v", mounts)
	}
	for _, roTarget := range []string{
		"/home/work/.codex/config.toml",
		"/home/work/.codex/hooks.json",
		"/home/work/.codex/skills",
	} {
		if m, ok := targets[roTarget]; !ok || !m.ReadOnly {
			t.Fatalf("expected read-only codex overlay %s, got %+v", roTarget, mounts)
		}
	}
	if _, ok := targets["/home/work/.claude"]; ok {
		t.Fatalf("host ~/.claude must not be bind-mounted wholesale: %+v", mounts)
	}
	if _, ok := targets["/home/work/.claude.json"]; ok {
		t.Fatalf("~/.claude.json must be copied, not single-file bind-mounted: %+v", mounts)
	}
	if claudeProj, ok := targets["/home/work/.claude/projects/"+claudeKey]; !ok || claudeProj.ReadOnly {
		t.Fatalf("expected writable scoped Claude project mount, got %+v", mounts)
	}
	if ghMount, ok := targets["/home/work/.config/gh"]; !ok || !ghMount.ReadOnly {
		t.Fatalf("expected read-only gh mount, got %+v", mounts)
	}
	if _, ok := targets["/home/work/.azure"]; !ok {
		t.Fatalf("missing opt-in azure mount: %+v", mounts)
	}
	if _, ok := targets["/home/work/.config/.wrangler"]; !ok {
		t.Fatalf("missing opt-in wrangler mount: %+v", mounts)
	}
}

func TestSanitizeMiseConfigForContainerFiltersMacOnlyAndIncompatiblePlatforms(t *testing.T) {
	raw := `
[settings]
lockfile = true
locked = true
minimum_release_age = "7d"

[settings.self_update]
auto = true

[settings.aqua]
baked_registry = false

[tool_alias]
pi = "npm:@earendil-works/pi-coding-agent"
age-plugin-se = "github:remko/age-plugin-se"

[tools]
node = "24"
go = "1"
age-plugin-se = "latest"
"github:2h2d-co/cage" = { version = "0.0.17", minimum_release_age = "0d" }
hk = { version = "latest", postinstall = "hk install --global --mise" }
pi = [
  { version = "1.9.1", minimum_release_age = "0d", postinstall = "bash host-script.sh" },
]
java = ["corretto-11", "corretto-21"]

[tools."http:zim-tools"]
version = "3.8.0"
[tools."http:zim-tools".platforms]
macos-arm64 = { url = "https://example.test/mac.tar.gz" }
linux-x64 = { url = "https://example.test/x64.tar.gz" }

[tools."http:kiwix-tools"]
version = "3.8.2"
[tools."http:kiwix-tools".platforms]
linux-arm64 = { url = "https://example.test/arm64.tar.gz" }
linux-x64 = { url = "https://example.test/x64.tar.gz" }
`
	sanitizedBytes, err := sanitizeMiseConfigForContainer([]byte(raw), []string{"java"}, "linux-arm64")
	if err != nil {
		t.Fatal(err)
	}
	out := string(sanitizedBytes)
	for _, forbidden := range []string{"age-plugin-se", "2h2d-co/cage", "zim-tools", "postinstall", "corretto-11"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("sanitized mise config should not contain %q:\n%s", forbidden, out)
		}
	}
	for _, required := range []string{"node = '24'", "go = '1'", "kiwix-tools", "auto = false", "locked = false", "baked_registry = true"} {
		if !strings.Contains(out, required) {
			t.Fatalf("sanitized mise config missing %q:\n%s", required, out)
		}
	}
}

func TestStageMiseBuildContextCopiesLockfileAndLocksSidecarDir(t *testing.T) {
	srcDir := t.TempDir()
	cfgPath := filepath.Join(srcDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[tools]\nnode = \"24\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "mise.lock"), []byte("lockfile_version = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(srcDir, "locks", "pipx-modal", "1.7.0~abc")
	if err := os.MkdirAll(filepath.Dir(sidecar), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("locked-sidecar\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctxDir := t.TempDir()
	if err := stageMiseBuildContext(ctxDir, cfgPath, nil); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		filepath.Join("mise-context", "config.toml"),
		filepath.Join("mise-context", "mise.lock"),
		filepath.Join("mise-context", "locks", "pipx-modal", "1.7.0~abc"),
	} {
		if _, err := os.Stat(filepath.Join(ctxDir, rel)); err != nil {
			t.Fatalf("expected staged file %s: %v", rel, err)
		}
	}
}

func TestWorkspaceAndHostAliasesAndPrune(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "org-ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "app"))

	cfgContent := `[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
ssh = true
read_only_root = true

[state]
root = "~/.local/state/work"

[hosts.prod-node]
ssh = "remote-box"
forward_agent = true
runtime = "docker"

[workspaces.myorg]
path = "` + wsRoot + `"
repos = ["app"]

[workspaces.remote-org]
path = "~/dev/2h2d-co"
host = "prod-node"
repos = ["work"]
`
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	var remoteHost string
	var remoteArgs []string
	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker},
			func(_ context.Context, host string, _ bool, rArgs []string, _ io.Reader, _, _ io.Writer) error {
				remoteHost = host
				remoteArgs = slices.Clone(rArgs)
				return nil
			})
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	// Shorthand remote alias: `work on remote-org/fix-auth --detach --json`
	if _, err := runCLI("on", "remote-org/fix-auth", "--detach", "--json"); err != nil {
		t.Fatal(err)
	}
	if remoteHost != "remote-box" {
		t.Fatalf("remoteHost = %q, want remote-box", remoteHost)
	}
	if !slices.Equal(remoteArgs, prependClientProtocolArgs([]string{"on", "fix-auth", "--workspace", "~/dev/2h2d-co", "--repos", "work", "--runtime", "docker", "--detach", "--json"})) {
		t.Fatalf("remoteArgs = %#v", remoteArgs)
	}

	// Shorthand local alias: `work on myorg/feat-1 --detach --json`
	onOut, err := runCLI("on", "myorg/feat-1", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}
	if created.Name != "feat-1" || !slices.Equal(created.AttachedRepos, []string{"app"}) {
		t.Fatalf("created from alias = %+v", created)
	}

	// Missing container alone MUST NOT be pruned (work resume recreates it safely).
	delete(fakeDocker.states, created.ContainerName)
	missingContainerOut, err := runCLI("prune", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var missingContainerReport pruneJSONOutput
	if err := json.Unmarshal([]byte(missingContainerOut), &missingContainerReport); err != nil {
		t.Fatal(err)
	}
	if len(missingContainerReport.Items) != 0 {
		t.Fatalf("missing container must NOT be pruned, got %+v", missingContainerReport)
	}

	// Simulate missing workspace directory and verify `work prune --dry-run` + `work prune`.
	if err := os.RemoveAll(created.WorkspacePath); err != nil {
		t.Fatal(err)
	}
	dryOut, err := runCLI("prune", "--dry-run", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var dryReport pruneJSONOutput
	if err := json.Unmarshal([]byte(dryOut), &dryReport); err != nil {
		t.Fatal(err)
	}
	if !dryReport.DryRun || len(dryReport.Items) != 1 || dryReport.Items[0].Pruned || dryReport.Items[0].Reason != "workspace directory missing" {
		t.Fatalf("dry prune report = %+v", dryReport)
	}

	pruneOut, err := runCLI("prune", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var pruneReport pruneJSONOutput
	if err := json.Unmarshal([]byte(pruneOut), &pruneReport); err != nil {
		t.Fatal(err)
	}
	if pruneReport.DryRun || len(pruneReport.Items) != 1 || !pruneReport.Items[0].Pruned {
		t.Fatalf("prune report = %+v", pruneReport)
	}
	listOut, err := runCLI("list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(listOut) != "[]" {
		t.Fatalf("expected empty list after prune, got %q", listOut)
	}
}
