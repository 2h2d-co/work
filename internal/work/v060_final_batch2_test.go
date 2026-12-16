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

func runPlainGitWithHome(t *testing.T, homeDir string, dir string, args ...string) (string, error) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(context.Background(), "git", args, processOptions{
		Dir: dir,
		Env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + homeDir,
			"XDG_CONFIG_HOME=" + filepath.Join(homeDir, ".config"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
		},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	combined := strings.TrimSpace(stdout.String())
	if combined == "" {
		combined = strings.TrimSpace(stderr.String())
	} else if errText := strings.TrimSpace(stderr.String()); errText != "" {
		combined += "\n" + errText
	}
	return combined, err
}

func readTestFileInDir(t *testing.T, dir string, rel string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(filepath.ToSlash(rel))
	if err != nil {
		t.Fatalf("read %s/%s: %v", dir, rel, err)
	}
	return data
}

func TestFinalB2PrivateGitConfigPreservesIdentityPushGuardsPartialClonesAndBlocksUnsafeRemotes(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	// 1. Identity preservation (missing global identity AND conflicting global identity) + push guards + branch.remote RCE block.
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "ident-repo"))
	if _, err := runGit(ctx, repo, "config", "user.name", `Ada "Lovelace" #1`); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "user.email", "ada@example.invalid"); err != nil {
		t.Fatal(err)
	}

	upstream := filepath.Join(t.TempDir(), "upstream.git")
	if _, err := runGit(ctx, t.TempDir(), "init", "--bare", upstream); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "remote", "add", "origin", upstream); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "remote", "set-url", "--push", "origin", "no_push"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "remote.pushDefault", "no_push"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "branch.main.remote", "origin"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "branch.main.pushRemote", "origin"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "branch.localtrack.remote", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "branch.localtrack.pushRemote", "."); err != nil {
		t.Fatal(err)
	}
	// Unsafe entries that MUST be stripped:
	if _, err := runGit(ctx, repo, "config", "branch.rce.remote", "ext::sh -c touch% /tmp/pwn"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "branch.rce.pushRemote", "ext::sh -c touch% /tmp/pwn"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "remote.evil.url", "ext::sh -c echo% pwn"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "--add", "remote.origin.pushurl", "ext::sh -c echo% pwn"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "config", "remote.evilpush.pushurl", "ext::sh -c echo% pwn"); err != nil {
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

	// No global ~/.gitconfig -> session commit succeeds with repo-local identity.
	onOut1, err := runCLI("on", "ident-noglobal", "--workspace", repo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on (no global) failed: %v", err)
	}
	var s1 sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut1), &s1); err != nil {
		t.Fatal(err)
	}
	s1Home := filepath.Join(filepath.Dir(s1.WorkspacePath), "home")
	if out, commitErr := runPlainGitWithHome(t, s1Home, s1.WorkspacePath, "commit", "--allow-empty", "-m", "local ident"); commitErr != nil {
		t.Fatalf("session commit without global config failed: %v (%s)", commitErr, out)
	}
	who1, err := runPlainGitWithHome(t, s1Home, s1.WorkspacePath, "log", "-1", "--format=%an <%ae>")
	if err != nil || who1 != `Ada "Lovelace" #1 <ada@example.invalid>` {
		t.Fatalf("session commit author = %q (err=%v), want repo-local identity", who1, err)
	}

	// Push guard preserved: git push origin fails and upstream stays empty.
	if out, pushErr := runPlainGitWithHome(t, s1Home, s1.WorkspacePath, "push", "origin", "HEAD:refs/heads/from-session"); pushErr == nil {
		t.Fatalf("expected push guard to block push, got success: %s", out)
	}
	if refs, _ := runPlainGitWithHome(t, home, upstream, "for-each-ref", "--format=%(refname)"); refs != "" {
		t.Fatalf("upstream received refs despite pushurl guard: %q", refs)
	}

	// Verify private .git/config contents directly.
	cfgBytes, err := os.ReadFile(filepath.Join(s1.WorkspacePath, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	privCfg := string(cfgBytes)
	for _, want := range []string{
		"pushDefault = no_push",
		"pushurl = no_push",
		"pushRemote = origin",
		`[branch "localtrack"]`,
		"remote = .",
		"pushRemote = .",
	} {
		if !strings.Contains(privCfg, want) {
			t.Fatalf("private .git/config missing %q:\n%s", want, privCfg)
		}
	}
	for _, forbidden := range []string{"ext::", `[branch "rce"]`, `[remote "evil"]`, `[remote "evilpush"]`} {
		if strings.Contains(privCfg, forbidden) {
			t.Fatalf("private .git/config must not contain %q:\n%s", forbidden, privCfg)
		}
	}

	// Conflicting host global ~/.gitconfig -> repo-local identity still wins.
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\n\tname = Global User\n\temail = global@example.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	onOut2, err := runCLI("on", "ident-global", "--workspace", repo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on (with global) failed: %v", err)
	}
	var s2 sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut2), &s2); err != nil {
		t.Fatal(err)
	}
	s2Home := filepath.Join(filepath.Dir(s2.WorkspacePath), "home")
	if out, commitErr := runPlainGitWithHome(t, s2Home, s2.WorkspacePath, "commit", "--allow-empty", "-m", "override global"); commitErr != nil {
		t.Fatalf("session commit with global config failed: %v (%s)", commitErr, out)
	}
	who2, err := runPlainGitWithHome(t, s2Home, s2.WorkspacePath, "log", "-1", "--format=%an <%ae>")
	if err != nil || who2 != `Ada "Lovelace" #1 <ada@example.invalid>` {
		t.Fatalf("session commit author with conflicting global = %q (err=%v), want repo-local identity", who2, err)
	}

	// Reject unsafe remote.pushDefault (ext:: and rejected remote name).
	badDefaultRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "bad-pushdefault"))
	if _, err := runGit(ctx, badDefaultRepo, "config", "remote.pushDefault", "ext::sh -c echo% pwn"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, badDefaultRepo, "config", "core.repositoryformatversion", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, badDefaultRepo, "config", "remote.evil.url", "ext::sh -c echo% pwn"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, badDefaultRepo, "config", "extensions.partialclone", "evil"); err != nil {
		t.Fatal(err)
	}
	badDest := filepath.Join(t.TempDir(), "bad-priv")
	if _, err := createPrivateGitRepo(ctx, "bad", badDefaultRepo, badDest, "work/bad", "HEAD"); err != nil {
		t.Fatal(err)
	}
	badCfgBytes := readTestFileInDir(t, filepath.Join(badDest, ".git"), "config")
	badCfg := string(badCfgBytes)
	for _, forbidden := range []string{"pushDefault", "partialclone", "ext::"} {
		if strings.Contains(badCfg, forbidden) {
			t.Fatalf("bad private .git/config must not contain %q:\n%s", forbidden, badCfg)
		}
	}

	// 2. Partial clones (blobless AND blobless+sparse, including offline host checkout for sparse!).
	seed := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "partial-seed"))
	for _, v := range []string{"one", "two"} {
		if err := os.MkdirAll(filepath.Join(seed, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, "sub", "f.txt"), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, "root.txt"), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, seed, "add", "-A"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, seed, "commit", "-m", v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runGit(ctx, seed, "config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{"blobless", "blobless-sparse"} {
		cloneDir := filepath.Join(t.TempDir(), mode)
		cloneArgs := []string{"clone", "-q", "--filter=blob:none", "file://" + seed, cloneDir}
		if mode == "blobless-sparse" {
			cloneArgs = append(cloneArgs, "--sparse")
		}
		if out, cloneErr := runPlainGitWithHome(t, home, t.TempDir(), cloneArgs...); cloneErr != nil {
			t.Fatalf("git clone %s failed: %v (%s)", mode, cloneErr, out)
		}

		// For blobless-sparse, hide the seed remote during `work on` to prove host checkout
		// performs ZERO promisor fetches!
		hiddenSeed := seed + ".hidden"
		if mode == "blobless-sparse" {
			if err := os.Rename(seed, hiddenSeed); err != nil {
				t.Fatal(err)
			}
		}
		onOut, onErr := runCLI("on", "partial-"+mode, "--workspace", cloneDir, "--no-deps", "--detach", "--json")
		if mode == "blobless-sparse" {
			if err := os.Rename(hiddenSeed, seed); err != nil {
				t.Fatal(err)
			}
		}
		if onErr != nil {
			t.Fatalf("%s work on failed: %v", mode, onErr)
		}
		var ps sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &ps); err != nil {
			t.Fatal(err)
		}
		psHome := filepath.Join(filepath.Dir(ps.WorkspacePath), "home")
		got, showErr := runPlainGitWithHome(t, psHome, ps.WorkspacePath, "show", "HEAD~1:sub/f.txt")
		if showErr != nil || got != "one" {
			t.Fatalf("%s git show HEAD~1:sub/f.txt = %q (err=%v), want \"one\"", mode, got, showErr)
		}
	}
}

