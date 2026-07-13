package work

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3" // register sqlite3 database driver
)

const stateDBVersion = 1

var errSessionNotFound = errors.New("session not found")

type stateStore struct {
	db *sql.DB
}

type projectRecord struct {
	Key        string
	SourcePath string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type sessionRecord struct {
	ID                   string
	ProjectKey           string
	Name                 string
	RepoPath             string
	HomePath             string
	LogsPath             string
	ContainerProjectPath string
	ContainerName        string
	Image                string
	Shell                string
	Branch               string
	Status               string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

func stateDBPath(root string) string {
	return filepath.Join(root, "work.db")
}

func openStateStore(root string) (*stateStore, error) {
	if err := ensureStateStorage(root); err != nil {
		return nil, err
	}
	store, err := openStateDB(stateSQLiteDSN(stateDBPath(root)))
	if err != nil {
		return nil, fmt.Errorf("open state database %s: %w", stateDBPath(root), err)
	}
	if err := migrateStateDB(store.db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate state database %s: %w", stateDBPath(root), err), store.close())
	}
	if err := ensurePrivateFile(stateDBPath(root), "state database"); err != nil {
		return nil, errors.Join(err, store.close())
	}
	return store, nil
}

func openStateStoreReadOnly(root string) (*stateStore, int, error) {
	if err := ensurePrivateDir(root, "state root"); err != nil {
		return nil, 0, err
	}
	dbPath := stateDBPath(root)
	if err := ensurePrivateFile(dbPath, "state database"); err != nil {
		return nil, 0, err
	}
	store, err := openStateDB(stateSQLiteReadOnlyDSN(dbPath))
	if err != nil {
		return nil, 0, fmt.Errorf("open state database %s read-only: %w", dbPath, err)
	}
	version, err := readStateDBVersion(store.db)
	if err != nil {
		return nil, 0, errors.Join(fmt.Errorf("read state database version %s: %w", dbPath, err), store.close())
	}
	if version != stateDBVersion {
		return nil, version, errors.Join(fmt.Errorf("unsupported state database version %d", version), store.close())
	}
	return store, version, nil
}

func ensureStateStorage(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create state root %s: %w", root, err)
	}
	if err := ensurePrivateDir(root, "state root"); err != nil {
		return err
	}
	if err := createPrivateFileIfMissing(stateDBPath(root), "state database"); err != nil {
		return fmt.Errorf("create state database %s: %w", stateDBPath(root), err)
	}
	return nil
}

func openStateDB(dsn string) (*stateStore, error) {
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &stateStore{db: db}, nil
}

func stateSQLiteDSN(path string) string {
	u := url.URL{Scheme: "file", Path: filepath.Clean(path)}
	query := u.Query()
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "on")
	u.RawQuery = query.Encode()
	return u.String()
}

func stateSQLiteReadOnlyDSN(path string) string {
	u := url.URL{Scheme: "file", Path: filepath.Clean(path)}
	query := u.Query()
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "on")
	query.Set("mode", "ro")
	u.RawQuery = query.Encode()
	return u.String()
}

func readStateDBVersion(db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	return version, nil
}

func migrateStateDB(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > stateDBVersion {
		return fmt.Errorf("unsupported state database version %d", version)
	}

	statements := []string{
		`CREATE TABLE IF NOT EXISTS projects (
	project_key TEXT PRIMARY KEY,
	source_path TEXT NOT NULL UNIQUE,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL,
	CHECK (project_key <> ''),
	CHECK (source_path <> ''),
	CHECK (updated_at_unix >= created_at_unix)
)`,
		`CREATE TABLE IF NOT EXISTS sessions (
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
	updated_at_unix INTEGER NOT NULL,
	CHECK (id <> ''),
	CHECK (name <> ''),
	CHECK (repo_path <> ''),
	CHECK (home_path <> ''),
	CHECK (logs_path <> ''),
	CHECK (container_project_path <> ''),
	CHECK (container_name <> ''),
	CHECK (image <> ''),
	CHECK (shell <> ''),
	CHECK (status <> ''),
	CHECK (updated_at_unix >= created_at_unix)
)`,
		`CREATE INDEX IF NOT EXISTS sessions_project_idx ON sessions(project_key, updated_at_unix DESC)`,
		`CREATE INDEX IF NOT EXISTS sessions_name_idx ON sessions(name)`,
		`CREATE INDEX IF NOT EXISTS sessions_updated_idx ON sessions(updated_at_unix DESC)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	if version == 0 {
		if _, err := tx.Exec("PRAGMA user_version = 1"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *stateStore) close() error {
	return s.db.Close()
}

func (s *stateStore) createSession(ctx context.Context, project projectRecord, session sessionRecord) error {
	if project.CreatedAt.IsZero() || project.UpdatedAt.IsZero() || session.CreatedAt.IsZero() || session.UpdatedAt.IsZero() {
		return errors.New("project and session timestamps are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO projects(project_key, source_path, created_at_unix, updated_at_unix)
VALUES (?, ?, ?, ?)
ON CONFLICT(project_key) DO UPDATE SET
	source_path = excluded.source_path,
	updated_at_unix = excluded.updated_at_unix`, project.Key, project.SourcePath, project.CreatedAt.Unix(), project.UpdatedAt.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, project_key, name, repo_path, home_path, logs_path, container_project_path, container_name, image, shell, branch, status, created_at_unix, updated_at_unix)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, session.ID, project.Key, session.Name, session.RepoPath, session.HomePath, session.LogsPath, session.ContainerProjectPath, session.ContainerName, session.Image, session.Shell, session.Branch, session.Status, session.CreatedAt.Unix(), session.UpdatedAt.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *stateStore) listSessions(ctx context.Context) ([]sessionRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, project_key, name, repo_path, home_path, logs_path, container_project_path, container_name, image, shell, branch, status, created_at_unix, updated_at_unix
FROM sessions
ORDER BY updated_at_unix DESC, created_at_unix DESC, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var sessions []sessionRecord
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sessions, nil
}

func (s *stateStore) getSession(ctx context.Context, id string) (sessionRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, project_key, name, repo_path, home_path, logs_path, container_project_path, container_name, image, shell, branch, status, created_at_unix, updated_at_unix
FROM sessions
WHERE id = ?`, id)
	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRecord{}, errSessionNotFound
	}
	return session, err
}

type sessionScanner interface {
	Scan(dest ...any) error
}

func scanSession(scanner sessionScanner) (sessionRecord, error) {
	var session sessionRecord
	var createdAtUnix int64
	var updatedAtUnix int64
	if err := scanner.Scan(&session.ID, &session.ProjectKey, &session.Name, &session.RepoPath, &session.HomePath, &session.LogsPath, &session.ContainerProjectPath, &session.ContainerName, &session.Image, &session.Shell, &session.Branch, &session.Status, &createdAtUnix, &updatedAtUnix); err != nil {
		return sessionRecord{}, err
	}
	session.CreatedAt = time.Unix(createdAtUnix, 0)
	session.UpdatedAt = time.Unix(updatedAtUnix, 0)
	return session, nil
}
