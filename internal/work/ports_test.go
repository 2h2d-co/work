package work

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParsePortFlagsAndRejectsHostBindings(t *testing.T) {
	parsed, err := parsePortFlags([]string{"3000", "web:5173", "api:3000"})
	if err != nil {
		t.Fatalf("parsePortFlags() error = %v", err)
	}
	want := []portSpec{
		{Name: "api", ContainerPort: 3000},
		{Name: "web", ContainerPort: 5173},
	}
	if !slices.Equal(parsed, want) {
		t.Fatalf("parsePortFlags() = %+v, want %+v", parsed, want)
	}

	invalidCases := []string{
		"",
		"0",
		"65536",
		"-1",
		"abc",
		":3000",
		"web:",
		"0.0.0.0:3000:3000",
		"127.0.0.1:8080:8080",
		"bad/name:3000",
		"-leading:3000",
	}
	for _, tc := range invalidCases {
		if _, err := parsePortFlag(tc); err == nil {
			t.Errorf("parsePortFlag(%q) succeeded; expected error", tc)
		}
	}
}

func TestWorkTomlPortsMergePriority(t *testing.T) {
	root := t.TempDir()

	workToml := `
ports = [3000, "web:5173"]

[container]
ports = [8080, 3000]
`
	if err := os.WriteFile(filepath.Join(root, "work.toml"), []byte(workToml), 0o600); err != nil {
		t.Fatal(err)
	}
	projectCfg, found, err := loadProjectConfig(root)
	if err != nil || !found {
		t.Fatalf("loadProjectConfig() found=%v err=%v", found, err)
	}
	cfgPorts, err := projectCfg.effectivePorts()
	if err != nil {
		t.Fatalf("effectivePorts() error = %v", err)
	}
	wantCfgPorts := []portSpec{
		{ContainerPort: 3000},
		{Name: "web", ContainerPort: 5173},
		{ContainerPort: 8080},
	}
	if !slices.Equal(cfgPorts, wantCfgPorts) {
		t.Fatalf("effectivePorts() = %+v, want %+v", cfgPorts, wantCfgPorts)
	}

	// Invalid work.toml ports must be rejected by loadProjectConfig.
	badRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(badRoot, "work.toml"), []byte("ports = [0]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadProjectConfig(badRoot); err == nil {
		t.Fatal("expected error for port 0 in work.toml")
	}

	cliPorts, err := parsePortFlags([]string{"3000", "ui:5173", "8080"})
	if err != nil {
		t.Fatal(err)
	}
	merged := mergePortSpecs(cliPorts, cfgPorts)
	wantMerged := []portSpec{
		{Name: "", ContainerPort: 3000},
		{Name: "ui", ContainerPort: 5173},
		{Name: "", ContainerPort: 8080},
	}
	if !slices.Equal(merged, wantMerged) {
		t.Fatalf("mergePortSpecs() =\n%+v\nwant\n%+v", merged, wantMerged)
	}
}

func TestDockerAndAppleRunArgsBindLoopbackOnly(t *testing.T) {
	spec := containerStartSpec{
		Name:    "work-ports-1",
		Image:   "debian:13-slim",
		Workdir: "/dev/app",
		Ports: []portSpec{
			{Name: "web", ContainerPort: 3000, HostPort: 49200},
			{Name: "vite", ContainerPort: 5173, HostPort: 49201},
		},
		Command: []string{"sleep", "infinity"},
	}

	dockerArgs := dockerRunArgs(spec, "linux", "")
	for i := 0; i < len(dockerArgs); i++ {
		if dockerArgs[i] == "-p" {
			if i+1 >= len(dockerArgs) {
				t.Fatalf("dangling -p flag in %v", dockerArgs)
			}
			binding := dockerArgs[i+1]
			if !strings.HasPrefix(binding, "127.0.0.1::") {
				t.Fatalf("docker port binding %q is not loopback-only ephemeral (127.0.0.1::<port>)", binding)
			}
		}
	}
	if !slices.Contains(dockerArgs, "127.0.0.1::3000") || !slices.Contains(dockerArgs, "127.0.0.1::5173") {
		t.Fatalf("dockerRunArgs missing expected loopback port bindings: %v", dockerArgs)
	}

	appleArgs := appleRunArgs(spec)
	if !slices.Contains(appleArgs, "127.0.0.1:49200:3000") || !slices.Contains(appleArgs, "127.0.0.1:49201:5173") {
		t.Fatalf("appleRunArgs missing expected loopback port bindings: %v", appleArgs)
	}
	for _, arg := range appleArgs {
		if strings.Contains(arg, "0.0.0.0") {
			t.Fatalf("appleRunArgs must never bind 0.0.0.0: %v", appleArgs)
		}
	}

	port, err := allocateEphemeralLoopbackPort()
	if err != nil {
		t.Fatalf("allocateEphemeralLoopbackPort() error = %v", err)
	}
	if err := validatePortNumber(port); err != nil {
		t.Fatalf("allocated port invalid: %v", err)
	}
}

