package work

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func commitTestFile(t *testing.T, repoDir string, relPath string, content string, message string) string {
	t.Helper()
	ctx := context.Background()
	full := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoDir, "add", relPath); err != nil {
		t.Fatalf("git add %s: %v", relPath, err)
	}
	if _, err := runGit(ctx, repoDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", message); err != nil {
		t.Fatalf("git commit %s: %v", message, err)
	}
	sha, err := gitResolveCommit(ctx, repoDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// Item #9: Unattached Git repositories created/cloned inside whole-workspace sessions
// must be surfaced by status/diff and block non-force work rm without crashing diff.
func TestV052Batch5Item9UnattachedGitReposInWorkspace(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "ws-unattached")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "README.md"), []byte("workspace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "unattached-sess", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatalf("decode on JSON: %v\n%s", err, onOut)
	}

	// Create two unattached Git repos inside the session workspace (top-level and nested).
	initTestGitRepoAt(t, filepath.Join(created.WorkspacePath, "scratch-repo"))
	initTestGitRepoAt(t, filepath.Join(created.WorkspacePath, "tools", "nested-repo"))

	// work status --json must mark control_files_dirty and list both unattached repo markers.
	statusJSON, errOut, err := runV051CLI(t, configPath, runtimes, "status", "unattached-sess", "--json")
	if err != nil {
		t.Fatalf("work status failed: %v\nstderr: %s", err, errOut)
	}
	var st sessionStatusOutput
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatalf("decode status JSON: %v\n%s", err, statusJSON)
	}
	if !st.ControlFilesDirty {
		t.Fatalf("expected control_files_dirty=true, got %+v", st)
	}
	wantMarkers := []string{"scratch-repo/.git", "tools/nested-repo/.git"}
	if !slices.Equal(st.ChangedControlFiles, wantMarkers) {
		t.Fatalf("changed_control_files = %v, want %v", st.ChangedControlFiles, wantMarkers)
	}

	// work diff (text, --stat, and --json) must handle unattached repo markers cleanly without crashing.
	diffText, errOut, err := runV051CLI(t, configPath, runtimes, "diff", "unattached-sess")
	if err != nil {
		t.Fatalf("work diff text failed: %v\nstderr: %s", err, errOut)
	}
	if !strings.Contains(diffText, "added unattached git repository: scratch-repo") ||
		!strings.Contains(diffText, "added unattached git repository: tools/nested-repo") {
		t.Fatalf("unexpected diff text:\n%s", diffText)
	}
	statText, errOut, err := runV051CLI(t, configPath, runtimes, "diff", "unattached-sess", "--stat")
	if err != nil {
		t.Fatalf("work diff --stat failed: %v\nstderr: %s", err, errOut)
	}
	if !strings.Contains(statText, "scratch-repo (unattached git repository added)") {
		t.Fatalf("unexpected diff --stat:\n%s", statText)
	}
	diffJSON, errOut, err := runV051CLI(t, configPath, runtimes, "diff", "unattached-sess", "--json")
	if err != nil {
		t.Fatalf("work diff --json failed: %v\nstderr: %s", err, errOut)
	}
	var diffMap map[string]repoDiffOutput
	if err := json.Unmarshal([]byte(diffJSON), &diffMap); err != nil {
		t.Fatalf("decode diff JSON: %v\n%s", err, diffJSON)
	}
	if !slices.Equal(diffMap[controlFilesDiffKey].ChangedControlFiles, wantMarkers) {
		t.Fatalf("diff changed_control_files = %v, want %v", diffMap[controlFilesDiffKey].ChangedControlFiles, wantMarkers)
	}

	// Non-force work rm must refuse with ExitPolicyRefused / ErrCodeDirtyWorktree.
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "unattached-sess")
	if rmErr == nil {
		t.Fatal("expected non-force work rm to refuse unattached git repo")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v), want (%d, %q)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr, ExitPolicyRefused, ErrCodeDirtyWorktree)
	}
	if !strings.Contains(rmErr.Error(), "scratch-repo/.git") {
		t.Fatalf("expected scratch-repo/.git in error, got: %v", rmErr)
	}

	// Force removal succeeds cleanly.
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "unattached-sess", "--force"); err != nil {
		t.Fatalf("work rm --force failed: %v\nstderr: %s", err, errOut)
	}
}

