package work

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReservedContainerRootsAndEnvKeysAndRefs(t *testing.T) {
	// /dev itself is allowed as canonical_root, but /dev/shm, /dev/pts, /dev/null, /dev/fd are reserved.
	if err := validateContainerAbsPath("canonical_root", "/dev"); err != nil {
		t.Errorf("expected /dev to be allowed as canonical_root, got %v", err)
	}
	if err := validateContainerAbsPath("project_path", "/dev/my-repo"); err != nil {
		t.Errorf("expected /dev/my-repo to be allowed, got %v", err)
	}
	for _, reserved := range []string{"/dev/shm", "/dev/pts", "/dev/null", "/dev/zero", "/dev/fd", "/dev/tty", "/dev/stderr", "/dev/shm/sub"} {
		if err := validateContainerAbsPath("canonical_root", reserved); err == nil {
			t.Errorf("expected reserved path %q to be rejected", reserved)
		}
	}

	// Reserved env keys rejected in config and exec -e.
	for _, reservedKey := range []string{
		"HOME", "PATH", "USER", "LOGNAME", "SSH_AUTH_SOCK",
		"XDG_CONFIG_HOME", "MISE_TRUSTED_CONFIG_PATHS", "GIT_SSH_COMMAND", "WORK_SESSION_NAME",
	} {
		if err := validateContainerEnvKey(reservedKey); err == nil {
			t.Errorf("expected reserved env key %q to be rejected", reservedKey)
		}
		if _, err := parseExecEnvFlags([]string{reservedKey + "=evil"}); err == nil {
			t.Errorf("expected exec -e %s=evil to be rejected", reservedKey)
		}
	}
	if err := validateContainerEnvKey("OPENAI_API_KEY"); err != nil {
		t.Errorf("expected OPENAI_API_KEY to be allowed, got %v", err)
	}

	// Image refs & container names reject leading dash, whitespace, control chars.
	for _, bad := range []string{"", "-evil", "bad image", "bad\nimg", "bad\x00img"} {
		if err := validateContainerImageRef("image", bad); err == nil {
			t.Errorf("expected invalid image ref %q to be rejected", bad)
		}
		if err := validateContainerName(bad); err == nil {
			t.Errorf("expected invalid container name %q to be rejected", bad)
		}
	}
}

func TestConfigWorkspaceMatchByPathAndCacheRootRule(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "my-workspace")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(tmp, "state")

	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	cfgContent := `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "` + stateRoot + `"
cache_root = "` + filepath.Join(stateRoot, "custom-cache") + `"

[hosts.devbox]
target = "dev@remote-box"

[workspaces.demo]
path = "` + wsDir + `"
image = "custom:latest"
ports = ["web:3000", 8080]
profile = "restricted"
trust_mise = true
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	alias, ws, ok := cfg.ResolveWorkspaceByPath(wsDir)
	if !ok || alias != "demo" || ws.Image != "custom:latest" || !ws.TrustMise {
		t.Fatalf("ResolveWorkspaceByPath failed: ok=%v alias=%q ws=%+v", ok, alias, ws)
	}
	target, _ := cfg.ResolveHostAlias("devbox")
	if target != "dev@remote-box" {
		t.Fatalf("ResolveHostAlias = %q, want dev@remote-box", target)
	}

	// state.cache_root outside state.root must fail validation.
	badCfgPath := filepath.Join(cfgDir, "bad-config.toml")
	badContent := `
[container]
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "` + stateRoot + `"
cache_root = "` + filepath.Join(tmp, "outside-cache") + `"
`
	if err := os.WriteFile(badCfgPath, []byte(badContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badCfgPath); err == nil {
		t.Fatalf("expected cache_root outside state.root to fail validation")
	}
}

func TestRemoteArgv64VerbatimRoundTrip(t *testing.T) {
	original := []string{"exec", "my-sess", "--host", "remote-box", "--", "sh", "-c", "echo 'hello $WORLD' && printf \"%s\\n\" \"a b\""}
	host, hasHost, _, _, forwarded, err := extractHostFlag(original)
	if err != nil {
		t.Fatalf("extractHostFlag: %v", err)
	}
	if !hasHost || host != "remote-box" {
		t.Fatalf("host = %q (hasHost=%v), want remote-box", host, hasHost)
	}
	encoded, err := encodeArgv64(forwarded)
	if err != nil {
		t.Fatalf("encodeArgv64: %v", err)
	}
	decoded, err := decodeArgv64IfPresent([]string{"--argv64", encoded})
	if err != nil {
		t.Fatalf("decodeArgv64IfPresent: %v", err)
	}
	if !slices.Equal(decoded, forwarded) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", decoded, forwarded)
	}
}

func TestConfigRejectsWorkspaceHostAndDurationOverflowAndMountColon(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(tmp, "state")

	// 1. Removed dead [workspaces.*].host field must be rejected by DisallowUnknownFields.
	wsHostCfg := filepath.Join(cfgDir, "ws-host.toml")
	writeTestWorkConfig(t, wsHostCfg, `
