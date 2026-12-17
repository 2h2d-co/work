package work

import (
	"context"
	"os"
	"path/filepath"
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
