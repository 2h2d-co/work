package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestV020BugFixesRemoteJSONHostTrailingCmdLiveListExecEnvStdinAndLazyBuild(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "demo-repo"))

	// 1. Bug #1: --host <alias> --json stamps resolved remote host instead of "local".
	t.Run("remote --host --json rewrites local host", func(t *testing.T) {
		cfgBody := `[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "~/.local/state/work"

[hosts.devbox]
ssh = "remote-box"
`
		if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}

		// Object response (work on --host devbox --json).
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, `{"id":"s1","name":"demo","host":"local","status":"running"}`+"\n")
			return nil
		})
		root := app.buildRootCommand()
		root.SetArgs([]string{"--config", configPath, "on", "demo", "--host", "devbox", "--detach", "--json"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		var single map[string]any
		if err := json.Unmarshal(out.Bytes(), &single); err != nil {
			t.Fatalf("decode json %q: %v", out.String(), err)
		}
		if single["host"] != "remote-box" {
			t.Fatalf("on --host --json host = %v, want remote-box", single["host"])
		}

		// Array response (work list --host devbox --json).
		out.Reset()
		app2 := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			_, _ = io.WriteString(stdout, `[{"id":"s1","name":"demo","host":"local","status":"running"}]`+"\n")
			return nil
		})
		root2 := app2.buildRootCommand()
		root2.SetArgs([]string{"--config", configPath, "list", "--host", "devbox", "--json"})
		if err := root2.Execute(); err != nil {
			t.Fatal(err)
		}
		var list []map[string]any
		if err := json.Unmarshal(out.Bytes(), &list); err != nil {
			t.Fatalf("decode list json %q: %v", out.String(), err)
		}
		if len(list) != 1 || list[0]["host"] != "remote-box" {
			t.Fatalf("list --host --json = %+v, want host=remote-box", list)
		}
	})

	// 2, 3, 4, 5: Local fake runtime tests.
	fakeDocker := newFakeRuntime()
	fakeDocker.imageMissing = true // Triggers lazy image build during `work on --json`!

	runCLIWithStdin := func(stdin io.Reader, args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		if stdin != nil {
			app.stdin = stdin
		}
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), errOut.String(), err
	}

	if _, _, err := runCLIWithStdin(nil, "init", "--force", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	// Bug #2 & #5: `work on NAME --json -- CMD` executes CMD, routes lazy build & CMD output to stderr, outputs clean JSON!
	outStr, errStr, err := runCLIWithStdin(nil, "on", "cmd-json", "--workspace", repo, "--json", "--", "echo", "hello-from-cmd")
	if err != nil {
		t.Fatalf("work on --json -- CMD failed: %v (stderr=%q)", err, errStr)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &created); err != nil {
		t.Fatalf("stdout corrupted by build/cmd output: %q (%v)", outStr, err)
	}
	if !strings.Contains(errStr, "Step 1/1") {
		t.Fatalf("expected lazy image build output routed to stderr, got %q", errStr)
	}
	if len(fakeDocker.execSpecs) != 1 || !slices.Equal(fakeDocker.execSpecs[0].Command, []string{"echo", "hello-from-cmd"}) {
		t.Fatalf("expected trailing CMD to execute before JSON output, got %+v", fakeDocker.execSpecs)
	}

	// Bug #2 failure case: non-zero CMD fails cleanly without printing JSON.
	fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return ExitError{Code: 42, Err: errors.New("boom")}
	}
	failOut, _, failErr := runCLIWithStdin(nil, "on", "cmd-json", "--if-exists", "reuse", "--json", "--", "false")
	fakeDocker.execHandler = nil
	if failErr == nil {
		t.Fatal("expected non-zero trailing CMD error under --json")
	}
	if strings.TrimSpace(failOut) != "" {
		t.Fatalf("expected no JSON printed on failing trailing CMD, got %q", failOut)
	}

	// Bug #3: `work list --json` reconciles live container state via rt.InspectState.
	fakeDocker.states[created.ContainerName] = containerStateStopped
	listOut, _, err := runCLIWithStdin(nil, "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var listed []sessionJSONOutput
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Status != "stopped" {
		t.Fatalf("expected reconciled live status 'stopped', got %+v", listed)
	}

	// Bug #4: `work exec --env KEY=VAL -i` wires env vars and stdin without allocating a TTY!
	fakeDocker.states[created.ContainerName] = containerStateRunning
	var gotStdin string
	var gotExec containerExecSpec
	fakeDocker.execHandler = func(spec containerExecSpec, stdin io.Reader, _, _ io.Writer) error {
		gotExec = spec
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			gotStdin = string(b)
		}
		return nil
	}
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("WORK_HOST_TEST_VAR", "from-host")
	_, _, err = runCLIWithStdin(strings.NewReader("acp-jsonrpc-payload\n"),
		"exec", "cmd-json", "-e", "A=1,2", "--env", "WORK_HOST_TEST_VAR", "-i", "--", "cat")
	fakeDocker.execHandler = nil
	if err != nil {
		t.Fatal(err)
	}
	if !gotExec.Interactive || gotExec.TTY {
		t.Fatalf("expected Interactive=true TTY=false for -i without -t, got %+v", gotExec)
	}
	if gotStdin != "acp-jsonrpc-payload\n" {
		t.Fatalf("piped stdin = %q, want acp-jsonrpc-payload\\n", gotStdin)
	}
	wantEnv := []string{"A=1,2", "WORK_HOST_TEST_VAR=from-host"}
	if runtime.GOOS == "linux" {
		wantEnv = append(wantEnv, "GIT_CONFIG_PARAMETERS="+linuxUnsignedGitConfigParameters)
	}
	if !slices.Equal(gotExec.Env, wantEnv) {
		t.Fatalf("exec env = %#v, want %#v", gotExec.Env, wantEnv)
	}
}

