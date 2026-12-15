package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrustBlocksHooksUntilTrusted(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)

	wsRoot := filepath.Join(t.TempDir(), "trusted-hooks-ws")
	repoA := filepath.Join(wsRoot, "repo-a")
	repoB := filepath.Join(wsRoot, "repo-b")
	initTestGitRepoAt(t, repoA)
	initTestGitRepoAt(t, repoB)

	wsToml := `
[hooks]
on_create = ["echo ws-create"]
on_start = ["echo ws-start"]
`
	if err := os.WriteFile(filepath.Join(wsRoot, "work.toml"), []byte(wsToml), 0o600); err != nil {
		t.Fatal(err)
	}
	repoBToml := `
[hooks]
on_attach = ["echo attach-b"]
`
	if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte(repoBToml), 0o600); err != nil {
		t.Fatal(err)
	}

	wsCfg, _, found, err := loadProjectConfigWithRaw(wsRoot)
	if err != nil || !found {
		t.Fatalf("loadProjectConfigWithRaw(%s) found=%v err=%v", wsRoot, found, err)
	}
	if !projectConfigRequiresTrust(wsCfg) {
		t.Fatal("expected work.toml with [hooks] only to require trust")
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)

	// 1. Untrusted workspace [hooks] must fail before container start.
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "hook-trust-sess",
		"--workspace", wsRoot,
		"--repos", "repo-a",
		"--no-deps",
		"--detach",
	})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected untrusted work.toml error for [hooks], got %v", err)
	}
	if len(rt.startedSpecs) != 0 || len(rt.execSpecs) != 0 {
		t.Fatalf("expected no container start or exec on untrusted hooks, started=%d execs=%d", len(rt.startedSpecs), len(rt.execSpecs))
	}

	// 2. Trust workspace root, then `work on` succeeds and runs on_create + on_start.
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "trust", wsRoot})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work trust wsRoot failed: %v", err)
	}

	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "hook-trust-sess",
		"--workspace", wsRoot,
		"--repos", "repo-a",
		"--no-deps",
		"--detach",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on after trust failed: %v\nstderr: %s", err, errOut.String())
	}
	if len(rt.execSpecs) != 2 {
		t.Fatalf("expected 2 hook execs (on_create, on_start), got %d: %+v", len(rt.execSpecs), rt.execSpecs)
	}

	// 3. Attaching repo-b with an untrusted work.toml [hooks] on_attach must fail.
	rt.execSpecs = nil
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "attach", "hook-trust-sess", "repo-b", "--no-deps"})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected untrusted work.toml error on untrusted child repo on_attach hook, got %v", err)
	}
	if len(rt.execSpecs) != 0 {
		t.Fatalf("expected zero hook execs for untrusted repo-b, got %+v", rt.execSpecs)
	}

	// 4. Verify failed attach rolled back repo-b cleanly, then trusting repo-b
	// allows retrying `work attach` to attach repo-b and run its on_attach hook.
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	session, err := store.resolveSession(context.Background(), "hook-trust-sess")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range session.AttachedRepos {
		if r.Name == "repo-b" {
			t.Fatalf("expected failed attach to roll back repo-b, got %+v", session.AttachedRepos)
		}
	}

	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "trust", repoB})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work trust repoB failed: %v", err)
	}

	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "attach", "hook-trust-sess", "repo-b", "--no-deps"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work attach repo-b after trust failed: %v\nstderr: %s", err, errOut.String())
	}
	session, err = store.resolveSession(context.Background(), "hook-trust-sess")
	if err != nil {
		t.Fatal(err)
	}
	var attachedB []attachedRepo
	for _, r := range session.AttachedRepos {
		if r.Name == "repo-b" {
			attachedB = append(attachedB, r)
		}
	}
	if len(attachedB) != 1 {
		t.Fatalf("expected repo-b attached after trusted retry, got %+v", session.AttachedRepos)
	}
	if len(rt.execSpecs) != 1 || rt.execSpecs[0].Command[2] != "echo attach-b" {
		t.Fatalf("expected repo-b on_attach exec, got %+v", rt.execSpecs)
	}
}

