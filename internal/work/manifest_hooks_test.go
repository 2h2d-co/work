package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func initTestConfigAndFakeRuntime(t *testing.T) (configPath string, stateRoot string, rt *fakeRuntime) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath = filepath.Join(home, "config", "work", "config.toml")

	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init", "--runtime", runtimeDocker})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err = cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	return configPath, stateRoot, newFakeRuntime()
}

func readManifestFromFile(t *testing.T, manifestPath string) sessionManifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(manifestPath))
	if err != nil {
		t.Fatalf("read manifest %s: %v", manifestPath, err)
	}
	var m sessionManifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode manifest %s: %v\nraw:\n%s", manifestPath, err, string(data))
	}
	return m
}

func findMountByTarget(mounts []mountSpec, target string) (mountSpec, bool) {
	for _, m := range mounts {
		if m.Target == target {
			return m, true
		}
	}
	return mountSpec{}, false
}

func TestSessionManifestSchemaPermissionsAndRefreshLifecycle(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)

	wsRoot := filepath.Join(t.TempDir(), "org-ws")
	for _, name := range []string{"zeta", "alpha", "beta", "delta", "gamma"} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, name))
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "manifest-demo",
		"--workspace", wsRoot,
		"--repos", "alpha,delta",
		"--owner", "kaan",
		"--label", "env=dev",
		"--label", "team=core",
		"--no-deps",
		"--detach",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut.String())
	}

	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode work on --json: %v\nout=%s", err, out.String())
	}

	if len(rt.startedSpecs) != 1 {
		t.Fatalf("startedSpecs = %d, want 1", len(rt.startedSpecs))
	}
	manifestMount, ok := findMountByTarget(rt.startedSpecs[0].Mounts, containerManifestMountDir)
	if !ok {
		t.Fatalf("missing %s mount in %+v", containerManifestMountDir, rt.startedSpecs[0].Mounts)
	}
	if !manifestMount.ReadOnly {
		t.Fatalf("expected %s mount to be read-only: %+v", containerManifestMountDir, manifestMount)
	}

	dirInfo, err := os.Stat(manifestMount.Source)
	if err != nil {
		t.Fatalf("stat manifest mount source %s: %v", manifestMount.Source, err)
	}
	if !dirInfo.IsDir() {
		t.Fatalf("manifest mount source %s must be a directory, not a single file", manifestMount.Source)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o755 {
		t.Fatalf("manifest directory perm = %04o, want 0755", perm)
	}

	manifestPath := filepath.Join(manifestMount.Source, sessionManifestFileName)
	fileInfo, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatalf("stat %s: %v", manifestPath, err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o644 {
		t.Fatalf("session.json perm = %04o, want 0644", perm)
	}

	m := readManifestFromFile(t, manifestPath)
	if m.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", m.SchemaVersion)
	}
	if m.SessionID != created.ID || m.Name != "manifest-demo" {
		t.Fatalf("session identity mismatch: %+v", m)
	}
	if m.WorkspaceMode != workspaceModeWorkspace {
		t.Fatalf("workspace_mode = %q, want %q", m.WorkspaceMode, workspaceModeWorkspace)
	}
	if m.CanonicalPath != created.ContainerPath || m.ContainerHome != defaultContainerHome {
		t.Fatalf("paths mismatch: canonical=%q home=%q", m.CanonicalPath, m.ContainerHome)
	}
	if m.Branch != created.Branch || m.Owner != "kaan" {
		t.Fatalf("branch/owner mismatch: %+v", m)
	}
	if m.Labels["env"] != "dev" || m.Labels["team"] != "core" {
		t.Fatalf("labels mismatch: %+v", m.Labels)
	}
	if m.UpdatedAt == "" {
		t.Fatal("expected non-empty updated_at")
	}
	if len(m.AttachedRepos) != 2 {
		t.Fatalf("attached_repos = %+v, want 2 entries", m.AttachedRepos)
	}
	if m.AttachedRepos[0].Name != "alpha" || m.AttachedRepos[0].ContainerPath != path.Join(created.ContainerPath, "alpha") || m.AttachedRepos[0].BaseCommit == "" {
		t.Fatalf("attached_repos[0] = %+v", m.AttachedRepos[0])
	}
	if m.AttachedRepos[1].Name != "delta" || m.AttachedRepos[1].ContainerPath != path.Join(created.ContainerPath, "delta") || m.AttachedRepos[1].BaseCommit == "" {
		t.Fatalf("attached_repos[1] = %+v", m.AttachedRepos[1])
	}
	if m.ControlAttachHelper != containerControlAttachHelperPath {
		t.Fatalf("control_attach_helper = %q, want %q", m.ControlAttachHelper, containerControlAttachHelperPath)
	}
	wantAvail := []string{"beta", "gamma", "zeta"}
	if !slices.Equal(m.AvailableRepos, wantAvail) {
		t.Fatalf("available_repos = %v, want %v", m.AvailableRepos, wantAvail)
	}

	// Lazily attach gamma: manifest must atomically refresh in place under the
	// same mounted directory without restarting the running container.
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "attach", "manifest-demo", "gamma", "--no-deps", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work attach failed: %v\nstderr: %s", err, errOut.String())
	}
	if len(rt.startedSpecs) != 1 {
		t.Fatalf("expected zero-restart attach, startedSpecs = %d", len(rt.startedSpecs))
	}

	afterAttach := readManifestFromFile(t, manifestPath)
	if len(afterAttach.AttachedRepos) != 3 || afterAttach.AttachedRepos[2].Name != "gamma" {
		t.Fatalf("attached_repos after attach = %+v", afterAttach.AttachedRepos)
	}
	if afterAttach.AttachedRepos[2].ContainerPath != path.Join(created.ContainerPath, "gamma") {
		t.Fatalf("gamma container_path = %q", afterAttach.AttachedRepos[2].ContainerPath)
	}
	wantAvailAfterAttach := []string{"beta", "zeta"}
	if !slices.Equal(afterAttach.AvailableRepos, wantAvailAfterAttach) {
		t.Fatalf("available_repos after attach = %v, want %v", afterAttach.AvailableRepos, wantAvailAfterAttach)
	}
	fileInfoAfter, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileInfoAfter.Mode().Perm(); perm != 0o644 {
		t.Fatalf("session.json perm after attach = %04o, want 0644", perm)
	}
	entries, err := os.ReadDir(manifestMount.Source)
	if err != nil {
		t.Fatal(err)
	}
	gotNames := make([]string, 0, len(entries))
	for _, entry := range entries {
		gotNames = append(gotNames, entry.Name())
	}
	wantNames := []string{sessionManifestFileName, controlAttachHelperFileName}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("unexpected files in manifest dir: got %v, want %v", gotNames, wantNames)
	}

	// Add a new host repo while stopped, then resume: manifest should refresh.
	initTestGitRepoAt(t, filepath.Join(wsRoot, "epsilon"))

	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "stop", "manifest-demo"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work stop failed: %v", err)
	}

	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "resume", "manifest-demo", "--", "true"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work resume failed: %v", err)
	}

	afterResume := readManifestFromFile(t, manifestPath)
	wantAvailAfterResume := []string{"beta", "epsilon", "zeta"}
	if !slices.Equal(afterResume.AvailableRepos, wantAvailAfterResume) {
		t.Fatalf("available_repos after resume = %v, want %v", afterResume.AvailableRepos, wantAvailAfterResume)
	}
}

