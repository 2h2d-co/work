package work

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeRuntime struct {
	name              string
	availableErr      error
	startErr          error
	inspectStateErr   error
	pauseErr          error
	unpauseErr        error
	removeErr         error
	imageID           string
	imageMissing      bool
	states            map[string]containerState
	containerImageIDs map[string]string
	mounts            map[string][]mountSpec
	ports             map[string][]publishedPort
	nextHostPort      int
	startedSpecs      []containerStartSpec
	stopped           []string
	execSpecs         []containerExecSpec
	execHandler       func(spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error
	ephemeralSpecs    []containerEphemeralSpec
	ephemeralHandler  func(ctx context.Context, spec containerEphemeralSpec, stdout, stderr io.Writer) error
	removed           []string
	paused            []string
	unpaused          []string
	builtTags         []string
	builtOpts         []buildImageOptions
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{
		name:              runtimeDocker,
		imageID:           "sha256:abcdef0123456789deadbeef",
		states:            make(map[string]containerState),
		containerImageIDs: make(map[string]string),
		mounts:            make(map[string][]mountSpec),
		ports:             make(map[string][]publishedPort),
		nextHostPort:      49152,
	}
}

func (f *fakeRuntime) Name() string   { return f.name }
func (f *fakeRuntime) Binary() string { return f.name }
func (f *fakeRuntime) Available(_ context.Context) error {
	return f.availableErr
}
func (f *fakeRuntime) ImageExists(_ context.Context, _ string) (bool, error) {
	return !f.imageMissing, nil
}
func (f *fakeRuntime) ImageID(_ context.Context, _ string) (string, error) {
	return f.imageID, nil
}
func (f *fakeRuntime) ContainerImageID(_ context.Context, name string) (string, error) {
	if id, ok := f.containerImageIDs[name]; ok && strings.TrimSpace(id) != "" {
		return id, nil
	}
	if state, ok := f.states[name]; ok && state != containerStateMissing {
		return f.imageID, nil
	}
	return "", nil
}
func (f *fakeRuntime) BuildImage(_ context.Context, opts buildImageOptions, out, _ io.Writer) error {
	f.builtTags = append(f.builtTags, opts.Tag)
	f.builtOpts = append(f.builtOpts, opts)
	f.imageMissing = false
	if out != nil {
		_, _ = fmt.Fprintf(out, "Step 1/1 : FROM debian:13-slim\n")
	}
	return nil
}
func (f *fakeRuntime) StartContainer(_ context.Context, spec containerStartSpec) error {
	if f.startErr != nil {
		return f.startErr
	}
	f.startedSpecs = append(f.startedSpecs, spec)
	f.states[spec.Name] = containerStateRunning
	if f.containerImageIDs == nil {
		f.containerImageIDs = make(map[string]string)
	}
	f.containerImageIDs[spec.Name] = f.imageID
	f.mounts[spec.Name] = slices.Clone(spec.Mounts)
	if spec.SSH && strings.TrimSpace(spec.SSHRelayDir) != "" {
		f.mounts[spec.Name] = append(f.mounts[spec.Name], mountSpec{
			Source: strings.TrimSpace(spec.SSHRelayDir),
			Target: containerSSHRelayDir,
		})
	}
	if len(spec.Ports) > 0 {
		published := make([]publishedPort, 0, len(spec.Ports))
		for _, p := range spec.Ports {
			hostPort := p.HostPort
			if hostPort == 0 {
				if f.nextHostPort == 0 {
					f.nextHostPort = 49152
				}
				hostPort = f.nextHostPort
				f.nextHostPort++
			}
			published = append(published, publishedPort{
				ContainerPort: p.ContainerPort,
				HostIP:        "127.0.0.1",
				HostPort:      hostPort,
				URL:           formatLoopbackURL("127.0.0.1", hostPort),
			})
		}
		f.ports[spec.Name] = published
	} else {
		delete(f.ports, spec.Name)
	}
	return nil
}
func (f *fakeRuntime) PauseContainer(_ context.Context, name string) error {
	if f.name == runtimeApple {
		return fmt.Errorf("%w on %s", errPauseUnsupported, f.name)
	}
	if f.pauseErr != nil {
		return f.pauseErr
	}
	f.paused = append(f.paused, name)
	f.states[name] = containerStatePaused
	return nil
}
func (f *fakeRuntime) UnpauseContainer(_ context.Context, name string) error {
	if f.name == runtimeApple {
		return fmt.Errorf("%w on %s", errPauseUnsupported, f.name)
	}
	if f.unpauseErr != nil {
		return f.unpauseErr
	}
	f.unpaused = append(f.unpaused, name)
	f.states[name] = containerStateRunning
	return nil
}
func (f *fakeRuntime) StopContainer(_ context.Context, name string) error {
	f.stopped = append(f.stopped, name)
	if _, ok := f.states[name]; ok {
		f.states[name] = containerStateStopped
	}
	return nil
}
func (f *fakeRuntime) InspectState(_ context.Context, name string) (containerState, error) {
	if f.inspectStateErr != nil {
		return containerStateMissing, f.inspectStateErr
	}
	state, ok := f.states[name]
	if !ok {
		return containerStateMissing, nil
	}
	return state, nil
}
func (f *fakeRuntime) InspectPorts(_ context.Context, name string) ([]publishedPort, error) {
	if f.states[name] != containerStateRunning {
		return nil, nil
	}
	return slices.Clone(f.ports[name]), nil
}
func (f *fakeRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error {
	f.execSpecs = append(f.execSpecs, spec)
	if f.execHandler != nil {
		return f.execHandler(spec, stdin, stdout, stderr)
	}
	// Support in-container branch switch during `work fork` in unit tests without Docker.
	if len(spec.Command) >= 5 && spec.Command[0] == "/bin/sh" && spec.Command[3] == "work-fork-branch" {
		if hostDir, ok := f.resolveContainerPathToHost(spec.ContainerName, spec.Workdir); ok {
			return runProcess(ctx, "/bin/sh", spec.Command[1:], processOptions{
				Dir:    hostDir,
				Env:    safeGitEnv(),
				Stdout: stdout,
				Stderr: stderr,
			})
		}
	}
	if stdout != nil {
		_, _ = fmt.Fprintf(stdout, "exec:%s:%s\n", spec.Workdir, strings.Join(spec.Command, " "))
	}
	return nil
}

func (f *fakeRuntime) resolveContainerPathToHost(containerName string, containerPath string) (string, bool) {
	cleanTarget := strings.TrimRight(containerPath, "/")
	for _, m := range f.mounts[containerName] {
		cleanMount := strings.TrimRight(m.Target, "/")
		if cleanTarget == cleanMount {
			return m.Source, true
		}
		if strings.HasPrefix(cleanTarget, cleanMount+"/") {
			rel := strings.TrimPrefix(cleanTarget, cleanMount+"/")
			return filepath.Join(m.Source, filepath.FromSlash(rel)), true
		}
	}
	return "", false
}

func (f *fakeRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout, stderr io.Writer) error {
	f.ephemeralSpecs = append(f.ephemeralSpecs, spec)
	if f.ephemeralHandler != nil {
		return f.ephemeralHandler(ctx, spec, stdout, stderr)
	}
	// Default test emulator for airgapped /work git inspection and bundle creation.
	var workSource string
	for _, m := range spec.Mounts {
		if m.Target == containerSandboxWorkDir {
			workSource = m.Source
			break
		}
	}
	if workSource != "" && len(spec.Command) > 0 {
		rewritten := make([]string, len(spec.Command))
		for i, arg := range spec.Command {
			switch {
			case arg == containerSandboxWorkDir:
				rewritten[i] = workSource
			case strings.HasPrefix(arg, containerSandboxWorkDir+"/"):
				rewritten[i] = workSource + strings.TrimPrefix(arg, containerSandboxWorkDir)
			case spec.Command[0] == "/bin/sh" && i == 2:
				s := strings.ReplaceAll(arg, `"`+containerSandboxWorkDir, `"`+workSource)
				s = strings.ReplaceAll(s, " "+containerSandboxWorkDir, " "+workSource)
				s = strings.ReplaceAll(s, "="+containerSandboxWorkDir, "="+workSource)
				rewritten[i] = s
			default:
				rewritten[i] = arg
			}
		}
		return runProcess(ctx, rewritten[0], rewritten[1:], processOptions{
			Env:    append(safeGitEnv(), spec.Env...),
			Stdout: stdout,
			Stderr: stderr,
		})
	}
	return nil
}
func (f *fakeRuntime) Remove(_ context.Context, name string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removed = append(f.removed, name)
	delete(f.states, name)
	delete(f.containerImageIDs, name)
	delete(f.mounts, name)
	delete(f.ports, name)
	return nil
}

func newTestAppWithFakes(out, errOut *bytes.Buffer, runtimes map[string]containerRuntime, remoteFn remoteRunnerFunc) *App {
	return &App{
		version: "test",
		stdin:   strings.NewReader(""),
		out:     out,
		errOut:  errOut,
		runtimeFactory: func(name string) (containerRuntime, error) {
			if rt, ok := runtimes[name]; ok {
				return rt, nil
			}
			return nil, fmt.Errorf("runtime %q unavailable in test", name)
		},
		remoteRunner: remoteFn,
	}
}

func TestListAndPathCommandsReadState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	root, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	project := projectRecord{Key: "project-key", SourcePath: "/home/dev/example", CreatedAt: now, UpdatedAt: now}
	session := sessionRecord{
		ID:                   "session-1",
		ProjectKey:           project.Key,
		SourcePath:           project.SourcePath,
		Name:                 "feature",
		RepoPath:             "/state/project/session/workspace",
		HomePath:             "/state/project/session/home",
		LogsPath:             "/state/project/session/logs",
		ContainerProjectPath: "/dev/example",
		ContainerHome:        "/home/work",
		ContainerName:        "work-session-1",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		Branch:               "work/feature-session-",
		Status:               sessionStatusRunning,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(context.Background(), project, session); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	var listOut bytes.Buffer
	cmd = newRootCommand("test", &listOut, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "list"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOut.String(), "session-1") || !strings.Contains(listOut.String(), "feature") || !strings.Contains(listOut.String(), session.RepoPath) {
		t.Fatalf("list output = %q", listOut.String())
	}

	var listJSONOut bytes.Buffer
	cmd = newRootCommand("test", &listJSONOut, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "list", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var listed []sessionJSONOutput
	if err := json.Unmarshal(listJSONOut.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != "session-1" || listed[0].ContainerPath != "/dev/example" {
		t.Fatalf("list --json = %+v", listed)
	}

	var pathOut bytes.Buffer
	cmd = newRootCommand("test", &pathOut, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "path", "session-1"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(pathOut.String()) != session.RepoPath {
		t.Fatalf("path output = %q, want %q", pathOut.String(), session.RepoPath)
	}
}

func TestPathCommandReportsMissingSession(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cmd = newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "path", "missing"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `session "missing" not found`) {
		t.Fatalf("missing path error = %v", err)
	}
}

func TestEndToEndWorkspaceLifecycleWithFakeRuntime(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	// Create a 5-repo workspace so lazy mode starts with 0 repos attached by default.
	wsRoot := filepath.Join(t.TempDir(), "2h2d-test")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "AGENTS.md"), []byte("# rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"repo1", "repo2", "repo3", "repo4", "repo5"} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, name))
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

	// 1. work on --detach --json
	onOut, err := runCLI("on", "sprint-1", "--workspace", wsRoot, "--repos", "repo1", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatalf("decode on json %q: %v", onOut, err)
	}
	if created.Runtime != runtimeDocker || created.WorkspaceMode != workspaceModeWorkspace {
		t.Fatalf("created = %+v", created)
	}
	if created.ContainerPath != "/dev/2h2d-test" {
		t.Fatalf("container path = %q, want /dev/2h2d-test", created.ContainerPath)
	}
	if !slices.Equal(created.AttachedRepos, []string{"repo1"}) {
		t.Fatalf("attached repos = %v, want [repo1]", created.AttachedRepos)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected 1 container start, got %d", len(fakeDocker.startedSpecs))
	}

	// Duplicate session name is rejected cleanly.
	if _, dupErr := runCLI("on", "sprint-1", "--workspace", wsRoot, "--detach"); dupErr == nil || !strings.Contains(dupErr.Error(), "already exists") {
		t.Fatalf("expected duplicate session error, got %v", dupErr)
	}

	// 2. work attach repo2 succeeds with ZERO container restart because all child .git dirs were pre-mounted!
	attachOut, err := runCLI("attach", created.ID, "repo2", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var attached sessionJSONOutput
	if err := json.Unmarshal([]byte(attachOut), &attached); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(attached.AttachedRepos, []string{"repo1", "repo2"}) {
		t.Fatalf("attached repos after attach = %v", attached.AttachedRepos)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected zero-restart attach (1 container start), got %d starts", len(fakeDocker.startedSpecs))
	}

	// 2b. Adding a brand-new repo cloned AFTER container start is ALSO zero-restart in v0.6.0!
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo6"))
	if _, err := runCLI("attach", created.ID, "repo6", "--json"); err != nil {
		t.Fatal(err)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected zero-restart attach for newly-cloned repo6, got %d starts", len(fakeDocker.startedSpecs))
	}

	// 3. work stop removes the stateless container without removing workspace.
	if _, err := runCLI("stop", created.Name); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fakeDocker.removed, created.ContainerName) {
		t.Fatalf("removed = %v, want %s", fakeDocker.removed, created.ContainerName)
	}

	// 4. work exec on stopped session recreates the stateless container cleanly.
	execOut, err := runCLI("exec", created.Name, "--", "git", "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(execOut, "exec:/dev/2h2d-test:git status") {
		t.Fatalf("exec output = %q", execOut)
	}
	if len(fakeDocker.startedSpecs) != 2 {
		t.Fatalf("expected stateless recreate on exec after stop (2 starts), got %d", len(fakeDocker.startedSpecs))
	}

	// 5. work resume on missing container recreates it.
	delete(fakeDocker.states, created.ContainerName)
	resumeOut, err := runCLI("resume", created.ID[:8], "--", "echo", "back")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resumeOut, "exec:/dev/2h2d-test:echo back") {
		t.Fatalf("resume output = %q", resumeOut)
	}
	if len(fakeDocker.startedSpecs) != 3 {
		t.Fatalf("expected recreate on resume, got %d starts", len(fakeDocker.startedSpecs))
	}

	// 6. work doctor --json succeeds with fake healthy docker.
	docOut, err := runCLI("doctor", "--json")
	if err != nil {
		t.Fatalf("doctor failed: %v\n%s", err, docOut)
	}
	var docReport doctorReport
	if err := json.Unmarshal([]byte(docOut), &docReport); err != nil {
		t.Fatal(err)
	}
	if docReport.Status != doctorStatusOK || docReport.Failures != 0 {
		t.Fatalf("doctor report = %+v", docReport)
	}

	// 7. work rm --purge cleans up container, directory, and DB row.
	if _, err := runCLI("rm", created.ID, "--purge"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(created.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("workspace directory still exists after rm --purge: %v", err)
	}
	if gitBranchExists(context.Background(), filepath.Join(wsRoot, "repo1"), created.Branch) {
		t.Fatalf("expected host repo1 never to have private session branch %s", created.Branch)
	}
	listOut, err := runCLI("list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(listOut) != "[]" {
		t.Fatalf("expected empty list after rm, got %q", listOut)
	}
}

func TestRemoteHostDispatch(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))

	type remoteCall struct {
		host        string
		allocateTTY bool
		args        []string
	}
	var calls []remoteCall

	runRemote := func(args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, host string, allocateTTY bool, remoteArgs []string, _ io.Reader, _, _ io.Writer) error {
			calls = append(calls, remoteCall{host: host, allocateTTY: allocateTTY, args: slices.Clone(remoteArgs)})
			return nil
		})
		root := app.buildRootCommand()
		root.SetArgs(args)
		return root.Execute()
	}

	if err := runRemote("on", "fix-bug", "--host", "remote-box", "--repos", "work", "--detach", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("exec", "sess-1", "--host", "remote-box", "--", "git", "status", "-s"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("stop", "sess-1", "--host", "remote-box"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("list", "--host", "remote-box", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("rm", "sess-1", "--host", "remote-box", "--purge"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("prune", "--host", "remote-box", "--dry-run", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("doctor", "--host", "remote-box", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	if len(calls) != 7 {
		t.Fatalf("expected 7 remote calls, got %d", len(calls))
	}
	if calls[0].host != "remote-box" || calls[0].allocateTTY {
		t.Fatalf("call[0] = %+v", calls[0])
	}
	if !slices.Equal(calls[0].args, prependClientProtocolArgs([]string{"on", "fix-bug", "--detach", "--json", "--repos", "work"})) {
		t.Fatalf("call[0].args = %#v", calls[0].args)
	}
	if !slices.Equal(calls[1].args, prependClientProtocolArgs([]string{"exec", "sess-1", "--", "git", "status", "-s"})) {
		t.Fatalf("call[1].args = %#v", calls[1].args)
	}
	if !slices.Equal(calls[2].args, prependClientProtocolArgs([]string{"stop", "sess-1"})) {
		t.Fatalf("call[2].args = %#v", calls[2].args)
	}
	if !slices.Equal(calls[3].args, prependClientProtocolArgs([]string{"list", "--json"})) {
		t.Fatalf("call[3].args = %#v", calls[3].args)
	}
	if !slices.Equal(calls[4].args, prependClientProtocolArgs([]string{"rm", "sess-1", "--purge"})) {
		t.Fatalf("call[4].args = %#v", calls[4].args)
	}
	if !slices.Equal(calls[5].args, prependClientProtocolArgs([]string{"prune", "--dry-run", "--json"})) {
		t.Fatalf("call[5].args = %#v", calls[5].args)
	}
	if !slices.Equal(calls[6].args, prependClientProtocolArgs([]string{"doctor", "--runtime", "docker"})) {
		t.Fatalf("call[6].args = %#v", calls[6].args)
	}
}
