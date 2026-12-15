package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func writeBatch7TestConfig(t *testing.T, stateRoot string) string {
	t.Helper()
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(cfgDir, "config.toml")
	cfgContent := fmt.Sprintf(`[container]
runtime = "docker"
base_image = %q
shell = "/bin/bash"
canonical_root = "/dev"
home = "/home/work"

[state]
root = %q
`, defaultBuiltImage, stateRoot)
	if err := os.WriteFile(configPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestV052Batch7_Item24_AppleChildRepoTranscripts(t *testing.T) {
	wsRoot := filepath.Join(t.TempDir(), "multi-ws")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "apps", "web"))

	hostHome := t.TempDir()
	hostPiAgent := filepath.Join(hostHome, ".pi", "agent")
	hostPiNotes := filepath.Join(hostPiAgent, "notes-telemetry")
	hostClaude := filepath.Join(hostHome, ".claude")
	for _, dir := range []string{hostPiAgent, hostPiNotes, hostClaude} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	sessionHome := filepath.Join(t.TempDir(), "session-home")
	if err := os.MkdirAll(sessionHome, 0o700); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(t.TempDir(), "state")

	cfg := &Config{
		Container: ContainerConfig{
			Runtime:       runtimeApple,
			BaseImage:     defaultBuiltImage,
			Shell:         "/bin/bash",
			CanonicalRoot: "/dev",
			Home:          "/home/work",
		},
		State: StateConfig{Root: stateRoot},
	}

	session := sessionRecord{
		ID:                   "11111111-1111-4111-8111-111111111111",
		Name:                 "apple-transcripts",
		ProjectKey:           projectKeyForPath(wsRoot),
		SourcePath:           wsRoot,
		RepoPath:             filepath.Join(t.TempDir(), "workspace"),
		HomePath:             sessionHome,
		ContainerProjectPath: "/dev/multi-ws",
		ContainerHome:        "/home/work",
		ContainerName:        "work-11111111-1111-4111-8111-111111111111",
		Runtime:              runtimeApple,
		WorkspaceMode:        workspaceModeWorkspace,
		IsolationMode:        isolationWorktree,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		// Only repo-a attached initially; repo-b and apps/web are discovered child repos.
		AttachedRepos: []attachedRepo{
			{Name: "repo-a", SourcePath: filepath.Join(wsRoot, "repo-a"), WorktreePath: filepath.Join(t.TempDir(), "wt-a")},
		},
	}

	spec, err := buildContainerStartSpec(context.Background(), cfg, ProjectConfig{}, session, hostHome)
	if err != nil {
		t.Fatalf("buildContainerStartSpec(apple) failed: %v", err)
	}

	mountTargets := make(map[string]mountSpec, len(spec.Mounts))
	for _, m := range spec.Mounts {
		mountTargets[m.Target] = m
	}

	for _, childPath := range []string{"/dev/multi-ws", "/dev/multi-ws/repo-a", "/dev/multi-ws/repo-b", "/dev/multi-ws/apps/web"} {
		piKey := projectKeyForPath(childPath)
		piSessionsTarget := path.Join("/home/work", ".pi", "agent", "sessions", piKey)
		if _, ok := mountTargets[piSessionsTarget]; !ok {
			t.Errorf("apple runtime missing Pi sessions mount %s", piSessionsTarget)
		}
		piNotesTarget := path.Join("/home/work", ".pi", "agent", "notes-telemetry", piKey)
		if _, ok := mountTargets[piNotesTarget]; !ok {
			t.Errorf("apple runtime missing Pi notes-telemetry mount %s", piNotesTarget)
		}
		claudeKey := claudeProjectKeyForPath(childPath)
		claudeTarget := path.Join("/home/work", ".claude", "projects", claudeKey)
		if _, ok := mountTargets[claudeTarget]; !ok {
			t.Errorf("apple runtime missing Claude project mount %s", claudeTarget)
		}
	}
}

