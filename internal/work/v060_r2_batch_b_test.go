package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type nonPausableRuntime struct {
	inner *instanceTrackingFakeRuntime
}

func (r *nonPausableRuntime) Name() string                        { return r.inner.Name() }
func (r *nonPausableRuntime) Binary() string                      { return r.inner.Binary() }
func (r *nonPausableRuntime) Available(ctx context.Context) error { return r.inner.Available(ctx) }
func (r *nonPausableRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	return r.inner.ImageExists(ctx, image)
}
func (r *nonPausableRuntime) ImageID(ctx context.Context, image string) (string, error) {
	return r.inner.ImageID(ctx, image)
}
func (r *nonPausableRuntime) ContainerImageID(ctx context.Context, name string) (string, error) {
	return r.inner.ContainerImageID(ctx, name)
}
func (r *nonPausableRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error {
	return r.inner.BuildImage(ctx, opts, out, errOut)
}
func (r *nonPausableRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	return r.inner.StartContainer(ctx, spec)
}
func (r *nonPausableRuntime) StopContainer(ctx context.Context, name string) error {
	return r.inner.StopContainer(ctx, name)
}
func (r *nonPausableRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	return r.inner.InspectState(ctx, name)
}
func (r *nonPausableRuntime) InspectPorts(ctx context.Context, name string) ([]publishedPort, error) {
	return r.inner.InspectPorts(ctx, name)
}
func (r *nonPausableRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	return r.inner.Exec(ctx, spec, stdin, stdout, stderr)
}
func (r *nonPausableRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	return r.inner.RunEphemeral(ctx, spec, stdout, stderr)
}
func (r *nonPausableRuntime) Remove(ctx context.Context, name string) error {
	return r.inner.Remove(ctx, name)
}
func (r *nonPausableRuntime) ContainerInstanceID(ctx context.Context, name string) (string, error) {
	return r.inner.ContainerInstanceID(ctx, name)
}

func TestR2BatchBSnapshotRestoreRestartFailureRecordsZeroRestoredEvents(t *testing.T) {
	rt := newFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)

	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if code, stderr := run("snapshot", "save", session.Name, "before"); code != ExitSuccess {
		t.Fatalf("snapshot save failed: code=%d stderr=%q", code, stderr)
	}

	current := []byte("CURRENT_WORKSPACE\n")
	if err := os.WriteFile(filepath.Join(session.RepoPath, "README.md"), current, 0o600); err != nil {
		t.Fatal(err)
	}

	rt.startErr = errors.New("injected restart failure")
	code, stderr := run("snapshot", "restore", session.Name, "before", "--json")
	if code != ExitRuntimeUnavailable {
		t.Fatalf("snapshot restore exit = %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, stderr)
	}

	data, err := os.ReadFile(filepath.Clean(filepath.Join(session.RepoPath, "README.md")))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, current) {
		t.Fatalf("workspace content after failed restore = %q, want rollback %q", string(data), string(current))
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	var restoredEvents int
	if err := store.db.QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM session_events WHERE session_id = ? AND type = ?",
		session.ID,
		eventSnapshotRestored,
	).Scan(&restoredEvents); err != nil {
		t.Fatal(err)
	}
	if restoredEvents != 0 {
		t.Fatalf("snapshot.restored event count after failed restore = %d, want 0", restoredEvents)
	}
}

