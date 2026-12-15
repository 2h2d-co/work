package work

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestV053Batch5_Item1_ContainerSpecVersionMigrationAndEnforcement(t *testing.T) {
	ctx := context.Background()

	// 1. Legacy v5 SQLite database without container_spec_version column:
	//    - openStateStoreReadOnly must succeed and default ContainerSpecVersion to 0.
	//    - openStateStore must idempotently add container_spec_version defaulting to 0.
	t.Run("migration and readonly compatibility", func(t *testing.T) {
		stateRoot := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(stateRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := stateDBPath(stateRoot)
		if err := createPrivateFileIfMissing(dbPath, "legacy state database"); err != nil {
			t.Fatal(err)
		}
		rawDB, err := sql.Open("sqlite3", stateSQLiteDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		legacyV5 := []string{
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
	isolation_mode TEXT NOT NULL DEFAULT 'worktree',
	attached_repos_json TEXT NOT NULL DEFAULT '[]',
	image TEXT NOT NULL,
	shell TEXT NOT NULL,
	branch TEXT NOT NULL,
	base_commit TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	labels_json TEXT NOT NULL DEFAULT '{}',
	profile TEXT NOT NULL DEFAULT '',
	offline INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL
)`,
			`INSERT INTO projects VALUES ('proj-legacy', '/tmp/legacy', 1700000000, 1700000000)`,
			`INSERT INTO sessions VALUES ('legacy-v5', 'proj-legacy', '/tmp/legacy', 'legacy-sess', '/state/r', '/state/h', '/state/l', '/dev/legacy', '/home/work', 'work-legacy-v5', 'docker', 'worktree', 'worktree', '[]', 'work-base:debian13-mise', '/bin/bash', 'main', '', '', '{}', '', 0, 'running', 1700000000, 1700000000)`,
			`PRAGMA user_version = 5`,
		}
		for _, stmt := range legacyV5 {
			if _, execErr := rawDB.Exec(stmt); execErr != nil {
				_ = rawDB.Close()
				t.Fatal(execErr)
			}
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}

		// Read-only open on unmigrated v5 DB must succeed with ContainerSpecVersion == 0.
		roStore, ver, err := openStateStoreReadOnly(stateRoot)
		if err != nil {
			t.Fatalf("openStateStoreReadOnly on legacy v5 DB failed: %v", err)
		}
		if ver != stateDBVersion {
			_ = roStore.close()
			t.Fatalf("version = %d, want %d", ver, stateDBVersion)
		}
		roSess, err := roStore.getSession(ctx, "legacy-v5")
		_ = roStore.close()
		if err != nil {
			t.Fatalf("roStore.getSession failed: %v", err)
		}
		if roSess.ContainerSpecVersion != 0 {
			t.Fatalf("unmigrated legacy ContainerSpecVersion = %d, want 0", roSess.ContainerSpecVersion)
		}

		// Read-write open migrates idempotently and preserves 0 for legacy rows.
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatalf("openStateStore migration failed: %v", err)
		}
		sess, err := store.getSession(ctx, "legacy-v5")
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		if sess.ContainerSpecVersion != 0 {
			_ = store.close()
			t.Fatalf("migrated legacy ContainerSpecVersion = %d, want 0", sess.ContainerSpecVersion)
		}
		if err := store.updateSessionContainerSpecVersion(ctx, "legacy-v5", currentContainerSpecVersion, time.Now()); err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		updated, err := store.getSession(ctx, "legacy-v5")
		_ = store.close()
		if err != nil {
			t.Fatal(err)
		}
		if updated.ContainerSpecVersion != currentContainerSpecVersion {
			t.Fatalf("updated ContainerSpecVersion = %d, want %d", updated.ContainerSpecVersion, currentContainerSpecVersion)
		}

		// Re-opening is idempotent.
		store2, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatalf("second openStateStore failed: %v", err)
		}
		_ = store2.close()
	})

	// 2. End-to-end: new `work on` and `work fork` stamp currentContainerSpecVersion;
	//    stale running container (spec 0) refuses with ErrCodeRestartRequired;
	//    `work stop` + `work resume` automatically recreates and upgrades to spec v2.
	t.Run("stamping, running refusal, and stopped auto-recreate", func(t *testing.T) {
		configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
		repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "spec-repo"))

		execCLI := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		code, outStr, errStr := execCLI("on", "spec-sess", "--workspace", repoDir, "--no-deps", "--detach", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on failed: code=%d stderr=%q", code, errStr)
		}
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(outStr), &created); err != nil {
			t.Fatal(err)
		}

		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := store.getSession(ctx, created.ID)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		if rec.ContainerSpecVersion != currentContainerSpecVersion {
			_ = store.close()
			t.Fatalf("created session ContainerSpecVersion = %d, want %d", rec.ContainerSpecVersion, currentContainerSpecVersion)
		}

		// Fork must also stamp currentContainerSpecVersion.
		code, forkOut, forkErr := execCLI("fork", "spec-sess", "spec-fork", "--no-deps", "--detach", "--json")
		if code != ExitSuccess {
			_ = store.close()
			t.Fatalf("work fork failed: code=%d stderr=%q", code, forkErr)
		}
		var forked forkSessionJSONOutput
		if err := json.Unmarshal([]byte(forkOut), &forked); err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		forkRec, err := store.getSession(ctx, forked.ID)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		if forkRec.ContainerSpecVersion != currentContainerSpecVersion {
			_ = store.close()
			t.Fatalf("forked session ContainerSpecVersion = %d, want %d", forkRec.ContainerSpecVersion, currentContainerSpecVersion)
		}

		// Simulate pre-v0.5.2 session (container_spec_version = 0) while container is running.
		if err := store.updateSessionContainerSpecVersion(ctx, created.ID, 0, time.Now()); err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		_ = store.close()

		// Running stale container must refuse `work exec` and `work resume` with ErrCodeRestartRequired.
		code, _, errStr = execCLI("exec", "spec-sess", "--", "echo", "hi")
		if code != ExitPolicyRefused {
			t.Fatalf("exec on stale running container exit = %d, want %d (stderr=%q)", code, ExitPolicyRefused, errStr)
		}
		if !strings.Contains(errStr, "work stop spec-sess && work resume spec-sess") {
			t.Fatalf("expected restart instructions in stderr, got %q", errStr)
		}
		// Verify structured JSON error code on `--if-exists reuse --json`.
		code, _, errStr = execCLI("on", "spec-sess", "--if-exists", "reuse", "--detach", "--json")
		if code != ExitPolicyRefused {
			t.Fatalf("reuse on stale running container exit = %d, want %d (stderr=%q)", code, ExitPolicyRefused, errStr)
		}
		var env ErrorEnvelope
		if err := json.Unmarshal([]byte(errStr), &env); err != nil {
			t.Fatalf("decode error envelope: %v (%q)", err, errStr)
		}
		if env.Error.Code != ErrCodeRestartRequired || env.Error.ExitCode != ExitPolicyRefused {
			t.Fatalf("error envelope = %+v, want code=%q exit=%d", env, ErrCodeRestartRequired, ExitPolicyRefused)
		}

		// Stop the stale container, then resume: must remove + recreate and upgrade spec version to 2.
		code, _, errStr = execCLI("stop", "spec-sess")
		if code != ExitSuccess {
			t.Fatalf("work stop failed: code=%d stderr=%q", code, errStr)
		}
		startsBefore := len(fakeDocker.startedSpecs)
		removedBefore := len(fakeDocker.removed)

		code, _, errStr = execCLI("exec", "spec-sess", "--", "echo", "upgraded")
		if code != ExitSuccess {
			t.Fatalf("exec after stop on stale container failed: code=%d stderr=%q", code, errStr)
		}
		if len(fakeDocker.removed) <= removedBefore || len(fakeDocker.startedSpecs) <= startsBefore {
			t.Fatalf("expected stopped stale container to be removed and recreated: removed=%d->%d started=%d->%d",
				removedBefore, len(fakeDocker.removed), startsBefore, len(fakeDocker.startedSpecs))
		}
		store, err = openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		upgraded, err := store.getSession(ctx, created.ID)
		_ = store.close()
		if err != nil {
			t.Fatal(err)
		}
		if upgraded.ContainerSpecVersion != currentContainerSpecVersion {
			t.Fatalf("upgraded ContainerSpecVersion = %d, want %d", upgraded.ContainerSpecVersion, currentContainerSpecVersion)
		}
	})
}

type preStartInspectRuntime struct {
	*fakeRuntime
	onEnsureStarted func(name string) error
}

func (r *preStartInspectRuntime) EnsureStarted(ctx context.Context, name string) error {
	if r.onEnsureStarted != nil {
		if err := r.onEnsureStarted(name); err != nil {
			return err
		}
	}
	return r.fakeRuntime.EnsureStarted(ctx, name)
}

func TestV053Batch5_Item2_LinuxSSHRelayFixedTmpParentValidationAndPreStart(t *testing.T) {
	ctx := context.Background()

	// 1. sessionSSHRelayDir must use fixed /tmp fallback regardless of $TMPDIR drift.
	t.Run("ignores TMPDIR drift on long stateRoot", func(t *testing.T) {
		sess := sessionRecord{ID: "abcdef12-3456-4789-8000-000000000001"}
		longStateRoot := "/home/very-long-username-for-testing/.local/state/work/nested/deeply/directory/path"
		want := filepath.Join(string(filepath.Separator)+"tmp", fmt.Sprintf("work-ssh-%d", os.Getuid()), "abcdef123456")

		t.Setenv("TMPDIR", "/tmp/shell-a")
		gotA := sessionSSHRelayDir(longStateRoot, sess)
		t.Setenv("TMPDIR", "/tmp/shell-b")
		gotB := sessionSSHRelayDir(longStateRoot, sess)

		if gotA != want || gotB != want {
			t.Fatalf("sessionSSHRelayDir drifted across TMPDIR: gotA=%q gotB=%q want=%q", gotA, gotB, want)
		}
	})

	// 2. openPrivateSSHRelayRoot / startSSHAgentRelay must validate parent dir (mode & symlink).
	t.Run("validates parent dir privacy and rejects symlinks", func(t *testing.T) {
		// Group-readable parent directory must be rejected.
		base := t.TempDir()
		wideParent := filepath.Join(base, "work-ssh-wide")
		if err := os.Mkdir(wideParent, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := openPrivateSSHRelayRoot(filepath.Join(wideParent, "sess1"), "ssh relay directory"); err == nil {
			t.Fatal("openPrivateSSHRelayRoot accepted 0750 parent directory")
		}
		if _, err := startSSHAgentRelay(filepath.Join(wideParent, "sess1"), filepath.Join(base, "up.sock")); err == nil {
			t.Fatal("startSSHAgentRelay accepted 0750 parent directory")
		}

		// Symlinked parent directory must be rejected.
		realTarget := filepath.Join(base, "real-parent")
		if err := os.Mkdir(realTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		linkParent := filepath.Join(base, "link-parent")
		if err := os.Symlink(realTarget, linkParent); err != nil {
			t.Fatal(err)
		}
		if _, err := openPrivateSSHRelayRoot(filepath.Join(linkParent, "sess1"), "ssh relay directory"); err == nil {
			t.Fatal("openPrivateSSHRelayRoot accepted symlinked parent directory")
		}
	})

	// 3. ensureSessionContainerRunningForOS("linux"):
	//    a) stopped SSH-enabled container missing /run/work-ssh mount must recreate;
	//    b) stopped SSH-enabled container WITH /run/work-ssh mount must prepare relay dir
	//       (0700) BEFORE rt.EnsureStarted runs (post-reboot /tmp wipe durability).
	t.Run("linux stopped container relay check and pre-start dir creation", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		// Use a short stateRoot so sessionSSHRelayDir stays inside our test TempDir when possible,
		// or handle cleanup of /tmp/work-ssh-<uid>/<shortID> cleanly.
		stateRoot := filepath.Join(t.TempDir(), "st")
		if err := os.Mkdir(stateRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(home, "config.toml")
		cfgText := fmt.Sprintf("[container]\nruntime = \"docker\"\nbase_image = %q\nshell = \"/bin/bash\"\nssh = true\n\n[state]\nroot = %q\n", defaultBuiltImage, filepath.ToSlash(stateRoot))
		if err := os.WriteFile(configPath, []byte(cfgText), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()

		repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "linux-ssh-repo"))
		target, err := detectWorkspaceTarget(ctx, repoDir, false)
		if err != nil {
			t.Fatal(err)
		}
		session, project, sessionRoot, err := prepareSessionWorkspaceReservation(cfg, ProjectConfig{}, target, sessionCreateOptions{Name: "linux-ssh-sess"}, runtimeDocker, defaultBuiltImage, "/bin/bash")
		if err != nil {
			t.Fatal(err)
		}
		if err := populateSessionWorkspace(ctx, ProjectConfig{}, target, sessionCreateOptions{Name: "linux-ssh-sess"}, &session); err != nil {
			t.Fatal(err)
		}
		session.ContainerSpecVersion = currentContainerSpecVersion
		session.Status = sessionStatusStopped
		if err := store.createSession(ctx, project, session); err != nil {
			t.Fatal(err)
		}
		defer cleanupSessionSSHRelayDir(stateRoot, session)
		_ = sessionRoot

		expectedRelayDir := sessionSSHRelayDir(stateRoot, session)
		_ = os.RemoveAll(expectedRelayDir)

		// Case (a): stopped container has .git mount and spec v2, but is MISSING /run/work-ssh mount -> MUST recreate!
		fakeA := newFakeRuntime()
		fakeA.states[session.ContainerName] = containerStateStopped
		fakeA.mounts[session.ContainerName] = []mountSpec{
			{Source: session.AttachedRepos[0].GitDir, Target: session.AttachedRepos[0].GitDir},
		}
		appA := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: fakeA}, nil)
		sessA := session
		if _, err := appA.ensureSessionContainerRunningForOS(ctx, "linux", cfg, store, &sessA, "", io.Discard); err != nil {
			t.Fatalf("case (a) ensureSessionContainerRunningForOS failed: %v", err)
		}
		if len(fakeA.removed) != 1 || len(fakeA.startedSpecs) != 1 {
			t.Fatalf("case (a) expected recreate when /run/work-ssh mount missing; removed=%v started=%d", fakeA.removed, len(fakeA.startedSpecs))
		}

		// Case (b): stopped container HAS .git mount, /run/work-ssh mount, and spec v2,
		//           but relay dir on host was wiped (simulating host reboot).
		//           prepareLinuxSSHRelayDir MUST recreate it as 0700 BEFORE rt.EnsureStarted runs!
		_ = os.RemoveAll(expectedRelayDir)
		fakeB := newFakeRuntime()
		fakeB.states[session.ContainerName] = containerStateStopped
		fakeB.mounts[session.ContainerName] = []mountSpec{
			{Source: session.AttachedRepos[0].GitDir, Target: session.AttachedRepos[0].GitDir},
			{Source: expectedRelayDir, Target: containerSSHRelayDir},
		}
		var sawRelayDirBeforeStart bool
		var relayModeBeforeStart os.FileMode
		spyRT := &preStartInspectRuntime{
			fakeRuntime: fakeB,
			onEnsureStarted: func(_ string) error {
				info, statErr := os.Lstat(expectedRelayDir)
				if statErr != nil {
					return fmt.Errorf("expected relay dir %s to exist before EnsureStarted: %w", expectedRelayDir, statErr)
				}
				sawRelayDirBeforeStart = info.IsDir() && info.Mode()&os.ModeSymlink == 0
				relayModeBeforeStart = info.Mode().Perm()
				return nil
			},
		}
		appB := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: spyRT}, nil)
		sessB := session
		if _, err := appB.ensureSessionContainerRunningForOS(ctx, "linux", cfg, store, &sessB, "", io.Discard); err != nil {
			t.Fatalf("case (b) ensureSessionContainerRunningForOS failed: %v", err)
		}
		if !sawRelayDirBeforeStart || relayModeBeforeStart != 0o700 {
			t.Fatalf("relay dir before EnsureStarted: exists=%t mode=%04o, want true & 0700", sawRelayDirBeforeStart, relayModeBeforeStart)
		}
		if len(fakeB.removed) != 0 || len(fakeB.startedSpecs) != 0 {
			t.Fatalf("case (b) should reuse stopped container via EnsureStarted, not recreate: removed=%v started=%d", fakeB.removed, len(fakeB.startedSpecs))
		}
	})
}

func TestV053Batch5_Item3_AuthoritativeRecordedRuntime(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
	fakeApple := newFakeRuntime()
	fakeApple.name = runtimeApple

	// Set config runtime = "auto" so auto-detection on macOS prefers docker over apple.
	cfgText := fmt.Sprintf("[container]\nruntime = \"auto\"\nbase_image = %q\nshell = \"/bin/bash\"\n\n[state]\nroot = %q\n", defaultBuiltImage, filepath.ToSlash(stateRoot))
	if err := os.WriteFile(configPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "apple-repo"))
	runtimes := map[string]containerRuntime{
		runtimeDocker: fakeDocker,
		runtimeApple:  fakeApple,
	}
	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// Create an Apple runtime session explicitly.
	code, outStr, errStr := execCLI("on", "apple-sess", "--workspace", repoDir, "--runtime", runtimeApple, "--no-deps", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --runtime apple failed: code=%d stderr=%q", code, errStr)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &created); err != nil {
		t.Fatal(err)
	}
	if created.Runtime != runtimeApple {
		t.Fatalf("created runtime = %q, want %q", created.Runtime, runtimeApple)
	}

	// Direct resolveSessionRuntime checks with "", "auto", "apple", conflicting "docker", invalid "podman".
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	sessRec, err := store.getSession(ctx, created.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, runtimes, nil)

	for _, flagVal := range []string{"", runtimeAuto, runtimeApple} {
		rt, rtErr := app.resolveSessionRuntime(ctx, cfg, sessRec, flagVal)
		if rtErr != nil {
			t.Fatalf("resolveSessionRuntime(%q) error = %v", flagVal, rtErr)
		}
		if rt.Name() != runtimeApple {
			t.Fatalf("resolveSessionRuntime(%q) = %q, want %q", flagVal, rt.Name(), runtimeApple)
		}
	}
	if _, conflictErr := app.resolveSessionRuntime(ctx, cfg, sessRec, runtimeDocker); conflictErr == nil {
		t.Fatal("resolveSessionRuntime(docker) on apple session succeeded; expected conflict error")
	} else if ExitCodeForError(conflictErr) != ExitConflict || ErrorCodeForError(conflictErr) != ErrCodeConflict {
		t.Fatalf("conflict error = (%d, %q, %v), want (%d, %q)", ExitCodeForError(conflictErr), ErrorCodeForError(conflictErr), conflictErr, ExitConflict, ErrCodeConflict)
	}
	if _, invalidErr := app.resolveSessionRuntime(ctx, cfg, sessRec, "podman"); invalidErr == nil {
		t.Fatal("resolveSessionRuntime(podman) succeeded; expected usage error")
	} else if ExitCodeForError(invalidErr) != ExitUsage {
		t.Fatalf("invalid runtime exit = %d, want %d", ExitCodeForError(invalidErr), ExitUsage)
	}

	// CLI commands with `--runtime auto` must use Apple, NEVER Docker.
	code, outStr, errStr = execCLI("exec", "apple-sess", "--runtime", "auto", "--", "echo", "hello")
	if code != ExitSuccess || !strings.Contains(outStr, "exec:") {
		t.Fatalf("exec --runtime auto failed: code=%d out=%q err=%q", code, outStr, errStr)
	}
	if len(fakeDocker.execSpecs) != 0 || len(fakeApple.execSpecs) == 0 {
		t.Fatalf("expected exec to run on apple only: docker=%d apple=%d", len(fakeDocker.execSpecs), len(fakeApple.execSpecs))
	}

	// Conflicting `--runtime docker` must fail on exec, stop, kill, rm, and rm --force without touching Docker or deleting the session!
	for _, cmdArgs := range [][]string{
		{"exec", "apple-sess", "--runtime", runtimeDocker, "--", "true"},
		{"stop", "apple-sess", "--runtime", runtimeDocker},
		{"kill", "apple-sess", "--runtime", runtimeDocker},
		{"rm", "apple-sess", "--runtime", runtimeDocker},
		{"rm", "apple-sess", "--force", "--runtime", runtimeDocker},
	} {
		code, _, errStr = execCLI(cmdArgs...)
		if code != ExitConflict {
			t.Fatalf("cmd %v exit = %d, want %d (stderr=%q)", cmdArgs, code, ExitConflict, errStr)
		}
	}
	if len(fakeDocker.removed) != 0 || len(fakeDocker.stopped) != 0 || len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("conflicting --runtime docker must never invoke docker runtime: removed=%v stopped=%v execs=%d",
			fakeDocker.removed, fakeDocker.stopped, len(fakeDocker.execSpecs))
	}

	// Stop & rm with empty / auto runtime succeed on Apple.
	code, _, errStr = execCLI("stop", "apple-sess", "--runtime", "auto")
	if code != ExitSuccess {
		t.Fatalf("stop --runtime auto failed: code=%d stderr=%q", code, errStr)
	}
	if len(fakeApple.stopped) != 1 {
		t.Fatalf("expected apple StopContainer call, got %v", fakeApple.stopped)
	}
	code, _, errStr = execCLI("rm", "apple-sess", "--runtime", "auto")
	if code != ExitSuccess {
		t.Fatalf("rm --runtime auto failed: code=%d stderr=%q", code, errStr)
	}
	if len(fakeApple.removed) != 1 {
		t.Fatalf("expected apple Remove call, got %v", fakeApple.removed)
	}
}

func TestV053Batch5_Item4_LatePrivateRepoTranscriptMounts(t *testing.T) {
	ctx := context.Background()

	// 1. With host ~/.pi/agent (+ notes-telemetry) and ~/.claude present:
	//    attaching a late private repo must trigger recreate in --plan, refuse --no-restart,
	//    refuse in-container work-attach, and recreate with transcript mounts on normal `work attach`.
	t.Run("requires recreate and blocks no-restart and control-spool when transcripts enabled", func(t *testing.T) {
		configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
		hostHome, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(hostHome, ".pi", "agent", "notes-telemetry"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(hostHome, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}

		wsRoot := filepath.Join(t.TempDir(), "priv-ws")
		initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

		rt := newSyncTestRuntime()
		_ = fakeDocker
		execCLI := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		code, outStr, errStr := execCLI("on", "priv-transcript", "--workspace", wsRoot, "--workspace-root", "--isolation", isolationPrivate, "--repos", "repo-a", "--no-deps", "--detach", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on failed: code=%d stderr=%q", code, errStr)
		}
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(outStr), &created); err != nil {
			t.Fatal(err)
		}

		// Create a late repo AFTER `work on` so its transcript dirs were NOT pre-mounted.
		initTestGitRepoAt(t, filepath.Join(wsRoot, "late-priv"))

		// a) `work attach --plan --json` must report WillRestartContainer = true.
		code, planOut, planErr := execCLI("attach", "priv-transcript", "late-priv", "--no-deps", "--plan", "--json")
		if code != ExitSuccess {
			t.Fatalf("attach --plan failed: code=%d stderr=%q", code, planErr)
		}
		var attachPlan attachPlanOutput
		if err := json.Unmarshal([]byte(planOut), &attachPlan); err != nil {
			t.Fatal(err)
		}
		if !attachPlan.WillRestartContainer {
			t.Fatalf("expected will_restart_container=true for late private repo with Pi/Claude enabled; got %+v", attachPlan)
		}

		// b) `work attach --no-restart --json` must refuse with ExitPolicyRefused + ErrCodeRestartRequired.
		code, _, noRestartErr := execCLI("attach", "priv-transcript", "late-priv", "--no-deps", "--no-restart", "--json")
		if code != ExitPolicyRefused {
			t.Fatalf("attach --no-restart exit = %d, want %d (stderr=%q)", code, ExitPolicyRefused, noRestartErr)
		}
		var env ErrorEnvelope
		if err := json.Unmarshal([]byte(noRestartErr), &env); err != nil {
			t.Fatalf("decode error envelope: %v (%q)", err, noRestartErr)
		}
		if env.Error.Code != ErrCodeRestartRequired {
			t.Fatalf("error code = %q, want %q", env.Error.Code, ErrCodeRestartRequired)
		}
		if _, statErr := os.Stat(filepath.Join(created.WorkspacePath, "late-priv")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("transactional --no-restart must not create worktree, statErr=%v", statErr)
		}

		// c) In-container control spool `work-attach` must refuse without restarting.
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		sessRec, err := store.getSession(ctx, created.ID)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		startedBefore, _, _ := rt.snapshotSpecs()
		ctrlMount, _ := findMountByTarget(startedBefore[0].Mounts, containerControlMountDir)
		manifestMount, _ := findMountByTarget(startedBefore[0].Mounts, containerManifestMountDir)
		helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

		watcherApp := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		watcher, err := startControlSpoolWatcher(ctx, watcherApp, cfg, store, rt, sessRec)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		_, stderrHelper, helperErr := runWorkAttachHelper(ctx, helperPath, ctrlMount.Source, "late-priv")
		watcher.Stop()
		_ = store.close()
		if helperErr == nil || !strings.Contains(stderrHelper, "transcript directory") {
			t.Fatalf("expected control-spool work-attach refusal for missing transcript mount; err=%v stderr=%q", helperErr, stderrHelper)
		}

		// d) Host `work attach` (allowing restart) must recreate container with Pi & Claude transcript mounts for late-priv!
		code, _, attachErr := execCLI("attach", "priv-transcript", "late-priv", "--no-deps", "--json")
		if code != ExitSuccess {
			t.Fatalf("work attach failed: code=%d stderr=%q", code, attachErr)
		}
		startedAfter, _, removedAfter := rt.snapshotSpecs()
		if len(removedAfter) != 1 || len(startedAfter) != 2 {
			t.Fatalf("expected container recreate on late private repo attach: removed=%v started=%d", removedAfter, len(startedAfter))
		}
		newSpec := startedAfter[1]
		lateContainerPath := path.Join(created.ContainerPath, "late-priv")
		wantTargets := []string{
			path.Join(created.ContainerHome, ".pi", "agent", "sessions", projectKeyForPath(lateContainerPath)),
			path.Join(created.ContainerHome, ".pi", "agent", "notes-telemetry", projectKeyForPath(lateContainerPath)),
			path.Join(created.ContainerHome, ".claude", "projects", claudeProjectKeyForPath(lateContainerPath)),
		}
		for _, wantTarget := range wantTargets {
			if _, ok := findMountByTarget(newSpec.Mounts, wantTarget); !ok {
				t.Fatalf("recreated container spec missing transcript mount %q; mounts=%+v", wantTarget, newSpec.Mounts)
			}
		}
	})

	// 2. When Pi and Claude are both disabled in the profile, attaching a late private repo
	//    must succeed with ZERO container restart (--plan, --no-restart, and control spool).
	t.Run("zero restart when pi and claude are disabled in profile", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		stateRoot := filepath.Join(home, ".local", "state", "work")
		configPath := filepath.Join(home, "config.toml")
		cfgText := fmt.Sprintf("[container]\nruntime = \"docker\"\nbase_image = %q\nshell = \"/bin/bash\"\n\n[state]\nroot = %q\n\n[profiles.noagents]\nextends = \"trusted\"\ntools = [\"gh\"]\n", defaultBuiltImage, filepath.ToSlash(stateRoot))
		if err := os.WriteFile(configPath, []byte(cfgText), 0o600); err != nil {
			t.Fatal(err)
		}

		wsRoot := filepath.Join(t.TempDir(), "priv-noagents-ws")
		initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

		rt := newSyncTestRuntime()
		execCLI := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		code, outStr, errStr := execCLI("on", "priv-noagents", "--workspace", wsRoot, "--workspace-root", "--isolation", isolationPrivate, "--profile", "noagents", "--repos", "repo-a", "--no-deps", "--detach", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on failed: code=%d stderr=%q", code, errStr)
		}
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(outStr), &created); err != nil {
			t.Fatal(err)
		}

		initTestGitRepoAt(t, filepath.Join(wsRoot, "late-noagents"))
		initTestGitRepoAt(t, filepath.Join(wsRoot, "late-noagents-spool"))

		code, planOut, planErr := execCLI("attach", "priv-noagents", "late-noagents", "--no-deps", "--plan", "--json")
		if code != ExitSuccess {
			t.Fatalf("attach --plan failed: code=%d stderr=%q", code, planErr)
		}
		var attachPlan attachPlanOutput
		if err := json.Unmarshal([]byte(planOut), &attachPlan); err != nil {
			t.Fatal(err)
		}
		if attachPlan.WillRestartContainer {
			t.Fatalf("expected will_restart_container=false when Pi & Claude disabled; got %+v", attachPlan)
		}

		code, _, errStr = execCLI("attach", "priv-noagents", "late-noagents", "--no-deps", "--no-restart", "--json")
		if code != ExitSuccess {
			t.Fatalf("attach --no-restart failed when Pi & Claude disabled: code=%d stderr=%q", code, errStr)
		}

		// Also verify in-container work-attach succeeds with zero restart when Pi & Claude are disabled.
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		sessRec, err := store.getSession(ctx, created.ID)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		startedBefore, _, _ := rt.snapshotSpecs()
		ctrlMount, _ := findMountByTarget(startedBefore[0].Mounts, containerControlMountDir)
		manifestMount, _ := findMountByTarget(startedBefore[0].Mounts, containerManifestMountDir)
		helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

		watcherApp := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		watcher, err := startControlSpoolWatcher(ctx, watcherApp, cfg, store, rt, sessRec)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		stdoutHelper, stderrHelper, helperErr := runWorkAttachHelper(ctx, helperPath, ctrlMount.Source, "late-noagents-spool")
		watcher.Stop()
		_ = store.close()
		if helperErr != nil {
			t.Fatalf("expected control-spool attach to succeed when Pi & Claude disabled; err=%v stdout=%q stderr=%q", helperErr, stdoutHelper, stderrHelper)
		}

		started, _, removed := rt.snapshotSpecs()
		if len(started) != 1 || len(removed) != 0 {
			t.Fatalf("expected zero restart when Pi & Claude disabled; started=%d removed=%d", len(started), len(removed))
		}
	})
}

func TestV053Batch5_Item5_ReviewProfileReadOnlyWorkspaceDeps(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
	cowSupported := supportsCoW(stateRoot)

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "review-deps-repo"))
	commitFileInRepo(t, repoDir, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages: {v: 1}\n", "add pnpm lock")

	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// 1. Cold miss on --profile review:
	//    --plan reports readonly_workspace; work on runs ZERO container dep execs.
	code, planOut, planErr := execCLI("on", "rev-cold", "--workspace", repoDir, "--profile", profileReview, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("review cold plan failed: code=%d stderr=%q", code, planErr)
	}
	var coldPlan onPlanOutput
	if err := json.Unmarshal([]byte(planOut), &coldPlan); err != nil {
		t.Fatal(err)
	}
	wantMissStatus := depPlanStatusReadOnlyWorkspace
	if !cowSupported {
		wantMissStatus = depPlanStatusUnsupported
	}
	if len(coldPlan.DepsPlan) != 1 || coldPlan.DepsPlan[0].Status != wantMissStatus {
		t.Fatalf("review cold deps_plan = %+v, want %q", coldPlan.DepsPlan, wantMissStatus)
	}

	fakeDocker.execSpecs = nil
	code, onOut, onErr := execCLI("on", "rev-cold", "--workspace", repoDir, "--profile", profileReview, "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --profile review (cold) failed: code=%d stderr=%q", code, onErr)
	}
	if len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("review profile must never run Phase 2 container dep install; execs=%+v", fakeDocker.execSpecs)
	}
	var coldCreated sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &coldCreated); err != nil {
		t.Fatal(err)
	}

	if !cowSupported {
		return
	}

	// 2. Seed an exact cache entry for v1 and verify:
	//    - exact hit on v1 IS CoW-cloned in Phase 1 and reported as "hit" in --plan!
	//    - near-hit on v2 (changed lockfile) is reported as "readonly_workspace" in --plan,
	//      NEVER pre-clones stale v1 node_modules into worktree, and runs ZERO container execs!
	canonicalRepo, err := evalSymlinksOrAbs(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	specs, err := resolveRepoDepTargetsForTrust(canonicalRepo, ProjectConfig{}, false)
	if err != nil || len(specs) != 1 {
		t.Fatalf("resolveRepoDepTargetsForTrust = (%+v, %v)", specs, err)
	}
	imageKey := resolveImageKeyForDeps(ctx, fakeDocker, defaultBuiltImage)
	containerWorkdir := "/dev/" + filepath.Base(canonicalRepo)
	v1Hash, err := computeDepCacheHash(canonicalRepo, specs[0], containerWorkdir, imageKey)
	if err != nil {
		t.Fatal(err)
	}
	reviewProf, ok := builtinProfileBase(profileReview)
	if !ok {
		t.Fatalf("missing builtin profile %q", profileReview)
	}
	targetCacheDir := depsTargetCacheDir(stateRoot, depsCacheTier(reviewProf, false), currentTargetLinuxPlatform(), canonicalRepo, specs[0].ID)
	seedTree := filepath.Join(t.TempDir(), "seed-v1")
	if err := os.MkdirAll(filepath.Join(seedTree, "node_modules", "pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seedTree, "node_modules", "pkg", "ver.txt"), []byte("v1-exact"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := captureDepCacheFromWorktree(targetCacheDir, specs[0], v1Hash, seedTree); err != nil {
		t.Fatal(err)
	}

	// Exact hit check on --profile review:
	code, hitPlanOut, hitPlanErr := execCLI("on", "rev-hit", "--workspace", repoDir, "--profile", profileReview, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("review hit plan failed: code=%d stderr=%q", code, hitPlanErr)
	}
	var hitPlan onPlanOutput
	if err := json.Unmarshal([]byte(hitPlanOut), &hitPlan); err != nil {
		t.Fatal(err)
	}
	if len(hitPlan.DepsPlan) != 1 || hitPlan.DepsPlan[0].Status != depPlanStatusHit {
		t.Fatalf("review exact hit deps_plan = %+v, want hit", hitPlan.DepsPlan)
	}

	fakeDocker.execSpecs = nil
	code, hitOnOut, hitOnErr := execCLI("on", "rev-hit", "--workspace", repoDir, "--profile", profileReview, "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --profile review (exact hit) failed: code=%d stderr=%q", code, hitOnErr)
	}
	if len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("expected zero container execs on review exact hit; got %+v", fakeDocker.execSpecs)
	}
	var hitCreated sessionJSONOutput
	if err := json.Unmarshal([]byte(hitOnOut), &hitCreated); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(hitCreated.WorkspacePath, "node_modules", "pkg", "ver.txt"))
	if err != nil || string(data) != "v1-exact" {
		t.Fatalf("expected Phase 1 exact CoW hit cloned into review worktree; data=%q err=%v", string(data), err)
	}

	// Advance lockfile to v2 -> now v1 in cache is a NEAR-HIT.
	commitFileInRepo(t, repoDir, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages: {v: 2}\n", "bump pnpm lock v2")

	code, nearPlanOut, nearPlanErr := execCLI("on", "rev-near", "--workspace", repoDir, "--profile", profileReview, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("review near-hit plan failed: code=%d stderr=%q", code, nearPlanErr)
	}
	var nearPlan onPlanOutput
	if err := json.Unmarshal([]byte(nearPlanOut), &nearPlan); err != nil {
		t.Fatal(err)
	}
	if len(nearPlan.DepsPlan) != 1 || nearPlan.DepsPlan[0].Status != depPlanStatusReadOnlyWorkspace {
		t.Fatalf("review near-hit deps_plan = %+v, want %q", nearPlan.DepsPlan, depPlanStatusReadOnlyWorkspace)
	}

	fakeDocker.execSpecs = nil
	code, nearOnOut, nearOnErr := execCLI("on", "rev-near", "--workspace", repoDir, "--profile", profileReview, "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --profile review (near-hit) failed: code=%d stderr=%q", code, nearOnErr)
	}
	if len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("review near-hit must run zero container execs; got %+v", fakeDocker.execSpecs)
	}
	var nearCreated sessionJSONOutput
	if err := json.Unmarshal([]byte(nearOnOut), &nearCreated); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(nearCreated.WorkspacePath, "node_modules")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("review near-hit must NEVER plant stale node_modules in worktree; statErr=%v", statErr)
	}

	// Defense-in-depth: direct call to completeContainerDepsForSessionWithStore on review profile must also be a no-op.
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
	fakeDocker.execSpecs = nil
	directPending := []pendingDepTarget{{
		repo:             attachedRepo{Name: "review-deps-repo", SourcePath: canonicalRepo, WorktreePath: nearCreated.WorkspacePath},
		spec:             specs[0],
		targetRoot:       nearCreated.WorkspacePath,
		containerWorkdir: containerWorkdir,
		cacheHash:        "deadbeef12345678",
		targetCacheDir:   targetCacheDir,
		cfg:              cfg,
		stateRoot:        stateRoot,
	}}
	if err := app.completeContainerDepsForSessionWithStore(ctx, cfg, nil, fakeDocker, sessionRecord{
		ContainerName: nearCreated.ContainerName,
		Profile:       profileReview,
		Shell:         "/bin/bash",
	}, directPending, true); err != nil {
		t.Fatalf("completeContainerDepsForSessionWithStore(review) err = %v", err)
	}
	if len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("direct Phase 2 on review profile must not exec; got %+v", fakeDocker.execSpecs)
	}
	if _, statErr := os.Stat(filepath.Join(nearCreated.WorkspacePath, "node_modules")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("direct Phase 2 on review profile must not pre-clone stale near-hit; statErr=%v", statErr)
	}
}

func TestV053Batch5_Item6_BaseRefConsistencyAndConflictParity(t *testing.T) {
	ctx := context.Background()

	// Part A: deps.go loads work.toml from repo.WorktreePath (O_NOFOLLOW) and verifies trust
	// against (canonicalWorkTOMLPath(repo.SourcePath), sha256(worktreeRaw)) so untrusted --base
	// NEVER inherits main's trusted work.toml (keeping --no-build on uv!).
	t.Run("deps loads worktree work.toml and keeps uv --no-build on untrusted base ref", func(t *testing.T) {
		configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
		if !supportsCoW(stateRoot) {
			t.Skip("filesystem does not support CoW")
		}
		repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "base-deps-repo"))
		commitFileInRepo(t, repoDir, "uv.lock", "version = 1\n", "add uv lock v1")
		commitFileInRepo(t, repoDir, "work.toml", "# untrusted PR version\n", "add PR work.toml")
		prSHA, err := gitResolveCommit(ctx, repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		// Advance main with a different work.toml and trust main's work.toml!
		commitFileInRepo(t, repoDir, "work.toml", "# main trusted version\n", "update main work.toml")
		execCLI := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}
		if code, _, errStr := execCLI("trust", repoDir); code != ExitSuccess {
			t.Fatalf("work trust failed: code=%d stderr=%q", code, errStr)
		}

		// Launch session at --base <prSHA>: uv sync MUST include --no-build because PR's work.toml != trusted main SHA!
		fakeDocker.execSpecs = nil
		code, onOut, onErr := execCLI("on", "pr-uv-sess", "--workspace", repoDir, "--base", prSHA, "--detach", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on --base prSHA failed: code=%d stderr=%q", code, onErr)
		}
		var uvCmd string
		for _, spec := range fakeDocker.execSpecs {
			if len(spec.Command) >= 3 && strings.Contains(spec.Command[2], "uv sync") {
				uvCmd = spec.Command[2]
				break
			}
		}
		if !strings.Contains(uvCmd, "--no-build") {
			t.Fatalf("untrusted --base ref inherited main trust! uv command = %q (want --no-build)", uvCmd)
		}

		// Also verify symlinked work.toml in worktree is refused by loadProjectConfigWithRawInWorktree.
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &created); err != nil {
			t.Fatal(err)
		}
		secretFile := filepath.Join(t.TempDir(), "host-secret.toml")
		if err := os.WriteFile(secretFile, []byte("ports = [9999]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wtWorkTOML := filepath.Join(created.WorkspacePath, "work.toml")
		if err := os.Remove(wtWorkTOML); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretFile, wtWorkTOML); err != nil {
			t.Fatal(err)
		}
		if _, _, _, symErr := loadProjectConfigWithRawInWorktree(created.WorkspacePath, ""); symErr == nil {
			t.Fatal("loadProjectConfigWithRawInWorktree accepted symlinked work.toml")
		}
	})

	// Part B: runOnPlanLocal and runOnLocal read <baseRef>:work.toml and <baseRef>:pitchfork.toml
	// via git show on single-repo sessions so Image, Ports, Hooks, Trust all match <baseRef>.
	t.Run("runOnLocal and runOnPlanLocal read baseRef work.toml and pitchfork.toml", func(t *testing.T) {
		configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
		repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "base-meta-repo"))

		v1WorkTOML := "ports = [4001]\n\n[container]\nimage = \"custom-app:v1\"\n\n[hooks]\non_create = [\"echo v1-hook\"]\n"
		v1Pitchfork := "[daemons.api]\nrun = \"true\"\nport = 4002\n"
		commitFileInRepo(t, repoDir, "work.toml", v1WorkTOML, "v1 work.toml")
		commitFileInRepo(t, repoDir, "pitchfork.toml", v1Pitchfork, "v1 pitchfork.toml")
		v1SHA, err := gitResolveCommit(ctx, repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		v2WorkTOML := "ports = [5001]\n\n[container]\nimage = \"custom-app:v2\"\n"
		v2Pitchfork := "[daemons.web]\nrun = \"true\"\nport = 5002\n"
		commitFileInRepo(t, repoDir, "work.toml", v2WorkTOML, "v2 work.toml")
		commitFileInRepo(t, repoDir, "pitchfork.toml", v2Pitchfork, "v2 pitchfork.toml")

		execCLI := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		// Trust main (v2) ONLY.
		if code, _, errStr := execCLI("trust", repoDir); code != ExitSuccess {
			t.Fatalf("trust main failed: code=%d stderr=%q", code, errStr)
		}

		// 1. `--base <v1> --plan --json` must report v1's image, ports (4001 + 4002), hooks=true, trust_required=true, trusted=false.
		code, planOut, planErr := execCLI("on", "base-v1-sess", "--workspace", repoDir, "--base", v1SHA, "--no-deps", "--plan", "--json")
		if code != ExitSuccess {
			t.Fatalf("plan --base v1 failed: code=%d stderr=%q", code, planErr)
		}
		var v1Plan onPlanOutput
		if err := json.Unmarshal([]byte(planOut), &v1Plan); err != nil {
			t.Fatal(err)
		}
		if v1Plan.Image != "custom-app:v1" {
			t.Fatalf("v1 plan image = %q, want custom-app:v1", v1Plan.Image)
		}
		if !v1Plan.HooksConfigured || !v1Plan.TrustRequired || v1Plan.Trusted {
			t.Fatalf("v1 plan hooks/trust = (hooks=%t req=%t trusted=%t), want (true, true, false)",
				v1Plan.HooksConfigured, v1Plan.TrustRequired, v1Plan.Trusted)
		}
		var planPortNums []int
		for _, p := range v1Plan.Ports {
			planPortNums = append(planPortNums, p.ContainerPort)
		}
		if !slices.Contains(planPortNums, 4001) || !slices.Contains(planPortNums, 4002) || slices.Contains(planPortNums, 5001) || slices.Contains(planPortNums, 5002) {
			t.Fatalf("v1 plan ports = %+v, want 4001 & 4002 only", v1Plan.Ports)
		}

		// 2. `work on --base <v1>` must refuse because v1's work.toml is untrusted (main's trust does not cover v1!).
		code, _, untrustedErr := execCLI("on", "base-v1-sess", "--workspace", repoDir, "--base", v1SHA, "--no-deps", "--detach", "--json")
		if code != ExitPolicyRefused {
			t.Fatalf("untrusted --base v1 exit = %d, want %d (stderr=%q)", code, ExitPolicyRefused, untrustedErr)
		}

		// 3. Trust v1's work.toml hash directly in SQLite and verify `work on --base <v1>` uses v1's image, ports, and hooks!
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		canonicalTOML, err := canonicalWorkTOMLPath(repoDir)
		if err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		if err := store.setTrustedConfig(ctx, canonicalTOML, sha256Hex([]byte(v1WorkTOML)), time.Now().UTC()); err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		_ = store.close()

		fakeDocker.startedSpecs = nil
		fakeDocker.execSpecs = nil
		code, onOut, onErr := execCLI("on", "base-v1-sess", "--workspace", repoDir, "--base", v1SHA, "--no-deps", "--detach", "--json")
		if code != ExitSuccess {
			t.Fatalf("trusted --base v1 failed: code=%d stderr=%q", code, onErr)
		}
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &created); err != nil {
			t.Fatal(err)
		}
		if created.Image != "custom-app:v1" {
			t.Fatalf("created image = %q, want custom-app:v1", created.Image)
		}
		if len(fakeDocker.startedSpecs) != 1 || fakeDocker.startedSpecs[0].Image != "custom-app:v1" {
			t.Fatalf("started spec image = %+v, want custom-app:v1", fakeDocker.startedSpecs)
		}
		var startedPortNums []int
		for _, p := range fakeDocker.startedSpecs[0].Ports {
			startedPortNums = append(startedPortNums, p.ContainerPort)
		}
		if !slices.Contains(startedPortNums, 4001) || !slices.Contains(startedPortNums, 4002) || slices.Contains(startedPortNums, 5001) {
			t.Fatalf("started spec ports = %+v, want 4001 & 4002", fakeDocker.startedSpecs[0].Ports)
		}
		ranV1Hook := false
		for _, ex := range fakeDocker.execSpecs {
			if len(ex.Command) >= 3 && ex.Command[2] == "echo v1-hook" {
				ranV1Hook = true
			}
		}
		if !ranV1Hook {
			t.Fatalf("expected v1 on_create hook to run; execSpecs=%+v", fakeDocker.execSpecs)
		}
	})

	// Part C: runOnPlanReuseLocal reports stopped-container recreate (spec version / missing mount)
	// and PendingPrep repos (deps plan + hooks/trust).
	t.Run("runOnPlanReuseLocal reports stopped recreate and PendingPrep repos", func(t *testing.T) {
		configPath, stateRoot, fakeDocker := initTestConfigAndFakeRuntime(t)
		wsRoot := filepath.Join(t.TempDir(), "reuse-plan-ws")
		initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
		repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
		commitFileInRepo(t, repoB, "pnpm-lock.yaml", "lockfileVersion: '9.0'\n", "add lockfile")
		commitFileInRepo(t, repoB, "work.toml", "[hooks]\non_attach = [\"echo attach-b\"]\n", "add attach hook")

		execCLI := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		// Trust repo-b before creating/attaching.
		if code, _, errStr := execCLI("trust", repoB); code != ExitSuccess {
			t.Fatalf("trust repo-b failed: code=%d stderr=%q", code, errStr)
		}

		code, onOut, onErr := execCLI("on", "reuse-pending", "--workspace", wsRoot, "--workspace-root", "--repos", "repo-a", "--no-deps", "--detach", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on failed: code=%d stderr=%q", code, onErr)
		}
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &created); err != nil {
			t.Fatal(err)
		}

		// Stop container, attach repo-b with --no-restart (creates PendingPrep=true on repo-b),
		// and downgrade container_spec_version to 0 + mark imageMissing=true to verify WillRecreateContainer & WillBuildImage!
		if code, _, errStr := execCLI("stop", "reuse-pending"); code != ExitSuccess {
			t.Fatalf("stop failed: code=%d stderr=%q", code, errStr)
		}
		if code, _, errStr := execCLI("attach", "reuse-pending", "repo-b", "--no-restart", "--json"); code != ExitSuccess {
			t.Fatalf("attach on stopped container failed: code=%d stderr=%q", code, errStr)
		}

		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.updateSessionContainerSpecVersion(ctx, created.ID, 0, time.Now()); err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		_ = store.close()

		fakeDocker.imageMissing = true
		code, planOut, planErr := execCLI("on", "reuse-pending", "--if-exists", "reuse", "--plan", "--json")
		if code != ExitSuccess {
			t.Fatalf("reuse --plan failed: code=%d stderr=%q", code, planErr)
		}
		var reusePlan onPlanOutput
		if err := json.Unmarshal([]byte(planOut), &reusePlan); err != nil {
			t.Fatal(err)
		}
		if !reusePlan.WillRecreateContainer || !reusePlan.WillBuildImage {
			t.Fatalf("expected WillRecreateContainer=true and WillBuildImage=true on stopped legacy container; got %+v", reusePlan)
		}
		if !slices.Equal(reusePlan.PendingPrepRepos, []string{"repo-b"}) {
			t.Fatalf("PendingPrepRepos = %v, want [repo-b]", reusePlan.PendingPrepRepos)
		}
		if len(reusePlan.DepsPlan) != 1 || reusePlan.DepsPlan[0].Repo != "repo-b" || reusePlan.DepsPlan[0].Target != "auto-pnpm" {
			t.Fatalf("reuse DepsPlan = %+v, want repo-b/auto-pnpm", reusePlan.DepsPlan)
		}
		if !reusePlan.HooksConfigured || !reusePlan.TrustRequired || !reusePlan.Trusted {
			t.Fatalf("reuse hooks/trust = (hooks=%t req=%t trusted=%t), want (true, true, true)",
				reusePlan.HooksConfigured, reusePlan.TrustRequired, reusePlan.Trusted)
		}
	})

	// Part D: createLinkedWorktree AND createPrivateGitRepo both return ExitConflict
	// when baseRef != "" and branch already exists at a different commit, and both succeed
	// when branch points to the exact resolved baseRef commit.
	t.Run("existing branch with mismatched baseRef returns ExitConflict in both worktree and private modes", func(t *testing.T) {
		repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "conflict-repo"))
		v1SHA, err := gitResolveCommit(ctx, repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, repoDir, "branch", "feat-existing", v1SHA); err != nil {
			t.Fatal(err)
		}
		commitFileInRepo(t, repoDir, "next.txt", "v2\n", "commit v2")
		v2SHA, err := gitResolveCommit(ctx, repoDir, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		// Mismatched baseRef (v2SHA != feat-existing@v1SHA) MUST return ExitConflict in BOTH modes.
		wtConflictDest := filepath.Join(t.TempDir(), "wt-conflict")
		_, wtErr := createLinkedWorktree(ctx, "conflict-repo", repoDir, wtConflictDest, "feat-existing", v2SHA)
		if wtErr == nil {
			t.Fatal("createLinkedWorktree succeeded despite existing branch != baseRef; expected ExitConflict")
		}
		if ExitCodeForError(wtErr) != ExitConflict || ErrorCodeForError(wtErr) != ErrCodeConflict {
			t.Fatalf("createLinkedWorktree conflict err = (%d, %q, %v), want (%d, %q)",
				ExitCodeForError(wtErr), ErrorCodeForError(wtErr), wtErr, ExitConflict, ErrCodeConflict)
		}

		privConflictDest := filepath.Join(t.TempDir(), "priv-conflict")
		_, privErr := createPrivateGitRepo(ctx, "conflict-repo", repoDir, privConflictDest, "feat-existing", v2SHA)
		if privErr == nil {
			t.Fatal("createPrivateGitRepo succeeded despite existing branch != baseRef; expected ExitConflict")
		}
		if ExitCodeForError(privErr) != ExitConflict || ErrorCodeForError(privErr) != ErrCodeConflict {
			t.Fatalf("createPrivateGitRepo conflict err = (%d, %q, %v), want (%d, %q)",
				ExitCodeForError(privErr), ErrorCodeForError(privErr), privErr, ExitConflict, ErrCodeConflict)
		}

		// Matching baseRef (v1SHA == feat-existing@v1SHA) MUST succeed in BOTH modes.
		wtMatchDest := filepath.Join(t.TempDir(), "wt-match")
		wtRepo, wtMatchErr := createLinkedWorktree(ctx, "conflict-repo", repoDir, wtMatchDest, "feat-existing", v1SHA)
		if wtMatchErr != nil {
			t.Fatalf("createLinkedWorktree matching baseRef failed: %v", wtMatchErr)
		}
		defer func() { _ = removeLinkedWorktree(ctx, repoDir, wtRepo.WorktreePath) }()
		if wtRepo.BaseCommit != v1SHA {
			t.Fatalf("wtRepo.BaseCommit = %q, want %q", wtRepo.BaseCommit, v1SHA)
		}

		privMatchDest := filepath.Join(t.TempDir(), "priv-match")
		privRepo, privMatchErr := createPrivateGitRepo(ctx, "conflict-repo", repoDir, privMatchDest, "feat-existing", v1SHA)
		if privMatchErr != nil {
			t.Fatalf("createPrivateGitRepo matching baseRef failed: %v", privMatchErr)
		}
		if privRepo.BaseCommit != v1SHA {
			t.Fatalf("privRepo.BaseCommit = %q, want %q", privRepo.BaseCommit, v1SHA)
		}
	})
}
