package work

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSessionStoreLifecycleArchiveRestorePurgePrune(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore: %v", err)
	}

	// Strict session name validation (including trailing '.' rejection).
	for _, bad := range []string{"", "../evil", "a/b", "-leading", ".hidden", "has space", "a..b", "trailing.", "a.b."} {
		if err := validateSessionName(bad); err == nil {
			t.Errorf("expected invalid session name %q to be rejected", bad)
		}
	}
	for _, okName := range []string{"feat-1", "a", "work_2.0-rc1"} {
		if err := validateSessionName(okName); err != nil {
			t.Errorf("expected valid session name %q to pass, got %v", okName, err)
		}
	}

	// Stage and publish session.
	stage1, err := store.CreateStage("feat-1")
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stage1, "workspace", "code.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec1 := SessionSpec{
		Name:                 "feat-1",
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
	}
	dir1, err := store.PublishStage(stage1, spec1)
	if err != nil {
		t.Fatalf("PublishStage: %v", err)
	}

	// Duplicate name fails with ExitConflict (4).
	stageDup, err := store.CreateStage("feat-1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removeAllWithRetry(stageDup) }()
	if _, err := store.PublishStage(stageDup, spec1); err == nil || ExitCodeForError(err) != ExitConflict {
		t.Fatalf("expected ExitConflict on duplicate PublishStage, got %v", err)
	}

	// Verify 0555 read-only subdir inside workspace survives Archive & Restore & Purge.
	roDir := filepath.Join(dir1, "workspace", "ro-mod")
	if err := os.MkdirAll(roDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "f.go"), []byte("package x\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(filepath.Join(dir1, "workspace"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wsRoot.Close() }()
	if err := wsRoot.Chmod("ro-mod", 0o555); err != nil {
		t.Fatal(err)
	}

	// Archive releases active name immediately.
	archived, archivedDir, err := store.Archive("feat-1")
	if err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if archived.ArchivedAt == nil || archived.ArchivedID == "" {
		t.Fatalf("archived metadata missing: %+v", archived)
	}
	if _, _, err := store.Get("feat-1"); ExitCodeForError(err) != ExitNotFound {
		t.Fatalf("expected ExitNotFound after Archive, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(archivedDir, "workspace", "code.txt")); err != nil {
		t.Fatalf("archived workspace missing code.txt: %v", err)
	}

	// Restore under a new name.
	restored, restoredDir, err := store.Restore(archived.ArchivedID, "feat-restored")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restored.Name != "feat-restored" || restored.ArchivedAt != nil || restored.ArchivedID != "" {
		t.Fatalf("unexpected restored spec: %+v", restored)
	}
	if _, err := os.Stat(filepath.Join(restoredDir, "workspace", "code.txt")); err != nil {
		t.Fatalf("restored workspace missing code.txt: %v", err)
	}

	// Archive again and test PruneArchived (expired vs fresh + active untouched).
	archived2, _, err := store.Archive("feat-restored")
	if err != nil {
		t.Fatalf("Archive 2: %v", err)
	}
	// Create an active session that must NEVER be pruned.
	activeStage, err := store.CreateStage("keep-active")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishStage(activeStage, SessionSpec{
		Name:                 "keep-active",
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
	}); err != nil {
		t.Fatal(err)
	}

	// Prune with future now removes archived2 (including its 0555 subdir!) and keeps keep-active.
	future := time.Now().UTC().Add(48 * time.Hour)
	purged, err := store.PruneArchived(24*time.Hour, future)
	if err != nil {
		t.Fatalf("PruneArchived: %v", err)
	}
	if len(purged) != 1 || purged[0] != archived2.ArchivedID {
		t.Fatalf("expected purged=[%s], got %v", archived2.ArchivedID, purged)
	}
	if _, _, err := store.Get("keep-active"); err != nil {
		t.Fatalf("active session was unexpectedly affected by PruneArchived: %v", err)
	}
}

func TestCloneTreeWalkPreservesMtimesSymlinksHardlinksAndFIFOs(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	dst := filepath.Join(tmp, "dst")
	sub := filepath.Join(src, "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}

	fileA := filepath.Join(sub, "a.txt")
	if err := os.WriteFile(fileA, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileHL := filepath.Join(sub, "a-hardlink.txt")
	if err := os.Link(fileA, fileHL); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(sub, "a-sym.txt")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(sub, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Date(2023, 5, 10, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(fileA, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sub, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if err := cloneTreeWalk(src, dst); err != nil {
		t.Fatalf("cloneTreeWalk: %v", err)
	}

	dstFileA := filepath.Join(dst, "sub", "a.txt")
	infoA, err := os.Lstat(dstFileA)
	if err != nil {
		t.Fatal(err)
	}
	if !infoA.ModTime().UTC().Equal(oldTime) {
		t.Errorf("file mtime = %v, want %v", infoA.ModTime().UTC(), oldTime)
	}

	infoSub, err := os.Lstat(filepath.Join(dst, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if !infoSub.ModTime().UTC().Equal(oldTime) {
		t.Errorf("dir mtime = %v, want %v", infoSub.ModTime().UTC(), oldTime)
	}

	symTarget, err := os.Readlink(filepath.Join(dst, "sub", "a-sym.txt"))
	if err != nil || symTarget != "a.txt" {
		t.Errorf("symlink target = %q (err=%v), want a.txt", symTarget, err)
	}

	infoFIFO, err := os.Lstat(filepath.Join(dst, "sub", "pipe.fifo"))
	if err != nil || infoFIFO.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("expected FIFO to be preserved, got info=%v err=%v", infoFIFO, err)
	}
}

func TestStoreLockingSessionIDContainerNameAndSharedCachePerm(t *testing.T) {
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "state-a")
	rootB := filepath.Join(tmp, "state-b")

	storeA, err := openSessionStore(rootA)
	if err != nil {
		t.Fatalf("openSessionStore A: %v", err)
	}
	storeB, err := openSessionStore(rootB)
	if err != nil {
		t.Fatalf("openSessionStore B: %v", err)
	}

	// locks/ directory must be 0700 and LockSessionName must live outside session dir.
	locksInfo, err := os.Lstat(storeA.LocksDir())
	if err != nil || !locksInfo.IsDir() || locksInfo.Mode().Perm() != 0o700 {
		t.Fatalf("locks dir info=%v err=%v, want 0700 dir", locksInfo, err)
	}
	unlock, err := storeA.LockSessionName("alpha")
	if err != nil {
		t.Fatalf("LockSessionName before session exists: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(storeA.LocksDir(), "alpha.lock")); err != nil {
		t.Fatalf("expected lock file under <state.root>/locks/alpha.lock: %v", err)
	}
	// While held, tryLockSessionName must report busy (false, nil).
	if u2, locked, err := storeA.tryLockSessionName("alpha"); err != nil || locked || u2 != nil {
		t.Fatalf("expected tryLockSessionName to report busy while held, got locked=%v err=%v", locked, err)
	}
	unlock()

	// Publish session "alpha" in storeA and storeB with identical name -> distinct SessionID & ContainerName.
	stageA, err := storeA.CreateStage("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.PublishStage(stageA, SessionSpec{
		Name:                 "alpha",
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
	}); err != nil {
		t.Fatal(err)
	}
	specA, _, err := storeA.Get("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(specA.SessionID) != 32 {
		t.Fatalf("expected 32-hex-char 128-bit SessionID, got %q", specA.SessionID)
	}

	stageB, err := storeB.CreateStage("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeB.PublishStage(stageB, SessionSpec{
		Name:                 "alpha",
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
	}); err != nil {
		t.Fatal(err)
	}
	specB, _, err := storeB.Get("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if specA.ContainerName == specB.ContainerName {
		t.Fatalf("expected distinct container names across state roots: %q", specA.ContainerName)
	}
	// Verify even with identical SessionID, different state roots produce different container names,
	// and hash suffix has >= 12 hex chars.
	sameIDA := containerNameForSession(storeA.Root(), "alpha", specA.SessionID)
	sameIDB := containerNameForSession(storeB.Root(), "alpha", specA.SessionID)
	if sameIDA == sameIDB {
		t.Fatalf("expected state.root to differentiate ContainerName even with same SessionID: %q", sameIDA)
	}
	parts := strings.Split(sameIDA, "-")
	if hashPart := parts[len(parts)-1]; len(hashPart) < 12 {
		t.Fatalf("expected >= 12 hex char hash in container name %q, got %d", sameIDA, len(hashPart))
	}

	// Archive and Restore must mint a fresh SessionID and distinct ContainerName.
	archived, _, err := storeA.ArchiveWithID("alpha", specA.SessionID)
	if err != nil {
		t.Fatalf("ArchiveWithID: %v", err)
	}
	restored, _, err := storeA.Restore(archived.ArchivedID, "alpha")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(restored.SessionID) != 32 || restored.SessionID == specA.SessionID {
		t.Fatalf("expected fresh SessionID on Restore, old=%q new=%q", specA.SessionID, restored.SessionID)
	}
	if restored.ContainerName == specA.ContainerName {
		t.Fatalf("expected fresh ContainerName on Restore, both=%q", restored.ContainerName)
	}

	// ArchiveWithID with stale SessionID must fail with ExitConflict and leave session intact.
	if _, _, err := storeA.ArchiveWithID("alpha", specA.SessionID); ExitCodeForError(err) != ExitConflict {
		t.Fatalf("expected ExitConflict for stale SessionID on ArchiveWithID, got %v", err)
	}
	if err := storeA.PurgeActiveWithID("alpha", specA.SessionID); ExitCodeForError(err) != ExitConflict {
		t.Fatalf("expected ExitConflict for stale SessionID on PurgeActiveWithID, got %v", err)
	}

	// Container running `chmod 755 /cache` (which is <state.root>/cache/shared)
	// must NEVER break openSessionStore!
	sharedCache := filepath.Join(storeA.Root(), "cache", "shared")
	cacheParentRoot, err := openRealDirRoot(filepath.Join(storeA.Root(), "cache"), "cache parent")
	if err != nil {
		t.Fatal(err)
	}
	if err := cacheParentRoot.Chmod("shared", 0o755); err != nil {
		_ = cacheParentRoot.Close()
		t.Fatal(err)
	}
	_ = cacheParentRoot.Close()
	if _, err := openSessionStore(rootA); err != nil {
		t.Fatalf("openSessionStore failed after chmod 755 on %s: %v", sharedCache, err)
	}
}

func TestStoreArchiveAndRestoreAtomicRollbackOnSpecWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory read-only permissions")
	}
	stateRoot := filepath.Join(t.TempDir(), "state")
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}

	stage, err := store.CreateStage("rb-sess")
	if err != nil {
		t.Fatal(err)
	}
	sessDir, err := store.PublishStage(stage, SessionSpec{
		Name:                 "rb-sess",
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Make session dir read-only (0500) so os.Rename succeeds while writeSessionSpec fails.
	sessParentRoot, err := openRealDirRoot(store.SessionsDir(), "sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sessParentRoot.Chmod("rb-sess", 0o700)
		_ = sessParentRoot.Close()
	}()
	if err := sessParentRoot.Chmod("rb-sess", 0o500); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.Archive("rb-sess"); err == nil {
		t.Fatalf("expected Archive to fail when session dir is read-only")
	}
	// Rollback must have restored rb-sess back under sessions/ with original unarchived metadata.
	if _, err := os.Lstat(sessDir); err != nil {
		t.Fatalf("expected rb-sess to be rolled back to %s: %v", sessDir, err)
	}
	if spec, _, err := store.Get("rb-sess"); err != nil || spec.ArchivedAt != nil || spec.ArchivedID != "" {
		t.Fatalf("expected rolled-back active spec without archived metadata, got spec=%+v err=%v", spec, err)
	}
	entries, err := os.ReadDir(store.ArchiveDir())
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected empty archive dir after rollback, got entries=%v err=%v", entries, err)
	}

	// Now restore permissions, Archive normally, then test Restore rollback on read-only archive dir.
	if err := sessParentRoot.Chmod("rb-sess", 0o700); err != nil {
		t.Fatal(err)
	}
	archived, archivedDir, err := store.Archive("rb-sess")
	if err != nil {
		t.Fatalf("Archive: %v", err)
	}

	archParentRoot, err := openRealDirRoot(store.ArchiveDir(), "archive")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = archParentRoot.Chmod(archived.ArchivedID, 0o700)
		_ = archParentRoot.Close()
	}()
	if err := archParentRoot.Chmod(archived.ArchivedID, 0o500); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.Restore(archived.ArchivedID, "rb-sess"); err == nil {
		t.Fatalf("expected Restore to fail when archived session dir is read-only")
	}
	// Rollback must have returned it to archive/<archivedID> and NOT left sessions/rb-sess.
	if _, err := os.Lstat(archivedDir); err != nil {
		t.Fatalf("expected archived dir to be rolled back to %s: %v", archivedDir, err)
	}
	if _, err := os.Lstat(sessDir); !os.IsNotExist(err) {
		t.Fatalf("expected sessions/rb-sess not to exist after Restore rollback")
	}
}

func TestStoreListAndCleanStaleStages(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}

	oldUnlocked, err := store.CreateStage("old-unlocked")
	if err != nil {
		t.Fatal(err)
	}
	oldLocked, err := store.CreateStage("old-locked")
	if err != nil {
		t.Fatal(err)
	}
	freshUnlocked, err := store.CreateStage("fresh-unlocked")
	if err != nil {
		t.Fatal(err)
	}

	past := time.Now().UTC().Add(-2 * time.Hour)
	if err := os.Chtimes(oldUnlocked, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldLocked, past, past); err != nil {
		t.Fatal(err)
	}

	listed, err := store.ListStaleStages()
	if err != nil {
		t.Fatalf("ListStaleStages: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("expected 3 staged dirs, got %v", listed)
	}

	// Hold session lock on "old-locked" so CleanStaleStages skips it.
	unlockLocked, err := store.LockSessionName("old-locked")
	if err != nil {
		t.Fatal(err)
	}
	defer unlockLocked()

	removed, err := store.CleanStaleStages(time.Hour)
	if err != nil {
		t.Fatalf("CleanStaleStages: %v", err)
	}
	wantRemoved := []string{filepath.Base(oldUnlocked)}
	if !slices.Equal(removed, wantRemoved) {
		t.Fatalf("CleanStaleStages removed=%v, want %v", removed, wantRemoved)
	}
	if _, err := os.Lstat(oldUnlocked); !os.IsNotExist(err) {
		t.Errorf("expected oldUnlocked to be removed")
	}
	if _, err := os.Lstat(oldLocked); err != nil {
		t.Errorf("expected oldLocked to be preserved while session lock held: %v", err)
	}
	if _, err := os.Lstat(freshUnlocked); err != nil {
		t.Errorf("expected freshUnlocked to be preserved (younger than maxAge): %v", err)
	}
}