func TestV052Batch7_Item25_PlanReuseValidationAndRemoteOfflineFalse(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	configPath := writeBatch7TestConfig(t, stateRoot)

	repoA := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-b"))

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// Create an existing worktree session on repo-a with custom branch, mount-path, and offline=true.
	code, outStr, errStr := execCLI(
		"on", "reuse-plan-sess",
		"--workspace", repoA,
		"--branch", "feat/existing",
		"--mount-path", "/dev/custom-a",
		"--offline",
		"--no-deps",
		"--detach",
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("create session failed: code=%d stderr=%q", code, errStr)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &created); err != nil {
		t.Fatalf("decode created session: %v", err)
	}

	// Compatible `--if-exists reuse --plan --json` succeeds and reflects reused session.
	code, outStr, errStr = execCLI(
		"on", "reuse-plan-sess",
		"--workspace", repoA,
		"--branch", "feat/existing",
		"--mount-path", "/dev/custom-a",
		"--offline",
		"--if-exists", "reuse",
		"--plan",
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("compatible reuse --plan failed: code=%d stderr=%q", code, errStr)
	}
	var plan onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &plan); err != nil {
		t.Fatalf("decode reuse plan: %v (%q)", err, outStr)
	}
	if plan.Name != "reuse-plan-sess" || plan.WorkspaceMode != workspaceModeWorktree ||
		plan.CanonicalPath != "/dev/custom-a" || !plan.Offline || len(plan.ReposToAttach) != 0 {
		t.Fatalf("unexpected reuse plan output: %+v", plan)
	}

	// Incompatible reuse flags must fail with ExitConflict (4) during BOTH --plan and normal reuse.
	incompatibleCases := []struct {
		name        string
		args        []string
		wantContain string
	}{
		{
			name:        "workspace mismatch",
			args:        []string{"--workspace", repoB},
			wantContain: "workspace",
		},
		{
			name:        "workspace-root mode mismatch",
			args:        []string{"--workspace-root"},
			wantContain: "workspace mode",
		},
		{
			name:        "workspace + workspace-root mode mismatch",
			args:        []string{"--workspace", repoA, "--workspace-root"},
			wantContain: "workspace mode",
		},
		{
			name:        "mount-path mismatch",
			args:        []string{"--mount-path", "/dev/other-path"},
			wantContain: "mount-path",
		},
		{
			name:        "branch mismatch",
			args:        []string{"--branch", "feat/other"},
			wantContain: "branch",
		},
		{
			name:        "offline=false mismatch",
			args:        []string{"--offline=false"},
			wantContain: "offline",
		},
		{
			name:        "profile mismatch",
			args:        []string{"--profile", "restricted"},
			wantContain: "profile",
		},
	}

	for _, tc := range incompatibleCases {
		t.Run("plan/"+tc.name, func(t *testing.T) {
			args := append([]string{"on", "reuse-plan-sess", "--if-exists", "reuse", "--plan", "--json"}, tc.args...)
			code, _, errStr := execCLI(args...)
			if code != ExitConflict {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, ExitConflict, errStr)
			}
			var env ErrorEnvelope
			if err := json.Unmarshal([]byte(errStr), &env); err != nil {
				t.Fatalf("decode error envelope: %v (%q)", err, errStr)
			}
			if env.Error.Code != ErrCodeConflict || !strings.Contains(env.Error.Message, tc.wantContain) {
				t.Fatalf("unexpected error envelope: %+v", env)
			}
		})
		t.Run("reuse/"+tc.name, func(t *testing.T) {
			args := append([]string{"on", "reuse-plan-sess", "--if-exists", "reuse", "--detach", "--json"}, tc.args...)
			code, _, errStr := execCLI(args...)
			if code != ExitConflict {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, ExitConflict, errStr)
			}
			if !strings.Contains(errStr, tc.wantContain) {
				t.Fatalf("expected stderr to mention %q, got %q", tc.wantContain, errStr)
			}
		})
	}

	// Verify buildOnRemoteArgs & CLI remote forwarding for --offline=false.
	argsFalse := buildOnRemoteArgs(onRemoteArgsSpec{
		Name:            "s1",
		Offline:         false,
		OfflineExplicit: true,
	})
	if !slices.Contains(argsFalse, "--offline=false") {
		t.Fatalf("buildOnRemoteArgs(Offline=false, OfflineExplicit=true) = %v, want --offline=false", argsFalse)
	}
	argsUnset := buildOnRemoteArgs(onRemoteArgsSpec{
		Name:            "s1",
		Offline:         false,
		OfflineExplicit: false,
	})
	if slices.Contains(argsUnset, "--offline") || slices.Contains(argsUnset, "--offline=false") {
		t.Fatalf("buildOnRemoteArgs(unset offline) unexpectedly contained offline flag: %v", argsUnset)
	}
	argsTrue := buildOnRemoteArgs(onRemoteArgsSpec{
		Name:            "s1",
		Offline:         true,
		OfflineExplicit: true,
	})
	if !slices.Contains(argsTrue, "--offline") || slices.Contains(argsTrue, "--offline=false") {
		t.Fatalf("buildOnRemoteArgs(Offline=true) = %v, want --offline", argsTrue)
	}

	var capturedRemoteArgs []string
	var out, errOut bytes.Buffer
	remoteApp := newTestAppWithFakes(&out, &errOut, runtimes, func(_ context.Context, _ string, _ bool, remoteArgs []string, _ io.Reader, _, _ io.Writer) error {
		capturedRemoteArgs = slices.Clone(remoteArgs)
		return nil
	})
	code = remoteApp.execute([]string{"--config", configPath, "on", "remote-sess", "--host", "remote-box", "--if-exists", "reuse", "--offline=false", "--detach"})
	if code != ExitSuccess {
		t.Fatalf("remote on --offline=false failed: code=%d stderr=%q", code, errOut.String())
	}
	if !slices.Contains(capturedRemoteArgs, "--offline=false") {
		t.Fatalf("remote dispatch args = %v, want --offline=false", capturedRemoteArgs)
	}
}

