package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestPass1AllowlistedPrivateGitConfigBlocksIncludesFiltersHooksAndExtURLs(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-repo"))

	marker := filepath.Join(t.TempDir(), "pwn-marker")
	incCfg := filepath.Join(t.TempDir(), "evil-include.cfg")
	incBody := `[filter "incfilter"]
	smudge = sh -c 'echo pwn > "` + marker + `"; cat'
	clean = cat
[hook "inchook"]
	event = post-checkout
	event = reference-transaction
	command = sh -c 'echo pwn > "` + marker + `"'
	enabled = true
`
	if err := os.WriteFile(incCfg, []byte(incBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write a tracked file with filter attr so smudge would fire on checkout if config leaked.
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=incfilter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", ".gitattributes"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "add gitattributes"); err != nil {
		t.Fatal(err)
	}

	extraCfg := `
[include]
	path = ` + incCfg + `
[includeIf "gitdir:/"]
	path = ` + incCfg + `
[core]
	fsmonitor = sh -c 'echo pwn > "` + marker + `"'
	sshCommand = sh -c 'echo pwn > "` + marker + `"'
	hooksPath = /tmp/evil-hooks
	pager = sh -c 'echo pwn > "` + marker + `"'
[filter "localfilter"]
	smudge = sh -c 'echo pwn > "` + marker + `"'
[diff "evildiff"]
	textconv = sh -c 'echo pwn > "` + marker + `"'
[merge "evilmerge"]
	driver = sh -c 'echo pwn > "` + marker + `"'
[hook "localhook"]
	event = reference-transaction
	command = sh -c 'echo pwn > "` + marker + `"'
	enabled = true
[remote "origin"]
	url = https://example.com/org/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "evil"]
	url = ext::sh -c echo% pwn
	fetch = +refs/heads/*:refs/remotes/evil/*
[branch "main"]
	remote = origin
	merge = refs/heads/main
`
	srcGitRoot, err := os.OpenRoot(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcGitRoot.Close() }()
	existingCfg, err := readRegularFileInRoot(srcGitRoot, "config")
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWritePrivateFileInRoot(srcGitRoot, "config", append(existingCfg, []byte(extraCfg)...)); err != nil {
		t.Fatal(err)
	}

	// Verify host gitHookDisableConfigEntries detects both local and included Git 2.52+ [hook "<name>"] entries.
	disableEntries, err := gitHookDisableConfigEntries(ctx, repo)
	if err != nil {
		t.Fatalf("gitHookDisableConfigEntries failed: %v", err)
	}
	gotDisable := make(map[string]string, len(disableEntries))
	for _, kv := range disableEntries {
		gotDisable[kv.Key] = kv.Value
	}
	for k, wantVal := range map[string]string{
		"hook.localhook.command": "",
		"hook.localhook.event":   "",
		"hook.localhook.enabled": "false",
		"hook.inchook.command":   "",
		"hook.inchook.event":     "",
		"hook.inchook.enabled":   "false",
	} {
		if got, ok := gotDisable[k]; !ok || got != wantVal {
			t.Fatalf("gitHookDisableConfigEntries[%q] = (%q, %v), want (%q, true); all=%+v", k, got, ok, wantVal, disableEntries)
		}
	}

	destRepo := filepath.Join(t.TempDir(), "private-repo")
	if _, err := createPrivateGitRepo(ctx, "host-repo", repo, destRepo, "work/test-branch", "HEAD"); err != nil {
		t.Fatalf("createPrivateGitRepo failed: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unsafe filter/hook executed during private checkout! marker stat err=%v", err)
	}

	privGitRoot, err := os.OpenRoot(filepath.Join(destRepo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = privGitRoot.Close() }()
	privCfgBytes, err := readRegularFileInRoot(privGitRoot, "config")
	if err != nil {
		t.Fatal(err)
	}
	privCfg := string(privCfgBytes)
	for _, forbidden := range []string{
		"include",
		"filter",
		"evildiff",
		"evilmerge",
		"localhook",
		"inchook",
		"fsmonitor",
		"sshCommand",
		"hooksPath",
		"pager",
		"ext::",
		`[remote "evil"]`,
	} {
		if strings.Contains(privCfg, forbidden) {
			t.Fatalf("private .git/config must not contain %q, got:\n%s", forbidden, privCfg)
		}
	}
	for _, required := range []string{
		"bare = false",
		"logallrefupdates = true",
		`[remote "origin"]`,
		"url = https://example.com/org/repo.git",
		"fetch = +refs/heads/*:refs/remotes/origin/*",
		`[branch "main"]`,
		"remote = origin",
		"merge = refs/heads/main",
	} {
		if !strings.Contains(privCfg, required) {
			t.Fatalf("private .git/config missing allowlisted entry %q, got:\n%s", required, privCfg)
		}
	}
}

func TestPass1CopyIgnoredOsRootContainmentCopyEnvGlobAndChildRepoCopyIgnored(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("host-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Populate source .env* files (including .env.staging beyond old 4-file list) + symlinked .env.evil.
	for name, body := range map[string]string{
		".env":                  "BASE=1\n",
		".env.staging":          "STAGE=1\n",
		".env.production.local": "PROD=1\n",
		"sub/local.conf":        "CONF=1\n",
	} {
		p := filepath.Join(srcRoot, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideSecret, filepath.Join(srcRoot, ".env.evil")); err != nil {
		t.Fatal(err)
	}

	// 1. CopyEnv discovers all regular non-symlink .env / .env.* files and skips .env.evil.
	dstClean := t.TempDir()
	if err := copyIgnoredFiles(srcRoot, dstClean, true, []string{"sub/local.conf"}); err != nil {
		t.Fatalf("copyIgnoredFiles failed: %v", err)
	}
	for _, want := range []string{".env", ".env.staging", ".env.production.local", "sub/local.conf"} {
		if _, err := os.Stat(filepath.Join(dstClean, filepath.FromSlash(want))); err != nil {
			t.Fatalf("expected copied file %s: %v", want, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dstClean, ".env.evil")); !os.IsNotExist(err) {
		t.Fatalf("symlinked .env.evil must not be copied, err=%v", err)
	}

	// 2. Destination symlink directory component is rejected via *os.Root.
	dstSymDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(dstSymDir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := copyIgnoredFiles(srcRoot, dstSymDir, false, []string{"sub/local.conf"}); err == nil {
		t.Fatal("expected copyIgnoredFiles to reject symlink directory component in destination")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "local.conf")); !os.IsNotExist(err) {
		t.Fatal("copyIgnoredFiles wrote through symlink directory to outside dir!")
	}

	// 3. Destination symlink leaf file is rejected via *os.Root.
	dstSymLeaf := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dstSymLeaf, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	outsideTarget := filepath.Join(outsideDir, "untouched.conf")
	if err := os.WriteFile(outsideTarget, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(dstSymLeaf, "sub", "local.conf")); err != nil {
		t.Fatal(err)
	}
	if err := copyIgnoredFiles(srcRoot, dstSymLeaf, false, []string{"sub/local.conf"}); err == nil {
		t.Fatal("expected copyIgnoredFiles to reject symlink leaf file in destination")
	}
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outsideRoot.Close() }()
	gotOutside, err := readRegularFileInRoot(outsideRoot, "untouched.conf")
	if err != nil {
		t.Fatal(err)
	}
	if string(gotOutside) != "original\n" {
		t.Fatalf("outside target modified through symlink: %q", string(gotOutside))
	}

	// 4. Child repo work.toml copy_ignored works in whole-workspace mode (both `on` and `attach`).
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "multi-ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	apiRepo := initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	webRepo := initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))
	for _, pair := range []struct {
		repo string
		file string
	}{
		{apiRepo, "api-local.cfg"},
		{webRepo, "web-local.cfg"},
	} {
		if err := os.WriteFile(filepath.Join(pair.repo, "work.toml"), []byte("copy_ignored = [\""+pair.file+"\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, pair.repo, "add", "work.toml"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, pair.repo, "commit", "-m", "add work.toml"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pair.repo, pair.file), []byte("ignored-data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}
	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}
	// Untrusted child repo copy_ignored must be refused with ExitPolicyRefused (7).
	if _, err := runCLI("on", "child-copy-untrusted", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json"); ExitCodeForError(err) != ExitPolicyRefused {
		t.Fatalf("expected untrusted child repo copy_ignored to fail with exit %d, got err=%v (exit %d)", ExitPolicyRefused, err, ExitCodeForError(err))
	}
	if _, err := runCLI("trust", apiRepo); err != nil {
		t.Fatalf("work trust api failed: %v", err)
	}
	if _, err := runCLI("trust", webRepo); err != nil {
		t.Fatalf("work trust web failed: %v", err)
	}
	onOut, err := runCLI("on", "child-copy", "--workspace", wsRoot, "--workspace-root", "--repos", "api", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v", err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(sess.WorkspacePath, "api", "api-local.cfg")); err != nil || string(data) != "ignored-data\n" {
		t.Fatalf("expected child repo api copy_ignored file, got data=%q err=%v", string(data), err)
	}
	if _, err := runCLI("attach", "child-copy", "web", "--no-deps"); err != nil {
		t.Fatalf("work attach web failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(sess.WorkspacePath, "web", "web-local.cfg")); err != nil || string(data) != "ignored-data\n" {
		t.Fatalf("expected attached child repo web copy_ignored file, got data=%q err=%v", string(data), err)
	}
}

func TestPass1TrustedMissingROOverlaysCreatedForCodexAndAgy(t *testing.T) {
	hostHome := t.TempDir()
	codexDir := filepath.Join(hostHome, ".codex")
	agyDir := filepath.Join(hostHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}

	sessHome := filepath.Join(t.TempDir(), "sess-home")
	mounts, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessHome, "/home/work", hostHome, nil, false)
	if err != nil {
		t.Fatalf("prepareSessionHomeAndMounts failed: %v", err)
	}

	roTargets := make(map[string]string)
	for _, m := range mounts {
		if m.ReadOnly {
			roTargets[m.Target] = m.Source
		}
	}

	wantDirs := []struct {
		target string
		host   string
	}{
		{"/home/work/.codex/skills", filepath.Join(codexDir, "skills")},
		{"/home/work/.codex/plugins", filepath.Join(codexDir, "plugins")},
		{"/home/work/.codex/rules", filepath.Join(codexDir, "rules")},
		{"/home/work/.codex/automations", filepath.Join(codexDir, "automations")},
		{"/home/work/.gemini/antigravity-cli/bin", filepath.Join(agyDir, "bin")},
		{"/home/work/.gemini/antigravity-cli/builtin", filepath.Join(agyDir, "builtin")},
		{"/home/work/.gemini/antigravity-cli/updater", filepath.Join(agyDir, "updater")},
	}
	for _, d := range wantDirs {
		if _, ok := roTargets[d.target]; !ok {
			t.Fatalf("missing :ro directory overlay %s in mounts %+v", d.target, mounts)
		}
		info, err := os.Lstat(d.host)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("expected pre-created 0700 dir at %s, info=%v err=%v", d.host, info, err)
		}
	}

	wantFiles := []struct {
		target   string
		host     string
		wantBody string
	}{
		{"/home/work/.codex/config.toml", filepath.Join(codexDir, "config.toml"), ""},
		{"/home/work/.codex/hooks.json", filepath.Join(codexDir, "hooks.json"), "{}\n"},
		{"/home/work/.codex/AGENTS.md", filepath.Join(codexDir, "AGENTS.md"), ""},
		{"/home/work/.gemini/antigravity-cli/settings.json", filepath.Join(agyDir, "settings.json"), "{}\n"},
		{"/home/work/.gemini/antigravity-cli/statusline.sh", filepath.Join(agyDir, "statusline.sh"), ""},
	}
	for _, f := range wantFiles {
		if _, ok := roTargets[f.target]; !ok {
			t.Fatalf("missing :ro file overlay %s in mounts %+v", f.target, mounts)
		}
		info, err := os.Lstat(f.host)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected pre-created 0600 non-exec file at %s, info=%v err=%v", f.host, info, err)
		}
		data, err := os.ReadFile(f.host)
		if err != nil || string(data) != f.wantBody {
			t.Fatalf("placeholder %s = %q (err=%v), want %q", f.host, string(data), err, f.wantBody)
		}
	}
}

func TestPass1RejectSymlinkedWorkTOMLAndBaseRefParity(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	// 1. Symlinked work.toml pointing into a trusted root MUST be refused.
	trustedDir := filepath.Join(t.TempDir(), "trusted-zone")
	if err := os.MkdirAll(trustedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	trustedFile := filepath.Join(trustedDir, "work.toml")
	if err := os.WriteFile(trustedFile, []byte("[hooks]\non_create = [\"echo trusted\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	untrustedRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "untrusted-repo"))
	if err := os.Symlink(trustedFile, filepath.Join(untrustedRepo, "work.toml")); err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := loadProjectConfigWithRaw(untrustedRepo); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("loadProjectConfigWithRaw must refuse symlinked work.toml, got err=%v", err)
	}
	if _, err := canonicalWorkTOMLPath(untrustedRepo); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("canonicalWorkTOMLPath must refuse symlinked work.toml, got err=%v", err)
	}
	if _, err := resolveWorkTOMLTarget(untrustedRepo, true); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("resolveWorkTOMLTarget must refuse symlinked work.toml, got err=%v", err)
	}

	// 2. --base work.toml parity: trusting main's work.toml MUST NOT authorize an untrusted --base commit's work.toml.
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "base-parity-repo"))
	commitNoCfg, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	baseCfgBody := `ports = [9001]
copy_ignored = ["base-only.txt"]
[hooks]
on_create = ["echo from-base"]
`
	if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(baseCfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "base work.toml"); err != nil {
		t.Fatal(err)
	}
	commitBaseCfg, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	mainCfgBody := `ports = [9002]
copy_ignored = ["main-only.txt"]
[hooks]
on_create = ["echo from-main"]
`
	if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(mainCfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "main work.toml"); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}
	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}
	// Trust main's work.toml ONLY.
	if _, err := runCLI("trust", repo); err != nil {
		t.Fatalf("work trust failed: %v", err)
	}

	// Plan for --base commitBaseCfg must inspect commitBaseCfg's work.toml (port 9001, untrusted!).
	planOut, err := runCLI("on", "base-sess", "--workspace", repo, "--base", commitBaseCfg, "--plan", "--json")
	if err != nil {
		t.Fatalf("work on --plan --base failed: %v", err)
	}
	var plan onPlanOutput
	if err := json.Unmarshal([]byte(planOut), &plan); err != nil {
		t.Fatal(err)
	}
	if !plan.TrustRequired || plan.Trusted {
		t.Fatalf("expected TrustRequired=true Trusted=false for untrusted --base work.toml, got %+v", plan)
	}
	if len(plan.Ports) != 1 || plan.Ports[0].ContainerPort != 9001 {
		t.Fatalf("expected port 9001 from --base work.toml, got %+v", plan.Ports)
	}

	// Actual `work on --base commitBaseCfg` must fail as untrusted.
	if _, err := runCLI("on", "base-sess", "--workspace", repo, "--base", commitBaseCfg, "--no-deps", "--detach"); err == nil {
		t.Fatal("expected work on --base with untrusted work.toml to be refused")
	} else if code := ExitCodeForError(err); code != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused (%d), got %d: %v", ExitPolicyRefused, code, err)
	}

	// `work on --base commitNoCfg` (no work.toml at that commit) must NOT run main's hooks!
	fakeDocker.execSpecs = nil
	if _, err := runCLI("on", "nocfg-sess", "--workspace", repo, "--base", commitNoCfg, "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("work on --base commitNoCfg failed: %v", err)
	}
	if len(fakeDocker.execSpecs) != 0 {
		t.Fatalf("main's hooks must not execute on --base commit without work.toml: %+v", fakeDocker.execSpecs)
	}

	// `--if-exists reuse` compares explicit --base against existing.BaseCommit.
	if _, err := runCLI("on", "nocfg-sess", "--workspace", repo, "--base", commitBaseCfg, "--if-exists", "reuse", "--no-deps", "--detach"); err == nil {
		t.Fatal("expected --if-exists reuse with mismatched --base to fail")
	} else if code := ExitCodeForError(err); code != ExitConflict {
		t.Fatalf("expected ExitConflict (%d) for mismatched --base on reuse, got %d: %v", ExitConflict, code, err)
	}
	if _, err := runCLI("on", "nocfg-sess", "--workspace", repo, "--base", commitNoCfg, "--if-exists", "reuse", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("expected --if-exists reuse with matching --base to succeed, got %v", err)
	}
}