// Item #10: resolveSession precedence must be exact UUID -> exact name -> unique UUID prefix (>= 4 chars).
func TestV052Batch5Item10ResolveSessionPrecedence(t *testing.T) {
	store, err := openStateStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	proj := projectRecord{
		Key:        "--proj--",
		SourcePath: "/Users/dev/proj",
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	sessA := sessionRecord{
		ID:                   "deadbeef-1111-4111-8111-111111111111",
		ProjectKey:           proj.Key,
		SourcePath:           proj.SourcePath,
		Name:                 "other-name",
		RepoPath:             "/state/a/workspace",
		HomePath:             "/state/a/home",
		LogsPath:             "/state/a/logs",
		ContainerProjectPath: "/dev/proj",
		ContainerHome:        "/home/work",
		ContainerName:        "work-deadbeef-1111",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
		Image:                "debian:13-slim",
		Shell:                "/bin/bash",
		Branch:               "work/a",
		Status:               sessionStatusStopped,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	sessB := sessA
	sessB.ID = "cafe5678-2222-4222-8222-222222222222"
	sessB.Name = "deadbeef" // Exact name collides with sessA's 8-char UUID prefix!
	sessB.ContainerName = "work-cafe5678-2222"
	sessB.Branch = "work/b"

	sessC := sessA
	sessC.ID = "cafe9999-3333-4333-8333-333333333333"
	sessC.Name = "ab" // Short 2-char name must still resolve by exact name!
	sessC.ContainerName = "work-cafe9999-3333"
	sessC.Branch = "work/c"

	for _, rec := range []sessionRecord{sessA, sessB, sessC} {
		if err := store.createSession(ctx, proj, rec); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Exact UUID wins.
	got, err := store.resolveSession(ctx, sessA.ID)
	if err != nil || got.ID != sessA.ID {
		t.Fatalf("resolve exact UUID = (%q, %v), want %q", got.ID, err, sessA.ID)
	}

	// 2. Exact name ALWAYS wins over another session's UUID prefix!
	got, err = store.resolveSession(ctx, "deadbeef")
	if err != nil || got.ID != sessB.ID {
		t.Fatalf("resolve exact name colliding with UUID prefix = (%q, %v), want %q", got.ID, err, sessB.ID)
	}

	// 3. Unique 4+ char UUID prefix still resolves when no exact UUID/name matches.
	got, err = store.resolveSession(ctx, "dead")
	if err != nil || got.ID != sessA.ID {
		t.Fatalf("resolve 4-char UUID prefix = (%q, %v), want %q", got.ID, err, sessA.ID)
	}
	got, err = store.resolveSession(ctx, "cafe5678")
	if err != nil || got.ID != sessB.ID {
		t.Fatalf("resolve 8-char UUID prefix = (%q, %v), want %q", got.ID, err, sessB.ID)
	}

	// 4. Ambiguous 4+ char UUID prefix fails with errSessionAmbiguous.
	if _, err := store.resolveSession(ctx, "cafe"); !errors.Is(err, errSessionAmbiguous) {
		t.Fatalf("ambiguous prefix error = %v, want errSessionAmbiguous", err)
	}

	// 5. Short (< 4 char) strings do NOT match UUID prefixes, but DO match exact names.
	if _, err := store.resolveSession(ctx, "dea"); !errors.Is(err, errSessionNotFound) {
		t.Fatalf("3-char UUID prefix error = %v, want errSessionNotFound", err)
	}
	got, err = store.resolveSession(ctx, "ab")
	if err != nil || got.ID != sessC.ID {
		t.Fatalf("short exact name = (%q, %v), want %q", got.ID, err, sessC.ID)
	}
}

// Item #11: Private session work rm checks other local branches, detached HEAD, and refs/stash.
func TestV052Batch5Item11PrivateRmChecksBranchesDetachedAndStash(t *testing.T) {
	ctx := context.Background()
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-repo"))

	// Helper to create a clean private session.
	createPrivate := func(name string) sessionJSONOutput {
		onOut, errOut, err := runV051CLI(t, configPath, runtimes,
			"on", name, "--workspace", hostRepo, "--isolation", "private", "--no-deps", "--detach", "--json",
		)
		if err != nil {
			t.Fatalf("work on %s failed: %v\nstderr: %s", name, err, errOut)
		}
		var out sessionJSONOutput
		if err := json.Unmarshal([]byte(onOut), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Case A: Commit made on a SECOND branch while HEAD is back on the clean session branch (Ahead == 0).
	sessBranches := createPrivate("priv-branches")
	if _, err := runGit(ctx, sessBranches.WorkspacePath, "checkout", "-b", "side-work"); err != nil {
		t.Fatal(err)
	}
	sideSHA := commitTestFile(t, sessBranches.WorkspacePath, "side.txt", "unsaved side work\n", "side commit")
	if _, err := runGit(ctx, sessBranches.WorkspacePath, "checkout", sessBranches.Branch); err != nil {
		t.Fatal(err)
	}

	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "priv-branches")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse private session with unsaved secondary branch")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	if !strings.Contains(rmErr.Error(), "side-work") {
		t.Fatalf("expected side-work in rm refusal error, got: %v", rmErr)
	}

	// Once the side-work commit is fetched into hostRepo, non-force work rm succeeds!
	if _, err := runGit(ctx, hostRepo, "fetch", "--no-tags", sessBranches.WorkspacePath, "refs/heads/side-work:refs/heads/imported-side"); err != nil {
		t.Fatal(err)
	}
	if hostSHA, err := gitResolveCommit(ctx, hostRepo, "refs/heads/imported-side"); err != nil || hostSHA != sideSHA {
		t.Fatalf("expected host imported-side=%s, got %s (err=%v)", sideSHA, hostSHA, err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-branches"); err != nil {
		t.Fatalf("expected work rm to succeed after side-work commit exists on host: %v\nstderr: %s", err, errOut)
	}

	// Case B: Detached HEAD on an orphan commit (Ahead == 0 relative to BaseCommit because no shared ancestor).
	sessDetached := createPrivate("priv-detached")
	if _, err := runGit(ctx, sessDetached.WorkspacePath, "checkout", "--orphan", "temp-orphan"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sessDetached.WorkspacePath, "rm", "-rf", "."); err != nil {
		t.Fatal(err)
	}
	orphanSHA := commitTestFile(t, sessDetached.WorkspacePath, "orphan.txt", "detached orphan work\n", "orphan commit")
	if _, err := runGit(ctx, sessDetached.WorkspacePath, "checkout", "--detach", orphanSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sessDetached.WorkspacePath, "branch", "-D", "temp-orphan"); err != nil {
		t.Fatal(err)
	}

	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "priv-detached")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse private session with unsaved detached HEAD")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("detached rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	if !strings.Contains(rmErr.Error(), "detached HEAD") {
		t.Fatalf("expected detached HEAD in rm error, got: %v", rmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-detached", "--force"); err != nil {
		t.Fatalf("force rm priv-detached failed: %v\nstderr: %s", err, errOut)
	}

	// Case C: Stashed changes (refs/stash) with otherwise clean working tree and Ahead == 0.
	sessStash := createPrivate("priv-stash")
	if err := os.WriteFile(filepath.Join(sessStash.WorkspacePath, "README.md"), []byte("stashed edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, sessStash.WorkspacePath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "stash", "push", "-m", "wip"); err != nil {
		t.Fatalf("git stash push failed: %v", err)
	}

	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "priv-stash")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse private session with stashed changes")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("stash rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	if !strings.Contains(rmErr.Error(), "stashed changes present") {
		t.Fatalf("expected stashed changes present in rm error, got: %v", rmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "priv-stash", "--force"); err != nil {
		t.Fatalf("force rm priv-stash failed: %v\nstderr: %s", err, errOut)
	}
}

// Item #12a: Snapshot restore must refuse before mutating any refs/files when a recorded
// branch is checked out in another worktree.
func TestV052Batch5Item12aSnapshotRestoreBranchOwnershipGuard(t *testing.T) {
	ctx := context.Background()
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "ws-snap-guard")
	repoA := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "snap-guard", "--workspace", wsRoot, "--repos", "repo-a,repo-b", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// Save snapshot S1 while both repos are on sess.Branch.
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "snapshot", "save", "snap-guard", "s1"); err != nil {
		t.Fatalf("snapshot save failed: %v\nstderr: %s", err, errOut)
	}

	// Mutate repo-a and detach repo-b in session, then check out sess.Branch in host repo-b!
	wtA := filepath.Join(sess.WorkspacePath, "repo-a")
	wtB := filepath.Join(sess.WorkspacePath, "repo-b")
	commitA2 := commitTestFile(t, wtA, "a2.txt", "after snapshot\n", "a2")
	if _, err := runGit(ctx, wtB, "checkout", "--detach", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repoB, "checkout", sess.Branch); err != nil {
		t.Fatalf("checkout %s in host repo-b failed: %v", sess.Branch, err)
	}
	hostBCommit := commitTestFile(t, repoB, "host-b.txt", "host work on branch\n", "host b commit")

	// Restore S1 must fail during pre-validation without mutating repo-a OR host repo-b!
	_, _, restoreErr := runV051CLI(t, configPath, runtimes, "snapshot", "restore", "snap-guard", "s1")
	if restoreErr == nil {
		t.Fatal("expected snapshot restore to refuse when branch is checked out in another worktree")
	}
	if ExitCodeForError(restoreErr) != ExitConflict || ErrorCodeForError(restoreErr) != ErrCodeConflict {
		t.Fatalf("restore error = (%d, %q, %v), want (%d, %q)", ExitCodeForError(restoreErr), ErrorCodeForError(restoreErr), restoreErr, ExitConflict, ErrCodeConflict)
	}
	if !strings.Contains(restoreErr.Error(), "checked out in another worktree") || !strings.Contains(restoreErr.Error(), sess.Branch) {
		t.Fatalf("unexpected restore error: %v", restoreErr)
	}

	// Verify ZERO mutations happened in repo-a or host repo-b.
	gotAHead, err := gitResolveCommit(ctx, wtA, "HEAD")
	if err != nil || gotAHead != commitA2 {
		t.Fatalf("repo-a HEAD was mutated on failed restore: got %s, want %s (err=%v)", gotAHead, commitA2, err)
	}
	gotHostBHead, err := gitResolveCommit(ctx, repoB, "HEAD")
	if err != nil || gotHostBHead != hostBCommit {
		t.Fatalf("host repo-b HEAD was mutated on failed restore: got %s, want %s (err=%v)", gotHostBHead, hostBCommit, err)
	}
	_ = repoA
}

// Item #12b: Scoped .git handling gives identical behavior on macOS APFS and Linux walk fallback:
// nested unmanaged Git repos captured in a snapshot are preserved & restored, while nested
// unmanaged Git repos created after a snapshot are cleanly removed on restore.
func TestV052Batch5Item12bSnapshotNestedGitLinuxMacParity(t *testing.T) {
	// 1. Direct walk-fallback parity test (exercises the exact Linux path even on macOS APFS).
	src := filepath.Join(t.TempDir(), "src-ws")
	if err := os.MkdirAll(filepath.Join(src, "attached-priv", ".git", "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "attached-priv", ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "attached-priv", "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Nested unmanaged git repo present BEFORE snapshot.
	nestedPre := filepath.Join(src, "tools", "unmanaged-pre")
	initTestGitRepoAt(t, nestedPre)

	// Run BOTH cloneSnapshotTree (native APFS on macOS) AND cloneSnapshotTreeWalk (Linux fallback).
	snapNative := filepath.Join(t.TempDir(), "snap-native")
	if err := cloneSnapshotTree(src, snapNative, []string{"attached-priv"}); err != nil {
		t.Fatalf("cloneSnapshotTree failed: %v", err)
	}
	snapWalk := filepath.Join(t.TempDir(), "snap-walk")
	if err := cloneSnapshotTreeWalk(src, snapWalk, []string{"attached-priv"}); err != nil {
		t.Fatalf("cloneSnapshotTreeWalk failed: %v", err)
	}

	for label, snapDir := range map[string]string{"native": snapNative, "walk": snapWalk} {
		// Attached repo's .git dir MUST be skipped.
		if _, err := os.Lstat(filepath.Join(snapDir, "attached-priv", ".git")); !os.IsNotExist(err) {
			t.Fatalf("[%s] expected attached-priv/.git to be skipped, err=%v", label, err)
		}
		// Nested unmanaged repo's .git dir MUST be captured in both modes!
		if _, err := os.Lstat(filepath.Join(snapDir, "tools", "unmanaged-pre", ".git", "HEAD")); err != nil {
			t.Fatalf("[%s] expected nested unmanaged-pre/.git/HEAD to be preserved in snapshot: %v", label, err)
		}
	}

	// Simulate live workspace AFTER snapshot:
	// - attached-priv/.git exists and must be preserved untouched.
	// - tools/unmanaged-pre was deleted and must be restored (including its .git!).
	// - tools/created-after is a brand-new unmanaged git repo created AFTER snapshot and must be removed!
	live := filepath.Join(t.TempDir(), "live-ws")
	if err := os.MkdirAll(filepath.Join(live, "attached-priv", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	liveMarker := "live-attached-head\n"
	if err := os.WriteFile(filepath.Join(live, "attached-priv", ".git", "HEAD"), []byte(liveMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	createdAfter := filepath.Join(live, "tools", "created-after")
	initTestGitRepoAt(t, createdAfter)

	canonicalLive, err := evalSymlinksOrAbs(live)
	if err != nil {
		t.Fatal(err)
	}
	preserve := map[string]struct{}{
		filepath.Join(canonicalLive, "attached-priv", ".git"): {},
	}
	if err := syncTreeInPlacePreserving(snapWalk, canonicalLive, preserve); err != nil {
		t.Fatalf("syncTreeInPlacePreserving failed: %v", err)
	}

	// Attached repo .git preserved untouched.
	gotHead, err := os.ReadFile(filepath.Clean(filepath.Join(canonicalLive, "attached-priv", ".git", "HEAD")))
	if err != nil || string(gotHead) != liveMarker {
		t.Fatalf("attached-priv/.git/HEAD = %q (err=%v), want %q", string(gotHead), err, liveMarker)
	}
	// Pre-snapshot nested unmanaged git repo restored cleanly.
	if _, err := os.Lstat(filepath.Join(canonicalLive, "tools", "unmanaged-pre", ".git", "HEAD")); err != nil {
		t.Fatalf("expected unmanaged-pre/.git/HEAD restored: %v", err)
	}
	// Post-snapshot nested unmanaged git repo completely removed (including its .git)!
	if _, err := os.Lstat(filepath.Join(canonicalLive, "tools", "created-after")); !os.IsNotExist(err) {
		t.Fatalf("expected tools/created-after (with nested .git) to be completely removed on restore, err=%v", err)
	}

	// 2. End-to-end CLI snapshot save/restore verification on a real session.
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}
	wsRoot := filepath.Join(t.TempDir(), "e2e-ws")
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "nested-snap", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(sess.WorkspacePath, "pre-nested"))
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "snapshot", "save", "nested-snap", "base"); err != nil {
		t.Fatalf("snapshot save failed: %v\nstderr: %s", err, errOut)
	}
	if err := os.RemoveAll(filepath.Join(sess.WorkspacePath, "pre-nested")); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(sess.WorkspacePath, "post-nested"))

	if _, errOut, err := runV051CLI(t, configPath, runtimes, "snapshot", "restore", "nested-snap", "base"); err != nil {
		t.Fatalf("snapshot restore failed: %v\nstderr: %s", err, errOut)
	}
	if _, err := os.Lstat(filepath.Join(sess.WorkspacePath, "pre-nested", ".git", "HEAD")); err != nil {
		t.Fatalf("expected pre-nested/.git/HEAD restored: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(sess.WorkspacePath, "post-nested")); !os.IsNotExist(err) {
		t.Fatalf("expected post-nested to be removed by snapshot restore, err=%v", err)
	}
}

type stopFlushingRuntime struct {
	*fakeRuntime
	onStop func(name string)
}

func (r *stopFlushingRuntime) StopContainer(ctx context.Context, name string) error {
	if r.onStop != nil {
		r.onStop(name)
	}
	return r.fakeRuntime.StopContainer(ctx, name)
}

// Item #13c: Non-force work rm stops a running container first, then re-checks the
// quiescent workspace before removing anything.
func TestV052Batch5Item13cRmStopThenRecheck(t *testing.T) {
	configPath, stateRoot, baseRT := initTestConfigAndFakeRuntime(t)
	flushRT := &stopFlushingRuntime{fakeRuntime: baseRT}
	runtimes := map[string]containerRuntime{runtimeDocker: flushRT}

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-stop-recheck"))
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "flush-sess", "--workspace", repo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	// Simulate a running process flushing an unsaved file while stopping on SIGTERM.
	flushedFile := filepath.Join(created.WorkspacePath, "flushed-on-stop.txt")
	flushRT.onStop = func(_ string) {
		_ = os.WriteFile(flushedFile, []byte("unsaved output flushed during shutdown\n"), 0o600)
	}

	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "flush-sess")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse after container flushed unsaved file during stop")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v), want (%d, %q)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr, ExitPolicyRefused, ErrCodeDirtyWorktree)
	}

	// Container MUST have been stopped, NOT removed.
	if len(baseRT.stopped) != 1 || baseRT.stopped[0] != created.ContainerName {
		t.Fatalf("stopped = %v, want [%s]", baseRT.stopped, created.ContainerName)
	}
	if len(baseRT.removed) != 0 {
		t.Fatalf("expected container NOT to be removed, got removed=%v", baseRT.removed)
	}

	// Flushed file and workspace MUST still exist on disk.
	if _, err := os.Stat(flushedFile); err != nil {
		t.Fatalf("expected flushed file preserved on disk: %v", err)
	}

	// SQLite row MUST still exist and reflect stopped status.
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	rec, err := store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("expected session row preserved after post-stop refusal: %v", err)
	}
	if rec.Status != sessionStatusStopped {
		t.Fatalf("session status = %q, want %q", rec.Status, sessionStatusStopped)
	}

	// Also verify: already-dirty running session refuses BEFORE stopping the container!
	baseRT.states[created.ContainerName] = containerStateRunning
	baseRT.stopped = nil
	_, _, rmErr2 := runV051CLI(t, configPath, runtimes, "rm", "flush-sess")
	if rmErr2 == nil || ExitCodeForError(rmErr2) != ExitPolicyRefused {
		t.Fatalf("expected dirty refusal, got %v", rmErr2)
	}
	if len(baseRT.stopped) != 0 {
		t.Fatalf("already-dirty session must not be stopped before failing, stopped=%v", baseRT.stopped)
	}
}

// Item #13a: Pre-v0.5.1 whole-workspace session missing control-files.json fails closed
// on non-force work rm when non-attached files exist, while status/diff stay graceful.
func TestV052Batch5Item13aMissingControlFilesManifestFailsClosed(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "ws-legacy")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "NOTES.md"), []byte("root note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "legacy-ws", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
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
	defer func() { _ = store.close() }()
	rec, err := store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Delete control-files.json to simulate a pre-v0.5.1 session.
	manifestPath := controlFilesManifestPath(sessionDirForRecord(stateRoot, rec))
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}

	// work status must succeed gracefully and flag control_files_dirty=true.
	statusJSON, errOut, err := runV051CLI(t, configPath, runtimes, "status", "legacy-ws", "--json")
	if err != nil {
		t.Fatalf("work status failed: %v\nstderr: %s", err, errOut)
	}
	var st sessionStatusOutput
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatal(err)
	}
	if !st.ControlFilesDirty {
		t.Fatalf("expected control_files_dirty=true when manifest missing with root files, got %+v", st)
	}

	// work diff must not crash.
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "diff", "legacy-ws"); err != nil {
		t.Fatalf("work diff failed with missing manifest: %v\nstderr: %s", err, errOut)
	}

	// Non-force work rm MUST fail closed!
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "legacy-ws")
	if rmErr == nil {
		t.Fatal("expected non-force work rm to fail closed when control-files.json is missing and root files exist")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	if !strings.Contains(rmErr.Error(), "control-files manifest missing") {
		t.Fatalf("expected control-files manifest missing in error, got: %v", rmErr)
	}

	// Removing all non-attached root files allows clean removal even without manifest.
	if err := os.Remove(filepath.Join(created.WorkspacePath, "NOTES.md")); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "legacy-ws"); err != nil {
		t.Fatalf("expected work rm to succeed once no non-attached files remain: %v\nstderr: %s", err, errOut)
	}
}

