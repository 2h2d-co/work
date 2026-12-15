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
	"testing"
	"time"
)

type buildFailRuntime struct {
	*fakeRuntime
	buildErr error
}

func (b *buildFailRuntime) BuildImage(_ context.Context, opts buildImageOptions, _ io.Writer, _ io.Writer) error {
	b.builtTags = append(b.builtTags, opts.Tag)
	return b.buildErr
}

func decodeErrorEnvelope(t *testing.T, raw string) ErrorEnvelope {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		t.Fatalf("expected JSON error envelope on stderr, got empty output")
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		t.Fatalf("stderr is not a valid JSON error envelope: %q (%v)", raw, err)
	}
	return env
}

func decodeProgressEvents(t *testing.T, raw string) []progressEvent {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) == 0 || (len(lines) == 1 && strings.TrimSpace(lines[0]) == "") {
		t.Fatalf("expected NDJSON progress lines on stderr, got empty output")
	}
	events := make([]progressEvent, 0, len(lines))
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev progressEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("stderr line %d is not valid NDJSON: %q (%v)", i+1, line, err)
		}
		if _, err := time.Parse(time.RFC3339Nano, ev.TS); err != nil {
			t.Fatalf("event %d has invalid RFC3339 timestamp %q: %v", i+1, ev.TS, err)
		}
		if ev.Phase == "" || ev.Status == "" {
			t.Fatalf("event %d missing phase or status: %+v", i+1, ev)
		}
		events = append(events, ev)
	}
	return events
}