func TestSessionManifestSingleRepoWorktreeMode(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)

	repoDir := filepath.Join(t.TempDir(), "single-repo")
	initTestGitRepoAt(t, repoDir)

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "single-manifest",
		"--workspace", repoDir,
		"--no-deps",
		"--detach",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut.String())
	}

	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.getSession(context.Background(), created.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}

	manifestPath := sessionManifestFilePath(stateRoot, session)
	raw, err := os.ReadFile(filepath.Clean(manifestPath))
	if err != nil {
		t.Fatal(err)
	}
	// Ensure empty labels serialize as {} and available_repos as [] (never null).
	if !strings.Contains(string(raw), `"labels": {}`) {
		t.Fatalf("expected empty labels object in manifest:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), `"available_repos": []`) {
		t.Fatalf("expected empty available_repos array in manifest:\n%s", string(raw))
	}

	m := readManifestFromFile(t, manifestPath)
	if m.WorkspaceMode != workspaceModeWorktree {
		t.Fatalf("workspace_mode = %q, want %q", m.WorkspaceMode, workspaceModeWorktree)
	}
	if m.ControlAttachHelper != "" {
		t.Fatalf("single-repo control_attach_helper = %q, want empty", m.ControlAttachHelper)
	}
	if m.BaseCommit == "" {
		t.Fatal("expected base_commit in single-repo manifest")
	}
	if len(m.AttachedRepos) != 1 || m.AttachedRepos[0].ContainerPath != m.CanonicalPath {
		t.Fatalf("attached_repos = %+v, want single entry at %q", m.AttachedRepos, m.CanonicalPath)
	}
}

