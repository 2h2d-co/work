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
	name            string
	availableErr    error
	states          map[string]containerState
	startedSpecs    []containerStartSpec
	execSpecs       []containerExecSpec
	removed         []string
	ensureStartedOf []string
	builtTags       []string
}

func newFakeRuntime(name string) *fakeRuntime {
	return &fakeRuntime{
		name:   name,
		states: make(map[string]containerState),
	}
}

func (f *fakeRuntime) Name() string   { return f.name }
func (f *fakeRuntime) Binary() string { return f.name }
func (f *fakeRuntime) Available(_ context.Context) error {
	return f.availableErr
}
func (f *fakeRuntime) ImageExists(_ context.Context, _ string) (bool, error) {
	return true, nil
}
func (f *fakeRuntime) BuildImage(_ context.Context, tag, _, _ string, _, _ io.Writer) error {
	f.builtTags = append(f.builtTags, tag)
	return nil
}
func (f *fakeRuntime) StartContainer(_ context.Context, spec containerStartSpec) error {
	f.startedSpecs = append(f.startedSpecs, spec)
	f.states[spec.Name] = containerStateRunning
	return nil
}
func (f *fakeRuntime) EnsureStarted(_ context.Context, name string) error {
	f.ensureStartedOf = append(f.ensureStartedOf, name)
	f.states[name] = containerStateRunning
	return nil
}
func (f *fakeRuntime) InspectState(_ context.Context, name string) (containerState, error) {
	state, ok := f.states[name]
	if !ok {
		return containerStateMissing, nil
	}
	return state, nil
}
func (f *fakeRuntime) Exec(_ context.Context, spec containerExecSpec, _ io.Reader, stdout, _ io.Writer) error {
	f.execSpecs = append(f.execSpecs, spec)
	if stdout != nil {
		_, _ = fmt.Fprintf(stdout, "exec:%s:%s\n", spec.Workdir, strings.Join(spec.Command, " "))
	}
	return nil
}
func (f *fakeRuntime) Remove(_ context.Context, name string) error {
	f.removed = append(f.removed, name)
	delete(f.states, name)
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
	project := projectRecord{Key: "project-key", SourcePath: "/Users/kaan/dev/example", CreatedAt: now, UpdatedAt: now}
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
		Image:                "debian:13-slim",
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

	// Create a 5-repo workspace so lazy mode starts with 0 repos attached.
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

	fakeDocker := newFakeRuntime(runtimeDocker)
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

	// 2. work attach repo2 (restarts running container with both .git mounts!)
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
	if len(fakeDocker.startedSpecs) != 2 {
		t.Fatalf("expected container recreation after attach, got %d starts", len(fakeDocker.startedSpecs))
	}

	// 3. work exec on stopped container ensures it starts first.
	fakeDocker.states[created.ContainerName] = containerStateStopped
	execOut, err := runCLI("exec", created.Name, "--", "git", "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(execOut, "exec:/dev/2h2d-test:git status") {
		t.Fatalf("exec output = %q", execOut)
	}
	if len(fakeDocker.ensureStartedOf) != 1 {
		t.Fatalf("expected EnsureStarted to be called once, got %v", fakeDocker.ensureStartedOf)
	}

	// 4. work resume on missing container recreates it.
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

	// 5. work doctor --json succeeds with fake healthy docker.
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

	// 6. work rm cleans up container, worktrees, directory, and DB row.
	if _, err := runCLI("rm", created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(created.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("workspace directory still exists after rm: %v", err)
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

	if err := runRemote("on", "fix-bug", "--host", "eminent-cattle", "--repos", "work", "--detach", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("exec", "sess-1", "--host", "eminent-cattle", "--", "git", "status", "-s"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("list", "--host", "eminent-cattle", "--json"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("rm", "sess-1", "--host", "eminent-cattle", "--force"); err != nil {
		t.Fatal(err)
	}
	if err := runRemote("doctor", "--host", "eminent-cattle", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	if len(calls) != 5 {
		t.Fatalf("expected 5 remote calls, got %d", len(calls))
	}
	if calls[0].host != "eminent-cattle" || calls[0].allocateTTY {
		t.Fatalf("call[0] = %+v", calls[0])
	}
	if !slices.Equal(calls[0].args, []string{"on", "fix-bug", "--repos", "work", "--detach", "--json"}) {
		t.Fatalf("call[0].args = %#v", calls[0].args)
	}
	if !slices.Equal(calls[1].args, []string{"exec", "sess-1", "--", "git", "status", "-s"}) {
		t.Fatalf("call[1].args = %#v", calls[1].args)
	}
	if !slices.Equal(calls[2].args, []string{"list", "--json"}) {
		t.Fatalf("call[2].args = %#v", calls[2].args)
	}
	if !slices.Equal(calls[3].args, []string{"rm", "sess-1", "--force"}) {
		t.Fatalf("call[3].args = %#v", calls[3].args)
	}
	if !slices.Equal(calls[4].args, []string{"doctor", "--runtime", "docker"}) {
		t.Fatalf("call[4].args = %#v", calls[4].args)
	}
}
