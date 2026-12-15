package work

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenStateStoreCreatesDatabase(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	assertPrivatePath(t, root, true, 0o700)
	assertPrivatePath(t, stateDBPath(root), false, 0o600)

	version, err := readStateDBVersion(store.db)
	if err != nil {
		t.Fatal(err)
	}
	if version != stateDBVersion {
		t.Fatalf("state database version = %d, want %d", version, stateDBVersion)
	}

	for _, table := range []string{"projects", "sessions"} {
		var name string
		if err := store.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name); err != nil {
			t.Fatalf("table %s not found: %v", table, err)
		}
	}
}

func TestStateStoreMigratesV1ToV2(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := stateDBPath(root)
	if err := createPrivateFileIfMissing(dbPath, "state database"); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite3", stateSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	v1Statements := []string{
		`CREATE TABLE projects (
	project_key TEXT PRIMARY KEY,
	source_path TEXT NOT NULL UNIQUE,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL
)`,
		`CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	project_key TEXT NOT NULL REFERENCES projects(project_key) ON DELETE CASCADE,
	name TEXT NOT NULL,
	repo_path TEXT NOT NULL,
	home_path TEXT NOT NULL,
	logs_path TEXT NOT NULL,
	container_project_path TEXT NOT NULL,
	container_name TEXT NOT NULL UNIQUE,
	image TEXT NOT NULL,
	shell TEXT NOT NULL,
	branch TEXT NOT NULL,
	status TEXT NOT NULL,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL
)`,
		`INSERT INTO projects VALUES ('--Users-dev-legacy--', '/Users/dev/legacy', 1700000000, 1700000000)`,
		`INSERT INTO sessions VALUES ('legacy-1', '--Users-dev-legacy--', 'old', '/state/repo', '/state/home', '/state/logs', '/Users/dev/legacy', 'work-legacy-1', 'debian:13-slim', '/bin/bash', 'main', 'cloned', 1700000000, 1700000000)`,
		`PRAGMA user_version = 1`,
	}
	for _, stmt := range v1Statements {
		if _, err := rawDB.Exec(stmt); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = openStateStore(root)
	if err == nil {
		t.Fatal("expected pre-v0.6.0 schema v1 database to be rejected")
	}
	if !strings.Contains(err.Error(), "v0.5.x") || !strings.Contains(err.Error(), "v0.6.0") {
		t.Fatalf("unexpected upgrade rejection error: %v", err)
	}
}

