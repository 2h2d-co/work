package work

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type seedFakeRuntime struct {
	state       containerState
	execCalls   []containerExecSpec
	execHandler func(spec containerExecSpec) error
}

func (f *seedFakeRuntime) Name() string                                          { return runtimeDocker }
func (f *seedFakeRuntime) Binary() string                                        { return "docker" }
func (f *seedFakeRuntime) Available(_ context.Context) error                     { return nil }
func (f *seedFakeRuntime) ImageExists(_ context.Context, _ string) (bool, error) { return true, nil }
func (f *seedFakeRuntime) ImageID(_ context.Context, _ string) (string, error) {
	return "sha256:abcdef123456", nil
}
func (f *seedFakeRuntime) BuildImage(_ context.Context, _, _, _ string, _, _ io.Writer) error {
	return nil
}
func (f *seedFakeRuntime) StartContainer(_ context.Context, _ containerStartSpec) error { return nil }
func (f *seedFakeRuntime) StopContainer(_ context.Context, _ string) error              { return nil }
func (f *seedFakeRuntime) EnsureStarted(_ context.Context, _ string) error              { return nil }
func (f *seedFakeRuntime) Remove(_ context.Context, _ string) error                     { return nil }
func (f *seedFakeRuntime) HasMount(_ context.Context, _ string, _ string) (bool, error) {
	return true, nil
}
func (f *seedFakeRuntime) InspectState(_ context.Context, _ string) (containerState, error) {
	if f.state == "" {
		return containerStateRunning, nil
	}
	return f.state, nil
}
func (f *seedFakeRuntime) Exec(_ context.Context, spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
	f.execCalls = append(f.execCalls, spec)
	if f.execHandler != nil {
		return f.execHandler(spec)
	}
	return nil
}

func TestCoWProbeAndCloneTreePreservesSymlinksAndFiles(t *testing.T) {
	root := t.TempDir()
	if runtime.GOOS == "darwin" && !supportsCoW(root) {
		t.Fatalf("expected supportsCoW(%s) = true on macOS APFS", root)
	}

	src := filepath.Join(root, "src")
	if err := os.MkdirAll(filepath.Join(src, "pkg", ".bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "pkg", "index.js"), []byte("module.exports = 42;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../index.js", filepath.Join(src, "pkg", ".bin", "tool")); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(root, "dst")
	if err := cloneTreeCoW(src, dst); err != nil {
		t.Fatalf("cloneTreeCoW failed: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Clean(filepath.Join(dst, "pkg", "index.js")))
	if err != nil {
		t.Fatalf("read cloned file: %v", err)
	}
	if string(gotBytes) != "module.exports = 42;\n" {
		t.Fatalf("cloned content = %q", string(gotBytes))
	}
	target, err := os.Readlink(filepath.Join(dst, "pkg", ".bin", "tool"))
	if err != nil {
		t.Fatalf("readlink cloned symlink: %v", err)
	}
	if target != "../index.js" {
		t.Fatalf("cloned symlink target = %q, want ../index.js", target)
	}
}

func TestResolveRepoSeedSpecAutoAndOverrides(t *testing.T) {
	t.Run("auto-detects pnpm over npm", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: 9.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		spec, ok := resolveRepoSeedSpec(dir, ProjectConfig{})
		if !ok {
			t.Fatal("expected pnpm seed spec")
		}
		if spec.Lockfile != "pnpm-lock.yaml" || spec.Command != "pnpm install --frozen-lockfile" || spec.Explicit {
			t.Fatalf("unexpected spec: %+v", spec)
		}
	})

	t.Run("auto-detects package-lock.json with safe ignore-scripts", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		spec, ok := resolveRepoSeedSpec(dir, ProjectConfig{})
		if !ok {
			t.Fatal("expected npm seed spec")
		}
		if spec.Lockfile != "package-lock.json" || spec.Command != "npm ci --ignore-scripts" {
			t.Fatalf("unexpected spec: %+v", spec)
		}
	})

	t.Run("work.toml can disable seeding", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: 9.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		disabled := false
		if _, ok := resolveRepoSeedSpec(dir, ProjectConfig{Seed: SeedConfig{Enabled: &disabled}}); ok {
			t.Fatal("expected seeding disabled")
		}
	})

	t.Run("work.toml custom seed spec", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "uv.lock"), []byte("version = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		spec, ok := resolveRepoSeedSpec(dir, ProjectConfig{
			Seed: SeedConfig{
				Lockfile: "uv.lock",
				Command:  "uv sync --frozen",
				Paths:    []string{".venv"},
				Keep:     3,
			},
		})
		if !ok || !spec.Explicit || spec.Lockfile != "uv.lock" || spec.Keep != 3 {
			t.Fatalf("unexpected custom spec: ok=%v spec=%+v", ok, spec)
		}
	})
}

