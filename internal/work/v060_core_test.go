package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestV060ReversibleArchiveRestorePurgeAndPruneLifecycle(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "app-repo"))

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

	// 1. Create session "feat-a" and write an unsaved dirty file inside it.
	onOut, err := runCLI("on", "feat-a", "--workspace", repo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on feat-a failed: %v", err)
	}
	var sess1 sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess1); err != nil {
		t.Fatal(err)
	}
	dirtyFile := filepath.Join(sess1.WorkspacePath, "unsaved.txt")
	if err := os.WriteFile(dirtyFile, []byte("keep me safe\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. `work rm feat-a` archives reversibly: removes container, keeps workspace on disk, frees name!
	if _, err := runCLI("rm", "feat-a"); err != nil {
		t.Fatalf("work rm feat-a (archive) failed: %v", err)
	}
	if _, err := os.Stat(dirtyFile); err != nil {
		t.Fatalf("archived session file must remain intact on disk: %v", err)
	}
	if !slices.Contains(fakeDocker.removed, sess1.ContainerName) {
		t.Fatalf("expected container %s removed on archive, removed=%v", sess1.ContainerName, fakeDocker.removed)
	}

	// 3. Default `work list` hides archived; `work list --archived` includes it.
	listActiveOut, err := runCLI("list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(listActiveOut) != "[]" {
		t.Fatalf("default work list should hide archived sessions, got %q", listActiveOut)
	}
	listArchivedOut, err := runCLI("list", "--archived", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var archivedList []sessionJSONOutput
	if err := json.Unmarshal([]byte(listArchivedOut), &archivedList); err != nil {
		t.Fatal(err)
	}
	if len(archivedList) != 1 || archivedList[0].ID != sess1.ID || archivedList[0].Status != sessionStatusArchived {
		t.Fatalf("work list --archived = %+v, want archived %s", archivedList, sess1.ID)
	}

	// 4. Name "feat-a" is immediately reusable for a brand-new session!
	on2Out, err := runCLI("on", "feat-a", "--workspace", repo, "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("reusing archived session name feat-a failed: %v", err)
	}
	var sess2 sessionJSONOutput
	if err := json.Unmarshal([]byte(on2Out), &sess2); err != nil {
		t.Fatal(err)
	}
	if sess2.ID == sess1.ID {
		t.Fatalf("expected distinct session ID on name reuse, got %s", sess2.ID)
	}

	// 5. Restoring archived sess1 without --name fails with name conflict, while --name feat-a-restored succeeds!
	if _, err := runCLI("restore", sess1.ID); err == nil || !strings.Contains(err.Error(), "already uses that name") {
		t.Fatalf("expected name conflict when restoring onto active name, got %v", err)
	}
	restoreOut, err := runCLI("restore", sess1.ID, "--name", "feat-a-restored", "--json")
	if err != nil {
		t.Fatalf("work restore --name failed: %v", err)
	}
	var restored sessionJSONOutput
	if err := json.Unmarshal([]byte(restoreOut), &restored); err != nil {
		t.Fatal(err)
	}
	if restored.ID != sess1.ID || restored.Name != "feat-a-restored" || restored.Status != sessionStatusStopped {
		t.Fatalf("restored session = %+v", restored)
	}
	data, err := os.ReadFile(filepath.Clean(dirtyFile))
	if err != nil || string(data) != "keep me safe\n" {
		t.Fatalf("unsaved file after restore = %q (%v)", string(data), err)
	}

	// 6. Archive both sessions and verify `work prune` does NOT purge without --archived-older-than,
	//    then `work prune --archived-older-than 1h` reaps only aged archived sessions, and `work purge --all-archived` cleans the rest.
	if _, err := runCLI("rm", "feat-a-restored"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI("rm", "feat-a"); err != nil {
		t.Fatal(err)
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
	// Backdate sess1's timestamps by 48h so --archived-older-than 24h selects sess1 only.
	agedTS := time.Now().Add(-48 * time.Hour).Unix()
	if _, err := store.db.ExecContext(context.Background(), `UPDATE sessions SET created_at_unix = ?, updated_at_unix = ? WHERE id = ?`, agedTS, agedTS, sess1.ID); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	// Plain `work prune` never auto-purges archived sessions.
	if _, err := runCLI("prune"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sess1.WorkspacePath); err != nil {
		t.Fatalf("plain work prune must not delete archived session %s: %v", sess1.ID, err)
	}

	// `work prune --archived-older-than 24h` purges sess1, keeps recent sess2!
	if _, err := runCLI("prune", "--archived-older-than", "24h"); err != nil {
		t.Fatalf("work prune --archived-older-than failed: %v", err)
	}
	if _, err := os.Stat(sess1.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("aged archived session %s should have been purged: err=%v", sess1.ID, err)
	}
	if _, err := os.Stat(sess2.WorkspacePath); err != nil {
		t.Fatalf("recent archived session %s should have been retained: %v", sess2.ID, err)
	}

	// `work purge --all-archived` permanently deletes sess2.
	purgeOut, err := runCLI("purge", "--all-archived", "--json")
	if err != nil {
		t.Fatalf("work purge --all-archived failed: %v", err)
	}
	var purged purgeJSONOutput
	if err := json.Unmarshal([]byte(purgeOut), &purged); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(purged.Purged, []string{sess2.ID}) {
		t.Fatalf("purged = %v, want [%s]", purged.Purged, sess2.ID)
	}
	if _, err := os.Stat(sess2.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("sess2 workspace still exists after purge --all-archived: %v", err)
	}
}

func TestV060DetachedWorkspaceControlGitBaselineStatusAndDiff(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "ctrl-ws")
	if err := os.MkdirAll(wsRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "AGENTS.md"), []byte("# Original rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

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

	onOut, err := runCLI("on", "ctrl-sess", "--workspace", wsRoot, "--workspace-root", "--repos", "repo-a", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on ctrl-ws failed: %v", err)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// Verify detached .work/control.git exists and workspace root is NOT a git work tree!
	if _, err := os.Stat(filepath.Join(sess.WorkspacePath, ".work", "control.git", "HEAD")); err != nil {
		t.Fatalf("detached .work/control.git missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sess.WorkspacePath, ".git")); !os.IsNotExist(err) {
		t.Fatalf("workspace root must NOT have .git, got err=%v", err)
	}
	out, _, revErr := runGitCapture(context.Background(), sess.WorkspacePath, "rev-parse", "--is-inside-work-tree")
	if revErr == nil && strings.TrimSpace(out) == "true" {
		t.Fatalf("git rev-parse --is-inside-work-tree at workspace root must not be true")
	}

	// Initially clean!
	stCleanOut, err := runCLI("status", "ctrl-sess", "--json")
	if err != nil {
		t.Fatalf("status clean failed: %v", err)
	}
	var stClean sessionStatusOutput
	if err := json.Unmarshal([]byte(stCleanOut), &stClean); err != nil {
		t.Fatal(err)
	}
	if stClean.ControlFilesDirty || len(stClean.ChangedControlFiles) != 0 {
		t.Fatalf("expected clean control files initially, got dirty=%v changed=%v", stClean.ControlFilesDirty, stClean.ChangedControlFiles)
	}

	// Edit AGENTS.md and add a new root file; verify status & diff detect both via airgapped sandbox!
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "AGENTS.md"), []byte("# Updated rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "NOTES.md"), []byte("new note\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stDirtyOut, err := runCLI("status", "ctrl-sess", "--json")
	if err != nil {
		t.Fatalf("status dirty failed: %v", err)
	}
	var stDirty sessionStatusOutput
	if err := json.Unmarshal([]byte(stDirtyOut), &stDirty); err != nil {
		t.Fatal(err)
	}
	if !stDirty.ControlFilesDirty || !slices.Contains(stDirty.ChangedControlFiles, "AGENTS.md") || !slices.Contains(stDirty.ChangedControlFiles, "NOTES.md") {
		t.Fatalf("expected AGENTS.md & NOTES.md in changed_control_files, got dirty=%v changed=%v", stDirty.ControlFilesDirty, stDirty.ChangedControlFiles)
	}

	diffOut, err := runCLI("diff", "ctrl-sess", "--json")
	if err != nil {
		t.Fatalf("diff dirty failed: %v", err)
	}
	var diffMap map[string]repoDiffOutput
	if err := json.Unmarshal([]byte(diffOut), &diffMap); err != nil {
		t.Fatal(err)
	}
	ctrlDiff, ok := diffMap[controlFilesDiffKey]
	if !ok || !strings.Contains(ctrlDiff.Diff, "+# Updated rules") {
		t.Fatalf("expected control-files diff containing Updated rules, got %+v", diffMap)
	}
}

func TestV060TwoTierAgentTableAndAirgappedEphemeralArgs(t *testing.T) {
	hostHome := t.TempDir()
	for _, dir := range []string{
		".pi/agent/sessions",
		".claude/projects",
		".codex",
		".gemini/antigravity-cli",
	} {
		if err := os.MkdirAll(filepath.Join(hostHome, filepath.FromSlash(dir)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, relFile := range []string{
		".pi/agent/auth.json",
		".pi/agent/settings.json",
		".claude/settings.json",
		".codex/auth.json",
		".gemini/antigravity-cli/settings.json",
	} {
		if err := os.WriteFile(filepath.Join(hostHome, filepath.FromSlash(relFile)), []byte(`{"ok":true}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	isoTrue := true
	cfg := &Config{
		Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
		State:     StateConfig{Root: filepath.Join(t.TempDir(), "state")},
		Profiles: map[string]ProfileConfig{
			"custom-iso": {
				Extends:           profileTrusted,
				IsolateAgentState: &isoTrue,
			},
		},
	}

	// Isolated profiles (`restricted`, `review`, `custom-iso`): ZERO host RW mounts across all 4 agents!
	for _, profName := range []string{profileRestricted, profileReview, "custom-iso"} {
		prof, err := resolveProfile(cfg, profName)
		if err != nil {
			t.Fatalf("resolveProfile(%s) failed: %v", profName, err)
		}
		if !profileIsolatesHostAgentState(prof) {
			t.Fatalf("expected profileIsolatesHostAgentState=true for profile %q", profName)
		}
		sessHome := filepath.Join(t.TempDir(), "home-"+profName)
		mounts, _, err := prepareSessionHomeAndMounts(cfg.Tools, sessHome, "/home/work", hostHome, nil, profileIsolatesHostAgentState(prof))
		if err != nil {
			t.Fatalf("prepareSessionHomeAndMounts(%s) failed: %v", profName, err)
		}
		for _, m := range mounts {
			if !m.ReadOnly && strings.HasPrefix(m.Source, hostHome) {
				t.Fatalf("isolated profile %q must have ZERO host RW mounts, got %+v", profName, m)
			}
		}
		// Allowlisted auth/settings files copied into isolated session home.
		if _, err := os.Stat(filepath.Join(sessHome, ".pi", "agent", "auth.json")); err != nil {
			t.Fatalf("isolated %s missing copied .pi/agent/auth.json: %v", profName, err)
		}
		if _, err := os.Stat(filepath.Join(sessHome, ".codex", "auth.json")); err != nil {
			t.Fatalf("isolated %s missing copied .codex/auth.json: %v", profName, err)
		}
	}

	// Verify airgapped dockerEphemeralRunArgs hardening flags and zero tmpfs.
	spec := newAirgappedInspectSpec(&dockerRuntime{}, defaultBuiltImage, "/tmp/ws", []string{"/bin/sh", "-c", "true"})
	args := dockerEphemeralRunArgs(spec)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run --rm",
		"--network none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt no-new-privileges",
		"-v /tmp/ws:/work:ro",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dockerEphemeralRunArgs missing %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, "--tmpfs") {
		t.Fatalf("airgapped inspect container must have zero --tmpfs mounts: %q", joined)
	}
}

func TestV060ClonePrivateGitDirStripsUnsafeMetadataAndSymlinks(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "src-repo"))
	srcGitDir := filepath.Join(repo, ".git")

	// Plant unsafe metadata + symlinks inside host .git before cloning.
	if err := os.MkdirAll(filepath.Join(srcGitDir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcGitDir, "hooks", "post-checkout"), []byte("#!/bin/sh\necho bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcGitDir, "objects", "info"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcGitDir, "objects", "info", "alternates"), []byte("/etc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcGitDir, "refs", "stash"), []byte("0000000000000000000000000000000000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(srcGitDir, "evil-link")); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(t.TempDir(), "cloned-git")
	if err := clonePrivateGitDir(srcGitDir, dstDir, false); err != nil {
		t.Fatalf("clonePrivateGitDir failed: %v", err)
	}
	for _, mustNotExist := range []string{
		filepath.Join(dstDir, "hooks", "post-checkout"),
		filepath.Join(dstDir, "objects", "info", "alternates"),
		filepath.Join(dstDir, "refs", "stash"),
		filepath.Join(dstDir, "evil-link"),
	} {
		if _, err := os.Lstat(mustNotExist); !os.IsNotExist(err) {
			t.Fatalf("expected %s stripped from cloned private .git, err=%v", mustNotExist, err)
		}
	}
	_ = ctx
}
