package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncTestRuntime struct {
	mu          sync.Mutex
	inner       *fakeRuntime
	execHandler func(spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error
}

func newSyncTestRuntime() *syncTestRuntime {
	return &syncTestRuntime{inner: newFakeRuntime()}
}

func (s *syncTestRuntime) Name() string   { return s.inner.Name() }
func (s *syncTestRuntime) Binary() string { return s.inner.Binary() }

func (s *syncTestRuntime) Available(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.Available(ctx)
}

func (s *syncTestRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.ImageExists(ctx, image)
}

func (s *syncTestRuntime) ImageID(ctx context.Context, image string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.ImageID(ctx, image)
}

func (s *syncTestRuntime) ContainerImageID(ctx context.Context, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.ContainerImageID(ctx, name)
}

func (s *syncTestRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out, errOut io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.BuildImage(ctx, opts, out, errOut)
}

func (s *syncTestRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.StartContainer(ctx, spec)
}

func (s *syncTestRuntime) StopContainer(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.StopContainer(ctx, name)
}

func (s *syncTestRuntime) EnsureStarted(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.EnsureStarted(ctx, name)
}

func (s *syncTestRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.InspectState(ctx, name)
}

func (s *syncTestRuntime) InspectPorts(ctx context.Context, name string) ([]publishedPort, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.InspectPorts(ctx, name)
}

func (s *syncTestRuntime) HasMount(ctx context.Context, name string, targetPath string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.HasMount(ctx, name, targetPath)
}

func (s *syncTestRuntime) Exec(_ context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error {
	s.mu.Lock()
	s.inner.execSpecs = append(s.inner.execSpecs, spec)
	handler := s.execHandler
	s.mu.Unlock()
	if handler != nil {
		return handler(spec, stdin, stdout, stderr)
	}
	return nil
}

func (s *syncTestRuntime) Remove(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.Remove(ctx, name)
}

func (s *syncTestRuntime) snapshotSpecs() (started []containerStartSpec, execs []containerExecSpec, removed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.inner.startedSpecs), slices.Clone(s.inner.execSpecs), slices.Clone(s.inner.removed)
}

func runWorkAttachHelper(ctx context.Context, helperPath string, controlDir string, extraArgs ...string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	env := append(os.Environ(),
		controlDirEnvName+"="+controlDir,
		"WORK_ATTACH_TIMEOUT=10",
	)
	err := runProcess(ctx, helperPath, extraArgs, processOptions{
		Env:    env,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

const controlTestWaitTimeout = 3 * time.Second

func waitForControlResponse(t *testing.T, respPath string) controlResponse {
	t.Helper()
	deadline := time.Now().Add(controlTestWaitTimeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Clean(respPath))
		if err == nil {
			var resp controlResponse
			if unmarshalErr := json.Unmarshal(data, &resp); unmarshalErr != nil {
				t.Fatalf("decode response %s: %v\nraw=%s", respPath, unmarshalErr, string(data))
			}
			return resp
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read response %s: %v", respPath, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for control response %s", respPath)
	return controlResponse{}
}

func waitForPathRemoved(t *testing.T, targetPath string) {
	t.Helper()
	deadline := time.Now().Add(controlTestWaitTimeout)
	for time.Now().Before(deadline) {
		_, err := os.Lstat(targetPath)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to be removed", targetPath)
}

func createWorkspaceSessionForControlTest(
	t *testing.T,
	rt containerRuntime,
	repoNames []string,
	extraOnArgs ...string,
) (configPath string, stateRoot string, wsRoot string, session sessionRecord, startSpec containerStartSpec) {
	t.Helper()
	configPath, stateRoot, _ = initTestConfigAndFakeRuntime(t)

	wsRoot = filepath.Join(t.TempDir(), "ws")
	for _, name := range repoNames {
		initTestGitRepoAt(t, filepath.Join(wsRoot, name))
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	cmd := app.buildRootCommand()
	args := []string{
		"--config", configPath,
		"on", "ctrl-session",
		"--workspace", wsRoot,
		"--repos", repoNames[0],
		"--no-deps",
		"--detach",
		"--json",
	}
	args = append(args, extraOnArgs...)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut.String())
	}

	var created sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode work on json: %v\nout=%s", err, out.String())
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	session, err = store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}

	switch typed := rt.(type) {
	case *fakeRuntime:
		if len(typed.startedSpecs) == 0 {
			t.Fatal("expected started container spec")
		}
		startSpec = typed.startedSpecs[0]
	case *syncTestRuntime:
		started, _, _ := typed.snapshotSpecs()
		if len(started) == 0 {
			t.Fatal("expected started container spec")
		}
		startSpec = started[0]
	}
	return configPath, stateRoot, wsRoot, session, startSpec
}

func TestControlSpoolEndToEndHelperAttach(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, _, session, spec := createWorkspaceSessionForControlTest(
		t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	)

	// Verify RW /run/work-control mount, host 0700 permissions, env var, and helper script.
	ctrlMount, ok := findMountByTarget(spec.Mounts, containerControlMountDir)
	if !ok {
		t.Fatalf("missing %s mount in %+v", containerControlMountDir, spec.Mounts)
	}
	if ctrlMount.ReadOnly {
		t.Fatalf("expected %s mount to be read-write", containerControlMountDir)
	}
	assertPrivatePath(t, ctrlMount.Source, true, 0o700)
	assertPrivatePath(t, filepath.Join(ctrlMount.Source, controlRequestsDirName), true, 0o700)
	assertPrivatePath(t, filepath.Join(ctrlMount.Source, controlResponsesDirName), true, 0o700)

	wantEnv := controlDirEnvName + "=" + containerControlMountDir
	if !slices.Contains(spec.Env, wantEnv) {
		t.Fatalf("expected env %q in %v", wantEnv, spec.Env)
	}

	manifestMount, ok := findMountByTarget(spec.Mounts, containerManifestMountDir)
	if !ok {
		t.Fatalf("missing %s mount", containerManifestMountDir)
	}
	helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)
	helperInfo, err := os.Stat(helperPath)
	if err != nil {
		t.Fatalf("stat helper %s: %v", helperPath, err)
	}
	if perm := helperInfo.Mode().Perm(); perm != 0o755 {
		t.Fatalf("helper perm = %04o, want 0755", perm)
	}

	manifestPath := filepath.Join(manifestMount.Source, sessionManifestFileName)
	initialManifest := readManifestFromFile(t, manifestPath)
	if initialManifest.ControlAttachHelper != containerControlAttachHelperPath {
		t.Fatalf("control_attach_helper = %q, want %q", initialManifest.ControlAttachHelper, containerControlAttachHelperPath)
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

	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
	watcher, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
	if err != nil {
		t.Fatalf("startControlSpoolWatcher failed: %v", err)
	}
	defer watcher.Stop()

	// 1. Run actual POSIX helper script to attach beta and gamma.
	stdout, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "beta", "gamma")
	if err != nil {
		t.Fatalf("work-attach beta gamma failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var resp controlResponse
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		t.Fatalf("decode helper stdout: %v\nstdout=%s", err, stdout)
	}
	if !resp.OK {
		t.Fatalf("expected ok=true, got %+v", resp)
	}
	if !slices.Equal(resp.Attached, []string{"beta", "gamma"}) {
		t.Fatalf("attached = %v, want [beta gamma]", resp.Attached)
	}
	if len(resp.AlreadyAttached) != 0 {
		t.Fatalf("already_attached = %v, want empty", resp.AlreadyAttached)
	}

	// Verify worktree materialization on disk.
	for _, name := range []string{"beta", "gamma"} {
		wtPath := filepath.Join(session.RepoPath, name)
		if !isGitRepoDir(wtPath) {
			t.Fatalf("expected materialized git worktree at %s", wtPath)
		}
		if _, statErr := os.Stat(filepath.Join(wtPath, "README.md")); statErr != nil {
			t.Fatalf("expected README.md inside %s: %v", wtPath, statErr)
		}
	}

	// Verify SQLite persistence.
	reloaded, err := store.getSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotRepos := make([]string, 0, len(reloaded.AttachedRepos))
	for _, r := range reloaded.AttachedRepos {
		gotRepos = append(gotRepos, r.Name)
	}
	if !slices.Equal(gotRepos, []string{"alpha", "beta", "gamma"}) {
		t.Fatalf("SQLite attached_repos = %v, want [alpha beta gamma]", gotRepos)
	}

	// Verify /run/work/session.json was refreshed atomically.
	refreshedManifest := readManifestFromFile(t, manifestPath)
	if len(refreshedManifest.AttachedRepos) != 3 ||
		refreshedManifest.AttachedRepos[1].Name != "beta" ||
		refreshedManifest.AttachedRepos[2].Name != "gamma" {
		t.Fatalf("manifest attached_repos = %+v", refreshedManifest.AttachedRepos)
	}
	if refreshedManifest.AttachedRepos[1].ContainerPath != path.Join(session.ContainerProjectPath, "beta") {
		t.Fatalf("beta container_path = %q", refreshedManifest.AttachedRepos[1].ContainerPath)
	}
	if !slices.Equal(refreshedManifest.AvailableRepos, []string{"delta", "epsilon"}) {
		t.Fatalf("manifest available_repos = %v, want [delta epsilon]", refreshedManifest.AvailableRepos)
	}

	// Verify control-spool attach appended repo.attached events with via="control_spool".
	spoolEvents, err := store.listEvents(context.Background(), session.ID, 0, 0)
	if err != nil {
		t.Fatalf("listEvents after control-spool attach: %v", err)
	}
	var attachedViaSpool []string
	for _, ev := range spoolEvents {
		if ev.Type == eventRepoAttached && ev.Payload["via"] == "control_spool" {
			if repoName, ok := ev.Payload["repo"].(string); ok {
				attachedViaSpool = append(attachedViaSpool, repoName)
			}
		}
	}
	if !slices.Equal(attachedViaSpool, []string{"beta", "gamma"}) {
		t.Fatalf("control_spool repo.attached events = %v, want [beta gamma] (all events: %+v)", attachedViaSpool, spoolEvents)
	}

	// 2. Mixed already-attached + new repo attach.
	stdout, stderr, err = runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "alpha", "delta")
	if err != nil {
		t.Fatalf("work-attach alpha delta failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	resp = controlResponse{}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		t.Fatalf("decode helper stdout: %v\nstdout=%s", err, stdout)
	}
	if !resp.OK || !slices.Equal(resp.Attached, []string{"delta"}) || !slices.Equal(resp.AlreadyAttached, []string{"alpha"}) {
		t.Fatalf("mixed attach response = %+v", resp)
	}

	// 3. All already-attached repos.
	stdout, stderr, err = runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "alpha")
	if err != nil {
		t.Fatalf("work-attach alpha failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	resp = controlResponse{}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		t.Fatalf("decode helper stdout: %v\nstdout=%s", err, stdout)
	}
	if !resp.OK || len(resp.Attached) != 0 || !slices.Equal(resp.AlreadyAttached, []string{"alpha"}) {
		t.Fatalf("idempotent attach response = %+v", resp)
	}

	// Zero container restarts occurred, and spool directories are clean.
	started, _, removed := rt.snapshotSpecs()
	if len(started) != 1 || len(removed) != 0 {
		t.Fatalf("expected zero container restarts; started=%d removed=%d", len(started), len(removed))
	}
	reqEntries, err := os.ReadDir(filepath.Join(ctrlMount.Source, controlRequestsDirName))
	if err != nil {
		t.Fatal(err)
	}
	respEntries, err := os.ReadDir(filepath.Join(ctrlMount.Source, controlResponsesDirName))
	if err != nil {
		t.Fatal(err)
	}
	if len(reqEntries) != 0 || len(respEntries) != 0 {
		t.Fatalf("expected clean spool dirs; requests=%d responses=%d", len(reqEntries), len(respEntries))
	}
}

func TestControlSpoolWiredIntoOnResumeAndExec(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, _ := initTestConfigAndFakeRuntime(t)

	wsRoot := filepath.Join(t.TempDir(), "ws-wired")
	for _, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, name))
	}

	// Simulate in-container agent running /run/work/work-attach <repo> whenever
	// container command is ["attach-in-container", "<repo>"].
	rt.execHandler = func(spec containerExecSpec, _ io.Reader, stdout, stderr io.Writer) error {
		if len(spec.Command) != 2 || spec.Command[0] != "attach-in-container" {
			return nil
		}
		started, _, _ := rt.snapshotSpecs()
		ctrlMount, ok := findMountByTarget(started[0].Mounts, containerControlMountDir)
		if !ok {
			return errors.New("missing control mount")
		}
		manifestMount, ok := findMountByTarget(started[0].Mounts, containerManifestMountDir)
		if !ok {
			return errors.New("missing manifest mount")
		}
		helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)
		outStr, errStr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, spec.Command[1])
		if stdout != nil && outStr != "" {
			_, _ = io.WriteString(stdout, outStr+"\n")
		}
		if stderr != nil && errStr != "" {
			_, _ = io.WriteString(stderr, errStr+"\n")
		}
		return err
	}

	// 1. `work on --json -- attach-in-container beta`
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"on", "wired-session",
		"--workspace", wsRoot,
		"--repos", "alpha",
		"--no-deps",
		"--json",
		"--", "attach-in-container", "beta",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work on --json -- attach failed: %v\nstderr=%s", err, errOut.String())
	}
	var onJSON sessionJSONOutput
	if err := json.Unmarshal(out.Bytes(), &onJSON); err != nil {
		t.Fatalf("decode work on json: %v\nout=%s", err, out.String())
	}
	if !slices.Equal(onJSON.AttachedRepos, []string{"alpha", "beta"}) {
		t.Fatalf("work on json attached_repos = %v, want [alpha beta]", onJSON.AttachedRepos)
	}

	// 2. `work exec wired-session -- attach-in-container gamma`
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"exec", "wired-session",
		"--", "attach-in-container", "gamma",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work exec attach failed: %v\nstderr=%s", err, errOut.String())
	}

	// 3. `work resume wired-session -- attach-in-container delta`
	out.Reset()
	errOut.Reset()
	cmd = app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"resume", "wired-session",
		"--", "attach-in-container", "delta",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("work resume attach failed: %v\nstderr=%s", err, errOut.String())
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	finalSession, err := store.getSession(context.Background(), onJSON.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotRepos := make([]string, 0, len(finalSession.AttachedRepos))
	for _, r := range finalSession.AttachedRepos {
		gotRepos = append(gotRepos, r.Name)
	}
	if !slices.Equal(gotRepos, []string{"alpha", "beta", "gamma", "delta"}) {
		t.Fatalf("final attached_repos = %v, want [alpha beta gamma delta]", gotRepos)
	}
}

