package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestV060WholeTreeSnapshotSplitIndexActiveRebaseAndQuiesce(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "mono")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), errOut.String(), err
	}

	if _, _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	onOut, errStr, err := runCLI("on", "snap-v6", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v (stderr=%q)", err, errStr)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	apiDir := filepath.Join(sess.WorkspacePath, "api")

	// Enable Git split-index AND simulate an in-progress interactive rebase state inside .git/rebase-merge.
	if _, err := runGit(ctx, apiDir, "update-index", "--split-index"); err != nil {
		t.Fatalf("enable split-index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "staged.txt"), []byte("split-staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, apiDir, "add", "staged.txt"); err != nil {
		t.Fatal(err)
	}
	rebaseMergeDir := filepath.Join(apiDir, ".git", "rebase-merge")
	if err := os.MkdirAll(rebaseMergeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rebaseMergeDir, "head-name"), []byte("refs/heads/"+sess.Branch+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rebaseMergeDir, "msgnum"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Save snapshot while Docker container is running -> must pause & unpause around clone!
	pausesBefore := len(fakeDocker.paused)
	unpausesBefore := len(fakeDocker.unpaused)
	if _, errStr, err := runCLI("snapshot", "save", "snap-v6", "mid-rebase", "--json"); err != nil {
		t.Fatalf("snapshot save failed: %v (stderr=%q)", err, errStr)
	}
	if len(fakeDocker.paused) != pausesBefore+1 || len(fakeDocker.unpaused) != unpausesBefore+1 {
		t.Fatalf("expected docker pause+unpause quiesce during snapshot save, paused=%v unpaused=%v", fakeDocker.paused, fakeDocker.unpaused)
	}

	// Attach a second repo AFTER the snapshot and clobber rebase state & files.
	if _, errStr, err := runCLI("attach", "snap-v6", "web", "--no-deps", "--json"); err != nil {
		t.Fatalf("attach web failed: %v (stderr=%q)", err, errStr)
	}
	if err := os.RemoveAll(rebaseMergeDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "staged.txt"), []byte("mutated-after\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Restore snapshot without --force refuses because post-snapshot repo `web` would be removed.
	if _, _, guardErr := runCLI("snapshot", "restore", "snap-v6", "mid-rebase", "--json"); guardErr == nil {
		t.Fatal("expected snapshot restore without --force to refuse silent removal of later-attached repo web")
	} else if ExitCodeForError(guardErr) != ExitPolicyRefused || !strings.Contains(guardErr.Error(), "web") {
		t.Fatalf("unexpected guard error (exit %d): %v", ExitCodeForError(guardErr), guardErr)
	}

	// Restore snapshot with --force -> atomically swaps workspace, restores SQLite AttachedRepos to [api],
	// removes & restarts stateless container, and brings back split-index & .git/rebase-merge!
	removesBefore := len(fakeDocker.removed)
	startsBefore := len(fakeDocker.startedSpecs)
	if _, errStr, err := runCLI("snapshot", "restore", "snap-v6", "mid-rebase", "--force", "--json"); err != nil {
		t.Fatalf("snapshot restore failed: %v (stderr=%q)", err, errStr)
	}
	if len(fakeDocker.removed) != removesBefore+1 || len(fakeDocker.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected container remove+restart on snapshot restore, removed=%d->%d started=%d->%d",
			removesBefore, len(fakeDocker.removed), startsBefore, len(fakeDocker.startedSpecs))
	}

	// Verify .git/rebase-merge and split-index staged file were restored verbatim.
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(rebaseMergeDir, "msgnum"))); err != nil || string(data) != "1\n" {
		t.Fatalf("rebase-merge/msgnum = %q (err=%v), want 1\\n", string(data), err)
	}
	if staged, err := runGit(ctx, apiDir, "show", ":staged.txt"); err != nil || staged != "split-staged" {
		t.Fatalf("staged.txt after split-index restore = %q (err=%v), want split-staged", staged, err)
	}
	// Verify post-snapshot repo directory is gone and SQLite AttachedRepos reverted to [api].
	if _, err := os.Stat(filepath.Join(sess.WorkspacePath, "web")); !os.IsNotExist(err) {
		t.Fatalf("expected post-snapshot web dir to vanish on restore, stat err=%v", err)
	}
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
	restoredSess, err := store.getSession(ctx, sess.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if len(restoredSess.AttachedRepos) != 1 || restoredSess.AttachedRepos[0].Name != "api" {
		t.Fatalf("restored AttachedRepos = %+v, want [api]", restoredSess.AttachedRepos)
	}
}

func TestV060AppleRuntimeSnapshotQuiesceRemovesAndRestarts(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "apple-repo"))

	fakeApple := newFakeRuntime()
	fakeApple.name = runtimeApple
	runCLI := func(args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeApple: fakeApple}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		return root.Execute()
	}

	if err := runCLI("init", "--runtime", "apple"); err != nil {
		t.Fatal(err)
	}
	if err := runCLI("on", "apple-sess", "--workspace", repoDir, "--runtime", "apple", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatal(err)
	}
	removesBefore := len(fakeApple.removed)
	startsBefore := len(fakeApple.startedSpecs)
	if err := runCLI("snapshot", "save", "apple-sess", "cp1"); err != nil {
		t.Fatalf("apple snapshot save failed: %v", err)
	}
	if len(fakeApple.removed) != removesBefore+1 || len(fakeApple.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected Apple runtime quiesce to remove & restart container, removed=%d->%d starts=%d->%d",
			removesBefore, len(fakeApple.removed), startsBefore, len(fakeApple.startedSpecs))
	}
}

