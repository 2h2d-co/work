package work

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProjectKeyForPathMatchesPiSessionKey(t *testing.T) {
	got := projectKeyForPath("/Users/kaan/dev/kaanozdokmeci/www-2h2d-co")
	want := "--Users-kaan-dev-kaanozdokmeci-www-2h2d-co--"
	if got != want {
		t.Fatalf("project key = %q, want %q", got, want)
	}
}

func TestSingleRepoLazyWorktreeAndCleanup(t *testing.T) {
	ctx := context.Background()
	source := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(source, ".env"), []byte("API_KEY=local\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	target, err := detectWorkspaceTarget(ctx, source, false)
	if err != nil {
		t.Fatal(err)
	}
	if target.Mode != workspaceModeWorktree {
		t.Fatalf("mode = %q, want worktree", target.Mode)
	}

	stateRoot := filepath.Join(t.TempDir(), "state")
	cfg := testRepositoryConfig(stateRoot)
	session, _, sessionRoot, err := materializeSessionWorkspace(
		ctx, cfg, ProjectConfig{}, target,
		sessionCreateOptions{Name: "Fix Auth", CopyEnv: true},
		runtimeDocker, "debian:13-slim", "/bin/bash",
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSessionArtifacts(ctx, session, sessionRoot)

	if session.ContainerProjectPath != "/dev/source" {
		t.Fatalf("container path = %q, want /dev/source", session.ContainerProjectPath)
	}
	if session.ContainerHome != "/home/work" {
		t.Fatalf("container home = %q, want /home/work", session.ContainerHome)
	}
	if !strings.HasPrefix(session.Branch, "work/fix-auth-") {
		t.Fatalf("branch = %q, want work/fix-auth-*", session.Branch)
	}
	if len(session.AttachedRepos) != 1 {
		t.Fatalf("attached repos = %+v, want 1", session.AttachedRepos)
	}

	// Verify .env was copied and worktree is a real linked worktree pointing at source .git.
	envData, err := os.ReadFile(filepath.Join(session.RepoPath, ".env"))
	if err != nil || string(envData) != "API_KEY=local\n" {
		t.Fatalf("copied .env = %q, %v", string(envData), err)
	}
	dotGit, err := os.ReadFile(filepath.Join(session.RepoPath, ".git"))
	if err != nil || !strings.Contains(string(dotGit), session.AttachedRepos[0].GitDir) {
		t.Fatalf("worktree .git file = %q, want gitdir containing %q", string(dotGit), session.AttachedRepos[0].GitDir)
	}
	gotBranch, err := runGit(ctx, session.RepoPath, "branch", "--show-current")
	if err != nil || gotBranch != session.Branch {
		t.Fatalf("worktree branch = %q (%v), want %q", gotBranch, err, session.Branch)
	}

	// Clean removal via removeLinkedWorktree.
	if err := removeLinkedWorktree(ctx, session.AttachedRepos[0].SourcePath, session.AttachedRepos[0].WorktreePath); err != nil {
		t.Fatal(err)
	}
	wtList, err := runGit(ctx, source, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wtList, session.RepoPath) {
		t.Fatalf("worktree still registered after remove:\n%s", wtList)
	}
}

func TestWholeWorkspaceLazyMaterializationAndAttach(t *testing.T) {
	ctx := context.Background()
	wsRoot := filepath.Join(t.TempDir(), "my-org")
	if err := os.MkdirAll(filepath.Join(wsRoot, ".pi"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "AGENTS.md"), []byte("# Workspace rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".pi", "settings.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, "node_modules", "bigpkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "node_modules", "bigpkg", "index.js"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create 5 child git repos (> lazyAutoAttachRepoLimit of 4).
	for _, repoName := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, repoName))
	}

	target, err := detectWorkspaceTarget(ctx, wsRoot, false)
	if err != nil {
		t.Fatal(err)
	}
	if target.Mode != workspaceModeWorkspace {
		t.Fatalf("mode = %q, want workspace", target.Mode)
	}

	stateRoot := filepath.Join(t.TempDir(), "state")
	cfg := testRepositoryConfig(stateRoot)
	session, _, sessionRoot, err := materializeSessionWorkspace(
		ctx, cfg, ProjectConfig{}, target,
		sessionCreateOptions{Name: "lazy-ws"},
		runtimeDocker, "debian:13-slim", "/bin/bash",
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSessionArtifacts(ctx, session, sessionRoot)

	if session.ContainerProjectPath != "/dev/my-org" {
		t.Fatalf("container path = %q, want /dev/my-org", session.ContainerProjectPath)
	}
	// Because there are 5 repos (> 4) and --repos was omitted, 0 repos should be attached up front!
	if len(session.AttachedRepos) != 0 {
		t.Fatalf("expected 0 lazily attached repos for 5-repo workspace, got %+v", session.AttachedRepos)
	}
	// Control files copied, heavy node_modules skipped, child repos not copied.
	if _, err := os.Stat(filepath.Join(session.RepoPath, "AGENTS.md")); err != nil {
		t.Fatalf("AGENTS.md missing from session workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(session.RepoPath, ".pi", "settings.json")); err != nil {
		t.Fatalf(".pi/settings.json missing from session workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(session.RepoPath, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("node_modules should not be copied into session workspace")
	}
	if _, err := os.Stat(filepath.Join(session.RepoPath, "alpha")); !os.IsNotExist(err) {
		t.Fatalf("child repo alpha should not exist before attach")
	}

	// Lazily attach alpha and beta.
	newly, err := attachReposToSession(ctx, &session, []string{"alpha", "beta"}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(newly) != 2 || len(session.AttachedRepos) != 2 {
		t.Fatalf("attached = %d / total = %d, want 2/2", len(newly), len(session.AttachedRepos))
	}

	// Re-attaching alpha is idempotent.
	again, err := attachReposToSession(ctx, &session, []string{"alpha"}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("expected idempotent re-attach to return 0, got %d", len(again))
	}

	// Verify alpha worktree works natively with git.
	statusOut, err := runGit(ctx, filepath.Join(session.RepoPath, "alpha"), "status", "--porcelain")
	if err != nil || statusOut != "" {
		t.Fatalf("alpha worktree status = %q (%v)", statusOut, err)
	}
}

func TestWholeWorkspaceAutoAttachesSmallWorkspace(t *testing.T) {
	ctx := context.Background()
	wsRoot := filepath.Join(t.TempDir(), "small-ws")
	for _, repoName := range []string{"api", "web"} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, repoName))
	}

	target, err := detectWorkspaceTarget(ctx, wsRoot, false)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(t.TempDir(), "state")
	session, _, sessionRoot, err := materializeSessionWorkspace(
		ctx, testRepositoryConfig(stateRoot), ProjectConfig{}, target,
		sessionCreateOptions{Name: "small"},
		runtimeDocker, "debian:13-slim", "/bin/bash",
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSessionArtifacts(ctx, session, sessionRoot)

	if len(session.AttachedRepos) != 2 {
		t.Fatalf("expected 2 auto-attached repos for small workspace, got %+v", session.AttachedRepos)
	}
}

func TestPrepareSessionHomeAndHostCaches(t *testing.T) {
	hostHome := filepath.Join(t.TempDir(), "host-home")
	sessionHome := filepath.Join(t.TempDir(), "session-home")
	if err := os.MkdirAll(hostHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sessionHome, 0o700); err != nil {
		t.Fatal(err)
	}

	// Seed host gitconfig, ~/.config/git, ~/.pi/agent (with sessions & notes-telemetry), and caches.
	if err := os.WriteFile(filepath.Join(hostHome, ".gitconfig"), []byte("[user]\n\tname = Test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(hostHome, ".config", "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	piKey := projectKeyForPath("/dev/my-org")
	for _, dir := range []string{
		filepath.Join(hostHome, ".pi", "agent", "sessions", piKey),
		filepath.Join(hostHome, ".pi", "agent", "sessions", "--other-project--"),
		filepath.Join(hostHome, ".pi", "agent", "notes-telemetry", piKey),
		filepath.Join(hostHome, ".npm"),
		filepath.Join(hostHome, ".cache", "uv"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hostHome, ".pi", "agent", "settings.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostHome, ".pi", "agent", "sessions", "--other-project--", "secret.jsonl"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	mounts, overrides, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", "/dev/my-org", hostHome, []string{"/dev/my-org"})
	if err != nil {
		t.Fatal(err)
	}
	if len(overrides) == 0 {
		t.Fatal("expected git config overrides")
	}
	// settings.json and sanitized .gitconfig copied, other project's sessions NOT copied!
	if _, err := os.Stat(filepath.Join(sessionHome, ".gitconfig")); err != nil {
		t.Fatalf(".gitconfig was not copied into session home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".config", "git")); err != nil {
		t.Fatalf(".config/git was not created in session home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".pi", "agent", "settings.json")); err != nil {
		t.Fatalf("settings.json was not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionHome, ".pi", "agent", "sessions", "--other-project--")); !os.IsNotExist(err) {
		t.Fatal("other project's Pi sessions must not be copied into session home")
	}

	hasMount := func(target string, ro bool) bool {
		for _, m := range mounts {
			if m.Target == target && m.ReadOnly == ro {
				return true
			}
		}
		return false
	}
	if !hasMount("/home/work/.pi/agent/sessions/"+piKey, false) {
		t.Fatalf("missing scoped Pi sessions mount: %+v", mounts)
	}
	if !hasMount("/home/work/.pi/agent/notes-telemetry/"+piKey, false) {
		t.Fatalf("missing scoped Pi notes-telemetry mount: %+v", mounts)
	}

	cacheMounts, cacheEnv := discoverHostCacheMounts(hostHome, "", "", "linux")
	if len(cacheMounts) < 2 {
		t.Fatalf("expected npm and uv cache mounts, got %+v", cacheMounts)
	}
	if !slices.Contains(cacheEnv, "XDG_CACHE_HOME=/cache") ||
		!slices.Contains(cacheEnv, "NPM_CONFIG_CACHE=/cache/npm") ||
		!slices.Contains(cacheEnv, "UV_CACHE_DIR=/cache/uv") ||
		!slices.Contains(cacheEnv, "UV_LINK_MODE=copy") {
		t.Fatalf("unexpected cache env: %+v", cacheEnv)
	}
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	return initTestGitRepoAt(t, filepath.Join(t.TempDir(), "source"))
}

func initTestGitRepoAt(t *testing.T, repo string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()
	if _, err := runGit(ctx, "", "init", "-b", "main", repo); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"config", "user.name", "work tests"},
		{"config", "user.email", "work-tests@example.invalid"},
		{"config", "commit.gpgsign", "false"},
	} {
		if _, err := runGit(ctx, repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	root, err := runGit(ctx, repo, "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := evalSymlinksOrAbs(root)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func testRepositoryConfig(stateRoot string) *Config {
	return &Config{
		Container: ContainerConfig{
			Runtime:       runtimeDocker,
			BaseImage:     "debian:13-slim",
			Shell:         "/bin/bash",
			CanonicalRoot: "/dev",
			Home:          "/home/work",
			SSH:           true,
			ReadOnlyRoot:  true,
		},
		State: StateConfig{Root: stateRoot},
	}
}