func TestR2BatchBQuiesceNonPausableRuntimeRefusesActiveExecLease(t *testing.T) {
	inner := newInstanceTrackingFakeRuntime()
	rt := &nonPausableRuntime{inner: inner}
	if _, ok := containerRuntime(rt).(containerPauser); ok {
		t.Fatal("nonPausableRuntime must not implement containerPauser")
	}

	configPath, _, session := setupLeaseKillTestSession(t, rt)
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	inner.mu.Lock()
	inner.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		close(entered)
		<-release
		return nil
	}
	inner.mu.Unlock()

	execDone := make(chan int, 1)
	go func() {
		code, _ := run("exec", session.Name, "--lease", "agent-1", "--", "hold-task")
		execDone <- code
	}()

	<-entered
	origInst := inner.currentInstanceID(session.ContainerName)
	snapCode, snapErr := run("snapshot", "save", session.Name, "during-lease", "--json")
	if snapCode != ExitConflict {
		close(release)
		<-execDone
		t.Fatalf("snapshot save on non-pausable runtime during leased exec exited %d, want %d (stderr=%q)", snapCode, ExitConflict, snapErr)
	}
	if !strings.Contains(snapErr, ErrCodeConflict) {
		close(release)
		<-execDone
		t.Fatalf("expected conflict error envelope on stderr, got %q", snapErr)
	}
	if gotInst := inner.currentInstanceID(session.ContainerName); gotInst != origInst {
		close(release)
		<-execDone
		t.Fatalf("active leased container instance changed from %q to %q during refused snapshot save", origInst, gotInst)
	}

	close(release)
	if execCode := <-execDone; execCode != ExitSuccess {
		t.Fatalf("leased exec exited %d, want 0", execCode)
	}

	inner.mu.Lock()
	inner.execHook = nil
	inner.mu.Unlock()
	if snapCode2, snapErr2 := run("snapshot", "save", session.Name, "after-lease", "--json"); snapCode2 != ExitSuccess {
		t.Fatalf("snapshot save after lease release exited %d, want 0 (stderr=%q)", snapCode2, snapErr2)
	}
}

func TestR2BatchBStaleExecActivePreservesReplacementContainer(t *testing.T) {
	t.Run("stop clears stale marker so resumed container survives next leased exec", func(t *testing.T) {
		rt := newInstanceTrackingFakeRuntime()
		configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
		sessionDir := sessionDirForRecord(stateRoot, session)

		run := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}

		origInst := rt.currentInstanceID(session.ContainerName)
		rt.mu.Lock()
		rt.removeErr = errors.New("simulated remove failure")
		rt.mu.Unlock()

		if code, stderr := run("exec", session.Name, "--kill-on-exit", "--", "true"); code != ExitRuntimeUnavailable {
			t.Fatalf("exec --kill-on-exit with remove failure exited %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, stderr)
		}
		if !hasExecActiveMarker(sessionDir) {
			t.Fatal("expected exec.active to remain after failed teardown")
		}
		marker, exists := readExecActiveMarker(sessionDir)
		if !exists || marker.ContainerInstanceID != origInst {
			t.Fatalf("exec.active marker = %+v (exists=%v), want container_instance_id=%q", marker, exists, origInst)
		}

		rt.mu.Lock()
		rt.removeErr = nil
		rt.mu.Unlock()

		if code, stderr := run("stop", session.Name); code != ExitSuccess {
			t.Fatalf("work stop failed: code=%d stderr=%q", code, stderr)
		}
		if hasExecActiveMarker(sessionDir) {
			t.Fatal("expected work stop to clear exec.active marker")
		}

		if code, stderr := run("resume", session.Name, "--", "true"); code != ExitSuccess {
			t.Fatalf("work resume failed: code=%d stderr=%q", code, stderr)
		}
		resumedInst := rt.currentInstanceID(session.ContainerName)
		if resumedInst == "" || resumedInst == origInst {
			t.Fatalf("expected fresh resumed container instance, orig=%q resumed=%q", origInst, resumedInst)
		}

		if code, stderr := run("exec", session.Name, "--lease", "demo", "--", "true"); code != ExitSuccess {
			t.Fatalf("leased exec after stop+resume failed: code=%d stderr=%q", code, stderr)
		}
		if afterInst := rt.currentInstanceID(session.ContainerName); afterInst != resumedInst {
			t.Fatalf("leased exec replaced resumed container: before=%q after=%q", resumedInst, afterInst)
		}
	})

	t.Run("retained stale marker for old instance does not destroy externally replaced container", func(t *testing.T) {
		rt := newInstanceTrackingFakeRuntime()
		configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
		sessionDir := sessionDirForRecord(stateRoot, session)

		run := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}

		origInst := rt.currentInstanceID(session.ContainerName)
		rt.mu.Lock()
		rt.removeErr = errors.New("simulated remove failure")
		rt.mu.Unlock()

		if code, stderr := run("exec", session.Name, "--kill-on-exit", "--", "true"); code != ExitRuntimeUnavailable {
			t.Fatalf("exec --kill-on-exit exited %d, want %d (stderr=%q)", code, ExitRuntimeUnavailable, stderr)
		}
		if !hasExecActiveMarker(sessionDir) {
			t.Fatal("expected exec.active to remain after failed teardown")
		}

		// Simulate container replacement outside work stop while stale exec.active still points at origInst.
		rt.mu.Lock()
		rt.removeErr = nil
		rt.mu.Unlock()
		if err := rt.Remove(t.Context(), session.ContainerName); err != nil {
			t.Fatal(err)
		}
		if err := rt.StartContainer(t.Context(), containerStartSpec{Name: session.ContainerName, Image: session.Image}); err != nil {
			t.Fatal(err)
		}
		replacementInst := rt.currentInstanceID(session.ContainerName)
		if replacementInst == "" || replacementInst == origInst {
			t.Fatalf("expected distinct replacement instance, orig=%q replacement=%q", origInst, replacementInst)
		}

		if code, stderr := run("exec", session.Name, "--lease", "demo", "--", "true"); code != ExitSuccess {
			t.Fatalf("leased exec with stale marker failed: code=%d stderr=%q", code, stderr)
		}
		if afterInst := rt.currentInstanceID(session.ContainerName); afterInst != replacementInst {
			t.Fatalf("stale exec.active destroyed replacement container: before=%q after=%q", replacementInst, afterInst)
		}
		if hasExecActiveMarker(sessionDir) {
			t.Fatal("expected stale exec.active marker to be cleared")
		}
	})
}