func TestV052Batch7_Item26_SideEffectFreeCoWAndBaseAwareDepPlan(t *testing.T) {
	// 1. Read-only 0500 directory: supportsCoWReadOnly writes ZERO files.
	roDir := filepath.Join(t.TempDir(), "readonly-state")
	if err := os.MkdirAll(roDir, 0o700); err != nil {
		t.Fatal(err)
	}
	readOnlyDirPerm := os.FileMode(0o500)
	writableDirPerm := os.FileMode(0o700)
	if err := os.Chmod(roDir, readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, writableDirPerm) })

	// Check both the read-only dir itself and a non-existent child path under it.
	nonExistentChild := filepath.Join(roDir, "sub", "state")
	gotRO := supportsCoWReadOnly(roDir)
	gotChild := supportsCoWReadOnly(nonExistentChild)
	if gotRO != gotChild {
		t.Fatalf("supportsCoWReadOnly(roDir)=%t != supportsCoWReadOnly(child)=%t", gotRO, gotChild)
	}
	if runtime.GOOS == "darwin" && !gotRO {
		t.Fatalf("expected supportsCoWReadOnly=true on macOS APFS read-only directory")
	}
	entries, err := os.ReadDir(roDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("supportsCoWReadOnly created unexpected files in read-only dir: %v", entries)
	}

	// 2. Cached .cow-capable marker is written by supportsCoW and honored by supportsCoWReadOnly.
	markerDir := filepath.Join(t.TempDir(), "marker-state")
	actualCoW := supportsCoW(markerDir)
	markerBytes, err := os.ReadFile(cowCapableMarkerPath(markerDir))
	if err != nil {
		t.Fatalf("expected supportsCoW to write %s: %v", cowCapableMarkerPath(markerDir), err)
	}
	wantMarker := "false"
	if actualCoW {
		wantMarker = "true"
	}
	if strings.TrimSpace(string(markerBytes)) != wantMarker {
		t.Fatalf(".cow-capable = %q, want %q", strings.TrimSpace(string(markerBytes)), wantMarker)
	}
	// Flip cached marker to the opposite value and confirm supportsCoWReadOnly trusts it.
	flipped := "true\n"
	if actualCoW {
		flipped = "false\n"
	}
	if err := os.WriteFile(cowCapableMarkerPath(markerDir), []byte(flipped), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := supportsCoWReadOnly(markerDir); got != !actualCoW {
		t.Fatalf("supportsCoWReadOnly did not honor cached .cow-capable marker: got %t, want %t", got, !actualCoW)
	}

	// 3. --base-aware dep planning reads work.toml + lockfile/sibling contents at BaseRef via git show.
	stateRoot := filepath.Join(t.TempDir(), "plan-state")
	configPath := writeBatch7TestConfig(t, stateRoot)

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "base-dep-repo"))
	// Commit 1 (v1): pnpm-lock.yaml v1 + package.json v1 (no uv.lock, no work.toml).
	commitFileInRepo(t, repoDir, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages:\n  v1: {}\n", "v1 pnpm lock")
	commitFileInRepo(t, repoDir, "package.json", `{"name":"app","version":"1.0.0"}`+"\n", "v1 package.json")
	v1SHA, err := runGit(context.Background(), repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Seed dep cache entry matching v1's exact hash (if CoW is supported).
	fakeDocker := newFakeRuntime()
	cowSupported := supportsCoWReadOnly(stateRoot)
	if cowSupported {
		v1Spec := depTargetSpec{
			ID:       "auto-pnpm",
			Manager:  "pnpm",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
		}
		v1Hash, hashErr := computeDepCacheHash(repoDir, v1Spec, "/dev/"+filepath.Base(repoDir), fakeDocker.imageID)
		if hashErr != nil {
			t.Fatal(hashErr)
		}
		seedFakeDepCacheEntry(t, stateRoot, repoDir, "auto-pnpm", v1Hash, []string{"node_modules"})
	}

	// Commit 2 (HEAD): change pnpm-lock.yaml + package.json, add uv.lock, and add work.toml disabling pnpm!
	commitFileInRepo(t, repoDir, "pnpm-lock.yaml", "lockfileVersion: '9.0'\npackages:\n  v2: {}\n", "v2 pnpm lock")
	commitFileInRepo(t, repoDir, "package.json", `{"name":"app","version":"2.0.0"}`+"\n", "v2 package.json")
	commitFileInRepo(t, repoDir, "uv.lock", "version = 1\n", "v2 uv lock")
	commitFileInRepo(t, repoDir, "work.toml", "[deps.auto.pnpm]\nenabled = false\n", "v2 disable pnpm in work.toml")

	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// Plan at HEAD (no --base): work.toml disables auto-pnpm, so only auto-uv appears.
	code, outStr, errStr := execCLI("on", "plan-head", "--workspace", repoDir, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("plan at HEAD failed: code=%d stderr=%q", code, errStr)
	}
	var headPlan onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &headPlan); err != nil {
		t.Fatal(err)
	}
	if len(headPlan.DepsPlan) != 1 || headPlan.DepsPlan[0].Target != "auto-uv" {
		t.Fatalf("HEAD deps_plan = %+v, want single auto-uv", headPlan.DepsPlan)
	}

	// Plan at --base <v1SHA>: must read v1's work.toml (absent -> pnpm enabled), v1's pnpm-lock.yaml (hit!), and NOT v2's uv.lock!
	code, outStr, errStr = execCLI("on", "plan-v1", "--workspace", repoDir, "--base", v1SHA, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("plan at --base v1 failed: code=%d stderr=%q", code, errStr)
	}
	var v1Plan onPlanOutput
	if err := json.Unmarshal([]byte(outStr), &v1Plan); err != nil {
		t.Fatal(err)
	}
	wantV1Status := depPlanStatusUnsupported
	if cowSupported {
		wantV1Status = depPlanStatusHit
	}
	if len(v1Plan.DepsPlan) != 1 || v1Plan.DepsPlan[0].Target != "auto-pnpm" || v1Plan.DepsPlan[0].Status != wantV1Status {
		t.Fatalf("--base v1 deps_plan = %+v, want single auto-pnpm=%q", v1Plan.DepsPlan, wantV1Status)
	}
}

