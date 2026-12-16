package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinalB1CopyIgnoredRequiresTrustAndBlocksDotWorkDotGitAndEnvCase(t *testing.T) {
	ctx := context.Background()

	// 1. Untrusted work.toml with copy_ignored on --base branch must exit 7 and copy nothing.
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, "config.toml")
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "secret-repo"))

	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("secrets/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", ".gitignore"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "ignore secrets"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "secrets", "api.key"), []byte("HOST-ONLY-SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "-b", "pr"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte("copy_ignored = [\"secrets/api.key\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "pr copy_ignored"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}

	fakeRT := newFakeRuntime()
	runCLI := func(args ...string) (string, int) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeRT}, nil)
		code := app.execute(append([]string{"--config", cfgPath}, args...))
		return errOut.String(), code
	}
	if errStr, code := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}
	errStr, code := runCLI("on", "review-copy", "--workspace", repo, "--base", "pr", "--profile", "restricted", "--no-deps", "--detach", "--json")
	if code != ExitPolicyRefused {
		t.Fatalf("expected untrusted copy_ignored to exit %d, got %d: %s", ExitPolicyRefused, code, errStr)
	}
	if !strings.Contains(errStr, ErrCodeUntrustedConfig) {
		t.Fatalf("expected %q in error JSON, got: %s", ErrCodeUntrustedConfig, errStr)
	}

	// 2. copyIgnoredFiles rejects .work, .WORK, .git, .GIT, internal symlinks into .git/.work,
	//    and skips case-insensitive .ENV / .ENV.local when copyEnv is false.
	src := t.TempDir()
	dst := t.TempDir()
	for _, dir := range []string{
		filepath.Join(src, ".work", "control.git"),
		filepath.Join(src, "api", ".git"),
		filepath.Join(src, ".WORK"),
		filepath.Join(src, ".GIT"),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for rel, content := range map[string]string{
		".work/control.git/config": "[core]\n\tbare = false\n",
		".WORK/secret.txt":         "nope\n",
		"api/.git/config":          "[remote \"origin\"]\n\turl = https://example.invalid/org/repo.git\n",
		".GIT/config":              "secret\n",
		".ENV":                     "TOP_SECRET=1\n",
		".ENV.LOCAL":               "LOCAL_SECRET=2\n",
	} {
		if err := os.WriteFile(filepath.Join(src, filepath.FromSlash(rel)), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("api/.git/config", filepath.Join(src, "leaked_git_cfg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".work/control.git/config", filepath.Join(src, "leaked_work_cfg")); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{
		".work/control.git/config",
		".WORK/secret.txt",
		".GIT/config",
		"leaked_git_cfg",
		"leaked_work_cfg",
	} {
		if err := copyIgnoredFiles(src, dst, false, []string{bad}); err == nil {
			t.Fatalf("copyIgnoredFiles must reject %q", bad)
		}
	}
	if err := copyIgnoredFiles(src, dst, false, []string{".ENV", ".ENV.LOCAL"}); err != nil {
		t.Fatalf("unexpected error skipping uppercase env files: %v", err)
	}
	for _, envName := range []string{".ENV", ".ENV.LOCAL"} {
		if _, err := os.Stat(filepath.Join(dst, envName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be skipped when copyEnv=false, stat err=%v", envName, err)
		}
	}

	// 3. initWorkspaceControlGitBaseline removes pre-existing .work/control.git and never runs filters.
	wsDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "host-filter-executed")
	if err := os.MkdirAll(filepath.Join(wsDir, ".work", "control.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".work", "control.git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	poisonCfg := "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[filter \"pwn\"]\n\tclean = touch " + marker + " && cat\n"
	if err := os.WriteFile(filepath.Join(wsDir, ".work", "control.git", "config"), []byte(poisonCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".gitattributes"), []byte("README.md filter=pwn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := initWorkspaceControlGitBaseline(ctx, wsDir, nil); err != nil {
		t.Fatalf("initWorkspaceControlGitBaseline failed: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("host git filter must never execute during initWorkspaceControlGitBaseline (stat err=%v)", err)
	}
	ctlCfg, err := os.ReadFile(filepath.Clean(filepath.Join(wsDir, ".work", "control.git", "config")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ctlCfg), "filter") || strings.Contains(string(ctlCfg), "worktree") {
		t.Fatalf("expected clean minimal control.git/config, got:\n%s", string(ctlCfg))
	}
}

func TestFinalB1DepBuilderUntrustedMiseIsolationPostBuildSymlinkAndHash(t *testing.T) {
	ctx := context.Background()

	// 1. computeDepCacheHash covers .mise.toml, .config/mise.toml, and trust boundary.
	hashDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hashDir, "package-lock.json"), []byte(`{"lockfileVersion":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	untrustedSpec := depTargetSpec{
		ID: "auto-npm", Manager: "npm", Dir: ".", Lockfile: "package-lock.json",
		Command: "npm ci --ignore-scripts", Trusted: false,
	}
	trustedSpec := untrustedSpec
	trustedSpec.Trusted = true

	hUntrusted, err := computeDepCacheHash(hashDir, untrustedSpec, "/dev/app", "img-1")
	if err != nil {
		t.Fatal(err)
	}
	hTrusted, err := computeDepCacheHash(hashDir, trustedSpec, "/dev/app", "img-1")
	if err != nil {
		t.Fatal(err)
	}
	if hUntrusted == hTrusted {
		t.Fatalf("trusted and untrusted dep cache hashes must differ, both=%s", hUntrusted)
	}
	if err := os.WriteFile(filepath.Join(hashDir, ".mise.toml"), []byte("[env]\nFOO = '1'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hDotMise, err := computeDepCacheHash(hashDir, trustedSpec, "/dev/app", "img-1")
	if err != nil {
		t.Fatal(err)
	}
	if hDotMise == hTrusted {
		t.Fatal(".mise.toml must affect dep cache hash")
	}
	if err := os.MkdirAll(filepath.Join(hashDir, ".config"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hashDir, ".config", "mise.toml"), []byte("[tools]\nnode = '22'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hConfigMise, err := computeDepCacheHash(hashDir, trustedSpec, "/dev/app", "img-1")
	if err != nil {
		t.Fatal(err)
	}
	if hConfigMise == hDotMise {
		t.Fatal(".config/mise.toml must affect dep cache hash")
	}

	// 2. Untrusted builder omits containerRepoPath from MISE_TRUSTED_CONFIG_PATHS,
	//    sets MISE_IGNORED_CONFIG_PATHS, isolates caches, AND rejects post-build symlink escape.
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	stagedRepo := filepath.Join(t.TempDir(), "staged-repo")
	if err := os.MkdirAll(filepath.Join(stagedRepo, "sub", "victim"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagedRepo, "sub", "victim", "package-lock.json"), []byte(`{"lockfileVersion":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hostVictim := filepath.Join(t.TempDir(), "host-outside", "victim")
	if err := os.MkdirAll(filepath.Join(hostVictim, "node_modules", "private-pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostVictim, "node_modules", "private-pkg", "secret.txt"), []byte("HOST_OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
		State:     StateConfig{Root: stateRoot},
	}
	profile, err := resolveProfile(cfg, profileTrusted)
	if err != nil {
		t.Fatal(err)
	}
	session := sessionRecord{
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        defaultContainerHome,
		WorkspaceMode:        workspaceModeWorktree,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		Profile:              profileTrusted,
	}
	repo := attachedRepo{Name: "demo", SourcePath: "/tmp/example-demo", WorktreePath: stagedRepo}
	spec := depTargetSpec{
		ID:       "target-victim",
		Manager:  "npm",
		Dir:      "sub/victim",
		Lockfile: "package-lock.json",
		Command:  "npm ci --ignore-scripts",
		Trusted:  false,
	}
	targetCacheDir := filepath.Join(stateRoot, "deps", "linux-arm64", "demo", "target-victim")

	var capturedSpec containerEphemeralSpec
	rt := &depsFakeRuntime{
		ephemeralHandler: func(s containerEphemeralSpec) error {
			capturedSpec = s
			// Simulate malicious builder replacing sub with symlink to host directory outside buildRepoPath.
			buildRepo := s.Mounts[0].Source
			if err := os.RemoveAll(filepath.Join(buildRepo, "sub")); err != nil {
				return err
			}
			return os.Symlink(filepath.Dir(hostVictim), filepath.Join(buildRepo, "sub"))
		},
	}

	app := &App{out: io.Discard, errOut: io.Discard}
	buildErr := app.buildDepTargetInEphemeralBuilder(ctx, cfg, rt, profile, stateRoot, session, stagedRepo, repo, spec, targetCacheDir, "deadbeef01234567", false)
	if buildErr == nil {
		t.Fatal("expected post-build intermediate symlink escape to fail")
	}
	if !strings.Contains(buildErr.Error(), "symlink") {
		t.Fatalf("expected symlink validation error, got: %v", buildErr)
	}
	if _, statErr := os.Stat(filepath.Join(targetCacheDir, "deadbeef01234567")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected nothing captured into dep cache on symlink escape, stat err=%v", statErr)
	}

	// Verify untrusted builder mise env and isolated cache mount.
	envMap := make(map[string]string, len(capturedSpec.Env))
	for _, kv := range capturedSpec.Env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}
	if strings.Contains(envMap["MISE_TRUSTED_CONFIG_PATHS"], "/dev/demo") {
		t.Fatalf("untrusted builder must not trust repo path in MISE_TRUSTED_CONFIG_PATHS: %q", envMap["MISE_TRUSTED_CONFIG_PATHS"])
	}
	if envMap["MISE_IGNORED_CONFIG_PATHS"] != "/dev/demo" {
		t.Fatalf("untrusted builder MISE_IGNORED_CONFIG_PATHS = %q, want /dev/demo", envMap["MISE_IGNORED_CONFIG_PATHS"])
	}
	foundIsolatedCache := false
	for _, m := range capturedSpec.Mounts {
		if m.Target == containerCacheMountPoint && strings.HasSuffix(m.Source, string(filepath.Separator)+"cache-isolated") {
			foundIsolatedCache = true
		}
	}
	if !foundIsolatedCache {
		t.Fatalf("expected untrusted builder to mount isolated cache dir, got mounts=%+v", capturedSpec.Mounts)
	}
}

func TestFinalB1PlanDepsReadsHistoricalGitRevision(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "hist-deps"))
	oldCommit, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Add uv.lock and nested subproject target only on newer commit (host HEAD).
	commitFileInRepo(t, repo, "uv.lock", "version = 1\n", "add uv.lock on main")
	commitFileInRepo(t, repo, "apps/web/package-lock.json", `{"lockfileVersion":3}`+"\n", "add nested npm lock")
	commitFileInRepo(t, repo, "work.toml", "[deps.targets.web]\ndir = \"apps/web\"\n", "add nested target")
	mainCommit, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
		State:     StateConfig{Root: stateRoot},
	}
	prof, err := resolveProfile(cfg, profileTrusted)
	if err != nil {
		t.Fatal(err)
	}

	oldPlan, err := planDepsForRepos(ctx, cfg, nil, stateRoot, prof, "img-1", []plannedDepRepo{{
		Name:             "hist-deps",
		SourcePath:       repo,
		ContainerWorkdir: "/dev/hist-deps",
		BaseCommit:       oldCommit,
	}}, false)
	if err != nil {
		t.Fatalf("planDepsForRepos(oldCommit) failed: %v", err)
	}
	if len(oldPlan) != 0 {
		t.Fatalf("expected 0 dep targets at historical commit without lockfiles, got %+v", oldPlan)
	}

	mainPlan, err := planDepsForRepos(ctx, cfg, nil, stateRoot, prof, "img-1", []plannedDepRepo{{
		Name:             "hist-deps",
		SourcePath:       repo,
		ContainerWorkdir: "/dev/hist-deps",
		BaseCommit:       mainCommit,
	}}, false)
	if err != nil {
		t.Fatalf("planDepsForRepos(mainCommit) failed: %v", err)
	}
	if len(mainPlan) != 2 || mainPlan[0].Target != "auto-uv" || mainPlan[1].Target != "target-web" {
		t.Fatalf("expected [auto-uv, target-web] at mainCommit, got %+v", mainPlan)
	}
}

func TestFinalB1ForkAndOnAttachTrustRevisionExitCodeAndIndexLock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	orgDir := filepath.Join(tmp, "trusted-org")
	repoDir := initTestGitRepoAt(t, filepath.Join(orgDir, "app"))
	commitFileInRepo(t, repoDir, "work.toml", "[container]\ncpus = 1\n", "commit1 cpus=1")
	c1, err := gitResolveCommit(ctx, repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(tmp, "state")
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.Mkdir(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	cfgBody := "[container]\nruntime = \"docker\"\nbase_image = \"work-base:debian13-mise\"\nshell = \"/bin/bash\"\nssh = true\nread_only_root = true\n[state]\nroot = \"" + stateRoot + "\"\n[trust]\npaths = [\"" + orgDir + "\"]\n"
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeRT := newFakeRuntime()
	runCLI := func(args ...string) (string, int) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeRT}, nil)
		code := app.execute(append([]string{"--config", cfgPath}, args...))
		return errOut.String(), code
	}

	// Create s1 at c1 (cpus = 1).
	if errStr, code := runCLI("on", "s1", "--workspace", repoDir, "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("work on s1 failed (%d): %s", code, errStr)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := store.resolveSession(ctx, "s1")
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	if s1.BaseCommit != c1 {
		t.Fatalf("s1.BaseCommit = %q, want %q", s1.BaseCommit, c1)
	}

	// 1. Carbon P0-3 + Daybreak P1-4 + Astra I:
	//    - Container injects hostile work.toml into s1/workspace/work.toml.
	//    - Host main advances to c2 with cpus=2 and failing on_create/on_start hooks.
	//    - Forking s1 MUST use c1 (cpus=1), ignore host HEAD c2, and NEVER execute container-injected hooks.
	if err := os.WriteFile(filepath.Join(s1.RepoPath, "work.toml"), []byte("[hooks]\non_attach = [\"CONTAINER_INJECTED_HOOK_RAN\"]\non_start = [\"CONTAINER_INJECTED_START_RAN\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, repoDir, "work.toml", "[container]\ncpus = 2\n[hooks]\non_create = [\"HOST_HEAD_CREATE_RAN\"]\non_start = [\"HOST_HEAD_START_RAN\"]\n", "commit2 cpus=2 hooks")

	// Also verify loadAttachedRepoProjectConfigWithRaw ignores container-writable WorktreePath.
	loadedCfg, _, found, err := loadAttachedRepoProjectConfigWithRaw(ctx, attachedRepo{
		Name:         "app",
		SourcePath:   repoDir,
		WorktreePath: s1.RepoPath,
		BaseCommit:   c1,
	})
	if err != nil || !found {
		t.Fatalf("loadAttachedRepoProjectConfigWithRaw err=%v found=%v", err, found)
	}
	if len(loadedCfg.effectiveOnAttachHooks()) != 0 || loadedCfg.Container.CPUs != 1 {
		t.Fatalf("loadAttachedRepoProjectConfigWithRaw read wrong work.toml: %+v", loadedCfg)
	}

	fakeRT.execSpecs = nil
	if errStr, code := runCLI("fork", "s1", "s2", "--detach"); code != ExitSuccess {
		t.Fatalf("work fork s1 s2 failed (%d): %s", code, errStr)
	}
	for _, spec := range fakeRT.execSpecs {
		joined := strings.Join(spec.Command, " ")
		if strings.Contains(joined, "CONTAINER_INJECTED") || strings.Contains(joined, "HOST_HEAD_") {
			t.Fatalf("work fork executed unexpected hook: %+v", spec.Command)
		}
	}
	childStartSpec := fakeRT.startedSpecs[len(fakeRT.startedSpecs)-1]
	if childStartSpec.CPUs != 1 {
		t.Fatalf("forked container CPUs = %d, want 1 (from source session BaseCommit)", childStartSpec.CPUs)
	}

	// 2. Astra F (fork half): Active .git/index.lock refuses fork with ExitConflict (4),
	//    while legitimate rebase-merge and split-index state are preserved without refusal.
	indexLockPath := filepath.Join(s1.RepoPath, ".git", "index.lock")
	if err := os.WriteFile(indexLockPath, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}
	errStr, code := runCLI("fork", "s1", "s-locked", "--detach", "--json")
	if code != ExitConflict {
		t.Fatalf("expected fork with active .git/index.lock to fail with exit %d, got %d: %s", ExitConflict, code, errStr)
	}
	if err := os.Remove(indexLockPath); err != nil {
		t.Fatal(err)
	}
	// Legitimate rebase-merge & split-index should still fork cleanly.
	if err := os.MkdirAll(filepath.Join(s1.RepoPath, ".git", "rebase-merge"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s1.RepoPath, ".git", "sharedindex.deadbeef"), []byte("split"), 0o600); err != nil {
		t.Fatal(err)
	}
	if errStr, code := runCLI("fork", "s1", "s-rebase", "--detach"); code != ExitSuccess {
		t.Fatalf("expected fork with rebase-merge + split-index to succeed, got %d: %s", code, errStr)
	}

	// 3. Astra J: Failing on_start hook in fork returns ExitPrepFailed (6) / prep_failed, not raw 42.
	failRepo := initTestGitRepoAt(t, filepath.Join(orgDir, "fail-hook"))
	commitFileInRepo(t, failRepo, "work.toml", "[hooks]\non_start = [\"exit 42\"]\n", "failing on_start")
	// Allow initial `on` to succeed, then inject exit 42 for the fork's on_start hook.
	if errStr, code := runCLI("on", "fsrc", "--workspace", failRepo, "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("work on fsrc failed (%d): %s", code, errStr)
	}
	fakeRT.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 42, Err: errors.New("exit status 42")}
	}
	errStr, code = runCLI("fork", "fsrc", "fchild", "--detach", "--json")
	fakeRT.execHandler = nil
	if code != ExitPrepFailed {
		t.Fatalf("expected fork hook failure to exit %d, got %d: %s", ExitPrepFailed, code, errStr)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal([]byte(errStr), &env); err != nil {
		t.Fatalf("decode fork error JSON %q: %v", errStr, err)
	}
	if env.Error.Code != ErrCodePrepFailed || env.Error.ExitCode != ExitPrepFailed {
		t.Fatalf("expected prep_failed/6 envelope, got %+v", env)
	}
}

func TestFinalB1LiveAttachNoFollowBlocksIntermediateSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	sessionDir := t.TempDir()
	wsDir := filepath.Join(sessionDir, "workspace")
	manifestDir := filepath.Join(sessionDir, "manifest")
	if err := os.MkdirAll(filepath.Join(wsDir, "apps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srcRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "web"))

	_, err := materializeRepoOffline(ctx, stageRepoOptions{
		SessionDir:    sessionDir,
		WorkspaceRoot: wsDir,
		RelRepo:       "apps/web",
		RepoName:      "apps/web",
		SourceRepo:    srcRepo,
		Branch:        "work/test-attach",
		HydrateDeps: func(_ context.Context, _ string, _ attachedRepo) error {
			// Simulate running container swapping workspace/apps -> ../manifest during HydrateDeps.
			if rmErr := os.RemoveAll(filepath.Join(wsDir, "apps")); rmErr != nil {
				return rmErr
			}
			return os.Symlink("../manifest", filepath.Join(wsDir, "apps"))
		},
	})
	if err == nil {
		t.Fatal("expected materializeRepoOffline to refuse intermediate symlink workspace/apps -> ../manifest")
	}
	if _, statErr := os.Stat(filepath.Join(manifestDir, "web")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("staged repo must never be published into host-private manifest dir, stat err=%v", statErr)
	}
}

func TestFinalB1TrustedAgentOverlayFailClosedContainerfileTagAndBareRepo(t *testing.T) {
	ctx := context.Background()

	// 1. Carbon P1-3: Dangling or valid symlink on protected :ro overlay fails closed to isolated copy mode.
	for _, tc := range []struct {
		name     string
		setupFn  func(t *testing.T, hostHome string)
		toolPath string
	}{
		{
			name: "codex dangling symlink hooks.json",
			setupFn: func(t *testing.T, hostHome string) {
				codexDir := filepath.Join(hostHome, ".codex")
				if err := os.MkdirAll(codexDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"ok"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(hostHome, "missing", "hooks.json"), filepath.Join(codexDir, "hooks.json")); err != nil {
					t.Fatal(err)
				}
			},
			toolPath: "/home/work/.codex",
		},
		{
			name: "codex valid symlink config.toml",
			setupFn: func(t *testing.T, hostHome string) {
				codexDir := filepath.Join(hostHome, ".codex")
				dotsDir := filepath.Join(hostHome, "dots")
				if err := os.MkdirAll(codexDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(dotsDir, 0o700); err != nil {
					t.Fatal(err)
				}
				realCfg := filepath.Join(dotsDir, "config.toml")
				if err := os.WriteFile(realCfg, []byte("model = \"x\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(realCfg, filepath.Join(codexDir, "config.toml")); err != nil {
					t.Fatal(err)
				}
			},
			toolPath: "/home/work/.codex",
		},
		{
			name: "agy dangling symlink statusline.sh",
			setupFn: func(t *testing.T, hostHome string) {
				agyDir := filepath.Join(hostHome, ".gemini", "antigravity-cli")
				if err := os.MkdirAll(agyDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(hostHome, "missing", "statusline.sh"), filepath.Join(agyDir, "statusline.sh")); err != nil {
					t.Fatal(err)
				}
			},
			toolPath: "/home/work/.gemini/antigravity-cli",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostHome := t.TempDir()
			sessionHome := t.TempDir()
			tc.setupFn(t, hostHome)

			mounts, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", hostHome, nil, false)
			if err != nil {
				t.Fatalf("prepareSessionHomeAndMounts failed: %v", err)
			}
			for _, m := range mounts {
				if m.Target == tc.toolPath && !m.ReadOnly {
					t.Fatalf("expected %s NOT to be mounted RW when overlay entry is symlinked; mounts=%+v", tc.toolPath, mounts)
				}
			}
		})
	}

	// 2. Carbon P2-1: container.containerfile without container.image derives project-scoped tag.
	tmp := t.TempDir()
	cfRepo := initTestGitRepoAt(t, filepath.Join(tmp, "My Custom Repo"))
	if err := os.WriteFile(filepath.Join(cfRepo, "Containerfile"), []byte("FROM debian:13-slim\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, cfRepo, "work.toml", "[container]\ncontainerfile = \"Containerfile\"\n", "add Containerfile work.toml")
	pcfg, _, found, err := loadProjectConfigWithRaw(cfRepo)
	if err != nil || !found {
		t.Fatalf("loadProjectConfigWithRaw err=%v found=%v", err, found)
	}
	baseCfg := &Config{Container: ContainerConfig{Runtime: runtimeDocker, BaseImage: defaultBuiltImage, Shell: "/bin/bash"}}
	_, derivedImage, _, _, _ := resolveEffectiveContainerSettings(baseCfg, pcfg, "")
	if derivedImage == defaultBuiltImage {
		t.Fatalf("derived image tag must not collide with %s", defaultBuiltImage)
	}
	if !strings.HasPrefix(derivedImage, "work-project:my-custom-repo-") {
		t.Fatalf("unexpected derived image tag %q", derivedImage)
	}
	_, derivedAgain, _, _, _ := resolveEffectiveContainerSettings(baseCfg, pcfg, "")
	if derivedImage != derivedAgain {
		t.Fatalf("derived image tag must be deterministic: %q != %q", derivedImage, derivedAgain)
	}

	// 3. Carbon P2-2: detectWorkspaceTarget rejects bare repositories and .git subdirectories with ExitUsage (2).
	bareDir := filepath.Join(t.TempDir(), "proj.git")
	if _, err := runGit(ctx, filepath.Dir(bareDir), "init", "--bare", bareDir); err != nil {
		t.Fatal(err)
	}
	if _, err := detectWorkspaceTarget(ctx, bareDir, false); ExitCodeForError(err) != ExitUsage {
		t.Fatalf("expected bare repo to fail with ExitUsage (2), got err=%v (exit %d)", err, ExitCodeForError(err))
	}
	normalRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "normal-repo"))
	for _, gitSub := range []string{filepath.Join(normalRepo, ".git"), filepath.Join(normalRepo, ".git", "objects")} {
		if _, err := detectWorkspaceTarget(ctx, gitSub, false); ExitCodeForError(err) != ExitUsage {
			t.Fatalf("expected %s to fail with ExitUsage (2), got err=%v (exit %d)", gitSub, err, ExitCodeForError(err))
		}
	}
}