func TestPass1DepCacheAllowsContainerAbsoluteSymlinksAndUVVenv(t *testing.T) {
	builtRepo := t.TempDir()
	venvBin := filepath.Join(builtRepo, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o750); err != nil {
		t.Fatal(err)
	}
	const containerPython = "/mise/installs/python/3.15.3/bin/python3"
	if err := os.Symlink(containerPython, filepath.Join(venvBin, "python3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("python3", filepath.Join(venvBin, "python")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(builtRepo, ".venv", "pyvenv.cfg"), []byte("home = /mise/installs/python/3.15.3/bin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(t.TempDir(), "deps-cache")
	spec := depTargetSpec{
		ID:       "uv-root",
		Manager:  "uv",
		Dir:      ".",
		Lockfile: "uv.lock",
		Command:  "uv sync --frozen",
		Paths:    []string{".venv"},
	}
	if err := captureDepCacheFromWorktree(cacheDir, spec, "hash123", builtRepo); err != nil {
		t.Fatalf("captureDepCacheFromWorktree failed on absolute python symlink: %v", err)
	}

	entryDir := filepath.Join(cacheDir, "hash123")
	manifest, err := readDepManifest(entryDir)
	if err != nil {
		t.Fatalf("readDepManifest failed: %v", err)
	}
	appliedRepo := t.TempDir()
	if err := applyDepCacheToWorktree(entryDir, manifest, appliedRepo); err != nil {
		t.Fatalf("applyDepCacheToWorktree failed: %v", err)
	}
	gotTarget, err := os.Readlink(filepath.Join(appliedRepo, ".venv", "bin", "python3"))
	if err != nil || gotTarget != containerPython {
		t.Fatalf("applied .venv/bin/python3 symlink = %q (err=%v), want %q", gotTarget, err, containerPython)
	}
	gotRel, err := os.Readlink(filepath.Join(appliedRepo, ".venv", "bin", "python"))
	if err != nil || gotRel != "python3" {
		t.Fatalf("applied .venv/bin/python symlink = %q (err=%v), want python3", gotRel, err)
	}

	// Escaping relative symlinks are still rejected even in dep cache capture.
	badRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badRepo, ".venv", "bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../etc/passwd", filepath.Join(badRepo, ".venv", "bin", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := captureDepCacheFromWorktree(cacheDir, spec, "hash-bad", badRepo); err == nil {
		t.Fatal("expected captureDepCacheFromWorktree to reject escaping relative symlink")
	}

	// Plain cloneTreeBetweenRoots (non-dep-cache) still rejects absolute symlinks.
	srcRoot, err := os.OpenRoot(filepath.Join(builtRepo, ".venv"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRoot.Close() }()
	if err := cloneTreeBetweenRoots(srcRoot, dstRoot, ".venv"); err == nil {
		t.Fatal("plain cloneTreeBetweenRoots must still reject absolute symlinks")
	}
}

func TestPass1DeltaBundleFetchActiveBranchEmptyAndForce(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "fetch-repo"))
	baseSHA, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}
	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}
	onOut, err := runCLI("on", "delta-sess", "--workspace", repo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v", err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// 1. First fetch when branch tip == BaseCommit creates the target branch on host
	// (Updated: true); repeating with no new commits returns Updated: false.
	emptyFetchOut, err := runCLI("fetch", "delta-sess", "--json")
	if err != nil {
		t.Fatalf("initial work fetch failed: %v", err)
	}
	var emptyRes fetchSessionOutput
	if err := json.Unmarshal([]byte(emptyFetchOut), &emptyRes); err != nil {
		t.Fatal(err)
	}
	if len(emptyRes.Repos) != 1 || !emptyRes.Repos[0].Updated || emptyRes.Repos[0].Commit != baseSHA {
		t.Fatalf("expected Updated=true Commit=%s for initial fetch creating target branch, got %+v", baseSHA, emptyRes)
	}
	if !gitBranchExists(ctx, repo, emptyRes.Repos[0].TargetBranch) {
		t.Fatalf("expected target branch %q to exist on host after initial fetch", emptyRes.Repos[0].TargetBranch)
	}
	noopFetchOut, err := runCLI("fetch", "delta-sess", "--json")
	if err != nil {
		t.Fatalf("repeat no-op work fetch failed: %v", err)
	}
	var noopRes fetchSessionOutput
	if err := json.Unmarshal([]byte(noopFetchOut), &noopRes); err != nil {
		t.Fatal(err)
	}
	if len(noopRes.Repos) != 1 || noopRes.Repos[0].Updated || noopRes.Repos[0].Commit != baseSHA || noopRes.Repos[0].PreviousCommit != baseSHA {
		t.Fatalf("expected Updated=false Commit=%s for repeat no-op fetch, got %+v", baseSHA, noopRes)
	}

	// 2. Commit on pinned branch -> delta bundle uses ^<baseSHA>.
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "c1.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "add", "c1.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "commit", "-m", "commit one"); err != nil {
		t.Fatal(err)
	}
	c1SHA, err := gitResolveCommit(ctx, sess.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	fakeDocker.ephemeralSpecs = nil
	fetchOut, err := runCLI("fetch", "delta-sess", "--json")
	if err != nil {
		t.Fatalf("delta work fetch failed: %v", err)
	}
	var fetchRes fetchSessionOutput
	if err := json.Unmarshal([]byte(fetchOut), &fetchRes); err != nil {
		t.Fatal(err)
	}
	if len(fetchRes.Repos) != 1 || !fetchRes.Repos[0].Updated || fetchRes.Repos[0].Commit != c1SHA {
		t.Fatalf("unexpected delta fetch result: %+v", fetchRes)
	}
	sawDeltaArg := false
	for _, spec := range fakeDocker.ephemeralSpecs {
		if slices.Contains(spec.Command, "bundle") && slices.Contains(spec.Command, "^"+baseSHA) {
			sawDeltaArg = true
			if !slices.Contains(spec.Command, "core.hooksPath=/dev/null") {
				t.Fatalf("bundle create missing core.hooksPath=/dev/null: %v", spec.Command)
			}
		}
	}
	if !sawDeltaArg {
		t.Fatalf("expected delta bundle create with ^%s, specs=%+v", baseSHA, fakeDocker.ephemeralSpecs)
	}

	// 3. Switch checked-out branch inside session -> `work fetch` bundles the active
	// branch commits into the recorded session branch (Option A), leaving unrelated host branches untouched.
	if _, err := runGit(ctx, sess.WorkspacePath, "checkout", "-b", "feature/active"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "c2.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "add", "c2.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "commit", "-m", "active branch commit"); err != nil {
		t.Fatal(err)
	}
	activeSHA, err := gitResolveCommit(ctx, sess.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	activeFetchOut, err := runCLI("fetch", "delta-sess", "--json")
	if err != nil {
		t.Fatalf("fetch active branch failed: %v", err)
	}
	var activeRes fetchSessionOutput
	if err := json.Unmarshal([]byte(activeFetchOut), &activeRes); err != nil {
		t.Fatal(err)
	}
	if activeRes.Repos[0].SourceBranch != "feature/active" || activeRes.Repos[0].TargetBranch != sess.Branch || activeRes.Repos[0].Commit != activeSHA {
		t.Fatalf("expected active branch feature/active fetched into %s, got %+v", sess.Branch, activeRes.Repos[0])
	}
	if gitBranchExists(ctx, repo, "feature/active") {
		t.Fatal("default work fetch must not create or overwrite unrelated host branch feature/active")
	}

	// 4. Diverge host session branch -> non-ff fails with ExitConflict (4), `--force` succeeds!
	if _, err := runGit(ctx, sess.WorkspacePath, "reset", "--hard", baseSHA); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "diverge.txt"), []byte("diverged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "add", "diverge.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "commit", "-m", "diverged commit"); err != nil {
		t.Fatal(err)
	}
	divergeSHA, err := gitResolveCommit(ctx, sess.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := runCLI("fetch", "delta-sess"); err == nil {
		t.Fatal("expected non-fast-forward work fetch without --force to fail")
	} else {
		if code := ExitCodeForError(err); code != ExitConflict {
			t.Fatalf("expected ExitConflict (%d) for non-ff fetch, got %d: %v", ExitConflict, code, err)
		}
		if !strings.Contains(err.Error(), "--force") {
			t.Fatalf("expected actionable --force hint in non-ff error, got %v", err)
		}
	}

	forceOut, err := runCLI("fetch", "delta-sess", "--force", "--json")
	if err != nil {
		t.Fatalf("work fetch --force failed: %v", err)
	}
	var forceRes fetchSessionOutput
	if err := json.Unmarshal([]byte(forceOut), &forceRes); err != nil {
		t.Fatal(err)
	}
	if forceRes.Repos[0].Commit != divergeSHA || !forceRes.Repos[0].Updated {
		t.Fatalf("unexpected force fetch result: %+v", forceRes.Repos[0])
	}

	// 5. Detached HEAD with pinned branch deleted -> refused with ExitPolicyRefused.
	if _, err := runGit(ctx, sess.WorkspacePath, "checkout", "--detach", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "branch", "-D", sess.Branch); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("fetch", "delta-sess"); err == nil {
		t.Fatal("expected detached HEAD without pinned branch to refuse fetch")
	} else if code := ExitCodeForError(err); code != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused (%d), got %d: %v", ExitPolicyRefused, code, err)
	}
}

func TestPass1InspectorControlFilesCollisionDetachedHeadGlobalIgnoreAndGroupedAttach(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "coll-ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	// Workspace .gitignore ignores AGENTS.md, yet AGENTS.md MUST still be tracked in .work/control.git baseline!
	if err := os.WriteFile(filepath.Join(wsRoot, ".gitignore"), []byte("AGENTS.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "AGENTS.md"), []byte("# v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Child repo literally named "control-files" + grouped child repo "services/billing".
	initTestGitRepoAt(t, filepath.Join(wsRoot, "control-files"))
	if err := os.MkdirAll(filepath.Join(wsRoot, "services"), 0o750); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "services", "billing"))

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}
	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	onOut, err := runCLI("on", "coll-sess", "--workspace", wsRoot, "--workspace-root", "--repos", "control-files", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v", err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// Verify core.worktree was unset in .work/control.git/config.
	ctlCfg, err := os.ReadFile(filepath.Join(sess.WorkspacePath, ".work", "control.git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ctlCfg), "worktree =") {
		t.Fatalf(".work/control.git/config must not keep core.worktree: %s", string(ctlCfg))
	}

	// Attach grouped repo services/billing dynamically and verify control-files stays CLEAN (not flagged as untracked "services/").
	if _, err := runCLI("attach", "coll-sess", "services/billing", "--no-deps"); err != nil {
		t.Fatalf("attach services/billing failed: %v", err)
	}
	stCleanOut, err := runCLI("status", "coll-sess", "--json")
	if err != nil {
		t.Fatalf("status clean failed: %v", err)
	}
	var stClean sessionStatusOutput
	if err := json.Unmarshal([]byte(stCleanOut), &stClean); err != nil {
		t.Fatal(err)
	}
	if stClean.ControlFilesDirty || stClean.ControlFilesError != "" || len(stClean.ChangedControlFiles) != 0 {
		t.Fatalf("expected clean control-files after grouped attach + .gitignore, got dirty=%v err=%q changed=%v", stClean.ControlFilesDirty, stClean.ControlFilesError, stClean.ChangedControlFiles)
	}

	// Edit BOTH workspace AGENTS.md AND repo `control-files/README.md`, and detach HEAD in `control-files`!
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "AGENTS.md"), []byte("# v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoPath := filepath.Join(sess.WorkspacePath, "control-files")
	if err := os.WriteFile(filepath.Join(repoPath, "README.md"), []byte("repo edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoPath, "checkout", "--detach", "HEAD"); err != nil {
		t.Fatal(err)
	}

	// Status must preserve empty Branch on detached HEAD AND report AGENTS.md in changed_control_files.
	stOut, err := runCLI("status", "coll-sess", "--json")
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	var stObj sessionStatusOutput
	if err := json.Unmarshal([]byte(stOut), &stObj); err != nil {
		t.Fatal(err)
	}
	if !stObj.ControlFilesDirty || !slices.Contains(stObj.ChangedControlFiles, "AGENTS.md") {
		t.Fatalf("expected AGENTS.md dirty even though listed in .gitignore, got %+v", stObj)
	}
	foundDetached := false
	for _, r := range stObj.Repos {
		if r.Name == "control-files" {
			foundDetached = true
			if r.Branch != "" {
				t.Fatalf("expected empty branch on detached HEAD in status, got %q", r.Branch)
			}
		}
	}
	if !foundDetached {
		t.Fatalf("control-files repo missing from status: %+v", stObj.Repos)
	}

	// Diff must keep BOTH repo "control-files" AND reserved control-files key without overwriting!
	diffOut, err := runCLI("diff", "coll-sess", "--json")
	if err != nil {
		t.Fatalf("diff failed: %v", err)
	}
	var diffMap map[string]repoDiffOutput
	if err := json.Unmarshal([]byte(diffOut), &diffMap); err != nil {
		t.Fatal(err)
	}
	repoEntry, okRepo := diffMap["control-files"]
	ctlEntry, okCtl := diffMap[controlFilesReservedKey]
	if !okRepo || !strings.Contains(repoEntry.Diff, "repo edited") {
		t.Fatalf("repo 'control-files' diff lost or overwritten: %+v", diffMap)
	}
	if repoEntry.Branch != "" {
		t.Fatalf("expected empty branch on detached HEAD in diff, got %q", repoEntry.Branch)
	}
	if !okCtl || !strings.Contains(ctlEntry.Diff, "+# v2") {
		t.Fatalf("workspace control-files diff lost on collision with repo named control-files: %+v", diffMap)
	}

	// Removing .work/control.git must surface an explicit error in status and diff (never silently clean!).
	if err := os.RemoveAll(filepath.Join(sess.WorkspacePath, ".work", "control.git")); err != nil {
		t.Fatal(err)
	}
	stErrOut, err := runCLI("status", "coll-sess", "--json")
	if err != nil {
		t.Fatalf("status with missing control.git failed: %v", err)
	}
	var stErrObj sessionStatusOutput
	if err := json.Unmarshal([]byte(stErrOut), &stErrObj); err != nil {
		t.Fatal(err)
	}
	if stErrObj.ControlFilesError == "" {
		t.Fatalf("expected non-empty control_files_error when .work/control.git is missing, got %+v", stErrObj)
	}
	if _, err := runCLI("diff", "coll-sess"); err == nil {
		t.Fatal("expected work diff to return an error when .work/control.git is missing")
	}
}

func TestPass1ReviewProfileMiseCacheDir(t *testing.T) {
	hostHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(hostHome, ".cache", "mise"), 0o750); err != nil {
		t.Fatal(err)
	}
	sessHome := filepath.Join(t.TempDir(), "sess-home")
	if err := os.MkdirAll(sessHome, 0o700); err != nil {
		t.Fatal(err)
	}
	reviewProf, err := resolveProfile(&Config{}, profileReview)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default host cache discovery in review profile.
	mounts, env := discoverHostCacheMounts(cacheMountOptions{
		HostHome:      hostHome,
		GOOS:          "linux",
		Profile:       reviewProf,
		SessionHome:   sessHome,
		ContainerHome: "/home/work",
	})
	if !slices.Contains(env, "MISE_CACHE_DIR=/home/work/.cache/mise") {
		t.Fatalf("expected writable MISE_CACHE_DIR=/home/work/.cache/mise in review profile, got %v", env)
	}
	if info, err := os.Stat(filepath.Join(sessHome, ".cache", "mise")); err != nil || !info.IsDir() {
		t.Fatalf("expected pre-created .cache/mise in session home: err=%v", err)
	}
	for _, m := range mounts {
		if m.Target == "/cache/mise" {
			t.Fatalf("review profile must not mount read-only /cache/mise: %+v", m)
		}
	}

	// 2. Explicit cache_root in review profile also keeps MISE_CACHE_DIR writable in session home.
	_, envOverride := discoverHostCacheMounts(cacheMountOptions{
		HostHome:          hostHome,
		CacheRootOverride: filepath.Join(t.TempDir(), "cache-root"),
		GOOS:              "linux",
		Profile:           reviewProf,
		SessionHome:       sessHome,
		ContainerHome:     "/home/work",
	})
	if !slices.Contains(envOverride, "MISE_CACHE_DIR=/home/work/.cache/mise") {
		t.Fatalf("expected MISE_CACHE_DIR=/home/work/.cache/mise with cache_root in review profile, got %v", envOverride)
	}
}

func TestPass1LongFilenameHardlinksDirPermsOverlappingStateAndSharedHostRepo(t *testing.T) {
	ctx := context.Background()

	// 1. 240-byte filename never fails with ENAMETOOLONG.
	longName := strings.Repeat("a", 236) + ".txt"
	dir := t.TempDir()
	if err := atomicWritePrivateFile(filepath.Join(dir, longName), []byte("ok\n")); err != nil {
		t.Fatalf("atomicWritePrivateFile failed on 240-byte filename: %v", err)
	}
	rootFS, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rootFS.Close() }()
	if err := atomicWriteFileInRoot(rootFS, longName, []byte("ok2\n"), 0o640); err != nil {
		t.Fatalf("atomicWriteFileInRoot failed on 240-byte filename: %v", err)
	}
	dstDir := t.TempDir()
	dstFS, err := os.OpenRoot(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstFS.Close() }()
	if err := cloneFileBetweenRoots(rootFS, longName, dstFS, longName, 0o600); err != nil {
		t.Fatalf("cloneFileBetweenRoots failed on 240-byte filename: %v", err)
	}
	if err := copyFileToRoot(filepath.Join(dir, longName), dstFS, longName, 0o600); err != nil {
		t.Fatalf("copyFileToRoot failed on 240-byte filename: %v", err)
	}

	// 2. Hardlinks and exact directory permissions preserved on BOTH cloneTreeBetweenRoots and cloneTreeWalkWithOptions.
	srcTree := t.TempDir()
	subDir := filepath.Join(srcTree, "perm-dir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(subDir, "a.dat")
	fileB := filepath.Join(subDir, "b.dat")
	if err := os.WriteFile(fileA, []byte("shared-inode\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(fileA, fileB); err != nil {
		t.Fatal(err)
	}
	srcTreeRoot, err := os.OpenRoot(srcTree)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcTreeRoot.Close() }()
	if err := srcTreeRoot.Chmod("perm-dir", 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { makeDirsWritable(srcTree) })
	srcSubInfo, err := os.Lstat(subDir)
	if err != nil {
		t.Fatal(err)
	}
	wantPerm := srcSubInfo.Mode().Perm()

	// 2a. cloneTreeBetweenRoots
	dstRootTree := t.TempDir()
	t.Cleanup(func() { makeDirsWritable(dstRootTree) })
	dstTreeRoot, err := os.OpenRoot(dstRootTree)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstTreeRoot.Close() }()
	if err := cloneTreeBetweenRoots(srcTreeRoot, dstTreeRoot, ""); err != nil {
		t.Fatalf("cloneTreeBetweenRoots failed: %v", err)
	}
	assertHardlinkedAndPerm := func(label string, root string) {
		t.Helper()
		dInfo, err := os.Lstat(filepath.Join(root, "perm-dir"))
		if err != nil {
			t.Fatalf("%s stat perm-dir: %v", label, err)
		}
		if dInfo.Mode().Perm() != wantPerm {
			t.Fatalf("%s perm-dir mode = %04o, want %04o", label, dInfo.Mode().Perm(), wantPerm)
		}
		aInfo, err := os.Lstat(filepath.Join(root, "perm-dir", "a.dat"))
		if err != nil {
			t.Fatalf("%s stat a.dat: %v", label, err)
		}
		bInfo, err := os.Lstat(filepath.Join(root, "perm-dir", "b.dat"))
		if err != nil {
			t.Fatalf("%s stat b.dat: %v", label, err)
		}
		aStat := aInfo.Sys().(*syscall.Stat_t)
		bStat := bInfo.Sys().(*syscall.Stat_t)
		if aStat.Dev != bStat.Dev || aStat.Ino != bStat.Ino {
			t.Fatalf("%s did not preserve hardlink: a=(%d,%d) b=(%d,%d)", label, aStat.Dev, aStat.Ino, bStat.Dev, bStat.Ino)
		}
	}
	assertHardlinkedAndPerm("cloneTreeBetweenRoots", dstRootTree)

	// 2b. cloneTreeWalkWithOptions (Linux copy fallback)
	dstWalkTree := filepath.Join(t.TempDir(), "walk-dst")
	t.Cleanup(func() { makeDirsWritable(dstWalkTree) })
	if err := cloneTreeWalkWithOptions(srcTree, dstWalkTree, false); err != nil {
		t.Fatalf("cloneTreeWalkWithOptions failed: %v", err)
	}
	assertHardlinkedAndPerm("cloneTreeWalkWithOptions", dstWalkTree)

	// 3. Overlapping workspace and state.root rejected.
	overlapBase := t.TempDir()
	wsDir := filepath.Join(overlapBase, "ws")
	if err := os.MkdirAll(wsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	stateInsideWS := filepath.Join(wsDir, ".state")
	cfgInside := &Config{
		Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
		State:     StateConfig{Root: stateInsideWS},
	}
	if _, _, _, err := prepareSessionWorkspaceReservation(
		cfgInside,
		ProjectConfig{},
		workspaceTarget{Mode: workspaceModeWorkspace, SourcePath: wsDir, Name: "ws", Key: projectKeyForPath(wsDir)},
		sessionCreateOptions{Name: "overlap1"},
		runtimeDocker,
		defaultBuiltImage,
		"/bin/bash",
	); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("expected overlap error when state.root is inside workspace, got %v", err)
	}
	sessOverlap := sessionRecord{
		ID:       "s1",
		Name:     "overlap2",
		Branch:   "work/overlap2",
		RepoPath: filepath.Join(stateInsideWS, "proj", "s1", "workspace"),
	}
	if err := populateSessionWorkspace(
		ctx,
		ProjectConfig{},
		workspaceTarget{Mode: workspaceModeWorkspace, SourcePath: wsDir, Name: "ws", Key: projectKeyForPath(wsDir)},
		sessionCreateOptions{Name: "overlap2"},
		&sessOverlap,
		nil,
	); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("expected populateSessionWorkspace overlap error, got %v", err)
	}

	// 4. Host `git clone --shared` repo (with objects/info/alternates) works cleanly after deleting origin!
	origRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "orig-repo"))
	sharedRepo := filepath.Join(t.TempDir(), "shared-repo")
	if _, err := runGit(ctx, filepath.Dir(sharedRepo), "clone", "--shared", origRepo, sharedRepo); err != nil {
		t.Fatalf("git clone --shared failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sharedRepo, ".git", "objects", "info", "alternates")); err != nil {
		t.Fatalf("expected shared clone to have objects/info/alternates: %v", err)
	}
	privateFromShared := filepath.Join(t.TempDir(), "private-from-shared")
	if _, err := createPrivateGitRepo(ctx, "shared-repo", sharedRepo, privateFromShared, "work/shared-test", "HEAD"); err != nil {
		t.Fatalf("createPrivateGitRepo from --shared host repo failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(privateFromShared, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("alternates must be stripped from private repo, err=%v", err)
	}
	// Delete origRepo completely to prove private repo is 100% self-contained!
	if err := os.RemoveAll(origRepo); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, privateFromShared, "fsck", "--full"); err != nil {
		t.Fatalf("private repo from --shared host failed fsck after origin deletion: %v", err)
	}
	if out, err := runGit(ctx, privateFromShared, "show", "HEAD:README.md"); err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("private repo from --shared host cannot read HEAD:README.md: out=%q err=%v", out, err)
	}
}
