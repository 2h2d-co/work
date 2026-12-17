package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type fakeLifecycleRuntime struct {
	localExporterRuntime
	mu             sync.Mutex
	states         map[string]containerState
	labels         map[string]map[string]string
	startSpecs     map[string]containerStartSpec
	lastExecSpec   containerExecSpec
	startCount     map[string]int
	removeCount    map[string]int
	failNextStart  error
	failNextRemove error
	availableErr   error
	publishedPorts map[string][]publishedPort
}

func newFakeLifecycleRuntime(t *testing.T) *fakeLifecycleRuntime {
	t.Helper()
	return &fakeLifecycleRuntime{
		localExporterRuntime: localExporterRuntime{t: t},
		states:               make(map[string]containerState),
		labels:               make(map[string]map[string]string),
		startSpecs:           make(map[string]containerStartSpec),
		startCount:           make(map[string]int),
		removeCount:          make(map[string]int),
		publishedPorts:       make(map[string][]publishedPort),
	}
}

func (f *fakeLifecycleRuntime) Available(_ context.Context) error { return f.availableErr }

func (f *fakeLifecycleRuntime) StartContainer(_ context.Context, spec containerStartSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextStart != nil {
		err := f.failNextStart
		f.failNextStart = nil
		return err
	}
	f.states[spec.Name] = containerStateRunning
	f.labels[spec.Name] = maps.Clone(spec.Labels)
	f.startSpecs[spec.Name] = spec
	f.startCount[spec.Name]++
	return nil
}

func (f *fakeLifecycleRuntime) InspectState(_ context.Context, name string) (containerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[name]
	if !ok {
		return containerStateMissing, nil
	}
	return st, nil
}

func (f *fakeLifecycleRuntime) InspectLabel(_ context.Context, name string, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lbls, ok := f.labels[name]
	if !ok {
		return "", nil
	}
	return lbls[key], nil
}

func (f *fakeLifecycleRuntime) InspectPorts(_ context.Context, name string) ([]publishedPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.publishedPorts[name]), nil
}

func (f *fakeLifecycleRuntime) Exec(_ context.Context, spec containerExecSpec, _ io.Reader, stdout io.Writer, _ io.Writer) error {
	f.mu.Lock()
	f.lastExecSpec = spec
	f.mu.Unlock()
	if stdout != nil {
		_, _ = io.WriteString(stdout, "exec-ok\n")
	}
	return nil
}

func (f *fakeLifecycleRuntime) Remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextRemove != nil {
		err := f.failNextRemove
		f.failNextRemove = nil
		return err
	}
	delete(f.states, name)
	delete(f.labels, name)
	f.removeCount[name]++
	return nil
}

func mustSessionSpec(t *testing.T, stateRoot string, name string) SessionSpec {
	t.Helper()
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore(%s): %v", stateRoot, err)
	}
	spec, _, err := store.Get(name)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", name, err)
	}
	return spec
}

func runTestApp(t *testing.T, cfgPath string, rt containerRuntime, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := &App{
		version: "0.6.0-test",
		stdin:   strings.NewReader(""),
		out:     &stdout,
		errOut:  &stderr,
	}
	if rt != nil {
		app.runtimeFactory = func(_ string) (containerRuntime, error) {
			return rt, nil
		}
	}
	fullArgs := append([]string{"--config", cfgPath}, args...)
	code := app.execute(fullArgs)
	return code, stdout.String(), stderr.String()
}

func writeTestWorkConfig(t *testing.T, cfgPath string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCLIInitAndDoctorContracts(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	rt := newFakeLifecycleRuntime(t)

	// Empty --home and --canonical-root must fail with ExitUsage (2).
	if code, _, _ := runTestApp(t, cfgPath, rt, "init", "--home", ""); code != ExitUsage {
		t.Fatalf("init --home '' exit = %d, want %d", code, ExitUsage)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "init", "--canonical-root", "   "); code != ExitUsage {
		t.Fatalf("init --canonical-root '   ' exit = %d, want %d", code, ExitUsage)
	}

	// Doctor before init fails with exit 1; --json emits single stdout report and ZERO stderr JSON.
	code, stdout, stderr := runTestApp(t, cfgPath, rt, "doctor", "--json")
	if code != 1 {
		t.Fatalf("doctor before init exit = %d, want 1", code)
	}
	if strings.TrimSpace(stderr) != "" {
		t.Fatalf("doctor --json must not emit duplicate stderr JSON, got: %q", stderr)
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("parse doctor JSON: %v\nstdout=%s", err, stdout)
	}
	if report.Failures == 0 || report.Status != doctorStatusFail {
		t.Fatalf("expected doctor failures before init, got %+v", report)
	}

	// Fresh init succeeds.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init exit = %d, stderr=%s", code, stderr)
	}

	// Duplicate init without --force fails with ExitConflict (4).
	if code, _, stderr := runTestApp(t, cfgPath, rt, "init", "--runtime", "docker"); code != ExitConflict {
		t.Fatalf("duplicate init exit = %d, want %d (stderr=%s)", code, ExitConflict, stderr)
	}

	// Init --force overwrites cleanly.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "init", "--runtime", "docker", "--force"); code != ExitSuccess {
		t.Fatalf("init --force exit = %d, stderr=%s", code, stderr)
	}

	// Doctor after init passes cleanly.
	code, stdout, stderr = runTestApp(t, cfgPath, rt, "doctor", "--json")
	if code != ExitSuccess {
		t.Fatalf("doctor after init exit = %d, stdout=%s stderr=%s", code, stdout, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("parse passing doctor JSON: %v", err)
	}
	if report.Failures != 0 {
		t.Fatalf("expected 0 doctor failures, got %+v", report)
	}
}

