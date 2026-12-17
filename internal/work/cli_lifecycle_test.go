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
	"strings"
	"sync"
	"testing"
)

type fakeLifecycleRuntime struct {
	localExporterRuntime
	mu             sync.Mutex
	states         map[string]containerState
	startSpecs     map[string]containerStartSpec
	lastExecSpec   containerExecSpec
	startCount     map[string]int
	removeCount    map[string]int
	failNextStart  error
	availableErr   error
	publishedPorts map[string][]publishedPort
}

func newFakeLifecycleRuntime(t *testing.T) *fakeLifecycleRuntime {
	t.Helper()
	return &fakeLifecycleRuntime{
		localExporterRuntime: localExporterRuntime{t: t},
		states:               make(map[string]containerState),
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
	delete(f.states, name)
	f.removeCount[name]++
	return nil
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
	spec := rt.startSpecs[containerNameForSession("s-matched")]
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
	unmatchedSpec := rt.startSpecs[containerNameForSession("s-unmatched")]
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
		pSpec := rt.startSpecs[containerNameForSession(sess)]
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
	multiCName := containerNameForSession("multi")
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
