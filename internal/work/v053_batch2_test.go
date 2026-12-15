package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestV053GitDirOverlaysMissingHooksAndWorktreeConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("creates missing hooks dir and overlays ro without touching symlinked hooks", func(t *testing.T) {
		repo := initTestGitRepo(t)
		gitDir := filepath.Join(repo, ".git")
		hooksDir := filepath.Join(gitDir, "hooks")
		if err := os.RemoveAll(hooksDir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(hooksDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected hooks dir removed, got err=%v", err)
		}

		mounts := appendGitDirReadOnlyOverlays(ctx, nil, gitDir)
		info, err := os.Lstat(hooksDir)
		if err != nil || !info.IsDir() {
			t.Fatalf("expected missing hooks dir to be pre-created as dir, info=%v err=%v", info, err)
		}
		foundHooks := false
		for _, m := range mounts {
			if m.Source == hooksDir && m.Target == hooksDir && m.ReadOnly {
				foundHooks = true
				break
			}
		}
		if !foundHooks {
			t.Fatalf("expected :ro overlay for pre-created hooks dir %s, got %+v", hooksDir, mounts)
		}

		// Symlinked hooks directory must not be overwritten or overlaid as a real dir.
		outsideHooks := filepath.Join(t.TempDir(), "outside-hooks")
		if err := os.MkdirAll(outsideHooks, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(hooksDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideHooks, hooksDir); err != nil {
			t.Fatal(err)
		}
		symMounts := appendGitDirReadOnlyOverlays(ctx, nil, gitDir)
		linfo, lerr := os.Lstat(hooksDir)
		if lerr != nil || linfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlinked hooks to remain untouched, mode=%v err=%v", linfo, lerr)
		}
		for _, m := range symMounts {
			if m.Target == hooksDir {
				t.Fatalf("symlinked hooks dir should not be overlaid directly: %+v", m)
			}
		}
	})

	t.Run("worktreeConfig enabled creates missing common and per-worktree config.worktree and overlays ro", func(t *testing.T) {
		repo := initTestGitRepo(t)
		gitDir := filepath.Join(repo, ".git")

		// Enable extensions.worktreeConfig in repo-local config.
		if _, err := runGit(ctx, repo, "config", "core.repositoryformatversion", "1"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, repo, "config", "extensions.worktreeConfig", "true"); err != nil {
			t.Fatal(err)
		}
		if !gitDirHasWorktreeConfigEnabled(ctx, gitDir) {
			t.Fatal("expected gitDirHasWorktreeConfigEnabled to return true")
		}

		wtDir := filepath.Join(gitDir, "worktrees", "wt-one")
		if err := os.MkdirAll(wtDir, 0o750); err != nil {
			t.Fatal(err)
		}
		wtExistingDir := filepath.Join(gitDir, "worktrees", "wt-existing")
		if err := os.MkdirAll(wtExistingDir, 0o750); err != nil {
			t.Fatal(err)
		}
		existingContent := "[user]\n\tname = Preserved\n"
		existingCfg := filepath.Join(wtExistingDir, "config.worktree")
		if err := os.WriteFile(existingCfg, []byte(existingContent), 0o600); err != nil {
			t.Fatal(err)
		}

		commonCfg := filepath.Join(gitDir, "config.worktree")
		wtOneCfg := filepath.Join(wtDir, "config.worktree")

		mounts := appendGitDirReadOnlyOverlays(ctx, nil, gitDir)
		for _, p := range []string{commonCfg, wtOneCfg, existingCfg} {
			info, err := os.Lstat(p)
			if err != nil || !info.Mode().IsRegular() {
				t.Fatalf("expected regular file at %s, info=%v err=%v", p, info, err)
			}
			found := false
			for _, m := range mounts {
				if m.Source == p && m.Target == p && m.ReadOnly {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("missing :ro overlay for %s in %+v", p, mounts)
			}
		}

		gotExisting, err := os.ReadFile(filepath.Clean(existingCfg))
		if err != nil || string(gotExisting) != existingContent {
			t.Fatalf("existing config.worktree was modified: got=%q err=%v", string(gotExisting), err)
		}
	})

	t.Run("worktreeConfig disabled does not create missing config.worktree files", func(t *testing.T) {
		repo := initTestGitRepo(t)
		gitDir := filepath.Join(repo, ".git")
		if gitDirHasWorktreeConfigEnabled(ctx, gitDir) {
			t.Fatal("expected gitDirHasWorktreeConfigEnabled to return false by default")
		}
		wtDir := filepath.Join(gitDir, "worktrees", "wt-plain")
		if err := os.MkdirAll(wtDir, 0o750); err != nil {
			t.Fatal(err)
		}
		_ = appendGitDirReadOnlyOverlays(ctx, nil, gitDir)
		for _, p := range []string{
			filepath.Join(gitDir, "config.worktree"),
			filepath.Join(wtDir, "config.worktree"),
		} {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpectedly created %s when extensions.worktreeConfig is off (err=%v)", p, err)
			}
		}
	})

	t.Run("zero-restart attach refuses and normal attach recreates when worktreeConfig enabled", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		configPath := filepath.Join(home, "config", "work", "config.toml")

		wsRoot := filepath.Join(t.TempDir(), "ws")
		if err := os.MkdirAll(wsRoot, 0o750); err != nil {
			t.Fatal(err)
		}
		// Create 5 child repos (> lazyAutoAttachRepoLimit) so none are auto-attached initially,
		// while Docker pre-mounts all their .git common dirs.
		for _, name := range []string{"repo-a", "repo-b", "repo-c", "repo-d", "repo-wtcfg"} {
			r := initTestGitRepoAt(t, filepath.Join(wsRoot, name))
			if name == "repo-wtcfg" {
				if _, err := runGit(ctx, r, "config", "core.repositoryformatversion", "1"); err != nil {
					t.Fatal(err)
				}
				if _, err := runGit(ctx, r, "config", "extensions.worktreeConfig", "true"); err != nil {
					t.Fatal(err)
				}
			}
		}

		fakeDocker := newFakeRuntime()
		runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
		runCLI := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}

		if code, errOut := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init failed: code=%d stderr=%s", code, errOut)
		}
		if code, errOut := runCLI("on", "wtcfg-sess", "--workspace", wsRoot, "--workspace-root", "--repos", "repo-a", "--no-deps", "--detach", "--json"); code != ExitSuccess {
			t.Fatalf("work on failed: code=%d stderr=%s", code, errOut)
		}
		if len(fakeDocker.startedSpecs) != 1 {
			t.Fatalf("expected 1 container start, got %d", len(fakeDocker.startedSpecs))
		}

		// Attaching a normal pre-mounted repo with --no-restart succeeds without container recreate.
		if code, errOut := runCLI("attach", "wtcfg-sess", "repo-b", "--no-deps", "--no-restart", "--json"); code != ExitSuccess {
			t.Fatalf("expected zero-restart attach for normal repo-b to succeed, code=%d stderr=%s", code, errOut)
		}
		if len(fakeDocker.startedSpecs) != 1 {
			t.Fatalf("normal pre-mounted attach must not recreate container, starts=%d", len(fakeDocker.startedSpecs))
		}

		// Attaching repo-wtcfg with --no-restart MUST be refused with ExitPolicyRefused / restart_required.
		code, errOut := runCLI("attach", "wtcfg-sess", "repo-wtcfg", "--no-deps", "--no-restart", "--json")
		if code != ExitPolicyRefused {
			t.Fatalf("expected ExitPolicyRefused for worktreeConfig repo with --no-restart, got code=%d stderr=%s", code, errOut)
		}
		if !strings.Contains(errOut, ErrCodeRestartRequired) {
			t.Fatalf("expected %s error code in stderr, got %s", ErrCodeRestartRequired, errOut)
		}

		// Without --no-restart, attaching repo-wtcfg recreates the container and overlays its new worktree config.worktree :ro.
		if code, errOut := runCLI("attach", "wtcfg-sess", "repo-wtcfg", "--no-deps", "--json"); code != ExitSuccess {
			t.Fatalf("attach repo-wtcfg failed: code=%d stderr=%s", code, errOut)
		}
		if len(fakeDocker.startedSpecs) != 2 {
			t.Fatalf("expected container recreate on attach of worktreeConfig repo, starts=%d", len(fakeDocker.startedSpecs))
		}
		wtcfgGitDir, err := gitCommonDir(ctx, filepath.Join(wsRoot, "repo-wtcfg"))
		if err != nil {
			t.Fatal(err)
		}
		recreatedSpec := fakeDocker.startedSpecs[1]
		sawWorktreeCfgOverlay := false
		for _, m := range recreatedSpec.Mounts {
			if m.ReadOnly && strings.HasPrefix(m.Target, filepath.Join(wtcfgGitDir, "worktrees")+string(filepath.Separator)) && filepath.Base(m.Target) == "config.worktree" {
				sawWorktreeCfgOverlay = true
				break
			}
		}
		if !sawWorktreeCfgOverlay {
			t.Fatalf("expected recreated container to overlay new worktrees/*/config.worktree :ro, mounts=%+v", recreatedSpec.Mounts)
		}
	})
}

