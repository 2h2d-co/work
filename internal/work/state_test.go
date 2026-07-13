package work

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestOpenStateStoreCreatesDatabase(t *testing.T) {
	root := t.TempDir() + "/state"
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

func TestStateStoreCreateListAndGetSession(t *testing.T) {
	store, err := openStateStore(t.TempDir() + "/state")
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
		ID:                   "session-1",
		ProjectKey:           project.Key,
		Name:                 "feature",
		RepoPath:             "/state/project/session/repo",
		HomePath:             "/state/project/session/home",
		LogsPath:             "/state/project/session/logs",
		ContainerProjectPath: "/Users/kaan/dev/example",
		ContainerName:        "work-session-1",
		Image:                "debian:13-slim",
		Shell:                "/bin/bash",
		Branch:               "main",
		Status:               "created",
		CreatedAt:            now,
		UpdatedAt:            now.Add(time.Minute),
	}
	if err := store.createSession(context.Background(), project, session); err != nil {
		t.Fatal(err)
	}

	sessions, err := store.listSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("listed %d sessions, want 1", len(sessions))
	}
	if sessions[0].ID != session.ID || sessions[0].RepoPath != session.RepoPath {
		t.Fatalf("listed session = %+v", sessions[0])
	}

	got, err := store.getSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != session.Name || got.Image != session.Image || got.Shell != session.Shell || got.ContainerProjectPath != session.ContainerProjectPath {
		t.Fatalf("got session = %+v", got)
	}
}

func TestStateStoreMissingSession(t *testing.T) {
	store, err := openStateStore(t.TempDir() + "/state")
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
	root := t.TempDir() + "/state"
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