func TestControlSpoolMissingGitMountRefusesWithoutRestartAndPrivateSucceeds(t *testing.T) {
	t.Run("worktree mode refuses unmounted git dir without restarting container", func(t *testing.T) {
		rt := newSyncTestRuntime()
		configPath, stateRoot, wsRoot, session, spec := createWorkspaceSessionForControlTest(
			t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
		)

		// Add a brand-new repo on the host AFTER the container started so its .git dir
		// was NOT pre-mounted in the running container.
		initTestGitRepoAt(t, filepath.Join(wsRoot, "late-repo"))

		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()

		app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		watcher, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
		if err != nil {
			t.Fatal(err)
		}
		defer watcher.Stop()

		ctrlMount, _ := findMountByTarget(spec.Mounts, containerControlMountDir)
		manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
		helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

		_, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "late-repo")
		if err == nil {
			t.Fatalf("expected error for unmounted .git dir, got success")
		}
		var resp controlResponse
		if unmarshalErr := json.Unmarshal([]byte(stderr), &resp); unmarshalErr != nil {
			t.Fatalf("decode error stderr: %v\nstderr=%s", unmarshalErr, stderr)
		}
		if resp.OK || !strings.Contains(resp.Error, "is not mounted") {
			t.Fatalf("unexpected error response: %+v", resp)
		}

		// Container must NOT be restarted and no partial worktree left behind.
		started, _, removed := rt.snapshotSpecs()
		if len(started) != 1 || len(removed) != 0 {
			t.Fatalf("container was restarted; started=%d removed=%d", len(started), len(removed))
		}
		if _, statErr := os.Stat(filepath.Join(session.RepoPath, "late-repo")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no worktree directory for refused late-repo, err=%v", statErr)
		}
	})

	t.Run("private isolation mode attaches newly added repo with zero restart", func(t *testing.T) {
		rt := newSyncTestRuntime()
		configPath, stateRoot, wsRoot, session, spec := createWorkspaceSessionForControlTest(
			t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"}, "--isolation", isolationPrivate,
		)

		initTestGitRepoAt(t, filepath.Join(wsRoot, "late-private-repo"))

		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()

		app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
		watcher, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
		if err != nil {
			t.Fatal(err)
		}
		defer watcher.Stop()

		ctrlMount, _ := findMountByTarget(spec.Mounts, containerControlMountDir)
		manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
		helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

		stdout, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "late-private-repo")
		if err != nil {
			t.Fatalf("private attach failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
		}
		var resp controlResponse
		if unmarshalErr := json.Unmarshal([]byte(stdout), &resp); unmarshalErr != nil {
			t.Fatalf("decode stdout: %v\nstdout=%s", unmarshalErr, stdout)
		}
		if !resp.OK || !slices.Equal(resp.Attached, []string{"late-private-repo"}) {
			t.Fatalf("unexpected response: %+v", resp)
		}
		started, _, removed := rt.snapshotSpecs()
		if len(started) != 1 || len(removed) != 0 {
			t.Fatalf("expected zero container restart in private mode; started=%d removed=%d", len(started), len(removed))
		}
		// Verify CoW-cloned .git directory (not a linked worktree .git file).
		gitInfo, statErr := os.Stat(filepath.Join(session.RepoPath, "late-private-repo", ".git"))
		if statErr != nil || !gitInfo.IsDir() {
			t.Fatalf("expected private .git directory, err=%v info=%v", statErr, gitInfo)
		}
	})
}

