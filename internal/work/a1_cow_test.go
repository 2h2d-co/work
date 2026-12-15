package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestCloneTreeWalkParallelTreePreservesFilesDirsSymlinksAndPerms(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")

	type fileExpect struct {
		rel     string
		content string
		perm    os.FileMode
	}
	type linkExpect struct {
		rel    string
		target string
	}

	var expectedFiles []fileExpect
	var expectedLinks []linkExpect

	// Create 12 nested package directories with 20+ files each (>240 files total),
	// executable files, nested subdirectories, and relative + dangling symlinks.
	execPerm := os.FileMode(0o700)
	writableDirPerm := os.FileMode(0o700)
	readOnlyDirPerm := os.FileMode(0o500)

	for pkgIdx := range 12 {
		pkgDir := filepath.Join(src, fmt.Sprintf("pkg-%02d", pkgIdx))
		libDir := filepath.Join(pkgDir, "lib", "nested")
		binDir := filepath.Join(pkgDir, ".bin")
		if err := os.MkdirAll(libDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binDir, 0o750); err != nil {
			t.Fatal(err)
		}

		for fileIdx := range 20 {
			rel := filepath.Join(fmt.Sprintf("pkg-%02d", pkgIdx), "lib", "nested", fmt.Sprintf("mod-%02d.js", fileIdx))
			content := fmt.Sprintf("export const pkg = %d; export const mod = %d;\n", pkgIdx, fileIdx)
			full := filepath.Join(src, rel)
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			expectedFiles = append(expectedFiles, fileExpect{rel: rel, content: content, perm: 0o600})
		}

		// Add an executable script per package.
		cliRel := filepath.Join(fmt.Sprintf("pkg-%02d", pkgIdx), "lib", "cli.sh")
		cliContent := fmt.Sprintf("#!/bin/sh\necho pkg-%02d\n", pkgIdx)
		cliPath := filepath.Join(src, cliRel)
		if err := os.WriteFile(cliPath, []byte(cliContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cliPath, execPerm); err != nil {
			t.Fatal(err)
		}
		expectedFiles = append(expectedFiles, fileExpect{rel: cliRel, content: cliContent, perm: execPerm})

		// Add a valid relative symlink and a dangling relative symlink.
		linkRel := filepath.Join(fmt.Sprintf("pkg-%02d", pkgIdx), ".bin", "run")
		linkTarget := "../lib/cli.sh"
		if err := os.Symlink(linkTarget, filepath.Join(src, linkRel)); err != nil {
			t.Fatal(err)
		}
		expectedLinks = append(expectedLinks, linkExpect{rel: linkRel, target: linkTarget})

		danglingRel := filepath.Join(fmt.Sprintf("pkg-%02d", pkgIdx), ".bin", "optional-peer")
		danglingTarget := "../../missing-peer/index.js"
		if err := os.Symlink(danglingTarget, filepath.Join(src, danglingRel)); err != nil {
			t.Fatal(err)
		}
		expectedLinks = append(expectedLinks, linkExpect{rel: danglingRel, target: danglingTarget})
	}

	// Include a read-only directory containing a regular file to verify permission restoration.
	roDir := filepath.Join(src, "readonly-dir")
	if err := os.MkdirAll(roDir, 0o750); err != nil {
		t.Fatal(err)
	}
	roFileRel := filepath.Join("readonly-dir", "data.txt")
	if err := os.WriteFile(filepath.Join(src, roFileRel), []byte("immutable-dir-data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectedFiles = append(expectedFiles, fileExpect{rel: roFileRel, content: "immutable-dir-data\n", perm: 0o600})
	if err := os.Chmod(roDir, readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(roDir, writableDirPerm)
	})

	if len(expectedFiles) < 200 {
		t.Fatalf("test setup should have >= 200 files, got %d", len(expectedFiles))
	}

	dst := filepath.Join(root, "dst")
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(dst, "readonly-dir"), writableDirPerm)
	})
	if err := cloneTreeWalk(src, dst); err != nil {
		t.Fatalf("cloneTreeWalk failed: %v", err)
	}

	for _, f := range expectedFiles {
		dstFile := filepath.Clean(filepath.Join(dst, f.rel))
		info, err := os.Lstat(dstFile)
		if err != nil {
			t.Fatalf("lstat cloned file %s: %v", f.rel, err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("cloned %s is not a regular file: %v", f.rel, info.Mode())
		}
		if gotPerm := info.Mode().Perm(); gotPerm != f.perm {
			t.Fatalf("cloned %s perm = %04o, want %04o", f.rel, gotPerm, f.perm)
		}
		data, err := os.ReadFile(dstFile)
		if err != nil {
			t.Fatalf("read cloned file %s: %v", f.rel, err)
		}
		if string(data) != f.content {
			t.Fatalf("cloned %s content = %q, want %q", f.rel, string(data), f.content)
		}
	}

	for _, l := range expectedLinks {
		dstLink := filepath.Join(dst, l.rel)
		info, err := os.Lstat(dstLink)
		if err != nil {
			t.Fatalf("lstat cloned symlink %s: %v", l.rel, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("cloned %s is not a symlink", l.rel)
		}
		gotTarget, err := os.Readlink(dstLink)
		if err != nil {
			t.Fatalf("readlink cloned %s: %v", l.rel, err)
		}
		if gotTarget != l.target {
			t.Fatalf("cloned symlink %s target = %q, want %q", l.rel, gotTarget, l.target)
		}
	}

	roDstInfo, err := os.Lstat(filepath.Join(dst, "readonly-dir"))
	if err != nil {
		t.Fatalf("lstat cloned readonly-dir: %v", err)
	}
	if gotPerm := roDstInfo.Mode().Perm(); gotPerm != readOnlyDirPerm {
		t.Fatalf("cloned readonly-dir perm = %04o, want %04o", gotPerm, readOnlyDirPerm)
	}
}

func TestRunCloneFileJobsWorkerBoundsAndCancellation(t *testing.T) {
	if got := cloneWorkerCount(0); got != 1 {
		t.Fatalf("cloneWorkerCount(0) = %d, want 1", got)
	}
	if got := cloneWorkerCount(1); got != 1 {
		t.Fatalf("cloneWorkerCount(1) = %d, want 1", got)
	}
	if got := cloneWorkerCount(100); got < 1 || got > 8 {
		t.Fatalf("cloneWorkerCount(100) = %d, want in [1, 8]", got)
	}
	if got := cloneWorkerCount(2); got < 1 || got > 2 {
		t.Fatalf("cloneWorkerCount(2) = %d, want in [1, 2]", got)
	}

	jobs := make([]cloneFileJob, 250)
	for i := range jobs {
		jobs[i] = cloneFileJob{
			srcPath: fmt.Sprintf("/src/file-%03d", i),
			dstPath: fmt.Sprintf("/dst/file-%03d", i),
			perm:    0o600,
		}
	}

	sentinelErr := errors.New("injected clone failure")
	var started atomic.Int32
	gate := make(chan struct{})
	var closeGateOnce sync.Once

	err := runCloneFileJobs(jobs, func(srcPath string, _ string, _ os.FileMode) error {
		n := started.Add(1)
		if srcPath == "/src/file-002" {
			closeGateOnce.Do(func() { close(gate) })
			return sentinelErr
		}
		if n > 16 {
			<-gate
		}
		return nil
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("runCloneFileJobs error = %v, want %v", err, sentinelErr)
	}
	if runtime.NumCPU() > 1 && int(started.Load()) >= len(jobs) {
		t.Fatalf("expected cancellation to stop remaining jobs early, executed %d/%d", started.Load(), len(jobs))
	}
}

type orderedDepsMockRuntime struct {
	*fakeRuntime
	mu           sync.Mutex
	events       []string
	startHandler func(spec containerStartSpec) error
}

func newOrderedDepsMockRuntime() *orderedDepsMockRuntime {
	return &orderedDepsMockRuntime{
		fakeRuntime: newFakeRuntime(),
	}
}

func (m *orderedDepsMockRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	m.mu.Lock()
	m.events = append(m.events, "start")
	handler := m.startHandler
	m.mu.Unlock()
	if handler != nil {
		if err := handler(spec); err != nil {
			return err
		}
	}
	return m.fakeRuntime.StartContainer(ctx, spec)
}

func (m *orderedDepsMockRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout, stderr io.Writer) error {
	cmdDesc := strings.Join(spec.Command, " ")
	if len(spec.Command) == 3 && spec.Command[1] == "-lc" {
		cmdDesc = spec.Command[2]
	}
	m.mu.Lock()
	m.events = append(m.events, "exec:"+cmdDesc)
	m.mu.Unlock()
	return m.fakeRuntime.Exec(ctx, spec, stdin, stdout, stderr)
}

func (m *orderedDepsMockRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout, stderr io.Writer) error {
	cmdDesc := strings.Join(spec.Command, " ")
	if len(spec.Command) == 3 && spec.Command[1] == "-lc" {
		cmdDesc = spec.Command[2]
	}
	m.mu.Lock()
	m.events = append(m.events, "build:"+cmdDesc)
	m.mu.Unlock()
	return m.fakeRuntime.RunEphemeral(ctx, spec, stdout, stderr)
}

func (m *orderedDepsMockRuntime) snapshotEvents() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}

func (m *orderedDepsMockRuntime) resetEvents() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = nil
}

