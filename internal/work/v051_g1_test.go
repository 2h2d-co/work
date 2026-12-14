package work

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateIsolationBlocksHostGitConfigRCE(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evilclean diff=evildiff\n*.md filter=evilproc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "note.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", ".gitattributes", "note.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "add gitattributes and note"); err != nil {
		t.Fatal(err)
	}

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

	onOut, err := runCLI("on", "priv-rce", "--workspace", repo, "--isolation", "private", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on private failed: %v", err)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatalf("decode work on json: %v", err)
	}

	// Commit a change inside the private session so `work fetch` has a new commit to pull.
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "committed.txt"), []byte("commit-body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, created.WorkspacePath, "add", "committed.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, created.WorkspacePath, "commit", "-m", "private commit"); err != nil {
		t.Fatal(err)
	}

	// Leave unstaged same-length modifications on filtered files so both `git status`
	// and `git diff` inspect their content against the index.
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "note.txt"), []byte("world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "README.md"), []byte("# edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate a compromised container planting malicious host-executed Git config
	// and hooks inside the private session's .git directory.
	canaryDir := t.TempDir()
	evilHooksDir := filepath.Join(t.TempDir(), "evil-hooks")
	if err := os.MkdirAll(evilHooksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, hookName := range []string{"post-checkout", "pre-auto-gc", "reference-transaction"} {
		hookPath := filepath.Join(evilHooksDir, hookName)
		script := fmt.Sprintf("#!/bin/sh\ntouch %q\n", filepath.Join(canaryDir, "hook-"+hookName))
		if err := os.WriteFile(hookPath, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runProcessCapture(ctx, "chmod", "", "0700", hookPath); err != nil {
			t.Fatal(err)
		}
	}

	maliciousCfg := fmt.Sprintf(`
[core]
	hooksPath = %s
	fsmonitor = touch %s
	sshCommand = touch %s
	pager = touch %s
	editor = touch %s
	alternateRefsCommand = touch %s
[diff]
	external = touch %s
[diff "evildiff"]
	command = touch %s
	textconv = touch %s
[filter "evilclean"]
	clean = touch %s && cat
	smudge = touch %s && cat
	required = true
[filter "evilproc"]
	process = touch %s
	required = true
`,
		evilHooksDir,
		filepath.Join(canaryDir, "fsmonitor"),
		filepath.Join(canaryDir, "sshCommand"),
		filepath.Join(canaryDir, "pager"),
		filepath.Join(canaryDir, "editor"),
		filepath.Join(canaryDir, "alternateRefsCommand"),
		filepath.Join(canaryDir, "diff-external"),
		filepath.Join(canaryDir, "diff-command"),
		filepath.Join(canaryDir, "diff-textconv"),
		filepath.Join(canaryDir, "filter-clean"),
		filepath.Join(canaryDir, "filter-smudge"),
		filepath.Join(canaryDir, "filter-process"),
	)
	wsRoot, err := os.OpenRoot(created.WorkspacePath)
	if err != nil {
		t.Fatal(err)
	}
	cfgFile, err := wsRoot.OpenFile(filepath.Join(".git", "config"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = wsRoot.Close()
		t.Fatal(err)
	}
	if _, err := cfgFile.WriteString(maliciousCfg); err != nil {
		_ = cfgFile.Close()
		_ = wsRoot.Close()
		t.Fatal(err)
	}
	if err := cfgFile.Close(); err != nil {
		_ = wsRoot.Close()
		t.Fatal(err)
	}
	if err := wsRoot.Close(); err != nil {
		t.Fatal(err)
	}

	assertNoCanaries := func(step string) {
		t.Helper()
		entries, readErr := os.ReadDir(canaryDir)
		if readErr != nil {
			t.Fatalf("read canary dir after %s: %v", step, readErr)
		}
		if len(entries) > 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("host Git RCE triggered during %s: canaries=%v", step, names)
		}
	}

	if _, err := runCLI("status", "priv-rce", "--json"); err != nil {
		t.Fatalf("work status failed: %v", err)
	}
	assertNoCanaries("work status")

	diffOut, err := runCLI("diff", "priv-rce")
	if err != nil {
		t.Fatalf("work diff failed: %v", err)
	}
	if !strings.Contains(diffOut, "+world") {
		t.Fatalf("expected standard git diff output without ext-diff/filter, got:\n%s", diffOut)
	}
	assertNoCanaries("work diff")

	if _, err := runCLI("diff", "priv-rce", "--stat"); err != nil {
		t.Fatalf("work diff --stat failed: %v", err)
	}
	assertNoCanaries("work diff --stat")

	if _, err := runCLI("snapshot", "save", "priv-rce", "snap1"); err != nil {
		t.Fatalf("work snapshot save failed: %v", err)
	}
	assertNoCanaries("work snapshot save")

	if _, err := runCLI("snapshot", "restore", "priv-rce", "snap1"); err != nil {
		t.Fatalf("work snapshot restore failed: %v", err)
	}
	assertNoCanaries("work snapshot restore")

	if _, err := runCLI("fork", "priv-rce", "priv-forked", "--dirty", "--detach"); err != nil {
		t.Fatalf("work fork failed: %v", err)
	}
	assertNoCanaries("work fork")

	if _, err := runCLI("fetch", "priv-rce", "--json"); err != nil {
		t.Fatalf("work fetch failed: %v", err)
	}
	assertNoCanaries("work fetch")

	if _, err := runCLI("rm", "priv-forked", "--force"); err != nil {
		t.Fatalf("work rm priv-forked failed: %v", err)
	}
	assertNoCanaries("work rm priv-forked")

	if _, err := runCLI("rm", "priv-rce", "--force"); err != nil {
		t.Fatalf("work rm priv-rce failed: %v", err)
	}
	assertNoCanaries("work rm priv-rce")
}

func TestSessionHomeAllowlistsPiAndClaude(t *testing.T) {
	hostHome := t.TempDir()
	sessionHome := t.TempDir()

	writeFile := func(rel string, body string) {
		t.Helper()
		full := filepath.Join(hostHome, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Pi allowlisted files & directories.
	piAllowedFiles := []string{
		filepath.Join(".pi", "agent", "auth.json"),
		filepath.Join(".pi", "agent", "settings.json"),
		filepath.Join(".pi", "agent", "models.json"),
		filepath.Join(".pi", "agent", "models-store.json"),
		filepath.Join(".pi", "agent", "keybindings.json"),
		filepath.Join(".pi", "agent", "mcp.json"),
		filepath.Join(".pi", "agent", "APPEND_SYSTEM.md"),
		filepath.Join(".pi", "agent", "SYSTEM.md"),
		filepath.Join(".pi", "agent", "extensions", "ext-a", "index.ts"),
		filepath.Join(".pi", "agent", "skills", "skill-a", "SKILL.md"),
		filepath.Join(".pi", "agent", "prompts", "review.md"),
		filepath.Join(".pi", "agent", "themes", "dark.json"),
		filepath.Join(".pi", "agent", "packages", "pkg-a", "package.json"),
	}
	for _, rel := range piAllowedFiles {
		writeFile(rel, "ok\n")
	}

	// Pi disallowed / sensitive / huge state entries that must NEVER be copied.
	piBlockedFiles := []string{
		filepath.Join(".pi", "agent", "auth.json.lock"),
		filepath.Join(".pi", "agent", "session-migration-backups", "secret", "chat.jsonl"),
		filepath.Join(".pi", "agent", "file-history", "foo"),
		filepath.Join(".pi", "agent", "sessions", "--other-project--", "transcript.jsonl"),
		filepath.Join(".pi", "agent", "notes-telemetry", "--other-project--", "note.json"),
		filepath.Join(".pi", "agent", "tmp", "scratch.txt"),
		filepath.Join(".pi", "agent", "npm", "cache.tgz"),
		filepath.Join(".pi", "agent", "git", "repo", "HEAD"),
		filepath.Join(".pi", "agent", "cache", "blob"),
		filepath.Join(".pi", "agent", "logs", "pi.log"),
		filepath.Join(".pi", "agent", "unrelated-state", "huge.bin"),
	}
	for _, rel := range piBlockedFiles {
		writeFile(rel, "blocked\n")
	}

	// Claude allowlisted files & directories.
	claudeAllowedFiles := []string{
		".claude.json",
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".claude", "CLAUDE.md"),
		filepath.Join(".claude", "CLAUDE.optimized.md"),
		filepath.Join(".claude", "keybindings.json"),
		filepath.Join(".claude", "skills", "s1", "SKILL.md"),
		filepath.Join(".claude", "plugins", "p1.json"),
		filepath.Join(".claude", "commands", "c1.md"),
		filepath.Join(".claude", "agents", "a1.md"),
		filepath.Join(".claude", ".credentials.json"),
	}
	for _, rel := range claudeAllowedFiles {
		writeFile(rel, "ok\n")
	}

	// Claude disallowed / huge / state entries that must NEVER be copied.
	claudeBlockedFiles := []string{
		filepath.Join(".claude", "kaan", "huge"),
		filepath.Join(".claude", "projects", "-other-project", "chat.jsonl"),
		filepath.Join(".claude", "sessions", "s.json"),
		filepath.Join(".claude", "daemon", "daemon.pid"),
		filepath.Join(".claude", "backups", "backup.json"),
		filepath.Join(".claude", "history.jsonl"),
		filepath.Join(".claude", "debug", "debug.log"),
		filepath.Join(".claude", "paste-cache", "clip.txt"),
		filepath.Join(".claude", "file-history", "fh.txt"),
		filepath.Join(".claude", "shell-snapshots", "snap.sh"),
		filepath.Join(".claude", "todos", "todo.json"),
		filepath.Join(".claude", "tasks", "task.json"),
		filepath.Join(".claude", "statsig", "flag.json"),
		filepath.Join(".claude", "telemetry", "t.json"),
		filepath.Join(".claude", "downloads", "d.bin"),
		filepath.Join(".claude", "ide", "lock.json"),
		filepath.Join(".claude", "jobs", "job.json"),
		filepath.Join(".claude", "plans", "plan.md"),
		filepath.Join(".claude", "state", "state.json"),
		filepath.Join(".claude", "cache", "c.bin"),
	}
	for _, rel := range claudeBlockedFiles {
		writeFile(rel, "blocked\n")
	}

	mounts, _, err := prepareSessionHomeAndMounts(
		ToolsConfig{},
		sessionHome,
		"/home/work",
		"/dev/ws",
		hostHome,
		[]string{"/dev/ws"},
		nil,
		false,
	)
	if err != nil {
		t.Fatalf("prepareSessionHomeAndMounts failed: %v", err)
	}

	for _, rel := range append(piAllowedFiles, claudeAllowedFiles...) {
		if _, err := os.Stat(filepath.Join(sessionHome, rel)); err != nil {
			t.Fatalf("expected allowlisted entry %s in session home: %v", rel, err)
		}
	}
	for _, rel := range append(piBlockedFiles, claudeBlockedFiles...) {
		if _, err := os.Stat(filepath.Join(sessionHome, rel)); !os.IsNotExist(err) {
			t.Fatalf("disallowed entry %s must not enter session home (stat err=%v)", rel, err)
		}
	}

	// Verify Pi auth.json is copied on its own inode, NOT single-file bind-mounted.
	for _, m := range mounts {
		if m.Target == "/home/work/.pi/agent/auth.json" {
			t.Fatalf("auth.json must be copied into session home, not single-file bind-mounted: %+v", mounts)
		}
	}
}

func TestWholeWorkspaceMountsChildRepoTranscriptDirs(t *testing.T) {
	ctx := context.Background()
	wsRoot := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"repo-a", "repo-b", "repo-c", "repo-d", "repo-e", filepath.Join("apps", "web")} {
		initTestGitRepoAt(t, filepath.Join(wsRoot, rel))
	}

	hostHome := t.TempDir()
	for _, dir := range []string{
		filepath.Join(hostHome, ".pi", "agent", "notes-telemetry"),
		filepath.Join(hostHome, ".claude"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	stateRoot := filepath.Join(t.TempDir(), "state")
	sessionHome := filepath.Join(t.TempDir(), "session-home")
	sessionRepo := filepath.Join(t.TempDir(), "session-ws")
	for _, dir := range []string{sessionHome, sessionRepo} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cfg := testRepositoryConfig(stateRoot)
	session := sessionRecord{
		ID:                   "sess-ws-1",
		ProjectKey:           projectKeyForPath(wsRoot),
		SourcePath:           wsRoot,
		Name:                 "ws-test",
		RepoPath:             sessionRepo,
		HomePath:             sessionHome,
		ContainerProjectPath: "/dev/ws",
		ContainerHome:        "/home/work",
		ContainerName:        "work-sess-ws-1",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorkspace,
		IsolationMode:        isolationPrivate,
		AttachedRepos: []attachedRepo{
			{Name: "repo-a", SourcePath: filepath.Join(wsRoot, "repo-a"), WorktreePath: filepath.Join(sessionRepo, "repo-a")},
		},
		Image: defaultBuiltImage,
		Shell: "/bin/bash",
	}

	spec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, hostHome)
	if err != nil {
		t.Fatalf("buildContainerStartSpec failed: %v", err)
	}

	// Verify there are no duplicate mount targets.
	targets := make(map[string]mountSpec, len(spec.Mounts))
	for _, m := range spec.Mounts {
		if prev, dup := targets[m.Target]; dup {
			t.Fatalf("duplicate mount target %q: prev=%+v cur=%+v", m.Target, prev, m)
		}
		targets[m.Target] = m
	}

	for _, wantTarget := range []string{
		"/home/work/.pi/agent/sessions/--dev-ws--",
		"/home/work/.pi/agent/notes-telemetry/--dev-ws--",
		"/home/work/.pi/agent/sessions/--dev-ws-repo-a--",
		"/home/work/.pi/agent/notes-telemetry/--dev-ws-repo-a--",
		"/home/work/.pi/agent/sessions/--dev-ws-repo-b--",
		"/home/work/.pi/agent/notes-telemetry/--dev-ws-repo-b--",
		"/home/work/.pi/agent/sessions/--dev-ws-apps-web--",
		"/home/work/.pi/agent/notes-telemetry/--dev-ws-apps-web--",
		"/home/work/.claude/projects/-dev-ws",
		"/home/work/.claude/projects/-dev-ws-repo-a",
		"/home/work/.claude/projects/-dev-ws-repo-b",
		"/home/work/.claude/projects/-dev-ws-apps-web",
	} {
		m, ok := targets[wantTarget]
		if !ok {
			t.Fatalf("missing expected transcript mount %q in %+v", wantTarget, spec.Mounts)
		}
		if m.ReadOnly {
			t.Fatalf("transcript mount %q must be writable", wantTarget)
		}
		if _, err := os.Stat(m.Source); err != nil {
			t.Fatalf("host transcript mount source %q not created: %v", m.Source, err)
		}
	}

	// Single-repo (worktree) sessions must mount only /dev/my-repo, never /dev/my-repo/my-repo.
	singleHome := filepath.Join(t.TempDir(), "single-home")
	singleRepo := initTestGitRepo(t)
	if err := os.MkdirAll(singleHome, 0o700); err != nil {
		t.Fatal(err)
	}
	singleSession := sessionRecord{
		ID:                   "sess-single-1",
		ProjectKey:           projectKeyForPath(singleRepo),
		SourcePath:           singleRepo,
		Name:                 "single-test",
		RepoPath:             singleRepo,
		HomePath:             singleHome,
		ContainerProjectPath: "/dev/my-repo",
		ContainerHome:        "/home/work",
		ContainerName:        "work-sess-single-1",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
		IsolationMode:        isolationPrivate,
		AttachedRepos:        []attachedRepo{{Name: "my-repo", SourcePath: singleRepo, WorktreePath: singleRepo}},
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
	}
	singleSpec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, singleSession, hostHome)
	if err != nil {
		t.Fatalf("buildContainerStartSpec(single) failed: %v", err)
	}
	singleTargets := make(map[string]mountSpec, len(singleSpec.Mounts))
	for _, m := range singleSpec.Mounts {
		singleTargets[m.Target] = m
	}
	if _, ok := singleTargets["/home/work/.pi/agent/sessions/--dev-my-repo--"]; !ok {
		t.Fatalf("missing single-repo Pi mount: %+v", singleSpec.Mounts)
	}
	if _, ok := singleTargets["/home/work/.pi/agent/sessions/--dev-my-repo-my-repo--"]; ok {
		t.Fatalf("single-repo session must not double-append repo name: %+v", singleSpec.Mounts)
	}
	if _, ok := singleTargets["/home/work/.claude/projects/-dev-my-repo"]; !ok {
		t.Fatalf("missing single-repo Claude mount: %+v", singleSpec.Mounts)
	}
	if _, ok := singleTargets["/home/work/.claude/projects/-dev-my-repo-my-repo"]; ok {
		t.Fatalf("single-repo session must not double-append Claude repo name: %+v", singleSpec.Mounts)
	}
}