func TestV052Batch7_Item27_DepCacheKeyAndContainerImageID(t *testing.T) {
	// 1. computeDepCacheHash includes normalized, sorted Paths and ExcludeSubdirs.
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseSpec := depTargetSpec{
		ID:       "auto-pnpm",
		Manager:  "pnpm",
		Dir:      ".",
		Lockfile: "pnpm-lock.yaml",
		Command:  "pnpm install --frozen-lockfile",
	}
	hBase, err := computeDepCacheHash(repoDir, baseSpec, "/dev/repo", "sha256:img1")
	if err != nil {
		t.Fatal(err)
	}

	specPaths1 := baseSpec
	specPaths1.Paths = []string{"./node_modules/", ".next"}
	hPaths1, err := computeDepCacheHash(repoDir, specPaths1, "/dev/repo", "sha256:img1")
	if err != nil {
		t.Fatal(err)
	}
	if hPaths1 == hBase {
		t.Fatalf("expected non-empty Paths to change dep cache hash (%s == %s)", hPaths1, hBase)
	}

	specPaths2 := baseSpec
	specPaths2.Paths = []string{".next", "node_modules"}
	hPaths2, err := computeDepCacheHash(repoDir, specPaths2, "/dev/repo", "sha256:img1")
	if err != nil {
		t.Fatal(err)
	}
	if hPaths2 != hPaths1 {
		t.Fatalf("expected normalized/reordered Paths to produce identical hash: %s != %s", hPaths2, hPaths1)
	}

	specExcl1 := baseSpec
	specExcl1.ExcludeSubdirs = []string{"packages/web", "./apps/api/"}
	hExcl1, err := computeDepCacheHash(repoDir, specExcl1, "/dev/repo", "sha256:img1")
	if err != nil {
		t.Fatal(err)
	}
	if hExcl1 == hBase {
		t.Fatalf("expected non-empty ExcludeSubdirs to change dep cache hash (%s == %s)", hExcl1, hBase)
	}

	specExcl2 := baseSpec
	specExcl2.ExcludeSubdirs = []string{"apps/api", "packages/web"}
	hExcl2, err := computeDepCacheHash(repoDir, specExcl2, "/dev/repo", "sha256:img1")
	if err != nil {
		t.Fatal(err)
	}
	if hExcl2 != hExcl1 {
		t.Fatalf("expected normalized/reordered ExcludeSubdirs to produce identical hash: %s != %s", hExcl2, hExcl1)
	}

	// 2. Apple container inspect image digest parser.
	id, ref := parseAppleContainerImageInspect(`[{"status":"running","configuration":{"image":{"reference":"work-base:debian13-mise","descriptor":{"digest":"sha256:appledigest123"}}}}]`)
	if id != "sha256:appledigest123" || ref != "work-base:debian13-mise" {
		t.Fatalf("parseAppleContainerImageInspect = (%q, %q)", id, ref)
	}
	id2, ref2 := parseAppleContainerImageInspect(`[{"status":"running","configuration":{"image":{"reference":"work-base:debian13-mise"}}}]`)
	if id2 != "" || ref2 != "work-base:debian13-mise" {
		t.Fatalf("parseAppleContainerImageInspect fallback = (%q, %q)", id2, ref2)
	}

	// 3. No-restart `work attach` uses running container's immutable ContainerImageID
	//    even after the mutable image tag has been rebuilt to a new ImageID.
	stateRoot := filepath.Join(t.TempDir(), "state")
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support copy-on-write; skipping CoW attach cache test")
	}
	configPath := writeBatch7TestConfig(t, stateRoot)

	wsRoot := filepath.Join(t.TempDir(), "ws-img-id")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
	commitFileInRepo(t, repoB, "pnpm-lock.yaml", "lockfileVersion: '9.0'\n", "add pnpm lock")

	fakeDocker := newFakeRuntime()
	const oldImageID = "sha256:old-running-container-image-1111"
	const newImageID = "sha256:new-rebuilt-tag-image-2222"
	fakeDocker.imageID = oldImageID
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	// Start session with repo-a while tag points to oldImageID.
	// repo-b's .git common dir is pre-mounted by Docker so attaching repo-b needs NO restart!
	code, outStr, errStr := execCLI("on", "img-id-sess", "--workspace", wsRoot, "--repos", "repo-a", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on failed: code=%d stderr=%q", code, errStr)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &sess); err != nil {
		t.Fatal(err)
	}

	// Simulate rebuilding the mutable image tag to newImageID while container still runs oldImageID.
	fakeDocker.imageID = newImageID

	pnpmSpec := depTargetSpec{
		ID:       "auto-pnpm",
		Manager:  "pnpm",
		Dir:      ".",
		Lockfile: "pnpm-lock.yaml",
		Command:  "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
	}
	oldHash, err := computeDepCacheHash(repoB, pnpmSpec, sess.ContainerPath+"/repo-b", oldImageID)
	if err != nil {
		t.Fatal(err)
	}
	newHash, err := computeDepCacheHash(repoB, pnpmSpec, sess.ContainerPath+"/repo-b", newImageID)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-seed a cache entry ONLY under oldImageID (NOT newImageID), so attach --no-restart
	// proves it resolves the running container's immutable ContainerImageID.
	seedFakeDepCacheEntry(t, stateRoot, repoB, "auto-pnpm", oldHash, []string{"node_modules"})

	execCount := 0
	fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		execCount++
		return nil
	}

	// Attach repo-b with --no-restart: must hit oldImageID cache (0 execs) and NOT look up newImageID!
	code, _, errStr = execCLI("attach", sess.ID, "repo-b", "--no-restart", "--json")
	if code != ExitSuccess {
		t.Fatalf("work attach --no-restart failed: code=%d stderr=%q", code, errStr)
	}
	if execCount != 0 {
		t.Fatalf("expected 0 execs on oldImageID cache hit, got %d", execCount)
	}
	gotMarker, err := os.ReadFile(filepath.Clean(filepath.Join(sess.WorkspacePath, "repo-b", "node_modules", "marker.txt")))
	if err != nil || string(gotMarker) != oldHash {
		t.Fatalf("expected oldImageID cached marker %q, got %q (%v)", oldHash, string(gotMarker), err)
	}
	targetCacheDir := depsTargetCacheDir(stateRoot, depCacheTierTrusted, currentTargetLinuxPlatform(), repoB, "auto-pnpm")
	if _, err := os.Stat(filepath.Join(targetCacheDir, newHash, "manifest.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dep cache must NOT be stored under rebuilt tag's newImageID (%s)", newHash)
	}
}