func TestControlSpoolOnAttachHooksRespectWorkTrust(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, wsRoot, session, spec := createWorkspaceSessionForControlTest(
		t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	)

	// Write on_attach hooks into beta (untrusted) and gamma (will be trusted).
	betaWorkTOML := filepath.Join(wsRoot, "beta", "work.toml")
	if err := os.WriteFile(betaWorkTOML, []byte("[hooks]\non_attach = [\"echo hook-beta\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gammaDir := filepath.Join(wsRoot, "gamma")
	gammaWorkTOML := filepath.Join(gammaDir, "work.toml")
	if err := os.WriteFile(gammaWorkTOML, []byte("[hooks]\non_attach = [\"echo hook-gamma\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Trust gamma via `work trust`, leave beta untrusted.
	var trustOut, trustErr bytes.Buffer
	trustApp := newTestAppWithFakes(&trustOut, &trustErr, map[string]containerRuntime{runtimeDocker: rt}, nil)
	trustCmd := trustApp.buildRootCommand()
	trustCmd.SetArgs([]string{"--config", configPath, "trust", gammaDir})
	if err := trustCmd.Execute(); err != nil {
		t.Fatalf("work trust gamma failed: %v\nstderr=%s", err, trustErr.String())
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

	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
	watcher, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Stop()

	ctrlMount, _ := findMountByTarget(spec.Mounts, containerControlMountDir)
	manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
	helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

	// Untrusted beta: must fail with a trust error and must NOT execute hook-beta.
	_, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "beta")
	if err == nil {
		t.Fatal("expected error when attaching repo with untrusted on_attach hook")
	}
	var errResp controlResponse
	if unmarshalErr := json.Unmarshal([]byte(stderr), &errResp); unmarshalErr != nil {
		t.Fatalf("decode stderr: %v\nstderr=%s", unmarshalErr, stderr)
	}
	if errResp.OK || !strings.Contains(errResp.Error, "work trust") {
		t.Fatalf("expected work trust error, got %+v", errResp)
	}
	_, execsBefore, _ := rt.snapshotSpecs()
	if len(execsBefore) != 0 {
		t.Fatalf("untrusted hook must not execute, got execs=%+v", execsBefore)
	}

	// Trusted gamma: must succeed and execute hook-gamma inside gamma container workdir.
	stdout, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "gamma")
	if err != nil {
		t.Fatalf("trusted attach gamma failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var okResp controlResponse
	if unmarshalErr := json.Unmarshal([]byte(stdout), &okResp); unmarshalErr != nil {
		t.Fatalf("decode stdout: %v\nstdout=%s", unmarshalErr, stdout)
	}
	if !okResp.OK || !slices.Equal(okResp.Attached, []string{"gamma"}) {
		t.Fatalf("unexpected trusted response: %+v", okResp)
	}
	_, execsAfter, _ := rt.snapshotSpecs()
	if len(execsAfter) != 1 {
		t.Fatalf("expected 1 on_attach hook exec, got %d (%+v)", len(execsAfter), execsAfter)
	}
	if execsAfter[0].Workdir != path.Join(session.ContainerProjectPath, "gamma") ||
		!slices.Contains(execsAfter[0].Command, "echo hook-gamma") {
		t.Fatalf("unexpected hook exec spec: %+v", execsAfter[0])
	}
}

func TestControlSpoolSecurityRejections(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, _, session, spec := createWorkspaceSessionForControlTest(
		t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	)

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
	watcher, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Stop()

	ctrlMount, _ := findMountByTarget(spec.Mounts, containerControlMountDir)
	manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
	reqDir := filepath.Join(ctrlMount.Source, controlRequestsDirName)
	respDir := filepath.Join(ctrlMount.Source, controlResponsesDirName)
	helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

	writeRawReq := func(t *testing.T, filename string, body []byte) {
		t.Helper()
		tmp := filepath.Join(reqDir, "."+filename+".tmp")
		dst := filepath.Join(reqDir, filename)
		if err := os.WriteFile(tmp, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("unknown actions rejected", func(t *testing.T) {
		for _, action := range []string{"exec", "rm", ""} {
			id := "bad-action-" + action
			if action == "" {
				id = "bad-action-empty"
			}
			body, marshalErr := json.Marshal(controlRequest{ID: id, Action: action, Repos: []string{"beta"}})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			writeRawReq(t, id+".json", body)
			resp := waitForControlResponse(t, filepath.Join(respDir, id+".json"))
			if resp.OK || !strings.Contains(resp.Error, "unsupported control action") {
				t.Fatalf("action %q response = %+v, want unsupported control action error", action, resp)
			}
			waitForPathRemoved(t, filepath.Join(reqDir, id+".json"))
			_ = os.Remove(filepath.Join(respDir, id+".json"))
		}
	})

	t.Run("path traversal and invalid repos rejected", func(t *testing.T) {
		badRepos := []string{"../etc", "/etc/passwd", ".", "beta,gamma"}
		for i, bad := range badRepos {
			id := "bad-repo-" + string(rune('a'+i))
			body, marshalErr := json.Marshal(controlRequest{ID: id, Action: controlActionAttach, Repos: []string{bad}})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			writeRawReq(t, id+".json", body)
			resp := waitForControlResponse(t, filepath.Join(respDir, id+".json"))
			if resp.OK || !strings.Contains(resp.Error, "invalid child repository path") {
				t.Fatalf("bad repo %q response = %+v, want invalid child repository path error", bad, resp)
			}
			waitForPathRemoved(t, filepath.Join(reqDir, id+".json"))
			_ = os.Remove(filepath.Join(respDir, id+".json"))
		}
	})

	t.Run("symlink request file rejected and target untouched", func(t *testing.T) {
		outsideTarget := filepath.Join(t.TempDir(), "host-target.json")
		outsidePayload := `{"id":"sym-req","action":"attach","repos":["beta"]}`
		if err := os.WriteFile(outsideTarget, []byte(outsidePayload), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(reqDir, "sym-req.json")
		if err := os.Symlink(outsideTarget, linkPath); err != nil {
			t.Fatal(err)
		}
		resp := waitForControlResponse(t, filepath.Join(respDir, "sym-req.json"))
		if resp.OK || !strings.Contains(resp.Error, "symlink") {
			t.Fatalf("symlink response = %+v, want symlink error", resp)
		}
		waitForPathRemoved(t, linkPath)
		gotTarget, err := os.ReadFile(filepath.Clean(outsideTarget))
		if err != nil || string(gotTarget) != outsidePayload {
			t.Fatalf("outside symlink target was modified or removed: err=%v data=%q", err, string(gotTarget))
		}
		_ = os.Remove(filepath.Join(respDir, "sym-req.json"))
	})

	t.Run("oversized request file rejected", func(t *testing.T) {
		id := "oversized-req"
		huge := bytes.Repeat([]byte("A"), maxControlRequestBytes+128)
		writeRawReq(t, id+".json", huge)
		resp := waitForControlResponse(t, filepath.Join(respDir, id+".json"))
		if resp.OK || !strings.Contains(resp.Error, "exceeds maximum size") {
			t.Fatalf("oversized response = %+v, want size error", resp)
		}
		waitForPathRemoved(t, filepath.Join(reqDir, id+".json"))
		_ = os.Remove(filepath.Join(respDir, id+".json"))
	})

	t.Run("invalid and mismatched request IDs rejected", func(t *testing.T) {
		// Invalid JSON ID with valid filename ID.
		body, _ := json.Marshal(controlRequest{ID: "../escape", Action: controlActionAttach, Repos: []string{"beta"}})
		writeRawReq(t, "valid-file-id.json", body)
		resp := waitForControlResponse(t, filepath.Join(respDir, "valid-file-id.json"))
		if resp.OK || !strings.Contains(resp.Error, "invalid control request id") {
			t.Fatalf("invalid json id response = %+v", resp)
		}
		waitForPathRemoved(t, filepath.Join(reqDir, "valid-file-id.json"))
		_ = os.Remove(filepath.Join(respDir, "valid-file-id.json"))

		// Mismatched valid JSON ID vs filename ID.
		body, _ = json.Marshal(controlRequest{ID: "other-id", Action: controlActionAttach, Repos: []string{"beta"}})
		writeRawReq(t, "file-id.json", body)
		resp = waitForControlResponse(t, filepath.Join(respDir, "file-id.json"))
		if resp.OK || !strings.Contains(resp.Error, "does not match filename") {
			t.Fatalf("mismatched id response = %+v", resp)
		}
		waitForPathRemoved(t, filepath.Join(reqDir, "file-id.json"))
		_ = os.Remove(filepath.Join(respDir, "file-id.json"))

		// Invalid filename ID: removed without writing any response file.
		badFile := filepath.Join(reqDir, "bad$id.json")
		if err := os.WriteFile(badFile, []byte(`{"id":"bad$id","action":"attach","repos":["beta"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForPathRemoved(t, badFile)
		if _, err := os.Lstat(filepath.Join(respDir, "bad$id.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no response file for invalid filename id, err=%v", err)
		}
	})

	t.Run("helper script rejects invalid args before writing requests", func(t *testing.T) {
		badInvocations := [][]string{
			{},
			{"../etc"},
			{"/etc/passwd"},
			{"-rf"},
			{"foo;id"},
			{`foo"bar`},
			{"foo bar"},
			{"a//b"},
		}
		for _, args := range badInvocations {
			_, _, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, args...)
			if err == nil {
				t.Fatalf("expected helper to reject args %q", args)
			}
		}
		entries, err := os.ReadDir(reqDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("helper wrote unexpected files for invalid args: %v", entries)
		}
	})

	t.Run("symlinked responses directory is never followed", func(t *testing.T) {
		watcher.Stop()

		victimDir := t.TempDir()
		if err := os.RemoveAll(respDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victimDir, respDir); err != nil {
			t.Fatal(err)
		}

		// Ensure ensureControlSubdirSafe rejects the symlinked responses dir.
		if err := ensureControlSubdirSafe(ctrlMount.Source, respDir, controlResponsesDirName); !errors.Is(err, errControlUnsafeSubdir) {
			t.Fatalf("ensureControlSubdirSafe = %v, want %v", err, errControlUnsafeSubdir)
		}

		// Direct writeControlResponseBytes must not write into victimDir.
		watcher.writeControlErrorIfValidID("probe-id", "should not write")
		victimEntries, err := os.ReadDir(victimDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(victimEntries) != 0 {
			t.Fatalf("watcher wrote through symlinked responses dir: %v", victimEntries)
		}
	})
}

func TestControlSpoolDisabledForReadOnlyWorkspaceAndSingleRepo(t *testing.T) {
	t.Run("review profile read_only_workspace disables control mount and helper", func(t *testing.T) {
		rt := newSyncTestRuntime()
		configPath, stateRoot, _, session, spec := createWorkspaceSessionForControlTest(
			t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"}, "--profile", profileReview,
		)

		if _, ok := findMountByTarget(spec.Mounts, containerControlMountDir); ok {
			t.Fatalf("read_only_workspace session must not mount %s", containerControlMountDir)
		}
		for _, envEntry := range spec.Env {
			if strings.HasPrefix(envEntry, controlDirEnvName+"=") {
				t.Fatalf("read_only_workspace session must not export %s: %s", controlDirEnvName, envEntry)
			}
		}

		manifestMount, ok := findMountByTarget(spec.Mounts, containerManifestMountDir)
		if !ok {
			t.Fatal("missing manifest mount")
		}
		m := readManifestFromFile(t, filepath.Join(manifestMount.Source, sessionManifestFileName))
		if m.ControlAttachHelper != "" {
			t.Fatalf("read_only_workspace manifest control_attach_helper = %q, want empty", m.ControlAttachHelper)
		}
		if _, err := os.Stat(filepath.Join(manifestMount.Source, controlAttachHelperFileName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read_only_workspace must not create work-attach helper, err=%v", err)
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

		if _, err := startControlSpoolWatcher(context.Background(), nil, cfg, store, rt, session); err == nil {
			t.Fatal("expected startControlSpoolWatcher to refuse read_only_workspace session")
		}
	})

	t.Run("single-repo session disables control mount and helper", func(t *testing.T) {
		configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
		repoDir := filepath.Join(t.TempDir(), "single-repo")
		initTestGitRepoAt(t, repoDir)

		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		cmd := app.buildRootCommand()
		cmd.SetArgs([]string{
			"--config", configPath,
			"on", "single-ctrl",
			"--workspace", repoDir,
			"--no-deps",
			"--detach",
			"--json",
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("work on single-repo failed: %v\nstderr=%s", err, errOut.String())
		}

		spec := rt.startedSpecs[0]
		if _, ok := findMountByTarget(spec.Mounts, containerControlMountDir); ok {
			t.Fatalf("single-repo session must not mount %s", containerControlMountDir)
		}
		for _, envEntry := range spec.Env {
			if strings.HasPrefix(envEntry, controlDirEnvName+"=") {
				t.Fatalf("single-repo session must not export %s: %s", controlDirEnvName, envEntry)
			}
		}

		manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
		if _, err := os.Stat(filepath.Join(manifestMount.Source, controlAttachHelperFileName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("single-repo session must not create work-attach helper, err=%v", err)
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
		var created sessionJSONOutput
		if err := json.Unmarshal(out.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		session, err := store.getSession(context.Background(), created.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session); err == nil {
			t.Fatal("expected startControlSpoolWatcher to refuse single-repo session")
		}
	})
}

func TestControlSpoolRaceFreeShutdownAndConcurrentWatchers(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, _, session, spec := createWorkspaceSessionForControlTest(
		t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	)

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start two concurrent watchers on the same session (simulating `work on` + `work exec`).
	w1, err := startControlSpoolWatcher(ctx, app, cfg, store, rt, session)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := startControlSpoolWatcher(ctx, app, cfg, store, rt, session)
	if err != nil {
		t.Fatal(err)
	}

	ctrlMount, _ := findMountByTarget(spec.Mounts, containerControlMountDir)
	manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
	helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

	// Issue two concurrent attach requests from separate helper processes.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, repo := range []string{"beta", "gamma"} {
		wg.Add(1)
		go func(targetRepo string) {
			defer wg.Done()
			_, stderr, runErr := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, targetRepo)
			if runErr != nil {
				errs <- errors.New(targetRepo + ": " + runErr.Error() + " stderr=" + stderr)
			}
		}(repo)
	}
	wg.Wait()
	close(errs)
	for runErr := range errs {
		t.Fatalf("concurrent attach failed: %v", runErr)
	}

	// Verify concurrent Stop() and context cancellation are completely race-free.
	var stopWG sync.WaitGroup
	stopWG.Add(3)
	go func() { defer stopWG.Done(); w1.Stop() }()
	go func() { defer stopWG.Done(); w1.Stop() }()
	go func() { defer stopWG.Done(); cancel(); w2.Stop() }()
	stopWG.Wait()

	reloaded, err := store.getSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotRepos := make([]string, 0, len(reloaded.AttachedRepos))
	for _, r := range reloaded.AttachedRepos {
		gotRepos = append(gotRepos, r.Name)
	}
	slices.Sort(gotRepos)
	if !slices.Equal(gotRepos, []string{"alpha", "beta", "gamma"}) {
		t.Fatalf("attached_repos after concurrent attach = %v, want [alpha beta gamma]", gotRepos)
	}
}