func TestStateStoreArchiveRestoreAndNameReuse(t *testing.T) {
	store, err := openStateStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	project := projectRecord{
		Key:        "project-archive",
		SourcePath: "/Users/dev/archive-demo",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	s1 := sessionRecord{
		ID:                   "11111111-0000-4000-8000-000000000001",
		ProjectKey:           project.Key,
		SourcePath:           project.SourcePath,
		Name:                 "shared-name",
		RepoPath:             "/state/s1/workspace",
		HomePath:             "/state/s1/home",
		LogsPath:             "/state/s1/logs",
		ContainerProjectPath: "/dev/archive-demo",
		ContainerHome:        "/home/work",
		ContainerName:        "work-11111111",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
		Image:                "debian:13-slim",
		Shell:                "/bin/bash",
		Branch:               "work/shared-name-11111111",
		Status:               sessionStatusRunning,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(ctx, project, s1); err != nil {
		t.Fatal(err)
	}

	// Archiving s1 frees "shared-name" immediately and hides s1 from default listSessions(false).
	if err := store.archiveSession(ctx, s1.ID, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	active, err := store.listSessions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active sessions after archive, got %d", len(active))
	}
	all, err := store.listSessions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Status != sessionStatusArchived {
		t.Fatalf("expected 1 archived session, got %+v", all)
	}

	// Creating a new active session with the same name succeeds because of the partial unique index!
	s2 := s1
	s2.ID = "22222222-0000-4000-8000-000000000002"
	s2.ContainerName = "work-22222222"
	s2.RepoPath = "/state/s2/workspace"
	s2.Branch = "work/shared-name-22222222"
	if err := store.createSession(ctx, project, s2); err != nil {
		t.Fatalf("expected archived name to be reusable, got: %v", err)
	}

	// Restoring s1 without --name fails with ExitConflict while s2 holds "shared-name".
	if _, err := store.restoreSession(ctx, s1.ID, "", now.Add(2*time.Minute)); err == nil {
		t.Fatal("expected restore collision while s2 holds shared-name")
	}

	// Restoring s1 with --name succeeds!
	restored, err := store.restoreSession(ctx, s1.ID, "shared-name-old", now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("restore with new name failed: %v", err)
	}
	if restored.Name != "shared-name-old" || restored.Status != sessionStatusStopped {
		t.Fatalf("restored = %+v", restored)
	}
}

func TestStateStoreCreateListResolveUpdateAndDeleteSession(t *testing.T) {
	store, err := openStateStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	now := time.Unix(1_800_000_000, 0)
	project := projectRecord{
		Key:        "project-key",
		SourcePath: "/Users/dev/example",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	session := sessionRecord{
		ID:                   "abcd1234-0000-4000-8000-000000000001",
		ProjectKey:           project.Key,
		SourcePath:           project.SourcePath,
		Name:                 "feature-x",
		RepoPath:             "/state/project/session/workspace",
		HomePath:             "/state/project/session/home",
		LogsPath:             "/state/project/session/logs",
		ContainerProjectPath: "/dev/example",
		ContainerHome:        "/home/work",
		ContainerName:        "work-abcd1234",
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorkspace,
		AttachedRepos: []attachedRepo{
			{Name: "api", SourcePath: "/Users/dev/example/api", WorktreePath: "/state/workspace/api", Branch: "work/feature-x-abcd1234"},
		},
		Image:     "debian:13-slim",
		Shell:     "/bin/bash",
		Branch:    "work/feature-x-abcd1234",
		Status:    sessionStatusRunning,
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
	}
	ctx := context.Background()
	if err := store.createSession(ctx, project, session); err != nil {
		t.Fatal(err)
	}

	sessions, err := store.listSessions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Runtime != runtimeDocker || len(sessions[0].AttachedRepos) != 1 {
		t.Fatalf("listed sessions = %+v", sessions)
	}

	// Resolve by exact ID, prefix, and unique name.
	for _, ref := range []string{session.ID, "abcd1234", "feature-x"} {
		got, err := store.resolveSession(ctx, ref)
		if err != nil {
			t.Fatalf("resolveSession(%q) error = %v", ref, err)
		}
		if got.ID != session.ID {
			t.Fatalf("resolveSession(%q) = %q, want %q", ref, got.ID, session.ID)
		}
	}

	// Update attached repos and status.
	updatedRepos := append(session.AttachedRepos, attachedRepo{Name: "web", SourcePath: "/Users/dev/example/web", WorktreePath: "/state/workspace/web", Branch: session.Branch})
	if err := store.updateSessionAttachedRepos(ctx, session.ID, updatedRepos, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.updateSessionStatus(ctx, session.ID, sessionStatusStopped, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}

	got, err := store.getSession(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.AttachedRepos) != 2 || got.Status != sessionStatusStopped {
		t.Fatalf("updated session = %+v", got)
	}

	if err := store.deleteSession(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	_, err = store.getSession(ctx, session.ID)
	if !errors.Is(err, errSessionNotFound) {
		t.Fatalf("expected errSessionNotFound after delete, got %v", err)
	}
}

func TestStateStoreMissingSession(t *testing.T) {
	store, err := openStateStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	if _, err := store.getSession(context.Background(), "missing"); !errors.Is(err, errSessionNotFound) {
		t.Fatalf("get missing session error = %v, want %v", err, errSessionNotFound)
	}
}

func TestStateStoreActiveNameUniquenessAndMetadataRoundTrip(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	proj := projectRecord{Key: "--tmp-p--", SourcePath: "/tmp/p", CreatedAt: now, UpdatedAt: now}
	first := sessionRecord{
		ID:                   "first-1111",
		ProjectKey:           proj.Key,
		SourcePath:           proj.SourcePath,
		Name:                 "dup",
		RepoPath:             "/state/r1",
		HomePath:             "/state/h1",
		LogsPath:             "/state/l1",
		ContainerProjectPath: "/dev/p",
		ContainerHome:        "/home/work",
		ContainerName:        "work-1",
		Image:                "img",
		Shell:                "/bin/bash",
		Branch:               "b1",
		Status:               sessionStatusRunning,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(ctx, proj, first); err != nil {
		t.Fatal(err)
	}

	// Verify partial UNIQUE index prevents inserting a second active session with the same name.
	err = store.createSession(ctx, proj, sessionRecord{
		ID:                   "third-3333",
		ProjectKey:           proj.Key,
		SourcePath:           proj.SourcePath,
		Name:                 "dup",
		RepoPath:             "/state/r3",
		HomePath:             "/state/h3",
		LogsPath:             "/state/l3",
		ContainerProjectPath: "/dev/p",
		ContainerHome:        "/home/work",
		ContainerName:        "work-3",
		Image:                "img",
		Shell:                "/bin/bash",
		Branch:               "b3",
		Status:               sessionStatusRunning,
		CreatedAt:            now,
		UpdatedAt:            now,
	})
	if err == nil {
		t.Fatal("expected UNIQUE constraint error on duplicate active session name")
	}

	// Verify BaseCommit, Owner, and Labels round-trip.
	meta := sessionRecord{
		ID:                   "meta-4444",
		ProjectKey:           proj.Key,
		SourcePath:           proj.SourcePath,
		Name:                 "with-meta",
		RepoPath:             "/state/r4",
		HomePath:             "/state/h4",
		LogsPath:             "/state/l4",
		ContainerProjectPath: "/dev/p",
		ContainerHome:        "/home/work",
		ContainerName:        "work-4",
		Image:                "img",
		Shell:                "/bin/bash",
		Branch:               "b4",
		BaseCommit:           "deadbeef1234",
		Owner:                "thread-42",
		Labels:               map[string]string{"app": "bb", "env": "dev"},
		Status:               sessionStatusRunning,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(ctx, proj, meta); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.getSession(ctx, "meta-4444")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.BaseCommit != "deadbeef1234" || loaded.Owner != "thread-42" || loaded.Labels["app"] != "bb" || loaded.Labels["env"] != "dev" {
		t.Fatalf("loaded metadata = %+v", loaded)
	}
}

func TestOpenStateStoreRejectsFutureVersion(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite3", stateSQLiteDSN(stateDBPath(root)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 999"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = openStateStore(root)
	if err == nil || !strings.Contains(err.Error(), "unsupported state database version 999") {
		t.Fatalf("future version error = %v", err)
	}
}
