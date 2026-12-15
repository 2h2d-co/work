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
	"testing"
	"time"
)

func TestPass2SessionNameValidation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "val-repo"))
	fakeDocker := newFakeRuntime()

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	invalidNames := []string{
		"",
		"   ",
		" leading",
		"trailing ",
		"\ttab",
		"a/b",
		`a\b`,
		".",
		"..",
		"a..b",
		"bad\x00name",
		"bad\nname",
	}

	// 1. `work on` rejects invalid names with ExitUsage.
	for _, bad := range invalidNames {
		_, err := runCLI("on", bad, "--workspace", repoDir, "--detach", "--json")
		if err == nil {
			t.Fatalf("work on %q unexpectedly succeeded", bad)
		}
		if code := ExitCodeForError(err); code != ExitUsage {
			t.Fatalf("work on %q exit code = %d, want %d (%v)", bad, code, ExitUsage, err)
		}
		if errCode := ErrorCodeForError(err); errCode != ErrCodeInvalidArgument {
			t.Fatalf("work on %q error code = %q, want %q", bad, errCode, ErrCodeInvalidArgument)
		}
	}

	// Create one valid session so we can test `work fork` and `work restore --name`.
	onOut, err := runCLI("on", "valid-sess", "--workspace", repoDir, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on valid-sess failed: %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	// 2. `work fork` rejects invalid target names with ExitUsage.
	for _, bad := range invalidNames {
		_, err := runCLI("fork", "valid-sess", bad, "--detach", "--json")
		if err == nil {
			t.Fatalf("work fork -> %q unexpectedly succeeded", bad)
		}
		if code := ExitCodeForError(err); code != ExitUsage {
			t.Fatalf("work fork -> %q exit code = %d, want %d (%v)", bad, code, ExitUsage, err)
		}
	}

	// Archive session and test `work restore --name` rejects invalid names.
	if _, err := runCLI("rm", "valid-sess"); err != nil {
		t.Fatalf("work rm failed: %v", err)
	}
	for _, bad := range invalidNames {
		_, err := runCLI("restore", created.ID, "--name", bad, "--json")
		if err == nil {
			t.Fatalf("work restore --name %q unexpectedly succeeded", bad)
		}
		if code := ExitCodeForError(err); code != ExitUsage {
			t.Fatalf("work restore --name %q exit code = %d, want %d (%v)", bad, code, ExitUsage, err)
		}
	}
}