func TestCLIEnvPassthroughIntersectionAndExecValidation(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("ALLOW_BOTH", "both-secret")
	t.Setenv("GLOBAL_ONLY", "global-secret")
	t.Setenv("WS_ONLY", "ws-secret")
	t.Setenv("EXEC_HOST_VAR", "exec-host-val")

	repoMatched := filepath.Join(tmp, "matched-repo")
	initTestRepo(t, repoMatched)
	repoUnmatched := filepath.Join(tmp, "unmatched-repo")
	initTestRepo(t, repoUnmatched)

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
env_passthrough = ["ALLOW_BOTH", "GLOBAL_ONLY"]

[state]
root = "`+stateRoot+`"

[workspaces.demo]
path = "`+repoMatched+`"
env_passthrough = ["ALLOW_BOTH", "WS_ONLY"]
trust_mise = true
`)

	rt := newFakeLifecycleRuntime(t)

	// 1. Matched workspace in trusted profile passes ONLY the intersection (ALLOW_BOTH).
	code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-matched", "demo", "-d")
	if code != ExitSuccess {
		t.Fatalf("work on demo failed (%d): %s", code, stderr)
	}
	spec := rt.startSpecs[mustSessionSpec(t, stateRoot, "s-matched").ContainerName]
	if !slices.Contains(spec.Env, "ALLOW_BOTH=both-secret") {
		t.Errorf("expected ALLOW_BOTH to pass via intersection, env=%v", spec.Env)
	}
	if slices.Contains(spec.Env, "GLOBAL_ONLY=global-secret") {
		t.Errorf("GLOBAL_ONLY was not requested by workspace and must NOT pass")
	}
	if slices.Contains(spec.Env, "WS_ONLY=ws-secret") {
		t.Errorf("WS_ONLY was not in global [container] env_passthrough and must NOT pass")
	}
	if !slices.Contains(spec.Env, "MISE_TRUSTED_CONFIG_PATHS=/dev/matched-repo:/home/work:/mise") {
		t.Errorf("expected trust_mise from [workspaces.demo], env=%v", spec.Env)
	}

	// 2. Unmatched workspace (no [workspaces.*] entry) passes ZERO global env_passthrough vars.
	code, _, stderr = runTestApp(t, cfgPath, rt, "on", "s-unmatched", repoUnmatched, "-d")
	if code != ExitSuccess {
		t.Fatalf("work on unmatched failed (%d): %s", code, stderr)
	}
	unmatchedSpec := rt.startSpecs[mustSessionSpec(t, stateRoot, "s-unmatched").ContainerName]
	for _, forbidden := range []string{"ALLOW_BOTH=both-secret", "GLOBAL_ONLY=global-secret", "WS_ONLY=ws-secret"} {
		if slices.Contains(unmatchedSpec.Env, forbidden) {
			t.Errorf("unmatched workspace must not receive %s", forbidden)
		}
	}

	// 3. Restricted & review profiles pass ZERO env_passthrough vars even on matched workspace.
	for _, prof := range []string{profileRestricted, profileReview} {
		sess := "s-" + prof
		code, _, stderr = runTestApp(t, cfgPath, rt, "on", sess, "demo", "--profile", prof, "-d")
		if code != ExitSuccess {
			t.Fatalf("work on %s failed (%d): %s", prof, code, stderr)
		}
		pSpec := rt.startSpecs[mustSessionSpec(t, stateRoot, sess).ContainerName]
		if slices.Contains(pSpec.Env, "ALLOW_BOTH=both-secret") {
			t.Errorf("%s profile must never pass env_passthrough vars", prof)
		}
	}

	// 4. work exec rejects reserved keys and passes allowed -e KEY and -e KEY=VAL.
	for _, badEnv := range []string{"HOME=/tmp", "MISE_TRUSTED_CONFIG_PATHS=/", "GIT_SSH_COMMAND=evil", "SSH_AUTH_SOCK=/tmp/s", "WORK_SESSION_NAME=x"} {
		if code, _, _ := runTestApp(t, cfgPath, rt, "exec", "s-matched", "-e", badEnv, "--", "true"); code != ExitUsage {
			t.Errorf("work exec -e %s exit = %d, want %d", badEnv, code, ExitUsage)
		}
	}
	code, stdout, stderr := runTestApp(t, cfgPath, rt, "exec", "s-matched", "-e", "EXPLICIT_KEY=hello", "-e", "EXEC_HOST_VAR", "--", "env")
	if code != ExitSuccess || !strings.Contains(stdout, "exec-ok") {
		t.Fatalf("work exec failed (%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !slices.Contains(rt.lastExecSpec.Env, "EXPLICIT_KEY=hello") || !slices.Contains(rt.lastExecSpec.Env, "EXEC_HOST_VAR=exec-host-val") {
		t.Fatalf("unexpected exec env: %v", rt.lastExecSpec.Env)
	}
}

func TestCLILifecycleSingleRepoMultiRepoAttachForkArchive(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	piDir := filepath.Join(fakeHome, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(`{"token":"v1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	singleRepo := filepath.Join(tmp, "single")
	initTestRepo(t, singleRepo)

	wsRoot := filepath.Join(tmp, "multi-ws")
	apiRepo := filepath.Join(wsRoot, "api")
	webRepo := filepath.Join(wsRoot, "apps", "web")
	initTestRepo(t, apiRepo)
	initTestRepo(t, webRepo)

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)

	rt := newFakeLifecycleRuntime(t)

	// Reject --detach -- COMMAND and --json -- COMMAND (exit 2).
	if code, _, _ := runTestApp(t, cfgPath, rt, "on", "bad1", singleRepo, "-d", "--", "ls"); code != ExitUsage {
		t.Fatalf("on -d -- ls exit = %d, want %d", code, ExitUsage)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "on", "bad2", singleRepo, "--json", "--", "ls"); code != ExitUsage {
		t.Fatalf("on --json -- ls exit = %d, want %d", code, ExitUsage)
	}
	// Reject invalid branch names (HEAD, @, @{-1}, -bad) with exit 2.
	for _, badBranch := range []string{"HEAD", "@", "@{-1}", "-bad"} {
		if code, _, _ := runTestApp(t, cfgPath, rt, "on", "badb", singleRepo, "--branch", badBranch, "-d"); code != ExitUsage {
			t.Errorf("on --branch %q exit = %d, want %d", badBranch, code, ExitUsage)
		}
	}

	// Failed container start leaves valid stopped session on disk.
	rt.failNextStart = errors.New("boom start failed")
	if code, _, _ := runTestApp(t, cfgPath, rt, "on", "s1", singleRepo, "-d"); code == ExitSuccess {
		t.Fatalf("expected failed container start to return non-zero")
	}
	code, listOut, stderr := runTestApp(t, cfgPath, rt, "list", "--json")
	if code != ExitSuccess {
		t.Fatalf("list failed (%d): %s", code, stderr)
	}
	if !strings.Contains(listOut, `"name":"s1"`) || !strings.Contains(listOut, `"status":"stopped"`) {
		t.Fatalf("expected valid stopped s1 after start failure, got: %s", listOut)
	}

	// Update host auth.json and verify `work resume -d` refreshes it into <session>/home.
	if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(`{"token":"v2-refreshed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "resume", "s1", "-d", "--", "ls"); code != ExitUsage {
		t.Fatalf("resume -d -- ls exit = %d, want %d (stderr=%s)", code, ExitUsage, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "resume", "s1", "-d"); code != ExitSuccess {
		t.Fatalf("resume s1 failed (%d): %s", code, stderr)
	}
	code, pathOut, _ := runTestApp(t, cfgPath, rt, "path", "s1")
	if code != ExitSuccess {
		t.Fatalf("path s1 exit = %d", code)
	}
	wsPath := strings.TrimSpace(pathOut)
	authBytes, err := os.ReadFile(filepath.Join(filepath.Dir(wsPath), "home", ".pi", "agent", "auth.json"))
	if err != nil || string(authBytes) != `{"token":"v2-refreshed"}` {
		t.Fatalf("expected refreshed auth.json on resume, got %q (err=%v)", string(authBytes), err)
	}

	// Mutate & commit in s1, test status, diff, fetch (normal + non-FF conflict + --force).
	if err := os.WriteFile(filepath.Join(wsPath, "feat.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsPath, "add", "feat.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsPath, "commit", "-m", "feat 1"); err != nil {
		t.Fatal(err)
	}
	code, statusOut, stderr := runTestApp(t, cfgPath, rt, "status", "s1", "--json")
	if code != ExitSuccess {
		t.Fatalf("status s1 failed (%d): %s", code, stderr)
	}
	if !strings.Contains(statusOut, `"ahead":1`) {
		t.Fatalf("expected ahead:1 in status, got: %s", statusOut)
	}
	code, diffOut, stderr := runTestApp(t, cfgPath, rt, "diff", "s1")
	if code != ExitSuccess || !strings.Contains(diffOut, "+v1") {
		t.Fatalf("diff s1 failed (%d): out=%s stderr=%s", code, diffOut, stderr)
	}
	code, fetchOut, stderr := runTestApp(t, cfgPath, rt, "fetch", "s1", "--json")
	if code != ExitSuccess || !strings.Contains(fetchOut, `"target_branch":"work/s1"`) {
		t.Fatalf("fetch s1 failed (%d): out=%s stderr=%s", code, fetchOut, stderr)
	}

	// Amend commit -> non-FF fetch rejected with ExitConflict (4), --force succeeds!
	if err := os.WriteFile(filepath.Join(wsPath, "feat.txt"), []byte("v2-amended\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsPath, "add", "feat.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsPath, "commit", "--amend", "-m", "feat 1 amended"); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fetch", "s1"); code != ExitConflict {
		t.Fatalf("non-FF fetch exit = %d, want %d (stderr=%s)", code, ExitConflict, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fetch", "s1", "--force"); code != ExitSuccess {
		t.Fatalf("fetch --force failed (%d): %s", code, stderr)
	}

	// Attach on single-repo session must fail with ExitUsage (2).
	if code, _, _ := runTestApp(t, cfgPath, rt, "attach", "s1", "api"); code != ExitUsage {
		t.Fatalf("attach on single-repo session exit = %d, want %d", code, ExitUsage)
	}

	// Fork refuses running source without --stop (ExitConflict=4).
	if code, _, _ := runTestApp(t, cfgPath, rt, "fork", "s1", "s2"); code != ExitConflict {
		t.Fatalf("fork running without --stop exit = %d, want %d", code, ExitConflict)
	}
	// Stop s1, plant .git/index.lock -> fork refuses with ExitConflict (4).
	if code, _, stderr := runTestApp(t, cfgPath, rt, "stop", "s1"); code != ExitSuccess {
		t.Fatalf("stop s1 failed (%d): %s", code, stderr)
	}
	idxLock := filepath.Join(wsPath, ".git", "index.lock")
	if err := os.WriteFile(idxLock, []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "fork", "s1", "s2"); code != ExitConflict {
		t.Fatalf("fork with index.lock exit = %d, want %d", code, ExitConflict)
	}
	_ = os.Remove(idxLock)

	// Fork stopped s1 -> s2 cleanly.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fork", "s1", "s2", "--json"); code != ExitSuccess {
		t.Fatalf("fork s1 -> s2 failed (%d): %s", code, stderr)
	}

	// Multi-repo session + live quiesced attach that restarts running container!
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "multi", wsRoot, "--workspace-root", "--repo", "api", "-d"); code != ExitSuccess {
		t.Fatalf("on multi failed (%d): %s", code, stderr)
	}
	multiCName := mustSessionSpec(t, stateRoot, "multi").ContainerName
	startsBefore := rt.startCount[multiCName]
	removesBefore := rt.removeCount[multiCName]
	if code, _, stderr := runTestApp(t, cfgPath, rt, "attach", "multi", "apps/web", "--json"); code != ExitSuccess {
		t.Fatalf("attach apps/web failed (%d): %s", code, stderr)
	}
	if rt.removeCount[multiCName] != removesBefore+1 {
		t.Errorf("attach did not quiesce/remove running container (removes=%d, before=%d)", rt.removeCount[multiCName], removesBefore)
	}
	if rt.startCount[multiCName] != startsBefore+1 {
		t.Errorf("attach did not restart previously running container (starts=%d, before=%d)", rt.startCount[multiCName], startsBefore)
	}
	// Multi-repo status & diff work cleanly.
	code, mStatus, stderr := runTestApp(t, cfgPath, rt, "status", "multi", "--json")
	if code != ExitSuccess || !strings.Contains(mStatus, `"name":"api"`) || !strings.Contains(mStatus, `"name":"apps/web"`) {
		t.Fatalf("multi status failed (%d): out=%s stderr=%s", code, mStatus, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "diff", "multi", "--repo", "apps/web", "--stat"); code != ExitSuccess {
		t.Fatalf("multi diff --repo apps/web failed (%d): %s", code, stderr)
	}

	// Archive (work rm), list --archived, restore, purge --all-archived!
	code, rmOut, stderr := runTestApp(t, cfgPath, rt, "rm", "s1", "--json")
	if code != ExitSuccess {
		t.Fatalf("rm s1 failed (%d): %s", code, stderr)
	}
	var rmRes struct {
		ArchivedID string `json:"archived_id"`
	}
	if err := json.Unmarshal([]byte(rmOut), &rmRes); err != nil || rmRes.ArchivedID == "" {
		t.Fatalf("unexpected rm output: %s", rmOut)
	}
	code, archList, _ := runTestApp(t, cfgPath, rt, "list", "--archived", "--json")
	if code != ExitSuccess || !strings.Contains(archList, rmRes.ArchivedID) {
		t.Fatalf("list --archived missing %s: %s", rmRes.ArchivedID, archList)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "restore", rmRes.ArchivedID, "--name", "s1-restored"); code != ExitSuccess {
		t.Fatalf("restore failed (%d): %s", code, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "rm", "s1-restored"); code != ExitSuccess {
		t.Fatalf("rm s1-restored failed (%d): %s", code, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "rm", "s2"); code != ExitSuccess {
		t.Fatalf("rm s2 failed (%d): %s", code, stderr)
	}
	// Purge invalid combinations rejected with ExitUsage (2).
	if code, _, _ := runTestApp(t, cfgPath, rt, "purge"); code != ExitUsage {
		t.Fatalf("purge with no args exit = %d, want %d", code, ExitUsage)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "purge", "id", "--all-archived"); code != ExitUsage {
		t.Fatalf("purge id --all-archived exit = %d, want %d", code, ExitUsage)
	}
	// Purge --all-archived removes all archived entries and NEVER deletes active `multi`!
	code, purgeOut, stderr := runTestApp(t, cfgPath, rt, "purge", "--all-archived", "--json")
	if code != ExitSuccess {
		t.Fatalf("purge --all-archived failed (%d): %s", code, stderr)
	}
	if !strings.Contains(purgeOut, "s1-restored.") || !strings.Contains(purgeOut, "s2.") {
		t.Fatalf("expected both archived sessions purged, got: %s", purgeOut)
	}
	code, activeList, _ := runTestApp(t, cfgPath, rt, "list", "--archived", "--json")
	if code != ExitSuccess || !strings.Contains(activeList, `"name":"multi"`) || strings.Contains(activeList, `"archived_id"`) {
		t.Fatalf("expected only active multi session remaining, got: %s", activeList)
	}
}

func TestCLIWorkOnPrePublishValidationAndNotFoundExitCodes(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	// 1. Non-existent workspace path returns ExitNotFound (3).
	missingPath := filepath.Join(tmp, "does-not-exist")
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-missing", missingPath, "-d"); code != ExitNotFound {
		t.Fatalf("on non-existent path exit = %d, want %d (stderr=%s)", code, ExitNotFound, stderr)
	}

	// 2. Trailing '.' in session name returns ExitUsage (2).
	validRepo := filepath.Join(tmp, "valid-repo")
	initTestRepo(t, validRepo)
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "bad.", validRepo, "-d"); code != ExitUsage {
		t.Fatalf("on trailing dot session name exit = %d, want %d (stderr=%s)", code, ExitUsage, stderr)
	}

	// 3. Repo directory named "console" resolves to reserved /dev/console -> rejected
	// pre-publish with ExitUsage (2), leaving ZERO session or stage directory on disk.
	consoleRepo := filepath.Join(tmp, "console")
	initTestRepo(t, consoleRepo)
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-console", consoleRepo, "-d"); code != ExitUsage {
		t.Fatalf("on /dev/console repo exit = %d, want %d (stderr=%s)", code, ExitUsage, stderr)
	}
	if _, err := os.Lstat(filepath.Join(stateRoot, "sessions", "s-console")); !os.IsNotExist(err) {
		t.Fatalf("reserved /dev/console must not publish a session directory")
	}

	// 4. Colon in --mount-path and overlap with container.home rejected pre-publish with ExitUsage (2).
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-colon", validRepo, "--mount-path", "/dev/my:repo", "-d"); code != ExitUsage {
		t.Fatalf("on colon mount-path exit = %d, want %d (stderr=%s)", code, ExitUsage, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-overlap", validRepo, "--mount-path", "/home/work/proj", "-d"); code != ExitUsage {
		t.Fatalf("on overlapping mount-path exit = %d, want %d (stderr=%s)", code, ExitUsage, stderr)
	}

	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	stages, err := store.ListStaleStages()
	if err != nil || len(stages) != 0 {
		t.Fatalf("expected zero stale stage dirs after pre-publish rejections, got %v (err=%v)", stages, err)
	}
	sessions, err := store.List(true)
	if err != nil || len(sessions) != 0 {
		t.Fatalf("expected zero sessions published after pre-publish rejections, got %v (err=%v)", sessions, err)
	}
}

func TestCLISharedCacheChmod755DoesNotBrickStopOrList(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-cache", repo, "-d"); code != ExitSuccess {
		t.Fatalf("work on failed (%d): %s", code, stderr)
	}

	// Simulate container running `chmod 755 /cache` (which maps to <state.root>/cache/shared).
	cacheParentRoot, err := openRealDirRoot(filepath.Join(stateRoot, "cache"), "cache parent")
	if err != nil {
		t.Fatal(err)
	}
	if err := cacheParentRoot.Chmod("shared", 0o755); err != nil {
		_ = cacheParentRoot.Close()
		t.Fatal(err)
	}
	_ = cacheParentRoot.Close()

	// Both `work list` and `work stop` must continue working cleanly.
	if code, out, stderr := runTestApp(t, cfgPath, rt, "list", "--json"); code != ExitSuccess || !strings.Contains(out, `"name":"s-cache"`) {
		t.Fatalf("work list broken after chmod 755 on shared cache (%d): out=%s stderr=%s", code, out, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "stop", "s-cache"); code != ExitSuccess {
		t.Fatalf("work stop broken after chmod 755 on shared cache (%d): stderr=%s", code, stderr)
	}
}

func TestCLIRevokedEnvPassthroughDroppedOnRestartAndFork(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("KEEP_KEY", "keep-val")
	t.Setenv("REVOKE_KEY", "revoke-val")

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
env_passthrough = ["KEEP_KEY", "REVOKE_KEY"]

[state]
root = "`+stateRoot+`"

[workspaces.demo]
path = "`+repo+`"
env_passthrough = ["KEEP_KEY", "REVOKE_KEY"]
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-env", "demo", "-d"); code != ExitSuccess {
		t.Fatalf("work on failed (%d): %s", code, stderr)
	}
	cname := mustSessionSpec(t, stateRoot, "s-env").ContainerName
	if !slices.Contains(rt.startSpecs[cname].Env, "REVOKE_KEY=revoke-val") || !slices.Contains(rt.startSpecs[cname].Env, "KEEP_KEY=keep-val") {
		t.Fatalf("expected both env vars initially, got %v", rt.startSpecs[cname].Env)
	}

	// Stop session and revoke REVOKE_KEY from config.toml.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "stop", "s-env"); code != ExitSuccess {
		t.Fatalf("stop failed (%d): %s", code, stderr)
	}
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
env_passthrough = ["KEEP_KEY"]

[state]
root = "`+stateRoot+`"

[workspaces.demo]
path = "`+repo+`"
env_passthrough = ["KEEP_KEY", "REVOKE_KEY"]
`)

	// Restart via `work resume -d` -> REVOKE_KEY must be dropped immediately.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "resume", "s-env", "-d"); code != ExitSuccess {
		t.Fatalf("resume failed (%d): %s", code, stderr)
	}
	if slices.Contains(rt.startSpecs[cname].Env, "REVOKE_KEY=revoke-val") {
		t.Fatalf("revoked env var REVOKE_KEY leaked on resume: %v", rt.startSpecs[cname].Env)
	}
	if !slices.Contains(rt.startSpecs[cname].Env, "KEEP_KEY=keep-val") {
		t.Fatalf("allowed env var KEEP_KEY missing on resume: %v", rt.startSpecs[cname].Env)
	}

	// Stop again and revoke KEEP_KEY at the workspace level -> `work exec` and `work fork` drop it too.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "stop", "s-env"); code != ExitSuccess {
		t.Fatalf("stop 2 failed (%d): %s", code, stderr)
	}
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
env_passthrough = ["KEEP_KEY"]