func TestBaseRefLabelsOwnerIfExistsStatusDiffDirtyRmAndConcurrentAttach(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "org")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoA := initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "docs"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "infra"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "cli"))

	// Add a second commit to api so we can test `--base HEAD~1`!
	ctx := context.Background()
	firstCommit, err := gitResolveCommit(ctx, repoA, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "second.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoA, "add", "second.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoA, "commit", "-m", "second"); err != nil {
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

	// Single-repo session with --base, --owner, --label.
	onOut, err := runCLI("on", "base-test", "--workspace", repoA, "--base", firstCommit, "--owner", "t3code:thread-1", "--label", "repo=api", "--label", "kind=fix", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}
	if created.BaseCommit != firstCommit || created.Owner != "t3code:thread-1" || created.Labels["repo"] != "api" || created.Labels["kind"] != "fix" {
		t.Fatalf("created metadata = %+v", created)
	}
	wtHead, err := gitResolveCommit(ctx, created.WorkspacePath, "HEAD")
	if err != nil || wtHead != firstCommit {
		t.Fatalf("worktree HEAD = %q, want base commit %q", wtHead, firstCommit)
	}

	// --if-exists reuse restarts stopped container and returns existing session!
	fakeDocker.states[created.ContainerName] = containerStateStopped
	reusedOut, err := runCLI("on", "base-test", "--workspace", repoA, "--if-exists", "reuse", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var reused sessionJSONOutput
	if err := json.Unmarshal([]byte(reusedOut), &reused); err != nil {
		t.Fatal(err)
	}
	if reused.ID != created.ID || reused.Status != "running" {
		t.Fatalf("reused = %+v, want id=%s running", reused, created.ID)
	}

	// Make staged, unstaged, and untracked changes to test status, diff, and safe rm!
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "README.md"), []byte("# edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "staged.txt"), []byte("staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, created.WorkspacePath, "add", "staged.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "untracked.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	statusOut, err := runCLI("status", "base-test", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st sessionStatusOutput
	if err := json.Unmarshal([]byte(statusOut), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Repos) != 1 || !st.Repos[0].Dirty || st.Repos[0].Staged != 1 || st.Repos[0].Unstaged != 1 || st.Repos[0].Untracked != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}

	// work diff --json returns map keyed by repo name.
	diffOut, err := runCLI("diff", "base-test", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var diffMap map[string]repoDiffOutput
	if err := json.Unmarshal([]byte(diffOut), &diffMap); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffMap["api"].Diff, "# edited") || !strings.Contains(diffMap["api"].Stat, "README.md") {
		t.Fatalf("unexpected diff output: %+v", diffMap)
	}

	// work rm refuses dirty worktree without --force!
	if _, rmErr := runCLI("rm", "base-test"); rmErr == nil || !strings.Contains(rmErr.Error(), "unsaved work") {
		t.Fatalf("expected work rm refusal on dirty worktree, got %v", rmErr)
	}
	// work rm --force succeeds!
	if _, err := runCLI("rm", "base-test", "--force"); err != nil {
		t.Fatal(err)
	}

	// Concurrent `work attach` under session lock preserves both repos without clobbering.
	_ = repoB
	wsOut, err := runCLI("on", "concurrent-ws", "--workspace", wsRoot, "--repos", "api", "--detach", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var wsSess sessionJSONOutput
	if err := json.Unmarshal([]byte(wsOut), &wsSess); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, repoName := range []string{"web", "docs"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: newFakeRuntime()}, nil)
			root := app.buildRootCommand()
			root.SetArgs([]string{"--config", configPath, "attach", wsSess.ID, name, "--no-restart"})
			if err := root.Execute(); err != nil {
				errs <- err
			}
		}(repoName)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent attach failed: %v", e)
	}

	statusAllOut, err := runCLI("status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var allStatus []sessionStatusOutput
	if err := json.Unmarshal([]byte(statusAllOut), &allStatus); err != nil {
		t.Fatal(err)
	}
	if len(allStatus) != 1 || len(allStatus[0].Repos) != 3 {
		t.Fatalf("expected all 3 attached repos preserved after concurrent attach, got %+v", allStatus)
	}
	if _, err := runCLI("rm", wsSess.ID, "--force"); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityP0Hardenings(t *testing.T) {
	ctx := context.Background()

	// 1. Host git hooks disabled via core.hooksPath=/dev/null + locked worktrees survive prune.
	t.Run("host git hooks disabled and locked worktrees survive prune", func(t *testing.T) {
		repo := initTestGitRepo(t)
		marker := filepath.Join(t.TempDir(), "pwned")
		hooksDir := filepath.Join(repo, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o700); err != nil {
			t.Fatal(err)
		}
		hookScript := "#!/bin/sh\necho pwned > " + marker + "\n"
		hookPath := filepath.Join(hooksDir, "post-checkout")
		if err := os.WriteFile(hookPath, []byte(hookScript), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runProcessCapture(ctx, "chmod", "", "0700", hookPath); err != nil {
			t.Fatal(err)
		}

		wtPath := filepath.Join(t.TempDir(), "wt-1")
		attached, err := createLinkedWorktree(ctx, "source", repo, wtPath, "work/lock-test", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("host git post-checkout hook MUST NOT execute! stat err=%v", statErr)
		}

		// Verify worktree is locked and survives `git worktree prune` even if directory is removed!
		if err := os.RemoveAll(attached.WorktreePath); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, repo, "worktree", "prune"); err != nil {
			t.Fatal(err)
		}
		wtList, err := runGit(ctx, repo, "worktree", "list", "--porcelain")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(wtList, "locked managed by work") {
			t.Fatalf("expected locked worktree to survive prune:\n%s", wtList)
		}

		// removeLinkedWorktree unlocks and removes cleanly.
		if err := removeLinkedWorktree(ctx, repo, attached.WorktreePath); err != nil {
			t.Fatal(err)
		}
	})

	// 2. Docker .git/hooks & .git/config :ro overlays, narrowed safe.directory (NO *), NO /mise volume, work.toml trust boundaries!
	t.Run("container mounts, read_only_root, env allowlist, containerfile boundary, and .env exclusion", func(t *testing.T) {
		repo := initTestGitRepo(t)
		hooksDir := filepath.Join(repo, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o700); err != nil {
			t.Fatal(err)
		}

		stateRoot := filepath.Join(t.TempDir(), "state")
		cfg := testRepositoryConfig(stateRoot)
		cfg.Container.ReadOnlyRoot = true
		cfg.Container.EnvPassthrough = []string{"ALLOWED_HOST_VAR"}

		t.Setenv("ALLOWED_HOST_VAR", "safe-val")
		t.Setenv("SECRET_HOST_VAR", "must-not-leak")

		disableRO := false
		projectCfg := ProjectConfig{
			Container: ProjectContainerConfig{
				ReadOnlyRoot:   &disableRO,
				EnvPassthrough: []string{"ALLOWED_HOST_VAR", "SECRET_HOST_VAR"},
			},
		}

		target, err := detectWorkspaceTarget(ctx, repo, false)
		if err != nil {
			t.Fatal(err)
		}
		session, sessionRoot := materializeTestSessionWorkspace(t, cfg, projectCfg, target, sessionCreateOptions{Name: "sec"}, defaultBuiltImage)
		defer cleanupSessionArtifacts(ctx, session, sessionRoot)

		spec, err := buildContainerStartSpec(ctx, cfg, projectCfg, session, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		// work.toml read_only_root = false MUST NOT weaken global read_only_root = true!
		if !spec.ReadOnlyRoot {
			t.Fatal("work.toml must not weaken global read_only_root = true")
		}

		// work.toml env_passthrough MUST NOT pull SECRET_HOST_VAR!
		if !slices.Contains(spec.Env, "ALLOWED_HOST_VAR=safe-val") {
			t.Fatalf("expected allowlisted env var in spec.Env: %v", spec.Env)
		}
		for _, e := range spec.Env {
			if strings.HasPrefix(e, "SECRET_HOST_VAR=") {
				t.Fatalf("untrusted work.toml leaked non-allowlisted host env var: %s", e)
			}
			if e == "GIT_CONFIG_VALUE_0=*" || strings.HasSuffix(e, "=*") {
				t.Fatalf("safe.directory must not use wildcard '*': %v", spec.Env)
			}
		}

		// Verify .git/hooks and .git/config are mounted :ro, and NO /mise volume mount exists!
		var sawHooksRO, sawConfigRO bool
		for _, m := range spec.Mounts {
			if m.Target == containerMiseDataDir || m.IsVolume {
				t.Fatalf("shared writable /mise volume must not be mounted: %+v", m)
			}
			if m.Target == hooksDir && m.ReadOnly {
				sawHooksRO = true
			}
			if m.Target == filepath.Join(repo, ".git", "config") && m.ReadOnly {
				sawConfigRO = true
			}
		}
		if !sawHooksRO || !sawConfigRO {
			t.Fatalf("expected :ro overlays for .git/hooks (%v) and .git/config (%v): %+v", sawHooksRO, sawConfigRO, spec.Mounts)
		}

		// Verify custom Containerfile escaping sourceRoot is rejected & custom builds never receive GITHUB_TOKEN!
		outsideFile := filepath.Join(t.TempDir(), "evil.Containerfile")
		if err := os.WriteFile(outsideFile, []byte("FROM scratch\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(repo, "link.Containerfile")); err != nil {
			t.Fatal(err)
		}
		for _, badCF := range []string{"../evil.Containerfile", outsideFile, "link.Containerfile"} {
			if _, vErr := validatePathInsideRoot(repo, badCF, "container.containerfile"); vErr == nil {
				t.Fatalf("expected containerfile %q to be rejected", badCF)
			}
		}
		customBuildArgs := dockerBuildArgs(buildImageOptions{Tag: "t", Containerfile: "CF", ContextDir: ".", AllowGitHubSecret: false}, "GITHUB_TOKEN")
		if slices.Contains(customBuildArgs, "--secret") {
			t.Fatalf("custom Containerfile build must never pass --secret: %v", customBuildArgs)
		}
		embeddedBuildArgs := dockerBuildArgs(buildImageOptions{Tag: "t", Containerfile: "CF", ContextDir: ".", AllowGitHubSecret: true}, "GITHUB_TOKEN")
		if !slices.Contains(embeddedBuildArgs, "--secret") {
			t.Fatalf("embedded Containerfile build should pass --secret when token is set: %v", embeddedBuildArgs)
		}
	})

	// 3. Workspace root .env and .env.* excluded unless --copy-env or copy_ignored is set.
	t.Run("workspace control file copy excludes .env files by default", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".env.local"), []byte("SECRET=2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "sub", ".env.production"), []byte("SECRET=3\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		dst := t.TempDir()
		if err := materializeWorkspaceControlFiles(ws, dst); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dst, "AGENTS.md")); err != nil {
			t.Fatalf("AGENTS.md should be copied: %v", err)
		}
		for _, forbidden := range []string{".env", ".env.local", filepath.Join("sub", ".env.production")} {
			if _, err := os.Stat(filepath.Join(dst, forbidden)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s must NOT be copied without --copy-env, err=%v", forbidden, err)
			}
		}
	})
}
