package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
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

func TestWorkTomlPortsAndPitchforkAutoDiscovery(t *testing.T) {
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

	// Pitchfork 2.37 pitchfork.toml auto-discovery across root + attached child repo.
	pfRoot := `
[daemons.api]
run = "node api.js"
port = { expect = [8080], bump = 20 }
ready_port = "{{ port }}"

[daemons.frontend]
run = "vite"
ready_port = { port = 5173, timeout = "30s" }

[daemons.multi]
run = "server"
port = [4000, 4001]

[daemons.dynamic]
run = "ephemeral"
port = 0
`
	if err := os.WriteFile(filepath.Join(root, "pitchfork.toml"), []byte(pfRoot), 0o600); err != nil {
		t.Fatal(err)
	}
	childDir := filepath.Join(root, "services", "cache")
	if err := os.MkdirAll(childDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pfChild := `
[daemons.redis]
run = "redis-server"
expected_port = 6379

[daemons.metrics]
run = "metrics"
ready_port = 9090
proxy_port = 9090
`
	if err := os.WriteFile(filepath.Join(childDir, "pitchfork.toml"), []byte(pfChild), 0o600); err != nil {
		t.Fatal(err)
	}

	discovered, err := discoverPitchforkPorts(root, childDir, root)
	if err != nil {
		t.Fatalf("discoverPitchforkPorts() error = %v", err)
	}
	wantDiscovered := []portSpec{
		{Name: "api", ContainerPort: 8080},
		{Name: "frontend", ContainerPort: 5173},
		{Name: "multi", ContainerPort: 4000},
		{Name: "multi-4001", ContainerPort: 4001},
		{Name: "metrics", ContainerPort: 9090},
		{Name: "redis", ContainerPort: 6379},
	}
	if !slices.Equal(discovered, wantDiscovered) {
		t.Fatalf("discoverPitchforkPorts() =\n%+v\nwant\n%+v", discovered, wantDiscovered)
	}

	// Merge priority: CLI > work.toml > pitchfork.toml, with unnamed entries adopting
	// names from lower-priority sources for the same container port.
	cliPorts, err := parsePortFlags([]string{"3000", "ui:5173", "8080"})
	if err != nil {
		t.Fatal(err)
	}
	merged := mergePortSpecs(cliPorts, cfgPorts, discovered)
	wantMerged := []portSpec{
		{Name: "", ContainerPort: 3000},
		{Name: "ui", ContainerPort: 5173},
		{Name: "api", ContainerPort: 8080},
		{Name: "multi", ContainerPort: 4000},
		{Name: "multi-4001", ContainerPort: 4001},
		{Name: "metrics", ContainerPort: 9090},
		{Name: "redis", ContainerPort: 6379},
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

func TestPitchforkConfigGenerationAndCommandArgs(t *testing.T) {
	session := sessionRecord{
		ID:            "12345678-0000-4000-8000-000000000001",
		Name:          "Fix_Auth/v2",
		SourcePath:    "/tmp/My_App",
		RepoPath:      "/state/my-app/12345678/workspace",
		WorkspaceMode: workspaceModeWorktree,
	}
	ports := []publishedPort{
		{Name: "web", ContainerPort: 5173, HostIP: "127.0.0.1", HostPort: 49153, URL: "http://127.0.0.1:49153"},
		{ContainerPort: 3000, HostIP: "127.0.0.1", HostPort: 49154, URL: "http://127.0.0.1:49154"},
	}

	raw, daemonByPort := renderSessionPitchforkConfig(session, ports)
	if daemonByPort[5173] != "web" || daemonByPort[3000] != "port-3000" {
		t.Fatalf("daemonByPort = %+v", daemonByPort)
	}

	var parsed struct {
		WorktreeLabel string `toml:"worktree_label"`
		Daemons       map[string]struct {
			Run            string `toml:"run"`
			Port           int    `toml:"port"`
			ProxyAutoStart *bool  `toml:"proxy_auto_start"`
		} `toml:"daemons"`
	}
	if err := toml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("generated pitchfork.toml invalid TOML: %v\n%s", err, string(raw))
	}
	if parsed.WorktreeLabel != "fix-auth-v2" {
		t.Fatalf("worktree_label = %q, want fix-auth-v2", parsed.WorktreeLabel)
	}
	if parsed.Daemons["web"].Port != 49153 || parsed.Daemons["web"].Run != "true" || parsed.Daemons["web"].ProxyAutoStart == nil || *parsed.Daemons["web"].ProxyAutoStart {
		t.Fatalf("daemons.web = %+v", parsed.Daemons["web"])
	}
	if parsed.Daemons["port-3000"].Port != 49154 {
		t.Fatalf("daemons.port-3000 = %+v", parsed.Daemons["port-3000"])
	}

	pfPath := "/state/my-app/12345678/pitchfork.toml"
	addArgs := pitchforkConfigAddArgs(pfPath, session)
	wantAdd := []string{
		"config", "add", pfPath,
		"--dir", session.RepoPath,
		"--namespace", "work-fix-auth-v2-12345678",
		"--label", "my-app",
	}
	if !slices.Equal(addArgs, wantAdd) {
		t.Fatalf("pitchforkConfigAddArgs() = %v, want %v", addArgs, wantAdd)
	}

	rmArgs := pitchforkConfigRemoveArgs(pfPath)
	wantRm := []string{"config", "remove", pfPath}
	if !slices.Equal(rmArgs, wantRm) {
		t.Fatalf("pitchforkConfigRemoveArgs() = %v, want %v", rmArgs, wantRm)
	}

	gotURL := computedPitchforkURL(session, "web", "localhost", "https")
	wantURL := "https://web.fix-auth-v2.my-app.localhost"
	if gotURL != wantURL {
		t.Fatalf("computedPitchforkURL() = %q, want %q", gotURL, wantURL)
	}

	// Verify Pitchfork 2.37 `proxy status --json` parsing.
	statusJSON := `{
		"enabled": true,
		"scheme": "https",
		"tld": "localhost",
		"port": 443,
		"projects": [{
			"project": "my-app",
			"dir": "/tmp/My_App",
			"daemons": [],
			"worktrees": [{
				"worktree": "fix-auth-v2",
				"dir": "/state/my-app/12345678/workspace",
				"daemons": [
					{"daemon": "web", "host": "web.fix-auth-v2.my-app", "url": "https://web.fix-auth-v2.my-app.localhost", "status": "available"}
				]
			}]
		}]
	}`
	enabled, urls, tld, scheme, err := parsePitchforkProxyStatus(statusJSON, session.RepoPath)
	if err != nil {
		t.Fatalf("parsePitchforkProxyStatus() error = %v", err)
	}
	if !enabled || tld != "localhost" || scheme != "https" || urls["web"] != "https://web.fix-auth-v2.my-app.localhost" {
		t.Fatalf("parsePitchforkProxyStatus() = enabled:%v tld:%q scheme:%q urls:%+v", enabled, tld, scheme, urls)
	}
}

func TestBuildOnRemoteArgsForwardsPortsAndPitchfork(t *testing.T) {
	args := buildOnRemoteArgs(onRemoteArgsSpec{
		Name:      "dev",
		Ports:     []string{"3000", "web:5173"},
		Pitchfork: true,
		Detach:    true,
	})
	want := []string{"on", "dev", "--port", "3000", "--port", "web:5173", "--pitchfork", "--detach"}
	if !slices.Equal(args, want) {
		t.Fatalf("buildOnRemoteArgs() = %v, want %v", args, want)
	}
}

type fakePitchfork struct {
	calls        [][]string
	statusOutput string
	stderr       string
	err          error
}

func (f *fakePitchfork) run(_ context.Context, args ...string) (string, string, error) {
	f.calls = append(f.calls, slices.Clone(args))
	if f.err != nil {
		return "", f.stderr, f.err
	}
	if len(args) >= 2 && args[0] == "proxy" && args[1] == "status" {
		return f.statusOutput, f.stderr, nil
	}
	return "", f.stderr, nil
}

func TestEndToEndPortsAndPitchforkLifecycleWithFakes(t *testing.T) {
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
	pfContent := "[daemons.api]\nrun = \"node api.js\"\nready_port = 8080\n"
	if err := os.WriteFile(filepath.Join(repoDir, "pitchfork.toml"), []byte(pfContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), repoDir, "add", "work.toml", "pitchfork.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), repoDir, "commit", "-m", "add work and pitchfork configs"); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	pf := &fakePitchfork{
		statusOutput: `{"enabled":true,"scheme":"https","tld":"localhost","port":443,"projects":[]}`,
	}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		app.pitchforkRunner = pf.run
		cmd := app.buildRootCommand()
		cmd.SetArgs(append([]string{"--config", configPath}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatalf("init error = %v", err)
	}

	// 1. Default session WITHOUT --pitchfork: Pitchfork must NOT be invoked, loopback URLs returned.
	out, err := runCLI("on", "plain", "--workspace", repoDir, "-p", "web:5173", "--detach")
	if err != nil {
		t.Fatalf("work on plain error = %v", err)
	}
	if len(pf.calls) != 0 {
		t.Fatalf("expected 0 pitchfork calls when opt-in disabled, got %v", pf.calls)
	}
	if !strings.Contains(out, "Ports:") || !strings.Contains(out, "http://127.0.0.1:") || !strings.Contains(out, "web (:5173)") {
		t.Fatalf("work on plain --detach output missing ports:\n%s", out)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("startedSpecs count = %d, want 1", len(fakeDocker.startedSpecs))
	}
	wantStartedPorts := []portSpec{
		{Name: "web", ContainerPort: 5173},
		{ContainerPort: 3000},
		{Name: "api", ContainerPort: 8080},
	}
	if !slices.Equal(fakeDocker.startedSpecs[0].Ports, wantStartedPorts) {
		t.Fatalf("started container Ports = %+v, want %+v", fakeDocker.startedSpecs[0].Ports, wantStartedPorts)
	}

	// 2. Session WITH --pitchfork: generates <sessionDir>/pitchfork.toml, registers, surfaces HTTPS URLs.
	jsonOut, err := runCLI("on", "pf-sess", "--workspace", repoDir, "--port", "web:5173", "--pitchfork", "--json")
	if err != nil {
		t.Fatalf("work on pf-sess error = %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(jsonOut), &created); err != nil {
		t.Fatalf("decode on --json: %v\n%s", err, jsonOut)
	}
	if len(created.Ports) != 3 {
		t.Fatalf("created.Ports = %+v, want 3 ports", created.Ports)
	}
	if created.Ports[0].Name != "web" || created.Ports[0].URL != "https://web.pf-sess.shop.localhost" {
		t.Fatalf("port[0] = %+v, want web -> https://web.pf-sess.shop.localhost", created.Ports[0])
	}
	if created.Ports[1].ContainerPort != 3000 || created.Ports[1].URL != "https://port-3000.pf-sess.shop.localhost" {
		t.Fatalf("port[1] = %+v, want 3000 -> https://port-3000.pf-sess.shop.localhost", created.Ports[1])
	}
	if created.Ports[2].Name != "api" || created.Ports[2].URL != "https://api.pf-sess.shop.localhost" {
		t.Fatalf("port[2] = %+v, want api -> https://api.pf-sess.shop.localhost", created.Ports[2])
	}
	if len(pf.calls) < 2 || pf.calls[0][0] != "config" || pf.calls[0][1] != "add" {
		t.Fatalf("expected pitchfork config add call, got %v", pf.calls)
	}

	// 3. `work status pf-sess --json` and text output surface published ports.
	statusJSONOut, err := runCLI("status", "pf-sess", "--json")
	if err != nil {
		t.Fatalf("status --json error = %v", err)
	}
	var statusDTO sessionStatusOutput
	if err := json.Unmarshal([]byte(statusJSONOut), &statusDTO); err != nil {
		t.Fatalf("decode status --json: %v\n%s", err, statusJSONOut)
	}
	if len(statusDTO.Ports) != 3 || statusDTO.Ports[0].URL != "https://web.pf-sess.shop.localhost" {
		t.Fatalf("statusDTO.Ports = %+v", statusDTO.Ports)
	}

	statusTextOut, err := runCLI("status", "pf-sess")
	if err != nil {
		t.Fatalf("status text error = %v", err)
	}
	if !strings.Contains(statusTextOut, "Ports:") || !strings.Contains(statusTextOut, "https://web.pf-sess.shop.localhost") {
		t.Fatalf("status text output missing ports:\n%s", statusTextOut)
	}

	// 4. `work stop pf-sess` unregisters Pitchfork config.
	pf.calls = nil
	if _, err := runCLI("stop", "pf-sess"); err != nil {
		t.Fatalf("stop pf-sess error = %v", err)
	}
	if len(pf.calls) != 1 || pf.calls[0][0] != "config" || pf.calls[0][1] != "remove" {
		t.Fatalf("expected single pitchfork config remove on stop, got %v", pf.calls)
	}

	// 5. `work resume pf-sess -- echo ok` re-registers Pitchfork config.
	pf.calls = nil
	if _, err := runCLI("resume", "pf-sess", "--", "echo", "ok"); err != nil {
		t.Fatalf("resume pf-sess error = %v", err)
	}
	if len(pf.calls) < 1 || pf.calls[0][0] != "config" || pf.calls[0][1] != "add" {
		t.Fatalf("expected pitchfork config add on resume, got %v", pf.calls)
	}

	// 6. `work rm pf-sess --force` unregisters Pitchfork config before deleting sessionDir.
	pf.calls = nil
	if _, err := runCLI("rm", "pf-sess", "--force"); err != nil {
		t.Fatalf("rm pf-sess error = %v", err)
	}
	if len(pf.calls) != 1 || pf.calls[0][0] != "config" || pf.calls[0][1] != "remove" {
		t.Fatalf("expected single pitchfork config remove on rm, got %v", pf.calls)
	}
}

func TestGlobalPortsPitchforkConfigAndDisabledProxyFallback(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, "config", "work")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.toml")

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "portal"))
	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	pf := &fakePitchfork{
		statusOutput: `{"enabled":false,"scheme":"https","tld":"localhost","port":443,"projects":[]}`,
	}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		app.pitchforkRunner = pf.run
		cmd := app.buildRootCommand()
		cmd.SetArgs(append([]string{"--config", configPath}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	cfgData := `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
canonical_root = "/dev"
home = "/home/work"
ssh = true
read_only_root = true

[ports]
pitchfork_proxy = true
pitchfork_tld = "localhost"

[state]
root = "~/.local/state/work"
`
	if err := atomicWritePrivateFile(configPath, []byte(cfgData)); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if !cfg.Ports.PitchforkProxyEnabled() || cfg.Ports.EffectivePitchforkTLD() != "localhost" {
		t.Fatalf("loaded Ports config = %+v", cfg.Ports)
	}

	// When Pitchfork reports enabled=false, URL must fall back to http://127.0.0.1:<host_port>.
	jsonOut, err := runCLI("on", "fallback", "--workspace", repoDir, "-p", "web:3000", "--json")
	if err != nil {
		t.Fatalf("work on fallback error = %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(jsonOut), &created); err != nil {
		t.Fatalf("decode on --json: %v\n%s", err, jsonOut)
	}
	if len(created.Ports) != 1 {
		t.Fatalf("created.Ports = %+v, want 1", created.Ports)
	}
	if !strings.HasPrefix(created.Ports[0].URL, "http://127.0.0.1:") {
		t.Fatalf("expected loopback fallback URL when Pitchfork proxy disabled, got %q", created.Ports[0].URL)
	}
	if len(pf.calls) < 2 || pf.calls[0][0] != "config" || pf.calls[0][1] != "add" {
		t.Fatalf("expected global pitchfork_proxy=true to invoke pitchfork config add, got %v", pf.calls)
	}
}