// Item #13b: Explicitly copied ignored files (--copy-env and copy_ignored) are baseline-tracked
// in copied-ignored.json and block non-force work rm when modified or deleted.
func TestV052Batch5Item13bCopiedIgnoredFilesTrackedOnRm(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-env"))
	// Ignore .env and local.secret.json in Git so git status won't report them.
	commitTestFile(t, repo, ".gitignore", ".env\nlocal.secret.json\n", "add gitignore")
	commitTestFile(t, repo, "work.toml", "copy_ignored = [\"local.secret.json\"]\n", "add work.toml")
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("API_KEY=initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "local.secret.json"), []byte(`{"token":"v1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "env-sess", "--workspace", repo, "--copy-env", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on --copy-env failed: %v\nstderr: %s", err, errOut)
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
	rec, err := store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	sessDir := sessionDirForRecord(stateRoot, rec)

	// Verify copied-ignored.json baseline contains both files.
	manifest, found, err := readCopiedIgnoredManifest(sessDir)
	if err != nil || !found {
		t.Fatalf("readCopiedIgnoredManifest = (%v, %t, %v), want found", manifest, found, err)
	}
	if _, ok := manifest[".env"]; !ok {
		t.Fatalf("expected .env in copied-ignored.json: %+v", manifest)
	}
	if _, ok := manifest["local.secret.json"]; !ok {
		t.Fatalf("expected local.secret.json in copied-ignored.json: %+v", manifest)
	}

	// Unmodified copied ignored files are clean.
	if err := checkSessionSafeToRemoveInDir(context.Background(), sessDir, rec); err != nil {
		t.Fatalf("expected unmodified copied ignored files to be clean, got: %v", err)
	}

	// Edit .env -> git status is still clean, but non-force work rm MUST block!
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, ".env"), []byte("API_KEY=rotated-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "env-sess")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse modified .env")
	}
	if ExitCodeForError(rmErr) != ExitPolicyRefused || ErrorCodeForError(rmErr) != ErrCodeDirtyWorktree {
		t.Fatalf("rm error = (%d, %q, %v)", ExitCodeForError(rmErr), ErrorCodeForError(rmErr), rmErr)
	}
	if !strings.Contains(rmErr.Error(), ".env") {
		t.Fatalf("expected .env in rm refusal error, got: %v", rmErr)
	}

	// Dirty fork preserves copied-ignored.json so the carried-over .env edit also blocks rm on the fork!
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "fork", "env-sess", "env-fork-dirty", "--dirty", "--no-deps", "--detach", "--json"); err != nil {
		t.Fatalf("dirty fork failed: %v\nstderr: %s", err, errOut)
	}
	_, _, forkRmErr := runV051CLI(t, configPath, runtimes, "rm", "env-fork-dirty")
	if forkRmErr == nil || !strings.Contains(forkRmErr.Error(), ".env") {
		t.Fatalf("expected dirty fork rm to refuse modified .env, got: %v", forkRmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "env-fork-dirty", "--force"); err != nil {
		t.Fatalf("force rm env-fork-dirty failed: %v\nstderr: %s", err, errOut)
	}

	// Restore .env, delete local.secret.json -> non-force work rm MUST block naming local.secret.json!
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, ".env"), []byte("API_KEY=initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(created.WorkspacePath, "local.secret.json")); err != nil {
		t.Fatal(err)
	}
	_, _, rmErr = runV051CLI(t, configPath, runtimes, "rm", "env-sess")
	if rmErr == nil || !strings.Contains(rmErr.Error(), "local.secret.json") {
		t.Fatalf("expected work rm to refuse deleted local.secret.json, got: %v", rmErr)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "env-sess", "--force"); err != nil {
		t.Fatalf("force rm env-sess failed: %v\nstderr: %s", err, errOut)
	}
}

