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

type depsFakeRuntime struct {
	state            containerState
	imageID          string
	containerImageID string
	ephemeralCalls   []containerEphemeralSpec
	ephemeralHandler func(spec containerEphemeralSpec) error
}

func (f *depsFakeRuntime) Name() string                                          { return runtimeDocker }
func (f *depsFakeRuntime) Binary() string                                        { return "docker" }
func (f *depsFakeRuntime) Available(_ context.Context) error                     { return nil }
func (f *depsFakeRuntime) ImageExists(_ context.Context, _ string) (bool, error) { return true, nil }
func (f *depsFakeRuntime) ImageID(_ context.Context, _ string) (string, error) {
	if f.imageID != "" {
		return f.imageID, nil
	}
	return "sha256:abcdef123456", nil
}
func (f *depsFakeRuntime) ContainerImageID(ctx context.Context, _ string) (string, error) {
	if f.containerImageID != "" {
		return f.containerImageID, nil
	}
	if f.state == containerStateMissing {
		return "", nil
	}
	return f.ImageID(ctx, "")
}
func (f *depsFakeRuntime) BuildImage(_ context.Context, _ buildImageOptions, _, _ io.Writer) error {
	return nil
}
func (f *depsFakeRuntime) StartContainer(_ context.Context, _ containerStartSpec) error { return nil }
func (f *depsFakeRuntime) StopContainer(_ context.Context, _ string) error              { return nil }
func (f *depsFakeRuntime) Remove(_ context.Context, _ string) error                     { return nil }
func (f *depsFakeRuntime) InspectState(_ context.Context, _ string) (containerState, error) {
	if f.state == "" {
		return containerStateRunning, nil
	}
	return f.state, nil
}
func (f *depsFakeRuntime) InspectPorts(_ context.Context, _ string) ([]publishedPort, error) {
	return nil, nil
}
func (f *depsFakeRuntime) Exec(_ context.Context, _ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
	return nil
}
func (f *depsFakeRuntime) RunEphemeral(_ context.Context, spec containerEphemeralSpec, _, _ io.Writer) error {
	f.ephemeralCalls = append(f.ephemeralCalls, spec)
	if f.ephemeralHandler != nil {
		return f.ephemeralHandler(spec)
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

func TestParseHumanDurationAndDepsConfig(t *testing.T) {
	cases := map[string]time.Duration{
		"14d":   14 * 24 * time.Hour,
		"72h":   72 * time.Hour,
		"30m":   30 * time.Minute,
		"1w":    7 * 24 * time.Hour,
		"1d12h": 36 * time.Hour,
	}
	for raw, want := range cases {
		got, err := parseHumanDuration(raw)
		if err != nil || got != want {
			t.Fatalf("parseHumanDuration(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, bad := range []string{"", "0d", "-5d", "14x", "abc"} {
		if _, err := parseHumanDuration(bad); err == nil {
			t.Fatalf("expected error for invalid duration %q", bad)
		}
	}

	dir := filepath.Join(t.TempDir(), "cfg")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	cfgTOML := `[container]
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[deps]
auto = false

[state]
root = "~/.local/state/work"
`
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DepsAutoEnabled() {
		t.Fatal("expected [deps].auto = false to disable DepsAutoEnabled")
	}
	dur, err := cfg.Deps.EffectivePruneAfter()
	if err != nil || dur != 14*24*time.Hour {
		t.Fatalf("default prune_after = %v (%v), want 14d", dur, err)
	}
}

func TestResolveRepoDepTargetsPolyglotAndSubprojects(t *testing.T) {
	t.Run("detects all matching root lockfiles and subproject auto-detection in deterministic order", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "box"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "uv.lock"), []byte("version = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "box", "pnpm-lock.yaml"), []byte("lockfileVersion: 9.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		workTOML := `[deps.targets.box]
dir = "box"
`
		if err := os.WriteFile(filepath.Join(dir, "work.toml"), []byte(workTOML), 0o600); err != nil {
			t.Fatal(err)
		}

		pcfg, found, err := loadProjectConfig(dir)
		if err != nil || !found {
			t.Fatalf("loadProjectConfig: found=%v err=%v", found, err)
		}
		specs, err := resolveRepoDepTargets(dir, pcfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(specs) != 3 {
			t.Fatalf("expected 3 targets, got %+v", specs)
		}
		// Order: root targets first sorted by ID (auto-npm, auto-uv), then subdirs (target-box).
		if specs[0].ID != "auto-npm" || specs[0].Dir != "." || specs[0].Command != "npm ci --ignore-scripts" {
			t.Fatalf("specs[0] = %+v", specs[0])
		}
		if !reflect.DeepEqual(specs[0].ExcludeSubdirs, []string{"box"}) {
			t.Fatalf("specs[0].ExcludeSubdirs = %v, want [box]", specs[0].ExcludeSubdirs)
		}
		if specs[1].ID != "auto-uv" || specs[1].Dir != "." || !reflect.DeepEqual(specs[1].Paths, []string{".venv"}) {
			t.Fatalf("specs[1] = %+v", specs[1])
		}
		if specs[2].ID != "target-box" || specs[2].Dir != "box" || specs[2].Lockfile != "pnpm-lock.yaml" || specs[2].Command != "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile" {
			t.Fatalf("specs[2] = %+v", specs[2])
		}
	})

	t.Run("rejects unknown deps.auto key and escaping target dir", func(t *testing.T) {
		dir := t.TempDir()
		badAuto := `[deps.auto.cargo]
enabled = true
`
		if err := os.WriteFile(filepath.Join(dir, "work.toml"), []byte(badAuto), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadProjectConfig(dir); err == nil || !strings.Contains(err.Error(), "allowed keys are pnpm, npm, uv") {
			t.Fatalf("expected invalid deps.auto error, got %v", err)
		}

		badDir := `[deps.targets.escape]
dir = "../outside"
`
		if err := os.WriteFile(filepath.Join(dir, "work.toml"), []byte(badDir), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadProjectConfig(dir); err == nil || !strings.Contains(err.Error(), "escape") {
			t.Fatalf("expected escaping dir error, got %v", err)
		}
	})

	t.Run("work.toml can disable deps globally or per manager", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "uv.lock"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		disabled := false
		specs, err := resolveRepoDepTargets(dir, ProjectConfig{Deps: ProjectDepsConfig{Enabled: &disabled}})
		if err != nil || len(specs) != 0 {
			t.Fatalf("expected disabled deps, got %+v, %v", specs, err)
		}

		specs, err = resolveRepoDepTargets(dir, ProjectConfig{
			Deps: ProjectDepsConfig{
				Auto: map[string]DepManagerConfig{
					"pnpm": {Enabled: &disabled},
				},
			},
		})
		if err != nil || len(specs) != 1 || specs[0].ID != "auto-uv" {
			t.Fatalf("expected only auto-uv when pnpm disabled, got %+v, %v", specs, err)
		}
	})
}

func TestDiscoverNodeModulesPathsExcludesSubprojectTargets(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"node_modules/pkg-a/node_modules/nested",
		"packages/app/node_modules/foo",
		"bb-box/node_modules/isolated",
		".git/objects",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	got, err := discoverNodeModulesPaths(root, []string{"bb-box"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"node_modules", "packages/app/node_modules"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverNodeModulesPaths = %v, want %v", got, want)
	}
}

func TestComputeDepCacheHashIncludesWorkdirImageAndSiblingFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "uv.lock"), []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname = 'a'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := depTargetSpec{ID: "auto-uv", Dir: ".", Lockfile: "uv.lock", Command: "uv sync --frozen", Paths: []string{".venv"}}

	h1, err := computeDepCacheHash(dir, spec, "/dev/repo-a", "sha256:1111")
	if err != nil {
		t.Fatal(err)
	}
	hWorkdir, err := computeDepCacheHash(dir, spec, "/dev/repo-b", "sha256:1111")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == hWorkdir {
		t.Fatal("cache hash must change when canonical container workdir changes (Python .venv shebangs)")
	}
	hImage, err := computeDepCacheHash(dir, spec, "/dev/repo-a", "sha256:2222")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == hImage {
		t.Fatal("cache hash must change when imageID changes")
	}

	if err := os.WriteFile(filepath.Join(dir, ".python-version"), []byte("3.14\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hPy, err := computeDepCacheHash(dir, spec, "/dev/repo-a", "sha256:1111")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == hPy {
		t.Fatal("cache hash must change when sibling .python-version changes")
	}
}

func TestHydrateDepsBuilderColdExactHitAndNoDeps(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support CoW; skipping CoW dependency caching test")
	}

	sourceRepo := filepath.Join(t.TempDir(), "poly-app")
	if err := os.MkdirAll(sourceRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	workTOML := `[deps.targets.box]
dir = "box"
`
	if err := os.WriteFile(filepath.Join(sourceRepo, "work.toml"), []byte(workTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
		State:     StateConfig{Root: stateRoot},
	}

	makeStagedRepo := func(name, npmLock, uvLock, boxPnpmLock string) string {
		wt := filepath.Join(stateRoot, "proj", name, ".stage", "poly-app")
		if err := os.MkdirAll(filepath.Join(wt, "box"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "package-lock.json"), []byte(npmLock), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "uv.lock"), []byte(uvLock), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "box", "pnpm-lock.yaml"), []byte(boxPnpmLock), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "work.toml"), []byte(workTOML), 0o600); err != nil {
			t.Fatal(err)
		}
		return wt
	}

	session := sessionRecord{
		ContainerName:        "work-s1",
		ContainerProjectPath: "/dev/ws",
		WorkspaceMode:        workspaceModeWorkspace,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
	}

	// 1. Cold miss builds all 3 targets inside credential-free throwaway builder containers
	//    in deterministic order: auto-npm, auto-uv, target-box.
	wt1 := makeStagedRepo("s1", `{"v":1}`, "uv=1", "pnpm=1")
	rt1 := &depsFakeRuntime{
		ephemeralHandler: func(spec containerEphemeralSpec) error {
			// Verify credential-free builder: zero SSH / host-home mounts, only repo + cache.
			var repoHostDir string
			for _, m := range spec.Mounts {
				if strings.Contains(m.Target, "ssh") || strings.Contains(m.Target, ".pi") || strings.Contains(m.Target, ".claude") || strings.Contains(m.Target, ".codex") {
					t.Fatalf("builder container must be credential-free, unexpected mount: %+v", m)
				}
				if m.Target == "/dev/ws/poly-app" {
					repoHostDir = m.Source
				}
			}
			if repoHostDir == "" {
				t.Fatalf("builder missing canonical repo mount /dev/ws/poly-app: %+v", spec.Mounts)
			}
			switch spec.Workdir {
			case "/dev/ws/poly-app":
				if strings.Contains(spec.Command[2], "npm ci") {
					if err := os.MkdirAll(filepath.Join(repoHostDir, "node_modules", "root-pkg"), 0o750); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(repoHostDir, "node_modules", "root-pkg", "v.txt"), []byte("npm-v1"), 0o600)
				}
				if err := os.MkdirAll(filepath.Join(repoHostDir, ".venv", "bin"), 0o750); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(repoHostDir, ".venv", "bin", "py"), []byte("uv-v1"), 0o600)
			case "/dev/ws/poly-app/box":
				if err := os.MkdirAll(filepath.Join(repoHostDir, "box", "node_modules", "box-pkg"), 0o750); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(repoHostDir, "box", "node_modules", "box-pkg", "v.txt"), []byte("box-v1"), 0o600)
			}
			return nil
		},
	}
	var errOut bytes.Buffer
	app := &App{out: io.Discard, errOut: &errOut, stdin: strings.NewReader("")}
	repo1 := attachedRepo{Name: "poly-app", SourcePath: sourceRepo, WorktreePath: wt1}
	if err := app.hydrateRepoDepsInStage(context.Background(), cfg, nil, rt1, session, wt1, repo1, false); err != nil {
		t.Fatalf("cold miss failed: %v", err)
	}
	if len(rt1.ephemeralCalls) != 3 {
		t.Fatalf("expected 3 ephemeral builder calls, got %d: %+v", len(rt1.ephemeralCalls), rt1.ephemeralCalls)
	}
	if rt1.ephemeralCalls[0].Workdir != "/dev/ws/poly-app" || !strings.Contains(rt1.ephemeralCalls[0].Command[2], "npm ci") {
		t.Fatalf("builder[0] = %+v", rt1.ephemeralCalls[0])
	}
	if rt1.ephemeralCalls[1].Workdir != "/dev/ws/poly-app" || !strings.Contains(rt1.ephemeralCalls[1].Command[2], "uv sync") {
		t.Fatalf("builder[1] = %+v", rt1.ephemeralCalls[1])
	}
	if rt1.ephemeralCalls[2].Workdir != "/dev/ws/poly-app/box" || !strings.Contains(rt1.ephemeralCalls[2].Command[2], "pnpm install") {
		t.Fatalf("builder[2] = %+v", rt1.ephemeralCalls[2])
	}

	// Age cached entry mtime so we can verify exact hit touches mtime!
	linuxPlatform := targetLinuxPlatformForArch(runtime.GOARCH)
	uvTargetDir := depsTargetCacheDir(stateRoot, linuxPlatform, sourceRepo, "auto-uv")
	entries, err := os.ReadDir(uvTargetDir)
	if err != nil {
		t.Fatal(err)
	}
	var uvEntryPath string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			uvEntryPath = filepath.Join(uvTargetDir, e.Name())
			break
		}
	}
	oldTime := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(uvEntryPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 2. Exact hit on second session: 0 builder calls, all 3 target trees CoW-cloned, mtime touched!
	wt2 := makeStagedRepo("s2", `{"v":1}`, "uv=1", "pnpm=1")
	rt2 := &depsFakeRuntime{}
	repo2 := attachedRepo{Name: "poly-app", SourcePath: sourceRepo, WorktreePath: wt2}
	if err := app.hydrateRepoDepsInStage(context.Background(), cfg, nil, rt2, session, wt2, repo2, false); err != nil {
		t.Fatalf("exact hit failed: %v", err)
	}
	if len(rt2.ephemeralCalls) != 0 {
		t.Fatalf("expected 0 builder calls on exact hit, got %d", len(rt2.ephemeralCalls))
	}
	for rel, want := range map[string]string{
		"node_modules/root-pkg/v.txt":    "npm-v1",
		".venv/bin/py":                   "uv-v1",
		"box/node_modules/box-pkg/v.txt": "box-v1",
	} {
		data, rErr := os.ReadFile(filepath.Clean(filepath.Join(wt2, filepath.FromSlash(rel))))
		if rErr != nil || string(data) != want {
			t.Fatalf("exact hit %s = %q (%v), want %q", rel, string(data), rErr, want)
		}
	}
	infoAfterHit, err := os.Stat(uvEntryPath)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(infoAfterHit.ModTime()) > time.Minute {
		t.Fatalf("expected exact hit to touch mtime, got %v", infoAfterHit.ModTime())
	}

	// 3. Lockfile change triggers fresh builder run (no near-hit mutation).
	wt3 := makeStagedRepo("s3", `{"v":2}`, "uv=1", "pnpm=2")
	rt3 := &depsFakeRuntime{
		ephemeralHandler: func(spec containerEphemeralSpec) error {
			var repoHostDir string
			for _, m := range spec.Mounts {
				if m.Target == "/dev/ws/poly-app" {
					repoHostDir = m.Source
				}
			}
			if spec.Workdir == "/dev/ws/poly-app" && strings.Contains(spec.Command[2], "npm ci") {
				if err := os.MkdirAll(filepath.Join(repoHostDir, "node_modules", "root-pkg"), 0o750); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(repoHostDir, "node_modules", "root-pkg", "v.txt"), []byte("npm-v2"), 0o600)
			}
			if spec.Workdir == "/dev/ws/poly-app/box" {
				if err := os.MkdirAll(filepath.Join(repoHostDir, "box", "node_modules", "box-pkg"), 0o750); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(repoHostDir, "box", "node_modules", "box-pkg", "v.txt"), []byte("box-v2"), 0o600)
			}
			return nil
		},
	}
	repo3 := attachedRepo{Name: "poly-app", SourcePath: sourceRepo, WorktreePath: wt3}
	if err := app.hydrateRepoDepsInStage(context.Background(), cfg, nil, rt3, session, wt3, repo3, false); err != nil {
		t.Fatalf("changed lockfile build failed: %v", err)
	}
	if len(rt3.ephemeralCalls) != 2 {
		t.Fatalf("expected 2 builder calls (auto-npm + target-box, exact hit on auto-uv), got %d", len(rt3.ephemeralCalls))
	}

	// 4. --no-deps skips caching completely.
	wt4 := makeStagedRepo("s4", `{"v":1}`, "uv=1", "pnpm=1")
	rt4 := &depsFakeRuntime{}
	repo4 := attachedRepo{Name: "poly-app", SourcePath: sourceRepo, WorktreePath: wt4}
	if err := app.hydrateRepoDepsInStage(context.Background(), cfg, nil, rt4, session, wt4, repo4, true); err != nil {
		t.Fatalf("--no-deps failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wt4, ".venv")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no .venv when --no-deps is set, err=%v", statErr)
	}
}