func TestPass2ArchivePurgeRestoreConcurrencyAndRuntimeErrors(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	wsRoot := filepath.Join(t.TempDir(), "ws")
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
		t.Fatal(err)
	}
	onOut, _, err := runCLI("on", "life-1", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v", err)
	}
	var s1 sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &s1); err != nil {
		t.Fatal(err)
	}

	// 1. After `work kill` (container absent), `work list --json` and `work status --json`
	// report "stopped", NOT "missing".
	if _, _, err := runCLI("kill", "life-1", "--json"); err != nil {
		t.Fatalf("work kill failed: %v", err)
	}
	listOut, _, err := runCLI("list", "--json")
	if err != nil {
		t.Fatalf("work list failed: %v", err)
	}
	var listed []sessionJSONOutput
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Status != sessionStatusStopped {
		t.Fatalf("list after kill = %+v, want status=%q", listed, sessionStatusStopped)
	}

	// 2. `work rm` propagates real container removal error (ExitRuntimeUnavailable) instead of swallowing it.
	fakeDocker.removeErr = errors.New("docker daemon transport error")
	if _, _, rmErr := runCLI("rm", "life-1"); rmErr == nil {
		t.Fatal("expected work rm to fail when rt.Remove returns error")
	} else if ExitCodeForError(rmErr) != ExitRuntimeUnavailable {
		t.Fatalf("work rm error exit code = %d, want %d (%v)", ExitCodeForError(rmErr), ExitRuntimeUnavailable, rmErr)
	}
	fakeDocker.removeErr = nil

	// 3. Archive cleanly, then verify duplicate `work rm` fails with ExitPolicyRefused
	// without emitting a duplicate session.archived event or mutating updated_at_unix.
	if _, _, err := runCLI("rm", "life-1"); err != nil {
		t.Fatalf("work rm archive failed: %v", err)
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
	archivedBefore, err := store.getSession(t.Context(), s1.ID)
	if err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	eventsBefore, err := store.listEvents(t.Context(), s1.ID, 0, 0)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}

	if _, _, dupArchiveErr := runCLI("rm", s1.ID); dupArchiveErr == nil {
		t.Fatal("expected second work rm on already-archived session to fail")
	} else if ExitCodeForError(dupArchiveErr) != ExitPolicyRefused {
		t.Fatalf("second work rm exit code = %d, want %d (%v)", ExitCodeForError(dupArchiveErr), ExitPolicyRefused, dupArchiveErr)
	}

	store, err = openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	archivedAfter, err := store.getSession(t.Context(), s1.ID)
	if err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	eventsAfter, err := store.listEvents(t.Context(), s1.ID, 0, 0)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if !archivedAfter.UpdatedAt.Equal(archivedBefore.UpdatedAt) {
		t.Fatalf("duplicate rm mutated updated_at: %v -> %v", archivedBefore.UpdatedAt, archivedAfter.UpdatedAt)
	}
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("duplicate rm appended event: %d -> %d", len(eventsBefore), len(eventsAfter))
	}

	// 4. `work attach --plan` rejects archived sessions with ExitPolicyRefused (7).
	if _, _, planErr := runCLI("attach", s1.ID, "web", "--plan", "--json"); planErr == nil {
		t.Fatal("expected work attach --plan to reject archived session")
	} else if ExitCodeForError(planErr) != ExitPolicyRefused {
		t.Fatalf("attach --plan on archived exit code = %d, want %d (%v)", ExitCodeForError(planErr), ExitPolicyRefused, planErr)
	}

	// 5. `work purge` propagates rt.Remove errors and preserves the session on failure.
	fakeDocker.removeErr = errors.New("docker rm failed")
	if _, _, purgeErr := runCLI("purge", s1.ID); purgeErr == nil {
		t.Fatal("expected work purge to fail when rt.Remove returns error")
	} else if ExitCodeForError(purgeErr) != ExitRuntimeUnavailable {
		t.Fatalf("work purge error exit code = %d, want %d (%v)", ExitCodeForError(purgeErr), ExitRuntimeUnavailable, purgeErr)
	}
	fakeDocker.removeErr = nil

	// 6. `work list --all-hosts --archived` forwards `--archived` locally AND to remote host args.
	cfgText, err := os.ReadFile(filepath.Clean(configPath))
	if err != nil {
		t.Fatal(err)
	}
	cfgText = append(cfgText, []byte("\n[hosts.box]\nssh = \"remote-box\"\n")...)
	if err := atomicWritePrivateFile(configPath, cfgText); err != nil {
		t.Fatal(err)
	}
	var capturedRemoteArgs []string
	var allHostsOut, allHostsErr bytes.Buffer
	allHostsApp := newTestAppWithFakes(&allHostsOut, &allHostsErr, map[string]containerRuntime{runtimeDocker: fakeDocker}, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
		capturedRemoteArgs = slices.Clone(args)
		_, _ = io.WriteString(stdout, "[]\n")
		return nil
	})
	allHostsRoot := allHostsApp.buildRootCommand()
	allHostsRoot.SetArgs([]string{"--config", configPath, "list", "--all-hosts", "--archived", "--json"})
	if err := allHostsRoot.Execute(); err != nil {
		t.Fatalf("list --all-hosts --archived failed: %v", err)
	}
	if !slices.Contains(capturedRemoteArgs, "--archived") {
		t.Fatalf("remote all-hosts list args missing --archived: %v", capturedRemoteArgs)
	}
	var allResp allHostsListOutput
	if err := json.Unmarshal(allHostsOut.Bytes(), &allResp); err != nil {
		t.Fatal(err)
	}
	if len(allResp.Sessions) != 1 || allResp.Sessions[0].ID != s1.ID || allResp.Sessions[0].Status != sessionStatusArchived {
		t.Fatalf("local archived session missing from all-hosts --archived output: %+v", allResp.Sessions)
	}

	// 7. `work restore` refuses ghost archived session when workspace dir is missing.
	if err := os.RemoveAll(s1.WorkspacePath); err != nil {
		t.Fatal(err)
	}
	if _, _, ghostErr := runCLI("restore", s1.ID); ghostErr == nil {
		t.Fatal("expected work restore to refuse ghost session with missing workspace")
	} else if ExitCodeForError(ghostErr) != ExitPolicyRefused {
		t.Fatalf("ghost restore exit code = %d, want %d (%v)", ExitCodeForError(ghostErr), ExitPolicyRefused, ghostErr)
	}

	// Clean up ghost session with purge.
	if _, _, err := runCLI("purge", s1.ID); err != nil {
		t.Fatalf("purge ghost session failed: %v", err)
	}

	// 8. Concurrent `work purge` vs `work restore` under strict lock order (.session.lock -> .sessions.lock):
	// zero deadlocks, exactly one succeeds or restore sees errSessionNotFound.
	onOut2, _, err := runCLI("on", "race-sess", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var s2 sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut2), &s2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI("rm", "race-sess"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var purgeErr, restoreErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, purgeErr = runCLI("purge", s2.ID)
	}()
	go func() {
		defer wg.Done()
		_, _, restoreErr = runCLI("restore", s2.ID)
	}()
	wg.Wait()

	// Both cannot succeed simultaneously: either purge won (restore got ExitNotFound)
	// or restore won (purge got ExitPolicyRefused because session is no longer archived).
	if purgeErr == nil && restoreErr == nil {
		t.Fatal("concurrent purge and restore both succeeded — serialization failed")
	}
	if purgeErr == nil {
		if ExitCodeForError(restoreErr) != ExitNotFound {
			t.Fatalf("after purge won, restore got unexpected error (exit %d): %v", ExitCodeForError(restoreErr), restoreErr)
		}
	} else if restoreErr == nil {
		if ExitCodeForError(purgeErr) != ExitPolicyRefused {
			t.Fatalf("after restore won, purge got unexpected error (exit %d): %v", ExitCodeForError(purgeErr), purgeErr)
		}
	}
}