// Item #14: BranchCreated ownership guards --delete-branch on pre-existing branches,
// and linked fork --branch refuses when an existing branch points to a different commit.
func TestV052Batch5Item14BranchOwnershipAndForkMismatch(t *testing.T) {
	ctx := context.Background()
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-branch-own"))
	// Pre-create a branch on hostRepo before creating a session.
	if _, err := runGit(ctx, hostRepo, "branch", "existing-feature"); err != nil {
		t.Fatal(err)
	}

	// 1. Session checking out pre-existing branch records BranchCreated=false and skips deletion on non-force rm --delete-branch.
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "sess-existing", "--workspace", hostRepo, "--branch", "existing-feature", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on existing-feature failed: %v\nstderr: %s", err, errOut)
	}
	var existingSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &existingSess); err != nil {
		t.Fatal(err)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	recExisting, err := store.getSession(ctx, existingSess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(recExisting.AttachedRepos) != 1 || recExisting.AttachedRepos[0].BranchCreated == nil || *recExisting.AttachedRepos[0].BranchCreated {
		t.Fatalf("expected BranchCreated=false for pre-existing branch, got %+v", recExisting.AttachedRepos)
	}

	_, rmErrOut, err := runV051CLI(t, configPath, runtimes, "rm", "sess-existing", "--delete-branch")
	if err != nil {
		t.Fatalf("work rm --delete-branch failed: %v\nstderr: %s", err, rmErrOut)
	}
	if !gitBranchExists(ctx, hostRepo, "existing-feature") {
		t.Fatal("pre-existing host branch existing-feature must NOT be deleted by non-force work rm --delete-branch")
	}
	if !strings.Contains(rmErrOut, "Skipping deletion of pre-existing branch") {
		t.Fatalf("expected skip notice on stderr, got: %q", rmErrOut)
	}

	// 2. Session creating a brand-new branch records BranchCreated=true and deletes it on non-force rm --delete-branch.
	onOut2, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "sess-new", "--workspace", hostRepo, "--branch", "brand-new-branch", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on brand-new-branch failed: %v\nstderr: %s", err, errOut)
	}
	var newSess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut2), &newSess); err != nil {
		t.Fatal(err)
	}
	recNew, err := store.getSession(ctx, newSess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(recNew.AttachedRepos) != 1 || recNew.AttachedRepos[0].BranchCreated == nil || !*recNew.AttachedRepos[0].BranchCreated {
		t.Fatalf("expected BranchCreated=true for newly created branch, got %+v", recNew.AttachedRepos)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "rm", "sess-new", "--delete-branch"); err != nil {
		t.Fatalf("work rm sess-new --delete-branch failed: %v\nstderr: %s", err, errOut)
	}
	if gitBranchExists(ctx, hostRepo, "brand-new-branch") {
		t.Fatal("expected newly created branch brand-new-branch to be deleted by work rm --delete-branch")
	}

	// 3. Linked fork --branch mismatch: refuse when existing branch points to a different commit than source HEAD!
	srcOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "fork-src-own", "--workspace", hostRepo, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on fork-src-own failed: %v\nstderr: %s", err, errOut)
	}
	var srcSess sessionJSONOutput
	if err := json.Unmarshal([]byte(srcOut), &srcSess); err != nil {
		t.Fatal(err)
	}
	srcHead := commitTestFile(t, srcSess.WorkspacePath, "feature.txt", "new commit\n", "src commit")

	// existing-feature still points to hostRepo's initial commit != srcHead.
	_, _, forkErr := runV051CLI(t, configPath, runtimes,
		"fork", "fork-src-own", "fork-bad", "--branch", "existing-feature", "--no-deps", "--detach",
	)
	if forkErr == nil {
		t.Fatal("expected work fork --branch to refuse when existing branch points to a different commit than source HEAD")
	}
	if ExitCodeForError(forkErr) != ExitConflict || ErrorCodeForError(forkErr) != ErrCodeConflict {
		t.Fatalf("fork mismatch error = (%d, %q, %v), want (%d, %q)", ExitCodeForError(forkErr), ErrorCodeForError(forkErr), forkErr, ExitConflict, ErrCodeConflict)
	}
	if _, lookupErr := store.resolveSession(ctx, "fork-bad"); !errors.Is(lookupErr, errSessionNotFound) {
		t.Fatalf("expected failed fork-bad to be cleaned up, lookupErr=%v", lookupErr)
	}

	// Existing branch pointing to the EXACT same commit as srcHead IS allowed (with BranchCreated=false).
	if _, err := runGit(ctx, hostRepo, "branch", "matching-branch", srcHead); err != nil {
		t.Fatal(err)
	}
	okOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"fork", "fork-src-own", "fork-ok", "--branch", "matching-branch", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("fork onto matching-branch failed: %v\nstderr: %s", err, errOut)
	}
	var okSess sessionJSONOutput
	if err := json.Unmarshal([]byte(okOut), &okSess); err != nil {
		t.Fatal(err)
	}
	recOk, err := store.getSession(ctx, okSess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(recOk.AttachedRepos) != 1 || recOk.AttachedRepos[0].BranchCreated == nil || *recOk.AttachedRepos[0].BranchCreated {
		t.Fatalf("expected BranchCreated=false on matching-branch fork, got %+v", recOk.AttachedRepos)
	}
}

