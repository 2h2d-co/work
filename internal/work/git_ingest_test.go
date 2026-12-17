package work

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func setupIsolatedGitEnv(t *testing.T) {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("XDG_CONFIG_HOME", xdg)
}

func initTestRepo(t *testing.T, dir string) string {
	t.Helper()
	setupIsolatedGitEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	ctx := context.Background()
	if _, err := runGit(ctx, dir, "init", "-b", "main"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGit(ctx, dir, "config", "user.name", "Test User"); err != nil {
		t.Fatalf("git config user.name: %v", err)
	}
	if _, err := runGit(ctx, dir, "config", "user.email", "test@example.com"); err != nil {
		t.Fatalf("git config user.email: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello v1\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if _, err := runGit(ctx, dir, "add", "hello.txt"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGit(ctx, dir, "commit", "-m", "initial"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	sha, err := gitResolveCommit(ctx, dir, "HEAD")
	if err != nil {
		t.Fatalf("resolve HEAD: %v", err)
	}
	return sha
}

func TestObjectsOnlyIngestionHostileSource(t *testing.T) {
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "hostile-src")
	baseSHA := initTestRepo(t, srcRepo)

	canary := filepath.Join(tmp, "canary-executed")

	// Plant hostile hooks in source .git/hooks/.
	hookScript := "#!/bin/sh\ntouch '" + canary + "'\n"
	hooksDir := filepath.Join(srcRepo, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	hooksRoot, err := os.OpenRoot(hooksDir)
	if err != nil {
		t.Fatalf("open hooksRoot: %v", err)
	}
	defer func() { _ = hooksRoot.Close() }()
	for _, hookName := range []string{"post-checkout", "pre-commit", "reference-transaction"} {
		if err := os.WriteFile(filepath.Join(hooksDir, hookName), []byte(hookScript), 0o600); err != nil {
			t.Fatalf("write hook %s: %v", hookName, err)
		}
		if err := hooksRoot.Chmod(hookName, 0o700); err != nil {
			t.Fatalf("chmod hook %s: %v", hookName, err)
		}
	}

	// Plant hostile .git/config entries, ext:: remote, Git 2.52 [hook], filter driver, and safe origin remote.
	hostileConfig := `[core]
	repositoryformatversion = 0
	filemode = true
	bare = false
	fsmonitor = touch ` + canary + `
	sshCommand = touch ` + canary + `
	hooksPath = ` + filepath.Join(srcRepo, ".git", "hooks") + `
[user]
	name = Safe Author
	email = safe@example.com
[hook "evil=1"]
	command = touch ` + canary + `
	event = post-checkout
[filter "evil"]
	clean = touch ` + canary + `
	smudge = touch ` + canary + `
[remote "origin"]
	url = https://github.com/example-org/demo.git
[remote "evil"]
	url = ext::sh -c 'touch ` + canary + `'
`
	if err := os.WriteFile(filepath.Join(srcRepo, ".git", "config"), []byte(hostileConfig), 0o600); err != nil {
		t.Fatalf("write hostile config: %v", err)
	}

	// Plant a replace ref and hostile .git/modules/ tree.
	replaceDir := filepath.Join(srcRepo, ".git", "refs", "replace")
	if err := os.MkdirAll(replaceDir, 0o700); err != nil {
		t.Fatalf("mkdir replace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(replaceDir, baseSHA), []byte(baseSHA+"\n"), 0o600); err != nil {
		t.Fatalf("write replace ref: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcRepo, ".git", "modules", "sub", "hooks"), 0o700); err != nil {
		t.Fatalf("mkdir modules: %v", err)
	}

	// Plant regular .env and symlinked .env.secret for --copy-env test.
	if err := os.WriteFile(filepath.Join(srcRepo, ".env"), []byte("API=1\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	outsideSecret := filepath.Join(tmp, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("SECRET"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(srcRepo, ".env.secret")); err != nil {
		t.Fatalf("symlink .env.secret: %v", err)
	}

	stageRepo := filepath.Join(tmp, "staged-workspace")
	reviewDir := filepath.Join(tmp, "review")
	repo, err := ingestPrivateRepo(context.Background(), ingestRepoOptions{
		SourceRepo: srcRepo,
		RelPath:    ".",
		RepoName:   "demo",
		StageRepo:  stageRepo,
		ReviewDir:  reviewDir,
		Branch:     "work/demo",
		CopyEnv:    true,
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo: %v", err)
	}
	if repo.BaseCommit != baseSHA {
		t.Fatalf("BaseCommit = %q, want %q", repo.BaseCommit, baseSHA)
	}

	// Verify ZERO hostile commands ran.
	if _, err := os.Lstat(canary); !os.IsNotExist(err) {
		t.Fatalf("HOSTILE HOOK OR CONFIG EXECUTED: canary %s exists!", canary)
	}

	// Verify staged .git has clean config (preserves identity + safe origin, drops evil entries).
	stageRoot, err := os.OpenRoot(stageRepo)
	if err != nil {
		t.Fatalf("open stageRoot: %v", err)
	}
	defer func() { _ = stageRoot.Close() }()
	cfgBytes, err := stageRoot.ReadFile(filepath.Join(".git", "config"))
	if err != nil {
		t.Fatalf("read staged config: %v", err)
	}
	cfgText := string(cfgBytes)
	for _, want := range []string{"Safe Author", "safe@example.com", "https://github.com/example-org/demo.git"} {
		if !strings.Contains(cfgText, want) {
			t.Errorf("staged .git/config missing expected %q:\n%s", want, cfgText)
		}
	}
	for _, forbid := range []string{"fsmonitor", "sshCommand", "hooksPath", "ext::", "evil", "filter"} {
		if strings.Contains(cfgText, forbid) {
			t.Errorf("staged .git/config must not contain %q:\n%s", forbid, cfgText)
		}
	}

	// Verify ZERO hooks, modules, or replace refs copied.
	for _, absent := range []string{
		filepath.Join(stageRepo, ".git", "hooks", "post-checkout"),
		filepath.Join(stageRepo, ".git", "modules"),
		filepath.Join(stageRepo, ".git", "refs", "replace"),
	} {
		if _, err := os.Lstat(absent); !os.IsNotExist(err) {
			t.Errorf("staged repo must not contain %s", absent)
		}
	}

	// Verify review bare repo was initialized with BaseCommit.
	reviewRepo := filepath.Join(reviewDir, repo.ReviewRepoKey+".git")
	gotBase, err := runGit(context.Background(), reviewRepo, "rev-parse", "refs/work-base/commit")
	if err != nil || gotBase != baseSHA {
		t.Fatalf("review repo base commit = %q (err=%v), want %q", gotBase, err, baseSHA)
	}

	// Verify .env copied, symlinked .env.secret skipped.
	if _, err := os.Stat(filepath.Join(stageRepo, ".env")); err != nil {
		t.Errorf("expected .env to be copied: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stageRepo, ".env.secret")); !os.IsNotExist(err) {
		t.Errorf("symlinked .env.secret must not be copied")
	}
}

func TestValidateSourceGitRepoRejectsPointerSymlinkAndBare(t *testing.T) {
	tmp := t.TempDir()
	setupIsolatedGitEnv(t)

	// 1. Spoofed .git gitdir pointer file.
	ptrRepo := filepath.Join(tmp, "ptr-repo")
	if err := os.MkdirAll(ptrRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ptrRepo, ".git"), []byte("gitdir: /etc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSourceGitRepo(ptrRepo); err == nil {
		t.Errorf("expected gitdir pointer .git file to be rejected")
	}

	// 2. Symlinked .git directory.
	realRepo := filepath.Join(tmp, "real-repo")
	initTestRepo(t, realRepo)
	symRepo := filepath.Join(tmp, "sym-repo")
	if err := os.MkdirAll(symRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(realRepo, ".git"), filepath.Join(symRepo, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := validateSourceGitRepo(symRepo); err == nil {
		t.Errorf("expected symlinked .git to be rejected")
	}

	// 3. Bare repository.
	bareRepo := filepath.Join(tmp, "bare.git")
	if err := os.MkdirAll(bareRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), bareRepo, "init", "--bare"); err != nil {
		t.Fatal(err)
	}
	if err := validateSourceGitRepo(bareRepo); err == nil {
		t.Errorf("expected bare repo to be rejected")
	}
	if _, err := detectWorkspaceTarget(bareRepo, false); err == nil {
		t.Errorf("expected detectWorkspaceTarget to reject bare repo")
	}

	// 4. Inside .git directory.
	if _, err := detectWorkspaceTarget(filepath.Join(realRepo, ".git"), false); err == nil {
		t.Errorf("expected detectWorkspaceTarget to reject .git directory")
	}
}

func TestObjectsOnlyIngestionAlternatesFallback(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin")
	baseSHA := initTestRepo(t, origin)

	shared := filepath.Join(tmp, "shared-alt")
	if _, err := runGit(context.Background(), tmp, "-c", "protocol.file.allow=always", "clone", "--shared", origin, shared); err != nil {
		t.Fatalf("git clone --shared: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(shared, ".git", "objects", "info", "alternates")); err != nil {
		t.Fatalf("expected alternates file in shared clone: %v", err)
	}

	stageRepo := filepath.Join(tmp, "staged")
	reviewDir := filepath.Join(tmp, "review")
	repo, err := ingestPrivateRepo(context.Background(), ingestRepoOptions{
		SourceRepo: shared,
		RelPath:    ".",
		RepoName:   "shared",
		StageRepo:  stageRepo,
		ReviewDir:  reviewDir,
		Branch:     "work/shared",
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo with alternates: %v", err)
	}
	if repo.BaseCommit != baseSHA {
		t.Fatalf("BaseCommit = %q, want %q", repo.BaseCommit, baseSHA)
	}
	if _, err := os.Lstat(filepath.Join(stageRepo, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("staged repo must NOT copy objects/info/alternates")
	}
	stageRoot, err := os.OpenRoot(stageRepo)
	if err != nil {
		t.Fatalf("open stageRoot: %v", err)
	}
	defer func() { _ = stageRoot.Close() }()
	content, err := stageRoot.ReadFile("hello.txt")
	if err != nil || string(content) != "hello v1\n" {
		t.Fatalf("staged hello.txt = %q (err=%v), want hello v1", string(content), err)
	}
}

func TestIngestRejectsShallowAndPromisorRepos(t *testing.T) {
	ctx := context.Background()

	t.Run("shallow clone", func(t *testing.T) {
		tmp := t.TempDir()
		srcRepo := filepath.Join(tmp, "src")
		baseSHA := initTestRepo(t, srcRepo)
		if err := os.WriteFile(filepath.Join(srcRepo, ".git", "shallow"), []byte(baseSHA+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ingestPrivateRepo(ctx, ingestRepoOptions{
			SourceRepo: srcRepo,
			RelPath:    ".",
			RepoName:   "shallow-demo",
			StageRepo:  filepath.Join(tmp, "stage"),
			ReviewDir:  filepath.Join(tmp, "review"),
			Branch:     "work/shallow",
		})
		if err == nil {
			t.Fatalf("expected shallow repo to be rejected")
		}
		if ExitCodeForError(err) != ExitPrepFailed {
			t.Errorf("exit code = %d, want %d (%v)", ExitCodeForError(err), ExitPrepFailed, err)
		}
		if !strings.Contains(err.Error(), "git fetch --unshallow") {
			t.Errorf("expected actionable unshallow guidance, got: %v", err)
		}
	})

	t.Run("promisor packfile", func(t *testing.T) {
		tmp := t.TempDir()
		srcRepo := filepath.Join(tmp, "src")
		initTestRepo(t, srcRepo)
		packDir := filepath.Join(srcRepo, ".git", "objects", "pack")
		if err := os.MkdirAll(packDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(packDir, "pack-deadbeef.promisor"), []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ingestPrivateRepo(ctx, ingestRepoOptions{
			SourceRepo: srcRepo,
			RelPath:    ".",
			RepoName:   "promisor-pack",
			StageRepo:  filepath.Join(tmp, "stage"),
			ReviewDir:  filepath.Join(tmp, "review"),
			Branch:     "work/promisor",
		})
		if err == nil || ExitCodeForError(err) != ExitPrepFailed {
			t.Fatalf("expected ExitPrepFailed for promisor packfile, got %v (code=%d)", err, ExitCodeForError(err))
		}
	})

	t.Run("promisor config", func(t *testing.T) {
		tmp := t.TempDir()
		srcRepo := filepath.Join(tmp, "src")
		initTestRepo(t, srcRepo)
		if _, err := runGit(ctx, srcRepo, "config", "remote.origin.promisor", "true"); err != nil {
			t.Fatal(err)
		}
		_, err := ingestPrivateRepo(ctx, ingestRepoOptions{
			SourceRepo: srcRepo,
			RelPath:    ".",
			RepoName:   "promisor-cfg",
			StageRepo:  filepath.Join(tmp, "stage"),
			ReviewDir:  filepath.Join(tmp, "review"),
			Branch:     "work/promisor-cfg",
		})
		if err == nil || ExitCodeForError(err) != ExitPrepFailed {
			t.Fatalf("expected ExitPrepFailed for promisor=true config, got %v (code=%d)", err, ExitCodeForError(err))
		}
	})
}

func TestBuildCleanPrivateGitConfigQuotingAndHardenedArgs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	setupIsolatedGitEnv(t)

	// Verify defense-in-depth flags in hardenedGitArgs.
	hArgs := hardenedGitArgs("status")
	for _, want := range []string{"gc.auto=0", "maintenance.auto=false", "credential.helper="} {
		if !slices.Contains(hArgs, want) {
			t.Errorf("hardenedGitArgs missing %q: %v", want, hArgs)
		}
	}

	srcCfg := filepath.Join(tmp, "src.config")
	rawCfg := `[user]
	name = "Alice \"Boss\" \\ #1 ; dev"
	email = "alice@example.com"
[remote "origin"]
	url = "https://github.com/example-org/demo.git"
`
	if err := os.WriteFile(srcCfg, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	clean := buildCleanPrivateGitConfig(ctx, srcCfg)
	dstCfg := filepath.Join(tmp, "dst.config")
	if err := os.WriteFile(dstCfg, []byte(clean), 0o600); err != nil {
		t.Fatal(err)
	}
	gotName, err := runGit(ctx, "", "config", "--no-includes", "--file", dstCfg, "--get", "user.name")
	if err != nil {
		t.Fatalf("read clean config user.name: %v\nconfig:\n%s", err, clean)
	}
	wantName := `Alice "Boss" \ #1 ; dev`
	if gotName != wantName {
		t.Fatalf("round-tripped user.name = %q, want %q", gotName, wantName)
	}

	// Control characters must be rejected.
	for _, bad := range []string{"bad\x1bval", "bad\x00val", "bad\nval", "bad\rval", "bad\x7fval"} {
		if isSafeGitConfigValue(bad) {
			t.Errorf("expected isSafeGitConfigValue(%q) == false", bad)
		}
	}
}

func TestPrepareGitAndSSHConfigValidatesPubKeysAndRejectsSymlinks(t *testing.T) {
	tmp := t.TempDir()
	hostHome := filepath.Join(tmp, "host-home")
	hostSSH := filepath.Join(hostHome, ".ssh")
	if err := os.MkdirAll(hostSSH, 0o700); err != nil {
		t.Fatal(err)
	}

	validBlob := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	privateKeyContent := "-----BEGIN " + "OPENSSH PRIVATE KEY-----\nSUPERSECRETKEYMATERIAL\n-----END " + "OPENSSH PRIVATE KEY-----\n"

	privPath := filepath.Join(hostSSH, "id_ed25519")
	if err := os.WriteFile(privPath, []byte(privateKeyContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid public keys of all supported types.
	validPubs := map[string]string{
		"id_ed25519.pub":  "ssh-ed25519 " + validBlob + " user@host\n",
		"id_rsa.pub":      "ssh-rsa " + validBlob + " rsa@host\n",
		"id_ecdsa.pub":    "ecdsa-sha2-nistp256 " + validBlob + "\n",
		"id_sk_ed.pub":    "sk-ssh-ed25519@openssh.com " + validBlob + "\n",
		"id_sk_ecdsa.pub": "sk-ecdsa-sha2-nistp256@openssh.com " + validBlob + "\n",
	}
	for name, content := range validPubs {
		if err := os.WriteFile(filepath.Join(hostSSH, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hostSSH, "known_hosts"), []byte("github.com ssh-ed25519 "+validBlob+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Adversarial entries that MUST NOT be copied.
	if err := os.Symlink(privPath, filepath.Join(hostSSH, "symlink_priv.pub")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSSH, "private_in_pub.pub"), []byte(privateKeyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSSH, "multiline.pub"), []byte("ssh-ed25519 "+validBlob+"\nsecond-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSSH, "bad_b64.pub"), []byte("ssh-ed25519 !!!not-base64!!!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSSH, "bad_type.pub"), []byte("unknown-type "+validBlob+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionHome := filepath.Join(tmp, "session-home")
	if err := os.MkdirAll(sessionHome, 0o700); err != nil {
		t.Fatal(err)
	}
	homeRoot, err := os.OpenRoot(sessionHome)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = homeRoot.Close() }()

	if _, err := prepareGitAndSSHConfigInRoot(homeRoot, "/home/work", hostHome, nil); err != nil {
		t.Fatalf("prepareGitAndSSHConfigInRoot: %v", err)
	}

	dstSSH := filepath.Join(sessionHome, ".ssh")
	for name := range validPubs {
		if _, err := os.Lstat(filepath.Join(dstSSH, name)); err != nil {
			t.Errorf("expected valid public key %s to be copied: %v", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dstSSH, "known_hosts")); err != nil {
		t.Errorf("expected known_hosts to be copied: %v", err)
	}
	for _, rejected := range []string{"id_ed25519", "symlink_priv.pub", "private_in_pub.pub", "multiline.pub", "bad_b64.pub", "bad_type.pub"} {
		if _, err := os.Lstat(filepath.Join(dstSSH, rejected)); !os.IsNotExist(err) {
			t.Errorf("expected %s NOT to be copied into session .ssh", rejected)
		}
	}

	// Symlinked known_hosts -> private key must also be rejected.
	hostHome2 := filepath.Join(tmp, "host-home-2")
	hostSSH2 := filepath.Join(hostHome2, ".ssh")
	if err := os.MkdirAll(hostSSH2, 0o700); err != nil {
		t.Fatal(err)
	}
	priv2 := filepath.Join(hostSSH2, "id_ed25519")
	if err := os.WriteFile(priv2, []byte(privateKeyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(priv2, filepath.Join(hostSSH2, "known_hosts")); err != nil {
		t.Fatal(err)
	}
	sessionHome2 := filepath.Join(tmp, "session-home-2")
	if err := os.MkdirAll(sessionHome2, 0o700); err != nil {
		t.Fatal(err)
	}
	homeRoot2, err := os.OpenRoot(sessionHome2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = homeRoot2.Close() }()
	if _, err := prepareGitAndSSHConfigInRoot(homeRoot2, "/home/work", hostHome2, nil); err != nil {
		t.Fatalf("prepareGitAndSSHConfigInRoot (symlink known_hosts): %v", err)
	}
	if _, err := os.Lstat(filepath.Join(sessionHome2, ".ssh", "known_hosts")); !os.IsNotExist(err) {
		t.Errorf("symlinked known_hosts must NOT be copied")
	}
}

func TestSanitizeGitConfigStripsCredentialsAndEmptyHookNeutralized(t *testing.T) {
	// 1. sanitizeGitConfig strips http.*, credential.*, include*, and url.* sections.
	raw := "[user]\n\tname = Dev\n[http]\n\textraHeader = Authorization: Bearer secret-tok\n[credential]\n\thelper = store\n[include]\n\tpath = ~/.secret-git\n"
	sanitized, _ := sanitizeGitConfig(raw, "/Users/dev", "/home/work")
	if !strings.Contains(sanitized, "name = Dev") {
		t.Errorf("expected [user] preserved, got:\n%s", sanitized)
	}
	for _, forbidden := range []string{"secret-tok", "extraHeader", "credential", "include", ".secret-git"} {
		if strings.Contains(sanitized, forbidden) {
			t.Errorf("expected %q stripped from sanitized .gitconfig, got:\n%s", forbidden, sanitized)
		}
	}

	// 2. isSafeGitRemoteURL rejects credential-bearing HTTP(S) URLs while allowing SSH.
	if isSafeGitRemoteURL("https://user:" + "example-pw" + "@example.invalid/org/repo.git") {
		t.Errorf("expected https userinfo remote URL to be rejected")
	}
	if isSafeGitRemoteURL("https://fixture-token" + "@example.invalid/org/repo.git") {
		t.Errorf("expected https token remote URL to be rejected")
	}
	if !isSafeGitRemoteURL("ssh://git@example.invalid/org/repo.git") {
		t.Errorf("expected ssh://git@ remote URL to be allowed")
	}
	if isSafeGitRemoteURL("ssh://git:" + "example-pw" + "@example.invalid/org/repo.git") {
		t.Errorf("expected ssh://git:pw@ remote URL to be rejected")
	}

	// 3. Empty-subsection [hook ""] (hook..command) MUST be neutralized.
	kvs, err := buildGitNeutralizeConfigEntries([]string{"hook..command", "hook..event"})
	if err != nil {
		t.Fatalf("buildGitNeutralizeConfigEntries: %v", err)
	}
	var foundCmd bool
	for _, kv := range kvs {
		if kv.Key == "hook..command" && kv.Value == "" {
			foundCmd = true
		}
	}
	if !foundCmd {
		t.Fatalf("expected hook..command neutralization entry, got %+v", kvs)
	}

	// 4. validateBaseRef rejects leading '-' and control chars with ExitUsage.
	for _, bad := range []string{"--all", "-q", "main\nfoo"} {
		err := validateBaseRef(bad)
		if err == nil || ExitCodeForError(err) != ExitUsage {
			t.Errorf("validateBaseRef(%q) = %v (exit %d), want ExitUsage", bad, err, ExitCodeForError(err))
		}
	}
}
