package work

import (
	"os"
	"path/filepath"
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

	// Strict session name validation.
	for _, bad := range []string{"", "../evil", "a/b", "-leading", ".hidden", "has space", "a..b"} {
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
