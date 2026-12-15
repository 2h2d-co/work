package work

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestV053Batch4RemoveAllHandles0555DirsAndSymlinkSafety(t *testing.T) {
	base := t.TempDir()
	readOnlyDirPerm := os.FileMode(0o555)
	writableDirPerm := os.FileMode(0o700)

	// External read-only target pointed to by a symlink inside the tree being removed.
	externalDir := filepath.Join(base, "external-ro")
	externalFile := filepath.Join(externalDir, "keep.txt")
	if err := os.MkdirAll(externalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(externalFile, []byte("keep\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(externalDir, readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(externalDir, writableDirPerm)
	})

	// 1. removeAllWithRetry handles nested 0555 Go module cache dirs without touching symlink targets.
	sessionDir := filepath.Join(base, "sess-ro")
	modDir := filepath.Join(sessionDir, "home", "go", "pkg", "mod", "example.com", "pkg@v1.0.0")
	if err := os.MkdirAll(modDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/pkg\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, filepath.Join(sessionDir, "ext-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(modDir, readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(modDir), readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}

	if err := removeAllWithRetry(sessionDir); err != nil {
		t.Fatalf("removeAllWithRetry failed on 0555 dir tree: %v", err)
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sessionDir removed, stat err = %v", err)
	}
	extInfo, err := os.Lstat(externalDir)
	if err != nil {
		t.Fatalf("external target dir missing after symlink removal: %v", err)
	}
	if extInfo.Mode().Perm() != readOnlyDirPerm {
		t.Fatalf("external symlink target permissions altered: got %04o, want %04o", extInfo.Mode().Perm(), readOnlyDirPerm)
	}

	// 2. removeAllInRootWithRetry handles nested 0555 subtrees without touching symlink targets.
	rootDir := filepath.Join(base, "root-ro")
	subRO := filepath.Join(rootDir, "sub", "deep", "cache")
	if err := os.MkdirAll(subRO, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subRO, "item.txt"), []byte("ro\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, filepath.Join(rootDir, "sub", "ext-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(subRO, readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(subRO), readOnlyDirPerm); err != nil {
		t.Fatal(err)
	}

	if err := removeAllInRootWithRetry(rootDir, "sub"); err != nil {
		t.Fatalf("removeAllInRootWithRetry failed on 0555 subtree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootDir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rootDir/sub removed, stat err = %v", err)
	}
	if extInfo2, err := os.Lstat(externalDir); err != nil || extInfo2.Mode().Perm() != readOnlyDirPerm {
		t.Fatalf("external symlink target modified after root removal: info=%v err=%v", extInfo2, err)
	}
}

func TestV053Batch4RemovingSessionResumableByRmAndPruneAndNoLockDirResurrection(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-wedge"))

	createSess := func(name string) sessionRecord {
		t.Helper()
		onOut, errOut, err := runV051CLI(t, configPath, runtimes,
			"on", name, "--workspace", repo, "--no-deps", "--detach", "--json",
		)
		if err != nil {
			t.Fatalf("work on %s failed: %v\nstderr: %s", name, err, errOut)
		}
		var created sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &created); err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()
		rec, err := store.getSession(ctx, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	plant0555Cache := func(sessDir string) {
		t.Helper()
		readOnlyDirPerm := os.FileMode(0o555)
		modDir := filepath.Join(sessDir, "home", "go", "pkg", "mod", "m@v1")
		if err := os.MkdirAll(modDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "file.go"), []byte("package m\n"), 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(modDir, readOnlyDirPerm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(modDir), readOnlyDirPerm); err != nil {
			t.Fatal(err)
		}
	}

	// Part A: wedged "removing" session with 0555 dir + dirty workspace is resumable by `work rm`.
	s1 := createSess("wedged-rm")
	s1Dir := sessionDirForRecord(stateRoot, s1)
	plant0555Cache(s1Dir)
	if err := os.WriteFile(filepath.Join(s1.RepoPath, "dirty.txt"), []byte("partial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.updateSessionStatus(ctx, s1.ID, sessionStatusRemoving, time.Now()); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	_ = store.close()

	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "wedged-rm"); err != nil {
		t.Fatalf("work rm should resume wedged removing session: %v\nstderr: %s", err, errOut)
	}
	if _, err := os.Stat(s1Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wedged-rm sessionDir removed, stat err = %v", err)
	}

	// Lock acquisition on removed sessionDir must NOT resurrect sessionDir!
	unlock1, err := acquireSessionLockIfDirExists(stateRoot, s1)
	if err != nil {
		t.Fatalf("acquireSessionLockIfDirExists on missing dir failed: %v", err)
	}
	unlock1()
	unlock2, acquired, err := acquireSessionLockNonBlockingIfDirExists(stateRoot, s1)
	if err != nil || !acquired {
		t.Fatalf("acquireSessionLockNonBlockingIfDirExists on missing dir = (acquired=%t, err=%v)", acquired, err)
	}
	unlock2()
	if _, err := os.Stat(s1Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock helper resurrected removed sessionDir %s (stat err=%v)", s1Dir, err)
	}

	// Part B: wedged "removing" session is skipped by prune while locked, then reaped once unlocked.
	s2 := createSess("wedged-prune")
	s2Dir := sessionDirForRecord(stateRoot, s2)
	plant0555Cache(s2Dir)
	store2, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := store2.updateSessionStatus(ctx, s2.ID, sessionStatusRemoving, time.Now()); err != nil {
		_ = store2.close()
		t.Fatal(err)
	}
	_ = store2.close()

	// While .session.lock is held, prune must skip it (active rm in progress).
	unlockBusy, err := acquireSessionLockIfDirExists(stateRoot, s2)
	if err != nil {
		t.Fatal(err)
	}
	pruneLockedOut, errOut, err := runV051CLI(t, configPath, runtimes, "prune", "--json")
	if err != nil {
		unlockBusy()
		t.Fatalf("work prune (locked) failed: %v\nstderr: %s", err, errOut)
	}
	var lockedReport pruneJSONOutput
	if err := json.Unmarshal([]byte(pruneLockedOut), &lockedReport); err != nil {
		unlockBusy()
		t.Fatal(err)
	}
	if len(lockedReport.Items) != 0 {
		unlockBusy()
		t.Fatalf("expected prune to skip locked removing session, got %+v", lockedReport.Items)
	}
	unlockBusy()

	// Once unlocked, prune --dry-run reports interrupted_removal without deleting.
	dryOut, errOut, err := runV051CLI(t, configPath, runtimes, "prune", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("work prune --dry-run failed: %v\nstderr: %s", err, errOut)
	}
	var dryReport pruneJSONOutput
	if err := json.Unmarshal([]byte(dryOut), &dryReport); err != nil {
		t.Fatal(err)
	}
	if len(dryReport.Items) != 1 || dryReport.Items[0].ID != s2.ID || dryReport.Items[0].Reason != "interrupted_removal" || dryReport.Items[0].Pruned {
		t.Fatalf("unexpected dry-run prune report: %+v", dryReport)
	}

	// Real prune reaps the wedged removing session, removes 0555 sessionDir, and deletes SQLite row.
	pruneOut, errOut, err := runV051CLI(t, configPath, runtimes, "prune", "--json")
	if err != nil {
		t.Fatalf("work prune failed: %v\nstderr: %s", err, errOut)
	}
	var report pruneJSONOutput
	if err := json.Unmarshal([]byte(pruneOut), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Items) != 1 || report.Items[0].ID != s2.ID || report.Items[0].Reason != "interrupted_removal" || !report.Items[0].Pruned {
		t.Fatalf("unexpected prune report: %+v", report)
	}
	if _, err := os.Stat(s2Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wedged-prune sessionDir removed, stat err = %v", err)
	}
	storeCheck, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = storeCheck.close() }()
	if _, lookupErr := storeCheck.getSession(ctx, s2.ID); !errors.Is(lookupErr, errSessionNotFound) {
		t.Fatalf("expected wedged-prune deleted from SQLite, lookupErr = %v", lookupErr)
	}
}

func TestV053Batch4PruneUnlocksLockedMissingWorktree(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-prune-unlock"))
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "prune-locked", "--workspace", hostRepo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.getSession(ctx, created.ID)
	_ = store.close()
	if err != nil {
		t.Fatal(err)
	}

	wtListBefore, err := runGit(ctx, hostRepo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wtListBefore, created.WorkspacePath) || !strings.Contains(wtListBefore, "locked") {
		t.Fatalf("expected locked worktree in git worktree list before prune:\n%s", wtListBefore)
	}

	// Delete the entire session directory out-of-band so work prune takes the missing-dir path.
	sessDir := sessionDirForRecord(stateRoot, rec)
	if err := os.RemoveAll(sessDir); err != nil {
		t.Fatal(err)
	}

	pruneOut, errOut, err := runV051CLI(t, configPath, runtimes, "prune", "--json")
	if err != nil {
		t.Fatalf("work prune failed: %v\nstderr: %s", err, errOut)
	}
	var report pruneJSONOutput
	if err := json.Unmarshal([]byte(pruneOut), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Items) != 1 || report.Items[0].ID != created.ID || !report.Items[0].Pruned {
		t.Fatalf("unexpected prune report: %+v", report)
	}

	// git worktree list must NO LONGER list the pruned locked worktree!
	wtListAfter, err := runGit(ctx, hostRepo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wtListAfter, created.WorkspacePath) || strings.Contains(wtListAfter, created.Branch) {
		t.Fatalf("pruned locked worktree still registered in git worktree list:\n%s", wtListAfter)
	}

	// Host git branch -D must now succeed without "used by worktree" error!
	if _, err := runGit(ctx, hostRepo, "branch", "-D", created.Branch); err != nil {
		t.Fatalf("git branch -D %s failed after prune: %v", created.Branch, err)
	}

	// Also verify unlockMissingWorktree handles a symlinked ancestor path when target is missing.
	symRoot := t.TempDir()
	realBase := filepath.Join(symRoot, "real")
	linkBase := filepath.Join(symRoot, "link")
	if err := os.MkdirAll(realBase, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBase, linkBase); err != nil {
		t.Fatal(err)
	}
	wtRepo, err := createLinkedWorktree(ctx, "repo", hostRepo, filepath.Join(realBase, "s", "wt"), "work/sym-unlock", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(realBase, "s")); err != nil {
		t.Fatal(err)
	}
	// Pass the un-canonicalized symlink path (through linkBase) to removeLinkedWorktreeInRoot.
	symWTPath := filepath.Join(linkBase, "s", "wt")
	if err := removeLinkedWorktreeInRoot(ctx, hostRepo, filepath.Join(linkBase, "s"), symWTPath); err != nil {
		t.Fatalf("removeLinkedWorktreeInRoot via symlinked missing path failed: %v", err)
	}
	if _, err := runGit(ctx, hostRepo, "branch", "-D", wtRepo.Branch); err != nil {
		t.Fatalf("git branch -D %s failed after symlink-ancestor unlock+prune: %v", wtRepo.Branch, err)
	}
}

func TestV053Batch4DeleteBranchBaseAheadUnmergedWarningAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-del-br"))

	// Create an unmerged base branch ahead of host's local main.
	if _, err := runGit(ctx, hostRepo, "checkout", "-b", "ahead-base"); err != nil {
		t.Fatal(err)
	}
	commitTestFile(t, hostRepo, "ahead.txt", "ahead of main\n", "ahead base commit")
	if _, err := runGit(ctx, hostRepo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}

	// Subcase A: `work on --base ahead-base` with zero new commits -> `work rm --delete-branch` deletes branch cleanly.
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "sess-ahead-base", "--workspace", hostRepo, "--base", "ahead-base", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on --base ahead-base failed: %v\nstderr: %s", err, errOut)
	}
	var aheadSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &aheadSess); err != nil {
		t.Fatal(err)
	}
	if _, rmErrOut, err := runV051CLI(t, configPath, runtimes, "rm", "sess-ahead-base", "--delete-branch"); err != nil {
		t.Fatalf("work rm --delete-branch on unmodified --base session failed: %v\nstderr: %s", err, rmErrOut)
	}
	if gitBranchExists(ctx, hostRepo, aheadSess.Branch) {
		t.Fatalf("expected unmodified session branch %s (tip == BaseCommit) to be deleted", aheadSess.Branch)
	}

	// Subcase B: branch has an unmerged commit while worktree is clean at base (e.g. detached at main) ->
	// `git branch -d` refuses, `work rm --delete-branch` MUST warn, keep the branch, and finish teardown
	// (no half-deleted session left in SQLite).
	onOut2, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "sess-pushed-unmerged", "--workspace", hostRepo, "--branch", "feat/pushed-unmerged", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on sess-pushed-unmerged failed: %v\nstderr: %s", err, errOut)
	}
	var unmergedSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut2), &unmergedSess); err != nil {
		t.Fatal(err)
	}
	unmergedCommit := commitTestFile(t, unmergedSess.WorkspacePath, "unmerged.txt", "feature work\n", "feature commit")
	// Detach back to BaseCommit so checkSessionSafeToRemove passes while feat/pushed-unmerged has unmergedCommit.
	if _, err := runGit(ctx, unmergedSess.WorkspacePath, "checkout", "--detach", unmergedSess.BaseCommit); err != nil {
		t.Fatalf("git checkout --detach failed: %v", err)
	}

	_, rmErrOut, err := runV051CLI(t, configPath, runtimes, "rm", "sess-pushed-unmerged", "--delete-branch")
	if err != nil {
		t.Fatalf("work rm --delete-branch should warn and finish teardown on unmerged branch, got error: %v\nstderr: %s", err, rmErrOut)
	}
	if !strings.Contains(rmErrOut, "Warning: kept branch") || !strings.Contains(rmErrOut, "feat/pushed-unmerged") {
		t.Fatalf("expected warning about kept branch on stderr, got: %q", rmErrOut)
	}
	if gotTip, err := gitResolveCommit(ctx, hostRepo, "refs/heads/feat/pushed-unmerged"); err != nil || gotTip != unmergedCommit {
		t.Fatalf("unmerged branch feat/pushed-unmerged must be kept intact at %s, got %s (err=%v)", unmergedCommit, gotTip, err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	if _, lookupErr := store.getSession(ctx, unmergedSess.ID); !errors.Is(lookupErr, errSessionNotFound) {
		t.Fatalf("session must be fully deleted from SQLite after branch -d warning, lookupErr=%v", lookupErr)
	}

	// Subcase C: Pre-v0.5.2 JSON compatibility (BranchCreated == nil).
	// Verify JSON round-trip distinguishes nil, false, and true.
	var nilRepo attachedRepo
	if err := json.Unmarshal([]byte(`{"name":"r","branch":"work/legacy-12345678"}`), &nilRepo); err != nil {
		t.Fatal(err)
	}
	if nilRepo.BranchCreated != nil {
		t.Fatalf("expected nil BranchCreated for legacy JSON, got %v", *nilRepo.BranchCreated)
	}
	falseBytes, err := json.Marshal(attachedRepo{Name: "r", Branch: "existing", BranchCreated: boolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(falseBytes), `"branch_created":false`) {
		t.Fatalf("expected explicit branch_created:false in JSON, got %s", string(falseBytes))
	}

	// Simulate pre-v0.5.2 session with default work/<name>-<id> branch and BranchCreated == nil -> deleted!
	onLegacyDefault, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "legacy-default", "--workspace", hostRepo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on legacy-default failed: %v\nstderr: %s", err, errOut)
	}
	var legDef sessionJSONOutput
	if err := json.Unmarshal([]byte(onLegacyDefault), &legDef); err != nil {
		t.Fatal(err)
	}
	recLegDef, err := store.getSession(ctx, legDef.ID)
	if err != nil {
		t.Fatal(err)
	}
	recLegDef.AttachedRepos[0].BranchCreated = nil
	if err := store.updateSessionAttachedRepos(ctx, recLegDef.ID, recLegDef.AttachedRepos, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "legacy-default", "--delete-branch"); err != nil {
		t.Fatalf("work rm legacy-default --delete-branch failed: %v\nstderr: %s", err, errOut)
	}
	if gitBranchExists(ctx, hostRepo, legDef.Branch) {
		t.Fatalf("pre-v0.5.2 default work/* branch %s should be deleted on --delete-branch", legDef.Branch)
	}

	// Simulate pre-v0.5.2 session with custom branch name and BranchCreated == nil -> preserved!
	if _, err := runGit(ctx, hostRepo, "branch", "legacy-custom-branch"); err != nil {
		t.Fatal(err)
	}
	onLegacyCustom, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "legacy-custom", "--workspace", hostRepo, "--branch", "legacy-custom-branch", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on legacy-custom failed: %v\nstderr: %s", err, errOut)
	}
	var legCust sessionJSONOutput
	if err := json.Unmarshal([]byte(onLegacyCustom), &legCust); err != nil {
		t.Fatal(err)
	}
	recLegCust, err := store.getSession(ctx, legCust.ID)
	if err != nil {
		t.Fatal(err)
	}
	recLegCust.AttachedRepos[0].BranchCreated = nil
	if err := store.updateSessionAttachedRepos(ctx, recLegCust.ID, recLegCust.AttachedRepos, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, custErrOut, err := runV051CLI(t, configPath, runtimes, "rm", "legacy-custom", "--delete-branch")
	if err != nil {
		t.Fatalf("work rm legacy-custom --delete-branch failed: %v\nstderr: %s", err, custErrOut)
	}
	if !gitBranchExists(ctx, hostRepo, "legacy-custom-branch") {
		t.Fatal("pre-v0.5.2 non-default branch legacy-custom-branch must NOT be deleted when BranchCreated is nil")
	}
}

func TestV053Batch4RmGuardsUntrackedFilesDespiteShowUntrackedNo(t *testing.T) {
	ctx := context.Background()
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-untracked-cfg"))
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "hide-untracked", "--workspace", hostRepo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// Configure status.showUntrackedFiles=no in the repo config.
	if _, err := runGit(ctx, sess.WorkspacePath, "config", "--local", "status.showUntrackedFiles", "no"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.WorkspacePath, "unsaved-untracked.txt"), []byte("important\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "hide-untracked")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse untracked file even when status.showUntrackedFiles=no")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	if !strings.Contains(rmErr.Error(), "untracked:1") {
		t.Fatalf("expected untracked:1 in rm refusal error, got: %v", rmErr)
	}
}

func TestV053Batch4PrivateRmGuardsTagsAndRejectsDanglingHostObjects(t *testing.T) {
	ctx := context.Background()
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-priv-tags"))

	createPrivate := func(name string) sessionJSONOutput {
		t.Helper()
		onOut, errOut, err := runV051CLI(t, configPath, runtimes,
			"on", name, "--workspace", hostRepo, "--isolation", "private", "--no-deps", "--detach", "--json",
		)
		if err != nil {
			t.Fatalf("work on %s failed: %v\nstderr: %s", name, err, errOut)
		}
		var sess sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
			t.Fatal(err)
		}
		return sess
	}

	// Subcase A: Dangling object in host .git/objects MUST NOT count as saved.
	sDangling := createPrivate("priv-dangling")
	if _, err := runGit(ctx, sDangling.WorkspacePath, "checkout", "-b", "side-dangling"); err != nil {
		t.Fatal(err)
	}
	sideSHA := commitTestFile(t, sDangling.WorkspacePath, "side.txt", "side work\n", "side commit")
	if _, err := runGit(ctx, sDangling.WorkspacePath, "checkout", sDangling.Branch); err != nil {
		t.Fatal(err)
	}

	// Fetch side-dangling into hostRepo, then delete the host ref so sideSHA is a DANGLING object in host!
	if _, err := runGit(ctx, hostRepo, "fetch", sDangling.WorkspacePath, "refs/heads/side-dangling:refs/heads/tmp-dangling"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, hostRepo, "update-ref", "-d", "refs/heads/tmp-dangling"); err != nil {
		t.Fatal(err)
	}
	// Sanity-check that sideSHA exists in host's object database as a dangling commit.
	if _, _, err := runGitCapture(ctx, hostRepo, "cat-file", "-e", sideSHA+"^{commit}"); err != nil {
		t.Fatalf("expected dangling commit %s in host object db: %v", sideSHA, err)
	}

	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "priv-dangling")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse private session when commit is only a dangling host object")
	}
	if !strings.Contains(rmErr.Error(), "unsaved branch(es): side-dangling") {
		t.Fatalf("unexpected rm error for dangling host object: %v", rmErr)
	}

	// Now create a durable host ref pointing to sideSHA -> non-force rm MUST succeed.
	if _, err := runGit(ctx, hostRepo, "branch", "saved-side-ref", sideSHA); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-dangling"); err != nil {
		t.Fatalf("expected work rm to succeed once commit is reachable from durable host ref: %v\nstderr: %s", err, errOut)
	}

	// Subcase B: Lightweight and annotated commit-bearing tags pointing to unsaved commits block rm.
	sTags := createPrivate("priv-tags")
	baseSHA, err := gitResolveCommit(ctx, sTags.WorkspacePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tagSHA := commitTestFile(t, sTags.WorkspacePath, "release.txt", "tagged work\n", "tagged commit")
	if _, err := runGit(ctx, sTags.WorkspacePath, "tag", "v0-light", tagSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sTags.WorkspacePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "tag", "-a", "v0-annot", "-m", "annotated", tagSHA); err != nil {
		t.Fatal(err)
	}
	// Also create a blob-pointing tag to ensure non-commit tags don't break inspection.
	blobSHA, err := runGit(ctx, sTags.WorkspacePath, "hash-object", "-w", filepath.Join(sTags.WorkspacePath, "release.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sTags.WorkspacePath, "tag", "blob-only-tag", strings.TrimSpace(blobSHA)); err != nil {
		t.Fatal(err)
	}
	// Reset branch back to base so Ahead == 0 and tagSHA is ONLY reachable via tags!
	if _, err := runGit(ctx, sTags.WorkspacePath, "reset", "--hard", baseSHA); err != nil {
		t.Fatal(err)
	}

	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "priv-tags")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse private session with unsaved lightweight/annotated tags")
	}
	if !strings.Contains(rmErr.Error(), "unsaved tag(s): v0-annot, v0-light") {
		t.Fatalf("expected both unsaved tags in rm error, got: %v", rmErr)
	}

	// Fetch the tagged commit into a durable host ref -> non-force rm MUST succeed.
	if _, err := runGit(ctx, hostRepo, "fetch", sTags.WorkspacePath, "refs/tags/v0-light:refs/tags/v0-light"); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-tags"); err != nil {
		t.Fatalf("expected work rm to succeed once tagged commit is saved in host: %v\nstderr: %s", err, errOut)
	}
}