func TestV060ForkQuiescesSourcePreservesBranchAndFreshHome(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "fork-repo"))

	onOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "on", "src-f", "--workspace", repoDir, "--branch", "feat/same-name", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var src sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &src); err != nil {
		t.Fatal(err)
	}

	pausesBefore := len(rt.paused)
	unpausesBefore := len(rt.unpaused)
	forkOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "fork", "src-f", "dst-f", "--detach", "--json")
	if err != nil {
		t.Fatalf("fork failed: %v", err)
	}
	var dst forkSessionJSONOutput
	if err := json.Unmarshal([]byte(forkOut), &dst); err != nil {
		t.Fatal(err)
	}

	if len(rt.paused) != pausesBefore+1 || len(rt.unpaused) != unpausesBefore+1 {
		t.Fatalf("expected source container pause+unpause during fork, paused=%v unpaused=%v", rt.paused, rt.unpaused)
	}
	if dst.Branch != "feat/same-name" {
		t.Fatalf("forked branch = %q, want feat/same-name", dst.Branch)
	}
	if dst.WorkspacePath == src.WorkspacePath {
		t.Fatalf("forked workspace path must differ from source: %q", dst.WorkspacePath)
	}
	gotBranch, err := runGit(context.Background(), dst.WorkspacePath, "branch", "--show-current")
	if err != nil || gotBranch != "feat/same-name" {
		t.Fatalf("forked git branch = %q (err=%v), want feat/same-name", gotBranch, err)
	}
}