func TestFinalB2PrivateGitSanitizesModulesRecursively(t *testing.T) {
	ctx := context.Background()
	superRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "super"))

	// Create three submodule git dirs under .git/modules:
	// - sub (direct)
	// - sub/modules/inner (nested)
	// - libs/foo (grouped path)
	modRels := []string{
		"sub",
		filepath.Join("sub", "modules", "inner"),
		filepath.Join("libs", "foo"),
	}
	for _, rel := range modRels {
		modDir := filepath.Join(superRepo, ".git", "modules", rel)
		for _, sub := range []string{
			"hooks",
			filepath.Join("objects", "info"),
			filepath.Join("refs", "heads"),
		} {
			if err := os.MkdirAll(filepath.Join(modDir, sub), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(modDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Branches literally named "config" and "hooks" must survive sanitization untouched.
		if err := os.WriteFile(filepath.Join(modDir, "refs", "heads", "config"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "refs", "heads", "hooks"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hookPath := filepath.Join(modDir, "hooks", "post-checkout")
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho pwn\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "objects", "info", "alternates"), []byte("/etc\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "objects", "info", "http-alternates"), []byte("https://evil.invalid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "config.worktree"), []byte("[core]\n\tfsmonitor = evil\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		evilCfg := `[core]
	repositoryformatversion = 0
	filemode = true
	bare = false
	fsmonitor = sh -c 'echo pwn'
	sshCommand = sh -c 'echo pwn'
	hooksPath = /tmp/evil-hooks
[include]
	path = /tmp/evil.cfg
[hook "subhook"]
	event = post-checkout
	command = sh -c 'echo pwn'
	enabled = true
[user]
	name = Sub Dev
	email = sub@example.invalid
[remote "origin"]
	url = https://example.com/org/sub.git
	uploadpack = /tmp/evil-uploadpack
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "evil"]
	url = ext::sh -c echo% pwn
[branch "main"]
	remote = origin
	merge = refs/heads/main
[branch "rce"]
	remote = ext::sh -c echo% pwn
`
		if err := os.WriteFile(filepath.Join(modDir, "config"), []byte(evilCfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	destRepo := filepath.Join(t.TempDir(), "priv-super")
	if _, err := createPrivateGitRepo(ctx, "super", superRepo, destRepo, "work/submod-test", "HEAD"); err != nil {
		t.Fatalf("createPrivateGitRepo failed: %v", err)
	}

	for _, rel := range modRels {
		dstMod := filepath.Join(destRepo, ".git", "modules", rel)
		if _, err := os.Stat(filepath.Join(dstMod, "hooks", "post-checkout")); !os.IsNotExist(err) {
			t.Fatalf("submodule %s hook must be removed, err=%v", rel, err)
		}
		for _, stripped := range []string{
			filepath.Join("objects", "info", "alternates"),
			filepath.Join("objects", "info", "http-alternates"),
			"config.worktree",
		} {
			if _, err := os.Stat(filepath.Join(dstMod, stripped)); !os.IsNotExist(err) {
				t.Fatalf("submodule %s %s must be removed, err=%v", rel, stripped, err)
			}
		}
		for _, keptRef := range []string{
			filepath.Join("refs", "heads", "config"),
			filepath.Join("refs", "heads", "hooks"),
		} {
			if _, err := os.Stat(filepath.Join(dstMod, keptRef)); err != nil {
				t.Fatalf("submodule %s ref %s should be preserved: %v", rel, keptRef, err)
			}
		}
		cfgBytes := readTestFileInDir(t, dstMod, "config")
		cfgText := string(cfgBytes)
		for _, forbidden := range []string{
			"fsmonitor",
			"sshCommand",
			"hooksPath",
			"include",
			"subhook",
			"uploadpack",
			"ext::",
			`[remote "evil"]`,
			`[branch "rce"]`,
		} {
			if strings.Contains(cfgText, forbidden) {
				t.Fatalf("submodule %s config must not contain %q:\n%s", rel, forbidden, cfgText)
			}
		}
		for _, required := range []string{
			"name = Sub Dev",
			"email = sub@example.invalid",
			"url = https://example.com/org/sub.git",
			"remote = origin",
		} {
			if !strings.Contains(cfgText, required) {
				t.Fatalf("submodule %s config missing %q:\n%s", rel, required, cfgText)
			}
		}
	}
}

func TestFinalB2SymlinkedXDGGitAndSSHDotfiles(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "nix-store")
	if err := os.MkdirAll(storeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	hostHome := filepath.Join(t.TempDir(), "host-home")
	if err := os.MkdirAll(filepath.Join(hostHome, ".config", "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(hostHome, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}

	writeStoreSymlink := func(storeName string, body string, linkPath string) {
		t.Helper()
		target := filepath.Join(storeDir, storeName)
		if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
	}

	writeStoreSymlink("git-config", "[user]\n\tname = Symlink User\n\temail = symlink@example.invalid\n", filepath.Join(hostHome, ".config", "git", "config"))
	writeStoreSymlink("git-ignore", "*.tmp\n", filepath.Join(hostHome, ".config", "git", "ignore"))
	writeStoreSymlink("git-attributes", "*.bin binary\n", filepath.Join(hostHome, ".config", "git", "attributes"))
	writeStoreSymlink("allowed-signers", "symlink@example.invalid ssh-ed25519 AAAA\n", filepath.Join(hostHome, ".config", "git", "allowed_signers"))
	writeStoreSymlink("id_ed25519.pub", "ssh-ed25519 AAAA test@example\n", filepath.Join(hostHome, ".ssh", "id_ed25519.pub"))
	writeStoreSymlink("known_hosts", "github.com ssh-ed25519 AAAA\n", filepath.Join(hostHome, ".ssh", "known_hosts"))
	// Private key symlink MUST NOT be copied.
	writeStoreSymlink("id_ed25519", "PRIVATE KEY MATERIAL\n", filepath.Join(hostHome, ".ssh", "id_ed25519"))
	// Dangling symlink MUST be skipped cleanly without error.
	if err := os.Symlink(filepath.Join(storeDir, "does-not-exist"), filepath.Join(hostHome, ".ssh", "dangling.pub")); err != nil {
		t.Fatal(err)
	}

	sessionHome := filepath.Join(t.TempDir(), "session-home")
	if err := os.MkdirAll(sessionHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareGitAndSSHConfig(sessionHome, "/home/work", hostHome, []string{"/dev/repo"}); err != nil {
		t.Fatalf("prepareGitAndSSHConfig failed: %v", err)
	}

	wantCopied := map[string]string{
		filepath.Join(".config", "git", "config"):          "Symlink User",
		filepath.Join(".config", "git", "ignore"):          "*.tmp",
		filepath.Join(".config", "git", "attributes"):      "*.bin binary",
		filepath.Join(".config", "git", "allowed_signers"): "symlink@example.invalid",
		filepath.Join(".ssh", "id_ed25519.pub"):            "ssh-ed25519 AAAA",
		filepath.Join(".ssh", "known_hosts"):               "github.com ssh-ed25519",
	}
	for rel, needle := range wantCopied {
		dst := filepath.Join(sessionHome, rel)
		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatalf("expected copied file %s: %v", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("copied file %s must be a fresh regular file, got mode %v", rel, info.Mode())
		}
		body := readTestFileInDir(t, sessionHome, rel)
		if !strings.Contains(string(body), needle) {
			t.Fatalf("copied file %s content=%q, want substring %q", rel, string(body), needle)
		}
	}
	for _, forbidden := range []string{
		filepath.Join(".ssh", "id_ed25519"),
		filepath.Join(".ssh", "dangling.pub"),
	} {
		if _, err := os.Lstat(filepath.Join(sessionHome, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("file %s must not exist in session home, err=%v", forbidden, err)
		}
	}
}

func TestFinalB2FetchOptionAEmptyDeltaDetachedHeadNoRecurseSubmodulesAndExitCodes(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	// Build host repo with two commits so HEAD^ exists for ancestor/empty-delta testing.
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "fetch-b2-repo"))
	c1SHA, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "second.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "second.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "second"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "branch", "release"); err != nil {
		t.Fatal(err)
	}
	// Populate reflog with a previous branch switch so `@{-1}` resolves on host!
	if _, err := runGit(ctx, repo, "checkout", "release"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "main"); err != nil {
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
	runExec := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, errOut.String()
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	// 1. validateFetchBranchName rejects `@{-1}` and `@` with ExitUsage (2).
	for _, badBranch := range []string{"@{-1}", "@"} {
		if err := validateFetchBranchName(ctx, repo, badBranch); err == nil {
			t.Fatalf("validateFetchBranchName(%q) must fail", badBranch)
		} else if code := ExitCodeForError(err); code != ExitUsage {
			t.Fatalf("validateFetchBranchName(%q) exit=%d, want ExitUsage (%d): %v", badBranch, code, ExitUsage, err)
		}
	}

	onOut, err := runCLI("on", "f-opt-a", "--workspace", repo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v", err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// 2. Option A: checking out `release` inside session and running `work fetch` + `work fetch --force`
	// writes ONLY to `sess.Branch`, NEVER touching host's `release` branch!
	if _, err := runGit(ctx, sess.WorkspacePath, "checkout", "release"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "commit", "--allow-empty", "-m", "session release commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("fetch", "f-opt-a", "--json"); err != nil {
		t.Fatalf("fetch f-opt-a failed: %v", err)
	}
	// Host adds a host-only commit on `release`.
	if _, err := runGit(ctx, repo, "checkout", "release"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "--allow-empty", "-m", "host-only commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	// Session amends its commit and user runs `work fetch --force`.
	if _, err := runGit(ctx, sess.WorkspacePath, "commit", "--amend", "--allow-empty", "-m", "session release amended"); err != nil {
		t.Fatal(err)
	}
	amendedSHA, err := gitResolveCommit(ctx, sess.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	forceOut, err := runCLI("fetch", "f-opt-a", "--force", "--json")
	if err != nil {
		t.Fatalf("fetch f-opt-a --force failed: %v", err)
	}
	var forceRes fetchSessionOutput
	if err := json.Unmarshal([]byte(forceOut), &forceRes); err != nil {
		t.Fatal(err)
	}
	if forceRes.Repos[0].SourceBranch != "release" || forceRes.Repos[0].TargetBranch != sess.Branch || forceRes.Repos[0].Commit != amendedSHA {
		t.Fatalf("expected Option A fetch release -> %s (%s), got %+v", sess.Branch, amendedSHA, forceRes.Repos[0])
	}
	hostReleaseLog, err := runGit(ctx, repo, "log", "--format=%s", "release")
	if err != nil || !strings.Contains(hostReleaseLog, "host-only commit") {
		t.Fatalf("host release branch lost host-only commit! log=%q err=%v", hostReleaseLog, err)
	}

	// 3. Empty-delta ancestor branch (`git checkout -b earlier HEAD^`) creates explicit `--branch` on host.
	if _, err := runGit(ctx, sess.WorkspacePath, "checkout", "-b", "earlier", c1SHA); err != nil {
		t.Fatal(err)
	}
	earlierOut, err := runCLI("fetch", "f-opt-a", "--branch", "review/earlier", "--json")
	if err != nil {
		t.Fatalf("fetch ancestor branch failed: %v", err)
	}
	var earlierRes fetchSessionOutput
	if err := json.Unmarshal([]byte(earlierOut), &earlierRes); err != nil {
		t.Fatal(err)
	}
	if !earlierRes.Repos[0].Updated || earlierRes.Repos[0].Commit != c1SHA {
		t.Fatalf("expected ancestor fetch Updated=true Commit=%s, got %+v", c1SHA, earlierRes.Repos[0])
	}
	gotEarlierSHA, err := gitResolveCommit(ctx, repo, "refs/heads/review/earlier")
	if err != nil || gotEarlierSHA != c1SHA {
		t.Fatalf("host refs/heads/review/earlier = %q (err=%v), want %s", gotEarlierSHA, err, c1SHA)
	}

	// 4. Detached HEAD with new commits:
	// - Without `--branch`: refused with ExitPolicyRefused (7) + `--branch` hint (never silently drops commits!).
	// - With `--branch review/detached`: bundles HEAD cleanly and creates host branch!
	if _, err := runGit(ctx, sess.WorkspacePath, "checkout", "--detach", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sess.WorkspacePath, "commit", "--allow-empty", "-m", "detached work"); err != nil {
		t.Fatal(err)
	}
	detachedSHA, err := gitResolveCommit(ctx, sess.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, detErr := runCLI("fetch", "f-opt-a"); detErr == nil {
		t.Fatal("expected fetch with detached HEAD commits and no --branch to be refused")
	} else {
		if code := ExitCodeForError(detErr); code != ExitPolicyRefused {
			t.Fatalf("detached HEAD fetch exit=%d, want ExitPolicyRefused (%d): %v", code, ExitPolicyRefused, detErr)
		}
		if !strings.Contains(detErr.Error(), "--branch") {
			t.Fatalf("expected --branch guidance in detached HEAD error, got: %v", detErr)
		}
	}
	detOut, err := runCLI("fetch", "f-opt-a", "--branch", "review/detached", "--json")
	if err != nil {
		t.Fatalf("fetch detached HEAD with --branch failed: %v", err)
	}
	var detRes fetchSessionOutput
	if err := json.Unmarshal([]byte(detOut), &detRes); err != nil {
		t.Fatal(err)
	}
	if detRes.Repos[0].SourceBranch != "HEAD" || detRes.Repos[0].TargetBranch != "review/detached" || detRes.Repos[0].Commit != detachedSHA || !detRes.Repos[0].Updated {
		t.Fatalf("unexpected detached --branch fetch result: %+v", detRes.Repos[0])
	}
	if gotDet, err := gitResolveCommit(ctx, repo, "refs/heads/review/detached"); err != nil || gotDet != detachedSHA {
		t.Fatalf("host review/detached = %q (err=%v), want %s", gotDet, err, detachedSHA)
	}

	// 5. Typed 0-7 exit codes: RunEphemeral exit 125 -> ExitRuntimeUnavailable (5); git bundle exit 128 -> ExitInternal (1); `--branch @{-1}` -> ExitUsage (2).
	if code, _ := runExec("fetch", "f-opt-a", "--branch", "@{-1}", "--json"); code != ExitUsage {
		t.Fatalf("fetch --branch @{-1} exit=%d, want ExitUsage (%d)", code, ExitUsage)
	}

	fakeDocker.ephemeralHandler = func(_ context.Context, _ containerEphemeralSpec, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "No such image\n")
		return ExitError{Code: 125, Err: errors.New("exit 125")}
	}
	for _, subcmd := range [][]string{
		{"diff", "f-opt-a", "--json"},
		{"fetch", "f-opt-a", "--branch", "review/x", "--json"},
	} {
		code, errJSON := runExec(subcmd...)
		if code != ExitRuntimeUnavailable {
			t.Fatalf("%v exit=%d, want ExitRuntimeUnavailable (%d); stderr=%s", subcmd, code, ExitRuntimeUnavailable, errJSON)
		}
		var env ErrorEnvelope
		if err := json.Unmarshal([]byte(errJSON), &env); err != nil {
			t.Fatalf("%v invalid error JSON %q: %v", subcmd, errJSON, err)
		}
		if env.Error.Code != ErrCodeRuntimeUnavailable || env.Error.ExitCode != ExitRuntimeUnavailable {
			t.Fatalf("%v error envelope = %+v, want runtime_unavailable/5", subcmd, env.Error)
		}
	}

	// Also verify inspectSessionWorkspaceInSandbox (used by `work status`) maps exit 125 to ExitRuntimeUnavailable (5).
	if _, inspectErr := inspectSessionWorkspaceInSandbox(ctx, fakeDocker, defaultBuiltImage, sessionRecord{
		RepoPath:      sess.WorkspacePath,
		WorkspaceMode: workspaceModeWorktree,
		AttachedRepos: []attachedRepo{{Name: "repo", SourcePath: repo, WorktreePath: sess.WorkspacePath, Branch: sess.Branch}},
	}); inspectErr == nil {
		t.Fatal("expected inspectSessionWorkspaceInSandbox to fail on exit 125")
	} else if code := ExitCodeForError(inspectErr); code != ExitRuntimeUnavailable {
		t.Fatalf("inspectSessionWorkspaceInSandbox exit=%d, want ExitRuntimeUnavailable (%d): %v", code, ExitRuntimeUnavailable, inspectErr)
	}

	// Sandbox git bundle create exit 128 -> ExitInternal (1), never raw 128.
	fakeDocker.ephemeralHandler = func(_ context.Context, spec containerEphemeralSpec, stdout, stderr io.Writer) error {
		if len(spec.Command) > 0 && spec.Command[0] == "/bin/sh" {
			_, _ = io.WriteString(stdout, "CURRENT:main\nTIP:1111111111111111111111111111111111111111\nHAS_BASE:0\n")
			return nil
		}
		_, _ = io.WriteString(stderr, "fatal: bad object\n")
		return ExitError{Code: 128, Err: errors.New("exit 128")}
	}
	code128, errJSON128 := runExec("fetch", "f-opt-a", "--branch", "review/gitfail", "--json")
	if code128 != ExitInternal {
		t.Fatalf("sandbox git bundle exit 128 returned %d, want ExitInternal (%d); stderr=%s", code128, ExitInternal, errJSON128)
	}
	var env128 ErrorEnvelope
	if err := json.Unmarshal([]byte(errJSON128), &env128); err != nil {
		t.Fatalf("invalid error JSON %q: %v", errJSON128, err)
	}
	if env128.Error.Code != ErrCodeInternal || env128.Error.ExitCode != ExitInternal {
		t.Fatalf("sandbox git failure envelope = %+v, want internal_error/1", env128.Error)
	}

	// 6. Host `git fetch` passes `--no-recurse-submodules`, preventing recursive host submodule fetch.
	fakeDocker.ephemeralHandler = nil
	subRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "sub-src"))
	superRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "super-src"))
	if _, err := runGit(ctx, superRepo, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "sub"); err != nil {
		t.Fatalf("submodule add failed: %v", err)
	}
	if _, err := runGit(ctx, superRepo, "commit", "-m", "add submodule"); err != nil {
		t.Fatal(err)
	}
	// Advance subRepo so session can bump the submodule gitlink SHA.
	if err := os.WriteFile(filepath.Join(subRepo, "sub2.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, subRepo, "add", "sub2.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, subRepo, "commit", "-m", "sub v2"); err != nil {
		t.Fatal(err)
	}
	sub2SHA, err := gitResolveCommit(ctx, subRepo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Plant a trap uploadpack on host's submodule config that writes a marker if host git fetch recurses.
	trapMarker := filepath.Join(t.TempDir(), "host-submod-recursed")
	trapScript := filepath.Join(t.TempDir(), "trap-uploadpack.sh")
	if err := os.WriteFile(trapScript, []byte("echo pwn > \""+trapMarker+"\"\nexec git-upload-pack \"$@\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, filepath.Join(superRepo, ".git", "modules", "sub"), "config", "remote.origin.uploadpack", "sh "+trapScript); err != nil {
		t.Fatal(err)
	}

	subSessOut, err := runCLI("on", "submod-fetch", "--workspace", superRepo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on superRepo failed: %v", err)
	}
	var subSess sessionJSONOutput
	if err := json.Unmarshal([]byte(subSessOut), &subSess); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, subSess.WorkspacePath, "update-index", "--cacheinfo", "160000,"+sub2SHA+",sub"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, subSess.WorkspacePath, "commit", "-m", "bump sub gitlink"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("fetch", "submod-fetch", "--json"); err != nil {
		t.Fatalf("work fetch submod-fetch failed: %v", err)
	}
	if _, err := os.Stat(trapMarker); !os.IsNotExist(err) {
		t.Fatalf("host git fetch recursed into submodule! marker stat err=%v", err)
	}
}