func TestR2BatchBAttachBranchTrustAndPlanResolution(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}

	seed := initTestGitRepoAt(t, filepath.Join(workspace, "seed"))
	if _, err := runGit(t.Context(), seed, "branch", "untrusted-pr"); err != nil {
		t.Fatal(err)
	}

	victim := initTestGitRepoAt(t, filepath.Join(workspace, "victim"))
	commitFileInRepo(t, victim, ".gitignore", "host-secret.txt\n", "ignore host secret")
	if _, err := runGit(t.Context(), victim, "checkout", "-b", "untrusted-pr"); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, victim, "work.toml", "copy_ignored = [\"host-secret.txt\"]\n", "add untrusted copy_ignored")
	if _, err := runGit(t.Context(), victim, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, "host-secret.txt"), []byte("TOP_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoB := initTestGitRepoAt(t, filepath.Join(workspace, "repo-b"))
	if _, err := runGit(t.Context(), repoB, "branch", "old"); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, repoB, "uv.lock", "version = 1\n", "add uv lock on main only")

	repoC := initTestGitRepoAt(t, filepath.Join(workspace, "repo-c"))
	if _, err := runGit(t.Context(), repoC, "branch", "old"); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, repoC, "work.toml", "unknown_bad_key = true\n", "invalid work.toml on main only")

	configPath := filepath.Join(home, "config.toml")
	rt := newFakeRuntime()
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := run("on", "s-main", "--workspace", workspace, "--workspace-root", "--repos", "seed", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on s-main failed: code=%d stderr=%q", code, stderr)
	}

	// 1. Explicit --branch untrusted-pr must refuse with exit 7 and leak zero files.
	code, _, stderr := run("attach", "s-main", "victim", "--branch", "untrusted-pr", "--no-deps", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("attach --branch untrusted-pr exited %d, want %d (stderr=%q)", code, ExitPolicyRefused, stderr)
	}
	if !strings.Contains(stderr, ErrCodeUntrustedConfig) {
		t.Fatalf("expected %q in stderr, got %q", ErrCodeUntrustedConfig, stderr)
	}
	_, pathOut, _ := run("path", "s-main")
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(pathOut), "victim")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected zero leaked files for refused attach, stat err=%v", err)
	}

	// 2. Inherited session.Branch (untrusted-pr) must also refuse with exit 7 and leak zero files.
	if code, _, stderr := run("on", "s-feat", "--workspace", workspace, "--workspace-root", "--repos", "seed", "--branch", "untrusted-pr", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on s-feat failed: code=%d stderr=%q", code, stderr)
	}
	code, _, stderr = run("attach", "s-feat", "victim", "--no-deps", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("attach inheriting untrusted session.Branch exited %d, want %d (stderr=%q)", code, ExitPolicyRefused, stderr)
	}
	if !strings.Contains(stderr, ErrCodeUntrustedConfig) {
		t.Fatalf("expected %q in stderr, got %q", ErrCodeUntrustedConfig, stderr)
	}
	_, featPathOut, _ := run("path", "s-feat")
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(featPathOut), "victim")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected zero leaked files for inherited-branch refused attach, stat err=%v", err)
	}

	// 3. attach --branch old --plan --json on repo-b must report zero auto-uv (old has no uv.lock).
	code, planOut, stderr := run("attach", "s-main", "repo-b", "--branch", "old", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("attach repo-b --branch old --plan exited %d, want 0 (stderr=%q)", code, stderr)
	}
	var planB attachPlanOutput
	if err := json.Unmarshal([]byte(planOut), &planB); err != nil {
		t.Fatalf("decode attach plan: %v (%q)", err, planOut)
	}
	if len(planB.DepsPlan) != 0 {
		t.Fatalf("expected zero deps_plan items on branch old without uv.lock, got %+v", planB.DepsPlan)
	}

	// 4. attach --branch old (--plan and real attach) on repo-c must succeed despite invalid work.toml on main.
	if code, _, stderr := run("attach", "s-main", "repo-c", "--branch", "old", "--plan", "--json"); code != ExitSuccess {
		t.Fatalf("attach repo-c --branch old --plan exited %d, want 0 (stderr=%q)", code, stderr)
	}
	if code, _, stderr := run("attach", "s-main", "repo-c", "--branch", "old", "--no-deps"); code != ExitSuccess {
		t.Fatalf("attach repo-c --branch old exited %d, want 0 (stderr=%q)", code, stderr)
	}
}

