package work

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestTrustUntrustAndHashInvalidation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	workTOMLPath := filepath.Join(repo, "work.toml")
	initialTOML := `init = ["echo hello-init"]` + "\n"
	if err := os.WriteFile(workTOMLPath, []byte(initialTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	// 1. Untrusted work.toml with init command MUST be blocked before starting any container.
	if _, err := runCLI("on", "untrusted-1", "--workspace", repo, "--detach"); err == nil {
		t.Fatal("expected untrusted work.toml to be rejected")
	} else if !strings.Contains(err.Error(), "untrusted work.toml at") || !strings.Contains(err.Error(), "run 'work trust ") {
		t.Fatalf("unexpected untrusted error: %v", err)
	}
	if len(fakeDocker.startedSpecs) != 0 {
		t.Fatalf("untrusted work.toml must not start a container, got %d starts", len(fakeDocker.startedSpecs))
	}

	// 2. Trust the repo and verify JSON output and --list output.
	trustOut, err := runCLI("trust", repo, "--json")
	if err != nil {
		t.Fatalf("work trust failed: %v", err)
	}
	var trusted trustedConfigRecord
	if err := json.Unmarshal([]byte(trustOut), &trusted); err != nil {
		t.Fatalf("decode trust json %q: %v", trustOut, err)
	}
	canonicalTOML, err := evalSymlinksOrAbs(workTOMLPath)
	if err != nil {
		t.Fatal(err)
	}
	if trusted.Path != canonicalTOML {
		t.Fatalf("trusted path = %q, want %q", trusted.Path, canonicalTOML)
	}
	if trusted.SHA256 != sha256Hex([]byte(initialTOML)) {
		t.Fatalf("trusted sha256 = %q, want %q", trusted.SHA256, sha256Hex([]byte(initialTOML)))
	}

	listJSON, err := runCLI("trust", "--list", "--json")
	if err != nil {
		t.Fatalf("work trust --list --json failed: %v", err)
	}
	var listed []trustedConfigRecord
	if err := json.Unmarshal([]byte(listJSON), &listed); err != nil {
		t.Fatalf("decode trust list json %q: %v", listJSON, err)
	}
	if len(listed) != 1 || listed[0].Path != canonicalTOML || listed[0].SHA256 != trusted.SHA256 {
		t.Fatalf("trust --list --json = %+v", listed)
	}

	listText, err := runCLI("trust", "--list")
	if err != nil {
		t.Fatalf("work trust --list failed: %v", err)
	}
	if !strings.Contains(listText, canonicalTOML) || !strings.Contains(listText, trusted.SHA256) {
		t.Fatalf("trust --list text = %q", listText)
	}

	// 3. Trusted repo now runs work on and executes init command.
	if _, err := runCLI("on", "trusted-1", "--workspace", repo, "--detach"); err != nil {
		t.Fatalf("expected trusted work.toml to succeed, got: %v", err)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected 1 container start, got %d", len(fakeDocker.startedSpecs))
	}
	sawInit := false
	for _, execSpec := range fakeDocker.execSpecs {
		if slices.Contains(execSpec.Command, "echo hello-init") {
			sawInit = true
		}
	}
	if !sawInit {
		t.Fatalf("expected init command to execute after trust, execSpecs=%+v", fakeDocker.execSpecs)
	}

	// 4. Modifying work.toml invalidates trust until re-trusted.
	mutatedTOML := `init = ["echo mutated-init"]` + "\n"
	if err := os.WriteFile(workTOMLPath, []byte(mutatedTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("on", "mutated-1", "--workspace", repo, "--detach"); err == nil {
		t.Fatal("expected modified work.toml to be rejected until re-trusted")
	} else if !strings.Contains(err.Error(), "untrusted work.toml at") {
		t.Fatalf("unexpected modified error: %v", err)
	}

	// 5. Re-trust allows the modified work.toml, and untrust revokes it.
	if _, err := runCLI("trust", repo); err != nil {
		t.Fatalf("re-trust failed: %v", err)
	}
	if _, err := runCLI("on", "mutated-2", "--workspace", repo, "--detach"); err != nil {
		t.Fatalf("expected re-trusted work.toml to succeed, got: %v", err)
	}

	untrustOut, err := runCLI("untrust", repo, "--json")
	if err != nil {
		t.Fatalf("work untrust failed: %v", err)
	}
	var untrusted untrustJSONOutput
	if err := json.Unmarshal([]byte(untrustOut), &untrusted); err != nil {
		t.Fatalf("decode untrust json %q: %v", untrustOut, err)
	}
	if !untrusted.Removed || untrusted.Path != canonicalTOML {
		t.Fatalf("untrust json = %+v", untrusted)
	}

	afterUntrustList, err := runCLI("trust", "--list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(afterUntrustList) != "[]" {
		t.Fatalf("expected empty trust list after untrust, got %q", afterUntrustList)
	}
	if _, err := runCLI("on", "after-untrust", "--workspace", repo, "--detach"); err == nil {
		t.Fatal("expected untrusted work.toml to be rejected after work untrust")
	}

	// 6. Custom containerfile and custom [deps] command also require trust.
	cfPath := filepath.Join(repo, "Custom.Containerfile")
	if err := os.WriteFile(cfPath, []byte("FROM debian:13-slim\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfTOML := "[container]\ncontainerfile = \"Custom.Containerfile\"\n"
	if err := os.WriteFile(workTOMLPath, []byte(cfTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("on", "cf-untrusted", "--workspace", repo, "--detach"); err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected untrusted containerfile work.toml error, got %v", err)
	}

	depsTOML := "[deps.targets.app]\nlockfile = \"package-lock.json\"\ncommand = \"echo custom-install\"\n"
	if err := os.WriteFile(workTOMLPath, []byte(depsTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("on", "deps-untrusted", "--workspace", repo, "--detach"); err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected untrusted custom deps command error, got %v", err)
	}

	// 7. Non-executable work.toml (e.g. copy_ignored / cpus / ssh=false only) does NOT require trust.
	safeTOML := "copy_ignored = [\".env.example\"]\n[container]\ncpus = 2\nssh = false\n"
	if err := os.WriteFile(workTOMLPath, []byte(safeTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("on", "safe-config", "--workspace", repo, "--detach"); err != nil {
		t.Fatalf("expected non-executable work.toml to succeed without trust, got: %v", err)
	}
}

func TestTrustConfigPathsAutoTrust(t *testing.T) {
	base := t.TempDir()
	trustedRoot := filepath.Join(base, "org")
	siblingRoot := filepath.Join(base, "org-untrusted")
	trustedRepo := filepath.Join(trustedRoot, "svc")
	siblingRepo := filepath.Join(siblingRoot, "svc")
	initTestGitRepoAt(t, trustedRepo)
	initTestGitRepoAt(t, siblingRepo)

	initTOML := `init = ["echo auto-trusted"]` + "\n"
	if err := os.WriteFile(filepath.Join(trustedRepo, "work.toml"), []byte(initTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingRepo, "work.toml"), []byte(initTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(base, "state")
	configPath := filepath.Join(base, "cfg", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgContent := `[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
ssh = true
read_only_root = true

[state]
root = "` + filepath.ToSlash(stateRoot) + `"

[trust]
paths = ["` + filepath.ToSlash(trustedRoot) + `"]
`
	if err := os.WriteFile(configPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	runCLI := func(args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		return root.Execute()
	}

	if err := runCLI("on", "auto-ok", "--workspace", trustedRepo, "--detach"); err != nil {
		t.Fatalf("expected repo under [trust] paths to be auto-trusted, got: %v", err)
	}
	if err := runCLI("on", "sibling-fail", "--workspace", siblingRepo, "--detach"); err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected sibling prefix-similar path to remain untrusted, got: %v", err)
	}
}

func TestBuiltinProfilesOverridesExtendsAndCycles(t *testing.T) {
	globalCfg := &Config{
		Container: ContainerConfig{
			Runtime:      runtimeDocker,
			BaseImage:    defaultBuiltImage,
			Shell:        "/bin/bash",
			SSH:          true,
			ReadOnlyRoot: true,
		},
		State: StateConfig{Root: filepath.Join(t.TempDir(), "state")},
	}

	// Built-in trusted.
	trusted, err := resolveProfile(globalCfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if trusted.Name != profileTrusted || !trusted.SSH || trusted.Network != networkDefault || trusted.ReadOnlyWorkspace {
		t.Fatalf("trusted profile = %+v", trusted)
	}
	if !trusted.Tools.PiEnabled() || !trusted.Tools.GHEnabled() || trusted.Tools.AzureEnabled() || trusted.Tools.CloudflareEnabled() {
		t.Fatalf("trusted tools = %+v", trusted.Tools)
	}

	// Built-in restricted.
	restricted, err := resolveProfile(globalCfg, profileRestricted)
	if err != nil {
		t.Fatal(err)
	}
	if restricted.SSH || restricted.Network != networkDefault || restricted.ReadOnlyWorkspace || restricted.Isolation != isolationPrivate {
		t.Fatalf("restricted profile = %+v", restricted)
	}
	if !restricted.Tools.PiEnabled() || !restricted.Tools.AgyEnabled() || !restricted.Tools.CodexEnabled() || !restricted.Tools.ClaudeEnabled() {
		t.Fatalf("restricted should keep coding agents enabled: %+v", restricted.Tools)
	}
	if restricted.Tools.GHEnabled() || restricted.Tools.AzureEnabled() || restricted.Tools.CloudflareEnabled() {
		t.Fatalf("restricted should disable gh/azure/cloudflare: %+v", restricted.Tools)
	}

	// Built-in review.
	review, err := resolveProfile(globalCfg, profileReview)
	if err != nil {
		t.Fatal(err)
	}
	if review.SSH || review.Network != networkNone || !review.ReadOnlyWorkspace {
		t.Fatalf("review profile = %+v", review)
	}
	if review.Tools.GHEnabled() || review.Tools.AzureEnabled() || review.Tools.CloudflareEnabled() || !review.Tools.PiEnabled() {
		t.Fatalf("review tools = %+v", review.Tools)
	}

	// User override of built-in review + custom extends profile.
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	customConfig := `[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
ssh = true
read_only_root = true
pids_limit = 2048

[state]
root = "` + filepath.ToSlash(filepath.Join(t.TempDir(), "state")) + `"

[profiles.review]
network = "default"

[profiles.deploy-cf]
extends = "trusted"
tools = ["pi", "gh", "cloudflare"]
env_passthrough = ["CLOUDFLARE_API_TOKEN"]
pids_limit = 1024
`
	if err := os.WriteFile(cfgPath, []byte(customConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig with custom profiles failed: %v", err)
	}

	reviewOverride, err := resolveProfile(loaded, profileReview)
	if err != nil {
		t.Fatal(err)
	}
	if reviewOverride.Network != networkDefault || !reviewOverride.ReadOnlyWorkspace || reviewOverride.SSH {
		t.Fatalf("overridden review profile = %+v", reviewOverride)
	}

	deployCF, err := resolveProfile(loaded, "deploy-cf")
	if err != nil {
		t.Fatal(err)
	}
	if !deployCF.SSH || deployCF.Network != networkDefault || deployCF.ReadOnlyWorkspace || deployCF.PidsLimit != 1024 {
		t.Fatalf("deploy-cf profile = %+v", deployCF)
	}
	if !deployCF.Tools.PiEnabled() || !deployCF.Tools.GHEnabled() || !deployCF.Tools.CloudflareEnabled() || deployCF.Tools.CodexEnabled() || deployCF.Tools.AzureEnabled() {
		t.Fatalf("deploy-cf tools = %+v", deployCF.Tools)
	}
	if !slices.Equal(deployCF.EnvPassthrough, []string{"CLOUDFLARE_API_TOKEN"}) {
		t.Fatalf("deploy-cf env_passthrough = %v", deployCF.EnvPassthrough)
	}

	// Cycle detection & validation errors during LoadConfig.
	invalidConfigs := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name: "direct self cycle",
			body: `[profiles.loop]
extends = "loop"
`,
			wantErr: "extends cycle detected",
		},
		{
			name: "mutual cycle",
			body: `[profiles.a]
extends = "b"
[profiles.b]
extends = "a"
`,
			wantErr: "extends cycle detected",
		},
		{
			name: "unknown parent",
			body: `[profiles.child]
extends = "missing-parent"
`,
			wantErr: "unknown profile",
		},
		{
			name: "invalid network",
			body: `[profiles.badnet]
network = "host"
`,
			wantErr: "unsupported network mode",
		},
		{
			name: "invalid tool",
			body: `[profiles.badtool]
tools = ["pi", "docker"]
`,
			wantErr: "unsupported tool",
		},
	}
	for _, tc := range invalidConfigs {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(cfgDir, strings.ReplaceAll(tc.name, " ", "_")+".toml")
			full := `[container]
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "` + filepath.ToSlash(filepath.Join(t.TempDir(), "s")) + `"

` + tc.body
			if err := os.WriteFile(p, []byte(full), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadConfig(%s) error = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}

	// Repo work.toml MUST NOT accept [profiles.*].
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("[profiles.evil]\nssh = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadProjectConfig(repoDir); err == nil {
		t.Fatal("expected work.toml with [profiles.*] to be rejected")
	}
}

func TestProfileReviewOfflineAndResumePersistence(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(filepath.Join(home, ".config", "gh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	// 1. work on --profile review mounts workspace :ro, disables SSH, sets network=none, disables gh.
	revOut, err := runCLI("on", "rev-sess", "--workspace", repo, "--profile", "review", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on --profile review failed: %v", err)
	}
	var revJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(revOut), &revJSON); err != nil {
		t.Fatal(err)
	}
	if revJSON.Profile != profileReview {
		t.Fatalf("profile = %q, want %q", revJSON.Profile, profileReview)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected 1 start, got %d", len(fakeDocker.startedSpecs))
	}
	revSpec := fakeDocker.startedSpecs[0]
	if revSpec.SSH {
		t.Fatal("review profile must disable SSH")
	}
	if revSpec.Network != networkNone {
		t.Fatalf("review network = %q, want %q", revSpec.Network, networkNone)
	}
	wsMountFound := false
	for _, m := range revSpec.Mounts {
		if m.Target == revJSON.ContainerPath {
			wsMountFound = true
			if !m.ReadOnly {
				t.Fatalf("review profile must mount workspace :ro, got %+v", m)
			}
		}
		if strings.HasSuffix(m.Target, "/.config/gh") {
			t.Fatalf("review profile must not mount gh config: %+v", m)
		}
	}
	if !wsMountFound {
		t.Fatalf("workspace mount %s not found in %+v", revJSON.ContainerPath, revSpec.Mounts)
	}
	revDockerArgs := dockerRunArgs(revSpec, "linux", "")
	if !containsFlagPair(revDockerArgs, "--network", "none") {
		t.Fatalf("review docker args missing --network none: %v", revDockerArgs)
	}
	if !slices.Contains(revDockerArgs, revJSON.WorkspacePath+":"+revJSON.ContainerPath+":ro") {
		t.Fatalf("review docker args missing :ro workspace mount: %v", revDockerArgs)
	}

	// 2. Recreating missing container via work resume preserves review profile!
	delete(fakeDocker.states, revJSON.ContainerName)
	if _, err := runCLI("resume", "rev-sess", "--", "echo", "resumed"); err != nil {
		t.Fatalf("work resume failed: %v", err)
	}
	if len(fakeDocker.startedSpecs) != 2 {
		t.Fatalf("expected recreated container start, got %d", len(fakeDocker.startedSpecs))
	}
	recreated := fakeDocker.startedSpecs[1]
	if recreated.SSH || recreated.Network != networkNone {
		t.Fatalf("recreated review container lost profile: %+v", recreated)
	}
	for _, m := range recreated.Mounts {
		if m.Target == revJSON.ContainerPath && !m.ReadOnly {
			t.Fatalf("recreated review container lost :ro workspace mount: %+v", m)
		}
	}

	// 3. work on --offline forces network=none even under default trusted profile, and persists on resume.
	offOut, err := runCLI("on", "off-sess", "--workspace", repo, "--offline", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on --offline failed: %v", err)
	}
	var offJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(offOut), &offJSON); err != nil {
		t.Fatal(err)
	}
	if !offJSON.Offline {
		t.Fatalf("expected offline=true in JSON output: %+v", offJSON)
	}
	offSpec := fakeDocker.startedSpecs[2]
	if offSpec.Network != networkNone {
		t.Fatalf("--offline network = %q, want none", offSpec.Network)
	}
	delete(fakeDocker.states, offJSON.ContainerName)
	if _, err := runCLI("resume", "off-sess", "--", "echo", "still-offline"); err != nil {
		t.Fatalf("resume offline session failed: %v", err)
	}
	if fakeDocker.startedSpecs[3].Network != networkNone {
		t.Fatalf("recreated offline session lost network=none: %+v", fakeDocker.startedSpecs[3])
	}
}

func TestRemoteHostForwardingForTrustProfileAndOffline(t *testing.T) {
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

	if err := runRemote("on", "sec-remote", "--host", "box", "--profile", "review", "--offline", "--detach"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("trust", "/srv/repo", "--host", "box", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("trust", "--list", "--host", "box", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("untrust", "/srv/repo", "--host", "box", "--json"); err != nil {
		t.Fatal(err)
	}

	if len(calls) != 4 {
		t.Fatalf("expected 4 remote calls, got %d", len(calls))
	}
	if !slices.Equal(calls[0], prependClientProtocolArgs([]string{"on", "sec-remote", "--profile", "review", "--offline", "--detach"})) {
		t.Fatalf("call[0] = %#v", calls[0])
	}
	if !slices.Equal(calls[1], prependClientProtocolArgs([]string{"trust", "--json", "/srv/repo"})) {
		t.Fatalf("call[1] = %#v", calls[1])
	}
	if !slices.Equal(calls[2], prependClientProtocolArgs([]string{"trust", "--list", "--json"})) {
		t.Fatalf("call[2] = %#v", calls[2])
	}
	if !slices.Equal(calls[3], prependClientProtocolArgs([]string{"untrust", "--json", "/srv/repo"})) {
		t.Fatalf("call[3] = %#v", calls[3])
	}
}

func TestStateStoreIdempotentV040MigrationOnExistingV3DB(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := stateDBPath(root)
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite3", stateSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	preV040V3 := []string{
		`CREATE TABLE projects (
	project_key TEXT PRIMARY KEY,
	source_path TEXT NOT NULL UNIQUE,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL
)`,
		`CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	project_key TEXT NOT NULL REFERENCES projects(project_key) ON DELETE CASCADE,
	source_path TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL,
	repo_path TEXT NOT NULL,
	home_path TEXT NOT NULL,
	logs_path TEXT NOT NULL,
	container_project_path TEXT NOT NULL,
	container_home TEXT NOT NULL DEFAULT '/home/work',
	container_name TEXT NOT NULL UNIQUE,
	runtime TEXT NOT NULL DEFAULT '',
	workspace_mode TEXT NOT NULL DEFAULT 'worktree',
	attached_repos_json TEXT NOT NULL DEFAULT '[]',
	image TEXT NOT NULL,
	shell TEXT NOT NULL,
	branch TEXT NOT NULL,
	base_commit TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	labels_json TEXT NOT NULL DEFAULT '{}',
	status TEXT NOT NULL,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL
)`,
		`PRAGMA user_version = 3`,
	}
	for _, stmt := range preV040V3 {
		if _, err := rawDB.Exec(stmt); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Opening twice verifies idempotent migration.
	for i := range 2 {
		store, err := openStateStore(root)
		if err != nil {
			t.Fatalf("openStateStore attempt %d: %v", i, err)
		}
		if _, err := store.listTrustedConfigs(context.Background()); err != nil {
			_ = store.close()
			t.Fatalf("trusted_configs query failed: %v", err)
		}
		if _, err := store.listSessions(context.Background()); err != nil {
			_ = store.close()
			t.Fatalf("sessions query with profile/offline failed: %v", err)
		}
		if err := store.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDockerHardeningAndLinuxSSHRelayArgs(t *testing.T) {
	spec := containerStartSpec{
		Name:         "work-hardened",
		Image:        defaultBuiltImage,
		User:         "1001:1001",
		Workdir:      "/dev/repo",
		Home:         "/home/work",
		ReadOnlyRoot: true,
		SSH:          true,
		SSHRelayDir:  "/state/proj/s1/run",
		Network:      networkNone,
		Command:      []string{"sleep", "infinity"},
	}

	args := dockerRunArgs(spec, "linux", "/tmp/ssh-ephemeral/agent.123")
	if !containsFlagPair(args, "--security-opt", "no-new-privileges") {
		t.Fatalf("missing --security-opt no-new-privileges: %v", args)
	}
	if !slices.Contains(args, "--cap-drop=ALL") {
		t.Fatalf("missing --cap-drop=ALL: %v", args)
	}
	if !containsFlagPair(args, "--pids-limit", "4096") {
		t.Fatalf("missing default --pids-limit 4096: %v", args)
	}
	if !containsFlagPair(args, "--network", "none") {
		t.Fatalf("missing --network none: %v", args)
	}
	if !containsFlagPair(args, "-v", "/state/proj/s1/run:/run/work-ssh") {
		t.Fatalf("missing Linux SSH relay dir mount: %v", args)
	}
	if containsFlagPair(args, "-e", "SSH_AUTH_SOCK=/run/work-ssh/agent.sock") {
		t.Fatalf("must not inject dangling static SSH_AUTH_SOCK=/run/work-ssh/agent.sock env: %v", args)
	}
	for _, a := range args {
		if strings.Contains(a, "ssh-ephemeral") {
			t.Fatalf("must not bind-mount ephemeral host SSH_AUTH_SOCK when SSHRelayDir is set: %v", args)
		}
	}

	// Custom pids_limit override.
	spec.PidsLimit = 2048
	customArgs := dockerRunArgs(spec, "linux", "")
	if !containsFlagPair(customArgs, "--pids-limit", "2048") {
		t.Fatalf("missing custom --pids-limit 2048: %v", customArgs)
	}
}

func TestPrepareLinuxIdentityMountsForNon1000UID(t *testing.T) {
	sessionDir := t.TempDir()

	// UID 1001 on Linux Docker generates minimal /etc/passwd and /etc/group mounted :ro.
	mounts, err := prepareLinuxIdentityMounts("linux", runtimeDocker, 1001, 1001, sessionDir, "/home/work", "/bin/bash")
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 2 {
		t.Fatalf("expected 2 identity mounts, got %+v", mounts)
	}
	if mounts[0].Target != "/etc/passwd" || !mounts[0].ReadOnly {
		t.Fatalf("unexpected passwd mount: %+v", mounts[0])
	}
	if mounts[1].Target != "/etc/group" || !mounts[1].ReadOnly {
		t.Fatalf("unexpected group mount: %+v", mounts[1])
	}

	passwdBytes, err := os.ReadFile(filepath.Clean(mounts[0].Source))
	if err != nil {
		t.Fatal(err)
	}
	passwdText := string(passwdBytes)
	if !strings.Contains(passwdText, "root:x:0:0:root:/root:/bin/bash\n") {
		t.Fatalf("passwd missing root entry:\n%s", passwdText)
	}
	if !strings.Contains(passwdText, "work:x:1001:1001::/home/work:/bin/bash\n") {
		t.Fatalf("passwd missing work UID 1001 entry:\n%s", passwdText)
	}

	groupBytes, err := os.ReadFile(filepath.Clean(mounts[1].Source))
	if err != nil {
		t.Fatal(err)
	}
	groupText := string(groupBytes)
	if !strings.Contains(groupText, "root:x:0:\n") || !strings.Contains(groupText, "work:x:1001:\n") {
		t.Fatalf("group missing expected entries:\n%s", groupText)
	}

	// UID 1000 with GID 1000 needs no override.
	noMounts, err := prepareLinuxIdentityMounts("linux", runtimeDocker, 1000, 1000, sessionDir, "/home/work", "/bin/bash")
	if err != nil || len(noMounts) != 0 {
		t.Fatalf("UID/GID 1000 should not generate mounts: mounts=%+v err=%v", noMounts, err)
	}

	// UID 1000 with GID != 1000 DOES generate override.
	gidDiffMounts, err := prepareLinuxIdentityMounts("linux", runtimeDocker, 1000, 1005, t.TempDir(), "/home/work", "/bin/zsh")
	if err != nil || len(gidDiffMounts) != 2 {
		t.Fatalf("GID != 1000 should generate mounts: mounts=%+v err=%v", gidDiffMounts, err)
	}

	// macOS or Apple runtime never generates mounts.
	macMounts, err := prepareLinuxIdentityMounts("darwin", runtimeDocker, 501, 20, sessionDir, "/home/work", "/bin/bash")
	if err != nil || len(macMounts) != 0 {
		t.Fatalf("darwin should not generate Linux identity mounts: mounts=%+v err=%v", macMounts, err)
	}
}

func TestSSHRelay(t *testing.T) {
	baseDir := t.TempDir()

	upstreamSock := filepath.Join(baseDir, "up.sock")
	upstreamLn, err := net.Listen("unix", upstreamSock)
	if err != nil {
		t.Fatalf("listen upstream unix socket %s: %v", upstreamSock, err)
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
				_, _ = c.Write([]byte("agent-reply:" + string(payload)))
			}(conn)
		}
	}()

	parentDir := filepath.Join(baseDir, "p")
	if err := os.Mkdir(parentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(parentDir, "r")
	relay, err := startSSHAgentRelay(runDir, upstreamSock)
	if err != nil {
		t.Fatalf("startSSHAgentRelay failed: %v", err)
	}

	relaySock := relay.sockPath
	if !strings.HasPrefix(relay.containerSockPath, containerSSHRelayDir+"/agent-") || !strings.HasSuffix(relay.containerSockPath, ".sock") {
		_ = relay.Stop()
		t.Fatalf("unexpected container relay socket path: %q", relay.containerSockPath)
	}
	info, err := os.Stat(relaySock)
	if err != nil {
		_ = relay.Stop()
		t.Fatalf("stat relay socket: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		_ = relay.Stop()
		t.Fatalf("relay socket perm = %04o, want 0600", perm)
	}

	// Concurrent bidirectional round-trip requests under -race.
	var clientWG sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 8 {
		clientWG.Add(1)
		go func(idx int) {
			defer clientWG.Done()
			conn, dialErr := net.Dial("unix", relaySock)
			if dialErr != nil {
				errCh <- dialErr
				return
			}
			defer func() { _ = conn.Close() }()
			msg := strings.Repeat("k", idx+1)
			if _, wErr := conn.Write([]byte(msg)); wErr != nil {
				errCh <- wErr
				return
			}
			if uc, ok := conn.(*net.UnixConn); ok {
				_ = uc.CloseWrite()
			}
			reply, rErr := io.ReadAll(conn)
			if rErr != nil {
				errCh <- rErr
				return
			}
			want := "agent-reply:" + msg
			if string(reply) != want {
				errCh <- errors.New("unexpected reply: got " + string(reply) + ", want " + want)
			}
		}(i)
	}
	clientWG.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("relay round-trip error: %v", cErr)
	}

	// Keep an open connection when Stop() is called to verify clean teardown without hangs.
	dangling, err := net.Dial("unix", relaySock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dangling.Close() }()

	if err := relay.Stop(); err != nil {
		t.Fatalf("relay.Stop() error: %v", err)
	}
	// Stop must be idempotent and unlink agent.sock.
	if err := relay.Stop(); err != nil {
		t.Fatalf("second relay.Stop() error: %v", err)
	}
	if _, err := os.Stat(relaySock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected relay socket to be unlinked on Stop, got err=%v", err)
	}

	_ = upstreamLn.Close()
	upstreamWG.Wait()
}

func containsFlagPair(args []string, flag string, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}