[container]
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"

[workspaces.demo]
path = "`+filepath.Join(tmp, "ws")+`"
host = "devbox"
`)
	if _, err := LoadConfig(wsHostCfg); err == nil {
		t.Fatalf("expected unknown [workspaces.demo].host key to fail config load")
	}

	// 2. Colon and control chars rejected in state.root and state.cache_root.
	for _, badRoot := range []string{
		filepath.Join(tmp, "bad:state"),
		filepath.Join(tmp, "bad\nstate"),
		filepath.Join(tmp, "bad\x1fstate"),
		filepath.Join(tmp, "bad\x7fstate"),
	} {
		cfg := &Config{
			Container: ContainerConfig{
				BaseImage: defaultBuiltImage,
				Shell:     "/bin/bash",
			},
			State: StateConfig{Root: badRoot},
		}
		if err := cfg.validate(); err == nil {
			t.Errorf("expected state.root %q to fail validation", badRoot)
		}
		if _, err := cfg.StateRootPath(); err == nil {
			t.Errorf("expected StateRootPath(%q) to fail", badRoot)
		}
	}
	{
		cfg := &Config{
			Container: ContainerConfig{
				BaseImage: defaultBuiltImage,
				Shell:     "/bin/bash",
			},
			State: StateConfig{
				Root:      stateRoot,
				CacheRoot: filepath.Join(stateRoot, "bad:cache"),
			},
		}
		if err := cfg.validate(); err == nil {
			t.Errorf("expected state.cache_root with ':' to fail validation")
		}
	}

	// 3. parseHumanDuration overflow guard rejects huge durations like 30501w instead of wrapping.
	for _, overflow := range []string{"30501w", "15251w", "15250w1000h", "99999999999999999999w"} {
		if d, err := parseHumanDuration(overflow); err == nil {
			t.Errorf("parseHumanDuration(%q) = %v, want overflow error", overflow, d)
		}
	}
	if d, err := parseHumanDuration("2w3d4h"); err != nil || d != (2*7*24+3*24+4)*time.Hour {
		t.Errorf("parseHumanDuration(2w3d4h) = %v, %v", d, err)
	}
}

func TestRuntimeMountHardeningLabelsAndInspectTypeContainer(t *testing.T) {
	// 1. Mount source, SSHRelayDir, and SSH_AUTH_SOCK reject ':' and control chars.
	baseSpec := containerStartSpec{
		Name:  "work-test",
		Image: defaultBuiltImage,
	}
	for _, bad := range []string{"/tmp/has:colon", "/tmp/has\nnewline", "/tmp/has\x7fdel", "/tmp/has\x01ctrl"} {
		specWithMount := baseSpec
		specWithMount.Mounts = []mountSpec{{Source: bad, Target: "/dev/demo"}}
		if err := validateDockerStartSpec(specWithMount, ""); err == nil {
			t.Errorf("validateDockerStartSpec should reject mount source %q", bad)
		}
		if err := validateAppleStartSpec(specWithMount); err == nil {
			t.Errorf("validateAppleStartSpec should reject mount source %q", bad)
		}
		specWithRelay := baseSpec
		specWithRelay.SSH = true
		specWithRelay.SSHRelayDir = bad
		if err := validateDockerStartSpec(specWithRelay, ""); err == nil {
			t.Errorf("validateDockerStartSpec should reject SSHRelayDir %q", bad)
		}
		specWithSSH := baseSpec
		specWithSSH.SSH = true
		if err := validateDockerStartSpec(specWithSSH, bad); err == nil {
			t.Errorf("validateDockerStartSpec should reject SSH_AUTH_SOCK %q", bad)
		}
	}

	// 2. Sorted --label k=v flags in dockerRunArgs & appleRunArgs, plus Linux never mounts raw SSH_AUTH_SOCK.
	labeledSpec := containerStartSpec{
		Name:  "work-labeled",
		Image: defaultBuiltImage,
		SSH:   true,
		Labels: map[string]string{
			"z.key": "z-val",
			"a.key": "a-val",
			"m.key": "m-val",
		},
	}
	dArgsLinux, dEnvLinux := dockerRunArgs(labeledSpec, "linux")
	wantLabels := []string{"--label", "a.key=a-val", "--label", "m.key=m-val", "--label", "z.key=z-val"}
	foundAt := -1
	for i := 0; i <= len(dArgsLinux)-len(wantLabels); i++ {
		if slices.Equal(dArgsLinux[i:i+len(wantLabels)], wantLabels) {
			foundAt = i
			break
		}
	}
	if foundAt < 0 {
		t.Fatalf("dockerRunArgs missing sorted --label flags %v in %v", wantLabels, dArgsLinux)
	}
	// On Linux with empty SSHRelayDir, dockerRunArgs MUST NOT mount raw host SSH_AUTH_SOCK.
	for _, arg := range dArgsLinux {
		if strings.Contains(arg, dockerHostSSHAuthSock) {
			t.Errorf("Linux dockerRunArgs must not mount %s directly: %v", dockerHostSSHAuthSock, dArgsLinux)
		}
	}
	if slices.Contains(dEnvLinux, "SSH_AUTH_SOCK="+dockerHostSSHAuthSock) {
		t.Errorf("Linux dockerRunArgs must not set host-services SSH_AUTH_SOCK: %v", dEnvLinux)
	}

	// On macOS Docker Desktop, /run/host-services/ssh-auth.sock still works.
	dArgsDarwin, dEnvDarwin := dockerRunArgs(labeledSpec, "darwin")
	if !slices.Contains(dArgsDarwin, dockerHostSSHAuthSock+":"+dockerHostSSHAuthSock) {
		t.Errorf("darwin dockerRunArgs missing Docker Desktop SSH socket mount: %v", dArgsDarwin)
	}
	if !slices.Contains(dEnvDarwin, "SSH_AUTH_SOCK="+dockerHostSSHAuthSock) {
		t.Errorf("darwin dockerRunArgs missing SSH_AUTH_SOCK env: %v", dEnvDarwin)
	}

	// Apple runtime also emits sorted --label flags.
	aArgs, _ := appleRunArgs(labeledSpec)
	foundApple := false
	for i := 0; i <= len(aArgs)-len(wantLabels); i++ {
		if slices.Equal(aArgs[i:i+len(wantLabels)], wantLabels) {
			foundApple = true
			break
		}
	}
	if !foundApple {
		t.Fatalf("appleRunArgs missing sorted --label flags %v in %v", wantLabels, aArgs)
	}

	// 3. docker inspect uses --type container for both InspectState and InspectLabel.
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(tmp, "docker-args.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + logFile + `'
case "$*" in
  *"{{.State.Status}}"*) echo "running" ;;
  *"co.2h2d.work.session"*) echo "sess-1" ;;
  *"co.2h2d.work.absent"*) echo "<no value>" ;;
  *) echo "unexpected args: $*" >&2; exit 1 ;;