func TestR2BatchBOnPlanAndExecRejectConflictingBranchAndBase(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	workspace := filepath.Join(t.TempDir(), "ws")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	repo := initTestGitRepoAt(t, filepath.Join(workspace, "app"))
	if _, err := runGit(t.Context(), repo, "branch", "old"); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, repo, "newer.txt", "main-only\n", "advance main beyond old")

	configPath := filepath.Join(home, "config.toml")
	rt := newFakeRuntime()
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if code, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
	}

	// Single-repo --plan and real execution both return ExitConflict (4).
	planCode, planStderr := run("on", "conflict-s", "--workspace", repo, "--branch", "old", "--base", "main", "--plan", "--json")
	if planCode != ExitConflict {
		t.Fatalf("on --plan conflicting branch+base exited %d, want %d (stderr=%q)", planCode, ExitConflict, planStderr)
	}
	if !strings.Contains(planStderr, ErrCodeConflict) {
		t.Fatalf("expected %q in --plan stderr, got %q", ErrCodeConflict, planStderr)
	}

	execCode, execStderr := run("on", "conflict-s", "--workspace", repo, "--branch", "old", "--base", "main", "--no-deps", "--detach", "--json")
	if execCode != ExitConflict {
		t.Fatalf("on exec conflicting branch+base exited %d, want %d (stderr=%q)", execCode, ExitConflict, execStderr)
	}
	if !strings.Contains(execStderr, ErrCodeConflict) {
		t.Fatalf("expected %q in exec stderr, got %q", ErrCodeConflict, execStderr)
	}

	// Whole-workspace --plan also detects child-repo branch/base conflict.
	wsPlanCode, wsPlanStderr := run("on", "ws-conflict", "--workspace", workspace, "--workspace-root", "--repos", "app", "--branch", "old", "--base", "main", "--plan", "--json")
	if wsPlanCode != ExitConflict {
		t.Fatalf("workspace on --plan conflicting branch+base exited %d, want %d (stderr=%q)", wsPlanCode, ExitConflict, wsPlanStderr)
	}
	if !strings.Contains(wsPlanStderr, ErrCodeConflict) {
		t.Fatalf("expected %q in workspace --plan stderr, got %q", ErrCodeConflict, wsPlanStderr)
	}

	// Matching --branch old --base old succeeds in --plan.
	if okCode, okStderr := run("on", "ok-s", "--workspace", repo, "--branch", "old", "--base", "old", "--plan", "--json"); okCode != ExitSuccess {
		t.Fatalf("on --plan matching branch+base exited %d, want 0 (stderr=%q)", okCode, okStderr)
	}
}