// Item #15: work fetch pins target branch to recorded repo.Branch and refuses to silently
// fall back to whatever branch the container checked out if repo.Branch was deleted/renamed.
func TestV052Batch5Item15FetchTargetBranchPinning(t *testing.T) {
	ctx := context.Background()
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	hostRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "host-fetch-pin"))
	hostMainBefore, err := gitResolveCommit(ctx, hostRepo, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "priv-pin", "--workspace", hostRepo, "--isolation", "private", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on priv-pin failed: %v\nstderr: %s", err, errOut)
	}
	var sess sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &sess); err != nil {
		t.Fatal(err)
	}

	// Container switches to main, commits there, AND deletes the recorded session branch!
	if _, err := runGit(ctx, sess.WorkspacePath, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	containerMainCommit := commitTestFile(t, sess.WorkspacePath, "hijack.txt", "container main commit\n", "container main")
	if _, err := runGit(ctx, sess.WorkspacePath, "branch", "-D", sess.Branch); err != nil {
		t.Fatal(err)
	}

	// Default `work fetch priv-pin` (without --branch) MUST refuse rather than overwriting host `main`!
	_, _, fetchErr := runV051CLI(t, configPath, runtimes, "fetch", "priv-pin")
	if fetchErr == nil {
		t.Fatal("expected work fetch without --branch to refuse when recorded session branch is missing")
	}
	if ExitCodeForError(fetchErr) != ExitPolicyRefused || ErrorCodeForError(fetchErr) != ErrCodePolicyRefused {
		t.Fatalf("fetch error = (%d, %q, %v), want (%d, %q)", ExitCodeForError(fetchErr), ErrorCodeForError(fetchErr), fetchErr, ExitPolicyRefused, ErrCodePolicyRefused)
	}
	if !strings.Contains(fetchErr.Error(), "--branch") {
		t.Fatalf("expected --branch guidance in fetch error, got: %v", fetchErr)
	}

	// Host main MUST remain completely untouched.
	hostMainAfter, err := gitResolveCommit(ctx, hostRepo, "refs/heads/main")
	if err != nil || hostMainAfter != hostMainBefore {
		t.Fatalf("host main changed from %s to %s (err=%v)", hostMainBefore, hostMainAfter, err)
	}

	// Explicit `work fetch priv-pin --branch imported/explicit` succeeds and writes only to imported/explicit.
	fetchOut, errOut, err := runV051CLI(t, configPath, runtimes, "fetch", "priv-pin", "--branch", "imported/explicit", "--json")
	if err != nil {
		t.Fatalf("explicit work fetch --branch failed: %v\nstderr: %s", err, errOut)
	}
	var fetched fetchSessionOutput
	if err := json.Unmarshal([]byte(fetchOut), &fetched); err != nil {
		t.Fatal(err)
	}
	if len(fetched.Repos) != 1 || fetched.Repos[0].TargetBranch != "imported/explicit" || fetched.Repos[0].Commit != containerMainCommit {
		t.Fatalf("unexpected explicit fetch output: %+v", fetched)
	}
	gotImported, err := gitResolveCommit(ctx, hostRepo, "refs/heads/imported/explicit")
	if err != nil || gotImported != containerMainCommit {
		t.Fatalf("host imported/explicit = %s (err=%v), want %s", gotImported, err, containerMainCommit)
	}
	hostMainStill, err := gitResolveCommit(ctx, hostRepo, "refs/heads/main")
	if err != nil || hostMainStill != hostMainBefore {
		t.Fatalf("host main altered after explicit fetch: %s != %s", hostMainStill, hostMainBefore)
	}
}