func findWorkspaceMountSource(spec containerStartSpec, containerTarget string) (string, bool) {
	for _, m := range spec.Mounts {
		if m.Target == containerTarget {
			return m.Source, true
		}
	}
	return "", false
}

func commitFileInRepo(t *testing.T, repo string, rel string, content string, msg string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := runGit(ctx, repo, "add", rel); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", msg); err != nil {
		t.Fatal(err)
	}
}

func TestHostFirstCoWOrderingOnWorkOn(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "poly-repo"))
	commitFileInRepo(t, repo, "package-lock.json", `{"lockfileVersion":3,"v":1}`+"\n", "add npm lock")
	commitFileInRepo(t, repo, "uv.lock", "version = 1\n", "add uv lock")

	mockRT := newOrderedDepsMockRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: mockRT}

	runCLI := func(args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		return root.Execute()
	}

	if err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support CoW; skipping host-first CoW ordering test")
	}

	// 1. Cold miss session: throwaway builder runs offline BEFORE StartContainer,
	// so StartContainer ALREADY sees both node_modules and .venv!
	mockRT.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
		var repoHostDir string
		for _, m := range spec.Mounts {
			if m.Target == "/dev/poly-repo" {
				repoHostDir = m.Source
				break
			}
		}
		cmdStr := strings.Join(spec.Command, " ")
		if strings.Contains(cmdStr, "npm ci") {
			if err := os.MkdirAll(filepath.Join(repoHostDir, "node_modules", "pkg-a"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoHostDir, "node_modules", "pkg-a", "index.js"), []byte("npm-v1"), 0o600)
		}
		if strings.Contains(cmdStr, "uv sync") {
			if err := os.MkdirAll(filepath.Join(repoHostDir, ".venv", "bin"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoHostDir, ".venv", "bin", "python"), []byte("uv-v1"), 0o600)
		}
		return nil
	}
	mockRT.startHandler = func(spec containerStartSpec) error {
		src, ok := findWorkspaceMountSource(spec, "/dev/poly-repo")
		if !ok {
			return fmt.Errorf("missing /dev/poly-repo mount in %+v", spec.Mounts)
		}
		npmData, err := os.ReadFile(filepath.Clean(filepath.Join(src, "node_modules", "pkg-a", "index.js")))
		if err != nil || string(npmData) != "npm-v1" {
			return fmt.Errorf("expected node_modules hydrated before StartContainer: data=%q err=%w", string(npmData), err)
		}
		uvData, err := os.ReadFile(filepath.Clean(filepath.Join(src, ".venv", "bin", "python")))
		if err != nil || string(uvData) != "uv-v1" {
			return fmt.Errorf("expected .venv hydrated before StartContainer: data=%q err=%w", string(uvData), err)
		}
		return nil
	}

	if err := runCLI("on", "cold-sess", "--workspace", repo, "--detach", "--json"); err != nil {
		t.Fatalf("cold work on failed: %v", err)
	}
	wantColdEvents := []string{"build:npm ci --ignore-scripts", "build:uv sync --frozen --no-install-project --no-install-workspace --no-build", "start"}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, wantColdEvents) {
		t.Fatalf("cold session events = %v, want %v", got, wantColdEvents)
	}

	// 2. Exact hit session: BOTH node_modules and .venv MUST already exist on disk
	// BEFORE StartContainer is called, and zero builder or Exec calls should occur!
	mockRT.resetEvents()
	sawPrePopulatedInStart := false
	mockRT.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
		return fmt.Errorf("unexpected builder run on exact cache hit: %+v", spec)
	}
	mockRT.startHandler = func(spec containerStartSpec) error {
		src, ok := findWorkspaceMountSource(spec, "/dev/poly-repo")
		if !ok {
			return fmt.Errorf("missing /dev/poly-repo mount in %+v", spec.Mounts)
		}
		npmData, err := os.ReadFile(filepath.Clean(filepath.Join(src, "node_modules", "pkg-a", "index.js")))
		if err != nil || string(npmData) != "npm-v1" {
			return fmt.Errorf("expected node_modules pre-populated before StartContainer: data=%q err=%w", string(npmData), err)
		}
		uvData, err := os.ReadFile(filepath.Clean(filepath.Join(src, ".venv", "bin", "python")))
		if err != nil || string(uvData) != "uv-v1" {
			return fmt.Errorf("expected .venv pre-populated before StartContainer: data=%q err=%w", string(uvData), err)
		}
		sawPrePopulatedInStart = true
		return nil
	}

	if err := runCLI("on", "warm-sess", "--workspace", repo, "--detach", "--json"); err != nil {
		t.Fatalf("warm work on failed: %v", err)
	}
	if !sawPrePopulatedInStart {
		t.Fatal("StartContainer mock did not observe pre-populated exact cache hits")
	}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, []string{"start"}) {
		t.Fatalf("warm session events = %v, want [start]", got)
	}

	// 3. Mixed session: uv.lock unchanged (exact hit, zero builder),
	// package-lock.json changed (single builder BEFORE StartContainer).
	commitFileInRepo(t, repo, "package-lock.json", `{"lockfileVersion":3,"v":2}`+"\n", "bump npm lock")
	mockRT.resetEvents()
	var mixedWorkspace string
	mockRT.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
		var repoHostDir string
		for _, m := range spec.Mounts {
			if m.Target == "/dev/poly-repo" {
				repoHostDir = m.Source
				break
			}
		}
		if strings.Contains(strings.Join(spec.Command, " "), "npm ci") {
			if err := os.MkdirAll(filepath.Join(repoHostDir, "node_modules", "pkg-a"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoHostDir, "node_modules", "pkg-a", "index.js"), []byte("npm-v2"), 0o600)
		}
		return fmt.Errorf("unexpected builder run in mixed session: %+v", spec)
	}
	mockRT.startHandler = func(spec containerStartSpec) error {
		src, ok := findWorkspaceMountSource(spec, "/dev/poly-repo")
		if !ok {
			return fmt.Errorf("missing /dev/poly-repo mount in %+v", spec.Mounts)
		}
		mixedWorkspace = src
		uvData, err := os.ReadFile(filepath.Clean(filepath.Join(src, ".venv", "bin", "python")))
		if err != nil || string(uvData) != "uv-v1" {
			return fmt.Errorf("expected exact-hit .venv before StartContainer: data=%q err=%w", string(uvData), err)
		}
		npmData, err := os.ReadFile(filepath.Clean(filepath.Join(src, "node_modules", "pkg-a", "index.js")))
		if err != nil || string(npmData) != "npm-v2" {
			return fmt.Errorf("expected freshly built npm-v2 before StartContainer: data=%q err=%w", string(npmData), err)
		}
		return nil
	}

	if err := runCLI("on", "mixed-sess", "--workspace", repo, "--detach", "--json"); err != nil {
		t.Fatalf("mixed work on failed: %v", err)
	}
	wantMixedEvents := []string{"build:npm ci --ignore-scripts", "start"}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, wantMixedEvents) {
		t.Fatalf("mixed session events = %v, want %v", got, wantMixedEvents)
	}
	gotNpmV2, err := os.ReadFile(filepath.Clean(filepath.Join(mixedWorkspace, "node_modules", "pkg-a", "index.js")))
	if err != nil || string(gotNpmV2) != "npm-v2" {
		t.Fatalf("mixed session final node_modules = %q (%v), want npm-v2", string(gotNpmV2), err)
	}
}