func TestProfileIsolateAgentStateAndSessionManifestMetadata(t *testing.T) {
	baseCfgPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	rawCfg, err := os.ReadFile(filepath.Clean(baseCfgPath))
	if err != nil {
		t.Fatal(err)
	}
	profileBlock := `
[profiles.isolated-review]
extends = "review"
isolate_agent_state = true
`
	if err := atomicWritePrivateFile(baseCfgPath, append(rawCfg, []byte(profileBlock)...)); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(t.TempDir(), "profile-iso-repo")
	initTestGitRepoAt(t, repoDir)

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", baseCfgPath,
		"on", "profile-iso-sess",
		"--workspace", repoDir,
		"--profile", "isolated-review",
		"--offline",
		"--no-deps",
		"--detach",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on --profile isolated-review failed: %v\nstderr: %s", err, errOut.String())
	}

	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode work on --json: %v", err)
	}
	if created.Profile != "isolated-review" || !created.Offline {
		t.Fatalf("created profile/offline = (%q, %v), want (isolated-review, true)", created.Profile, created.Offline)
	}

	if len(rt.startedSpecs) != 1 {
		t.Fatalf("startedSpecs = %d, want 1", len(rt.startedSpecs))
	}
	spec := rt.startedSpecs[0]
	if spec.Network != networkNone {
		t.Fatalf("spec.Network = %q, want %q", spec.Network, networkNone)
	}
	hostGitDir := filepath.Join(repoDir, ".git")
	for _, m := range spec.Mounts {
		if m.Target == created.ContainerPath && !m.ReadOnly {
			t.Fatalf("expected review workspace mount read-only: %+v", m)
		}
		if strings.Contains(m.Source, hostGitDir) {
			t.Fatalf("container mounted host .git: %+v", m)
		}
	}

	// Inspect /run/work/session.json on host to verify isolation_mode, profile, offline fields.
	manifestMount, ok := findMountByTarget(spec.Mounts, containerManifestMountDir)
	if !ok {
		t.Fatalf("missing %s mount in %+v", containerManifestMountDir, spec.Mounts)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(manifestMount.Source, sessionManifestFileName))
	if err != nil {
		t.Fatalf("read session.json: %v", err)
	}
	var manifest sessionManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("parse session.json: %v", err)
	}
	if manifest.IsolationMode != "private" || manifest.Profile != "isolated-review" || !manifest.Offline {
		t.Fatalf("session.json metadata = (isolation=%q, profile=%q, offline=%v), want (private, isolated-review, true)",
			manifest.IsolationMode, manifest.Profile, manifest.Offline)
	}
	_ = stateRoot
}