esac
`
	writeTestExecutable(t, fakeBin, "docker", script)
	t.Setenv("PATH", fakeBin)

	rt := &dockerRuntime{goos: "linux"}
	st, err := rt.InspectState(context.Background(), "work-s1")
	if err != nil || st != containerStateRunning {
		t.Fatalf("InspectState = (%q, %v), want (running, nil)", st, err)
	}
	val, err := rt.InspectLabel(context.Background(), "work-s1", "co.2h2d.work.session")
	if err != nil || val != "sess-1" {
		t.Fatalf("InspectLabel(present) = (%q, %v), want (sess-1, nil)", val, err)
	}
	absentVal, err := rt.InspectLabel(context.Background(), "work-s1", "co.2h2d.work.absent")
	if err != nil || absentVal != "" {
		t.Fatalf("InspectLabel(absent) = (%q, %v), want ('', nil)", absentVal, err)
	}
	loggedBytes := readTestFileInDir(t, tmp, "docker-args.log")
	lines := splitLines(strings.TrimSpace(string(loggedBytes)))
	if len(lines) != 3 {
		t.Fatalf("expected 3 docker inspect calls, got %d: %v", len(lines), lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "inspect --type container --format ") {
			t.Errorf("docker inspect call missing --type container: %q", line)
		}
	}

	// Apple label JSON parsing.
	if got := parseAppleInspectLabel(`[{"configuration":{"labels":{"co.2h2d.work.session":"s9"}}}]`, "co.2h2d.work.session"); got != "s9" {
		t.Errorf("parseAppleInspectLabel = %q, want s9", got)
	}
}

func writeTestExecutable(t *testing.T, dir string, name string, content string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	if err := root.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := root.Chmod(name, 0o700); err != nil {
		t.Fatalf("chmod %s: %v", name, err)
	}
}

func readTestFileInDir(t *testing.T, dir string, name string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

func TestSSHRelayInRootInvariant(t *testing.T) {
	// Use /tmp via TMPDIR so macOS long /var/folders paths do not consume the 104-byte sun_path budget.
	t.Setenv("TMPDIR", string(filepath.Separator)+"tmp")
	shortBase := t.TempDir()
	shortStateRoot := filepath.Join(shortBase, "st")
	if err := os.MkdirAll(shortStateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	session := SessionSpec{Name: "relay-sess"}

	relayDir, err := prepareLinuxSSHRelayDir("linux", runtimeDocker, true, shortStateRoot, session)
	if err != nil {
		t.Fatalf("prepareLinuxSSHRelayDir: %v", err)
	}
	if !isPathWithin(relayDir, shortStateRoot) {
		t.Fatalf("relayDir %q must be strictly inside stateRoot %q", relayDir, shortStateRoot)
	}
	rel, err := filepath.Rel(shortStateRoot, relayDir)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || parts[0] != "r" || len(parts[1]) != 16 {
		t.Fatalf("relayDir relative path = %q, want r/<16hex>", rel)
	}
	if err := validateWritableMountRule([]mountSpec{{Source: relayDir, Target: containerSSHRelayDir, ReadOnly: false}}, shortStateRoot); err != nil {
		t.Fatalf("relayDir failed validateWritableMountRule: %v", err)
	}

	// Overly long state.root MUST fail closed with a clear actionable error (never fall back to /tmp/work-ssh-*).
	longStateRoot := filepath.Join(shortBase, strings.Repeat("a", 100))
	gotDir, err := prepareLinuxSSHRelayDir("linux", runtimeDocker, true, longStateRoot, session)
	if err == nil {
		t.Fatalf("expected overly long state.root to fail closed, got %q", gotDir)
	}
	if ExitCodeForError(err) != ExitUsage {
		t.Errorf("long state.root exit = %d, want %d (err=%v)", ExitCodeForError(err), ExitUsage, err)
	}
	if !strings.Contains(err.Error(), "shorter state.root") {
		t.Errorf("expected actionable error mentioning shorter state.root, got %q", err.Error())
	}

	// startSSHAgentRelay must also reject ':' / control chars in SSH_AUTH_SOCK.
	if _, err := startSSHAgentRelay(relayDir, "/tmp/bad:agent.sock"); err == nil {
		t.Errorf("expected startSSHAgentRelay to reject ':' in SSH_AUTH_SOCK")
	}

	// Distinct SessionIDs produce distinct relay dirs.
	dirA, err := sessionSSHRelayDir(shortStateRoot, SessionSpec{Name: "a", SessionID: "0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	dirB, err := sessionSSHRelayDir(shortStateRoot, SessionSpec{Name: "b", SessionID: "fedcba9876543210fedcba9876543210"})
	if err != nil {
		t.Fatal(err)
	}
	if dirA == dirB {
		t.Fatalf("expected distinct relay dirs for distinct SessionIDs, got %q", dirA)
	}
}

func TestDockerEnvFileAndCacheRootValidation(t *testing.T) {
	// 1. Docker --env-file keeps HOME/PATH/secrets out of CLI argv and child env.
	entries := []string{"HOME=/home/work", "PATH=/mise/shims:/usr/bin", "API_TOKEN=super-secret-value"}
	envFile, cleanup, err := writeDockerEnvFile(entries)
	if err != nil {
		t.Fatalf("writeDockerEnvFile: %v", err)
	}
	defer cleanup()
	info, err := os.Stat(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("envFile mode = %o, want 0600", info.Mode().Perm())
	}
	spec := containerStartSpec{Name: "work-env-test", Image: defaultBuiltImage, Env: entries}
	args, extraEnv := dockerRunArgsWithEnvFile(spec, "linux", envFile)
	if !slices.Contains(args, "--env-file") || !slices.Contains(args, envFile) {
		t.Fatalf("expected --env-file %s in args: %v", envFile, args)
	}
	if slices.Contains(args, "super-secret-value") || len(extraEnv) != 0 {
		t.Fatalf("expected zero secret values on argv and zero extraEnv clobbering host HOME/PATH; args=%v extraEnv=%v", args, extraEnv)
	}

	// 2. state.cache_root rejects state.root itself and host-private store subdirs,
	// and normalizes <state.root>/cache -> cache/shared.
	stateRoot := filepath.Join(t.TempDir(), "state")
	for _, bad := range []string{
		stateRoot,
		filepath.Join(stateRoot, "sessions"),
		filepath.Join(stateRoot, "archive"),
		filepath.Join(stateRoot, "locks"),
		filepath.Join(stateRoot, "r"),
	} {
		if _, err := resolveContainerCacheRelPath(stateRoot, bad); err == nil {
			t.Errorf("expected resolveContainerCacheRelPath(%q) to fail", bad)
		}
	}
	gotRel, err := resolveContainerCacheRelPath(stateRoot, filepath.Join(stateRoot, "cache"))
	if err != nil || gotRel != "cache/shared" {
		t.Fatalf("resolveContainerCacheRelPath(cache) = (%q, %v), want (cache/shared, nil)", gotRel, err)
	}
}

func TestInitResolvesRelativeConfigAndDoctorReportsStaleStages(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "cwd")
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Chdir(workDir)

	rt := newFakeLifecycleRuntime(t)
	relCfg := filepath.Join("relcfg", "config.toml")
	code, stdout, stderr := runTestApp(t, relCfg, rt, "init", "--runtime", "docker")
	if code != ExitSuccess {
		t.Fatalf("init with relative --config exit = %d, stderr=%s", code, stderr)
	}
	expectedAbs, err := filepath.Abs(relCfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Initialized "+expectedAbs) {
		t.Fatalf("expected init output to report absolute config path %q, got:\n%s", expectedAbs, stdout)
	}
	if _, err := os.Stat(expectedAbs); err != nil {
		t.Fatalf("expected config file at %s: %v", expectedAbs, err)
	}

	// Plant leftover .stage-* directories in state.root and under sessions/<sess>/.
	stateRoot := filepath.Join(fakeHome, ".local", "state", "work")
	staleTop := filepath.Join(stateRoot, ".stage-aborted-1234")
	staleAttach := filepath.Join(stateRoot, "sessions", "s1", ".stage-attach-5678")
	if err := os.MkdirAll(staleTop, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(staleAttach, 0o700); err != nil {
		t.Fatal(err)
	}

	// Doctor JSON should warn about leftover staging dirs.
	code, docOut, docErr := runTestApp(t, expectedAbs, rt, "doctor", "--json")
	if code != ExitSuccess {
		t.Fatalf("doctor --json (non-strict) exit = %d, stdout=%s stderr=%s", code, docOut, docErr)
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(docOut), &report); err != nil {
		t.Fatalf("unmarshal doctor report: %v\nstdout=%s", err, docOut)
	}
	foundStageWarn := false
	for _, chk := range report.Checks {
		if chk.ID == "state.staging" {
			foundStageWarn = true
			if chk.Status != doctorStatusWarn {
				t.Errorf("state.staging status = %q, want warn", chk.Status)
			}
			if !strings.Contains(chk.Message, ".stage-aborted-1234") || !strings.Contains(chk.Message, ".stage-attach-5678") {
				t.Errorf("state.staging message missing stale dir names: %q", chk.Message)
			}
		}
	}
	if !foundStageWarn {
		t.Fatalf("expected state.staging check in doctor report: %+v", report.Checks)
	}

	// Doctor --strict must exit non-zero when stale staging directories exist.
	if strictCode, _, _ := runTestApp(t, expectedAbs, rt, "doctor", "--strict", "--json"); strictCode == ExitSuccess {
		t.Errorf("expected doctor --strict to exit non-zero with leftover staging dirs")
	}
}

func TestContainerfilesIdenticalAndCacheDir(t *testing.T) {
	assetsBytes, err := os.ReadFile(filepath.Join("assets", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatalf("read assets Containerfile: %v", err)
	}
	docsBytes, err := os.ReadFile(filepath.Join("..", "..", "docs", "images", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatalf("read docs Containerfile: %v", err)
	}
	if string(assetsBytes) != string(docsBytes) {
		t.Fatalf("assets and docs debian13-mise.Containerfile differ")
	}
	if !slices.Contains(splitLines(string(assetsBytes)), "ENV MISE_CACHE_DIR=/cache/mise") {
		t.Fatalf("expected ENV MISE_CACHE_DIR=/cache/mise in Containerfile")
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