func TestPass2SnapshotPauseRollbackAndGuard(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "snap-repo"))
	fakeDocker := newFakeRuntime()

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}
	onOut, err := runCLI("on", "snap-p2", "--workspace", repoDir, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// 1. Paused Docker container is unpaused by ensureSessionContainerRunning instead of destroyed!
	fakeDocker.states[sess.ContainerName] = containerStatePaused
	removesBefore := len(fakeDocker.removed)
	unpausesBefore := len(fakeDocker.unpaused)
	if _, err := runCLI("exec", "snap-p2", "--", "echo", "hi"); err != nil {
		t.Fatalf("exec on paused container failed: %v", err)
	}
	if len(fakeDocker.unpaused) != unpausesBefore+1 {
		t.Fatalf("expected UnpauseContainer to be called, unpaused=%v", fakeDocker.unpaused)
	}
	if len(fakeDocker.removed) != removesBefore {
		t.Fatalf("expected paused container NOT to be removed, removed=%v", fakeDocker.removed)
	}

	// 2. Real Docker PauseContainer error fails snapshot save WITHOUT destroying container (Astra H3).
	fakeDocker.pauseErr = errors.New("cgroup freezer unavailable")
	removesBefore = len(fakeDocker.removed)
	if _, err := runCLI("snapshot", "save", "snap-p2", "should-fail"); err == nil {
		t.Fatal("expected snapshot save to fail when docker pause fails")
	} else if ExitCodeForError(err) != ExitRuntimeUnavailable {
		t.Fatalf("pause failure exit code = %d, want %d (%v)", ExitCodeForError(err), ExitRuntimeUnavailable, err)
	}
	if len(fakeDocker.removed) != removesBefore {
		t.Fatalf("docker pause failure must NOT remove running container, removed=%v", fakeDocker.removed)
	}
	fakeDocker.pauseErr = nil

	// 3. UnpauseContainer failure is propagated from snapshot save (Daybreak P2-1).
	fakeDocker.unpauseErr = errors.New("unpause failed")
	if _, err := runCLI("snapshot", "save", "snap-p2", "unpause-fail"); err == nil {
		t.Fatal("expected snapshot save to propagate unpause failure")
	}
	fakeDocker.unpauseErr = nil
	fakeDocker.states[sess.ContainerName] = containerStateRunning

	// 4. Save a real baseline snapshot, then mutate a file in the workspace.
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "marker.txt"), []byte("baseline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("snapshot", "save", "snap-p2", "cp-base"); err != nil {
		t.Fatalf("snapshot save cp-base failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "marker.txt"), []byte("post-snap-work\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. InspectState error aborts snapshot restore BEFORE swapping workspace (Astra H2).
	fakeDocker.inspectStateErr = errors.New("docker inspect timeout")
	if _, err := runCLI("snapshot", "restore", "snap-p2", "cp-base"); err == nil {
		t.Fatal("expected snapshot restore to fail on InspectState error")
	} else if ExitCodeForError(err) != ExitRuntimeUnavailable {
		t.Fatalf("inspect failure exit code = %d, want %d", ExitCodeForError(err), ExitRuntimeUnavailable)
	}
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(sess.WorkspacePath, "marker.txt"))); err != nil || string(data) != "post-snap-work\n" {
		t.Fatalf("workspace should remain untouched after InspectState failure, got %q (err=%v)", string(data), err)
	}
	fakeDocker.inspectStateErr = nil

	// 6. Container restart failure rolls back .workspace-old -> workspace cleanly (Astra H1 / Daybreak P1-5).
	fakeDocker.startErr = errors.New("docker run failed on restart")
	if _, err := runCLI("snapshot", "restore", "snap-p2", "cp-base"); err == nil {
		t.Fatal("expected snapshot restore to fail when container restart fails")
	}
	fakeDocker.startErr = nil
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(sess.WorkspacePath, "marker.txt"))); err != nil || string(data) != "post-snap-work\n" {
		t.Fatalf("workspace was NOT rolled back from .workspace-old after restart failure; marker.txt = %q (err=%v)", string(data), err)
	}

	// 7. Restoring a stopped session succeeds and keeps SQLite status as "stopped" (Carbon P1-4).
	delete(fakeDocker.states, sess.ContainerName)
	if _, err := runCLI("snapshot", "restore", "snap-p2", "cp-base"); err != nil {
		t.Fatalf("snapshot restore on stopped session failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(sess.WorkspacePath, "marker.txt"))); err != nil || string(data) != "baseline\n" {
		t.Fatalf("marker.txt after restore = %q, want baseline\\n", string(data))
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
	reloaded, err := store.getSession(t.Context(), sess.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != sessionStatusStopped {
		t.Fatalf("session status in SQLite after restoring stopped session = %q, want stopped", reloaded.Status)
	}
}

func TestPass2LiveAttachQuarantineAndStoppedHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "ws-attach")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	webRepo := initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))
	if err := os.WriteFile(filepath.Join(webRepo, "work.toml"), []byte("[hooks]\non_attach = [\"echo attach-hook-ran\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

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
		t.Fatal(err)
	}
	if _, _, err := runCLI("trust", webRepo); err != nil {
		t.Fatalf("trust web repo failed: %v", err)
	}
	onOut, _, err := runCLI("on", "att-sess", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// 1. Live attach where on_attach fails -> quarantines repo into .failed-attach-web-* instead of deleting (Astra C2)!
	fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if strings.Contains(strings.Join(spec.Command, " "), "attach-hook-ran") {
			// Simulate the running container writing data into the published repo before hook exits non-zero.
			_ = os.WriteFile(filepath.Join(sess.WorkspacePath, "web", "container-wrote.txt"), []byte("precious\n"), 0o600)
			return ExitError{Code: 1, Err: errors.New("hook failed")}
		}
		return nil
	}
	_, errStr, attachErr := runCLI("attach", "att-sess", "web", "--no-deps")
	if attachErr == nil {
		t.Fatal("expected attach to fail when on_attach hook fails")
	}
	if ExitCodeForError(attachErr) != ExitPrepFailed {
		t.Fatalf("attach hook failure exit code = %d, want %d", ExitCodeForError(attachErr), ExitPrepFailed)
	}
	if !strings.Contains(errStr, ".failed-attach-web-") {
		t.Fatalf("expected recovery quarantine path on stderr, got %q", errStr)
	}
	if _, statErr := os.Stat(filepath.Join(sess.WorkspacePath, "web")); !os.IsNotExist(statErr) {
		t.Fatalf("failed attach should be moved out of workspace/web, statErr=%v", statErr)
	}
	sessionDir := filepath.Dir(sess.WorkspacePath)
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	foundQuarantine := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".failed-attach-web-") {
			data, readErr := os.ReadFile(filepath.Clean(filepath.Join(sessionDir, entry.Name(), "container-wrote.txt")))
			if readErr == nil && string(data) == "precious\n" {
				foundQuarantine = true
			}
		}
	}
	if !foundQuarantine {
		t.Fatal("expected quarantined .failed-attach-web-* directory preserving container-wrote.txt")
	}

	// 2. Stopped session attach with on_attach hooks starts container and executes on_attach (Astra H8)!
	delete(fakeDocker.states, sess.ContainerName)
	hookRan := false
	fakeDocker.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if strings.Contains(strings.Join(spec.Command, " "), "attach-hook-ran") {
			hookRan = true
		}
		return nil
	}
	startsBefore := len(fakeDocker.startedSpecs)
	if _, errStr, err := runCLI("attach", "att-sess", "web", "--no-deps"); err != nil {
		t.Fatalf("attach to stopped session with on_attach hooks failed: %v (stderr=%q)", err, errStr)
	}
	if !hookRan {
		t.Fatal("expected on_attach hook to execute on stopped session instead of being silently skipped")
	}
	if len(fakeDocker.startedSpecs) != startsBefore+1 {
		t.Fatalf("expected container to start to run on_attach hooks, starts=%d->%d", startsBefore, len(fakeDocker.startedSpecs))
	}
}