func TestSnapshotSaveAndRestoreOnPrivateIsolationSession(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support copy-on-write")
	}

	repoDir := filepath.Join(t.TempDir(), "private-snap-repo")
	initTestGitRepoAt(t, repoDir)
	hostHeadBefore, err := gitResolveCommit(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)

	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "priv-snap",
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

	wsPath := created.WorkspacePath
	gitInfoBefore, err := os.Lstat(filepath.Join(wsPath, ".git"))
	if err != nil || !gitInfoBefore.IsDir() {
		t.Fatalf("expected private .git directory, got info=%v err=%v", gitInfoBefore, err)
	}

	readmePath := filepath.Join(wsPath, "README.md")
	origReadme, err := os.ReadFile(filepath.Clean(readmePath))
	if err != nil {
		t.Fatal(err)
	}
	headBeforeSnap, err := gitResolveCommit(context.Background(), wsPath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Save snapshot.
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "snapshot", "save", "priv-snap", "clean-point"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("snapshot save failed: %v\nstderr: %s", err, errOut.String())
	}

	// Mutate workspace: edit tracked file, create untracked file, and create a new commit.
	if err := os.WriteFile(readmePath, []byte("modified in private session\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	untrackedPath := filepath.Join(wsPath, "ephemeral.txt")
	if err := os.WriteFile(untrackedPath, []byte("untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), wsPath, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), wsPath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "private experiment"); err != nil {
		t.Fatal(err)
	}
	headAfterCommit, err := gitResolveCommit(context.Background(), wsPath, "HEAD")
	if err != nil || headAfterCommit == headBeforeSnap {
		t.Fatalf("expected new commit in private session, before=%s after=%s err=%v", headBeforeSnap, headAfterCommit, err)
	}

	// Restore snapshot.
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "snapshot", "restore", "priv-snap", "clean-point"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("snapshot restore failed: %v\nstderr: %s", err, errOut.String())
	}

	// Verify private .git directory intact, HEAD reverted, files restored.
	gitInfoAfter, err := os.Lstat(filepath.Join(wsPath, ".git"))
	if err != nil || !gitInfoAfter.IsDir() {
		t.Fatalf("expected private .git directory preserved after restore, got info=%v err=%v", gitInfoAfter, err)
	}
	headAfterRestore, err := gitResolveCommit(context.Background(), wsPath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if headAfterRestore != headBeforeSnap {
		t.Fatalf("HEAD after restore = %s, want %s", headAfterRestore, headBeforeSnap)
	}
	gotReadme, err := os.ReadFile(filepath.Clean(readmePath))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotReadme) != string(origReadme) {
		t.Fatalf("README after restore = %q, want %q", string(gotReadme), string(origReadme))
	}
	if _, err := os.Lstat(untrackedPath); !os.IsNotExist(err) {
		t.Fatalf("expected untracked file removed on restore, err=%v", err)
	}
	hostHeadAfter, err := gitResolveCommit(context.Background(), repoDir, "HEAD")
	if err != nil || hostHeadAfter != hostHeadBefore {
		t.Fatalf("host repo HEAD changed unexpectedly: before=%s after=%s err=%v", hostHeadBefore, hostHeadAfter, err)
	}
}

func TestRootHelpRendersGroupedCommandSurface(t *testing.T) {
	var out, errOut bytes.Buffer
	cmd := newRootCommand("0.6.0-test", &out, &errOut)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work --help failed: %v", err)
	}
	help := out.String()

	groups := []struct {
		heading  string
		commands []string
	}{
		{
			heading:  "Session Lifecycle:",
			commands: []string{"on", "fork", "resume", "exec", "kill", "stop", "list", "status", "path", "events", "rm", "restore", "purge", "prune"},
		},
		{
			heading:  "Workspace & Git:",
			commands: []string{"attach", "diff", "fetch", "snapshot"},
		},
		{
			heading:  "Security & Trust:",
			commands: []string{"trust", "untrust"},
		},
		{
			heading:  "Setup & Diagnostics:",
			commands: []string{"init", "image", "doctor"},
		},
	}

	lastIdx := -1
	for _, g := range groups {
		idx := strings.Index(help, g.heading)
		if idx < 0 {
			t.Fatalf("work --help missing group heading %q\n%s", g.heading, help)
		}
		if idx <= lastIdx {
			t.Fatalf("group heading %q appeared out of order\n%s", g.heading, help)
		}
		lastIdx = idx
	}

	// Verify each command belongs to its expected section slice.
	for i, g := range groups {
		start := strings.Index(help, g.heading)
		end := len(help)
		if i+1 < len(groups) {
			end = strings.Index(help, groups[i+1].heading)
		} else if extra := strings.Index(help, "Additional Commands:"); extra > start {
			end = extra
		}
		section := help[start:end]
		for _, name := range g.commands {
			if !strings.Contains(section, "\n  "+name+" ") {
				t.Fatalf("group %q missing command %q\nsection:\n%s", g.heading, name, section)
			}
		}
	}
}