func TestDiscoverNodeModulesPathsMonorepo(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"node_modules/pkg-a/node_modules/nested",
		"packages/app/node_modules/foo",
		"packages/lib/node_modules/bar",
		".git/objects",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	got, err := discoverNodeModulesPaths(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"node_modules", "packages/app/node_modules", "packages/lib/node_modules"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverNodeModulesPaths = %v, want %v", got, want)
	}
}

func TestSeedAttachedReposColdHitNearHitAndFailures(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support CoW; skipping CoW seeding flow test")
	}

	sourceRepo := filepath.Join(t.TempDir(), "source-app")
	if err := os.MkdirAll(sourceRepo, 0o750); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
		State:     StateConfig{Root: stateRoot},
	}

	makeWorktree := func(name string, lockContent string) string {
		wt := filepath.Join(stateRoot, "proj", name, "workspace", "app")
		if err := os.MkdirAll(wt, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "pnpm-lock.yaml"), []byte(lockContent), 0o600); err != nil {
			t.Fatal(err)
		}
		return wt
	}

	// 1. Cold miss: runs container install and captures seed.
	wt1 := makeWorktree("s1", "lockfileVersion: 9.0\ndep: v1\n")
	rt1 := &seedFakeRuntime{
		execHandler: func(_ containerExecSpec) error {
			nm := filepath.Join(wt1, "node_modules", "left-pad")
			if err := os.MkdirAll(nm, 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(nm, "version.txt"), []byte("v1"), 0o600)
		},
	}
	var errOut bytes.Buffer
	app := &App{out: io.Discard, errOut: &errOut, stdin: strings.NewReader("")}
	session1 := sessionRecord{
		ContainerName:        "work-s1",
		ContainerProjectPath: "/dev/ws",
		WorkspaceMode:        workspaceModeWorkspace,
		Shell:                "/bin/bash",
	}
	repo1 := attachedRepo{Name: "app", SourcePath: sourceRepo, WorktreePath: wt1}
	if err := app.seedAttachedRepos(context.Background(), cfg, rt1, session1, []attachedRepo{repo1}, false); err != nil {
		t.Fatalf("cold miss seed failed: %v", err)
	}
	if len(rt1.execCalls) != 1 || rt1.execCalls[0].Workdir != "/dev/ws/app" {
		t.Fatalf("expected 1 container exec at /dev/ws/app, got %+v", rt1.execCalls)
	}

	// 2. Exact hit on second session: zero container execs, node_modules CoW-cloned!
	wt2 := makeWorktree("s2", "lockfileVersion: 9.0\ndep: v1\n")
	rt2 := &seedFakeRuntime{}
	repo2 := attachedRepo{Name: "app", SourcePath: sourceRepo, WorktreePath: wt2}
	if err := app.seedAttachedRepos(context.Background(), cfg, rt2, session1, []attachedRepo{repo2}, false); err != nil {
		t.Fatalf("exact hit seed failed: %v", err)
	}
	if len(rt2.execCalls) != 0 {
		t.Fatalf("expected 0 container execs on exact hit, got %d", len(rt2.execCalls))
	}
	gotV1, err := os.ReadFile(filepath.Clean(filepath.Join(wt2, "node_modules", "left-pad", "version.txt")))
	if err != nil || string(gotV1) != "v1" {
		t.Fatalf("exact hit did not clone node_modules: got %q err=%v", string(gotV1), err)
	}

	// 3. Near-hit on third session with updated lockfile: pre-clones v1 before running delta install!
	wt3 := makeWorktree("s3", "lockfileVersion: 9.0\ndep: v2\n")
	sawPreClonedV1 := false
	rt3 := &seedFakeRuntime{
		execHandler: func(_ containerExecSpec) error {
			data, rErr := os.ReadFile(filepath.Clean(filepath.Join(wt3, "node_modules", "left-pad", "version.txt")))
			if rErr == nil && string(data) == "v1" {
				sawPreClonedV1 = true
			}
			return os.WriteFile(filepath.Join(wt3, "node_modules", "left-pad", "version.txt"), []byte("v2"), 0o600)
		},
	}
	repo3 := attachedRepo{Name: "app", SourcePath: sourceRepo, WorktreePath: wt3}
	if err := app.seedAttachedRepos(context.Background(), cfg, rt3, session1, []attachedRepo{repo3}, false); err != nil {
		t.Fatalf("near-hit seed failed: %v", err)
	}
	if !sawPreClonedV1 {
		t.Fatal("expected near-hit to pre-clone previous v1 seed before container delta install")
	}
	if len(rt3.execCalls) != 1 {
		t.Fatalf("expected 1 container exec on near-hit, got %d", len(rt3.execCalls))
	}

	// 4. --no-seed skips seeding completely.
	wt4 := makeWorktree("s4", "lockfileVersion: 9.0\ndep: v2\n")
	rt4 := &seedFakeRuntime{}
	repo4 := attachedRepo{Name: "app", SourcePath: sourceRepo, WorktreePath: wt4}
	if err := app.seedAttachedRepos(context.Background(), cfg, rt4, session1, []attachedRepo{repo4}, true); err != nil {
		t.Fatalf("--no-seed failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wt4, "node_modules")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no node_modules when --no-seed is set, err=%v", statErr)
	}

	// 5. Auto-detected install error warns and continues without failing session creation.
	wt5 := makeWorktree("s5", "lockfileVersion: 9.0\ndep: v3-broken\n")
	rt5 := &seedFakeRuntime{
		execHandler: func(_ containerExecSpec) error {
			return errors.New("offline registry")
		},
	}
	errOut.Reset()
	repo5 := attachedRepo{Name: "app", SourcePath: sourceRepo, WorktreePath: wt5}
	if err := app.seedAttachedRepos(context.Background(), cfg, rt5, session1, []attachedRepo{repo5}, false); err != nil {
		t.Fatalf("auto-detected install error should warn, not fail: %v", err)
	}
	if !strings.Contains(errOut.String(), "warning: auto-seed for app") {
		t.Fatalf("expected warning in stderr, got %q", errOut.String())
	}
}

