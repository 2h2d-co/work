package work

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestHostGitHardeningSpecialSubsectionsAndStaticOverrides(t *testing.T) {
	ctx := context.Background()

	// 1. Verify safeGitStaticOverrides includes core.askPass and core.gitProxy.
	staticKeys := make(map[string]string, len(safeGitStaticOverrides))
	for _, ov := range safeGitStaticOverrides {
		staticKeys[ov.Key] = ov.Value
	}
	if staticKeys["core.askPass"] != "false" {
		t.Fatalf("expected core.askPass=false in safeGitStaticOverrides, got %q", staticKeys["core.askPass"])
	}
	if staticKeys["core.gitProxy"] != "false" {
		t.Fatalf("expected core.gitProxy=false in safeGitStaticOverrides, got %q", staticKeys["core.gitProxy"])
	}

	// 2. Unit test NUL-separated key parsing preserves '=', '\n', and whitespace verbatim.
	rawNUL := "filter.evil=1.clean\x00filter.evil=1.required\x00filter.evil\nline.clean\x00filter. evil .smudge\x00diff.d=1.textconv\x00merge.m=1.driver\x00"
	parsedKeys := parseNullSeparatedGitConfigKeys(rawNUL)
	wantKeys := []string{
		"filter.evil=1.clean",
		"filter.evil=1.required",
		"filter.evil\nline.clean",
		"filter. evil .smudge",
		"diff.d=1.textconv",
		"merge.m=1.driver",
	}
	if !reflect.DeepEqual(parsedKeys, wantKeys) {
		t.Fatalf("parseNullSeparatedGitConfigKeys = %#v, want %#v", parsedKeys, wantKeys)
	}
	overrides := collectUnsafeGitConfigOverrides(parsedKeys)
	wantOverrides := []gitConfigOverride{
		{Key: "diff.d=1.textconv", Value: "false"},
		{Key: "filter. evil .smudge", Value: ""},
		{Key: "filter.evil\nline.clean", Value: ""},
		{Key: "filter.evil=1.clean", Value: ""},
		{Key: "filter.evil=1.required", Value: "false"},
		{Key: "merge.m=1.driver", Value: "false"},
	}
	if !reflect.DeepEqual(overrides, wantOverrides) {
		t.Fatalf("collectUnsafeGitConfigOverrides = %#v, want %#v", overrides, wantOverrides)
	}

	// 3. Live Git repo test: [filter "evil=1"] and [filter "evil\\nline"] neutralized
	// via GIT_CONFIG_COUNT during status and diff with zero canary creation.
	repo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil=1\n*.md filter=evil\\nline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "note.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "doc.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", ".gitattributes", "note.txt", "doc.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "add special filter attributes"); err != nil {
		t.Fatal(err)
	}

	canaryDir := t.TempDir()
	evilCfg := fmt.Sprintf(`
[filter "evil=1"]
	clean = touch %s && cat
	smudge = touch %s && cat
	required = true
[filter "evil\\nline"]
	clean = touch %s && cat
	smudge = touch %s && cat
	required = true
`,
		filepath.Join(canaryDir, "eq-clean"),
		filepath.Join(canaryDir, "eq-smudge"),
		filepath.Join(canaryDir, "nl-clean"),
		filepath.Join(canaryDir, "nl-smudge"),
	)
	appendToGitConfig(t, filepath.Join(repo, ".git", "config"), evilCfg)

	// Modify tracked files so both git status and git diff evaluate clean filters.
	if err := os.WriteFile(filepath.Join(repo, "note.txt"), []byte("world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "doc.md"), []byte("world\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	statusOut, statusErr, err := runGitCapture(ctx, repo, "status", "--porcelain=v1")
	if err != nil {
		t.Fatalf("runGitCapture(status) failed: %v (stderr=%q)", err, statusErr)
	}
	if !strings.Contains(statusOut, "note.txt") || !strings.Contains(statusOut, "doc.md") {
		t.Fatalf("unexpected status output: %q", statusOut)
	}
	assertEmptyCanaryDir(t, canaryDir, "special-subsection status")

	diffOut, diffErr, err := runGitCapture(ctx, repo, "diff")
	if err != nil {
		t.Fatalf("runGitCapture(diff) failed: %v (stderr=%q)", err, diffErr)
	}
	if !strings.Contains(diffOut, "+world") {
		t.Fatalf("unexpected diff output: %q", diffOut)
	}
	assertEmptyCanaryDir(t, canaryDir, "special-subsection diff")
}

func TestHostGitHardeningSubmoduleFiltersNeutralized(t *testing.T) {
	ctx := context.Background()

	// Create a submodule source repository with a filter attribute.
	subSrc := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "sub-src"))
	if err := os.WriteFile(filepath.Join(subSrc, ".gitattributes"), []byte("*.txt filter=subf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subSrc, "sub.txt"), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, subSrc, "add", ".gitattributes", "sub.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, subSrc, "commit", "-m", "add submodule file"); err != nil {
		t.Fatal(err)
	}

	// Create superproject and add the local submodule.
	superRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "super"))
	if _, stderr, err := runGitCapture(ctx, superRepo, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "sub"); err != nil {
		t.Fatalf("git submodule add failed: %v (stderr=%q)", err, stderr)
	}
	if _, err := runGit(ctx, superRepo, "commit", "-m", "add submodule"); err != nil {
		t.Fatal(err)
	}

	// Plant a malicious filter inside the submodule's config under .git/modules/sub/config.
	canaryDir := t.TempDir()
	subCfgPath := filepath.Join(superRepo, ".git", "modules", "sub", "config")
	subEvilCfg := fmt.Sprintf(`
[filter "subf"]
	clean = touch %s && cat
	smudge = touch %s && cat
	required = true
`,
		filepath.Join(canaryDir, "sub-clean"),
		filepath.Join(canaryDir, "sub-smudge"),
	)
	appendToGitConfig(t, subCfgPath, subEvilCfg)

	// Also plant a symlinked directory inside .git/modules to ensure symlink walking is skipped safely.
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "config"), []byte("[broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(superRepo, ".git", "modules", "symlinked-sub")); err != nil {
		t.Fatal(err)
	}

	// Dirty the submodule working tree so superproject status/diff inspects it.
	if err := os.WriteFile(filepath.Join(superRepo, "sub", "sub.txt"), []byte("after!\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	statusOut, statusErr, err := runGitCapture(ctx, superRepo, "status", "--porcelain=v1")
	if err != nil {
		t.Fatalf("superproject status failed: %v (stderr=%q)", err, statusErr)
	}
	if !strings.Contains(statusOut, "sub") {
		t.Fatalf("expected dirty submodule in status output, got %q", statusOut)
	}
	assertEmptyCanaryDir(t, canaryDir, "submodule status")

	if _, diffErr, err := runGitCapture(ctx, superRepo, "diff"); err != nil {
		t.Fatalf("superproject diff failed: %v (stderr=%q)", err, diffErr)
	}
	assertEmptyCanaryDir(t, canaryDir, "submodule diff")
}

func TestHostGitHardeningCorruptConfigFailsClosed(t *testing.T) {
	ctx := context.Background()

	// 1. Corrupt repository .git/config (including unclosed header or literal newline in subsection)
	// must fail closed before executing the requested git command.
	repo := initTestGitRepo(t)
	appendToGitConfig(t, filepath.Join(repo, ".git", "config"), "\n[filter \"evil\nline\"]\n\tclean = echo boom\n")

	if _, _, err := runGitCapture(ctx, repo, "status", "--porcelain=v1"); err == nil {
		t.Fatal("expected runGitCapture to fail closed on corrupt .git/config")
	}
	if _, err := runGitRaw(ctx, repo, "status", "--porcelain=v1", "-z"); err == nil {
		t.Fatal("expected runGitRaw to fail closed on corrupt .git/config")
	}

	// 2. Corrupt submodule config under .git/modules/<name>/config must also fail closed.
	repoWithSub := initTestGitRepo(t)
	badSubDir := filepath.Join(repoWithSub, ".git", "modules", "badsub")
	if err := os.MkdirAll(badSubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badSubDir, "config"), []byte("[broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runGitCapture(ctx, repoWithSub, "status", "--porcelain=v1"); err == nil {
		t.Fatal("expected runGitCapture to fail closed on corrupt submodule config")
	}

	// 3. Legitimate non-git directory (e.g. whole-workspace detection) still works cleanly.
	nonGitDir := t.TempDir()
	if _, ok, err := gitTopLevel(ctx, nonGitDir); err != nil || ok {
		t.Fatalf("gitTopLevel(nonGitDir) = (_, %v, %v), want (_, false, nil)", ok, err)
	}
}

func TestProjectConfigTrustGateAndSSHDownwardOnly(t *testing.T) {
	trueVal := true
	falseVal := false

	// 1. projectConfigRequiresTrust matrix.
	trustCases := []struct {
		name string
		cfg  ProjectConfig
		want bool
	}{
		{name: "empty", cfg: ProjectConfig{}, want: false},
		{name: "ssh false only", cfg: ProjectConfig{Container: ProjectContainerConfig{SSH: &falseVal}}, want: false},
		{name: "cpus and copy_ignored only", cfg: ProjectConfig{CopyIgnored: []string{".env.example"}, Container: ProjectContainerConfig{CPUs: 4, Memory: "8G"}}, want: false},
		{name: "image", cfg: ProjectConfig{Container: ProjectContainerConfig{Image: "evil/img:latest"}}, want: true},
		{name: "shell", cfg: ProjectConfig{Container: ProjectContainerConfig{Shell: "/bin/zsh"}}, want: true},
		{name: "runtime", cfg: ProjectConfig{Container: ProjectContainerConfig{Runtime: runtimeDocker}}, want: true},
		{name: "ssh true", cfg: ProjectConfig{Container: ProjectContainerConfig{SSH: &trueVal}}, want: true},
		{name: "containerfile", cfg: ProjectConfig{Container: ProjectContainerConfig{Containerfile: "Containerfile"}}, want: true},
		{name: "hooks", cfg: ProjectConfig{Hooks: ProjectHooksConfig{OnStart: []string{"echo hi"}}}, want: true},
	}
	for _, tc := range trustCases {
		if got := projectConfigRequiresTrust(tc.cfg); got != tc.want {
			t.Fatalf("projectConfigRequiresTrust(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 2. resolveEffectiveSSH must never allow work.toml to enable SSH when global ssh=false.
	trustedProfile, _ := builtinProfileBase(profileTrusted)
	reviewProfile, _ := builtinProfileBase(profileReview)
	explicitSSHProfile := resolvedProfile{Name: "custom", SSH: true, SSHExplicit: true}

	cfgSSHOff := &Config{Container: ContainerConfig{SSH: false}}
	cfgSSHOn := &Config{Container: ContainerConfig{SSH: true}}
	projSSHOn := ProjectConfig{Container: ProjectContainerConfig{SSH: &trueVal}}
	projSSHOff := ProjectConfig{Container: ProjectContainerConfig{SSH: &falseVal}}

	if resolveEffectiveSSH(cfgSSHOff, projSSHOn, trustedProfile) {
		t.Fatal("work.toml ssh=true must not enable SSH when global container.ssh=false")
	}
	if resolveEffectiveSSH(cfgSSHOff, ProjectConfig{}, trustedProfile) {
		t.Fatal("global container.ssh=false with unset work.toml must keep SSH disabled")
	}
	if resolveEffectiveSSH(cfgSSHOn, projSSHOff, trustedProfile) {
		t.Fatal("work.toml ssh=false must disable SSH when global container.ssh=true")
	}
	if !resolveEffectiveSSH(cfgSSHOn, ProjectConfig{}, trustedProfile) {
		t.Fatal("global container.ssh=true with unset work.toml must keep SSH enabled")
	}
	if resolveEffectiveSSH(cfgSSHOn, projSSHOn, reviewProfile) {
		t.Fatal("work.toml ssh=true must not override profile ssh=false")
	}
	if resolveEffectiveSSH(cfgSSHOff, projSSHOff, explicitSSHProfile) {
		t.Fatal("work.toml ssh=false must still disable SSH under explicit ssh=true profile")
	}

	// 3. End-to-end `work on` rejects untrusted work.toml setting container.image
	// BEFORE checking/building/starting any container, and after trusting, global
	// ssh=false still prevents work.toml ssh=true from enabling SSH.
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	workTOMLPath := filepath.Join(repo, "work.toml")

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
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

	// Disable global SSH in config.toml so we can verify work.toml ssh=true cannot re-enable it.
	cfgRoot, err := os.OpenRoot(filepath.Dir(configPath))
	if err != nil {
		t.Fatal(err)
	}
	cfgBytes, err := cfgRoot.ReadFile(filepath.Base(configPath))
	if err != nil {
		_ = cfgRoot.Close()
		t.Fatal(err)
	}
	updatedCfg := strings.Replace(string(cfgBytes), "ssh = true", "ssh = false", 1)
	if updatedCfg == string(cfgBytes) {
		_ = cfgRoot.Close()
		t.Fatalf("expected init config.toml to contain 'ssh = true':\n%s", string(cfgBytes))
	}
	if err := cfgRoot.WriteFile(filepath.Base(configPath), []byte(updatedCfg), 0o600); err != nil {
		_ = cfgRoot.Close()
		t.Fatal(err)
	}
	if err := cfgRoot.Close(); err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{
		"image":   "[container]\nimage = \"evil/attacker:latest\"\n",
		"shell":   "[container]\nshell = \"/tmp/evil-shell\"\n",
		"runtime": "[container]\nruntime = \"docker\"\n",
		"ssh":     "[container]\nssh = true\n",
	} {
		if err := os.WriteFile(workTOMLPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runCLI("on", "untrusted-"+name, "--workspace", repo, "--detach"); err == nil {
			t.Fatalf("expected untrusted work.toml (%s) to be rejected", name)
		} else if ExitCodeForError(err) != ExitPolicyRefused || !strings.Contains(err.Error(), "untrusted work.toml") {
			t.Fatalf("unexpected error for untrusted %s: code=%d err=%v", name, ExitCodeForError(err), err)
		}
		if len(fakeDocker.startedSpecs) != 0 {
			t.Fatalf("untrusted %s work.toml must not start a container", name)
		}
		if len(fakeDocker.builtOpts) != 0 {
			t.Fatalf("untrusted %s work.toml must not build an image", name)
		}
	}

	// Verify `work on --plan --json` reports trust_required=true, trusted=false for custom image.
	imageAndSSHTOML := "[container]\nimage = \"custom/dev:1.0\"\nssh = true\n"
	if err := os.WriteFile(workTOMLPath, []byte(imageAndSSHTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	planOut, err := runCLI("on", "plan-img", "--workspace", repo, "--plan", "--json")
	if err != nil {
		t.Fatalf("work on --plan failed: %v", err)
	}
	var plan onPlanOutput
	if err := json.Unmarshal([]byte(planOut), &plan); err != nil {
		t.Fatal(err)
	}
	if !plan.TrustRequired || plan.Trusted {
		t.Fatalf("expected trust_required=true trusted=false, got %+v", plan)
	}

	// Trust work.toml; work on now starts with custom image, while SSH remains disabled because global ssh=false.
	if _, err := runCLI("trust", repo); err != nil {
		t.Fatalf("work trust failed: %v", err)
	}
	if _, err := runCLI("on", "trusted-img", "--workspace", repo, "--detach"); err != nil {
		t.Fatalf("work on after trust failed: %v", err)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected 1 started container, got %d", len(fakeDocker.startedSpecs))
	}
	if fakeDocker.startedSpecs[0].Image != "custom/dev:1.0" {
		t.Fatalf("started image = %q, want custom/dev:1.0", fakeDocker.startedSpecs[0].Image)
	}
	if fakeDocker.startedSpecs[0].SSH {
		t.Fatal("expected SSH=false when global container.ssh=false even after trusting work.toml ssh=true")
	}
}

func TestSafeBuiltinDepHydrationDefaultsPnpmAndUvTrust(t *testing.T) {
	// 1. Unit check: resolveRepoDepTargetsForTrust defaults for pnpm and uv (root + subproject).
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "py-sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: 9.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "uv.lock"), []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "py-sub", "uv.lock"), []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pcfg := ProjectConfig{
		Deps: ProjectDepsConfig{
			Targets: map[string]DepTargetConfig{
				"pysub": {Dir: "py-sub"},
			},
		},
	}

	untrustedSpecs, err := resolveRepoDepTargetsForTrust(dir, pcfg, false)
	if err != nil {
		t.Fatal(err)
	}
	wantUntrusted := map[string]string{
		"auto-pnpm":    "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
		"auto-uv":      "uv sync --frozen --no-install-project --no-install-workspace --no-build",
		"target-pysub": "uv sync --frozen --no-install-project --no-install-workspace --no-build",
	}
	if len(untrustedSpecs) != len(wantUntrusted) {
		t.Fatalf("untrusted specs = %+v", untrustedSpecs)
	}
	for _, spec := range untrustedSpecs {
		if spec.Command != wantUntrusted[spec.ID] {
			t.Fatalf("untrusted %s command = %q, want %q", spec.ID, spec.Command, wantUntrusted[spec.ID])
		}
	}

	trustedSpecs, err := resolveRepoDepTargetsForTrust(dir, pcfg, true)
	if err != nil {
		t.Fatal(err)
	}
	wantTrusted := map[string]string{
		"auto-pnpm":    "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
		"auto-uv":      "uv sync --frozen --no-install-project --no-install-workspace",
		"target-pysub": "uv sync --frozen --no-install-project --no-install-workspace",
	}
	for _, spec := range trustedSpecs {
		if spec.Command != wantTrusted[spec.ID] {
			t.Fatalf("trusted %s command = %q, want %q", spec.ID, spec.Command, wantTrusted[spec.ID])
		}
	}

	// Verify untrusted and trusted uv commands produce distinct cache hashes.
	hUntrusted, err := computeDepCacheHash(dir, untrustedSpecs[1], "/dev/app", "sha256:img")
	if err != nil {
		t.Fatal(err)
	}
	hTrusted, err := computeDepCacheHash(dir, trustedSpecs[1], "/dev/app", "sha256:img")
	if err != nil {
		t.Fatal(err)
	}
	if hUntrusted == hTrusted {
		t.Fatalf("expected distinct cache hashes for untrusted vs trusted uv commands, both got %q", hUntrusted)
	}

	// 2. End-to-end CoW hydration: untrusted repo runs uv with --no-build,
	// repo trusted via `work trust` runs uv without --no-build, and repo under
	// global `[trust] paths` (even without work.toml) runs uv without --no-build.
	base := t.TempDir()
	stateRoot := filepath.Join(base, "state")
	if !supportsCoW(stateRoot) {
		t.Skip("filesystem does not support CoW; skipping end-to-end dep hydration trust test")
	}

	untrustedRepo := initTestGitRepoAt(t, filepath.Join(base, "untrusted-repo"))
	commitFileInRepo(t, untrustedRepo, "uv.lock", "version = 1\n", "add uv.lock")
	commitFileInRepo(t, untrustedRepo, "pnpm-lock.yaml", "lockfileVersion: '9.0'\n", "add pnpm-lock.yaml")

	workTrustedRepo := initTestGitRepoAt(t, filepath.Join(base, "work-trusted-repo"))
	commitFileInRepo(t, workTrustedRepo, "uv.lock", "version = 1\n", "add uv.lock")
	commitFileInRepo(t, workTrustedRepo, "work.toml", "[container]\ncpus = 2\n", "add work.toml")

	trustedRoot := filepath.Join(base, "trusted-org")
	pathTrustedRepo := initTestGitRepoAt(t, filepath.Join(trustedRoot, "path-trusted-repo"))
	commitFileInRepo(t, pathTrustedRepo, "uv.lock", "version = 1\n", "add uv.lock")

	configPath := filepath.Join(base, "cfg", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgContent := fmt.Sprintf(`[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"
ssh = true
read_only_root = true

[state]
root = %q

[trust]
paths = [%q]
`, filepath.ToSlash(stateRoot), filepath.ToSlash(trustedRoot))
	if err := os.WriteFile(configPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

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

	// Capture exec commands for each session creation.
	var currentWS string
	mockRT.startHandler = func(spec containerStartSpec) error {
		for _, m := range spec.Mounts {
			if strings.HasPrefix(m.Target, "/dev/") {
				currentWS = m.Source
				break
			}
		}
		return nil
	}
	mockRT.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		cmdStr := strings.Join(spec.Command, " ")
		if strings.Contains(cmdStr, "uv sync") && currentWS != "" {
			if err := os.MkdirAll(filepath.Join(currentWS, ".venv", "bin"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(currentWS, ".venv", "bin", "python"), []byte("ok"), 0o600)
		}
		if strings.Contains(cmdStr, "pnpm install") && currentWS != "" {
			if err := os.MkdirAll(filepath.Join(currentWS, "node_modules", "pkg"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(currentWS, "node_modules", "pkg", "index.js"), []byte("ok"), 0o600)
		}
		return nil
	}

	// (a) Untrusted repo: pnpm has --ignore-scripts --ignore-pnpmfile, uv has --no-build.
	if _, err := runCLI("on", "deps-untrusted", "--workspace", untrustedRepo, "--detach", "--json"); err != nil {
		t.Fatalf("work on untrustedRepo failed: %v", err)
	}
	wantUntrustedEvents := []string{
		"start",
		"exec:pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
		"exec:uv sync --frozen --no-install-project --no-install-workspace --no-build",
	}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, wantUntrustedEvents) {
		t.Fatalf("untrustedRepo events = %v, want %v", got, wantUntrustedEvents)
	}

	// Verify `work on --plan --json` sees an exact hit for the warmed untrusted repo.
	planOut, err := runCLI("on", "deps-untrusted-plan", "--workspace", untrustedRepo, "--plan", "--json")
	if err != nil {
		t.Fatalf("work on --plan untrustedRepo failed: %v", err)
	}
	var plan onPlanOutput
	if err := json.Unmarshal([]byte(planOut), &plan); err != nil {
		t.Fatal(err)
	}
	for _, item := range plan.DepsPlan {
		if item.Status != depPlanStatusHit {
			t.Fatalf("expected dep plan hit for untrustedRepo %s, got %+v", item.Target, plan.DepsPlan)
		}
	}

	// (b) Repo trusted via `work trust`: uv omits --no-build.
	if _, err := runCLI("trust", workTrustedRepo); err != nil {
		t.Fatalf("work trust workTrustedRepo failed: %v", err)
	}
	mockRT.resetEvents()
	if _, err := runCLI("on", "deps-work-trusted", "--workspace", workTrustedRepo, "--detach", "--json"); err != nil {
		t.Fatalf("work on workTrustedRepo failed: %v", err)
	}
	wantTrustedEvents := []string{
		"start",
		"exec:uv sync --frozen --no-install-project --no-install-workspace",
	}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, wantTrustedEvents) {
		t.Fatalf("workTrustedRepo events = %v, want %v", got, wantTrustedEvents)
	}

	// (c) Repo under global `[trust] paths` (no work.toml): uv omits --no-build.
	mockRT.resetEvents()
	if _, err := runCLI("on", "deps-path-trusted", "--workspace", pathTrustedRepo, "--detach", "--json"); err != nil {
		t.Fatalf("work on pathTrustedRepo failed: %v", err)
	}
	if got := mockRT.snapshotEvents(); !slices.Equal(got, wantTrustedEvents) {
		t.Fatalf("pathTrustedRepo events = %v, want %v", got, wantTrustedEvents)
	}

	// Verify `work on --plan --json` also sees an exact hit for pathTrustedRepo.
	planTrustedOut, err := runCLI("on", "deps-path-trusted-plan", "--workspace", pathTrustedRepo, "--plan", "--json")
	if err != nil {
		t.Fatalf("work on --plan pathTrustedRepo failed: %v", err)
	}
	var planTrusted onPlanOutput
	if err := json.Unmarshal([]byte(planTrustedOut), &planTrusted); err != nil {
		t.Fatal(err)
	}
	if len(planTrusted.DepsPlan) != 1 || planTrusted.DepsPlan[0].Status != depPlanStatusHit {
		t.Fatalf("expected dep plan hit for pathTrustedRepo, got %+v", planTrusted.DepsPlan)
	}
}

func appendToGitConfig(t *testing.T, cfgPath string, text string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Clean(cfgPath), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", cfgPath, err)
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		t.Fatalf("write %s: %v", cfgPath, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", cfgPath, err)
	}
}

func assertEmptyCanaryDir(t *testing.T, canaryDir string, step string) {
	t.Helper()
	entries, err := os.ReadDir(canaryDir)
	if err != nil {
		t.Fatalf("read canary dir after %s: %v", step, err)
	}
	if len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("host Git RCE triggered during %s: canaries=%v", step, names)
	}
}