[state]
root = "`+stateRoot+`"

[workspaces.demo]
path = "`+repo+`"
env_passthrough = []
`)
	if code, _, stderr := runTestApp(t, cfgPath, rt, "exec", "s-env", "--", "true"); code != ExitSuccess {
		t.Fatalf("exec failed (%d): %s", code, stderr)
	}
	if slices.Contains(rt.startSpecs[cname].Env, "KEEP_KEY=keep-val") {
		t.Fatalf("workspace-revoked KEEP_KEY leaked on exec restart: %v", rt.startSpecs[cname].Env)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fork", "s-env", "s-env-fork", "--stop"); code != ExitSuccess {
		t.Fatalf("fork failed (%d): %s", code, stderr)
	}
	forkCName := mustSessionSpec(t, stateRoot, "s-env-fork").ContainerName
	if slices.Contains(rt.startSpecs[forkCName].Env, "KEEP_KEY=keep-val") {
		t.Fatalf("workspace-revoked KEEP_KEY leaked on fork start: %v", rt.startSpecs[forkCName].Env)
	}
}

func TestCLIForkUniqueBranchesSessionIDAndSymlinkGitFailClosed(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "base", repo, "-d"); code != ExitSuccess {
		t.Fatalf("on base failed (%d): %s", code, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "stop", "base"); code != ExitSuccess {
		t.Fatalf("stop base failed (%d): %s", code, stderr)
	}

	// Fork two sibling sessions whose names would collide under naive slugification: task-a vs task_a.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fork", "base", "task-a", "-d"); code != ExitSuccess {
		t.Fatalf("fork task-a failed (%d): %s", code, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fork", "base", "task_a", "-d"); code != ExitSuccess {
		t.Fatalf("fork task_a failed (%d): %s", code, stderr)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "fork", "base", "task.lock", "-d"); code != ExitSuccess {
		t.Fatalf("fork task.lock failed (%d): %s", code, stderr)
	}

	baseSpec := mustSessionSpec(t, stateRoot, "base")
	specDash := mustSessionSpec(t, stateRoot, "task-a")
	specUnder := mustSessionSpec(t, stateRoot, "task_a")
	specLock := mustSessionSpec(t, stateRoot, "task.lock")

	// Distinct 128-bit SessionIDs and unique ContainerNames.
	ids := []string{baseSpec.SessionID, specDash.SessionID, specUnder.SessionID, specLock.SessionID}
	cnames := []string{baseSpec.ContainerName, specDash.ContainerName, specUnder.ContainerName, specLock.ContainerName}
	for i := range ids {
		if len(ids[i]) != 32 {
			t.Fatalf("expected 32-hex SessionID, got %q", ids[i])
		}
		for j := i + 1; j < len(ids); j++ {
			if ids[i] == ids[j] {
				t.Fatalf("duplicate SessionID between %d and %d: %q", i, j, ids[i])
			}
			if cnames[i] == cnames[j] {
				t.Fatalf("duplicate ContainerName between %d and %d: %q", i, j, cnames[i])
			}
		}
	}

	// Sibling forks must have distinct branches persisted AND checked out in their git repos.
	if specDash.Repos[0].Branch != "work/task-a" {
		t.Errorf("task-a branch = %q, want work/task-a", specDash.Repos[0].Branch)
	}
	if specUnder.Repos[0].Branch != "work/task_a" {
		t.Errorf("task_a branch = %q, want work/task_a", specUnder.Repos[0].Branch)
	}
	if strings.HasSuffix(strings.ToLower(specLock.Repos[0].Branch), ".lock") {
		t.Errorf("task.lock branch must not end with .lock: %q", specLock.Repos[0].Branch)
	}

	for _, tc := range []struct {
		sess       string
		wantBranch string
	}{
		{"task-a", specDash.Repos[0].Branch},
		{"task_a", specUnder.Repos[0].Branch},
		{"task.lock", specLock.Repos[0].Branch},
	} {
		wsPath := filepath.Join(stateRoot, "sessions", tc.sess, "workspace")
		gotBranch, err := runGit(ctx, wsPath, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			t.Fatalf("git rev-parse branch in %s: %v", tc.sess, err)
		}
		if strings.TrimSpace(gotBranch) != tc.wantBranch {
			t.Errorf("fork %s checked out branch = %q, want %q", tc.sess, strings.TrimSpace(gotBranch), tc.wantBranch)
		}
	}

	// Replace source session's workspace/.git with a symlink -> checkNoGitIndexLocks fails closed.
	outsideGit := filepath.Join(tmp, "outside-git")
	if err := os.MkdirAll(outsideGit, 0o700); err != nil {
		t.Fatal(err)
	}
	baseGit := filepath.Join(stateRoot, "sessions", "base", "workspace", ".git")
	if err := os.RemoveAll(baseGit); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideGit, baseGit); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "fork", "base", "should-fail", "-d"); code != ExitConflict {
		t.Fatalf("fork with symlinked .git exit = %d, want %d", code, ExitConflict)
	}
}

func TestCLIWorkAttachTransactionalRollbackSymlinkEscapeAndCanonicalSource(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	wsRoot := filepath.Join(tmp, "multi-ws")
	apiRepo := filepath.Join(wsRoot, "api")
	svc1Repo := filepath.Join(wsRoot, "svc1")
	webRepo := filepath.Join(wsRoot, "apps", "web")
	realExtraRepo := filepath.Join(wsRoot, "real", "extra")
	initTestRepo(t, apiRepo)
	initTestRepo(t, svc1Repo)
	initTestRepo(t, webRepo)
	initTestRepo(t, realExtraRepo)
	// In-workspace symlink pointing to real/extra to test canonical SourcePath persistence.
	if err := os.Symlink(realExtraRepo, filepath.Join(wsRoot, "extra-link")); err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "multi", wsRoot, "--workspace-root", "--repo", "api", "-d"); code != ExitSuccess {
		t.Fatalf("on multi failed (%d): %s", code, stderr)
	}
	multiSpec := mustSessionSpec(t, stateRoot, "multi")
	multiDir := filepath.Join(stateRoot, "sessions", "multi")

	// 1. Unavailable runtime must fail cleanly with ExitRuntimeUnavailable (5).
	rt.availableErr = errors.New("docker daemon down")
	if code, _, _ := runTestApp(t, cfgPath, rt, "attach", "multi", "svc1"); code != ExitRuntimeUnavailable {
		t.Fatalf("attach with unavailable runtime exit = %d, want %d", code, ExitRuntimeUnavailable)
	}
	rt.availableErr = nil

	// 2. Transactional rollback + symlink escape prevention:
	// Container plants a symlink at workspace/apps -> outsideEscape.
	// Attaching "svc1" AND "apps/web" in one call must:
	// - reject symlink escape on apps/web (zero writes in outsideEscape),
	// - roll back repo #1 ("svc1") from workspace/ and review/,
	// - keep session.json unchanged,
	// - AND restart the previously running container!
	outsideEscape := filepath.Join(tmp, "outside-escape")
	if err := os.MkdirAll(outsideEscape, 0o700); err != nil {
		t.Fatal(err)
	}
	appsDir := filepath.Join(multiDir, "workspace", "apps")
	if err := os.RemoveAll(appsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideEscape, appsDir); err != nil {
		t.Fatal(err)
	}

	startsBefore := rt.startCount[multiSpec.ContainerName]
	if code, _, _ := runTestApp(t, cfgPath, rt, "attach", "multi", "svc1", "apps/web"); code == ExitSuccess {
		t.Fatalf("expected attach to fail closed on symlinked workspace/apps")
	}
	// Verify zero escape into outsideEscape.
	if _, err := os.Lstat(filepath.Join(outsideEscape, "web")); !os.IsNotExist(err) {
		t.Fatalf("symlink escape published repo into outsideEscape!")
	}
	// Verify repo #1 ("svc1") was rolled back cleanly.
	if _, err := os.Lstat(filepath.Join(multiDir, "workspace", "svc1")); !os.IsNotExist(err) {
		t.Fatalf("expected repo #1 (svc1) to be rolled back from workspace/")
	}
	svc1ReviewKey := reviewRepoKeyForRel("svc1")
	if _, err := os.Lstat(filepath.Join(multiDir, "review", svc1ReviewKey+".git")); !os.IsNotExist(err) {
		t.Fatalf("expected repo #1 (svc1) review repo to be rolled back")
	}
	// Verify session.json was NOT modified.
	afterFailSpec := mustSessionSpec(t, stateRoot, "multi")
	if len(afterFailSpec.Repos) != 1 || afterFailSpec.Repos[0].RelPath != "api" {
		t.Fatalf("expected session.json repos unchanged after rollback, got %+v", afterFailSpec.Repos)
	}
	// Verify previously running container was restarted!
	if rt.startCount[multiSpec.ContainerName] != startsBefore+1 {
		t.Fatalf("expected running container to be restarted on attach rollback (starts=%d, before=%d)", rt.startCount[multiSpec.ContainerName], startsBefore)
	}
	if st, _ := rt.InspectState(t.Context(), multiSpec.ContainerName); st != containerStateRunning {
		t.Fatalf("expected container to be running after attach rollback, got %s", st)
	}

	// 3. Remove the hostile symlink, attach "extra-link", and verify canonical SourcePath is persisted.
	if err := os.Remove(filepath.Join(multiDir, "workspace", "apps")); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "attach", "multi", "extra-link", "--json"); code != ExitSuccess {
		t.Fatalf("attach extra-link failed (%d): %s", code, stderr)
	}
	wantCanonExtra, err := filepath.EvalSymlinks(realExtraRepo)
	if err != nil {
		t.Fatal(err)
	}
	updatedSpec := mustSessionSpec(t, stateRoot, "multi")
	foundExtra := false
	for _, r := range updatedSpec.Repos {
		if r.RelPath == "extra-link" {
			foundExtra = true
			if r.SourcePath != wantCanonExtra {
				t.Errorf("attached repo SourcePath = %q, want canonical %q", r.SourcePath, wantCanonExtra)
			}
		}
	}
	if !foundExtra {
		t.Fatalf("expected extra-link in session repos, got %+v", updatedSpec.Repos)
	}
}

func TestCLIWorkRmFailClosedOnRemoveError(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-rm", repo, "-d"); code != ExitSuccess {
		t.Fatalf("on s-rm failed (%d): %s", code, stderr)
	}

	// Fail closed on rt.Remove error (both archive and --purge).
	rt.failNextRemove = errors.New("docker rm permission denied")
	if code, _, _ := runTestApp(t, cfgPath, rt, "rm", "s-rm"); code != ExitRuntimeUnavailable {
		t.Fatalf("rm on rt.Remove error exit = %d, want %d", code, ExitRuntimeUnavailable)
	}
	// Session MUST still be active (not archived!).
	if _, err := os.Lstat(filepath.Join(stateRoot, "sessions", "s-rm")); err != nil {
		t.Fatalf("session was removed despite rt.Remove failure: %v", err)
	}

	rt.failNextRemove = errors.New("docker rm failed")
	if code, _, _ := runTestApp(t, cfgPath, rt, "rm", "--purge", "s-rm"); code != ExitRuntimeUnavailable {
		t.Fatalf("rm --purge on rt.Remove error exit = %d, want %d", code, ExitRuntimeUnavailable)
	}
	if _, err := os.Lstat(filepath.Join(stateRoot, "sessions", "s-rm")); err != nil {
		t.Fatalf("session was purged despite rt.Remove failure: %v", err)
	}

	// Fail closed when runtime is unavailable.
	rt.availableErr = errors.New("daemon unavailable")
	if code, _, _ := runTestApp(t, cfgPath, rt, "rm", "s-rm"); code != ExitRuntimeUnavailable {
		t.Fatalf("rm with unavailable runtime exit = %d, want %d", code, ExitRuntimeUnavailable)
	}
	if _, err := os.Lstat(filepath.Join(stateRoot, "sessions", "s-rm")); err != nil {
		t.Fatalf("session was archived despite unavailable runtime: %v", err)
	}
}

func TestCLIWorkResumeLeafSymlinkRecoveryAndParentSymlinkErrorPropagation(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	piDir := filepath.Join(fakeHome, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "auth.json"), []byte(`{"token":"refreshed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-res", repo, "-d"); code != ExitSuccess {
		t.Fatalf("on s-res failed (%d): %s", code, stderr)
	}

	sessHome := filepath.Join(stateRoot, "sessions", "s-res", "home")
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(outside, "canary.json")
	if err := os.WriteFile(canary, []byte("CANARY"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Plant leaf symlink at session/home/.pi/agent/auth.json -> canary.
	authPath := filepath.Join(sessHome, ".pi", "agent", "auth.json")
	if err := os.Remove(authPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canary, authPath); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "resume", "s-res", "-d"); code != ExitSuccess {
		t.Fatalf("work resume must not be bricked by leaf symlink (%d): %s", code, stderr)
	}
	if info, err := os.Lstat(authPath); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected leaf symlink replaced by regular file, info=%v err=%v", info, err)
	}
	outsideRoot, err := os.OpenRoot(outside)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if got, err := outsideRoot.ReadFile("canary.json"); err != nil || string(got) != "CANARY" {
		t.Fatalf("outside canary was modified: %q (err=%v)", string(got), err)
	}

	// Plant parent dir symlink at session/home/.pi/agent -> outside.
	// work resume MUST propagate the refresh error (non-zero exit)!
	if err := os.RemoveAll(filepath.Join(sessHome, ".pi", "agent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(sessHome, ".pi", "agent")); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "resume", "s-res", "-d"); code == ExitSuccess {
		t.Fatalf("expected work resume to propagate home-refresh error on parent dir symlink")
	}
	if _, err := os.Lstat(filepath.Join(outside, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("parent dir symlink allowed write into outside dir!")
	}
}

func TestCLIMultiRepoEnvGate(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	wsRoot := filepath.Join(tmp, "ws")
	initTestRepo(t, filepath.Join(wsRoot, "api"))
	if err := os.MkdirAll(filepath.Join(wsRoot, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".env"), []byte("ROOT=secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "config", ".env.production"), []byte("PROD=secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "config", "app.yaml"), []byte("ok: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	// Without --copy-env: both .env and nested config/.env.production must be excluded.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "no-env", wsRoot, "--workspace-root", "-d"); code != ExitSuccess {
		t.Fatalf("on no-env failed (%d): %s", code, stderr)
	}
	noEnvWS := filepath.Join(stateRoot, "sessions", "no-env", "workspace")
	if _, err := os.Lstat(filepath.Join(noEnvWS, ".env")); !os.IsNotExist(err) {
		t.Errorf("multi-repo .env must be excluded without --copy-env")
	}
	if _, err := os.Lstat(filepath.Join(noEnvWS, "config", ".env.production")); !os.IsNotExist(err) {
		t.Errorf("multi-repo nested config/.env.production must be excluded without --copy-env")
	}
	if _, err := os.Stat(filepath.Join(noEnvWS, "config", "app.yaml")); err != nil {
		t.Errorf("expected non-env scratch file config/app.yaml to be copied: %v", err)
	}

	// With --copy-env: both .env and nested config/.env.production must be included.
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "with-env", wsRoot, "--workspace-root", "--copy-env", "-d"); code != ExitSuccess {
		t.Fatalf("on with-env failed (%d): %s", code, stderr)
	}
	withEnvWS := filepath.Join(stateRoot, "sessions", "with-env", "workspace")
	if _, err := os.Stat(filepath.Join(withEnvWS, ".env")); err != nil {
		t.Errorf("expected .env to be copied with --copy-env: %v", err)
	}
	if _, err := os.Stat(filepath.Join(withEnvWS, "config", ".env.production")); err != nil {
		t.Errorf("expected config/.env.production to be copied with --copy-env: %v", err)
	}
}

func TestCLIContainerOwnershipLabelsAndForeignContainerFailClosed(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)

	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "owned", repo, "-d"); code != ExitSuccess {
		t.Fatalf("on owned failed (%d): %s", code, stderr)
	}
	spec := mustSessionSpec(t, stateRoot, "owned")
	startSpec, ok := rt.startSpecs[spec.ContainerName]
	if !ok {
		t.Fatalf("missing startSpec for %s", spec.ContainerName)
	}
	if startSpec.Labels[labelWorkSessionID] != spec.SessionID {
		t.Fatalf("label %s = %q, want %q", labelWorkSessionID, startSpec.Labels[labelWorkSessionID], spec.SessionID)
	}
	if startSpec.Labels[labelWorkSessionName] != "owned" {
		t.Fatalf("label %s = %q, want owned", labelWorkSessionName, startSpec.Labels[labelWorkSessionName])
	}
	if startSpec.Labels[labelWorkStateRoot] != hashStateRoot(stateRoot) {
		t.Fatalf("label %s = %q, want %q", labelWorkStateRoot, startSpec.Labels[labelWorkStateRoot], hashStateRoot(stateRoot))
	}

	// Simulate a foreign container squatting on the same ContainerName with a different session ID.
	rt.mu.Lock()
	rt.labels[spec.ContainerName] = map[string]string{labelWorkSessionID: "foreign-session-id"}
	rt.mu.Unlock()

	for _, argv := range [][]string{
		{"exec", "owned", "--", "true"},
		{"resume", "owned", "-d"},
		{"stop", "owned"},
		{"rm", "owned"},
		{"rm", "--purge", "owned"},
		{"fork", "owned", "owned-fork", "--stop", "-d"},
	} {
		code, _, stderr := runTestApp(t, cfgPath, rt, argv...)
		if code != ExitConflict {
			t.Errorf("work %v on foreign container exit = %d, want %d (stderr=%s)", argv, code, ExitConflict, stderr)
		}
	}
	// Foreign container must NEVER have been removed and session must still exist.
	if rt.removeCount[spec.ContainerName] != 0 {
		t.Fatalf("foreign container was removed %d times, want 0", rt.removeCount[spec.ContainerName])
	}
	if _, err := os.Lstat(filepath.Join(stateRoot, "sessions", "owned")); err != nil {
		t.Fatalf("session was modified despite ownership conflict: %v", err)
	}

	// Status should report unknown (not running) when a foreign container holds the name.
	code, stOut, stErr := runTestApp(t, cfgPath, rt, "status", "owned", "--json")
	if code != ExitSuccess {
		t.Fatalf("status owned failed (%d): %s", code, stErr)
	}
	var st sessionStatusOutput
	if err := json.Unmarshal([]byte(stOut), &st); err != nil {
		t.Fatalf("unmarshal status JSON: %v", err)
	}
	if st.Status != "unknown" {
		t.Errorf("status with foreign container = %q, want unknown", st.Status)
	}

	// Stopped foreign container must also fail closed on ensureSessionRunning (never removed!).
	rt.mu.Lock()
	rt.states[spec.ContainerName] = containerStateStopped
	rt.mu.Unlock()
	if code, _, _ := runTestApp(t, cfgPath, rt, "exec", "owned", "--", "true"); code != ExitConflict {
		t.Fatalf("exec on stopped foreign container exit = %d, want %d", code, ExitConflict)
	}
	if rt.removeCount[spec.ContainerName] != 0 {
		t.Fatalf("stopped foreign container was removed %d times, want 0", rt.removeCount[spec.ContainerName])
	}

	// Foreign state.root label mismatch must also fail closed.
	rt.mu.Lock()
	rt.states[spec.ContainerName] = containerStateRunning
	rt.labels[spec.ContainerName] = map[string]string{
		labelWorkSessionID:   spec.SessionID,
		labelWorkSessionName: spec.Name,
		labelWorkStateRoot:   hashStateRoot(filepath.Join(tmp, "other-state-root")),
	}
	rt.mu.Unlock()
	if code, _, _ := runTestApp(t, cfgPath, rt, "stop", "owned"); code != ExitConflict {
		t.Fatalf("stop with mismatched state.root label exit = %d, want %d", code, ExitConflict)
	}

	// Legacy session (empty SessionID) MUST fail closed when a live container exists.
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	legacySpec := spec
	legacySpec.SessionID = ""
	if err := store.Save(legacySpec); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.states[spec.ContainerName] = containerStateRunning
	rt.labels[spec.ContainerName] = nil
	rt.mu.Unlock()
	if code, _, _ := runTestApp(t, cfgPath, rt, "stop", "owned"); code != ExitConflict {
		t.Fatalf("stop legacy pre-label session exit = %d, want %d", code, ExitConflict)
	}
	if rt.removeCount[spec.ContainerName] != 0 {
		t.Fatalf("legacy session removed container %d times, want 0", rt.removeCount[spec.ContainerName])
	}
	// Once no live container exists, rm --purge succeeds cleanly.
	rt.mu.Lock()
	rt.states[spec.ContainerName] = containerStateMissing
	rt.mu.Unlock()
	if code, _, stderr := runTestApp(t, cfgPath, rt, "rm", "--purge", "owned"); code != ExitSuccess {
		t.Fatalf("rm --purge legacy session without container failed (%d): %s", code, stderr)
	}
}

func TestCLIStatusDiffFetchAcquireStoreSessionLock(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	repo := filepath.Join(tmp, "repo")
	initTestRepo(t, repo)
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)
	rt := newFakeLifecycleRuntime(t)
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "lockcheck", repo, "-d"); code != ExitSuccess {
		t.Fatalf("on lockcheck failed (%d): %s", code, stderr)
	}

	lockPath := filepath.Join(stateRoot, "locks", "lockcheck.lock")
	for _, cmdArgs := range [][]string{
		{"status", "lockcheck", "--json"},
		{"diff", "lockcheck", "--json"},
		{"fetch", "lockcheck", "--json"},
	} {
		_ = os.Remove(lockPath)
		code, _, stderr := runTestApp(t, cfgPath, rt, cmdArgs...)
		if code != ExitSuccess {
			t.Fatalf("work %v failed (%d): %s", cmdArgs, code, stderr)
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Errorf("work %v did not acquire store session lock %s: %v", cmdArgs, lockPath, err)
		}
	}
}