func TestPass2KillOnExitSerializationCancelLockAndRemoteCancellation(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)
	sessionDir := sessionDirForRecord(stateRoot, session)

	// 1. Explicit `--kill-on-exit` (without `--lease`) serializes via exec.lock AND
	// tears down the stateless container on NORMAL exit too (H5 / Carbon P1-3).
	entered := make(chan struct{})
	release := make(chan struct{})
	rt.mu.Lock()
	rt.execHook = func(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		close(entered)
		<-release
		return nil
	}
	rt.mu.Unlock()

	runExec := func(ctx context.Context, args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath, "exec", session.Name}, args...))
		return root.ExecuteContext(ctx)
	}

	removesBefore := len(rt.removed)
	done1 := make(chan error, 1)
	go func() {
		done1 <- runExec(context.Background(), "--kill-on-exit", "--", "bg-task")
	}()
	<-entered

	// Second concurrent `--kill-on-exit` fails immediately with ExitConflict (4).
	if contendErr := runExec(context.Background(), "--kill-on-exit", "--", "other"); contendErr == nil {
		close(release)
		t.Fatal("expected second concurrent --kill-on-exit to fail with exec.lock contention")
	} else if ExitCodeForError(contendErr) != ExitConflict {
		close(release)
		t.Fatalf("contention exit code = %d, want %d (%v)", ExitCodeForError(contendErr), ExitConflict, contendErr)
	}

	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("first --kill-on-exit failed: %v", err)
	}
	if len(rt.removed) != removesBefore+1 {
		t.Fatalf("expected explicit --kill-on-exit to remove container on normal exit, removed=%d->%d", removesBefore, len(rt.removed))
	}
	if hasExecActiveMarker(sessionDir) {
		t.Fatal("expected exec.active removed after explicit --kill-on-exit normal teardown")
	}

	// 2. Cancellation teardown MUST NOT resurrect a session that was archived concurrently (H6).
	cancelCtx, cancel := context.WithCancel(context.Background())
	rt.mu.Lock()
	rt.execHook = func(ctx context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		// Simulate session being archived while exec is running.
		store, openErr := openStateStore(stateRoot)
		if openErr != nil {
			return openErr
		}
		_ = store.archiveSession(context.Background(), session.ID, time.Now())
		_ = store.close()
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	rt.mu.Unlock()

	if err := runExec(cancelCtx, "--lease", "bot-1", "--", "sleep", "60"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled exec err = %v, want context.Canceled", err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	afterCancel, err := store.getSession(context.Background(), session.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if afterCancel.Status != sessionStatusArchived {
		t.Fatalf("exec cancellation resurrected archived session to %q, want %q", afterCancel.Status, sessionStatusArchived)
	}

	// Restore session so we can test remote `--cancel-on-stdin-eof` cancellation.
	store, err = openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.restoreSession(context.Background(), session.ID, "", time.Now())
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}

	// 3. Remote `work exec --host box --lease owner` cancels remote exec via stdin-EOF keepalive (Fable P1-3).
	remoteEntered := make(chan struct{})
	remoteCanceled := make(chan struct{})
	rt.mu.Lock()
	rt.execHook = func(ctx context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		close(remoteEntered)
		<-ctx.Done()
		close(remoteCanceled)
		return ctx.Err()
	}
	rt.mu.Unlock()

	localCtx, cancelLocal := context.WithCancel(context.Background())
	var out, errOut bytes.Buffer
	localApp := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		// Notice we pass context.Background() on the remote side to prove cancellation
		// travels purely through the stdin-EOF keepalive pipe (just like SSH)!
		remoteApp := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		remoteApp.stdin = stdin
		remoteApp.out = stdout
		remoteApp.errOut = stderr
		remoteRoot := remoteApp.buildRootCommand()
		remoteRoot.SetArgs(append([]string{"--config", configPath}, args...))
		return remoteRoot.ExecuteContext(context.Background())
	})
	remoteDone := make(chan error, 1)
	go func() {
		root := localApp.buildRootCommand()
		root.SetArgs([]string{"--config", configPath, "exec", session.Name, "--host", "remote-box", "--lease", "remote-bot", "--", "sleep", "60"})
		remoteDone <- root.ExecuteContext(localCtx)
	}()

	<-remoteEntered
	cancelLocal()
	select {
	case <-remoteCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for remote exec cancellation via stdin-EOF keepalive")
	}
	if remoteErr := <-remoteDone; remoteErr == nil {
		t.Fatal("expected cancelled remote exec to return non-nil error")
	}

	// 4. `runProcess` bounded drain on cancellation does not hang when a background child keeps stdout open.
	procCtx, cancelProc := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelProc()
	var procOut, procErrBuf bytes.Buffer
	start := time.Now()
	procErr := runProcess(procCtx, "/bin/sh", []string{"-c", "(sleep 5 &) && sleep 5"}, processOptions{
		Stdout: &procOut,
		Stderr: &procErrBuf,
	})
	elapsed := time.Since(start)
	if procErr == nil {
		t.Fatal("expected cancelled runProcess to return error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("runProcess hung for %v on cancelled child with open stdout FD", elapsed)
	}
}