func TestV052Batch7_Item28_CollisionFreeDepsCacheDirPreservingTranscriptKeys(t *testing.T) {
	pathA := "/Users/dev/app/web"
	pathB := "/Users/dev/app-web"

	// Canonical projectKeyForPath remains unchanged for cross-host transcript portability.
	if got := projectKeyForPath("/dev/my-workspace"); got != "--dev-my-workspace--" {
		t.Fatalf("projectKeyForPath(/dev/my-workspace) = %q, want --dev-my-workspace--", got)
	}
	if projectKeyForPath(pathA) != projectKeyForPath(pathB) {
		t.Fatalf("sanity check failed: expected %q and %q to share legacy projectKeyForPath", pathA, pathB)
	}

	// uniquePathKey and depsTargetCacheDir MUST disambiguate colliding paths.
	keyA := uniquePathKey(pathA)
	keyB := uniquePathKey(pathB)
	if keyA == keyB {
		t.Fatalf("uniquePathKey collided: %q == %q", keyA, keyB)
	}
	if !strings.HasPrefix(keyA, projectKeyForPath(pathA)+"-") || len(keyA) != len(projectKeyForPath(pathA))+1+8 {
		t.Fatalf("unexpected uniquePathKey format: %q", keyA)
	}

	stateRoot := "/tmp/work-state"
	dirA := depsTargetCacheDir(stateRoot, depCacheTierTrusted, "linux-arm64", pathA, "auto-pnpm")
	dirB := depsTargetCacheDir(stateRoot, depCacheTierTrusted, "linux-arm64", pathB, "auto-pnpm")
	if dirA == dirB {
		t.Fatalf("depsTargetCacheDir collided for %q and %q: %q", pathA, pathB, dirA)
	}
}