func TestPruneAllSeedsDryRunAndExecute(t *testing.T) {
	stateRoot := t.TempDir()
	repoDir := filepath.Join(stateRoot, "seeds", "linux-arm64", "repo-abc")
	for i, name := range []string{"hash-oldest", "hash-mid", "hash-newest", "dead.tmp-12345"} {
		dir := filepath.Join(repoDir, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Add(-time.Duration(4-i) * time.Hour)
		if name == "dead.tmp-12345" {
			ts = time.Now().Add(-2 * time.Hour)
		}
		if err := os.Chtimes(dir, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	wouldPrune := pruneAllSeeds(stateRoot, 2, true)
	if len(wouldPrune) != 2 {
		t.Fatalf("dry-run expected 2 prunable seeds, got %v", wouldPrune)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "hash-oldest")); err != nil {
		t.Fatalf("dry-run should not delete hash-oldest: %v", err)
	}

	pruned := pruneAllSeeds(stateRoot, 2, false)
	if len(pruned) != 2 {
		t.Fatalf("execute expected 2 pruned seeds, got %v", pruned)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "hash-oldest")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected hash-oldest deleted, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "hash-newest")); err != nil {
		t.Fatalf("expected hash-newest retained: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "hash-mid")); err != nil {
		t.Fatalf("expected hash-mid retained: %v", err)
	}
}

func TestEmbeddedContainerfileSetsReadableMiseConfigPermissions(t *testing.T) {
	content := string(embeddedDefaultContainerfile)
	for _, want := range []string{
		"chmod 0644 /mise/config.toml",
		"chmod 0644 /mise/mise.lock",
		"chmod -R a+rX /mise/locks",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("embedded debian13-mise.Containerfile missing %q", want)
		}
	}
}