func TestPass2RemoteStatusFDDoctorReadOnlySQLiteAndProgress(t *testing.T) {
	rt := newCtxAwareFakeRuntime()
	configPath, stateRoot, session := setupLeaseKillTestSession(t, rt)

	// 1. Missing command on `work exec --status-fd N` writes work_error (exit 2) to status-fd (M21).
	t.Run("exec missing command writes work_error to status-fd", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute([]string{"--config", configPath, "exec", session.Name, "--status-fd", strconv.Itoa(int(pw.Fd()))})
		_ = pw.Close()
		raw, err := io.ReadAll(pr)
		if err != nil {
			t.Fatal(err)
		}
		if code != ExitUsage {
			t.Fatalf("exit code = %d, want %d", code, ExitUsage)
		}
		var msg execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(raw), &msg); err != nil {
			t.Fatalf("decode status-fd %q: %v", string(raw), err)
		}
		if msg.Kind != "work_error" || msg.WorkExitCode != ExitUsage || msg.ErrorCode != ErrCodeInvalidArgument {
			t.Fatalf("status-fd msg = %+v, want work_error exit 2", msg)
		}
	})

	// 2. Authoritative status file preserves genuine command exit 255 even when sshControlCheck is false (H7).
	t.Run("remote status-fd authoritative on exit 255", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, _, _ io.Writer) error {
			// Locate --remote-status-file and write valid command exit 255 record.
			idx := slices.Index(args, "--remote-status-file")
			if idx >= 0 && idx+1 < len(args) {
				_ = writeExecStatusFile(args[idx+1], true, ExitError{Code: 255})
			}
			return ExitError{Code: 255, Err: errors.New("exit status 255")}
		})
		app.sshControlCheck = func(_ context.Context, _ string) bool { return false }

		code := app.execute([]string{"--config", configPath, "exec", session.Name, "--host", "remote-box", "--status-fd", strconv.Itoa(int(pw.Fd())), "--", "sh", "-c", "exit 255"})
		_ = pw.Close()
		raw, _ := io.ReadAll(pr)
		if code != 255 {
			t.Fatalf("exit code = %d, want 255 (status=%q stderr=%q)", code, string(raw), errOut.String())
		}
		var msg execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(raw), &msg); err != nil {
			t.Fatalf("decode status-fd %q: %v", string(raw), err)
		}
		if msg.Kind != "command" || msg.CommandExitCode == nil || *msg.CommandExitCode != 255 {
			t.Fatalf("status-fd msg = %+v, want kind=command exit=255", msg)
		}
	})

	// 3. Missing status file when remote runner returns nil MUST fail non-zero (never work_exit_code=0 / exit 0) (H7).
	t.Run("remote status-fd missing status file fails non-zero", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, _ io.Writer) error {
			return nil // Never wrote status file!
		})
		code := app.execute([]string{"--config", configPath, "exec", session.Name, "--host", "remote-box", "--status-fd", strconv.Itoa(int(pw.Fd())), "--", "true"})
		_ = pw.Close()
		raw, _ := io.ReadAll(pr)
		if code != ExitRuntimeUnavailable {
			t.Fatalf("exit code = %d, want %d (status=%q)", code, ExitRuntimeUnavailable, string(raw))
		}
		var msg execStatusMessage
		if err := json.Unmarshal(bytes.TrimSpace(raw), &msg); err != nil {
			t.Fatalf("decode status-fd %q: %v", string(raw), err)
		}
		if msg.Kind != "work_error" || msg.WorkExitCode != ExitRuntimeUnavailable {
			t.Fatalf("status-fd msg = %+v, want work_error exit 5", msg)
		}
	})

	// 4. `work doctor --host box --json` preserves valid diagnostic JSON on stdout when exiting non-zero (M18).
	t.Run("remote doctor json preserves stdout on non-zero exit", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, `{"status":"fail","checks":[],"failures":1,"warnings":0}`+"\n")
			return ExitError{Code: 1, Err: errors.New("doctor found 1 failure(s)")}
		})
		code := app.execute([]string{"--config", configPath, "doctor", "--host", "remote-box", "--json"})
		if code != 1 {
			t.Fatalf("doctor exit code = %d, want 1", code)
		}
		var report doctorReport
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &report); err != nil {
			t.Fatalf("expected valid doctor JSON preserved on stdout, got %q (%v)", out.String(), err)
		}
		if report.Status != doctorStatusFail || report.Failures != 1 {
			t.Fatalf("doctor report = %+v, want fail/1", report)
		}
	})

	// 5. `openStateStoreReadOnly` works on a 0500 read-only state root without writing -shm/-wal (M14).
	t.Run("read-only state store creates zero sidecar files in 0500 state root", func(t *testing.T) {
		roRoot := filepath.Join(t.TempDir(), "ro-state")
		rwStore, err := openStateStore(roRoot)
		if err != nil {
			t.Fatal(err)
		}
		if err := rwStore.close(); err != nil {
			t.Fatal(err)
		}
		// Remove any WAL/SHM left by rwStore and lock directory read-only (0500).
		_ = os.Remove(stateDBPath(roRoot) + "-shm")
		_ = os.Remove(stateDBPath(roRoot) + "-wal")
		parentRoot, err := os.OpenRoot(filepath.Dir(roRoot))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = parentRoot.Close() }()
		if err := parentRoot.Chmod(filepath.Base(roRoot), 0o500); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = parentRoot.Chmod(filepath.Base(roRoot), 0o700) }()

		roStore, ver, err := openStateStoreReadOnly(roRoot)
		if err != nil {
			t.Fatalf("openStateStoreReadOnly on 0500 dir failed: %v", err)
		}
		if ver != stateDBVersion {
			_ = roStore.close()
			t.Fatalf("version = %d, want %d", ver, stateDBVersion)
		}
		if _, err := roStore.listSessions(t.Context(), true); err != nil {
			_ = roStore.close()
			t.Fatalf("query on read-only snapshot store failed: %v", err)
		}
		if err := roStore.close(); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"-shm", "-wal"} {
			if _, statErr := os.Stat(stateDBPath(roRoot) + suffix); !os.IsNotExist(statErr) {
				t.Fatalf("unexpected sidecar file %s created in read-only state dir", suffix)
			}
		}
	})

	// 6. `work on --json --progress=json -- CMD` keeps stderr 100% valid NDJSON (M20).
	t.Run("work on --json --progress=json -- CMD keeps stderr valid NDJSON", func(t *testing.T) {
		repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "prog-cmd-repo"))
		fakeDocker := newFakeRuntime()
		fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, stdout, stderr io.Writer) error {
			if stdout != nil {
				_, _ = io.WriteString(stdout, "NOT JSON STDOUT\n")
			}
			if stderr != nil {
				_, _ = io.WriteString(stderr, "NOT JSON STDERR\n")
			}
			return nil
		}
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute([]string{"--config", configPath, "on", "prog-cmd-sess", "--workspace", repoDir, "--no-deps", "--json", "--progress=json", "--", "echo", "hi"})
		if code != ExitSuccess {
			t.Fatalf("work on --json --progress=json -- CMD exit code = %d, stderr=%q", code, errOut.String())
		}
		var created sessionJSONOutput
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &created); err != nil {
			t.Fatalf("stdout not valid JSON: %q (%v)", out.String(), err)
		}
		lines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
		if len(lines) == 0 {
			t.Fatal("expected NDJSON progress lines on stderr")
		}
		for _, line := range lines {
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("stderr corrupted with non-JSON line %q: %v", line, err)
			}
		}
		_ = stateRoot
	})
}

