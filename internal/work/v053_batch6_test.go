package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func setupBatch6TestEnv(t *testing.T, rt containerRuntime) (string, string, func(args ...string) (int, string, string)) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	configPath := filepath.Join(home, "config", "work", "config.toml")

	runtimes := map[string]containerRuntime{runtimeDocker: rt}
	runCLI := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatalf("StateRootPath failed: %v", err)
	}
	return configPath, stateRoot, runCLI
}

func TestV053Batch6AttachStoppedOnlineContainerDoesNotBootAndPlanMatches(t *testing.T) {
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	wsDir := filepath.Join(t.TempDir(), "ws")
	repoA := filepath.Join(wsDir, "repo-a")
	repoB := filepath.Join(wsDir, "repo-b")
	initTestGitRepoAt(t, repoA)

	if code, _, errStr := runCLI("on", "stopped-online", "--workspace", wsDir, "--repos", "repo-a", "--detach", "--json"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runCLI("stop", "stopped-online"); code != ExitSuccess {
		t.Fatalf("stop failed (%d): %s", code, errStr)
	}

	// Create repo-b AFTER container creation so repo-b/.git is NOT pre-mounted.
	initTestGitRepoAt(t, repoB)
	hookCmd := "echo repo-b-deferred-hook"
	if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = ["+strconv.Quote(hookCmd)+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
		t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
	}

	// 1. --plan on stopped container with online runtime must report will_restart_container=false.
	code, outStr, errStr := runCLI("attach", "stopped-online", "repo-b", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("attach --plan failed (%d): %s", code, errStr)
	}
	var plan attachPlanOutput
	if err := json.Unmarshal([]byte(outStr), &plan); err != nil {
		t.Fatalf("decode attach plan: %v (raw=%q)", err, outStr)
	}
	if plan.ContainerState != string(containerStateStopped) {
		t.Fatalf("plan.ContainerState = %q, want %q", plan.ContainerState, containerStateStopped)
	}
	if plan.WillRestartContainer {
		t.Fatalf("expected WillRestartContainer=false for stopped container, got %+v", plan)
	}

	// 2. work attach while runtime is online and container is stopped must NOT boot/recreate it.
	startsBefore := len(fakeDocker.startedSpecs)
	removesBefore := len(fakeDocker.removed)
	execsBefore := len(fakeDocker.execSpecs)
	if code, _, errStr := runCLI("attach", "stopped-online", "repo-b"); code != ExitSuccess {
		t.Fatalf("attach on stopped container failed (%d): %s", code, errStr)
	}
	if len(fakeDocker.startedSpecs) != startsBefore || len(fakeDocker.removed) != removesBefore {
		t.Fatalf("attach on stopped container must not remove or start container (removed %d->%d, started %d->%d)",
			removesBefore, len(fakeDocker.removed), startsBefore, len(fakeDocker.startedSpecs))
	}
	if len(fakeDocker.execSpecs) != execsBefore {
		t.Fatalf("attach on stopped container must defer hooks/deps, got %d new execs", len(fakeDocker.execSpecs)-execsBefore)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	sess, err := store.resolveSession(context.Background(), "stopped-online")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Status != sessionStatusStopped {
		t.Fatalf("SQLite status = %q, want %q", sess.Status, sessionStatusStopped)
	}
	if state, err := fakeDocker.InspectState(context.Background(), sess.ContainerName); err != nil || state != containerStateStopped {
		t.Fatalf("container state = (%q, %v), want stopped", state, err)
	}
	var repoBRec attachedRepo
	for _, r := range sess.AttachedRepos {
		if r.Name == "repo-b" {
			repoBRec = r
		}
	}
	if !repoBRec.PendingPrep {
		t.Fatalf("expected repo-b PendingPrep=true, got %+v", repoBRec)
	}

	// 3. Subsequent work exec recreates the stopped container with the new mount and runs deferred hook once.
	if code, _, errStr := runCLI("exec", "stopped-online", "--", "true"); code != ExitSuccess {
		t.Fatalf("exec failed (%d): %s", code, errStr)
	}
	if len(fakeDocker.removed) != removesBefore+1 || len(fakeDocker.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected container recreate on resume/exec (removed %d->%d, started %d->%d)",
			removesBefore, len(fakeDocker.removed), startsBefore, len(fakeDocker.startedSpecs))
	}
	hookRuns := 0
	for _, spec := range fakeDocker.execSpecs {
		if strings.Contains(strings.Join(spec.Command, " "), hookCmd) {
			hookRuns++
		}
	}
	if hookRuns != 1 {
		t.Fatalf("expected deferred on_attach hook to run once, ran %d times", hookRuns)
	}
}

func TestV053Batch6AttachPendingNoDepsPreservedAcrossStoppedSessionResume(t *testing.T) {
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	wsDir := filepath.Join(t.TempDir(), "ws")
	repoA := filepath.Join(wsDir, "repo-a")
	repoB := filepath.Join(wsDir, "repo-b")
	initTestGitRepoAt(t, repoA)

	if code, _, errStr := runCLI("on", "pending-nodeps-sess", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runCLI("stop", "pending-nodeps-sess"); code != ExitSuccess {
		t.Fatalf("stop failed (%d): %s", code, errStr)
	}

	initTestGitRepoAt(t, repoB)
	commitFileInRepo(t, repoB, "package-lock.json", `{"name":"repo-b","lockfileVersion":3}`+"\n", "add package-lock")
	hookCmd := "echo repo-b-only-hook"
	if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = ["+strconv.Quote(hookCmd)+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
		t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
	}

	if code, _, errStr := runCLI("attach", "pending-nodeps-sess", "repo-b", "--no-deps"); code != ExitSuccess {
		t.Fatalf("attach --no-deps failed (%d): %s", code, errStr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	sess, err := store.resolveSession(context.Background(), "pending-nodeps-sess")
	if err != nil {
		t.Fatal(err)
	}
	var found attachedRepo
	for _, r := range sess.AttachedRepos {
		if r.Name == "repo-b" {
			found = r
		}
	}
	if !found.PendingPrep || !found.PendingNoDeps {
		t.Fatalf("expected PendingPrep=true and PendingNoDeps=true on repo-b, got %+v", found)
	}

	// Resuming/execing must run the deferred on_attach hook, skip npm ci, and clear both flags.
	if code, _, errStr := runCLI("exec", "pending-nodeps-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("exec failed (%d): %s", code, errStr)
	}
	hookRuns := 0
	for _, spec := range fakeDocker.execSpecs {
		cmdLine := strings.Join(spec.Command, " ")
		if strings.Contains(cmdLine, "npm ci") {
			t.Fatalf("expected --no-deps to skip npm ci on deferred resume, saw exec: %q", cmdLine)
		}
		if strings.Contains(cmdLine, hookCmd) {
			hookRuns++
		}
	}
	if hookRuns != 1 {
		t.Fatalf("expected on_attach hook to run once, ran %d times", hookRuns)
	}

	sessAfter, err := store.resolveSession(context.Background(), "pending-nodeps-sess")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sessAfter.AttachedRepos {
		if r.PendingPrep || r.PendingNoDeps {
			t.Fatalf("expected PendingPrep and PendingNoDeps cleared after resume, got %+v", r)
		}
	}
}

func TestV053Batch6AttachCopyEnvRollbackRestoresCopiedIgnoredManifest(t *testing.T) {
	t.Run("removes newly created copied-ignored.json when previously absent", func(t *testing.T) {
		fakeDocker := newFakeRuntime()
		_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

		wsDir := filepath.Join(t.TempDir(), "ws")
		repoA := filepath.Join(wsDir, "repo-a")
		repoB := filepath.Join(wsDir, "repo-b")
		initTestGitRepoAt(t, repoA)
		initTestGitRepoAt(t, repoB)
		if err := os.WriteFile(filepath.Join(repoB, ".env"), []byte("SECRET=repo-b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = [\"echo fail-hook\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
			t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
		}

		if code, _, errStr := runCLI("on", "copy-env-absent", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on failed (%d): %s", code, errStr)
		}

		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		sess, err := store.resolveSession(context.Background(), "copy-env-absent")
		if err != nil {
			t.Fatal(err)
		}
		manifestPath := copiedIgnoredManifestPath(sessionDirForRecord(stateRoot, sess))
		// v0.5.3 writes an empty "{}" copied-ignored.json on session creation to distinguish
		// new sessions from legacy pre-v0.5.2 sessions; remove it here to exercise rollback
		// when copied-ignored.json was previously absent.
		if err := os.Remove(manifestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("remove initial copied-ignored.json: %v", err)
		}
		if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected copied-ignored.json absent before attach, stat err=%v", err)
		}

		fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if strings.Contains(strings.Join(spec.Command, " "), "fail-hook") {
				return errors.New("hook failed")
			}
			return nil
		}
		code, _, errStr := runCLI("attach", "copy-env-absent", "repo-b", "--copy-env", "--no-deps")
		fakeDocker.execHandler = nil
		if code != ExitPrepFailed {
			t.Fatalf("expected attach hook failure exit %d, got %d (stderr=%s)", ExitPrepFailed, code, errStr)
		}

		if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected rolled-back copied-ignored.json to be removed, stat err=%v", err)
		}
		if code, _, errStr := runCLI("rm", "copy-env-absent"); code != ExitSuccess {
			t.Fatalf("non-force work rm should succeed after rolled-back attach (%d): %s", code, errStr)
		}
	})

	t.Run("restores pre-existing copied-ignored.json without failed repo entries", func(t *testing.T) {
		fakeDocker := newFakeRuntime()
		_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

		wsDir := filepath.Join(t.TempDir(), "ws")
		repoA := filepath.Join(wsDir, "repo-a")
		repoB := filepath.Join(wsDir, "repo-b")
		initTestGitRepoAt(t, repoA)
		initTestGitRepoAt(t, repoB)
		commitFileInRepo(t, repoA, ".gitignore", ".env\n", "ignore .env")
		commitFileInRepo(t, repoB, ".gitignore", ".env\n", "ignore .env")
		if err := os.WriteFile(filepath.Join(repoA, ".env"), []byte("SECRET=repo-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoB, ".env"), []byte("SECRET=repo-b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = [\"echo fail-hook\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
			t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
		}

		if code, _, errStr := runCLI("on", "copy-env-existing", "--workspace", wsDir, "--repos", "repo-a", "--copy-env", "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on failed (%d): %s", code, errStr)
		}

		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		sess, err := store.resolveSession(context.Background(), "copy-env-existing")
		if err != nil {
			t.Fatal(err)
		}
		sessionDir := sessionDirForRecord(stateRoot, sess)
		beforeBaseline, found, err := readCopiedIgnoredManifest(sessionDir)
		if err != nil || !found {
			t.Fatalf("expected existing copied-ignored.json, found=%v err=%v", found, err)
		}
		if _, ok := beforeBaseline["repo-a/.env"]; !ok {
			t.Fatalf("expected repo-a/.env in baseline: %+v", beforeBaseline)
		}

		fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if strings.Contains(strings.Join(spec.Command, " "), "fail-hook") {
				return errors.New("hook failed")
			}
			return nil
		}
		code, _, errStr := runCLI("attach", "copy-env-existing", "repo-b", "--copy-env", "--no-deps")
		fakeDocker.execHandler = nil
		if code != ExitPrepFailed {
			t.Fatalf("expected attach failure exit %d, got %d (stderr=%s)", ExitPrepFailed, code, errStr)
		}

		afterBaseline, found, err := readCopiedIgnoredManifest(sessionDir)
		if err != nil || !found {
			t.Fatalf("expected restored copied-ignored.json, found=%v err=%v", found, err)
		}
		if _, ok := afterBaseline["repo-b/.env"]; ok {
			t.Fatalf("expected repo-b/.env removed from restored baseline: %+v", afterBaseline)
		}
		if afterBaseline["repo-a/.env"] != beforeBaseline["repo-a/.env"] {
			t.Fatalf("expected repo-a/.env hash preserved: got %+v, want %+v", afterBaseline, beforeBaseline)
		}
		if code, _, errStr := runCLI("rm", "copy-env-existing"); code != ExitSuccess {
			t.Fatalf("non-force work rm should succeed after rolled-back attach (%d): %s", code, errStr)
		}
	})
}

func TestV053Batch6RuntimeUnavailableAttachReconcilesMountsOnRunningContainer(t *testing.T) {
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	wsDir := filepath.Join(t.TempDir(), "ws")
	repoA := filepath.Join(wsDir, "repo-a")
	repoB := filepath.Join(wsDir, "repo-b")
	initTestGitRepoAt(t, repoA)

	if code, _, errStr := runCLI("on", "rt-offline-attach", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}

	// Create repo-b AFTER container started (no hooks, no deps) so its .git is NOT mounted.
	initTestGitRepoAt(t, repoB)

	fakeDocker.availableErr = errors.New("docker daemon temporarily offline")
	code, _, errStr := runCLI("attach", "rt-offline-attach", "repo-b", "--no-deps")
	fakeDocker.availableErr = nil
	if code != ExitSuccess {
		t.Fatalf("runtime-unavailable attach failed (%d): %s", code, errStr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	sess, err := store.resolveSession(context.Background(), "rt-offline-attach")
	if err != nil {
		t.Fatal(err)
	}
	var repoBRec attachedRepo
	for _, r := range sess.AttachedRepos {
		if r.Name == "repo-b" {
			repoBRec = r
		}
	}
	if !repoBRec.PendingMountCheck {
		t.Fatalf("expected PendingMountCheck=true after runtime-unavailable attach, got %+v", repoBRec)
	}

	// Container is STILL running without repo-b/.git mounted; next exec must reconcile mounts!
	startsBefore := len(fakeDocker.startedSpecs)
	removesBefore := len(fakeDocker.removed)
	if code, _, errStr := runCLI("exec", "rt-offline-attach", "--", "true"); code != ExitSuccess {
		t.Fatalf("exec reconciling running container mounts failed (%d): %s", code, errStr)
	}
	if len(fakeDocker.removed) != removesBefore+1 || len(fakeDocker.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected running container missing mount to be recreated (removed %d->%d, started %d->%d)",
			removesBefore, len(fakeDocker.removed), startsBefore, len(fakeDocker.startedSpecs))
	}
	if mounted, err := fakeDocker.HasMount(context.Background(), sess.ContainerName, repoBRec.GitDir); err != nil || !mounted {
		t.Fatalf("expected repo-b git dir %s mounted after reconcile (mounted=%v, err=%v)", repoBRec.GitDir, mounted, err)
	}

	sessAfter, err := store.resolveSession(context.Background(), "rt-offline-attach")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sessAfter.AttachedRepos {
		if r.PendingMountCheck {
			t.Fatalf("expected PendingMountCheck cleared after reconcile, got %+v", r)
		}
	}

	// Subsequent exec must NOT recreate again.
	startsBefore2 := len(fakeDocker.startedSpecs)
	if code, _, errStr := runCLI("exec", "rt-offline-attach", "--", "true"); code != ExitSuccess {
		t.Fatalf("second exec failed (%d): %s", code, errStr)
	}
	if len(fakeDocker.startedSpecs) != startsBefore2 {
		t.Fatalf("unexpected container recreate on second exec")
	}
}

func TestV053Batch6FailedOnStartHookStopsContainerSoRetryRunsOnStart(t *testing.T) {
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	repoDir := filepath.Join(t.TempDir(), "app")
	initTestGitRepoAt(t, repoDir)
	startCmd := "echo on-start-hook-check"
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("[hooks]\non_start = ["+strconv.Quote(startCmd)+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errStr := runCLI("trust", repoDir); code != ExitSuccess {
		t.Fatalf("trust failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runCLI("on", "onstart-retry", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runCLI("stop", "onstart-retry"); code != ExitSuccess {
		t.Fatalf("stop failed (%d): %s", code, errStr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	sess, err := store.resolveSession(context.Background(), "onstart-retry")
	if err != nil {
		t.Fatal(err)
	}

	resumeStartAttempts := 0
	fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if strings.Contains(strings.Join(spec.Command, " "), startCmd) {
			resumeStartAttempts++
			if resumeStartAttempts == 1 {
				return errors.New("transient on_start failure")
			}
		}
		return nil
	}

	// First exec after stop fails on_start -> container must be stopped again!
	code, _, errStr := runCLI("exec", "onstart-retry", "--", "true")
	if code != ExitPrepFailed {
		t.Fatalf("expected ExitPrepFailed (%d) on failed on_start, got %d (stderr=%s)", ExitPrepFailed, code, errStr)
	}
	if state, err := fakeDocker.InspectState(context.Background(), sess.ContainerName); err != nil || state != containerStateStopped {
		t.Fatalf("expected container stopped after failed on_start, got (%q, %v)", state, err)
	}
	sessFailed, err := store.resolveSession(context.Background(), "onstart-retry")
	if err != nil {
		t.Fatal(err)
	}
	if sessFailed.Status != sessionStatusStopped {
		t.Fatalf("expected SQLite status stopped after failed on_start, got %q", sessFailed.Status)
	}

	// Second exec retries and MUST re-run on_start instead of skipping it!
	if code, _, errStr := runCLI("exec", "onstart-retry", "--", "true"); code != ExitSuccess {
		t.Fatalf("retry exec failed (%d): %s", code, errStr)
	}
	if resumeStartAttempts != 2 {
		t.Fatalf("expected on_start hook to run on retry (2 attempts total), got %d", resumeStartAttempts)
	}
}

func TestV053Batch6EnsureRunningRefreshesSessionManifestOnRunningContainer(t *testing.T) {
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	wsDir := filepath.Join(t.TempDir(), "ws")
	repoA := filepath.Join(wsDir, "repo-a")
	initTestGitRepoAt(t, repoA)

	if code, _, errStr := runCLI("on", "manifest-refresh", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	sess, err := store.resolveSession(context.Background(), "manifest-refresh")
	if err != nil {
		t.Fatal(err)
	}

	// Create a new child repository after the session started.
	repoFresh := filepath.Join(wsDir, "repo-fresh")
	initTestGitRepoAt(t, repoFresh)

	// Resume on the already-running container must refresh /run/work/session.json.
	if code, _, errStr := runCLI("resume", "manifest-refresh", "--", "true"); code != ExitSuccess {
		t.Fatalf("resume failed (%d): %s", code, errStr)
	}

	raw, err := os.ReadFile(sessionManifestFilePath(stateRoot, sess))
	if err != nil {
		t.Fatalf("read session manifest: %v", err)
	}
	var manifest sessionManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("unmarshal session manifest: %v", err)
	}
	if !slices.Contains(manifest.AvailableRepos, "repo-fresh") {
		t.Fatalf("expected available_repos to include repo-fresh after resume, got %+v", manifest.AvailableRepos)
	}
	if manifest.ControlAttachHelper != containerControlAttachHelperPath {
		t.Fatalf("control_attach_helper = %q, want %q", manifest.ControlAttachHelper, containerControlAttachHelperPath)
	}
}

func TestV053Batch6ChildRepoTrustPolicyConsistentAcrossOnAttachControlForkAndPlan(t *testing.T) {
	sshTrue := true
	if childRepoConfigRequiresTrust(ProjectConfig{
		Container: ProjectContainerConfig{
			Image:         "custom:latest",
			Containerfile: "Dockerfile",
			Shell:         "/bin/zsh",
			Runtime:       "docker",
			SSH:           &sshTrue,
		},
		Hooks: ProjectHooksConfig{
			OnCreate: []string{"echo ignored-create"},
			OnStart:  []string{"echo ignored-start"},
		},
		Init: []string{"echo ignored-init"},
	}) {
		t.Fatal("expected container-level/on_create/on_start fields NOT to require child-repo trust")
	}
	if !childRepoConfigRequiresTrust(ProjectConfig{Hooks: ProjectHooksConfig{OnAttach: []string{"echo attach"}}}) {
		t.Fatal("expected on_attach hook to require child-repo trust")
	}
	if !childRepoConfigRequiresTrust(ProjectConfig{Deps: ProjectDepsConfig{Auto: map[string]DepManagerConfig{"npm": {Command: "npm install"}}}}) {
		t.Fatal("expected custom deps.auto command to require child-repo trust")
	}
	if !childRepoConfigRequiresTrust(ProjectConfig{Deps: ProjectDepsConfig{Auto: map[string]DepManagerConfig{"npm": {Paths: []string{"vendor"}}}}}) {
		t.Fatal("expected custom deps.auto paths to require child-repo trust")
	}
	if !childRepoConfigRequiresTrust(ProjectConfig{Deps: ProjectDepsConfig{Targets: map[string]DepTargetConfig{"web": {Lockfile: "custom.lock"}}}}) {
		t.Fatal("expected custom deps.targets lockfile to require child-repo trust")
	}
	disabled := false
	if childRepoConfigRequiresTrust(ProjectConfig{Deps: ProjectDepsConfig{
		Auto:    map[string]DepManagerConfig{"npm": {Enabled: &disabled}},
		Targets: map[string]DepTargetConfig{"web": {Dir: "web"}},
	}}) {
		t.Fatal("expected benign deps enabled/dir fields NOT to require child-repo trust")
	}

	fakeDocker := newFakeRuntime()
	configPath, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	wsDir := filepath.Join(t.TempDir(), "ws")
	repoIgnored := filepath.Join(wsDir, "repo-ignored")
	repoUntrustedHook := filepath.Join(wsDir, "repo-untrusted-hook")
	repoUntrustedDeps := filepath.Join(wsDir, "repo-untrusted-deps")
	initTestGitRepoAt(t, repoIgnored)
	initTestGitRepoAt(t, repoUntrustedHook)
	initTestGitRepoAt(t, repoUntrustedDeps)

	// Child repo with ignored container-level/on_create fields only (untrusted).
	ignoredTOML := "[container]\nimage = \"ignored:latest\"\nshell = \"/bin/zsh\"\nssh = true\n[hooks]\non_create = [\"echo ignored\"]\n"
	if err := os.WriteFile(filepath.Join(repoIgnored, "work.toml"), []byte(ignoredTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	// Child repo with untrusted on_attach hook.
	if err := os.WriteFile(filepath.Join(repoUntrustedHook, "work.toml"), []byte("[hooks]\non_attach = [\"echo pwn\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Child repo with untrusted custom [deps] paths.
	if err := os.WriteFile(filepath.Join(repoUntrustedDeps, "work.toml"), []byte("[deps.auto.npm]\npaths = [\"custom_modules\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. work on --plan matches: ignored fields do NOT require trust; custom deps paths DO require trust.
	code, outStr, errStr := runCLI("on", "plan-ignored", "--workspace", wsDir, "--repos", "repo-ignored", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("plan ignored failed (%d): %s", code, errStr)
	}
	var planIgnored onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &planIgnored); err != nil {
		t.Fatal(err)
	}
	if planIgnored.TrustRequired {
		t.Fatalf("expected TrustRequired=false for ignored child-repo fields, got %+v", planIgnored)
	}

	code, outStr, errStr = runCLI("on", "plan-untrusted-deps", "--workspace", wsDir, "--repos", "repo-untrusted-deps", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("plan untrusted deps failed (%d): %s", code, errStr)
	}
	var planUntrusted onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &planUntrusted); err != nil {
		t.Fatal(err)
	}
	if !planUntrusted.TrustRequired || planUntrusted.Trusted {
		t.Fatalf("expected TrustRequired=true, Trusted=false for custom deps paths, got %+v", planUntrusted)
	}

	// 2. work on refuses untrusted child repo BEFORE creating container/worktrees.
	startsBefore := len(fakeDocker.startedSpecs)
	if code, _, errStr := runCLI("on", "blocked-on", "--workspace", wsDir, "--repos", "repo-untrusted-hook", "--detach"); code != ExitPolicyRefused {
		t.Fatalf("work on with untrusted child repo exit = %d, want %d (stderr=%s)", code, ExitPolicyRefused, errStr)
	}
	if code, _, errStr := runCLI("on", "blocked-on-deps", "--workspace", wsDir, "--repos", "repo-untrusted-deps", "--detach"); code != ExitPolicyRefused {
		t.Fatalf("work on with untrusted child deps exit = %d, want %d (stderr=%s)", code, ExitPolicyRefused, errStr)
	}
	if len(fakeDocker.startedSpecs) != startsBefore {
		t.Fatalf("expected zero containers started on untrusted child repo refusal")
	}

	// 3. work on SUCCEEDS with repo-ignored (no trust needed for ignored container fields).
	if code, _, errStr := runCLI("on", "child-trust-sess", "--workspace", wsDir, "--repos", "repo-ignored", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("work on with ignored child fields failed (%d): %s", code, errStr)
	}

	// 4. work attach refuses untrusted child repos BEFORE creating worktrees, and allows ignored fields.
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	sess, err := store.resolveSession(context.Background(), "child-trust-sess")
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errStr := runCLI("attach", "child-trust-sess", "repo-untrusted-hook"); code != ExitPolicyRefused {
		t.Fatalf("work attach untrusted hook exit = %d, want %d (stderr=%s)", code, ExitPolicyRefused, errStr)
	}
	if _, statErr := os.Stat(filepath.Join(sess.RepoPath, "repo-untrusted-hook")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no worktree materialized for untrusted work attach, stat err=%v", statErr)
	}
	if code, _, errStr := runCLI("attach", "child-trust-sess", "repo-untrusted-deps"); code != ExitPolicyRefused {
		t.Fatalf("work attach untrusted deps exit = %d, want %d (stderr=%s)", code, ExitPolicyRefused, errStr)
	}

	// 5. executeControlAttachLocked enforces childRepoConfigRequiresTrust upfront before materializing worktrees.
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	w := &controlSpoolWatcher{
		app:       &App{out: io.Discard, errOut: io.Discard},
		cfg:       cfg,
		store:     store,
		rt:        fakeDocker,
		session:   sess,
		stateRoot: stateRoot,
	}
	if _, _, err := w.executeControlAttachLocked(context.Background(), []string{"repo-untrusted-hook"}); err == nil || !strings.Contains(err.Error(), "untrusted work.toml") {
		t.Fatalf("expected control attach to reject untrusted child hook, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(sess.RepoPath, "repo-untrusted-hook")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no worktree materialized for untrusted control attach, stat err=%v", statErr)
	}

	// Create another child repo with ignored container fields -> control attach succeeds without trust!
	repoIgnored2 := filepath.Join(wsDir, "repo-ignored-2")
	initTestGitRepoAt(t, repoIgnored2)
	if err := os.WriteFile(filepath.Join(repoIgnored2, "work.toml"), []byte(ignoredTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errStr := runCLI("attach", "child-trust-sess", "repo-ignored-2", "--no-deps"); code != ExitSuccess {
		t.Fatalf("attach of child repo with only ignored container fields should succeed (%d): %s", code, errStr)
	}

	// 6. work fork enforces childRepoConfigRequiresTrust upfront if an attached child repo becomes untrusted.
	if err := os.WriteFile(filepath.Join(repoIgnored, "work.toml"), []byte("[hooks]\non_attach = [\"echo tampered\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	startsBeforeFork := len(fakeDocker.startedSpecs)
	if code, _, errStr := runCLI("fork", "child-trust-sess", "forked-blocked", "--detach"); code != ExitPolicyRefused {
		t.Fatalf("work fork with untrusted attached child repo exit = %d, want %d (stderr=%s)", code, ExitPolicyRefused, errStr)
	}
	if len(fakeDocker.startedSpecs) != startsBeforeFork {
		t.Fatalf("expected zero containers started on untrusted child repo fork refusal")
	}
}

func TestV053Batch6ControlSpoolWatcherIndependentHeartbeatAndGracefulStop(t *testing.T) {
	t.Run("heartbeat goroutine keeps .alive fresh during slow in-flight attach", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, runCLI := setupBatch6TestEnv(t, rt)

		wsDir := filepath.Join(t.TempDir(), "ws")
		repoA := filepath.Join(wsDir, "repo-a")
		repoB := filepath.Join(wsDir, "repo-b")
		initTestGitRepoAt(t, repoA)
		initTestGitRepoAt(t, repoB)
		if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = [\"echo slow-attach\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
			t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
		}
		if code, _, errStr := runCLI("on", "hb-sess", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on failed (%d): %s", code, errStr)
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
		sess, err := store.resolveSession(context.Background(), "hb-sess")
		if err != nil {
			t.Fatal(err)
		}

		inFlightStarted := make(chan struct{})
		releaseInFlight := make(chan struct{})
		rt.mu.Lock()
		rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if strings.Contains(strings.Join(spec.Command, " "), "slow-attach") {
				close(inFlightStarted)
				select {
				case <-releaseInFlight:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		rt.mu.Unlock()

		app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		controlDir, err := prepareSessionControlDir(stateRoot, sess)
		if err != nil {
			t.Fatal(err)
		}
		controlRoot, err := openRealDirRoot(controlDir, "control")
		if err != nil {
			t.Fatal(err)
		}
		watchersRoot, err := openRealSubdirRoot(controlRoot, controlWatchersDirName, "watchers")
		if err != nil {
			_ = controlRoot.Close()
			t.Fatal(err)
		}
		markerName := "hb-test.alive"
		if err := atomicWriteFileInRoot(watchersRoot, markerName, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
			_ = watchersRoot.Close()
			_ = controlRoot.Close()
			t.Fatal(err)
		}
		reqCtx, cancel := context.WithCancel(context.Background())
		w := &controlSpoolWatcher{
			app:               app,
			cfg:               cfg,
			store:             store,
			rt:                rt,
			session:           sess,
			stateRoot:         stateRoot,
			controlDir:        controlDir,
			controlRoot:       controlRoot,
			watchersRoot:      watchersRoot,
			watcherMarkerName: markerName,
			watcherMarkerPath: filepath.Join(controlDir, controlWatchersDirName, markerName),
			pollInterval:      20 * time.Millisecond,
			heartbeatInterval: 40 * time.Millisecond,
			stopGraceTimeout:  5 * time.Second,
			stopCh:            make(chan struct{}),
			cancel:            cancel,
			done:              make(chan struct{}),
		}
		go w.loop(reqCtx)
		defer w.Stop()

		reqPath := filepath.Join(controlDir, controlRequestsDirName, "req-hb.json")
		if err := os.WriteFile(reqPath, []byte(`{"id":"req-hb","action":"attach","repos":["repo-b"]}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Wait until slow attach is actively blocked inside the poll goroutine.
		select {
		case <-inFlightStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for in-flight attach hook")
		}

		// Backdate .alive marker while poll goroutine is blocked; independent heartbeat MUST refresh it!
		staleTime := time.Now().Add(-30 * time.Second)
		if err := os.Chtimes(w.watcherMarkerPath, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}
		refreshed := false
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			info, statErr := os.Stat(w.watcherMarkerPath)
			if statErr == nil && time.Since(info.ModTime()) < 2*time.Second {
				refreshed = true
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		close(releaseInFlight)
		if !refreshed {
			t.Fatal("expected independent heartbeat goroutine to refresh .alive marker while attach was in flight")
		}
	})

	t.Run("Stop stops polling new requests immediately while letting in-flight request complete", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, runCLI := setupBatch6TestEnv(t, rt)

		wsDir := filepath.Join(t.TempDir(), "ws")
		repoA := filepath.Join(wsDir, "repo-a")
		repoB := filepath.Join(wsDir, "repo-b")
		repoC := filepath.Join(wsDir, "repo-c")
		initTestGitRepoAt(t, repoA)
		initTestGitRepoAt(t, repoB)
		initTestGitRepoAt(t, repoC)
		if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = [\"echo slow-grace\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
			t.Fatalf("trust repo-b failed (%d): %s", code, errStr)
		}
		if code, _, errStr := runCLI("on", "grace-sess", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on failed (%d): %s", code, errStr)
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
		sess, err := store.resolveSession(context.Background(), "grace-sess")
		if err != nil {
			t.Fatal(err)
		}

		inFlightStarted := make(chan struct{})
		releaseInFlight := make(chan struct{})
		var inFlightCtxErr error
		var mu sync.Mutex
		rt.mu.Lock()
		rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if strings.Contains(strings.Join(spec.Command, " "), "slow-grace") {
				close(inFlightStarted)
				select {
				case <-releaseInFlight:
					mu.Lock()
					inFlightCtxErr = ctx.Err()
					mu.Unlock()
					return nil
				case <-ctx.Done():
					mu.Lock()
					inFlightCtxErr = ctx.Err()
					mu.Unlock()
					return ctx.Err()
				}
			}
			return nil
		}
		rt.mu.Unlock()

		app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		w, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, sess)
		if err != nil {
			t.Fatalf("startControlSpoolWatcher: %v", err)
		}

		req1Path := filepath.Join(w.controlDir, controlRequestsDirName, "req-1.json")
		if err := os.WriteFile(req1Path, []byte(`{"id":"req-1","action":"attach","repos":["repo-b"]}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-inFlightStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for req-1 in flight")
		}

		// Call Stop() while req-1 is in flight and drop req-2 concurrently.
		stopDone := make(chan struct{})
		go func() {
			w.Stop()
			close(stopDone)
		}()
		req2Path := filepath.Join(w.controlDir, controlRequestsDirName, "req-2.json")
		if err := os.WriteFile(req2Path, []byte(`{"id":"req-2","action":"attach","repos":["repo-c"]}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Wait briefly to confirm Stop() did NOT cancel req-1 prematurely.
		time.Sleep(120 * time.Millisecond)
		select {
		case <-stopDone:
			t.Fatal("expected Stop() to wait for in-flight req-1 to finish")
		default:
		}

		close(releaseInFlight)
		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Stop() after releasing req-1")
		}

		mu.Lock()
		gotErr := inFlightCtxErr
		mu.Unlock()
		if gotErr != nil {
			t.Fatalf("expected in-flight req-1 context not canceled during graceful Stop, got %v", gotErr)
		}

		resp1Raw, err := os.ReadFile(filepath.Join(w.controlDir, controlResponsesDirName, "req-1.json"))
		if err != nil {
			t.Fatalf("read req-1 response: %v", err)
		}
		var resp1 controlResponse
		if err := json.Unmarshal(resp1Raw, &resp1); err != nil {
			t.Fatalf("parse req-1 response: %v", err)
		}
		if !resp1.OK || !slices.Equal(resp1.Attached, []string{"repo-b"}) {
			t.Fatalf("unexpected req-1 response: %+v", resp1)
		}
		// req-2 must still be unclaimed in requests/ for another watcher to pick up.
		if _, err := os.Stat(req2Path); err != nil {
			t.Fatalf("expected req-2.json to remain unclaimed by stopping watcher, stat err=%v", err)
		}
	})

	t.Run("Stop enforces bounded grace timeout on stuck request", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, runCLI := setupBatch6TestEnv(t, rt)

		wsDir := filepath.Join(t.TempDir(), "ws")
		repoA := filepath.Join(wsDir, "repo-a")
		repoB := filepath.Join(wsDir, "repo-b")
		initTestGitRepoAt(t, repoA)
		initTestGitRepoAt(t, repoB)
		if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = [\"echo stuck-hook\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := runCLI("trust", repoB); code != ExitSuccess {
			t.Fatalf("trust failed (%d): %s", code, errStr)
		}
		if code, _, errStr := runCLI("on", "stuck-sess", "--workspace", wsDir, "--repos", "repo-a", "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on failed (%d): %s", code, errStr)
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
		sess, err := store.resolveSession(context.Background(), "stuck-sess")
		if err != nil {
			t.Fatal(err)
		}

		inFlightStarted := make(chan struct{})
		rt.mu.Lock()
		rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if strings.Contains(strings.Join(spec.Command, " "), "stuck-hook") {
				close(inFlightStarted)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		rt.mu.Unlock()

		app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		w, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, sess)
		if err != nil {
			t.Fatalf("startControlSpoolWatcher: %v", err)
		}
		w.stopGraceTimeout = 100 * time.Millisecond

		reqPath := filepath.Join(w.controlDir, controlRequestsDirName, "req-stuck.json")
		if err := os.WriteFile(reqPath, []byte(`{"id":"req-stuck","action":"attach","repos":["repo-b"]}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-inFlightStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stuck hook")
		}

		start := time.Now()
		w.Stop()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("expected Stop() to honor bounded grace timeout, took %v", elapsed)
		}
		if _, err := os.Stat(w.watcherMarkerPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected .alive marker removed after bounded Stop(), stat err=%v", err)
		}
	})
}

func TestV053Batch6SnapshotRestoreCleansRebaseBisectAndSequencerState(t *testing.T) {
	ctx := context.Background()
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	repoDir := filepath.Join(t.TempDir(), "snap-repo")
	initTestGitRepoAt(t, repoDir)
	commitFileInRepo(t, repoDir, "file.txt", "v1\n", "commit v1")
	commitFileInRepo(t, repoDir, "file.txt", "v2\n", "commit v2")

	if code, _, errStr := runCLI("on", "snap-clean-state", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}
	if code, _, errStr := runCLI("snapshot", "save", "snap-clean-state", "clean"); code != ExitSuccess {
		t.Fatalf("snapshot save failed (%d): %s", code, errStr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	sess, err := store.resolveSession(ctx, "snap-clean-state")
	if err != nil {
		t.Fatal(err)
	}

	// Start a real git bisect (detaches HEAD + writes BISECT_* files) AND plant rebase/sequencer/merge metadata.
	if _, err := runGit(ctx, sess.RepoPath, "bisect", "start", "HEAD", "HEAD~1"); err != nil {
		t.Fatalf("git bisect start failed: %v", err)
	}
	gitDir, err := resolveValidatedWorktreeGitDir(ctx, effectiveSessionIsolationMode(sess), sess.RepoPath, sess.AttachedRepos[0].GitDir)
	if err != nil {
		t.Fatalf("resolve git dir: %v", err)
	}
	for _, dirName := range []string{"rebase-merge", "rebase-apply", "sequencer"} {
		dirPath := filepath.Join(gitDir, dirName)
		if err := os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirPath, "state"), []byte("in-progress\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, fileName := range []string{
		"REBASE_HEAD", "AUTO_MERGE", "CHERRY_PICK_HEAD", "REVERT_HEAD",
		"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "BISECT_RUN",
	} {
		if err := os.WriteFile(filepath.Join(gitDir, fileName), []byte("deadbeef\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if code, _, errStr := runCLI("snapshot", "restore", "snap-clean-state", "clean"); code != ExitSuccess {
		t.Fatalf("snapshot restore failed (%d): %s", code, errStr)
	}

	for _, entry := range gitTransientStateEntries {
		if _, statErr := os.Lstat(filepath.Join(gitDir, entry)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected transient git state %q removed after snapshot restore, stat err=%v", entry, statErr)
		}
	}
	statusOut, err := runGit(ctx, sess.RepoPath, "status")
	if err != nil {
		t.Fatalf("git status failed after restore: %v", err)
	}
	lowerStatus := strings.ToLower(statusOut)
	for _, bad := range []string{"bisect", "rebase", "cherry-pick", "revert", "unmerged"} {
		if strings.Contains(lowerStatus, bad) {
			t.Fatalf("unexpected transient git state %q in git status after restore:\n%s", bad, statusOut)
		}
	}
}

func TestV053Batch6SnapshotSchemaVersionAndLegacyNestedGitPreservation(t *testing.T) {
	ctx := context.Background()
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	repoDir := filepath.Join(t.TempDir(), "snap-legacy-repo")
	initTestGitRepoAt(t, repoDir)

	if code, _, errStr := runCLI("on", "snap-legacy", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	sess, err := store.resolveSession(ctx, "snap-legacy")
	if err != nil {
		t.Fatal(err)
	}

	// Create an unmanaged nested git repository inside the session workspace.
	nestedRepo := filepath.Join(sess.RepoPath, "sub", "nested-unmanaged")
	initTestGitRepoAt(t, nestedRepo)
	if err := os.WriteFile(filepath.Join(nestedRepo, "app.txt"), []byte("snapshot-content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code, _, errStr := runCLI("snapshot", "save", "snap-legacy", "v2-snap"); code != ExitSuccess {
		t.Fatalf("snapshot save failed (%d): %s", code, errStr)
	}

	// Verify new snapshots stamp schema_version = 2.
	snapDir, manifest, err := resolveSnapshotInDir(sessionSnapshotsDir(stateRoot, sess), "v2-snap")
	if err != nil {
		t.Fatalf("resolveSnapshotInDir: %v", err)
	}
	if manifest.SchemaVersion != snapshotManifestSchemaVersion {
		t.Fatalf("manifest.SchemaVersion = %d, want %d", manifest.SchemaVersion, snapshotManifestSchemaVersion)
	}

	// Simulate a legacy pre-v0.5.2 Linux snapshot: schema_version=0 and nested .git omitted from tree/.
	legacyManifest := manifest
	legacyManifest.SchemaVersion = 0
	legacyBytes, err := json.MarshalIndent(legacyManifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWritePrivateFile(filepath.Join(snapDir, snapshotManifestFN), append(legacyBytes, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(snapDir, snapshotTreeDir, "sub", "nested-unmanaged", ".git")); err != nil {
		t.Fatal(err)
	}

	// Mutate nested repo file and add a post-snapshot untracked git repo absent from tree/.
	if err := os.WriteFile(filepath.Join(nestedRepo, "app.txt"), []byte("mutated-after-snap\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	postSnapRepo := filepath.Join(sess.RepoPath, "after-snap-repo")
	initTestGitRepoAt(t, postSnapRepo)

	if code, _, errStr := runCLI("snapshot", "restore", "snap-legacy", "v2-snap"); code != ExitSuccess {
		t.Fatalf("legacy snapshot restore failed (%d): %s", code, errStr)
	}

	// Nested .git inside sub/nested-unmanaged MUST be preserved!
	if info, statErr := os.Lstat(filepath.Join(nestedRepo, ".git")); statErr != nil || !info.IsDir() {
		t.Fatalf("expected legacy restore to preserve nested .git dir, got info=%v err=%v", info, statErr)
	}
	gotApp, err := os.ReadFile(filepath.Clean(filepath.Join(nestedRepo, "app.txt")))
	if err != nil || string(gotApp) != "snapshot-content\n" {
		t.Fatalf("expected nested app.txt restored, got %q (err=%v)", string(gotApp), err)
	}
	// Post-snapshot directory absent from tree/ MUST still be removed!
	if _, statErr := os.Stat(postSnapRepo); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected post-snapshot untracked repo removed, stat err=%v", statErr)
	}
}

type forkUUIDPinRuntime struct {
	*fakeRuntime
	onBuild func()
}

func (r *forkUUIDPinRuntime) BuildImage(ctx context.Context, opts buildImageOptions, stdout io.Writer, stderr io.Writer) error {
	if r.onBuild != nil {
		r.onBuild()
	}
	return r.fakeRuntime.BuildImage(ctx, opts, stdout, stderr)
}

func TestV053Batch6ForkPinsSourceUUIDAndHandlesSignals(t *testing.T) {
	t.Run("pins source session UUID across slow image build", func(t *testing.T) {
		baseRT := newFakeRuntime()
		rt := &forkUUIDPinRuntime{fakeRuntime: baseRT}
		_, stateRoot, runCLI := setupBatch6TestEnv(t, rt)

		repoA := filepath.Join(t.TempDir(), "repo-a")
		repoB := filepath.Join(t.TempDir(), "repo-b")
		initTestGitRepoAt(t, repoA)
		initTestGitRepoAt(t, repoB)

		if code, _, errStr := runCLI("on", "pin-src", "--workspace", repoA, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on repo-a failed (%d): %s", code, errStr)
		}

		// Force image rebuild during fork; during BuildImage, replace "pin-src" with a different session UUID!
		baseRT.imageMissing = true
		rt.onBuild = func() {
			baseRT.imageMissing = false
			if code, _, errStr := runCLI("rm", "pin-src", "--force"); code != ExitSuccess {
				t.Errorf("rm pin-src during build failed (%d): %s", code, errStr)
			}
			if code, _, errStr := runCLI("on", "pin-src", "--workspace", repoB, "--no-deps", "--detach"); code != ExitSuccess {
				t.Errorf("recreate pin-src during build failed (%d): %s", code, errStr)
			}
		}

		code, _, errStr := runCLI("fork", "pin-src", "fork-target", "--detach")
		if code != ExitNotFound {
			t.Fatalf("expected fork to abort with ExitNotFound (%d) when pinned source UUID disappears, got %d (stderr=%s)", ExitNotFound, code, errStr)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		if _, found, err := store.findSessionByName(context.Background(), "fork-target"); err != nil || found {
			t.Fatalf("expected no fork-target session created, found=%v err=%v", found, err)
		}
	})

	t.Run("work fork setup SIGHUP rolls back container, SQLite row, and artifacts", func(t *testing.T) {
		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, runCLI := setupBatch6TestEnv(t, rt)

		repoDir := filepath.Join(t.TempDir(), "fork-sig-repo")
		initTestGitRepoAt(t, repoDir)
		if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("[hooks]\non_create = [\"echo fork-create-wait\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := runCLI("trust", repoDir); code != ExitSuccess {
			t.Fatalf("trust failed (%d): %s", code, errStr)
		}
		if code, _, errStr := runCLI("on", "fork-sig-src", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on failed (%d): %s", code, errStr)
		}

		inCreateHook := make(chan struct{})
		rt.mu.Lock()
		rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			if strings.Contains(strings.Join(spec.Command, " "), "fork-create-wait") {
				close(inCreateHook)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		rt.mu.Unlock()

		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root := app.buildRootCommand()
		root.SetArgs([]string{"--config", configPath, "fork", "fork-sig-src", "fork-sig-dst", "--no-deps", "--detach"})

		done := make(chan error, 1)
		go func() {
			done <- root.Execute()
		}()

		select {
		case <-inCreateHook:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fork on_create hook")
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP: %v", err)
		}

		forkErr := <-done
		if !errors.Is(forkErr, context.Canceled) {
			t.Fatalf("expected context.Canceled on SIGHUP during fork setup, got %v", forkErr)
		}

		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		if _, found, err := store.findSessionByName(context.Background(), "fork-sig-dst"); err != nil || found {
			t.Fatalf("expected rolled-back fork session deleted from SQLite, found=%v err=%v", found, err)
		}
		// Started forked container must have been removed by cleanupOnFailure.
		rt.mu.Lock()
		removedCount := len(rt.removed)
		rt.mu.Unlock()
		if removedCount == 0 {
			t.Fatalf("expected started fork container to be removed on SIGHUP rollback")
		}
	})

	t.Run("interactive on, resume, and fork clean up control watcher marker on SIGHUP", func(t *testing.T) {
		assertNoAliveMarkers := func(t *testing.T, stateRoot string, sess sessionRecord) {
			t.Helper()
			watchersDir := filepath.Join(sessionControlDir(stateRoot, sess), controlWatchersDirName)
			entries, err := os.ReadDir(watchersDir)
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			if err != nil {
				t.Fatalf("read watchers dir: %v", err)
			}
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".alive") {
					t.Fatalf("expected zero .alive markers after SIGHUP, found %q", e.Name())
				}
			}
		}

		runInteractiveWithSIGHUP := func(t *testing.T, configPath string, rt *ctxAwareFakeRuntime, args []string) {
			t.Helper()
			execStarted := make(chan struct{})
			rt.mu.Lock()
			rt.execHook = func(ctx context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
				if spec.Interactive {
					close(execStarted)
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			rt.mu.Unlock()

			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			root := app.buildRootCommand()
			root.SetArgs(append([]string{"--config", configPath}, args...))

			done := make(chan error, 1)
			go func() {
				done <- root.Execute()
			}()

			select {
			case <-execStarted:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for interactive exec on %v", args)
			}
			if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
				t.Fatalf("send SIGHUP: %v", err)
			}
			execErr := <-done
			if !errors.Is(execErr, context.Canceled) {
				t.Fatalf("expected context.Canceled on interactive %v SIGHUP, got %v", args, execErr)
			}
		}

		rt := newCtxAwareFakeRuntime()
		configPath, stateRoot, _ := setupBatch6TestEnv(t, rt)
		wsDir := filepath.Join(t.TempDir(), "ws")
		initTestGitRepoAt(t, filepath.Join(wsDir, "repo-a"))

		// 1. Interactive `work on`
		runInteractiveWithSIGHUP(t, configPath, rt, []string{"on", "sig-int-on", "--workspace", wsDir, "--repos", "repo-a", "--no-deps"})
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		onSess, err := store.resolveSession(context.Background(), "sig-int-on")
		if err != nil {
			t.Fatal(err)
		}
		assertNoAliveMarkers(t, stateRoot, onSess)

		// 2. Interactive `work resume`
		runInteractiveWithSIGHUP(t, configPath, rt, []string{"resume", "sig-int-on"})
		assertNoAliveMarkers(t, stateRoot, onSess)

		// 3. Interactive `work fork`
		runInteractiveWithSIGHUP(t, configPath, rt, []string{"fork", "sig-int-on", "sig-int-fork", "--no-deps"})
		forkSess, err := store.resolveSession(context.Background(), "sig-int-fork")
		if err != nil {
			t.Fatal(err)
		}
		assertNoAliveMarkers(t, stateRoot, forkSess)
	})
}

func TestV053Batch6DirtyForkWithGitSplitIndexAndUnreadableIndexCheck(t *testing.T) {
	ctx := context.Background()
	fakeDocker := newFakeRuntime()
	_, stateRoot, runCLI := setupBatch6TestEnv(t, fakeDocker)

	repoDir := filepath.Join(t.TempDir(), "split-idx-repo")
	initTestGitRepoAt(t, repoDir)
	commitFileInRepo(t, repoDir, "README.md", "base\n", "add README")

	if code, _, errStr := runCLI("on", "split-src", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on failed (%d): %s", code, errStr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	srcSess, err := store.resolveSession(ctx, "split-src")
	if err != nil {
		t.Fatal(err)
	}

	// Enable Git split-index on the linked worktree and create staged + unstaged + untracked changes.
	if _, err := runGit(ctx, srcSess.RepoPath, "update-index", "--split-index"); err != nil {
		t.Fatalf("enable split-index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcSess.RepoPath, "staged-split.txt"), []byte("staged-via-split-index\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, srcSess.RepoPath, "add", "staged-split.txt"); err != nil {
		t.Fatalf("git add staged-split.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcSess.RepoPath, "README.md"), []byte("unstaged-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcSess.RepoPath, "untracked.txt"), []byte("untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sharedIdxPath, err := runGit(ctx, srcSess.RepoPath, "rev-parse", "--shared-index-path")
	if err != nil || strings.TrimSpace(sharedIdxPath) == "" {
		t.Fatalf("expected active split index in source worktree, got %q (err=%v)", sharedIdxPath, err)
	}

	// Dirty fork MUST copy the companion sharedindex.<oid> alongside index and pass verification!
	if code, _, errStr := runCLI("fork", "split-src", "split-dst", "--dirty", "--detach"); code != ExitSuccess {
		t.Fatalf("dirty fork with split index failed (%d): %s", code, errStr)
	}

	dstSess, err := store.resolveSession(ctx, "split-dst")
	if err != nil {
		t.Fatal(err)
	}
	cachedOut, err := runGit(ctx, dstSess.RepoPath, "diff", "--cached", "--name-only")
	if err != nil {
		t.Fatalf("git diff --cached failed in forked worktree: %v", err)
	}
	if strings.TrimSpace(cachedOut) != "staged-split.txt" {
		t.Fatalf("forked staged files = %q, want %q", strings.TrimSpace(cachedOut), "staged-split.txt")
	}
	statusOut, err := runGitRaw(ctx, dstSess.RepoPath, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status failed in forked worktree: %v", err)
	}
	for _, want := range []string{"A  staged-split.txt", " M README.md", "?? untracked.txt"} {
		if !strings.Contains(statusOut, want) {
			t.Fatalf("expected %q in forked git status, got:\n%s", want, statusOut)
		}
	}

	// Verify corrupt/unreadable source index fails dirty fork instead of silently succeeding.
	dstGitDir, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, dstSess.RepoPath, dstSess.AttachedRepos[0].GitDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstGitDir, "index"), []byte("not-a-valid-git-index"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errStr := runCLI("fork", "split-dst", "split-corrupt-fork", "--dirty", "--detach"); code == ExitSuccess {
		t.Fatalf("expected dirty fork of corrupt index to fail, got exit 0 (stderr=%s)", errStr)
	}
}
