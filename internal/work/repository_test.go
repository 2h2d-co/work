package work

import (
	"context"
	"os"
	"path/filepath"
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

func TestCreateRepositorySessionClonesCleanProject(t *testing.T) {
	ctx := context.Background()
	source := initTestGitRepo(t)
	originURL := "git@example.com:2h2d/work-test.git"
	if _, err := runGit(ctx, source, "remote", "add", "origin", originURL); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(source, "nested")
	if err := os.Mkdir(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)

	stateRoot := filepath.Join(t.TempDir(), "state")
	cfg := testRepositoryConfig(stateRoot)
	session, err := createRepositorySession(ctx, cfg, "feature")
	if err != nil {
		t.Fatal(err)
	}

	if session.Name != "feature" {
		t.Fatalf("session name = %q, want feature", session.Name)
	}
	if session.Branch != "main" {
		t.Fatalf("session branch = %q, want main", session.Branch)
	}
	if session.Status != sessionStatusCloned {
		t.Fatalf("session status = %q, want %q", session.Status, sessionStatusCloned)
	}
	if session.ContainerProjectPath != source {
		t.Fatalf("container project path = %q, want %q", session.ContainerProjectPath, source)
	}
	wantRepoPath := filepath.Join(stateRoot, projectKeyForPath(source), session.ID, "repo")
	if session.RepoPath != wantRepoPath {
		t.Fatalf("repo path = %q, want %q", session.RepoPath, wantRepoPath)
	}
	assertPrivatePath(t, filepath.Dir(session.RepoPath), true, 0o700)
	assertPrivatePath(t, session.HomePath, true, 0o700)
	assertPrivatePath(t, session.LogsPath, true, 0o700)

	cloneRoot, err := runGit(ctx, session.RepoPath, "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	canonicalRepoPath, err := filepath.EvalSymlinks(session.RepoPath)
	if err != nil {
		t.Fatal(err)
	}
	if cloneRoot != canonicalRepoPath {
		t.Fatalf("clone root = %q, want %q", cloneRoot, canonicalRepoPath)
	}
	cloneBranch, err := runGit(ctx, session.RepoPath, "branch", "--show-current")
	if err != nil {
		t.Fatal(err)
	}
	if cloneBranch != "main" {
		t.Fatalf("clone branch = %q, want main", cloneBranch)
	}
	if _, err := os.Stat(filepath.Join(session.RepoPath, "README.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(session.RepoPath, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("clone should not use alternates; stat error = %v", err)
	}
	cloneOriginURL, err := runGit(ctx, session.RepoPath, "remote", "get-url", "origin")
	if err != nil {
		t.Fatal(err)
	}
	if cloneOriginURL != originURL {
		t.Fatalf("clone origin URL = %q, want %q", cloneOriginURL, originURL)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	persisted, err := store.getSession(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.RepoPath != session.RepoPath || persisted.ContainerProjectPath != source {
		t.Fatalf("persisted session = %+v", persisted)
	}
}

func TestCreateRepositorySessionRejectsDirtyProject(t *testing.T) {
	ctx := context.Background()
	source := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(source, "untracked.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(source)

	_, err := createRepositorySession(ctx, testRepositoryConfig(filepath.Join(t.TempDir(), "state")), "dirty")
	if err == nil {
		t.Fatal("createRepositorySession succeeded for dirty worktree")
	}
	if !strings.Contains(err.Error(), "working tree") || !strings.Contains(err.Error(), "untracked.txt") {
		t.Fatalf("dirty error = %v", err)
	}
}

func TestDetectGitProjectRejectsDetachedHead(t *testing.T) {
	ctx := context.Background()
	source := initTestGitRepo(t)
	commit, err := runGit(ctx, source, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, source, "checkout", "--detach", commit); err != nil {
		t.Fatal(err)
	}

	_, err = detectGitProject(ctx, source)
	if err == nil || !strings.Contains(err.Error(), "check out a branch") {
		t.Fatalf("detached HEAD error = %v", err)
	}
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "source")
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
	return root
}

func testRepositoryConfig(stateRoot string) *Config {
	return &Config{
		Container: ContainerConfig{
			BaseImage: "debian:13-slim",
			Shell:     "/bin/bash",
		},
		State: StateConfig{Root: stateRoot},
	}
}