func TestV053CodexAndAgyReadOnlyOverlaysDirectoriesFilesAndSymlinks(t *testing.T) {
	hostHome := t.TempDir()
	codexDir := filepath.Join(hostHome, ".codex")
	agyDir := filepath.Join(hostHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Host has config.toml and a symlinked AGENTS.md, but is MISSING hooks.json,
	// statusline.sh, and all overlay directories (skills, plugins, rules, automations, bin, builtin, updater).
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("model = \"gpt-6.2-sol\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	realAgents := filepath.Join(t.TempDir(), "real-agents.md")
	if err := os.WriteFile(realAgents, []byte("# shared agents\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolvedRealAgents, err := filepath.EvalSymlinks(realAgents)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realAgents, filepath.Join(codexDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	// Broken symlink for settings.json must not crash or create a stub.
	if err := os.Symlink(filepath.Join(t.TempDir(), "does-not-exist.json"), filepath.Join(agyDir, "settings.json")); err != nil {
		t.Fatal(err)
	}

	sessionHome := t.TempDir()
	mounts, _, err := prepareSessionHomeAndMounts(
		ToolsConfig{},
		sessionHome,
		defaultContainerHome,
		"/dev/repo",
		hostHome,
		[]string{"/dev/repo"},
		nil,
		false, // trusted mode
	)
	if err != nil {
		t.Fatalf("prepareSessionHomeAndMounts failed: %v", err)
	}

	byTarget := make(map[string]mountSpec, len(mounts))
	for _, m := range mounts {
		byTarget[m.Target] = m
	}

	// 1. Missing directory overlays MUST be pre-created on host and overlaid :ro.
	for _, dirRel := range []struct {
		hostPath      string
		containerPath string
	}{
		{filepath.Join(codexDir, "skills"), "/home/work/.codex/skills"},
		{filepath.Join(codexDir, "plugins"), "/home/work/.codex/plugins"},
		{filepath.Join(codexDir, "rules"), "/home/work/.codex/rules"},
		{filepath.Join(codexDir, "automations"), "/home/work/.codex/automations"},
		{filepath.Join(agyDir, "bin"), "/home/work/.gemini/antigravity-cli/bin"},
		{filepath.Join(agyDir, "builtin"), "/home/work/.gemini/antigravity-cli/builtin"},
		{filepath.Join(agyDir, "updater"), "/home/work/.gemini/antigravity-cli/updater"},
	} {
		info, statErr := os.Lstat(dirRel.hostPath)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected missing overlay dir %s to be pre-created, info=%v err=%v", dirRel.hostPath, info, statErr)
		}
		m, ok := byTarget[dirRel.containerPath]
		if !ok || !m.ReadOnly || m.Source != dirRel.hostPath {
			t.Fatalf("missing :ro overlay for %s: got %+v", dirRel.containerPath, m)
		}
	}

	// 2. Missing single-file overlays MUST NOT create 0-byte host files.
	for _, missingFile := range []string{
		filepath.Join(codexDir, "hooks.json"),
		filepath.Join(agyDir, "statusline.sh"),
	} {
		if _, statErr := os.Lstat(missingFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("missing file overlay %s must not be created on host (err=%v)", missingFile, statErr)
		}
	}
	if _, ok := byTarget["/home/work/.codex/hooks.json"]; ok {
		t.Fatalf("missing hooks.json should not have a mount: %+v", byTarget["/home/work/.codex/hooks.json"])
	}
	if _, ok := byTarget["/home/work/.gemini/antigravity-cli/statusline.sh"]; ok {
		t.Fatalf("missing statusline.sh should not have a mount: %+v", byTarget["/home/work/.gemini/antigravity-cli/statusline.sh"])
	}

	// 3. Symlinked AGENTS.md resolves via EvalSymlinks and mounts resolved target :ro at container path.
	agentsMount, ok := byTarget["/home/work/.codex/AGENTS.md"]
	if !ok || !agentsMount.ReadOnly {
		t.Fatalf("expected :ro overlay for symlinked AGENTS.md, got %+v", agentsMount)
	}
	if agentsMount.Source != resolvedRealAgents {
		t.Fatalf("AGENTS.md overlay source = %q, want resolved target %q", agentsMount.Source, resolvedRealAgents)
	}

	// 4. Broken symlink for settings.json is skipped cleanly.
	if _, ok := byTarget["/home/work/.gemini/antigravity-cli/settings.json"]; ok {
		t.Fatalf("broken symlink settings.json should be skipped: %+v", byTarget["/home/work/.gemini/antigravity-cli/settings.json"])
	}
}

func TestV053ReadOnlyOverlayInodeTrackingRecreatesDetachedContainer(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	codexConfig := filepath.Join(home, ".codex", "config.toml")
	if err := os.WriteFile(codexConfig, []byte("model = \"gpt-6.2-sol\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	gitConfigPath := filepath.Join(repo, ".git", "config")

	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, errOut := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%s", code, errOut)
	}
	code, outStr, errOut := runCLI("on", "inode-sess", "--workspace", repo, "--no-deps", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("work on failed: code=%d stderr=%s", code, errOut)
	}
	var sessOut sessionJSONOutput
	if err := json.Unmarshal([]byte(outStr), &sessOut); err != nil {
		t.Fatal(err)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected 1 start, got %d", len(fakeDocker.startedSpecs))
	}

	// Verify ro-overlay-inodes.json was written and tracks both .git/config and ~/.codex/config.toml.
	sessionDir := filepath.Dir(sessOut.WorkspacePath)
	metaPath := filepath.Join(sessionDir, readOnlyOverlayInodesFileName)
	metaBytes, err := os.ReadFile(filepath.Clean(metaPath))
	if err != nil {
		t.Fatalf("expected %s to exist: %v", metaPath, err)
	}
	var records []readOnlyOverlayInodeRecord
	if err := json.Unmarshal(metaBytes, &records); err != nil {
		t.Fatalf("parse %s: %v", metaPath, err)
	}
	trackedSources := make([]string, 0, len(records))
	for _, r := range records {
		trackedSources = append(trackedSources, r.Source)
	}
	if !slices.Contains(trackedSources, gitConfigPath) {
		t.Fatalf("expected %s to be tracked in %v", gitConfigPath, trackedSources)
	}
	if !slices.Contains(trackedSources, codexConfig) {
		t.Fatalf("expected %s to be tracked in %v", codexConfig, trackedSources)
	}

	// Exec with unchanged inodes must NOT recreate the running container.
	if code, _, errOut := runCLI("exec", "inode-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("work exec (unchanged) failed: code=%d stderr=%s", code, errOut)
	}
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("unchanged overlay inodes must not recreate container, starts=%d", len(fakeDocker.startedSpecs))
	}

	// Atomically replace .git/config via rename (simulating host `git branch -D` / `git config`).
	origGitConfig, err := os.ReadFile(filepath.Clean(gitConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	gitDirRoot, err := os.OpenRoot(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitDirRoot.Close() }()
	if err := gitDirRoot.WriteFile("config.new", append(origGitConfig, []byte("# host rewrite\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gitDirRoot.Rename("config.new", "config"); err != nil {
		t.Fatal(err)
	}

	// Running `work exec` on the idle running container detects inode drift and recreates it!
	if code, _, errOut := runCLI("exec", "inode-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("work exec after rename failed: code=%d stderr=%s", code, errOut)
	}
	if len(fakeDocker.startedSpecs) != 2 {
		t.Fatalf("expected container recreate after host atomic rename of .git/config, starts=%d", len(fakeDocker.startedSpecs))
	}

	// A subsequent exec must NOT recreate again because ro-overlay-inodes.json was refreshed.
	if code, _, errOut := runCLI("exec", "inode-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("second work exec failed: code=%d stderr=%s", code, errOut)
	}
	if len(fakeDocker.startedSpecs) != 2 {
		t.Fatalf("refreshed overlay inodes must not trigger second recreate, starts=%d", len(fakeDocker.startedSpecs))
	}

	// When an active tracked exec is running inside the container, inode drift warns instead of killing it!
	execPIDsDir := filepath.Join(sessionDir, sessionExecPIDsDirName)
	if err := os.MkdirAll(execPIDsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execPIDsDir, "active-exec-1.pid"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Fake runtime treats kill -0 check as alive (returns nil).
	fakeDocker.execHandler = func(_ containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		return nil
	}
	// Atomically replace ~/.codex/config.toml on host.
	tmpCodex := codexConfig + ".new"
	if err := os.WriteFile(tmpCodex, []byte("model = \"gpt-6.3-astra\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpCodex, codexConfig); err != nil {
		t.Fatal(err)
	}

	code, _, errOut = runCLI("exec", "inode-sess", "--", "true")
	fakeDocker.execHandler = nil
	if code != ExitSuccess {
		t.Fatalf("work exec with active tracked exec failed: code=%d stderr=%s", code, errOut)
	}
	if len(fakeDocker.startedSpecs) != 2 {
		t.Fatalf("must not kill running container while active tracked execs exist, starts=%d", len(fakeDocker.startedSpecs))
	}
	if !strings.Contains(errOut, "warning: read-only overlay changed on host and detached") {
		t.Fatalf("expected detached overlay warning on stderr, got %q", errOut)
	}

	// Once stopped, `work resume` / `work exec` recreates the stopped container cleanly!
	_ = os.Remove(filepath.Join(execPIDsDir, "active-exec-1.pid"))
	if code, _, errOut := runCLI("stop", "inode-sess"); code != ExitSuccess {
		t.Fatalf("work stop failed: code=%d stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("exec", "inode-sess", "--", "true"); code != ExitSuccess {
		t.Fatalf("work exec on stopped detached container failed: code=%d stderr=%s", code, errOut)
	}
	if len(fakeDocker.startedSpecs) != 3 {
		t.Fatalf("expected stopped container with detached overlay to be recreated, starts=%d", len(fakeDocker.startedSpecs))
	}
}

func TestV053TrustGateAndContainerPathValidation(t *testing.T) {
	t.Run("projectConfigRequiresTrust covers canonical_root and home", func(t *testing.T) {
		if !projectConfigRequiresTrust(ProjectConfig{Container: ProjectContainerConfig{CanonicalRoot: "/workspaces"}}) {
			t.Fatal("expected container.canonical_root to require trust")
		}
		if !projectConfigRequiresTrust(ProjectConfig{Container: ProjectContainerConfig{Home: "/home/custom"}}) {
			t.Fatal("expected container.home to require trust")
		}
		if projectConfigRequiresTrust(ProjectConfig{Container: ProjectContainerConfig{CPUs: 2}}) {
			t.Fatal("cpus-only config should not require trust")
		}

		// End-to-end CLI enforcement: untrusted work.toml setting canonical_root or home is refused until trusted.
		home := filepath.Join(t.TempDir(), "home")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		configPath := filepath.Join(home, "config", "work", "config.toml")
		fakeDocker := newFakeRuntime()
		runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}
		runCLI := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}
		if code, errOut := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init failed: code=%d stderr=%s", code, errOut)
		}

		for _, tc := range []struct {
			name string
			toml string
		}{
			{name: "canonical_root", toml: "[container]\ncanonical_root = \"/workspaces\"\n"},
			{name: "home", toml: "[container]\nhome = \"/home/custom\"\n"},
		} {
			repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-"+tc.name))
			if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			code, errOut := runCLI("on", "untrusted-"+tc.name, "--workspace", repo, "--no-deps", "--detach", "--json")
			if code != ExitPolicyRefused || !strings.Contains(errOut, ErrCodeUntrustedConfig) {
				t.Fatalf("expected untrusted %s work.toml to be refused with %s, got code=%d stderr=%s", tc.name, ErrCodeUntrustedConfig, code, errOut)
			}
			if code, errOut := runCLI("trust", repo); code != ExitSuccess {
				t.Fatalf("work trust failed for %s: code=%d stderr=%s", tc.name, code, errOut)
			}
			if code, errOut := runCLI("on", "trusted-"+tc.name, "--workspace", repo, "--no-deps", "--detach", "--json"); code != ExitSuccess {
				t.Fatalf("expected trusted %s work.toml to succeed, got code=%d stderr=%s", tc.name, code, errOut)
			}
		}
	})

	t.Run("validateContainerAbsPath rejects control chars colons and reserved roots while allowing /dev and /home/work", func(t *testing.T) {
		allowed := []string{
			"",
			"/dev",
			"/dev/my-repo",
			"/home/work",
			"/workspaces",
			"/workspace/app",
			"/opt/work",
		}
		for _, p := range allowed {
			if err := validateContainerAbsPath("container.canonical_root", p); err != nil {
				t.Fatalf("expected %q to be allowed, got error: %v", p, err)
			}
		}

		rejected := []string{
			"relative/path",
			"/",
			"/home/work:extra",
			"/home/work\nroot:x:0:0::/root:/bin/sh",
			"/home/work\rfoo",
			"/home/work\x00",
			"/home/work\x1f",
			"/home/work\x7f",
			"\n/workspaces",
			"/bin",
			"/bin/sub",
			"/sbin",
			"/usr",
			"/usr/local",
			"/lib",
			"/lib64",
			"/etc",
			"/etc/passwd",
			"/proc",
			"/proc/self",
			"/sys",
			"/run",
			"/run/work",
			"/var",
			"/var/tmp",
			"/tmp",
			"/tmp/evil",
			"/mise",
			"/mise/shims",
			"/cache",
			"/cache/go",
			"/root",
			"/root/.ssh",
			"/workspaces/../../etc",
		}
		for _, p := range rejected {
			if err := validateContainerAbsPath("container.canonical_root", p); err == nil {
				t.Fatalf("expected %q to be rejected by validateContainerAbsPath", p)
			}
		}

		// container.home additionally rejects /dev and /dev/*.
		for _, badHome := range []string{"/dev", "/dev/repo", "/etc", "/mise", "/home/a:b"} {
			if err := validateContainerHomePath("container.home", badHome); err == nil {
				t.Fatalf("expected %q to be rejected by validateContainerHomePath", badHome)
			}
		}
		if err := validateContainerHomePath("container.home", "/home/work"); err != nil {
			t.Fatalf("expected /home/work to be allowed for container.home: %v", err)
		}
	})

	t.Run("overlap check rejects container.home colliding with project path or canonical_root", func(t *testing.T) {
		ctx := context.Background()
		repo := initTestGitRepo(t)
		stateRoot := filepath.Join(t.TempDir(), "state")
		cfg := testRepositoryConfig(stateRoot)
		cfg.Container.CanonicalRoot = "/workspaces"
		cfg.Container.Home = "/home/work"

		// Project config setting home inside /workspaces overlaps ContainerProjectPath (/workspaces/<repo>) and canonical_root.
		overlapProjCfg := ProjectConfig{
			Container: ProjectContainerConfig{
				Home: "/workspaces/" + filepath.Base(repo),
			},
		}
		target := workspaceTarget{
			Mode:       workspaceModeWorktree,
			SourcePath: repo,
			Name:       filepath.Base(repo),
			Key:        projectKeyForPath(repo),
		}
		if _, _, _, err := prepareSessionWorkspaceReservation(cfg, overlapProjCfg, target, sessionCreateOptions{Name: "overlap"}, runtimeDocker, defaultBuiltImage, "/bin/bash"); err == nil {
			t.Fatal("expected prepareSessionWorkspaceReservation to reject overlapping home and project path")
		}

		// Also verified inside buildContainerStartSpec directly.
		session := sessionRecord{
			ID:                   "sess-overlap",
			ProjectKey:           target.Key,
			SourcePath:           repo,
			Name:                 "overlap",
			RepoPath:             repo,
			HomePath:             t.TempDir(),
			ContainerProjectPath: "/workspaces/app",
			ContainerHome:        "/workspaces/app",
			ContainerName:        "work-overlap",
			Runtime:              runtimeDocker,
			WorkspaceMode:        workspaceModeWorktree,
			IsolationMode:        isolationPrivate,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
		}
		if _, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, t.TempDir()); err == nil {
			t.Fatal("expected buildContainerStartSpec to reject overlapping ContainerProjectPath and ContainerHome")
		}

		// Mounting workspace at /home/work via --mount-path collides with default ContainerHome /home/work.
		if _, _, _, err := prepareSessionWorkspaceReservation(cfg, ProjectConfig{}, target, sessionCreateOptions{Name: "mount-home", MountPath: "/home/work/proj"}, runtimeDocker, defaultBuiltImage, "/bin/bash"); err == nil {
			t.Fatal("expected prepareSessionWorkspaceReservation to reject --mount-path inside ContainerHome")
		}
	})

	t.Run("container.shell validation and renderLinuxPasswd block /etc/passwd injection", func(t *testing.T) {
		for _, validShell := range []string{"/bin/bash", "/bin/zsh", "/usr/bin/fish"} {
			if err := validateContainerShell("container.shell", validShell, false); err != nil {
				t.Fatalf("expected shell %q to be valid: %v", validShell, err)
			}
		}
		badShells := []string{
			"bash",
			"/bin/bash:extra",
			"/bin/bash\nroot::0:0::/root:/bin/sh",
			"/bin/bash\r",
			"/bin/bash\x00",
			"/bin/bash -i",
			"/bin/bash\t",
			"/bin/bash\x7f",
		}
		for _, bad := range badShells {
			if err := validateContainerShell("container.shell", bad, true); err == nil {
				t.Fatalf("expected invalid shell %q to be rejected", bad)
			}
			if _, err := renderLinuxPasswd(1001, 1001, "/home/work", bad); err == nil {
				t.Fatalf("expected renderLinuxPasswd to reject bad shell %q", bad)
			}
			// Also verify work.toml parser rejects it.
			tomlData := []byte("[container]\nshell = " + jsonStringLiteral(t, bad) + "\n")
			if _, err := parseProjectConfigBytes(t.TempDir(), "work.toml", tomlData); err == nil {
				t.Fatalf("expected parseProjectConfigBytes to reject bad shell %q", bad)
			}
		}
		for _, badHome := range []string{"/home/work:0:0", "/home/work\nroot::0:0::/root:/bin/sh", "/etc/evil", "/dev/shm"} {
			if _, err := renderLinuxPasswd(1001, 1001, badHome, "/bin/bash"); err == nil {
				t.Fatalf("expected renderLinuxPasswd to reject bad home %q", badHome)
			}
		}
	})

	t.Run("validatePathInsideRoot rejects dot and buildContainerImage rejects non-regular Containerfile", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(".", filepath.Join(repo, "dot-link")); err != nil {
			t.Fatal(err)
		}

		for _, badCF := range []string{".", "./", "sub/..", "sub/../.", "dot-link"} {
			if _, err := validatePathInsideRoot(repo, badCF, "container.containerfile"); err == nil {
				t.Fatalf("expected validatePathInsideRoot to reject %q", badCF)
			}
		}

		// work.toml with containerfile = "." is rejected at parse time.
		if _, err := parseProjectConfigBytes(repo, "work.toml", []byte("[container]\ncontainerfile = \".\"\n")); err == nil {
			t.Fatal("expected parseProjectConfigBytes to reject containerfile = '.'")
		}

		// buildContainerImage rejects a directory and a symlink to a directory.
		fakeRT := newFakeRuntime()
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeRT}, nil)
		if err := app.buildContainerImage(context.Background(), fakeRT, "test:img", filepath.Join(repo, "sub"), "", nil, &out); err == nil {
			t.Fatal("expected buildContainerImage to reject a directory as Containerfile")
		}
		dirLink := filepath.Join(repo, "dir-link")
		if err := os.Symlink(filepath.Join(repo, "sub"), dirLink); err != nil {
			t.Fatal(err)
		}
		if err := app.buildContainerImage(context.Background(), fakeRT, "test:img", dirLink, "", nil, &out); err == nil {
			t.Fatal("expected buildContainerImage to reject a symlink to a directory as Containerfile")
		}
		// Regular Containerfile still succeeds.
		validCF := filepath.Join(repo, "Containerfile")
		if err := os.WriteFile(validCF, []byte("FROM scratch\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := app.buildContainerImage(context.Background(), fakeRT, "test:img", validCF, "", nil, &out); err != nil {
			t.Fatalf("expected regular Containerfile to succeed, got %v", err)
		}
	})
}

func jsonStringLiteral(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