func TestV060RemoteForwardingExit255ControlCheckAndStatusFD(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	// 1. Exit 255 with dead ControlMaster -> ExitRuntimeUnavailable / ErrCodeTransportError.
	t.Run("exit 255 dead control master classifies as transport error", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, "connection dropped\n")
			return ExitError{Code: 255, Err: errors.New("exit status 255")}
		})
		app.sshControlCheck = func(_ context.Context, _ string) bool { return false }

		code := app.execute([]string{"exec", "s1", "--host", "devbox", "--", "sh", "-c", "exit 255"})
		if code != ExitRuntimeUnavailable {
			t.Fatalf("exit code = %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, errOut.String())
		}
	})

	// 2. Exit 255 with ALIVE ControlMaster -> genuine remote exit code 255 preserved!
	t.Run("exit 255 alive control master preserves remote exit 255", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, _ io.Writer) error {
			return ExitError{Code: 255, Err: errors.New("exit status 255")}
		})
		app.sshControlCheck = func(_ context.Context, _ string) bool { return true }

		code := app.execute([]string{"exec", "s1", "--host", "devbox", "--", "sh", "-c", "exit 255"})
		if code != 255 {
			t.Fatalf("exit code = %d, want 255 (stderr=%q)", code, errOut.String())
		}
	})

	// 3. `work exec --host ... --status-fd N` immune to stderr spoofing & classifies pre-exec work errors cleanly.
	t.Run("remote exec status-fd resists stderr spoofing and propagates work_error", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, _, session := setupLeaseKillTestSession(t, rt)

		// Command runs, prints a fake work ErrorEnvelope JSON to stderr, and exits with code 4.
		rt.mu.Lock()
		rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, `{"error":{"code":"not_found","exit_code":3,"message":"spoofed!"}}`+"\n")
			return ExitError{Code: 4, Err: errors.New("exit status 4")}
		}
		rt.mu.Unlock()

		remoteDispatch := func(_ context.Context, _ string, _ bool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			remoteApp := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
			remoteApp.stdin = stdin
			remoteApp.out = stdout
			remoteApp.errOut = stderr
			remoteRoot := remoteApp.buildRootCommand()
			remoteRoot.SetArgs(append([]string{"--config", configPath}, args...))
			return remoteRoot.Execute()
		}

		// Case A: Command ran and exited 4 while printing fake JSON to stderr.
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()

		var out, errOut bytes.Buffer
		localApp := newTestAppWithFakes(&out, &errOut, nil, remoteDispatch)
		code := localApp.execute([]string{"--config", configPath, "exec", session.Name, "--host", "devbox", "--status-fd", strconv.Itoa(int(pw.Fd())), "--", "sh", "-c", "exit 4"})
		_ = pw.Close()
		statusBytes, err := io.ReadAll(pr)
		if err != nil {
			t.Fatal(err)
		}
		if code != 4 {
			t.Fatalf("remote exec exit code = %d, want 4", code)
		}
		var msg execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(statusBytes), &msg); err != nil {
			t.Fatalf("decode status-fd json %q: %v", string(statusBytes), err)
		}
		if msg.Kind != "command" || msg.CommandExitCode == nil || *msg.CommandExitCode != 4 || msg.WorkExitCode != 0 {
			t.Fatalf("status-fd message = %+v, want kind=command exit=4", msg)
		}

		// Case B: Pre-exec work error (missing session -> exit 3, not_found).
		pr2, pw2, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr2.Close() }()

		out.Reset()
		errOut.Reset()
		localApp2 := newTestAppWithFakes(&out, &errOut, nil, remoteDispatch)
		code2 := localApp2.execute([]string{"--config", configPath, "exec", "does-not-exist", "--host", "devbox", "--status-fd", strconv.Itoa(int(pw2.Fd())), "--", "true"})
		_ = pw2.Close()
		statusBytes2, err := io.ReadAll(pr2)
		if err != nil {
			t.Fatal(err)
		}
		if code2 != ExitNotFound {
			t.Fatalf("missing remote session exit code = %d, want %d", code2, ExitNotFound)
		}
		var msg2 execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(statusBytes2), &msg2); err != nil {
			t.Fatalf("decode status-fd json %q: %v", string(statusBytes2), err)
		}
		if msg2.Kind != "work_error" || msg2.WorkExitCode != ExitNotFound || msg2.ErrorCode != ErrCodeNotFound {
			t.Fatalf("status-fd message = %+v, want kind=work_error not_found", msg2)
		}
	})

	// 4. Rejects --host on init/completion/man cleanly.
	t.Run("rejects --host on local-only commands", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, nil)
		code := app.execute([]string{"init", "--host", "devbox"})
		if code != ExitUsage || !strings.Contains(errOut.String(), "--host is not supported") {
			t.Fatalf("init --host code=%d stderr=%q", code, errOut.String())
		}
	})
}

func TestV060PlanStaticPreviewZeroSideEffects(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "plan-repo"))
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("ports = [8080]\n[hooks]\non_start = [\"echo hi\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}
	code, outStr, errStr := runCLI("on", "plan-demo", "--workspace", repoDir, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --plan failed: code=%d stderr=%q", code, errStr)
	}
	var plan onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &plan); err != nil {
		t.Fatalf("decode plan JSON %q: %v", outStr, err)
	}
	if plan.Name != "plan-demo" || !plan.HooksConfigured || !plan.TrustRequired || plan.Trusted {
		t.Fatalf("unexpected plan output: %+v", plan)
	}
	if len(plan.Ports) != 1 || plan.Ports[0].ContainerPort != 8080 {
		t.Fatalf("plan ports = %+v, want [8080]", plan.Ports)
	}
	if len(fakeDocker.startedSpecs) != 0 {
		t.Fatalf("plan must not start containers, got %d", len(fakeDocker.startedSpecs))
	}
}