func TestV053Batch4PrivateCloneStripsHostStashAndInspectsUnsavedStashEntries(t *testing.T) {
	ctx := context.Background()
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-with-stash"))
	// Create a stash in the HOST repository.
	if err := os.WriteFile(filepath.Join(hostRepo, "README.md"), []byte("host stash wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, hostRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "stash", "push", "-m", "host wip"); err != nil {
		t.Fatalf("host git stash push failed: %v", err)
	}
	hostStashSHA, err := gitResolveCommit(ctx, hostRepo, "refs/stash")
	if err != nil {
		t.Fatalf("expected host refs/stash: %v", err)
	}

	// 1. Fresh private session cloned from host repo with stash MUST strip refs/stash and allow clean rm.
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "priv-no-host-stash", "--workspace", hostRepo, "--isolation", "private", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on private failed: %v\nstderr: %s", err, errOut)
	}
	var privSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &privSess); err != nil {
		t.Fatal(err)
	}
	if _, _, stashErr := runGitCapture(ctx, privSess.WorkspacePath, "rev-parse", "--verify", "-q", "refs/stash"); stashErr == nil {
		t.Fatal("fresh private clone must not inherit host refs/stash")
	}
	if _, err := os.Stat(filepath.Join(privSess.WorkspacePath, ".git", "logs", "refs", "stash")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh private clone must not inherit host logs/refs/stash, stat err=%v", err)
	}

	// 2. Simulate a pre-v0.5.3 private clone that DID inherit host's stash commit -> must NOT falsely fail rm!
	if _, err := runGit(ctx, privSess.WorkspacePath, "update-ref", "refs/stash", hostStashSHA); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-no-host-stash"); err != nil {
		t.Fatalf("expected private session with only host-saved stash commit to remove cleanly: %v\nstderr: %s", err, errOut)
	}

	// 3. New stash inside private session blocks rm, is preserved on fork --dirty, and stripped on clean fork.
	onOut2, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "priv-own-stash", "--workspace", hostRepo, "--isolation", "private", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on priv-own-stash failed: %v\nstderr: %s", err, errOut)
	}
	var stashSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut2), &stashSess); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stashSess.WorkspacePath, "README.md"), []byte("session-only stash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, stashSess.WorkspacePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "stash", "push", "-m", "session wip"); err != nil {
		t.Fatal(err)
	}

	// Clean fork strips src's refs/stash.
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "fork", "priv-own-stash", "priv-clean-fork", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("clean fork failed: %v\nstderr: %s", err, errOut)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-clean-fork"); err != nil {
		t.Fatalf("expected clean fork to strip refs/stash and rm cleanly: %v\nstderr: %s", err, errOut)
	}

	// Dirty fork preserves src's refs/stash so non-force rm on the dirty fork refuses!
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "fork", "priv-own-stash", "priv-dirty-fork", "--dirty", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("dirty fork failed: %v\nstderr: %s", err, errOut)
	}
	_, _, dirtyForkRmErr := runV051CLI(t, configPath, runtimes, "rm", "priv-dirty-fork")
	if dirtyForkRmErr == nil || !strings.Contains(dirtyForkRmErr.Error(), "stashed changes present") {
		t.Fatalf("expected dirty fork rm to refuse preserved unsaved stash, got: %v", dirtyForkRmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-dirty-fork", "--force"); err != nil {
		t.Fatalf("force rm priv-dirty-fork failed: %v\nstderr: %s", err, errOut)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-own-stash", "--force"); err != nil {
		t.Fatalf("force rm priv-own-stash failed: %v\nstderr: %s", err, errOut)
	}
}