func TestParseDockerPortOutputAndAppleInspectPorts(t *testing.T) {
	dockerOut := `
3000/tcp -> 127.0.0.1:49153
5173/tcp -> [::1]:49154
8080/tcp -> 127.0.0.1:49155
malformed line without arrow
0/tcp -> 127.0.0.1:49156
`
	parsed := parseDockerPortOutput(dockerOut)
	want := []publishedPort{
		{ContainerPort: 3000, HostIP: "127.0.0.1", HostPort: 49153, URL: "http://127.0.0.1:49153"},
		{ContainerPort: 5173, HostIP: "::1", HostPort: 49154, URL: "http://[::1]:49154"},
		{ContainerPort: 8080, HostIP: "127.0.0.1", HostPort: 49155, URL: "http://127.0.0.1:49155"},
	}
	if !slices.Equal(parsed, want) {
		t.Fatalf("parseDockerPortOutput() =\n%+v\nwant\n%+v", parsed, want)
	}

	enriched := enrichPublishedPorts(parsed, []portSpec{
		{Name: "api", ContainerPort: 8080},
		{Name: "web", ContainerPort: 3000},
	})
	if len(enriched) != 3 || enriched[0].Name != "api" || enriched[0].ContainerPort != 8080 || enriched[1].Name != "web" || enriched[2].ContainerPort != 5173 {
		t.Fatalf("enrichPublishedPorts() = %+v", enriched)
	}

	appleJSON := `[{"status":"running","configuration":{"publishedPorts":[{"hostAddress":"127.0.0.1","hostPort":49210,"containerPort":3000}]}}]`
	applePorts := parseAppleInspectPorts(appleJSON)
	wantApple := []publishedPort{
		{ContainerPort: 3000, HostIP: "127.0.0.1", HostPort: 49210, URL: "http://127.0.0.1:49210"},
	}
	if !slices.Equal(applePorts, wantApple) {
		t.Fatalf("parseAppleInspectPorts() = %+v, want %+v", applePorts, wantApple)
	}
	if stopped := parseAppleInspectPorts(`[{"status":"stopped","configuration":{"publishedPorts":[{"hostAddress":"127.0.0.1","hostPort":49210,"containerPort":3000}]}}]`); len(stopped) != 0 {
		t.Fatalf("expected no ports for stopped Apple container, got %+v", stopped)
	}
}

func TestRemoteForwardingPreservesPorts(t *testing.T) {
	t.Setenv("WORK_CONFIG", filepath.Join(t.TempDir(), "nonexistent.toml"))
	var gotArgs []string
	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, _, _ io.Writer) error {
		gotArgs = slices.Clone(args)
		return nil
	})
	root := app.buildRootCommand()
	root.SetArgs([]string{"on", "dev", "--host", "remote-box", "--port", "3000", "--port", "web:5173", "--detach"})
	if err := root.Execute(); err != nil {
		t.Fatalf("remote on --port failed: %v", err)
	}
	want := prependClientProtocolArgs([]string{"on", "dev", "--detach", "--port", "3000", "--port", "web:5173"})
	if !slices.Equal(gotArgs, want) {
		t.Fatalf("forwarded args = %v, want %v", gotArgs, want)
	}
}

func TestEndToEndLoopbackPortsLifecycleWithFakes(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "shop"))
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte("ports = [3000]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), repoDir, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), repoDir, "commit", "-m", "add work config"); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		cmd := app.buildRootCommand()
		cmd.SetArgs(append([]string{"--config", configPath}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatalf("init error = %v", err)
	}

	out, err := runCLI("on", "plain", "--workspace", repoDir, "-p", "web:5173", "--json")
	if err != nil {
		t.Fatalf("work on plain error = %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("decode on --json: %v\n%s", err, out)
	}
	if len(created.Ports) != 2 {
		t.Fatalf("created.Ports = %+v, want 2 ports", created.Ports)
	}
	if created.Ports[0].Name != "web" || !strings.HasPrefix(created.Ports[0].URL, "http://127.0.0.1:") {
		t.Fatalf("port[0] = %+v", created.Ports[0])
	}
	if created.Ports[1].ContainerPort != 3000 || !strings.HasPrefix(created.Ports[1].URL, "http://127.0.0.1:") {
		t.Fatalf("port[1] = %+v", created.Ports[1])
	}

	statusJSONOut, err := runCLI("status", "plain", "--json")
	if err != nil {
		t.Fatalf("status --json error = %v", err)
	}
	var statusDTO sessionStatusOutput
	if err := json.Unmarshal([]byte(statusJSONOut), &statusDTO); err != nil {
		t.Fatalf("decode status --json: %v\n%s", err, statusJSONOut)
	}
	if len(statusDTO.Ports) != 2 || statusDTO.Ports[0].Name != "web" {
		t.Fatalf("statusDTO.Ports = %+v", statusDTO.Ports)
	}
}