func TestProjectHooksConfigParsingAndHelpers(t *testing.T) {
	dir := t.TempDir()
	content := `
init = ["echo legacy-top", "   "]

[container]
init = ["echo legacy-container"]

[hooks]
on_create = ["echo hook-create", ""]
on_attach = ["echo hook-attach"]
on_start = ["echo hook-start"]
`
	if err := os.WriteFile(filepath.Join(dir, "work.toml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, found, err := loadProjectConfig(dir)
	if err != nil || !found {
		t.Fatalf("loadProjectConfig: found=%v err=%v", found, err)
	}
	if !cfg.hasConfiguredHooks() {
		t.Fatal("expected hasConfiguredHooks() == true")
	}
	if got, want := cfg.effectiveOnCreateHooks(), []string{"echo legacy-top", "echo legacy-container", "echo hook-create"}; !slices.Equal(got, want) {
		t.Fatalf("effectiveOnCreateHooks = %v, want %v", got, want)
	}
	if got, want := cfg.effectiveOnAttachHooks(), []string{"echo hook-attach"}; !slices.Equal(got, want) {
		t.Fatalf("effectiveOnAttachHooks = %v, want %v", got, want)
	}
	if got, want := cfg.effectiveOnStartHooks(), []string{"echo hook-start"}; !slices.Equal(got, want) {
		t.Fatalf("effectiveOnStartHooks = %v, want %v", got, want)
	}

	if (ProjectConfig{}).hasConfiguredHooks() {
		t.Fatal("expected empty ProjectConfig to report hasConfiguredHooks() == false")
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "work.toml"), []byte("[hooks]\non_unknown = [\"true\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadProjectConfig(badDir); err == nil {
		t.Fatal("expected unknown field in [hooks] to fail decoding")
	}
}

func TestLifecycleHooksExecutionOnAttachStopResume(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)

	wsRoot := filepath.Join(t.TempDir(), "hooks-ws")
	repoA := filepath.Join(wsRoot, "repo-a")
	repoB := filepath.Join(wsRoot, "repo-b")
	repoC := filepath.Join(wsRoot, "repo-c")
	initTestGitRepoAt(t, repoA)
	initTestGitRepoAt(t, repoB)
	initTestGitRepoAt(t, repoC)

	wsToml := `
init = ["echo legacy-init"]

[container]
init = ["echo container-init"]

[hooks]
on_create = ["echo ws-on-create"]
on_start = ["echo ws-on-start"]
`
	if err := os.WriteFile(filepath.Join(wsRoot, "work.toml"), []byte(wsToml), 0o600); err != nil {
		t.Fatal(err)
	}
	repoAToml := `
[hooks]
on_attach = ["echo attach-a-1", "echo attach-a-2"]
`
	if err := os.WriteFile(filepath.Join(repoA, "work.toml"), []byte(repoAToml), 0o600); err != nil {
		t.Fatal(err)
	}
	repoBToml := `
[hooks]
on_attach = ["echo attach-b"]
`
	if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte(repoBToml), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)

	for _, trustDir := range []string{wsRoot, repoA, repoB} {
		trustCmd := app.buildRootCommand()
		trustCmd.SetArgs([]string{"--config", configPath, "trust", trustDir})
		if err := trustCmd.Execute(); err != nil {
			t.Fatalf("work trust %s failed: %v\nstderr: %s", trustDir, err, errOut.String())
		}
		out.Reset()
		errOut.Reset()
	}

	// 1. `work on` runs on_create (including legacy init), on_attach for initially attached repos, and on_start.
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "hooks-sess",
		"--workspace", wsRoot,
		"--repos", "repo-a,repo-c",
		"--no-deps",
		"--detach",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut.String())
	}
	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode work on --json: %v", err)
	}

	type wantExec struct {
		workdir string
		cmd     []string
	}
	assertExecs := func(label string, got []containerExecSpec, want []wantExec) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %d exec calls, want %d:\ngot: %+v", label, len(got), len(want), got)
		}
		for i := range want {
			if got[i].Workdir != want[i].workdir || !slices.Equal(got[i].Command, want[i].cmd) {
				t.Fatalf("%s[%d]: got workdir=%q cmd=%v, want workdir=%q cmd=%v",
					label, i, got[i].Workdir, got[i].Command, want[i].workdir, want[i].cmd)
			}
		}
	}

	wsContainerPath := created.ContainerPath
	assertExecs("work on", rt.execSpecs, []wantExec{
		{workdir: wsContainerPath, cmd: []string{"/bin/bash", "-lc", "echo legacy-init"}},
		{workdir: wsContainerPath, cmd: []string{"/bin/bash", "-lc", "echo container-init"}},
		{workdir: wsContainerPath, cmd: []string{"/bin/bash", "-lc", "echo ws-on-create"}},
		{workdir: path.Join(wsContainerPath, "repo-a"), cmd: []string{"/bin/bash", "-lc", "echo attach-a-1"}},
		{workdir: path.Join(wsContainerPath, "repo-a"), cmd: []string{"/bin/bash", "-lc", "echo attach-a-2"}},
		{workdir: wsContainerPath, cmd: []string{"/bin/bash", "-lc", "echo ws-on-start"}},
	})

	// 2. `work attach` runs repo-b's on_attach in repo-b's container workdir (without re-running on_start).
	rt.execSpecs = nil
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "attach", "hooks-sess", "repo-b", "--no-deps"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work attach failed: %v\nstderr: %s", err, errOut.String())
	}
	assertExecs("work attach", rt.execSpecs, []wantExec{
		{workdir: path.Join(wsContainerPath, "repo-b"), cmd: []string{"/bin/bash", "-lc", "echo attach-b"}},
	})

	// 3. `work resume` when container is ALREADY running must NOT re-run on_start.
	rt.execSpecs = nil
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "resume", "hooks-sess", "--", "true"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work resume (already running) failed: %v", err)
	}
	assertExecs("work resume while running", rt.execSpecs, []wantExec{
		{workdir: wsContainerPath, cmd: []string{"true"}},
	})

	// 4. `work stop` followed by `work resume` starts the stopped container and runs on_start.
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "stop", "hooks-sess"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work stop failed: %v", err)
	}

	rt.execSpecs = nil
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "resume", "hooks-sess", "--", "true"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work resume (from stopped) failed: %v", err)
	}
	assertExecs("work resume from stopped", rt.execSpecs, []wantExec{
		{workdir: wsContainerPath, cmd: []string{"/bin/bash", "-lc", "echo ws-on-start"}},
		{workdir: wsContainerPath, cmd: []string{"true"}},
	})

	// 5. Recreating a missing container on `work resume` also runs on_start and remounts /run/work:ro.
	delete(rt.states, created.ContainerName)
	delete(rt.mounts, created.ContainerName)
	rt.execSpecs = nil
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "resume", "hooks-sess", "--", "true"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work resume (recreated) failed: %v", err)
	}
	assertExecs("work resume recreated", rt.execSpecs, []wantExec{
		{workdir: wsContainerPath, cmd: []string{"/bin/bash", "-lc", "echo ws-on-start"}},
		{workdir: wsContainerPath, cmd: []string{"true"}},
	})
	if len(rt.startedSpecs) != 2 {
		t.Fatalf("startedSpecs = %d, want 2 after recreate", len(rt.startedSpecs))
	}
	if m, ok := findMountByTarget(rt.startedSpecs[1].Mounts, containerManifestMountDir); !ok || !m.ReadOnly {
		t.Fatalf("expected read-only %s mount on recreated container: %+v", containerManifestMountDir, rt.startedSpecs[1].Mounts)
	}
}

