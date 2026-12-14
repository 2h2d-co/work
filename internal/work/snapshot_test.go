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
	"syscall"
	"testing"
)

func dirInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected Stat_t type for %s", path)
	}
	return stat.Ino
}

func TestSnapshotCommandSurface(t *testing.T) {
	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	for _, path := range [][]string{
		{"snapshot"},
		{"snapshot", "save"},
		{"snapshot", "restore"},
		{"snapshot", "list"},
		{"snapshot", "rm"},
	} {
		if _, _, err := cmd.Find(path); err != nil {
			t.Fatalf("command %v not found: %v", path, err)
		}
	}
}

func TestSnapshotSingleRepoSaveRestoreListRm(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "demo-repo"))
	ctx := t.Context()

	// Seed tracked keep.txt and .gitignore in the source repo before creating the session.
	if err := os.WriteFile(filepath.Join(repo, "keep.txt"), []byte("keep-original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("build/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "keep.txt", ".gitignore"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "add keep.txt and gitignore"); err != nil {
		t.Fatal(err)
	}

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), errOut.String(), err
	}

	if _, _, err := runCLI("init", "--force", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	onOut, errStr, err := runCLI("on", "snap-demo", "--workspace", repo, "--detach", "--json")
	if err != nil {
		t.Fatalf("work on failed: %v (stderr=%q)", err, errStr)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatalf("decode session json %q: %v", onOut, err)
	}

	// Empty list before any snapshots exist.
	emptyText, _, err := runCLI("snapshot", "list", "snap-demo")
	if err != nil {
		t.Fatalf("snapshot list empty failed: %v", err)
	}
	if emptyText != "" {
		t.Fatalf("expected empty output for no snapshots, got %q", emptyText)
	}
	emptyJSON, _, err := runCLI("snapshot", "list", "snap-demo", "--json")
	if err != nil {
		t.Fatalf("snapshot list --json empty failed: %v", err)
	}
	if strings.TrimSpace(emptyJSON) != "[]" {
		t.Fatalf("expected [] for empty snapshot list --json, got %q", emptyJSON)
	}

	ws := sess.WorkspacePath
	origIno := dirInode(t, ws)
	savedHead, err := gitResolveCommit(ctx, ws, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Prepare rich pre-snapshot state:
	// - README.md: staged edit + further unstaged edit (MM)
	// - staged-new.txt: newly staged file (A )
	// - untracked-keep.txt: untracked file
	// - build/output.bin: gitignored artifact
	// - link-to-keep: relative symlink
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("staged-readme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, ws, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("unstaged-readme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "staged-new.txt"), []byte("staged-new-content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, ws, "add", "staged-new.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "untracked-keep.txt"), []byte("untracked-before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "build"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "build", "output.bin"), []byte("compiled-artifact"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keep.txt", filepath.Join(ws, "link-to-keep")); err != nil {
		t.Fatal(err)
	}

	// Save snapshot with label.
	saveOut, errStr, err := runCLI("snapshot", "save", "snap-demo", "pre-refactor", "--json")
	if err != nil {
		t.Fatalf("snapshot save failed: %v (stderr=%q)", err, errStr)
	}
	var saved snapshotJSONOutput
	if err := json.Unmarshal([]byte(saveOut), &saved); err != nil {
		t.Fatalf("decode save json %q: %v", saveOut, err)
	}
	if saved.ID == "" || !strings.HasSuffix(saved.ID, "-pre-refactor") {
		t.Fatalf("unexpected snapshot ID %q", saved.ID)
	}
	if saved.Label != "pre-refactor" || saved.SessionID != sess.ID || saved.Host != "local" {
		t.Fatalf("unexpected saved metadata: %+v", saved)
	}
	if saved.WorkspaceMode != workspaceModeWorktree || len(saved.Repos) != 1 {
		t.Fatalf("unexpected workspace/repos in snapshot: %+v", saved)
	}
	if saved.Repos[0].WorktreeRel != "." || saved.Repos[0].HeadSHA != savedHead || !saved.Repos[0].IndexSaved {
		t.Fatalf("unexpected repo snapshot record: %+v", saved.Repos[0])
	}

	// Verify on-disk layout under <sessionDir>/snapshots/<id>/.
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
	rec, err := store.resolveSession(ctx, sess.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}
	snapDir := filepath.Join(sessionDirForRecord(stateRoot, rec), "snapshots", saved.ID)
	for _, rel := range []string{
		"manifest.json",
		"tree",
		filepath.Join("git-index", snapshotRepoIndexFileName(saved.Repos[0].Name, saved.Repos[0].WorktreeRel)),
	} {
		if _, statErr := os.Stat(filepath.Join(snapDir, rel)); statErr != nil {
			t.Fatalf("expected snapshot artifact %s: %v", rel, statErr)
		}
	}

	// Mutate working tree + Git history heavily after save:
	// (a) edit files, (b) add untracked files/dirs, (c) delete tracked & untracked & ignored files,
	// (d) make a new Git commit, (e) stage additional files after the new commit.
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("completely-rewritten\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws, "untracked-keep.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(ws, "build")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ws, "link-to-keep")); err != nil {
		t.Fatal(err)
	}
	// Replace keep.txt with a directory to test dir->file type transition during restore!
	if err := os.MkdirAll(filepath.Join(ws, "keep.txt", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "keep.txt", "nested", "junk.txt"), []byte("junk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "committed-after.txt"), []byte("new-commit-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, ws, "add", "README.md", "committed-after.txt", "staged-new.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, ws, "commit", "-m", "post-snapshot commit"); err != nil {
		t.Fatal(err)
	}
	afterCommitHead, err := gitResolveCommit(ctx, ws, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if afterCommitHead == savedHead {
		t.Fatal("expected HEAD to advance after post-snapshot commit")
	}
	if err := os.WriteFile(filepath.Join(ws, "post-untracked.txt"), []byte("should-vanish\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "post-dir", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "post-dir", "sub", "temp.txt"), []byte("gone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "post-staged.txt"), []byte("staged-after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, ws, "add", "post-staged.txt"); err != nil {
		t.Fatal(err)
	}

	// Restore snapshot by ID.
	restoreOut, errStr, err := runCLI("snapshot", "restore", "snap-demo", saved.ID, "--json")
	if err != nil {
		t.Fatalf("snapshot restore failed: %v (stderr=%q)", err, errStr)
	}
	var restored snapshotRestoreJSONOutput
	if err := json.Unmarshal([]byte(restoreOut), &restored); err != nil {
		t.Fatalf("decode restore json %q: %v", restoreOut, err)
	}
	if !restored.Restored || restored.ID != saved.ID || restored.Host != "local" {
		t.Fatalf("unexpected restore json: %+v", restored)
	}

	// Assert workspace root inode is completely unchanged (bind-mount preservation!).
	if gotIno := dirInode(t, ws); gotIno != origIno {
		t.Fatalf("workspace root inode changed: got %d, want %d", gotIno, origIno)
	}
	// Assert .git worktree pointer file is still intact and a regular file.
	gitInfo, err := os.Lstat(filepath.Join(ws, ".git"))
	if err != nil || !gitInfo.Mode().IsRegular() {
		t.Fatalf("expected .git worktree pointer file to remain intact, info=%v err=%v", gitInfo, err)
	}

	// Assert HEAD reverted to savedHead.
	restoredHead, err := gitResolveCommit(ctx, ws, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if restoredHead != savedHead {
		t.Fatalf("HEAD after restore = %s, want %s", restoredHead, savedHead)
	}

	// Assert working tree files match snapshot byte-for-byte.
	assertFileContent := func(rel string, want string) {
		t.Helper()
		data, readErr := os.ReadFile(filepath.Clean(filepath.Join(ws, rel)))
		if readErr != nil {
			t.Fatalf("read %s: %v", rel, readErr)
		}
		if string(data) != want {
			t.Fatalf("%s content = %q, want %q", rel, string(data), want)
		}
	}
	assertFileContent("README.md", "unstaged-readme\n")
	assertFileContent("keep.txt", "keep-original\n")
	assertFileContent("staged-new.txt", "staged-new-content\n")
	assertFileContent("untracked-keep.txt", "untracked-before\n")
	assertFileContent(filepath.Join("build", "output.bin"), "compiled-artifact")

	linkTarget, err := os.Readlink(filepath.Join(ws, "link-to-keep"))
	if err != nil || linkTarget != "keep.txt" {
		t.Fatalf("link-to-keep = %q (err=%v), want keep.txt", linkTarget, err)
	}

	// Assert post-snapshot files/dirs are completely gone.
	for _, gone := range []string{"committed-after.txt", "post-untracked.txt", "post-dir", "post-staged.txt"} {
		if _, statErr := os.Lstat(filepath.Join(ws, gone)); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s to be removed after restore, stat err=%v", gone, statErr)
		}
	}

	// Assert Git index (staged state) was restored accurately!
	stagedReadme, err := runGit(ctx, ws, "show", ":README.md")
	if err != nil {
		t.Fatalf("git show :README.md failed: %v", err)
	}
	if stagedReadme != "staged-readme" {
		t.Fatalf("staged README.md = %q, want %q", stagedReadme, "staged-readme")
	}
	stagedNew, err := runGit(ctx, ws, "show", ":staged-new.txt")
	if err != nil {
		t.Fatalf("git show :staged-new.txt failed: %v", err)
	}
	if stagedNew != "staged-new-content" {
		t.Fatalf("staged staged-new.txt = %q, want %q", stagedNew, "staged-new-content")
	}
	porcelain, err := runGitRaw(ctx, ws, "status", "--porcelain=v1", "-z")
	if err != nil {
		t.Fatal(err)
	}
	stagedCount, unstagedCount, untrackedCount, _ := parsePorcelainZ(porcelain)
	if stagedCount != 2 || unstagedCount != 1 || untrackedCount != 2 {
		// Staged: README.md, staged-new.txt (2)
		// Unstaged: README.md (1)
		// Untracked: untracked-keep.txt, link-to-keep (2)
		t.Fatalf("unexpected git status counts after restore: staged=%d unstaged=%d untracked=%d (porcelain=%q)",
			stagedCount, unstagedCount, untrackedCount, porcelain)
	}

	// Modify again and restore a second time using the snapshot LABEL (proves snapshot tree wasn't mutated!).
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("second-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI("snapshot", "restore", "snap-demo", "pre-refactor"); err != nil {
		t.Fatalf("second restore by label failed: %v", err)
	}
	assertFileContent("README.md", "unstaged-readme\n")

	// Save a second snapshot with the same label -> verifies collision suffix & ambiguous label error.
	save2Out, _, err := runCLI("snapshot", "save", "snap-demo", "pre-refactor", "--json")
	if err != nil {
		t.Fatalf("second snapshot save failed: %v", err)
	}
	var saved2 snapshotJSONOutput
	if err := json.Unmarshal([]byte(save2Out), &saved2); err != nil {
		t.Fatal(err)
	}
	if saved2.ID == saved.ID {
		t.Fatalf("expected unique snapshot IDs, both were %q", saved.ID)
	}
	if _, _, err := runCLI("snapshot", "restore", "snap-demo", "pre-refactor"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous snapshot error for duplicate label, got: %v", err)
	}

	// List snapshots (table and JSON).
	listText, _, err := runCLI("snapshot", "list", "snap-demo")
	if err != nil {
		t.Fatalf("snapshot list failed: %v", err)
	}
	if !strings.Contains(listText, saved.ID) || !strings.Contains(listText, saved2.ID) {
		t.Fatalf("list text missing snapshot IDs:\n%s", listText)
	}
	listJSON, _, err := runCLI("snapshot", "list", "snap-demo", "--json")
	if err != nil {
		t.Fatalf("snapshot list --json failed: %v", err)
	}
	var listed []snapshotJSONOutput
	if err := json.Unmarshal([]byte(listJSON), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 snapshots in list, got %d", len(listed))
	}

	// Remove snapshots (one with --json, one text).
	rmOut, _, err := runCLI("snapshot", "rm", "snap-demo", saved.ID, "--json")
	if err != nil {
		t.Fatalf("snapshot rm --json failed: %v", err)
	}
	var removed snapshotRemoveJSONOutput
	if err := json.Unmarshal([]byte(rmOut), &removed); err != nil {
		t.Fatal(err)
	}
	if !removed.Removed || removed.ID != saved.ID || removed.Host != "local" {
		t.Fatalf("unexpected rm json: %+v", removed)
	}
	if _, statErr := os.Stat(snapDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected snapshot dir %s to be deleted, err=%v", snapDir, statErr)
	}
	if _, _, err := runCLI("snapshot", "rm", "snap-demo", saved2.ID); err != nil {
		t.Fatalf("snapshot rm second failed: %v", err)
	}
	// Removing nonexistent snapshot fails cleanly.
	if _, _, err := runCLI("snapshot", "rm", "snap-demo", saved.ID); err == nil {
		t.Fatal("expected error removing already-deleted snapshot")
	}
}

func TestSnapshotWholeWorkspaceMultiRepoRestore(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	wsRoot := filepath.Join(t.TempDir(), "org-ws")
	if err := os.MkdirAll(filepath.Join(wsRoot, "apps"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "AGENTS.md"), []byte("root-agents-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))
	_ = initTestGitRepoAt(t, filepath.Join(wsRoot, "apps", "mobile"))

	fakeDocker := newFakeRuntime()
	runCLI := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeDocker}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), errOut.String(), err
	}

	if _, _, err := runCLI("init", "--force", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	onOut, errStr, err := runCLI("on", "ws-snap", "--workspace", wsRoot, "--workspace-root", "--repos", "api,web,apps/mobile", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on whole-workspace failed: %v (stderr=%q)", err, errStr)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}
	if sess.WorkspaceMode != workspaceModeWorkspace {
		t.Fatalf("expected workspace mode, got %q", sess.WorkspaceMode)
	}

	ctx := t.Context()
	ws := sess.WorkspacePath
	origRootIno := dirInode(t, ws)
	apiDir := filepath.Join(ws, "api")
	webDir := filepath.Join(ws, "web")
	mobileDir := filepath.Join(ws, "apps", "mobile")

	apiHeadBefore, err := gitResolveCommit(ctx, apiDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	webHeadBefore, err := gitResolveCommit(ctx, webDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	mobileHeadBefore, err := gitResolveCommit(ctx, mobileDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Pre-snapshot mutations across root + all 3 attached repos.
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("root-agents-snap\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "staged-api.txt"), []byte("api-staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, apiDir, "add", "staged-api.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "README.md"), []byte("web-edited-before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mobileDir, "notes.txt"), []byte("mobile-untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Save whole-workspace snapshot.
	saveOut, errStr, err := runCLI("snapshot", "save", "ws-snap", "multi-repo", "--json")
	if err != nil {
		t.Fatalf("snapshot save ws-snap failed: %v (stderr=%q)", err, errStr)
	}
	var saved snapshotJSONOutput
	if err := json.Unmarshal([]byte(saveOut), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Repos) != 3 {
		t.Fatalf("expected 3 repos in whole-workspace snapshot, got %+v", saved.Repos)
	}

	// Mutate everything after save: commits in api & apps/mobile, delete in web, edit & untracked at root.
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("root-agents-after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "root-extra.txt"), []byte("extra\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "api-commit.txt"), []byte("committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, apiDir, "add", "api-commit.txt", "staged-api.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, apiDir, "commit", "-m", "api post-snap commit"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(webDir, "README.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "web-junk.txt"), []byte("junk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(mobileDir, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mobileDir, "mobile-new.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, mobileDir, "add", "mobile-new.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, mobileDir, "commit", "-m", "mobile post-snap commit"); err != nil {
		t.Fatal(err)
	}

	// Restore snapshot.
	if _, errStr, err := runCLI("snapshot", "restore", "ws-snap", "multi-repo"); err != nil {
		t.Fatalf("snapshot restore ws-snap failed: %v (stderr=%q)", err, errStr)
	}

	// Verify root inode unchanged.
	if gotIno := dirInode(t, ws); gotIno != origRootIno {
		t.Fatalf("workspace root inode changed: got %d, want %d", gotIno, origRootIno)
	}

	// Verify all 3 repos' HEADs reverted and .git files remain intact.
	for _, tc := range []struct {
		dir      string
		wantHead string
	}{
		{dir: apiDir, wantHead: apiHeadBefore},
		{dir: webDir, wantHead: webHeadBefore},
		{dir: mobileDir, wantHead: mobileHeadBefore},
	} {
		gitInfo, statErr := os.Lstat(filepath.Join(tc.dir, ".git"))
		if statErr != nil || !gitInfo.Mode().IsRegular() {
			t.Fatalf("%s/.git should remain a regular worktree pointer file: info=%v err=%v", tc.dir, gitInfo, statErr)
		}
		gotHead, headErr := gitResolveCommit(ctx, tc.dir, "HEAD")
		if headErr != nil {
			t.Fatal(headErr)
		}
		if gotHead != tc.wantHead {
			t.Fatalf("%s HEAD = %s, want %s", tc.dir, gotHead, tc.wantHead)
		}
	}

	// Verify workspace root & repo file contents.
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(ws, "AGENTS.md"))); err != nil || string(data) != "root-agents-snap\n" {
		t.Fatalf("AGENTS.md = %q (err=%v), want root-agents-snap\\n", string(data), err)
	}
	if _, err := os.Lstat(filepath.Join(ws, "root-extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("root-extra.txt should be removed, err=%v", err)
	}
	if staged, err := runGit(ctx, apiDir, "show", ":staged-api.txt"); err != nil || staged != "api-staged" {
		t.Fatalf("api staged-api.txt = %q (err=%v), want api-staged", staged, err)
	}
	if _, err := os.Lstat(filepath.Join(apiDir, "api-commit.txt")); !os.IsNotExist(err) {
		t.Fatalf("api-commit.txt should be removed, err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(webDir, "README.md"))); err != nil || string(data) != "web-edited-before\n" {
		t.Fatalf("web README.md = %q (err=%v), want web-edited-before\\n", string(data), err)
	}
	if _, err := os.Lstat(filepath.Join(webDir, "web-junk.txt")); !os.IsNotExist(err) {
		t.Fatalf("web-junk.txt should be removed, err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(mobileDir, "notes.txt"))); err != nil || string(data) != "mobile-untracked\n" {
		t.Fatalf("mobile notes.txt = %q (err=%v), want mobile-untracked\\n", string(data), err)
	}
	if _, err := os.Lstat(filepath.Join(mobileDir, "mobile-new.txt")); !os.IsNotExist(err) {
		t.Fatalf("mobile-new.txt should be removed, err=%v", err)
	}
}

func TestSnapshotRejectsInvalidNamesAndTraversal(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	runCLI := func(args ...string) error {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: newFakeRuntime()}, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		return root.Execute()
	}

	if err := runCLI("init", "--force", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	badNames := []string{
		"../escape",
		"../../etc/passwd",
		"a/b",
		`a\b`,
		"..",
		".",
		".hidden",
		"foo..bar",
		"bad\x00name",
		"bad\nname",
		"   ",
	}

	for _, bad := range badNames {
		if err := runCLI("snapshot", "restore", "any-session", bad); err == nil {
			t.Fatalf("restore accepted invalid snapshot name %q", bad)
		}
		if err := runCLI("snapshot", "rm", "any-session", bad); err == nil {
			t.Fatalf("rm accepted invalid snapshot name %q", bad)
		}
		if err := runCLI("snapshot", "save", "any-session", bad); err == nil {
			t.Fatalf("save accepted invalid snapshot label %q", bad)
		}
	}
}

func TestSnapshotRemoteHostForwardingAndJSONHostPreservation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")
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

	type testCase struct {
		name         string
		cliArgs      []string
		wantArgs     []string
		remoteOutput string
		expectArray  bool
	}

	cases := []testCase{
		{
			name:         "save with label and json",
			cliArgs:      []string{"snapshot", "save", "demo", "v1", "--host", "devbox", "--json"},
			wantArgs:     []string{"snapshot", "save", "demo", "v1", "--json"},
			remoteOutput: `{"id":"20261213T112030Z-v1","label":"v1","session_id":"s1","session_name":"demo","host":"local","repos":[]}` + "\n",
		},
		{
			name:         "save without label text",
			cliArgs:      []string{"snapshot", "save", "demo", "--host", "devbox"},
			wantArgs:     []string{"snapshot", "save", "demo"},
			remoteOutput: "Saved snapshot 20261213T112030Z for session demo (s1)\n",
		},
		{
			name:         "restore with json",
			cliArgs:      []string{"snapshot", "restore", "demo", "snap-1", "--host", "devbox", "--json"},
			wantArgs:     []string{"snapshot", "restore", "demo", "snap-1", "--json"},
			remoteOutput: `{"id":"snap-1","label":"v1","session_id":"s1","session_name":"demo","host":"local","restored":true,"repos":[]}` + "\n",
		},
		{
			name:         "list with json array",
			cliArgs:      []string{"snapshot", "list", "demo", "--host", "devbox", "--json"},
			wantArgs:     []string{"snapshot", "list", "demo", "--json"},
			remoteOutput: `[{"id":"snap-1","label":"v1","session_id":"s1","session_name":"demo","host":"local","repos":[]}]` + "\n",
			expectArray:  true,
		},
		{
			name:         "rm with json",
			cliArgs:      []string{"snapshot", "rm", "demo", "snap-1", "--host", "devbox", "--json"},
			wantArgs:     []string{"snapshot", "rm", "demo", "snap-1", "--json"},
			remoteOutput: `{"id":"snap-1","label":"v1","session_id":"s1","session_name":"demo","host":"local","removed":true}` + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost string
			var gotTTY bool
			var gotArgs []string
			var out, errOut bytes.Buffer

			app := newTestAppWithFakes(&out, &errOut, nil, func(_ context.Context, host string, allocateTTY bool, args []string, _ io.Reader, stdout, _ io.Writer) error {
				gotHost = host
				gotTTY = allocateTTY
				gotArgs = slices.Clone(args)
				_, _ = io.WriteString(stdout, tc.remoteOutput)
				return nil
			})
			root := app.buildRootCommand()
			root.SetArgs(append([]string{"--config", configPath}, tc.cliArgs...))
			if err := root.Execute(); err != nil {
				t.Fatalf("command %v failed: %v", tc.cliArgs, err)
			}
			if gotHost != "remote-box" {
				t.Fatalf("remote host = %q, want remote-box", gotHost)
			}
			if gotTTY {
				t.Fatal("expected allocateTTY=false for snapshot command")
			}
			if !slices.Equal(gotArgs, prependClientProtocolArgs(tc.wantArgs)) {
				t.Fatalf("forwarded args = %#v, want %#v", gotArgs, prependClientProtocolArgs(tc.wantArgs))
			}

			if !slices.Contains(tc.cliArgs, "--json") {
				if out.String() != tc.remoteOutput {
					t.Fatalf("output = %q, want %q", out.String(), tc.remoteOutput)
				}
				return
			}

			if tc.expectArray {
				var items []map[string]any
				if err := json.Unmarshal(out.Bytes(), &items); err != nil {
					t.Fatalf("decode array json %q: %v", out.String(), err)
				}
				if len(items) != 1 || items[0]["host"] != "remote-box" {
					t.Fatalf("expected rewritten host=remote-box in array, got %+v", items)
				}
				return
			}

			var obj map[string]any
			if err := json.Unmarshal(out.Bytes(), &obj); err != nil {
				t.Fatalf("decode object json %q: %v", out.String(), err)
			}
			if obj["host"] != "remote-box" {
				t.Fatalf("expected rewritten host=remote-box, got %+v", obj)
			}
		})
	}
}

func TestSnapshotTreeWalkSkipsGitDirAndPreservesGitFileAndSyncKeepsAttachedGit(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(filepath.Join(src, ".git", "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "child-wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "child-wt", ".git"), []byte("gitdir: /host/repo/.git/worktrees/child\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "child-wt", "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app.txt", filepath.Join(src, "child-wt", "app-link")); err != nil {
		t.Fatal(err)
	}

	// Exercise the fallback walk used on Linux / non-APFS filesystems.
	dst := filepath.Join(t.TempDir(), "snap-tree")
	if err := cloneSnapshotTreeWalk(src, dst, []string{".", "child-wt"}); err != nil {
		t.Fatalf("cloneSnapshotTreeWalk failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, ".git")); !os.IsNotExist(err) {
		t.Fatalf("expected .git directory to be skipped in fallback walk, err=%v", err)
	}
	if info, err := os.Lstat(filepath.Join(dst, "child-wt", ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected regular .git worktree file to be preserved, info=%v err=%v", info, err)
	}

	// Verify syncTreeInPlace preserves a newly attached child repo's .git while removing plain untracked dirs.
	live := filepath.Join(t.TempDir(), "live")
	if err := os.MkdirAll(filepath.Join(live, "child-wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	liveGitPointer := "gitdir: /live/host/repo/.git/worktrees/child\n"
	if err := os.WriteFile(filepath.Join(live, "child-wt", ".git"), []byte(liveGitPointer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(live, "newly-attached"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "newly-attached", ".git"), []byte("gitdir: /host/other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "newly-attached", "scratch.txt"), []byte("remove-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(live, "untracked-dir", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "untracked-dir", "sub", "f.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origIno := dirInode(t, live)
	preserve := map[string]struct{}{
		filepath.Join(live, "child-wt", ".git"): {},
		filepath.Join(live, "newly-attached"):   {},
	}
	if err := syncTreeInPlacePreserving(dst, live, preserve); err != nil {
		t.Fatalf("syncTreeInPlacePreserving failed: %v", err)
	}
	if gotIno := dirInode(t, live); gotIno != origIno {
		t.Fatalf("live root inode changed: %d != %d", gotIno, origIno)
	}
	// Original live .git pointer must NOT be overwritten by snapshot's .git file.
	gotGit, err := os.ReadFile(filepath.Clean(filepath.Join(live, "child-wt", ".git")))
	if err != nil || string(gotGit) != liveGitPointer {
		t.Fatalf("live .git pointer altered: %q (err=%v)", string(gotGit), err)
	}
	// Newly attached repo's .git file is preserved, while untracked-dir is completely removed.
	if _, err := os.Lstat(filepath.Join(live, "newly-attached", ".git")); err != nil {
		t.Fatalf("expected newly-attached/.git to be preserved: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(live, "untracked-dir")); !os.IsNotExist(err) {
		t.Fatalf("expected untracked-dir to be deleted, err=%v", err)
	}
}
