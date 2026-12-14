package work

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

func TestTrustEnforcedForHostAndContainerDeps(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support copy-on-write")
	}

	repoDir := filepath.Join(t.TempDir(), "deps-trust-repo")
	initTestGitRepoAt(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "deps.lock"), []byte("lock-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoToml := `
[deps.targets.custom-js]
lockfile = "deps.lock"
command = "echo custom-install"
paths = ["node_modules"]
`
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte(repoToml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)

	session := sessionRecord{
		ID:                   "deps-trust-1",
		ProjectKey:           "deps-trust-key",
		SourcePath:           repoDir,
		Name:                 "deps-trust-sess",
		RepoPath:             repoDir,
		ContainerProjectPath: "/dev/deps-trust-repo",
		ContainerName:        "work-deps-trust-1",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
		Image:                "work-base:test",
		Shell:                "/bin/bash",
	}
	rt.states[session.ContainerName] = containerStateRunning
	repos := []attachedRepo{{
		Name:         "deps-trust-repo",
		SourcePath:   repoDir,
		WorktreePath: repoDir,
	}}

	// Phase 1 must refuse untrusted custom [deps] command.
	if _, err := app.prepareHostDepsForAttachedRepos(context.Background(), cfg, rt, session, repos, false); err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected untrusted work.toml error in Phase 1, got %v", err)
	}

	// Phase 2 must also refuse untrusted custom [deps] command if invoked directly.
	manualPending := []pendingDepTarget{{
		repo:             repos[0],
		spec:             depTargetSpec{ID: "custom-js", Lockfile: "deps.lock", Command: "echo custom-install", Paths: []string{"node_modules"}, Explicit: true},
		targetRoot:       repoDir,
		containerWorkdir: session.ContainerProjectPath,
		cacheHash:        "deadbeef",
		targetCacheDir:   filepath.Join(stateRoot, "deps", "linux-amd64", "repo", "custom-js"),
		cfg:              cfg,
		stateRoot:        stateRoot,
	}}
	if err := app.completeContainerDepsForSession(context.Background(), rt, session, manualPending); err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected untrusted work.toml error in Phase 2, got %v", err)
	}
	if len(rt.execSpecs) != 0 {
		t.Fatalf("expected no exec calls for untrusted custom dep command, got %+v", rt.execSpecs)
	}

	// Trusting work.toml unblocks both phases.
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "trust", repoDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work trust failed: %v", err)
	}
	pending, err := app.prepareHostDepsForAttachedRepos(context.Background(), cfg, rt, session, repos, false)
	if err != nil {
		t.Fatalf("Phase 1 after trust failed: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending target, got %d", len(pending))
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "node_modules"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "node_modules", "marker.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.completeContainerDepsForSession(context.Background(), rt, session, pending); err != nil {
		t.Fatalf("Phase 2 after trust failed: %v", err)
	}
	if len(rt.execSpecs) != 1 {
		t.Fatalf("expected 1 container dep exec after trust, got %d", len(rt.execSpecs))
	}
}

func TestProfileIsolationAndSessionManifestMetadata(t *testing.T) {
	baseCfgPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	rawCfg, err := os.ReadFile(filepath.Clean(baseCfgPath))
	if err != nil {
		t.Fatal(err)
	}
	profileBlock := `
[profiles.private-review]
extends = "review"
isolation = "private"
`
	if err := atomicWritePrivateFile(baseCfgPath, append(rawCfg, []byte(profileBlock)...)); err != nil {
		t.Fatal(err)
	}

	// Verify invalid profile isolation is rejected during config validation.
	badCfgDir := filepath.Join(t.TempDir(), "bad-cfg")
	if err := os.MkdirAll(badCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badCfgPath := filepath.Join(badCfgDir, "config.toml")
	badProfile := string(rawCfg) + "\n[profiles.bad]\nisolation = \"bogus\"\n"
	if err := atomicWritePrivateFile(badCfgPath, []byte(badProfile)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badCfgPath); err == nil || !strings.Contains(err.Error(), "profiles.bad.isolation") {
		t.Fatalf("expected invalid profile isolation error, got %v", err)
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
		"--profile", "private-review",
		"--offline",
		"--no-deps",
		"--detach",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on --profile private-review failed: %v\nstderr: %s", err, errOut.String())
	}

	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode work on --json: %v", err)
	}
	if created.IsolationMode != isolationPrivate {
		t.Fatalf("created.IsolationMode = %q, want %q", created.IsolationMode, isolationPrivate)
	}
	if created.Profile != "private-review" || !created.Offline {
		t.Fatalf("created profile/offline = (%q, %v), want (private-review, true)", created.Profile, created.Offline)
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
			t.Fatalf("private isolation profile mounted host .git: %+v", m)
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
	if manifest.IsolationMode != isolationPrivate || manifest.Profile != "private-review" || !manifest.Offline {
		t.Fatalf("session.json metadata = (isolation=%q, profile=%q, offline=%v), want (private, private-review, true)",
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
		"--isolation", "private",
		"--no-deps",
		"--detach",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on --isolation private failed: %v\nstderr: %s", err, errOut.String())
	}
	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.IsolationMode != isolationPrivate {
		t.Fatalf("IsolationMode = %q, want private", created.IsolationMode)
	}

	wsPath := created.WorkspacePath
	gitInfoBefore, err := os.Lstat(filepath.Join(wsPath, ".git"))
	if err != nil || !gitInfoBefore.IsDir() {
		t.Fatalf("expected private .git directory, got info=%v err=%v", gitInfoBefore, err)
	}
	var statBefore syscall.Stat_t
	if err := syscall.Stat(wsPath, &statBefore); err != nil {
		t.Fatal(err)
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

	// Verify inode preserved, private .git directory intact, HEAD reverted, files restored.
	var statAfter syscall.Stat_t
	if err := syscall.Stat(wsPath, &statAfter); err != nil {
		t.Fatal(err)
	}
	if statBefore.Ino != statAfter.Ino {
		t.Fatalf("workspace root inode changed: before=%d after=%d", statBefore.Ino, statAfter.Ino)
	}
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

func TestStateStoreMigratesV3ToV4Idempotently(t *testing.T) {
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
	v3Statements := []string{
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
		`CREATE UNIQUE INDEX sessions_name_unique_idx ON sessions(name)`,
		`INSERT INTO projects VALUES ('--tmp-v3--', '/tmp/v3', 1700000000, 1700000000)`,
		`INSERT INTO sessions VALUES ('v3-sess-1', '--tmp-v3--', '/tmp/v3', 'legacy-v3', '/state/r', '/state/h', '/state/l', '/dev/v3', '/home/work', 'work-v3', 'docker', 'worktree', '[]', 'img', '/bin/bash', 'main', 'abc123', '', '{}', 'stopped', 1700000000, 1700000000)`,
		`PRAGMA user_version = 3`,
	}
	for _, stmt := range v3Statements {
		if _, err := rawDB.Exec(stmt); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Open twice to verify idempotency.
	for attempt := 1; attempt <= 2; attempt++ {
		store, err := openStateStore(root)
		if err != nil {
			t.Fatalf("attempt %d openStateStore: %v", attempt, err)
		}
		version, err := readStateDBVersion(store.db)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		if version != stateDBVersion {
			_ = store.close()
			t.Fatalf("attempt %d version = %d, want %d", attempt, version, stateDBVersion)
		}

		ctx := context.Background()
		sess, err := store.getSession(ctx, "v3-sess-1")
		if err != nil {
			_ = store.close()
			t.Fatalf("attempt %d getSession: %v", attempt, err)
		}
		if sess.IsolationMode != isolationWorktree || sess.Profile != "" || sess.Offline {
			_ = store.close()
			t.Fatalf("attempt %d migrated session = (isolation=%q, profile=%q, offline=%v)", attempt, sess.IsolationMode, sess.Profile, sess.Offline)
		}
		if err := store.setTrustedConfig(ctx, "/tmp/v3/work.toml", "abcd", time.Now().UTC()); err != nil {
			_ = store.close()
			t.Fatalf("attempt %d setTrustedConfig: %v", attempt, err)
		}
		if err := store.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRootHelpRendersGroupedCommandSurface(t *testing.T) {
	var out, errOut bytes.Buffer
	cmd := newRootCommand("0.4.0-test", &out, &errOut)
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
			commands: []string{"on", "fork", "resume", "exec", "kill", "stop", "list", "status", "path", "events", "rm", "prune"},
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
