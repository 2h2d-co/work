package work

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPrivateSingleRepoSessionIsolationStatusDiffRmAndFetch(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	ctx := context.Background()
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "demo-repo"))
	firstCommit, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "second.txt"), []byte("second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "second.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "second"); err != nil {
		t.Fatal(err)
	}
	hostHeadBefore, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Plant host hooks, custom core.hooksPath, and a sibling worktree to confirm
	// none of them leak into the private CoW-cloned .git or run during work fetch.
	hookMarker := filepath.Join(t.TempDir(), "host-hook-ran")
	hostGitDir, err := gitCommonDir(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(hostGitDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o750); err != nil {
		t.Fatal(err)
	}
	hookScript := "#!/bin/sh\necho ran > '" + hookMarker + "'\n"
	for _, hookName := range []string{"pre-commit", "post-checkout", "reference-transaction"} {
		hookPath := filepath.Join(hooksDir, hookName)
		if err := os.WriteFile(hookPath, []byte(hookScript), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runProcessCapture(ctx, "chmod", "", "0700", hookPath); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runGit(ctx, repo, "config", "--local", "core.hooksPath", hooksDir); err != nil {
		t.Fatal(err)
	}
	extraWT := filepath.Join(t.TempDir(), "host-side-wt")
	if _, err := runGit(ctx, repo, "worktree", "add", "-b", "host-other", extraWT, "HEAD"); err != nil {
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

	// Start a single-repo session from firstCommit (universally private CoW).
	onOut, err := runCLI("on", "priv-single", "--workspace", repo, "--base", firstCommit, "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatalf("decode on json %q: %v", onOut, err)
	}
	if created.BaseCommit != firstCommit {
		t.Fatalf("created.BaseCommit = %q, want %q", created.BaseCommit, firstCommit)
	}

	// Verify ZERO host .git mounts on container spec.
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("startSpecs count = %d, want 1", len(fakeDocker.startedSpecs))
	}
	for _, m := range fakeDocker.startedSpecs[0].Mounts {
		if strings.HasPrefix(m.Source, hostGitDir) || strings.HasPrefix(m.Target, hostGitDir) {
			t.Fatalf("unexpected host .git mount in private container spec: %+v", m)
		}
	}

	// Verify private .git is a standalone directory without host hooks, worktrees/, or core.hooksPath.
	privGitDir := filepath.Join(created.WorkspacePath, ".git")
	gitInfo, err := os.Lstat(privGitDir)
	if err != nil || !gitInfo.IsDir() {
		t.Fatalf("expected private .git directory at %s, got info=%v err=%v", privGitDir, gitInfo, err)
	}
	if _, err := os.Stat(filepath.Join(privGitDir, "worktrees")); !os.IsNotExist(err) {
		t.Fatalf("expected worktrees/ to be skipped in private .git, stat err=%v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(privGitDir, "hooks")); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty hooks dir in private .git, entries=%v err=%v", entries, err)
	}
	if out, _, cfgErr := runProcessCapture(ctx, "git", created.WorkspacePath, "config", "--local", "--get", "core.hooksPath"); cfgErr == nil && out != "" {
		t.Fatalf("expected core.hooksPath stripped from private .git/config, got %q", out)
	}

	// Verify checkout landed on firstCommit and host repo has zero work/* branches.
	privHead, err := gitResolveCommit(ctx, created.WorkspacePath, "HEAD")
	if err != nil || privHead != firstCommit {
		t.Fatalf("private repo HEAD = %q (err=%v), want %q", privHead, err, firstCommit)
	}
	if gitBranchExists(ctx, repo, created.Branch) {
		t.Fatalf("host repo must not have private session branch %q", created.Branch)
	}

	// Dirty working tree: verify status, diff, and dirty rm guard.
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "README.md"), []byte("modified in private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "untracked.txt"), []byte("new file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	statusOut, err := runCLI("status", "priv-single", "--json")
	if err != nil {
		t.Fatalf("work status on private session failed: %v", err)
	}
	var statusObj sessionStatusOutput
	if err := json.Unmarshal([]byte(statusOut), &statusObj); err != nil {
		t.Fatal(err)
	}
	if len(statusObj.Repos) != 1 || !statusObj.Repos[0].Dirty || statusObj.Repos[0].Unstaged != 1 || statusObj.Repos[0].Untracked != 1 {
		t.Fatalf("unexpected private status = %+v", statusObj.Repos)
	}

	diffOut, err := runCLI("diff", "priv-single")
	if err != nil {
		t.Fatalf("work diff on private session failed: %v", err)
	}
	if !strings.Contains(diffOut, "modified in private") {
		t.Fatalf("work diff missing private change: %q", diffOut)
	}

	// Commit inside the private repo and verify host repo stays completely untouched.
	if _, err := runGit(ctx, created.WorkspacePath, "add", "README.md", "untracked.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, created.WorkspacePath, "commit", "-m", "private work"); err != nil {
		t.Fatal(err)
	}
	privateCommit, err := gitResolveCommit(ctx, created.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if gitBranchExists(ctx, repo, created.Branch) {
		t.Fatalf("host repo unexpectedly received branch %q before work fetch", created.Branch)
	}
	if hostHeadNow, err := gitResolveCommit(ctx, repo, "HEAD"); err != nil || hostHeadNow != hostHeadBefore {
		t.Fatalf("host HEAD changed unexpectedly: %q vs %q (err=%v)", hostHeadNow, hostHeadBefore, err)
	}

	// Status shows ahead=1, diff shows committed change vs base_commit.
	statusOut2, err := runCLI("status", "priv-single", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var statusObj2 sessionStatusOutput
	if err := json.Unmarshal([]byte(statusOut2), &statusObj2); err != nil {
		t.Fatal(err)
	}
	if len(statusObj2.Repos) != 1 || statusObj2.Repos[0].Dirty || statusObj2.Repos[0].Ahead != 1 {
		t.Fatalf("expected clean ahead=1 after private commit, got %+v", statusObj2.Repos)
	}

	// Fetch commits into host repo via `work fetch --json` (bundle out of airgapped container) and verify host branch + hook isolation.
	fetchJSONOut, err := runCLI("fetch", "priv-single", "--json")
	if err != nil {
		t.Fatalf("work fetch --json failed: %v", err)
	}
	var fetched fetchSessionOutput
	if err := json.Unmarshal([]byte(fetchJSONOut), &fetched); err != nil {
		t.Fatalf("decode fetch json %q: %v", fetchJSONOut, err)
	}
	if fetched.Host != "local" || len(fetched.Repos) != 1 {
		t.Fatalf("unexpected fetch output = %+v", fetched)
	}
	if fetched.Repos[0].TargetBranch != created.Branch || fetched.Repos[0].Commit != privateCommit || !fetched.Repos[0].Updated {
		t.Fatalf("unexpected fetched repo = %+v", fetched.Repos[0])
	}
	hostFetchedSHA, err := gitResolveCommit(ctx, repo, "refs/heads/"+created.Branch)
	if err != nil || hostFetchedSHA != privateCommit {
		t.Fatalf("host branch %s = %q (err=%v), want %q", created.Branch, hostFetchedSHA, err, privateCommit)
	}
	if _, err := os.Stat(hookMarker); !os.IsNotExist(err) {
		t.Fatalf("host Git hook executed during private session / work fetch!")
	}

	// Fetch into a custom target branch in text mode.
	fetchTextOut, err := runCLI("fetch", "priv-single", "--branch", "imported/priv-single")
	if err != nil {
		t.Fatalf("work fetch --branch failed: %v", err)
	}
	if !strings.Contains(fetchTextOut, "imported/priv-single") || !strings.Contains(fetchTextOut, privateCommit) {
		t.Fatalf("unexpected text fetch output: %q", fetchTextOut)
	}
	customSHA, err := gitResolveCommit(ctx, repo, "refs/heads/imported/priv-single")
	if err != nil || customSHA != privateCommit {
		t.Fatalf("custom fetched branch = %q (err=%v), want %q", customSHA, err, privateCommit)
	}

	// Verify fetch.fsckObjects=true rejects a malformed commit object from the private repo.
	treeSHA, err := runGit(ctx, created.WorkspacePath, "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	badCommitPayload := "tree " + strings.TrimSpace(treeSHA) + "\nauthor broken-no-email\ncommitter broken-no-email\n\nmalformed\n"
	var badStdout, badStderr bytes.Buffer
	if err := runProcess(ctx, "git", gitArgsNoHooks("hash-object", "-t", "commit", "-w", "--literally", "--stdin"), processOptions{
		Dir:    created.WorkspacePath,
		Stdin:  strings.NewReader(badCommitPayload),
		Stdout: &badStdout,
		Stderr: &badStderr,
	}); err != nil {
		t.Fatalf("hash-object --literally failed: %v (%s)", err, badStderr.String())
	}
	badSHA := strings.TrimSpace(badStdout.String())
	if _, err := runGit(ctx, created.WorkspacePath, "update-ref", "refs/heads/"+created.Branch, badSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("fetch", "priv-single", "--branch", "should-fail-fsck"); err == nil {
		t.Fatal("expected work fetch to reject malformed commit object via fetch.fsckObjects=true")
	}
	if gitBranchExists(ctx, repo, "should-fail-fsck") {
		t.Fatal("malformed commit must not create host branch should-fail-fsck")
	}

	// Removing session with --purge cleans up directory without deleting host branches.
	if _, err := runCLI("rm", "priv-single", "--purge"); err != nil {
		t.Fatalf("work rm --purge failed: %v", err)
	}
	if _, err := os.Stat(created.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("private workspace still exists after rm: %v", err)
	}
	if !gitBranchExists(ctx, repo, created.Branch) {
		t.Fatalf("expected previously fetched host branch %q to remain intact after private rm", created.Branch)
	}
}

func TestPrivateWorkspaceSessionAttachAndFetch(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "org-ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoAPI := initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	repoWeb := initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "docs"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "infra"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "cli"))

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

	onOut, err := runCLI("on", "priv-ws", "--workspace", wsRoot, "--repos", "api", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on private workspace failed: %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}
	if created.WorkspaceMode != workspaceModeWorkspace {
		t.Fatalf("unexpected workspace mode: %+v", created)
	}

	// Verify ZERO host .git mounts on Docker even with 5 child repos in workspace!
	ctx := context.Background()
	for _, m := range fakeDocker.startedSpecs[0].Mounts {
		if strings.Contains(m.Source, ".git") || strings.Contains(m.Target, ".git") {
			t.Fatalf("unexpected host .git mount in private workspace container: %+v", m)
		}
	}

	// Attach `web` while container is running: must create private repo and NOT restart container.
	attachOut, err := runCLI("attach", "priv-ws", "web", "--json")
	if err != nil {
		t.Fatalf("work attach on private workspace failed: %v", err)
	}
	var attached sessionJSONOutput
	if err := json.Unmarshal([]byte(attachOut), &attached); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(attached.AttachedRepos, "api") || !slices.Contains(attached.AttachedRepos, "web") {
		t.Fatalf("attached repos = %v, want api and web", attached.AttachedRepos)
	}
	if len(fakeDocker.removed) != 0 || len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("private work attach must not restart running container: removed=%v starts=%d", fakeDocker.removed, len(fakeDocker.startedSpecs))
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	sessionRec, err := store.getSession(ctx, created.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sessionRec.AttachedRepos {
		gitInfo, statErr := os.Lstat(filepath.Join(r.WorktreePath, ".git"))
		if statErr != nil || !gitInfo.IsDir() {
			t.Fatalf("expected standalone private .git dir for %q, got info=%v err=%v", r.Name, gitInfo, statErr)
		}
	}

	// Commit inside both private api and private web.
	apiPrivate := filepath.Join(created.WorkspacePath, "api")
	webPrivate := filepath.Join(created.WorkspacePath, "web")
	if err := os.WriteFile(filepath.Join(apiPrivate, "api.txt"), []byte("api change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, apiPrivate, "add", "api.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, apiPrivate, "commit", "-m", "api commit"); err != nil {
		t.Fatal(err)
	}
	apiCommit, err := gitResolveCommit(ctx, apiPrivate, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(webPrivate, "web.txt"), []byte("web change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, webPrivate, "add", "web.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, webPrivate, "commit", "-m", "web commit"); err != nil {
		t.Fatal(err)
	}
	webCommit, err := gitResolveCommit(ctx, webPrivate, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Neither host repo has the session branch yet.
	if gitBranchExists(ctx, repoAPI, created.Branch) || gitBranchExists(ctx, repoWeb, created.Branch) {
		t.Fatal("host workspace repos must remain untouched before work fetch")
	}

	// Fetch only web with --repo web.
	fetchWebOut, err := runCLI("fetch", "priv-ws", "--repo", "web", "--json")
	if err != nil {
		t.Fatalf("work fetch --repo web failed: %v", err)
	}
	var fetchedWeb fetchSessionOutput
	if err := json.Unmarshal([]byte(fetchWebOut), &fetchedWeb); err != nil {
		t.Fatal(err)
	}
	if len(fetchedWeb.Repos) != 1 || fetchedWeb.Repos[0].Name != "web" || fetchedWeb.Repos[0].Commit != webCommit {
		t.Fatalf("unexpected --repo web fetch output: %+v", fetchedWeb)
	}
	if gitBranchExists(ctx, repoAPI, created.Branch) {
		t.Fatal("host api must not be fetched when --repo web is specified")
	}

	// Fetch all attached repos.
	fetchAllOut, err := runCLI("fetch", "priv-ws", "--json")
	if err != nil {
		t.Fatalf("work fetch all failed: %v", err)
	}
	var fetchedAll fetchSessionOutput
	if err := json.Unmarshal([]byte(fetchAllOut), &fetchedAll); err != nil {
		t.Fatal(err)
	}
	if len(fetchedAll.Repos) != 2 || fetchedAll.Repos[0].Name != "api" || fetchedAll.Repos[0].Commit != apiCommit || fetchedAll.Repos[1].Name != "web" || fetchedAll.Repos[1].Commit != webCommit {
		t.Fatalf("unexpected fetch all output: %+v", fetchedAll)
	}
	if gotAPI, err := gitResolveCommit(ctx, repoAPI, "refs/heads/"+created.Branch); err != nil || gotAPI != apiCommit {
		t.Fatalf("host api branch = %q (err=%v), want %q", gotAPI, err, apiCommit)
	}
	if gotWeb, err := gitResolveCommit(ctx, repoWeb, "refs/heads/"+created.Branch); err != nil || gotWeb != webCommit {
		t.Fatalf("host web branch = %q (err=%v), want %q", gotWeb, err, webCommit)
	}

	if _, err := runCLI("rm", "priv-ws", "--purge"); err != nil {
		t.Fatalf("work rm --purge priv-ws failed: %v", err)
	}
}

func TestFetchRemoteHostForwarding(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}

	cfgBody := `[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "~/.local/state/work"

[hosts.devbox]
ssh = "remote-box"
`
	if err := os.WriteFile(configPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotFetchHost string
	var gotFetchArgs []string
	var fetchOut, fetchErr bytes.Buffer
	appFetch := newTestAppWithFakes(&fetchOut, &fetchErr, nil, func(_ context.Context, host string, _ bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
		gotFetchHost = host
		gotFetchArgs = append([]string(nil), args...)
		_, _ = io.WriteString(stdout, `{"session_id":"s1","session_name":"demo","host":"local","repos":[]}`+"\n")
		return nil
	})
	rootFetch := appFetch.buildRootCommand()
	rootFetch.SetArgs([]string{"--config", configPath, "fetch", "demo", "--repo", "api", "--branch", "imported", "--host", "devbox", "--json"})
	if err := rootFetch.Execute(); err != nil {
		t.Fatalf("remote fetch failed: %v", err)
	}
	if gotFetchHost != "remote-box" {
		t.Fatalf("remote fetch host = %q, want remote-box", gotFetchHost)
	}
	wantSubArgs := prependClientProtocolArgs([]string{"fetch", "demo", "--branch", "imported", "--json", "--repo", "api"})
	if !slices.Equal(gotFetchArgs, wantSubArgs) {
		t.Fatalf("remote fetch args = %v, want %v", gotFetchArgs, wantSubArgs)
	}
	var decodedFetch map[string]any
	if err := json.Unmarshal(fetchOut.Bytes(), &decodedFetch); err != nil {
		t.Fatalf("decode remote fetch json %q: %v", fetchOut.String(), err)
	}
	if decodedFetch["host"] != "remote-box" {
		t.Fatalf("remote fetch json host = %v, want remote-box", decodedFetch["host"])
	}
}