func TestSingleRepoLifecycleHooksAndTrustGateCallback(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)

	repoDir := filepath.Join(t.TempDir(), "single-hooks")
	initTestGitRepoAt(t, repoDir)
	repoToml := `
init = ["echo legacy-init"]

[hooks]
on_create = ["echo repo-create"]
on_attach = ["echo repo-attach"]
on_start = ["echo repo-start"]
`
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte(repoToml), 0o600); err != nil {
		t.Fatal(err)
	}

	type trustCall struct {
		event hookEvent
		cmds  []string
	}
	var seenCalls []trustCall

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	trustCmd := app.buildRootCommand()
	trustCmd.SetArgs([]string{"--config", configPath, "trust", repoDir})
	if err := trustCmd.Execute(); err != nil {
		t.Fatalf("work trust %s failed: %v\nstderr: %s", repoDir, err, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	app.hookTrustCheck = func(_ context.Context, _ *Config, _ string, event hookEvent, commands []string) (bool, error) {
		seenCalls = append(seenCalls, trustCall{event: event, cmds: slices.Clone(commands)})
		// Skip on_start, allow on_create and on_attach.
		return event != hookEventOnStart, nil
	}

	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "gated-sess",
		"--workspace", repoDir,
		"--no-deps",
		"--detach",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut.String())
	}

	if len(seenCalls) != 3 {
		t.Fatalf("expected 3 trust checks (on_create, on_attach, on_start), got %d: %+v", len(seenCalls), seenCalls)
	}
	if seenCalls[0].event != hookEventOnCreate || !slices.Equal(seenCalls[0].cmds, []string{"echo legacy-init", "echo repo-create"}) {
		t.Fatalf("trust call 0 = %+v", seenCalls[0])
	}
	if seenCalls[1].event != hookEventOnAttach || !slices.Equal(seenCalls[1].cmds, []string{"echo repo-attach"}) {
		t.Fatalf("trust call 1 = %+v", seenCalls[1])
	}
	if seenCalls[2].event != hookEventOnStart || !slices.Equal(seenCalls[2].cmds, []string{"echo repo-start"}) {
		t.Fatalf("trust call 2 = %+v", seenCalls[2])
	}

	// Only on_create + on_attach should have executed; on_start was skipped by trust gate.
	if len(rt.execSpecs) != 3 {
		t.Fatalf("expected 3 exec specs (legacy-init, repo-create, repo-attach), got %d: %+v", len(rt.execSpecs), rt.execSpecs)
	}

	// Verify trust error aborts `work on` cleanly.
	rt.execSpecs = nil
	app.hookTrustCheck = func(_ context.Context, _ *Config, _ string, _ hookEvent, _ []string) (bool, error) {
		return false, errors.New("repository hooks are not trusted")
	}
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "rejected-sess",
		"--workspace", repoDir,
		"--no-deps",
		"--detach",
	})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "repository hooks are not trusted") {
		t.Fatalf("expected trust rejection error, got %v", err)
	}
	if len(rt.execSpecs) != 0 {
		t.Fatalf("expected no hook commands executed on trust error, got %+v", rt.execSpecs)
	}
}