func TestPruneAllDepsTTLKeepLatestAndAllDeps(t *testing.T) {
	stateRoot := t.TempDir()
	targetDir := filepath.Join(stateRoot, "deps", "linux-arm64", "--repo--", "auto-pnpm")
	now := time.Now()
	entries := []struct {
		name string
		age  time.Duration
	}{
		{"hash-very-old", 30 * 24 * time.Hour},
		{"hash-older-recent", 20 * 24 * time.Hour},
		{"hash-newest-but-old", 15 * 24 * time.Hour}, // newest per target -> kept unless --all-deps!
		{"dead.tmp-12345", 2 * time.Hour},
	}
	for _, e := range entries {
		dir := filepath.Join(targetDir, e.name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-e.age)
		if err := os.Chtimes(dir, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// Dry-run with 14d TTL: would prune hash-very-old, hash-older-recent, dead.tmp-12345 (keeping newest!).
	wouldPrune := pruneAllDeps(stateRoot, 14*24*time.Hour, false, true)
	if len(wouldPrune) != 3 {
		t.Fatalf("dry-run expected 3 prunable entries, got %v", wouldPrune)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "hash-very-old")); err != nil {
		t.Fatalf("dry-run should not delete entries: %v", err)
	}

	// Execute with 14d TTL: keeps hash-newest-but-old!
	pruned := pruneAllDeps(stateRoot, 14*24*time.Hour, false, false)
	if len(pruned) != 3 {
		t.Fatalf("execute expected 3 pruned entries, got %v", pruned)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "hash-newest-but-old")); err != nil {
		t.Fatalf("newest entry per target must be retained without --all-deps: %v", err)
	}

	// Execute with --all-deps: deletes even the newest entry!
	prunedAll := pruneAllDeps(stateRoot, 14*24*time.Hour, true, false)
	if len(prunedAll) != 1 {
		t.Fatalf("--all-deps expected 1 remaining pruned entry, got %v", prunedAll)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "hash-newest-but-old")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected newest entry deleted with --all-deps, err=%v", err)
	}
}

func TestEmbeddedContainerfileReadOnlyMisePermissions(t *testing.T) {
	content := string(embeddedDefaultContainerfile)
	for _, want := range []string{
		"chmod 0644 /mise/config.toml",
		"chmod 0644 /mise/mise.lock",
		"chmod -R a+rX /mise/locks",
		"chmod -R a+rX /mise",
		"chmod -R a+rwX /cache /home/work",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("embedded debian13-mise.Containerfile missing %q", want)
		}
	}
	if strings.Contains(content, "a+rwX /mise") {
		t.Fatal("embedded Containerfile must not make /mise world-writable")
	}
}