func seedFakeDepCacheEntry(t *testing.T, stateRoot string, sourceRepo string, targetID string, cacheHash string, relPaths []string) {
	t.Helper()
	linuxPlatform := currentTargetLinuxPlatform()
	targetCacheDir := depsTargetCacheDir(stateRoot, depCacheTierTrusted, linuxPlatform, sourceRepo, targetID)
	entryDir := filepath.Join(targetCacheDir, cacheHash)
	for _, rel := range relPaths {
		dir := filepath.Join(entryDir, "tree", filepath.FromSlash(rel))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte(cacheHash), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lockfile := "pnpm-lock.yaml"
	command := "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile"
	switch targetID {
	case "auto-uv":
		lockfile = "uv.lock"
		command = "uv sync --frozen --no-install-project --no-install-workspace --no-build"
	case "auto-npm":
		lockfile = "package-lock.json"
		command = "npm ci --ignore-scripts"
	}
	manifest := depManifest{
		TargetID:  targetID,
		Dir:       ".",
		Lockfile:  lockfile,
		Command:   command,
		Hash:      cacheHash,
		Paths:     relPaths,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entryDir, "manifest.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestC3TypedExitCodesAndJSONErrorEnvelope(t *testing.T) {
	// Unit-level classification checks for ExitCodeForError & ErrorCodeForError.
	if got := ExitCodeForError(nil); got != ExitSuccess {
		t.Fatalf("ExitCodeForError(nil) = %d, want 0", got)
	}
	if got := ErrorCodeForError(nil); got != "" {
		t.Fatalf("ErrorCodeForError(nil) = %q, want empty", got)
	}
	if got := ExitCodeForError(errors.New("generic failure")); got != ExitInternal {
		t.Fatalf("ExitCodeForError(generic) = %d, want 1", got)
	}
	if got := ErrorCodeForError(errors.New("generic failure")); got != ErrCodeInternal {
		t.Fatalf("ErrorCodeForError(generic) = %q, want %q", got, ErrCodeInternal)
	}
	if got := ExitCodeForError(ExitError{Code: 42, Err: errors.New("child exited")}); got != 42 {
		t.Fatalf("ExitCodeForError(ExitError 42) = %d, want 42", got)
	}
	if got := ExitCodeForError(errSnapshotNotFound); got != ExitNotFound {
		t.Fatalf("ExitCodeForError(errSnapshotNotFound) = %d, want 3", got)
	}
	if got := ExitCodeForError(errSnapshotAmbiguous); got != ExitConflict {
		t.Fatalf("ExitCodeForError(errSnapshotAmbiguous) = %d, want 4", got)
	}
	if got := ExitCodeForError(&CLIError{Code: ErrCodeRestartRequired, ExitCode: ExitPolicyRefused, Message: "restart needed"}); got != ExitPolicyRefused {
		t.Fatalf("ExitCodeForError(*CLIError) = %d, want 7", got)
	}

	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	missingConfigPath := filepath.Join(home, "missing", "config.toml")

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	execCLI := func(cfgPath string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		fullArgs := append([]string{"--config", cfgPath}, args...)
		code := app.execute(fullArgs)
		return code, out.String(), errOut.String()
	}

	// Exit 2 (config_error): missing config file under --json.
	code, outStr, errStr := execCLI(missingConfigPath, "list", "--json")
	if code != ExitUsage {
		t.Fatalf("missing config exit code = %d, want %d (stderr=%q)", code, ExitUsage, errStr)
	}
	if strings.TrimSpace(outStr) != "" {
		t.Fatalf("expected clean stdout on JSON error, got %q", outStr)
	}
	env := decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeConfigError || env.Error.ExitCode != ExitUsage {
		t.Fatalf("missing config envelope = %+v", env)
	}

	// Initialize valid config.
	if code, _, errStr := execCLI(configPath, "init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}

	// Exit 2 (invalid_argument): bad --progress value under --json.
	code, outStr, errStr = execCLI(configPath, "on", "bad-progress", "--progress=xml", "--json")
	if code != ExitUsage || strings.TrimSpace(outStr) != "" {
		t.Fatalf("bad --progress = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeInvalidArgument || env.Error.ExitCode != ExitUsage {
		t.Fatalf("bad --progress envelope = %+v", env)
	}

	// Exit 2 (invalid_argument): unknown flag with --json (Cobra parse failure).
	code, outStr, errStr = execCLI(configPath, "on", "bad-flag", "--no-such-flag", "--json")
	if code != ExitUsage || strings.TrimSpace(outStr) != "" {
		t.Fatalf("unknown flag = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeInvalidArgument || env.Error.ExitCode != ExitUsage {
		t.Fatalf("unknown flag envelope = %+v", env)
	}

	// Exit 3 (not_found): missing session under --json.
	code, outStr, errStr = execCLI(configPath, "status", "does-not-exist", "--json")
	if code != ExitNotFound || strings.TrimSpace(outStr) != "" {
		t.Fatalf("missing session = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeNotFound || env.Error.ExitCode != ExitNotFound {
		t.Fatalf("missing session envelope = %+v", env)
	}

	// Exit 3 plain-text mode (without --json): emits plain "Error:" line, not JSON.
	code, outStr, errStr = execCLI(configPath, "path", "does-not-exist")
	if code != ExitNotFound || strings.TrimSpace(outStr) != "" {
		t.Fatalf("plain missing session = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	if !strings.HasPrefix(errStr, "Error: ") {
		t.Fatalf("expected plain Error: prefix on non-JSON stderr, got %q", errStr)
	}

	// Create a valid repository & session to test conflict (4), runtime (5), prep (6), policy (7).
	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "sample-repo"))
	code, outStr, errStr = execCLI(configPath, "on", "existing-sess", "--workspace", repoDir, "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("initial work on failed: code=%d stdout=%q stderr=%q", code, outStr, errStr)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &created); err != nil {
		t.Fatalf("decode created session: %v (%q)", err, outStr)
	}

	// Exit 4 (conflict): duplicate session name under --json.
	code, outStr, errStr = execCLI(configPath, "on", "existing-sess", "--workspace", repoDir, "--detach", "--json")
	if code != ExitConflict || strings.TrimSpace(outStr) != "" {
		t.Fatalf("duplicate session = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeConflict || env.Error.ExitCode != ExitConflict {
		t.Fatalf("duplicate session envelope = %+v", env)
	}

	// Exit 5 (runtime_unavailable): runtime daemon unavailable under --json.
	fakeDocker.availableErr = errors.New("docker daemon unavailable")
	code, outStr, errStr = execCLI(configPath, "on", "rt-down-sess", "--workspace", repoDir, "--detach", "--json")
	fakeDocker.availableErr = nil
	if code != ExitRuntimeUnavailable || strings.TrimSpace(outStr) != "" {
		t.Fatalf("runtime unavailable = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeRuntimeUnavailable || env.Error.ExitCode != ExitRuntimeUnavailable {
		t.Fatalf("runtime unavailable envelope = %+v", env)
	}

	// Exit 7 (untrusted_config): untrusted work.toml with hooks under --json.
	hookRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "hook-repo"))
	workTOML := "[hooks]\non_create = [\"echo hi\"]\n"
	if err := os.WriteFile(filepath.Join(hookRepo, "work.toml"), []byte(workTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	code, outStr, errStr = execCLI(configPath, "on", "untrusted-sess", "--workspace", hookRepo, "--detach", "--json")
	if code != ExitPolicyRefused || strings.TrimSpace(outStr) != "" {
		t.Fatalf("untrusted work.toml = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeUntrustedConfig || env.Error.ExitCode != ExitPolicyRefused {
		t.Fatalf("untrusted work.toml envelope = %+v", env)
	}

	// Trust work.toml, then trigger Exit 6 (prep_failed) on failing on_create hook.
	if code, _, errStr := execCLI(configPath, "trust", hookRepo); code != ExitSuccess {
		t.Fatalf("trust failed: code=%d stderr=%q", code, errStr)
	}
	fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 127, Err: errors.New("hook command not found")}
	}
	code, outStr, errStr = execCLI(configPath, "on", "hook-fail-sess", "--workspace", hookRepo, "--detach", "--json")
	fakeDocker.execHandler = nil
	if code != ExitPrepFailed || strings.TrimSpace(outStr) != "" {
		t.Fatalf("failing hook = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}
	env = decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodePrepFailed || env.Error.ExitCode != ExitPrepFailed {
		t.Fatalf("failing hook envelope = %+v", env)
	}

	// Exit 6 (prep_failed): failing image build under --json.
	failingBuildRT := &buildFailRuntime{
		fakeRuntime: newFakeRuntime(),
		buildErr:    errors.New("containerfile syntax error"),
	}
	failingBuildRT.imageMissing = true
	var buildOut, buildErr bytes.Buffer
	buildApp := newTestAppWithFakes(&buildOut, &buildErr, map[string]containerRuntime{runtimeDocker: failingBuildRT}, nil)
	code = buildApp.execute([]string{"--config", configPath, "on", "build-fail-sess", "--workspace", repoDir, "--detach", "--json"})
	if code != ExitPrepFailed || strings.TrimSpace(buildOut.String()) != "" {
		t.Fatalf("failing image build = (code=%d, stdout=%q, stderr=%q)", code, buildOut.String(), buildErr.String())
	}
	env = decodeErrorEnvelope(t, buildErr.String())
	if env.Error.Code != ErrCodePrepFailed || env.Error.ExitCode != ExitPrepFailed {
		t.Fatalf("failing image build envelope = %+v", env)
	}

	// Exit 6 (prep_failed): failing explicit [deps] install command under --json.
	if supportsCoW(t.TempDir()) {
		depFailRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "dep-fail-repo"))
		commitFileInRepo(t, depFailRepo, "pnpm-lock.yaml", "lockfileVersion: '9.0'\n", "add pnpm lock")
		depTOML := "[deps.auto.pnpm]\ncommand = \"pnpm install --frozen-lockfile --strict\"\n"
		if err := os.WriteFile(filepath.Join(depFailRepo, "work.toml"), []byte(depTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errStr := execCLI(configPath, "trust", depFailRepo); code != ExitSuccess {
			t.Fatalf("trust depFailRepo failed: code=%d stderr=%q", code, errStr)
		}
		fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
			return ExitError{Code: 1, Err: errors.New("pnpm failed")}
		}
		code, outStr, errStr = execCLI(configPath, "on", "dep-fail-sess", "--workspace", depFailRepo, "--detach", "--json")
		fakeDocker.execHandler = nil
		if code != ExitPrepFailed || strings.TrimSpace(outStr) != "" {
			t.Fatalf("failing explicit dep = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
		}
		env = decodeErrorEnvelope(t, errStr)
		if env.Error.Code != ErrCodePrepFailed || env.Error.ExitCode != ExitPrepFailed {
			t.Fatalf("failing explicit dep envelope = %+v", env)
		}
	}

	// Exit 7 (dirty_worktree): refusing `work rm` when worktree has uncommitted changes.
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "dirty.txt"), []byte("unsaved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = execCLI(configPath, "rm", created.ID)
	if code != ExitPolicyRefused {
		t.Fatalf("dirty rm exit code = %d, want %d (stderr=%q)", code, ExitPolicyRefused, errStr)
	}
	// Verify JSON envelope formatting for dirty worktree error too.
	var dirtyJSON bytes.Buffer
	dirtyErr := checkSessionSafeToRemove(context.Background(), sessionRecord{
		Name: created.Name,
		AttachedRepos: []attachedRepo{
			{Name: filepath.Base(repoDir), WorktreePath: created.WorkspacePath, SourcePath: repoDir},
		},
	})
	if dirtyCode := WriteCLIError(&dirtyJSON, dirtyErr, true); dirtyCode != ExitPolicyRefused {
		t.Fatalf("WriteCLIError(dirtyErr) = %d, want %d", dirtyCode, ExitPolicyRefused)
	}
	env = decodeErrorEnvelope(t, dirtyJSON.String())
	if env.Error.Code != ErrCodeDirtyWorktree || env.Error.ExitCode != ExitPolicyRefused {
		t.Fatalf("dirty rm envelope = %+v", env)
	}
}

func TestC3DryRunPlansZeroSideEffectsAndDepsPlan(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	stateRoot := filepath.Join(t.TempDir(), "isolated-state-not-created")

	// Write config.toml pointing at a non-existent stateRoot so we can prove
	// `work on --plan` creates ZERO SQLite files or state directories!
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgText := "[container]\nruntime = \"docker\"\nbase_image = \"" + defaultBuiltImage + "\"\nshell = \"/bin/bash\"\n\n[state]\nroot = \"" + filepath.ToSlash(stateRoot) + "\"\n\n[hosts.devbox]\nssh = \"devbox\"\n"
	if err := os.WriteFile(configPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "plan-repo"))
	commitFileInRepo(t, repoDir, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages: {}\n", "add pnpm lock")
	workTOML := "ports = [3000]\n\n[hooks]\non_create = [\"echo setup\"]\n"
	if err := os.WriteFile(filepath.Join(repoDir, "work.toml"), []byte(workTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	fakeDocker.imageMissing = true
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// 1. `work on NAME --plan --json`: zero side effects, accurate fields & cold_miss deps_plan.
	code, outStr, errStr := execCLI("on", "dry-run-sess", "--workspace", repoDir, "--profile", "review", "--port", "web:8080", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --plan --json failed: code=%d stderr=%q", code, errStr)
	}
	var onPlan onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &onPlan); err != nil {
		t.Fatalf("decode on plan JSON: %v (%q)", err, outStr)
	}
	if onPlan.Host != "local" || onPlan.Action != planActionOn || onPlan.Name != "dry-run-sess" {
		t.Fatalf("unexpected plan header: %+v", onPlan)
	}
	if onPlan.WorkspaceMode != workspaceModeWorktree || onPlan.Runtime != runtimeDocker || onPlan.Image != defaultBuiltImage {
		t.Fatalf("unexpected plan workspace/runtime/image: %+v", onPlan)
	}
	if !onPlan.WillBuildImage {
		t.Fatalf("expected will_build_image=true when imageMissing=true, got false")
	}
	if onPlan.IsolationMode != isolationWorktree || onPlan.Profile != profileReview || !onPlan.Offline {
		t.Fatalf("unexpected isolation/profile/offline: %+v", onPlan)
	}
	if onPlan.CanonicalPath != "/dev/"+filepath.Base(repoDir) {
		t.Fatalf("canonical_path = %q, want %q", onPlan.CanonicalPath, "/dev/"+filepath.Base(repoDir))
	}
	if !slices.Equal(onPlan.ReposToAttach, []string{filepath.Base(repoDir)}) {
		t.Fatalf("repos_to_attach = %v", onPlan.ReposToAttach)
	}
	if !onPlan.HooksConfigured || !onPlan.TrustRequired || onPlan.Trusted {
		t.Fatalf("expected hooks_configured=true, trust_required=true, trusted=false; got %+v", onPlan)
	}
	if len(onPlan.Ports) != 2 || onPlan.Ports[0].Name != "web" || onPlan.Ports[0].ContainerPort != 8080 || onPlan.Ports[1].ContainerPort != 3000 {
		t.Fatalf("unexpected planned ports: %+v", onPlan.Ports)
	}

	cowSupported := supportsCoWReadOnly(stateRoot)
	wantInitialDepStatus := depPlanStatusReadOnlyWorkspace
	if !cowSupported {
		wantInitialDepStatus = depPlanStatusUnsupported
	}
	if len(onPlan.DepsPlan) != 1 || onPlan.DepsPlan[0].Target != "auto-pnpm" || onPlan.DepsPlan[0].Status != wantInitialDepStatus {
		t.Fatalf("deps_plan = %+v, want single auto-pnpm=%q", onPlan.DepsPlan, wantInitialDepStatus)
	}

	// Assert ZERO side effects: stateRoot/SQLite not created, zero worktrees, zero container ops.
	if _, err := os.Stat(stateRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work on --plan created stateRoot %s (err=%v)", stateRoot, err)
	}
	if len(fakeDocker.builtTags) != 0 || len(fakeDocker.startedSpecs) != 0 || len(fakeDocker.execSpecs) != 0 || len(fakeDocker.removed) != 0 {
		t.Fatalf("work on --plan invoked mutating runtime calls: built=%v started=%d exec=%d removed=%v",
			fakeDocker.builtTags, len(fakeDocker.startedSpecs), len(fakeDocker.execSpecs), fakeDocker.removed)
	}
	wtList, err := runGit(context.Background(), repoDir, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(wtList, "worktree ") != 1 {
		t.Fatalf("work on --plan created unexpected worktree:\n%s", wtList)
	}

	// Human-readable `work on --plan` (without --json) also produces clean plan output with zero side effects.
	code, outStr, errStr = execCLI("on", "dry-run-sess", "--workspace", repoDir, "--plan")
	if code != ExitSuccess || !strings.Contains(outStr, "Plan: work on dry-run-sess") {
		t.Fatalf("human work on --plan = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}

	// 2. `--no-deps --plan --json` reports `status: "disabled"`.
	code, outStr, errStr = execCLI("on", "dry-run-sess", "--workspace", repoDir, "--no-deps", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --no-deps --plan failed: code=%d stderr=%q", code, errStr)
	}
	var disabledPlan onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &disabledPlan); err != nil {
		t.Fatal(err)
	}
	if len(disabledPlan.DepsPlan) != 1 || disabledPlan.DepsPlan[0].Status != depPlanStatusDisabled {
		t.Fatalf("deps_plan with --no-deps = %+v, want disabled", disabledPlan.DepsPlan)
	}

	// 3. Trust repo, verify trusted=true and deps_plan hit -> near_hit transitions.
	fakeDocker.imageMissing = false
	if code, _, errStr := execCLI("trust", repoDir); code != ExitSuccess {
		t.Fatalf("trust failed: code=%d stderr=%q", code, errStr)
	}
	if cowSupported {
		spec := depTargetSpec{
			ID:       "auto-pnpm",
			Manager:  "pnpm",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
		}
		exactHash, hashErr := computeDepCacheHash(repoDir, spec, "/dev/"+filepath.Base(repoDir), fakeDocker.imageID)
		if hashErr != nil {
			t.Fatal(hashErr)
		}
		seedFakeDepCacheEntry(t, stateRoot, repoDir, "auto-pnpm", exactHash, []string{"node_modules"})

		code, outStr, errStr = execCLI("on", "dry-run-hit", "--workspace", repoDir, "--plan", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on --plan (hit) failed: code=%d stderr=%q", code, errStr)
		}
		var hitPlan onPlanOutput
		if err := json.Unmarshal([]byte(outStr), &hitPlan); err != nil {
			t.Fatal(err)
		}
		if !hitPlan.Trusted || hitPlan.WillBuildImage {
			t.Fatalf("expected trusted=true and will_build_image=false, got %+v", hitPlan)
		}
		if len(hitPlan.DepsPlan) != 1 || hitPlan.DepsPlan[0].Status != depPlanStatusHit {
			t.Fatalf("expected deps_plan status=hit, got %+v", hitPlan.DepsPlan)
		}

		// Modify lockfile so previous cache entry becomes a near_hit.
		commitFileInRepo(t, repoDir, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages:\n  a: {}\n", "bump pnpm lock")
		code, outStr, errStr = execCLI("on", "dry-run-near", "--workspace", repoDir, "--plan", "--json")
		if code != ExitSuccess {
			t.Fatalf("work on --plan (near_hit) failed: code=%d stderr=%q", code, errStr)
		}
		var nearPlan onPlanOutput
		if err := json.Unmarshal([]byte(outStr), &nearPlan); err != nil {
			t.Fatal(err)
		}
		if len(nearPlan.DepsPlan) != 1 || nearPlan.DepsPlan[0].Status != depPlanStatusNearHit {
			t.Fatalf("expected deps_plan status=near_hit, got %+v", nearPlan.DepsPlan)
		}
	}

	// Verify SQLite still has zero sessions after all `work on --plan` calls.
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := store.listSessions(context.Background())
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions in SQLite after --plan, got %d", len(sessions))
	}

	// 4. `work attach SESSION REPO... --plan --json`: verify deps_plan, already_attached,
	//    will_restart_container (false for pre-mounted vs true for new repo), and ZERO side effects.
	wsRoot := filepath.Join(t.TempDir(), "plan-ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoA := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
	repoC := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-c"))
	repoD := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-d"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-e"))
	_ = repoA
	commitFileInRepo(t, repoB, "pnpm-lock.yaml", "lockfileVersion: '9.0'\n", "add repo-b pnpm lock")
	commitFileInRepo(t, repoC, "uv.lock", "version = 1\n", "add repo-c uv lock")
	commitFileInRepo(t, repoD, "package-lock.json", `{"name":"d","lockfileVersion":3}`+"\n", "add repo-d npm lock")

	code, outStr, errStr = execCLI("on", "ws-plan-sess", "--workspace", wsRoot, "--repos", "repo-a", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("create ws session failed: code=%d stderr=%q", code, errStr)
	}
	var wsSess sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &wsSess); err != nil {
		t.Fatal(err)
	}

	if cowSupported {
		// Exact hit for repo-b/auto-pnpm
		pnpmSpec := depTargetSpec{ID: "auto-pnpm", Manager: "pnpm", Dir: ".", Lockfile: "pnpm-lock.yaml", Command: "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile"}
		pnpmHash, err := computeDepCacheHash(repoB, pnpmSpec, wsSess.ContainerPath+"/repo-b", fakeDocker.imageID)
		if err != nil {
			t.Fatal(err)
		}
		seedFakeDepCacheEntry(t, stateRoot, repoB, "auto-pnpm", pnpmHash, []string{"node_modules"})
		// Near hit for repo-c/auto-uv (different hash)
		seedFakeDepCacheEntry(t, stateRoot, repoC, "auto-uv", "olddeadbeef12345", []string{".venv"})
		// Cold miss for repo-d/auto-npm (nothing seeded)
	}

	// Create repo-late AFTER container start so its .git common dir is NOT mounted.
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-late"))
	startsBefore := len(fakeDocker.startedSpecs)
	removesBefore := len(fakeDocker.removed)

	code, outStr, errStr = execCLI("attach", wsSess.ID, "repo-a", "repo-b", "repo-c", "repo-d", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("work attach --plan (pre-mounted) failed: code=%d stderr=%q", code, errStr)
	}
	var attachPlan attachPlanOutput
	if err := json.Unmarshal([]byte(outStr), &attachPlan); err != nil {
		t.Fatalf("decode attach plan: %v (%q)", err, outStr)
	}
	if attachPlan.Host != "local" || attachPlan.Action != planActionAttach || attachPlan.SessionID != wsSess.ID || attachPlan.SessionName != wsSess.Name {
		t.Fatalf("unexpected attach plan header: %+v", attachPlan)
	}
	if !slices.Equal(attachPlan.AlreadyAttached, []string{"repo-a"}) {
		t.Fatalf("already_attached = %v, want [repo-a]", attachPlan.AlreadyAttached)
	}
	if !slices.Equal(attachPlan.ReposToAttach, []string{"repo-b", "repo-c", "repo-d"}) {
		t.Fatalf("repos_to_attach = %v, want [repo-b repo-c repo-d]", attachPlan.ReposToAttach)
	}
	if attachPlan.WillRestartContainer || attachPlan.ContainerState != string(containerStateRunning) {
		t.Fatalf("expected will_restart_container=false and container_state=running, got %+v", attachPlan)
	}
	if cowSupported {
		statusByRepo := make(map[string]string, len(attachPlan.DepsPlan))
		for _, item := range attachPlan.DepsPlan {
			statusByRepo[item.Repo+"/"+item.Target] = item.Status
		}
		if statusByRepo["repo-b/auto-pnpm"] != depPlanStatusHit ||
			statusByRepo["repo-c/auto-uv"] != depPlanStatusNearHit ||
			statusByRepo["repo-d/auto-npm"] != depPlanStatusColdMiss {
			t.Fatalf("unexpected attach deps_plan statuses: %+v", attachPlan.DepsPlan)
		}
	}

	// Plan attaching repo-late -> will_restart_container must be true!
	code, outStr, errStr = execCLI("attach", wsSess.ID, "repo-late", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("work attach --plan (unmounted) failed: code=%d stderr=%q", code, errStr)
	}
	var restartPlan attachPlanOutput
	if err := json.Unmarshal([]byte(outStr), &restartPlan); err != nil {
		t.Fatal(err)
	}
	if !restartPlan.WillRestartContainer || restartPlan.ContainerState != string(containerStateRunning) {
		t.Fatalf("expected will_restart_container=true on unmounted repo-late, got %+v", restartPlan)
	}

	// Human-readable `work attach --plan` (without --json).
	code, outStr, errStr = execCLI("attach", wsSess.ID, "repo-late", "--plan")
	if code != ExitSuccess || !strings.Contains(outStr, "Will restart container: true") {
		t.Fatalf("human work attach --plan = (code=%d, stdout=%q, stderr=%q)", code, outStr, errStr)
	}

	// Verify ZERO side effects from attach --plan: no new worktrees, no container restarts, unchanged SQLite.
	for _, unattached := range []string{"repo-b", "repo-c", "repo-d", "repo-late"} {
		if _, err := os.Stat(filepath.Join(wsSess.WorkspacePath, unattached)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attach --plan created unexpected worktree for %s", unattached)
		}
	}
	if len(fakeDocker.startedSpecs) != startsBefore || len(fakeDocker.removed) != removesBefore {
		t.Fatalf("attach --plan mutated container state: starts=%d->%d removes=%d->%d",
			startsBefore, len(fakeDocker.startedSpecs), removesBefore, len(fakeDocker.removed))
	}
	store, err = openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	storedSess, err := store.getSession(context.Background(), wsSess.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if len(storedSess.AttachedRepos) != 1 || storedSess.AttachedRepos[0].Name != "repo-a" {
		t.Fatalf("attach --plan mutated AttachedRepos: %+v", storedSess.AttachedRepos)
	}

	// 5. Remote --host forwarding for --plan and --progress on both `work on` and `work attach`.
	var capturedOnArgs []string
	var remoteOut, remoteErr bytes.Buffer
	remoteApp := newTestAppWithFakes(&remoteOut, &remoteErr, nil, func(_ context.Context, _ string, allocateTTY bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
		if allocateTTY {
			t.Fatalf("expected allocateTTY=false for remote --plan")
		}
		capturedOnArgs = slices.Clone(args)
		_, _ = io.WriteString(stdout, `{"host":"local","action":"on","name":"remote-plan"}`+"\n")
		return nil
	})
	if code := remoteApp.execute([]string{"--config", configPath, "on", "remote-plan", "--host", "devbox", "--plan", "--progress=json", "--json"}); code != ExitSuccess {
		t.Fatalf("remote on --plan failed: code=%d stderr=%q", code, remoteErr.String())
	}
	if len(capturedOnArgs) < 2 || capturedOnArgs[0] != clientProtocolFlag || capturedOnArgs[1] != "1" {
		t.Fatalf("remote on args missing --client-protocol 1 prefix: %v", capturedOnArgs)
	}
	if !slices.Contains(capturedOnArgs, "--plan") || !slices.Contains(capturedOnArgs, "--progress") || !slices.Contains(capturedOnArgs, "json") {
		t.Fatalf("remote on args missing --plan/--progress: %v", capturedOnArgs)
	}
	var rewritten map[string]any
	if err := json.Unmarshal(remoteOut.Bytes(), &rewritten); err != nil {
		t.Fatal(err)
	}
	if rewritten["host"] != "devbox" {
		t.Fatalf("expected rewritten remote host=devbox, got %v", rewritten["host"])
	}

	var capturedAttachArgs []string
	remoteOut.Reset()
	remoteErr.Reset()
	remoteAttachApp := newTestAppWithFakes(&remoteOut, &remoteErr, nil, func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
		capturedAttachArgs = slices.Clone(args)
		_, _ = io.WriteString(stdout, `{"host":"local","action":"attach","session_id":"s1"}`+"\n")
		return nil
	})
	if code := remoteAttachApp.execute([]string{"--config", configPath, "attach", "s1", "repo-b", "--host", "devbox", "--plan", "--progress=json", "--json"}); code != ExitSuccess {
		t.Fatalf("remote attach --plan failed: code=%d stderr=%q", code, remoteErr.String())
	}
	if len(capturedAttachArgs) < 2 || capturedAttachArgs[0] != clientProtocolFlag || capturedAttachArgs[1] != "1" {
		t.Fatalf("remote attach args missing --client-protocol 1 prefix: %v", capturedAttachArgs)
	}
	if !slices.Contains(capturedAttachArgs, "--plan") || !slices.Contains(capturedAttachArgs, "--progress") || !slices.Contains(capturedAttachArgs, "json") {
		t.Fatalf("remote attach args missing --plan/--progress: %v", capturedAttachArgs)
	}
}

func TestC3StrictTransactionalNoRestart(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "ws-norestart")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-c"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-d"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-e"))

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := execCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}

	code, outStr, errStr := execCLI("on", "strict-ws", "--workspace", wsRoot, "--repos", "repo-a", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on failed: code=%d stderr=%q", code, errStr)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &sess); err != nil {
		t.Fatal(err)
	}

	// Create a new repo AFTER session start so HasMount returns false on the running container.
	repoLate := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-late"))
	startsBefore := len(fakeDocker.startedSpecs)
	removesBefore := len(fakeDocker.removed)

	// Request both pre-mounted repo-b AND unmounted repo-late with --no-restart:
	// MUST abort transactionally BEFORE creating ANY worktree or updating SQLite!
	code, outStr, errStr = execCLI("attach", sess.ID, "repo-b", "repo-late", "--no-restart", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("strict --no-restart exit code = %d, want %d (stdout=%q stderr=%q)", code, ExitPolicyRefused, outStr, errStr)
	}
	if strings.TrimSpace(outStr) != "" {
		t.Fatalf("expected clean stdout on strict --no-restart failure, got %q", outStr)
	}
	env := decodeErrorEnvelope(t, errStr)
	if env.Error.Code != ErrCodeRestartRequired || env.Error.ExitCode != ExitPolicyRefused {
		t.Fatalf("strict --no-restart envelope = %+v", env)
	}

	// Verify ZERO new worktrees (neither repo-b nor repo-late) and zero container restarts!
	for _, name := range []string{"repo-b", "repo-late"} {
		if _, err := os.Stat(filepath.Join(sess.WorkspacePath, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("strict --no-restart leaked worktree for %s", name)
		}
	}
	for _, srcRepo := range []string{repoB, repoLate} {
		wtList, err := runGit(context.Background(), srcRepo, "worktree", "list", "--porcelain")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(wtList, "worktree ") != 1 {
			t.Fatalf("strict --no-restart leaked linked git worktree in %s:\n%s", srcRepo, wtList)
		}
	}
	if len(fakeDocker.startedSpecs) != startsBefore || len(fakeDocker.removed) != removesBefore {
		t.Fatalf("strict --no-restart restarted container: starts=%d->%d removes=%d->%d",
			startsBefore, len(fakeDocker.startedSpecs), removesBefore, len(fakeDocker.removed))
	}

	// Verify SQLite AttachedRepos is completely unchanged (only repo-a).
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
	stored, err := store.getSession(context.Background(), sess.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.AttachedRepos) != 1 || stored.AttachedRepos[0].Name != "repo-a" {
		t.Fatalf("AttachedRepos mutated after --no-restart refusal: %+v", stored.AttachedRepos)
	}

	// Positive case: attaching pre-mounted repo-b with --no-restart SUCCEEDS without restart!
	code, outStr, errStr = execCLI("attach", sess.ID, "repo-b", "--no-restart", "--json")
	if code != ExitSuccess {
		t.Fatalf("pre-mounted attach --no-restart failed: code=%d stderr=%q", code, errStr)
	}
	var updated sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &updated); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updated.AttachedRepos, []string{"repo-a", "repo-b"}) {
		t.Fatalf("attached_repos after pre-mounted --no-restart = %v", updated.AttachedRepos)
	}
	if len(fakeDocker.startedSpecs) != startsBefore || len(fakeDocker.removed) != removesBefore {
		t.Fatalf("pre-mounted attach --no-restart unexpectedly restarted container")
	}
}

func TestC3NDJSONProgressStream(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "ws-progress")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-c"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-d"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-e"))
	if err := os.WriteFile(filepath.Join(wsRoot, "work.toml"), []byte("[hooks]\non_create = [\"echo ok\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	fakeDocker.imageMissing = true // Exercises image.build phase AND verifies Step 1/1 does not corrupt NDJSON!
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errStr := execCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, errStr)
	}
	if code, _, errStr := execCLI("trust", wsRoot); code != ExitSuccess {
		t.Fatalf("trust failed: code=%d stderr=%q", code, errStr)
	}

	// 1. `work on --progress=json --json`: valid NDJSON on stderr, single valid JSON object on stdout.
	code, outStr, errStr := execCLI("on", "prog-ws", "--workspace", wsRoot, "--repos", "repo-a", "--detach", "--progress=json", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on --progress=json --json failed: code=%d stderr=%q", code, errStr)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &created); err != nil {
		t.Fatalf("stdout is not a single valid JSON object: %q (%v)", outStr, err)
	}
	if created.Name != "prog-ws" {
		t.Fatalf("created session name = %q, want prog-ws", created.Name)
	}

	onEvents := decodeProgressEvents(t, errStr)
	phaseStatusSeen := make(map[string]bool, len(onEvents))
	for _, ev := range onEvents {
		phaseStatusSeen[ev.Phase+":"+ev.Status] = true
	}
	for _, required := range []string{
		"image.check:started",
		"image.check:ok",
		"image.build:started",
		"image.build:ok",
		"workspace.create:started",
		"workspace.create:ok",
		"deps.host:started",
		"deps.host:ok",
		"container.start:started",
		"container.start:ok",
		"deps.container:skipped",
		"hooks:started",
		"hooks:ok",
		"ready:ok",
	} {
		if !phaseStatusSeen[required] {
			t.Fatalf("missing expected on progress event %q in %+v", required, onEvents)
		}
	}

	// 2. `work attach --progress=json --json`: valid NDJSON on stderr, single valid JSON object on stdout.
	code, outStr, errStr = execCLI("attach", created.ID, "repo-b", "--progress=json", "--json")
	if code != ExitSuccess {
		t.Fatalf("work attach --progress=json --json failed: code=%d stderr=%q", code, errStr)
	}
	var attached sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &attached); err != nil {
		t.Fatalf("attach stdout is not a single valid JSON object: %q (%v)", outStr, err)
	}
	if !slices.Equal(attached.AttachedRepos, []string{"repo-a", "repo-b"}) {
		t.Fatalf("attached repos = %v, want [repo-a repo-b]", attached.AttachedRepos)
	}

	attachEvents := decodeProgressEvents(t, errStr)
	attachSeen := make(map[string]bool, len(attachEvents))
	for _, ev := range attachEvents {
		attachSeen[ev.Phase+":"+ev.Status] = true
	}
	for _, required := range []string{
		"workspace.create:started",
		"workspace.create:ok",
		"deps.host:started",
		"deps.host:ok",
		"container.start:skipped",
		"deps.container:skipped",
		"hooks:skipped",
		"ready:ok",
	} {
		if !attachSeen[required] {
			t.Fatalf("missing expected attach progress event %q in %+v", required, attachEvents)
		}
	}
}
