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
		`INSERT INTO projects VALUES ('--Users-kaan-dev-legacy--', '/Users/kaan/dev/legacy', 1700000000, 1700000000)`,
		`INSERT INTO sessions VALUES ('legacy-1', '--Users-kaan-dev-legacy--', 'old', '/state/repo', '/state/home', '/state/logs', '/Users/kaan/dev/legacy', 'work-legacy-1', 'debian:13-slim', '/bin/bash', 'main', 'cloned', 1700000000, 1700000000)`,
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

	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	version, err := readStateDBVersion(store.db)
	if err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("migrated version = %d, want 2", version)
	}

	session, err := store.getSession(context.Background(), "legacy-1")
	if err != nil {
		t.Fatal(err)
	}
	if session.SourcePath != "/Users/kaan/dev/legacy" {
		t.Fatalf("backfilled source path = %q", session.SourcePath)
	}
	if session.WorkspaceMode != workspaceModeClone {
		t.Fatalf("legacy workspace mode = %q, want clone", session.WorkspaceMode)
	}
	if session.ContainerHome != defaultContainerHome {
		t.Fatalf("legacy container home = %q, want %q", session.ContainerHome, defaultContainerHome)
	}
	if len(session.AttachedRepos) != 0 {
		t.Fatalf("legacy attached repos = %+v, want empty", session.AttachedRepos)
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
		SourcePath: "/Users/kaan/dev/example",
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
			{Name: "api", SourcePath: "/Users/kaan/dev/example/api", WorktreePath: "/state/workspace/api", Branch: "work/feature-x-abcd1234", GitDir: "/Users/kaan/dev/example/api/.git"},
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

	sessions, err := store.listSessions(ctx)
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
	updatedRepos := append(session.AttachedRepos, attachedRepo{Name: "web", SourcePath: "/Users/kaan/dev/example/web", WorktreePath: "/state/workspace/web", Branch: session.Branch, GitDir: "/Users/kaan/dev/example/web/.git"})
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

	_, err = store.getSession(context.Background(), "missing")
	if !errors.Is(err, errSessionNotFound) {
		t.Fatalf("get missing session error = %v, want %v", err, errSessionNotFound)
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