func TestHostFirstCoWOrderingOnWorkAttach(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"repo-a", "repo-b", "repo-c", "repo-d", "repo-e"} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, name))
	}
	repoB := filepath.Join(wsRoot, "repo-b")
	commitFileInRepo(t, repoB, "uv.lock", "version = 1\n", "add uv lock")
	commitFileInRepo(t, repoB, "package-lock.json", `{"v":1}`+"\n", "add npm lock")

	mockRT := newOrderedDepsMockRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: mockRT}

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
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support CoW; skipping attach host-first CoW test")
	}

	// Warm the uv cache for repo-b by starting a first session attaching repo-b.
	mockRT.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
		var repoHostDir string
		for _, m := range spec.Mounts {
			if m.Target == "/dev/ws/repo-b" {
				repoHostDir = m.Source
				break
			}
		}
		if strings.Contains(strings.Join(spec.Command, " "), "uv sync") {
			if err := os.MkdirAll(filepath.Join(repoHostDir, ".venv", "bin"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoHostDir, ".venv", "bin", "python"), []byte("uv-attach-v1"), 0o600)
		}
		// Leave npm failing silently (auto-detected warning) so package-lock.json stays uncached!
		return errors.New("skip npm in warmup")
	}
	if _, err := runCLI("on", "warm-ws", "--workspace", wsRoot, "--repos", "repo-b", "--detach", "--json"); err != nil {
		t.Fatalf("warm-ws failed: %v", err)
	}

	// Create a second session with only repo-a, stop it, then attach repo-b:
	// exact hit (.venv) populates during offline staging without starting the session container!
	out2, err := runCLI("on", "stopped-ws", "--workspace", wsRoot, "--repos", "repo-a", "--detach", "--json")
	if err != nil {
		t.Fatalf("stopped-ws failed: %v", err)
	}
	var sess2 sessionJSONOutput
	if err := json.Unmarshal([]byte(out2), &sess2); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("stop", sess2.ID); err != nil {
		t.Fatal(err)
	}
	mockRT.resetEvents()
	if _, err := runCLI("attach", sess2.ID, "repo-b", "--json"); err != nil {
		t.Fatalf("attach on stopped session failed: %v", err)
	}
	gotStoppedUV, err := os.ReadFile(filepath.Clean(filepath.Join(sess2.WorkspacePath, "repo-b", ".venv", "bin", "python")))
	if err != nil || string(gotStoppedUV) != "uv-attach-v1" {
		t.Fatalf("expected exact-hit .venv populated host-side on stopped attach, got %q (%v)", string(gotStoppedUV), err)
	}
	for _, ev := range mockRT.snapshotEvents() {
		if ev == "start" {
			t.Fatalf("stopped attach must not start session container, events=%v", mockRT.snapshotEvents())
		}
	}

	// Create a brand-new repo-f AFTER session start, warm its uv cache, then attach it live to
	// running warm-ws: zero container restart, exact-hit .venv restored, npm built in throwaway builder!
	repoF := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-f"))
	commitFileInRepo(t, repoF, "uv.lock", "version = 1\n", "add uv lock")
	commitFileInRepo(t, repoF, "package-lock.json", `{"v":1}`+"\n", "add npm lock")

	mockRT.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
		var repoHostDir string
		for _, m := range spec.Mounts {
			if m.Target == "/dev/ws/repo-f" {
				repoHostDir = m.Source
				break
			}
		}
		if strings.Contains(strings.Join(spec.Command, " "), "uv sync") {
			if err := os.MkdirAll(filepath.Join(repoHostDir, ".venv", "bin"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoHostDir, ".venv", "bin", "python"), []byte("uv-f-v1"), 0o600)
		}
		return errors.New("skip npm in warmup")
	}
	if _, err := runCLI("on", "warm-f", "--workspace", wsRoot, "--repos", "repo-f", "--detach", "--json"); err != nil {
		t.Fatalf("warm-f failed: %v", err)
	}

	mockRT.resetEvents()
	mockRT.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
		var repoHostDir string
		for _, m := range spec.Mounts {
			if m.Target == "/dev/ws/repo-f" {
				repoHostDir = m.Source
				break
			}
		}
		if strings.Contains(strings.Join(spec.Command, " "), "npm ci") {
			if err := os.MkdirAll(filepath.Join(repoHostDir, "node_modules", "f-pkg"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoHostDir, "node_modules", "f-pkg", "index.js"), []byte("npm-f-v1"), 0o600)
		}
		return fmt.Errorf("unexpected builder run during attach: %+v", spec)
	}

	attachOut, err := runCLI("attach", "warm-ws", "repo-f", "--json")
	if err != nil {
		t.Fatalf("attach repo-f to warm-ws failed: %v", err)
	}
	var warmWSJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(attachOut), &warmWSJSON); err != nil {
		t.Fatal(err)
	}
	wantAttachEvents := []string{"build:npm ci --ignore-scripts"}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, wantAttachEvents) {
		t.Fatalf("attach events = %v, want %v (zero container restart)", got, wantAttachEvents)
	}
	if uvData, rErr := os.ReadFile(filepath.Clean(filepath.Join(warmWSJSON.WorkspacePath, "repo-f", ".venv", "bin", "python"))); rErr != nil || string(uvData) != "uv-f-v1" {
		t.Fatalf("attached repo-f .venv = %q (%v), want uv-f-v1", string(uvData), rErr)
	}
	if npmData, rErr := os.ReadFile(filepath.Clean(filepath.Join(warmWSJSON.WorkspacePath, "repo-f", "node_modules", "f-pkg", "index.js"))); rErr != nil || string(npmData) != "npm-f-v1" {
		t.Fatalf("attached repo-f node_modules = %q (%v), want npm-f-v1", string(npmData), rErr)
	}
}