func TestR2BatchBFailedAttachMachineReadableStderr(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	workspace := filepath.Join(t.TempDir(), "ws")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(workspace, "seed"))
	_ = initTestGitRepoAt(t, filepath.Join(workspace, "good"))

	emptyRepo := filepath.Join(workspace, "empty")
	if err := os.Mkdir(emptyRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(t.Context(), emptyRepo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(home, "config.toml")
	rt := newFakeRuntime()
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if code, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
	}
	if code, stderr := run("on", "s-err", "--workspace", workspace, "--workspace-root", "--repos", "seed", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on s-err failed: code=%d stderr=%q", code, stderr)
	}

	// 1. --json alone: stderr must be a single valid ErrorEnvelope JSON object with quarantine notice inside message.
	jsonCode, jsonStderr := run("attach", "s-err", "good", "empty", "--no-deps", "--json")
	if jsonCode != ExitUsage {
		t.Fatalf("failed attach --json exited %d, want %d (stderr=%q)", jsonCode, ExitUsage, jsonStderr)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(jsonStderr)), &env); err != nil {
		t.Fatalf("stderr under --json alone is not a single valid JSON object: %v (stderr=%q)", err, jsonStderr)
	}
	if env.Error.ExitCode != ExitUsage || !strings.Contains(env.Error.Message, ".failed-attach-good-") {
		t.Fatalf("expected quarantine recovery path inside ErrorEnvelope message, got %+v", env)
	}

	// 2. --progress=json alone: every line on stderr must be valid JSON, ending with structured terminal error record.
	progCode, progStderr := run("attach", "s-err", "good", "empty", "--no-deps", "--progress=json")
	if progCode != ExitUsage {
		t.Fatalf("failed attach --progress=json exited %d, want %d (stderr=%q)", progCode, ExitUsage, progStderr)
	}
	lines := strings.Split(strings.TrimSpace(progStderr), "\n")
	if len(lines) == 0 {
		t.Fatalf("expected NDJSON lines on stderr under --progress=json, got empty stderr")
	}
	var lastObj map[string]any
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("non-JSON line leaked into --progress=json stderr: %q (err=%v)", line, err)
		}
		lastObj = obj
	}
	if lastObj["phase"] != "error" || lastObj["status"] != progressStatusError {
		t.Fatalf("expected final NDJSON record to have phase=error status=error, got %+v", lastObj)
	}
	if codeVal, ok := lastObj["exit_code"].(float64); !ok || int(codeVal) != ExitUsage {
		t.Fatalf("expected final NDJSON record exit_code=%d, got %+v", ExitUsage, lastObj)
	}
	if msg, ok := lastObj["message"].(string); !ok || strings.TrimSpace(msg) == "" {
		t.Fatalf("expected non-empty message in final NDJSON record, got %+v", lastObj)
	}

	// 3. Direct check of CommandRequestedProgressJSON and WriteProgressTerminalError used by main.go.
	if !CommandRequestedProgressJSON(nil, []string{"attach", "s", "good", "--progress=json"}) {
		t.Fatal("expected CommandRequestedProgressJSON to detect --progress=json")
	}
	if !CommandRequestedProgressJSON(nil, []string{"attach", "s", "good", "--progress", "json"}) {
		t.Fatal("expected CommandRequestedProgressJSON to detect --progress json")
	}
	if CommandRequestedProgressJSON(nil, []string{"attach", "s", "good", "--", "--progress=json"}) {
		t.Fatal("expected CommandRequestedProgressJSON to ignore flags after --")
	}
	var termBuf bytes.Buffer
	gotCode := WriteProgressTerminalError(&termBuf, newCLIError(ExitUsage, ErrCodeInvalidArgument, "missing args", nil))
	if gotCode != ExitUsage {
		t.Fatalf("WriteProgressTerminalError returned %d, want %d", gotCode, ExitUsage)
	}
	var termEv progressTerminalErrorEvent
	if err := json.Unmarshal(bytes.TrimSpace(termBuf.Bytes()), &termEv); err != nil {
		t.Fatalf("decode WriteProgressTerminalError output: %v (%q)", err, termBuf.String())
	}
	if termEv.Phase != "error" || termEv.Status != progressStatusError || termEv.ExitCode != ExitUsage || termEv.Message != "missing args" {
		t.Fatalf("unexpected terminal error event: %+v", termEv)
	}
}