func TestV052Batch7_Item29_PiNpmAndGitReadOnlyMounts(t *testing.T) {
	hostHome := t.TempDir()
	hostPiAgent := filepath.Join(hostHome, ".pi", "agent")
	hostNpmDir := filepath.Join(hostPiAgent, "npm")
	hostGitDir := filepath.Join(hostPiAgent, "git")
	if err := os.MkdirAll(filepath.Join(hostNpmDir, "node_modules", "pkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostNpmDir, "node_modules", "pkg", "index.js"), []byte("module.exports = 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(hostGitDir, "ext"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostGitDir, "ext", "main.ts"), []byte("export {};\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionHome := filepath.Join(t.TempDir(), "session-home")
	if err := os.MkdirAll(sessionHome, 0o700); err != nil {
		t.Fatal(err)
	}

	// Verify under review profile (offline, read-only workspace) where Pi is still enabled.
	reviewProf, err := resolveProfile(&Config{}, profileReview)
	if err != nil {
		t.Fatal(err)
	}
	mounts, _, err := prepareSessionHomeAndMounts(
		reviewProf.Tools,
		sessionHome,
		"/home/work",
		"/dev/my-repo",
		hostHome,
		[]string{"/dev/my-repo"},
		nil,
		profileIsolatesHostAgentState(reviewProf),
	)
	if err != nil {
		t.Fatalf("prepareSessionHomeAndMounts failed: %v", err)
	}

	findMount := func(target string) (mountSpec, bool) {
		for _, m := range mounts {
			if m.Target == target {
				return m, true
			}
		}
		return mountSpec{}, false
	}

	for _, tc := range []struct {
		sub    string
		host   string
		target string
	}{
		{sub: "npm", host: hostNpmDir, target: "/home/work/.pi/agent/npm"},
		{sub: "git", host: hostGitDir, target: "/home/work/.pi/agent/git"},
	} {
		m, ok := findMount(tc.target)
		if !ok {
			t.Fatalf("missing Pi mount for %s (mounts=%+v)", tc.target, mounts)
		}
		if m.Source != tc.host || !m.ReadOnly {
			t.Fatalf("mount %s = %+v, want Source=%q ReadOnly=true", tc.target, m, tc.host)
		}
		// Pre-created mount point inside sessionHome must exist and be empty (not bulk-copied).
		destDir := filepath.Join(sessionHome, ".pi", "agent", tc.sub)
		info, statErr := os.Stat(destDir)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected pre-created mountpoint dir %s: err=%v", destDir, statErr)
		}
		entries, readErr := os.ReadDir(destDir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(entries) != 0 {
			t.Fatalf("expected %s to be empty mountpoint (no bulk copy), got %d entries", destDir, len(entries))
		}
	}

	// When npm/git are regular files (not directories), they must not be mounted.
	hostHomeFile := t.TempDir()
	hostPiFile := filepath.Join(hostHomeFile, ".pi", "agent")
	if err := os.MkdirAll(hostPiFile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostPiFile, "npm"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionHome2 := filepath.Join(t.TempDir(), "session-home-2")
	if err := os.MkdirAll(sessionHome2, 0o700); err != nil {
		t.Fatal(err)
	}
	mounts2, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome2, "/home/work", "/dev/r", hostHomeFile, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mounts2 {
		if m.Target == "/home/work/.pi/agent/npm" || m.Target == "/home/work/.pi/agent/git" {
			t.Fatalf("unexpected mount for non-dir/absent Pi subdir: %+v", m)
		}
	}
}

func TestV052Batch7_Item30_UntrustedConfigExitCode7AndAttachPreCheck(t *testing.T) {
	// 1. Direct unit check: requireTrustedProjectConfig returns ExitPolicyRefused + ErrCodeUntrustedConfig
	//    and wrapCLIError does NOT downgrade it to ExitPrepFailed.
	repoDir := t.TempDir()
	rawTOML := []byte("[hooks]\non_attach = [\"echo hi\"]\n")
	trustErr := requireTrustedProjectConfig(context.Background(), nil, &Config{}, repoDir, rawTOML)
	if trustErr == nil {
		t.Fatal("expected untrusted error, got nil")
	}
	if ExitCodeForError(trustErr) != ExitPolicyRefused || ErrorCodeForError(trustErr) != ErrCodeUntrustedConfig {
		t.Fatalf("requireTrustedProjectConfig = (exit=%d, code=%q), want (%d, %q)",
			ExitCodeForError(trustErr), ErrorCodeForError(trustErr), ExitPolicyRefused, ErrCodeUntrustedConfig)
	}
	wrapped := wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Errorf("repo foo: %w", trustErr))
	if ExitCodeForError(wrapped) != ExitPolicyRefused || ErrorCodeForError(wrapped) != ErrCodeUntrustedConfig {
		t.Fatalf("wrapCLIError downgraded untrusted error: (exit=%d, code=%q), want (%d, %q)",
			ExitCodeForError(wrapped), ErrorCodeForError(wrapped), ExitPolicyRefused, ErrCodeUntrustedConfig)
	}

	// 2. End-to-end: `work on` with untrusted child repo on_attach hook returns exit code 7 (untrusted_config).
	stateRoot := filepath.Join(t.TempDir(), "state")
	configPath := writeBatch7TestConfig(t, stateRoot)

	wsRoot := filepath.Join(t.TempDir(), "ws-trust")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-safe"))
	repoUntrusted := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-untrusted"))
	if err := os.WriteFile(filepath.Join(repoUntrusted, "work.toml"), rawTOML, 0o600); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	execCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	code, _, errStr := execCLI("on", "untrusted-child-on", "--workspace", wsRoot, "--repos", "repo-untrusted", "--no-deps", "--detach", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("work on untrusted child repo exit code = %d, want %d (stderr=%q)", code, ExitPolicyRefused, errStr)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(errStr), &env); err != nil {
		t.Fatalf("decode error envelope: %v (%q)", err, errStr)
	}
	if env.Error.Code != ErrCodeUntrustedConfig || env.Error.ExitCode != ExitPolicyRefused {
		t.Fatalf("unexpected error envelope: %+v", env)
	}

	// 3. End-to-end: `work attach` on a live running container when attaching a newly added
	//    untrusted repo WOULD require container recreate -> refuses with exit 7 WITHOUT
	//    killing/recreating the live running container!
	code, outStr, errStr := execCLI("on", "live-ws-sess", "--workspace", wsRoot, "--repos", "repo-safe", "--no-deps", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("create live session failed: code=%d stderr=%q", code, errStr)
	}
	var liveSess sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &liveSess); err != nil {
		t.Fatal(err)
	}

	// Create a new repo AFTER session start so its .git dir is NOT mounted (would require recreate).
	repoLateUntrusted := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-late-untrusted"))
	if err := os.WriteFile(filepath.Join(repoLateUntrusted, "work.toml"), rawTOML, 0o600); err != nil {
		t.Fatal(err)
	}

	startsBefore := len(fakeDocker.startedSpecs)
	removesBefore := len(fakeDocker.removed)

	code, _, errStr = execCLI("attach", liveSess.ID, "repo-late-untrusted", "--no-deps", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("work attach untrusted repo exit code = %d, want %d (stderr=%q)", code, ExitPolicyRefused, errStr)
	}
	var attachEnv ErrorEnvelope
	if err := json.Unmarshal([]byte(errStr), &attachEnv); err != nil {
		t.Fatalf("decode attach error envelope: %v (%q)", err, errStr)
	}
	if attachEnv.Error.Code != ErrCodeUntrustedConfig || attachEnv.Error.ExitCode != ExitPolicyRefused {
		t.Fatalf("unexpected attach error envelope: %+v", attachEnv)
	}
	if len(fakeDocker.removed) != removesBefore || len(fakeDocker.startedSpecs) != startsBefore {
		t.Fatalf("untrusted work attach killed/recreated live container! removed=%v started=%d (before: %d/%d)",
			fakeDocker.removed, len(fakeDocker.startedSpecs), removesBefore, startsBefore)
	}
	if fakeDocker.states[liveSess.ContainerName] != containerStateRunning {
		t.Fatalf("expected live container to remain running, got %q", fakeDocker.states[liveSess.ContainerName])
	}
	// Verify no orphaned worktree was left behind in the session workspace.
	if _, err := os.Stat(filepath.Join(liveSess.WorkspacePath, "repo-late-untrusted")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no worktree created for refused untrusted repo, stat err=%v", err)
	}
}

func TestV052Batch7_Item31_ControlFileDiffPathNormalization(t *testing.T) {
	oldPath := "/tmp/src-ws/docs/NOTES.md"
	newPath := "/tmp/dst-ws/docs/NOTES.md"
	rel := "docs/NOTES.md"

	rawDiff := strings.Join([]string{
		"diff --git a/tmp/src-ws/docs/NOTES.md b/tmp/dst-ws/docs/NOTES.md",
		"index 1111111..2222222 100644",
		"rename from /tmp/src-ws/docs/NOTES.md",
		"rename to /tmp/dst-ws/docs/NOTES.md",
		"--- a/tmp/src-ws/docs/NOTES.md",
		"+++ b/tmp/dst-ws/docs/NOTES.md",
		"@@ -1,3 +1,3 @@",
		" context line mentioning /tmp/src-ws/docs/NOTES.md | keep me",
		"-old line mentioning /tmp/src-ws/docs/NOTES.md and tmp/src-ws/docs/NOTES.md",
		"+new line mentioning /tmp/dst-ws/docs/NOTES.md and tmp/dst-ws/docs/NOTES.md",
		"",
	}, "\n")

	got := normalizeControlFileDiffPaths(rawDiff, rel, oldPath, newPath)
	want := strings.Join([]string{
		"diff --git a/docs/NOTES.md b/docs/NOTES.md",
		"index 1111111..2222222 100644",
		"rename from docs/NOTES.md",
		"rename to docs/NOTES.md",
		"--- a/docs/NOTES.md",
		"+++ b/docs/NOTES.md",
		"@@ -1,3 +1,3 @@",
		" context line mentioning /tmp/src-ws/docs/NOTES.md | keep me",
		"-old line mentioning /tmp/src-ws/docs/NOTES.md and tmp/src-ws/docs/NOTES.md",
		"+new line mentioning /tmp/dst-ws/docs/NOTES.md and tmp/dst-ws/docs/NOTES.md",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("normalizeControlFileDiffPaths mismatch:\nGOT:\n%s\nWANT:\n%s", got, want)
	}

	// Verify --stat output normalizes file line cleanly without touching summary line.
	rawStat := " .../ws/{src-ws => dst-ws}/docs/NOTES.md | 2 +-\n 1 file changed, 1 insertion(+), 1 deletion(-)\n"
	gotStat := normalizeControlFileDiffPaths(rawStat, rel, oldPath, newPath)
	wantStat := " docs/NOTES.md | 2 +-\n 1 file changed, 1 insertion(+), 1 deletion(-)\n"
	if gotStat != wantStat {
		t.Fatalf("normalizeControlFileDiffPaths(stat) = %q, want %q", gotStat, wantStat)
	}

	// Real `git diff --no-index` integration test via computeControlFilePairDiff.
	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "src", "NOTES.md")
	dstFile := filepath.Join(tmp, "dst", "NOTES.md")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("keep "+srcFile+"\nold "+srcFile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstFile, []byte("keep "+srcFile+"\nnew "+dstFile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	diffOut, statOut, err := computeControlFilePairDiff(context.Background(), "NOTES.md", srcFile, dstFile, false)
	if err != nil {
		t.Fatalf("computeControlFilePairDiff failed: %v", err)
	}
	if !strings.Contains(diffOut, "diff --git a/NOTES.md b/NOTES.md\n") {
		t.Fatalf("expected clean a/ and b/ prefixes in diff header, got:\n%s", diffOut)
	}
	if !strings.Contains(diffOut, "--- a/NOTES.md\n") || !strings.Contains(diffOut, "+++ b/NOTES.md\n") {
		t.Fatalf("expected clean --- a/NOTES.md and +++ b/NOTES.md headers, got:\n%s", diffOut)
	}
	if !strings.Contains(diffOut, "-old "+srcFile+"\n") || !strings.Contains(diffOut, "+new "+dstFile+"\n") || !strings.Contains(diffOut, " keep "+srcFile+"\n") {
		t.Fatalf("hunk body lines were corrupted by path normalization:\n%s", diffOut)
	}
	if !strings.HasPrefix(statOut, " NOTES.md | ") {
		t.Fatalf("expected normalized stat line starting with ' NOTES.md | ', got:\n%s", statOut)
	}
}