func TestV053Batch4UnattachedRootGitMigratedCloneAndPreV051DirtyFork(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	// Subcase A: Unattached workspace-root `.git` + enhanced unattachedGitRepoSignature.
	wsRoot := filepath.Join(t.TempDir(), "ws-root-git")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "NOTES.md"), []byte("notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "ws-unattached-root", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on ws-unattached-root failed: %v\nstderr: %s", err, errOut)
	}
	var wsSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &wsSess); err != nil {
		t.Fatal(err)
	}

	// Run `git init` at workspace root (unattached root .git).
	if _, err := runGit(ctx, wsSess.WorkspacePath, "init"); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "ws-unattached-root")
	if rmErr == nil {
		t.Fatal("expected non-force work rm to refuse unattached workspace-root .git")
	}
	if !strings.Contains(rmErr.Error(), ".git") {
		t.Fatalf("expected .git in rm refusal error, got: %v", rmErr)
	}

	// sessionReposForSnapshot MUST NOT misclassify unattached workspace-root .git as an attached repo.
	if repos := sessionReposForSnapshot(sessionRecord{
		WorkspaceMode: workspaceModeWorkspace,
		RepoPath:      wsSess.WorkspacePath,
	}); len(repos) != 0 {
		t.Fatalf("sessionReposForSnapshot misclassified whole-workspace root .git as attached repo: %+v", repos)
	}

	// Test enhanced unattachedGitRepoSignature detects dirty working tree, untracked files, branches, and stashes.
	unattachedDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "unattached-sig"))
	sigClean := unattachedGitRepoSignature(unattachedDir)

	// 1. Tracked file edit changes signature.
	if err := os.WriteFile(filepath.Join(unattachedDir, "README.md"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sigDirty := unattachedGitRepoSignature(unattachedDir); sigDirty == sigClean {
		t.Fatal("unattachedGitRepoSignature did not change on working-tree modification")
	}
	if _, err := runGit(ctx, unattachedDir, "checkout", "--", "README.md"); err != nil {
		t.Fatal(err)
	}

	// 2. Untracked file changes signature.
	if err := os.WriteFile(filepath.Join(unattachedDir, "new-untracked.txt"), []byte("u\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sigUntracked := unattachedGitRepoSignature(unattachedDir); sigUntracked == sigClean {
		t.Fatal("unattachedGitRepoSignature did not change on untracked file")
	}
	if err := os.Remove(filepath.Join(unattachedDir, "new-untracked.txt")); err != nil {
		t.Fatal(err)
	}

	// 3. New branch changes signature.
	if _, err := runGit(ctx, unattachedDir, "branch", "extra-branch"); err != nil {
		t.Fatal(err)
	}
	if sigBranch := unattachedGitRepoSignature(unattachedDir); sigBranch == sigClean {
		t.Fatal("unattachedGitRepoSignature did not change on new branch")
	}
	if _, err := runGit(ctx, unattachedDir, "branch", "-D", "extra-branch"); err != nil {
		t.Fatal(err)
	}

	// 4. Stash changes signature.
	if err := os.WriteFile(filepath.Join(unattachedDir, "README.md"), []byte("stash me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, unattachedDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "stash", "push", "-m", "wip"); err != nil {
		t.Fatal(err)
	}
	if sigStash := unattachedGitRepoSignature(unattachedDir); sigStash == sigClean {
		t.Fatal("unattachedGitRepoSignature did not change on stash")
	}
	if _, err := runGit(ctx, unattachedDir, "stash", "drop"); err != nil {
		t.Fatal(err)
	}
	if sigBack := unattachedGitRepoSignature(unattachedDir); sigBack != sigClean {
		t.Fatalf("unattachedGitRepoSignature did not return to baseline after reverting changes: %s != %s", sigBack, sigClean)
	}

	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "ws-unattached-root", "--force"); err != nil {
		t.Fatalf("force rm ws-unattached-root failed: %v\nstderr: %s", err, errOut)
	}

	// Subcase B: Migrated v1 `clone` session (WorkspaceMode == "clone", AttachedRepos == nil)
	// MUST be checked by work rm, work status, and work diff!
	cloneHost := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "clone-host"))
	baseCommit, err := gitResolveCommit(ctx, cloneHost, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	cloneSessID := "11111111-2222-4333-8444-555555555555"
	projKey := projectKeyForPath(cloneHost)
	cloneSessDir := filepath.Join(stateRoot, projKey, cloneSessID)
	cloneRepoPath := filepath.Join(cloneSessDir, "workspace")
	cloneHomePath := filepath.Join(cloneSessDir, "home")
	cloneLogsPath := filepath.Join(cloneSessDir, "logs")
	for _, d := range []string{cloneHomePath, cloneLogsPath} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runGit(ctx, cloneSessDir, "clone", cloneHost, cloneRepoPath); err != nil {
		t.Fatalf("git clone for migrated session failed: %v", err)
	}
	if err := recordCopiedIgnoredFiles(cloneSessDir, ".", nil); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.createSession(ctx, projectRecord{
		Key:        projKey,
		SourcePath: cloneHost,
		CreatedAt:  now,
		UpdatedAt:  now,
	}, sessionRecord{
		ID:                   cloneSessID,
		ProjectKey:           projKey,
		SourcePath:           cloneHost,
		Name:                 "migrated-clone",
		RepoPath:             cloneRepoPath,
		HomePath:             cloneHomePath,
		LogsPath:             cloneLogsPath,
		ContainerProjectPath: "/dev/clone-host",
		ContainerHome:        defaultContainerHome,
		ContainerName:        "work-" + cloneSessID,
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeClone,
		IsolationMode:        isolationWorktree, // default written by v4 migration!
		AttachedRepos:        nil,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		Branch:               "main",
		BaseCommit:           baseCommit,
		Status:               sessionStatusStopped,
		CreatedAt:            now,
		UpdatedAt:            now,
	}); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	_ = store.close()

	// Dirty edit in migrated clone -> work rm MUST refuse; work status & work diff MUST report it!
	if err := os.WriteFile(filepath.Join(cloneRepoPath, "README.md"), []byte("dirty clone edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	statusOut, errOut, err := runV051CLI(t, configPath, runtimes, "status", "migrated-clone", "--json")
	if err != nil {
		t.Fatalf("work status on migrated-clone failed: %v\nstderr: %s", err, errOut)
	}
	var cloneStatus sessionStatusOutput
	if err := json.Unmarshal([]byte(statusOut), &cloneStatus); err != nil {
		t.Fatal(err)
	}
	if len(cloneStatus.Repos) != 1 || !cloneStatus.Repos[0].Dirty {
		t.Fatalf("expected 1 dirty repo in migrated-clone status, got %+v", cloneStatus.Repos)
	}
	diffOut, errOut, err := runV051CLI(t, configPath, runtimes, "diff", "migrated-clone")
	if err != nil {
		t.Fatalf("work diff on migrated-clone failed: %v\nstderr: %s", err, errOut)
	}
	if !strings.Contains(diffOut, "+dirty clone edit") {
		t.Fatalf("expected dirty clone edit in work diff output, got:\n%s", diffOut)
	}
	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "migrated-clone")
	if rmErr == nil {
		t.Fatal("expected non-force work rm to refuse dirty migrated clone session")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("migrated clone rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	// Clean the edit -> non-force work rm MUST succeed!
	if _, err := runGit(ctx, cloneRepoPath, "checkout", "--", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "migrated-clone"); err != nil {
		t.Fatalf("expected clean migrated-clone rm to succeed: %v\nstderr: %s", err, errOut)
	}

	// Subcase C: Pre-v0.5.1 whole-workspace session (missing control-files.json) forked with `--dirty`
	// MUST keep control-files.json absent so the dirty fork ALSO fails closed on non-force rm!
	onLegacyOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "pre-v051-ws", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on pre-v051-ws failed: %v\nstderr: %s", err, errOut)
	}
	var legWS sessionJSONOutput
	if err := json.Unmarshal([]byte(onLegacyOut), &legWS); err != nil {
		t.Fatal(err)
	}
	storeLeg, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	legRec, err := storeLeg.getSession(ctx, legWS.ID)
	if err != nil {
		_ = storeLeg.close()
		t.Fatal(err)
	}
	if err := os.Remove(controlFilesManifestPath(sessionDirForRecord(stateRoot, legRec))); err != nil {
		_ = storeLeg.close()
		t.Fatal(err)
	}
	// Edit root control file before dirty fork.
	if err := os.WriteFile(filepath.Join(legWS.WorkspacePath, "NOTES.md"), []byte("dirty legacy note\n"), 0o600); err != nil {
		_ = storeLeg.close()
		t.Fatal(err)
	}

	forkOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"fork", "pre-v051-ws", "pre-v051-dirty-fork", "--dirty", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		_ = storeLeg.close()
		t.Fatalf("work fork --dirty on pre-v051-ws failed: %v\nstderr: %s", err, errOut)
	}
	var forkedWS forkSessionJSONOutput
	if err := json.Unmarshal([]byte(forkOut), &forkedWS); err != nil {
		_ = storeLeg.close()
		t.Fatal(err)
	}
	forkRec, err := storeLeg.getSession(ctx, forkedWS.ID)
	_ = storeLeg.close()
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(controlFilesManifestPath(sessionDirForRecord(stateRoot, forkRec))); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dirty fork of pre-v051 session must keep control-files.json absent, stat err=%v", statErr)
	}
	_, _, forkRmErr := runV051CLI(t, configPath, runtimes, "rm", "pre-v051-dirty-fork")
	if forkRmErr == nil || !strings.Contains(forkRmErr.Error(), "control-files manifest missing") {
		t.Fatalf("expected non-force rm of dirty fork to fail closed with control-files manifest missing, got: %v", forkRmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "pre-v051-dirty-fork", "--force"); err != nil {
		t.Fatalf("force rm pre-v051-dirty-fork failed: %v\nstderr: %s", err, errOut)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "pre-v051-ws", "--force"); err != nil {
		t.Fatalf("force rm pre-v051-ws failed: %v\nstderr: %s", err, errOut)
	}
}

func TestV053Batch4CopiedIgnoredAbsentBaselineAndMissingManifestFailClosed(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-ci-guards"))
	commitTestFile(t, repo, ".gitignore", ".env\n.env.*\n!.env.example\nlocal.secret.json\n", "add gitignore")
	commitTestFile(t, repo, ".env.example", "API_KEY=placeholder\n", "add tracked env example")
	commitTestFile(t, repo, "work.toml", "copy_ignored = [\"local.secret.json\"]\n", "add work.toml")

	// Subcase A: New session without --copy-env or existing ignored files STILL writes explicit copied-ignored.json.
	plainRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-plain-ci"))
	onPlainOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "plain-ci", "--workspace", plainRepo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on plain-ci failed: %v\nstderr: %s", err, errOut)
	}
	var plainSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onPlainOut), &plainSess); err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	plainRec, err := store.getSession(ctx, plainSess.ID)
	if err != nil {
		t.Fatal(err)
	}
	plainManifest, plainFound, err := readCopiedIgnoredManifest(sessionDirForRecord(stateRoot, plainRec))
	if err != nil || !plainFound || len(plainManifest) != 0 {
		t.Fatalf("expected explicit empty copied-ignored.json for new session, got (%+v, found=%t, err=%v)", plainManifest, plainFound, err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "plain-ci"); err != nil {
		t.Fatalf("rm plain-ci failed: %v\nstderr: %s", err, errOut)
	}

	// Subcase B: Requested --copy-env and copy_ignored paths that are ABSENT at creation are recorded
	// with absent sentinel and protect files created later at those paths!
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "absent-ci", "--workspace", repo, "--copy-env", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on absent-ci failed: %v\nstderr: %s", err, errOut)
	}
	var absentSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &absentSess); err != nil {
		t.Fatal(err)
	}
	absentRec, err := store.getSession(ctx, absentSess.ID)
	if err != nil {
		t.Fatal(err)
	}
	absentDir := sessionDirForRecord(stateRoot, absentRec)
	manifest, found, err := readCopiedIgnoredManifest(absentDir)
	if err != nil || !found {
		t.Fatalf("expected copied-ignored.json for absent-ci, got found=%t err=%v", found, err)
	}
	if manifest[".env.local"] != copiedIgnoredAbsentSentinel {
		t.Fatalf("expected .env.local absent sentinel in copied-ignored.json, got %+v", manifest)
	}
	if manifest["local.secret.json"] != copiedIgnoredAbsentSentinel {
		t.Fatalf("expected local.secret.json absent sentinel in copied-ignored.json, got %+v", manifest)
	}
	// Untouched absent-baseline session is clean.
	if err := checkSessionSafeToRemoveInDir(ctx, absentDir, absentRec); err != nil {
		t.Fatalf("expected untouched absent-baseline session to be clean, got: %v", err)
	}

	// Creating .env.local later inside the session MUST block non-force work rm!
	if err := os.WriteFile(filepath.Join(absentSess.WorkspacePath, ".env.local"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "absent-ci")
	if rmErr == nil || !strings.Contains(rmErr.Error(), ".env.local") {
		t.Fatalf("expected work rm to refuse newly created .env.local, got: %v", rmErr)
	}
	if err := os.Remove(filepath.Join(absentSess.WorkspacePath, ".env.local")); err != nil {
		t.Fatal(err)
	}

	// Creating configured copy_ignored file local.secret.json later MUST block non-force work rm!
	if err := os.WriteFile(filepath.Join(absentSess.WorkspacePath, "local.secret.json"), []byte(`{"k":"v"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "absent-ci")
	if rmErr == nil || !strings.Contains(rmErr.Error(), "local.secret.json") {
		t.Fatalf("expected work rm to refuse newly created local.secret.json, got: %v", rmErr)
	}
	if err := os.Remove(filepath.Join(absentSess.WorkspacePath, "local.secret.json")); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "absent-ci"); err != nil {
		t.Fatalf("expected work rm to succeed once added ignored files are removed: %v\nstderr: %s", err, errOut)
	}

	// Subcase C: Pre-v0.5.2 session with MISSING copied-ignored.json fails closed when gitignored
	// .env* or configured copy_ignored files exist, while ignoring tracked .env.example.
	onLegOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "legacy-ci", "--workspace", repo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on legacy-ci failed: %v\nstderr: %s", err, errOut)
	}
	var legCISess sessionJSONOutput
	if err := json.Unmarshal([]byte(onLegOut), &legCISess); err != nil {
		t.Fatal(err)
	}
	legCIRec, err := store.getSession(ctx, legCISess.ID)
	if err != nil {
		t.Fatal(err)
	}
	legCIDir := sessionDirForRecord(stateRoot, legCIRec)
	if err := os.Remove(copiedIgnoredManifestPath(legCIDir)); err != nil {
		t.Fatal(err)
	}

	// With only tracked .env.example present, missing copied-ignored.json is clean (no false positive).
	if err := checkSessionSafeToRemoveInDir(ctx, legCIDir, legCIRec); err != nil {
		t.Fatalf("expected missing copied-ignored.json with only tracked .env.example to pass, got: %v", err)
	}

	// Add gitignored .env -> non-force work rm MUST fail closed!
	if err := os.WriteFile(filepath.Join(legCISess.WorkspacePath, ".env"), []byte("SECRET=legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "legacy-ci")
	if rmErr == nil || !strings.Contains(rmErr.Error(), "copied-ignored manifest missing") || !strings.Contains(rmErr.Error(), ".env") {
		t.Fatalf("expected fail-closed missing copied-ignored manifest error citing .env, got: %v", rmErr)
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}

	// Dirty fork of pre-v0.5.2 session preserves missing copied-ignored.json and ALSO fails closed!
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "fork", "legacy-ci", "legacy-ci-fork", "--dirty", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("dirty fork of legacy-ci failed: %v\nstderr: %s", err, errOut)
	}
	_, _, forkRmErr := runV051CLI(t, configPath, runtimes, "rm", "legacy-ci-fork")
	if forkRmErr == nil || !strings.Contains(forkRmErr.Error(), "copied-ignored manifest missing") {
		t.Fatalf("expected dirty fork rm to fail closed on missing copied-ignored.json, got: %v", forkRmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "legacy-ci-fork", "--force"); err != nil {
		t.Fatalf("force rm legacy-ci-fork failed: %v\nstderr: %s", err, errOut)
	}

	// Replace .env with configured copy_ignored file local.secret.json -> ALSO fails closed!
	if err := os.Remove(filepath.Join(legCISess.WorkspacePath, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legCISess.WorkspacePath, "local.secret.json"), []byte(`{"legacy":true}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "legacy-ci")
	if rmErr == nil || !strings.Contains(rmErr.Error(), "copied-ignored manifest missing") || !strings.Contains(rmErr.Error(), "local.secret.json") {
		t.Fatalf("expected fail-closed missing copied-ignored manifest error citing local.secret.json, got: %v", rmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "legacy-ci", "--force"); err != nil {
		t.Fatalf("force rm legacy-ci failed: %v\nstderr: %s", err, errOut)
	}
}