func TestPass2TypedExitCodes(t *testing.T) {
	// 1. validateSnapshotName returns ExitUsage (2).
	if _, err := validateSnapshotName("../bad", "snapshot name"); ExitCodeForError(err) != ExitUsage {
		t.Fatalf("validateSnapshotName exit code = %d, want %d (%v)", ExitCodeForError(err), ExitUsage, err)
	}

	// 2. selectReposForDiff returns ExitUsage (2).
	if _, err := selectReposForDiff(nil, []string{"missing-repo"}); ExitCodeForError(err) != ExitUsage {
		t.Fatalf("selectReposForDiff exit code = %d, want %d (%v)", ExitCodeForError(err), ExitUsage, err)
	}

	// 3. validateFetchBranchName returns ExitUsage (2).
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "branch-repo"))
	if err := validateFetchBranchName(t.Context(), repoDir, "bad..branch"); ExitCodeForError(err) != ExitUsage {
		t.Fatalf("validateFetchBranchName exit code = %d, want %d (%v)", ExitCodeForError(err), ExitUsage, err)
	}

	// 4. `work trust PATH --list` returns ExitUsage (2).
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, nil, nil)
	if code := app.execute([]string{"trust", repoDir, "--list"}); code != ExitUsage {
		t.Fatalf("work trust PATH --list exit code = %d, want %d", code, ExitUsage)
	}

	// 5. Invalid `--runtime` flag on doctor / init returns ExitUsage (2).
	if code := app.execute([]string{"doctor", "--runtime", "bogus"}); code != ExitUsage {
		t.Fatalf("work doctor --runtime bogus exit code = %d, want %d", code, ExitUsage)
	}
	if code := app.execute([]string{"init", "--runtime", "bogus"}); code != ExitUsage {
		t.Fatalf("work init --runtime bogus exit code = %d, want %d", code, ExitUsage)
	}

	// 6. archivedSessionError returns ExitPolicyRefused (7).
	if code := ExitCodeForError(archivedSessionError(sessionRecord{ID: "s1", Name: "s1"})); code != ExitPolicyRefused {
		t.Fatalf("archivedSessionError exit code = %d, want %d", code, ExitPolicyRefused)
	}

	// 7. StartContainer failure returns ExitRuntimeUnavailable (5) even if wrapped error had exit 125.
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	fakeDocker := newFakeRuntime()
	runExecCode := func(args ...string) int {
		var o, e bytes.Buffer
		a := newTestAppWithFakes(&o, &e, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		return a.execute(append([]string{"--config", configPath}, args...))
	}
	if code := runExecCode("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed with code %d", code)
	}
	fakeDocker.startErr = ExitError{Code: 125, Err: errors.New("docker run failed")}
	if code := runExecCode("on", "fail-start", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitRuntimeUnavailable {
		t.Fatalf("StartContainer error exit code = %d, want %d (must not leak exit 125)", code, ExitRuntimeUnavailable)
	}
	fakeDocker.startErr = nil

	// 8. `work fetch` into a host branch currently checked out returns ExitConflict (4), not raw git exit 128!
	var onBuf, onErr bytes.Buffer
	onApp := newTestAppWithFakes(&onBuf, &onErr, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
	if code := onApp.execute([]string{"--config", configPath, "on", "fetch-conflict", "--workspace", repoDir, "--no-deps", "--detach", "--json"}); code != ExitSuccess {
		t.Fatalf("on fetch-conflict failed: %s", onErr.String())
	}
	var created sessionJSONOutput
	if err := json.Unmarshal(onBuf.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	// Make a commit inside session workspace so bundle is non-empty, then fetch into currently checked-out host branch.
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "new.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(t.Context(), created.WorkspacePath, "add", "new.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(t.Context(), created.WorkspacePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "session commit"); err != nil {
		t.Fatal(err)
	}
	hostBranch, err := runGit(t.Context(), repoDir, "branch", "--show-current")
	if err != nil {
		t.Fatal(err)
	}
	if code := runExecCode("fetch", "fetch-conflict", "--branch", hostBranch); code != ExitConflict {
		t.Fatalf("fetch into checked-out host branch exit code = %d, want %d (must not leak git exit 128)", code, ExitConflict)
	}
}
