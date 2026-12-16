package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3" // register sqlite3 database driver
)

const (
	stateDBVersion        = 6
	minSessionIDPrefixLen = 4
)

const (
	workspaceModeWorktree  = "worktree"
	workspaceModeWorkspace = "workspace"
)

const (
	sessionStatusStarting = "starting"
	sessionStatusRunning  = "running"
	sessionStatusStopped  = "stopped"
	sessionStatusArchived = "archived"
)

var (
	errSessionNotFound  = errors.New("session not found")
	errSessionAmbiguous = errors.New("session reference is ambiguous")
)

type stateStore struct {
	db      *sql.DB
	cleanup func()
}

type projectRecord struct {
	Key        string
	SourcePath string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type attachedRepo struct {
	Name         string `json:"name"`
	SourcePath   string `json:"source_path"`
	WorktreePath string `json:"worktree_path"`
	Branch       string `json:"branch"`
	BaseCommit   string `json:"base_commit,omitempty"`
}

type sessionRecord struct {
	ID                   string
	ProjectKey           string
	SourcePath           string
	Name                 string
	RepoPath             string
	HomePath             string
	LogsPath             string
	ContainerProjectPath string
	ContainerHome        string
	ContainerName        string
	Runtime              string
	WorkspaceMode        string
	AttachedRepos        []attachedRepo
	Image                string
	Shell                string
	Branch               string
	BaseCommit           string
	Owner                string
	Labels               map[string]string
	Profile              string
	Offline              bool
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
	dbPath := stateDBPath(root)
	store, err := openStateDB(stateSQLiteDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("open state database %s: %w", dbPath, err)
	}
	if _, err := store.db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, errors.Join(fmt.Errorf("enable WAL mode on state database %s: %w", dbPath, err), store.close())
	}
	if err := initStateDB(store.db, dbPath); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize state database %s: %w", dbPath, err), store.close())
	}
	if err := ensurePrivateFile(dbPath, "state database"); err != nil {
		return nil, errors.Join(err, store.close())
	}
	return store, nil
}

func copyFileForReadOnlySnapshot(srcPath string, dstPath string) error {
	in, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(filepath.Clean(dstPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		return errors.Join(copyErr, out.Close())
	}
	return out.Close()
}

const (
	readOnlySnapshotMaxAttempts = 5
	readOnlySnapshotRetryDelay  = 15 * time.Millisecond
)

type readOnlyFileStamp struct {
	exists      bool
	ino         uint64
	size        int64
	modTimeNano int64
	headerSig   [24]byte
	hasHeader   bool
}

func statReadOnlySnapshotFile(path string, isWAL bool) (readOnlyFileStamp, error) {
	info, err := os.Lstat(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return readOnlyFileStamp{exists: false}, nil
	}
	if err != nil {
		return readOnlyFileStamp{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return readOnlyFileStamp{exists: false}, nil
	}
	stamp := readOnlyFileStamp{
		exists:      true,
		size:        info.Size(),
		modTimeNano: info.ModTime().UnixNano(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.ino = st.Ino
	}
	minHeaderSize := int64(28)
	if isWAL {
		minHeaderSize = 24
	}
	if info.Size() >= minHeaderSize {
		f, openErr := os.Open(filepath.Clean(path))
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				return readOnlyFileStamp{exists: false}, nil
			}
			return readOnlyFileStamp{}, openErr
		}
		if isWAL {
			// WAL header bytes 0..23 include magic, format, page size, checkpoint seq, and salts.
			if _, readErr := io.ReadFull(f, stamp.headerSig[:]); readErr == nil {
				stamp.hasHeader = true
			}
		} else {
			// SQLite DB header bytes 24..27 hold the file change counter.
			var hdr [28]byte
			if _, readErr := io.ReadFull(f, hdr[:]); readErr == nil {
				copy(stamp.headerSig[:4], hdr[24:28])
				stamp.hasHeader = true
			}
		}
		_ = f.Close()
	}
	return stamp, nil
}

func copyStateDBForReadOnlySnapshot(dbPath string, snapDBPath string, betweenCopies func()) error {
	walSrc := dbPath + "-wal"
	walDst := snapDBPath + "-wal"

	for attempt := 0; attempt < readOnlySnapshotMaxAttempts; attempt++ {
		_ = os.Remove(snapDBPath)
		_ = os.Remove(walDst)

		dbBefore, err := statReadOnlySnapshotFile(dbPath, false)
		if err != nil {
			return fmt.Errorf("stat state database %s for read-only open: %w", dbPath, err)
		}
		if !dbBefore.exists {
			return fmt.Errorf("state database %s disappeared during read-only open", dbPath)
		}
		walBefore, err := statReadOnlySnapshotFile(walSrc, true)
		if err != nil {
			return fmt.Errorf("stat state WAL %s for read-only open: %w", walSrc, err)
		}

		walUnlinkedMidCopy := false
		if walBefore.exists {
			if copyErr := copyFileForReadOnlySnapshot(walSrc, walDst); copyErr != nil {
				if errors.Is(copyErr, os.ErrNotExist) {
					walUnlinkedMidCopy = true
				} else {
					return fmt.Errorf("copy state WAL %s for read-only open: %w", walSrc, copyErr)
				}
			}
		}

		if betweenCopies != nil {
			betweenCopies()
		}

		if !walUnlinkedMidCopy {
			if copyErr := copyFileForReadOnlySnapshot(dbPath, snapDBPath); copyErr != nil {
				return fmt.Errorf("copy state database %s for read-only open: %w", dbPath, copyErr)
			}

			dbAfter, err := statReadOnlySnapshotFile(dbPath, false)
			if err != nil {
				return fmt.Errorf("stat state database %s after read-only copy: %w", dbPath, err)
			}
			walAfter, err := statReadOnlySnapshotFile(walSrc, true)
			if err != nil {
				return fmt.Errorf("stat state WAL %s after read-only copy: %w", walSrc, err)
			}
			if dbBefore == dbAfter && walBefore == walAfter {
				return nil
			}
		}

		if attempt+1 < readOnlySnapshotMaxAttempts {
			time.Sleep(readOnlySnapshotRetryDelay)
		}
	}
	return fmt.Errorf("copy state database %s for read-only open: concurrent modifications prevented consistent snapshot after %d attempts", dbPath, readOnlySnapshotMaxAttempts)
}

func openStateStoreReadOnly(root string) (*stateStore, int, error) {
	if err := ensurePrivateDir(root, "state root"); err != nil {
		return nil, 0, err
	}
	dbPath := stateDBPath(root)
	if err := ensurePrivateFile(dbPath, "state database"); err != nil {
		return nil, 0, err
	}

	// Copy work.db (and any -wal file) to a private throwaway directory so
	// SQLite WAL recovery never writes -shm/-wal sidecar files into the live
	// state root and succeeds even when stateRoot is read-only (0500).
	tmpDir, err := os.MkdirTemp("", "work-state-ro-*")
	if err != nil {
		return nil, 0, fmt.Errorf("create read-only state snapshot dir: %w", err)
	}
	cleanupTmp := func() { _ = os.RemoveAll(tmpDir) }

	snapDBPath := filepath.Join(tmpDir, "work.db")
	if err := copyStateDBForReadOnlySnapshot(dbPath, snapDBPath, nil); err != nil {
		cleanupTmp()
		return nil, 0, err
	}

	store, err := openStateDB(stateSQLiteSnapshotDSN(snapDBPath))
	if err != nil {
		cleanupTmp()
		return nil, 0, fmt.Errorf("open state database %s read-only: %w", dbPath, err)
	}
	store.cleanup = cleanupTmp
	if _, err := store.db.Exec("PRAGMA query_only = ON"); err != nil {
		return nil, 0, errors.Join(fmt.Errorf("enable query_only on state database %s: %w", dbPath, err), store.close())
	}
	version, err := readStateDBVersion(store.db)
	if err != nil {
		return nil, 0, errors.Join(fmt.Errorf("read state database version %s: %w", dbPath, err), store.close())
	}
	if version != stateDBVersion {
		return nil, version, errors.Join(schemaVersionError(dbPath, version), store.close())
	}
	return store, version, nil
}

func schemaVersionError(dbPath string, version int) error {
	if version > 0 && version < stateDBVersion {
		return fmt.Errorf(
			"state database %s uses schema v%d (pre-v0.6.0); finish or remove old sessions with work v0.5.x and remove %s before upgrading to v0.6.0",
			dbPath,
			version,
			dbPath,
		)
	}
	return fmt.Errorf("unsupported state database version %d (expected %d)", version, stateDBVersion)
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
	query.Set("_journal_mode", "WAL")
	u.RawQuery = query.Encode()
	return u.String()
}

func stateSQLiteSnapshotDSN(path string) string {
	u := url.URL{Scheme: "file", Path: filepath.Clean(path)}
	query := u.Query()
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "on")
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

func initStateDB(db *sql.DB, dbPath string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == stateDBVersion {
		return tx.Commit()
	}
	if version != 0 {
		return schemaVersionError(dbPath, version)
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
	source_path TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL,
	repo_path TEXT NOT NULL,
	home_path TEXT NOT NULL,
	logs_path TEXT NOT NULL,
	container_project_path TEXT NOT NULL,
	container_home TEXT NOT NULL DEFAULT '/home/work',
	container_name TEXT NOT NULL UNIQUE,
	runtime TEXT NOT NULL DEFAULT '',
	workspace_mode TEXT NOT NULL DEFAULT 'worktree',
	attached_repos_json TEXT NOT NULL DEFAULT '[]',
	image TEXT NOT NULL,
	shell TEXT NOT NULL,
	branch TEXT NOT NULL,
	base_commit TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	labels_json TEXT NOT NULL DEFAULT '{}',
	profile TEXT NOT NULL DEFAULT '',
	offline INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	created_at_unix INTEGER NOT NULL,
	updated_at_unix INTEGER NOT NULL,
	CHECK (id <> ''),
	CHECK (name <> ''),
	CHECK (repo_path <> ''),
	CHECK (home_path <> ''),
	CHECK (logs_path <> ''),
	CHECK (container_project_path <> ''),
	CHECK (container_home <> ''),
	CHECK (container_name <> ''),
	CHECK (image <> ''),
	CHECK (shell <> ''),
	CHECK (status <> ''),
	CHECK (updated_at_unix >= created_at_unix)
)`,
		`CREATE INDEX IF NOT EXISTS sessions_project_idx ON sessions(project_key, updated_at_unix DESC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_active_name ON sessions(name) WHERE status != 'archived'`,
		`CREATE INDEX IF NOT EXISTS sessions_updated_idx ON sessions(updated_at_unix DESC)`,
		`CREATE TABLE IF NOT EXISTS trusted_configs (
	path TEXT PRIMARY KEY,
	sha256 TEXT NOT NULL,
	trusted_at TEXT NOT NULL
)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	if err := ensureEventsSchemaInTx(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`PRAGMA user_version = 6`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *stateStore) close() error {
	var err error
	if s.db != nil {
		err = s.db.Close()
	}
	if s.cleanup != nil {
		s.cleanup()
		s.cleanup = nil
	}
	return err
}

func (s *stateStore) createSession(ctx context.Context, project projectRecord, session sessionRecord) error {
	if project.CreatedAt.IsZero() || project.UpdatedAt.IsZero() || session.CreatedAt.IsZero() || session.UpdatedAt.IsZero() {
		return errors.New("project and session timestamps are required")
	}
	if session.ContainerHome == "" {
		session.ContainerHome = defaultContainerHome
	}
	if session.WorkspaceMode == "" {
		session.WorkspaceMode = workspaceModeWorktree
	}
	if session.SourcePath == "" {
		session.SourcePath = project.SourcePath
	}
	attachedJSON, err := marshalAttachedRepos(session.AttachedRepos)
	if err != nil {
		return err
	}
	labelsJSON, err := marshalLabels(session.Labels)
	if err != nil {
		return err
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
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(
	id, project_key, source_path, name, repo_path, home_path, logs_path,
	container_project_path, container_home, container_name, runtime,
	workspace_mode, attached_repos_json, image, shell, branch, base_commit,
	owner, labels_json, profile, offline, status, created_at_unix, updated_at_unix
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID, project.Key, session.SourcePath, session.Name, session.RepoPath, session.HomePath, session.LogsPath,
		session.ContainerProjectPath, session.ContainerHome, session.ContainerName, session.Runtime,
		session.WorkspaceMode, attachedJSON, session.Image, session.Shell, session.Branch, session.BaseCommit,
		session.Owner, labelsJSON, strings.TrimSpace(session.Profile), boolToSQLiteInt(session.Offline), session.Status, session.CreatedAt.Unix(), session.UpdatedAt.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func boolToSQLiteInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

const (
	sessionSelectColumns = `s.id, s.project_key, COALESCE(NULLIF(s.source_path, ''), p.source_path, ''), s.name, s.repo_path, s.home_path, s.logs_path, s.container_project_path, s.container_home, s.container_name, s.runtime, s.workspace_mode, s.attached_repos_json, s.image, s.shell, s.branch, s.base_commit, s.owner, s.labels_json, s.profile, s.offline, s.status, s.created_at_unix, s.updated_at_unix`

	listActiveSessionsQuery = `SELECT ` + sessionSelectColumns + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.status != 'archived'
ORDER BY s.updated_at_unix DESC, s.created_at_unix DESC, s.id`

	listAllSessionsQuery = `SELECT ` + sessionSelectColumns + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
ORDER BY s.updated_at_unix DESC, s.created_at_unix DESC, s.id`

	getSessionQuery = `SELECT ` + sessionSelectColumns + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.id = ?`

	findActiveSessionByNameQuery = `SELECT ` + sessionSelectColumns + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.name = ? AND s.status != 'archived'
ORDER BY s.updated_at_unix DESC
LIMIT 1`
)

func (s *stateStore) listSessions(ctx context.Context, includeArchived bool) ([]sessionRecord, error) {
	query := listActiveSessionsQuery
	if includeArchived {
		query = listAllSessionsQuery
	}
	rows, err := s.db.QueryContext(ctx, query)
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
	row := s.db.QueryRowContext(ctx, getSessionQuery, id)
	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRecord{}, errSessionNotFound
	}
	return session, err
}

func (s *stateStore) findSessionByName(ctx context.Context, name string) (sessionRecord, bool, error) {
	row := s.db.QueryRowContext(ctx, findActiveSessionByNameQuery, name)
	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRecord{}, false, nil
	}
	if err != nil {
		return sessionRecord{}, false, err
	}
	return session, true, nil
}

func (s *stateStore) resolveSession(ctx context.Context, ref string) (sessionRecord, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return sessionRecord{}, errSessionNotFound
	}
	session, err := s.getSession(ctx, trimmed)
	if err == nil {
		return session, nil
	}
	if !errors.Is(err, errSessionNotFound) {
		return sessionRecord{}, err
	}

	allSessions, err := s.listSessions(ctx, true)
	if err != nil {
		return sessionRecord{}, err
	}

	var active []sessionRecord
	var archived []sessionRecord
	for _, candidate := range allSessions {
		if candidate.Status == sessionStatusArchived {
			archived = append(archived, candidate)
		} else {
			active = append(active, candidate)
		}
	}

	// Prefer active sessions by exact name, then active by ID prefix, then archived by ID prefix, then archived by unique name.
	if match, found, matchErr := matchSessionByName(active, trimmed); matchErr != nil || found {
		return match, matchErr
	}
	if len(trimmed) >= minSessionIDPrefixLen {
		if match, found, matchErr := matchSessionByIDPrefix(active, trimmed); matchErr != nil || found {
			return match, matchErr
		}
		if match, found, matchErr := matchSessionByIDPrefix(archived, trimmed); matchErr != nil || found {
			return match, matchErr
		}
	}
	if match, found, matchErr := matchSessionByName(archived, trimmed); matchErr != nil || found {
		return match, matchErr
	}

	return sessionRecord{}, errSessionNotFound
}

func matchSessionByName(sessions []sessionRecord, name string) (sessionRecord, bool, error) {
	var matches []sessionRecord
	for _, candidate := range sessions {
		if candidate.Name == name {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	if len(matches) > 1 {
		return sessionRecord{}, false, fmt.Errorf("%w: %q matches %d sessions by name; pass the session ID", errSessionAmbiguous, name, len(matches))
	}
	return sessionRecord{}, false, nil
}

func matchSessionByIDPrefix(sessions []sessionRecord, prefix string) (sessionRecord, bool, error) {
	var matches []sessionRecord
	for _, candidate := range sessions {
		if strings.HasPrefix(candidate.ID, prefix) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	if len(matches) > 1 {
		return sessionRecord{}, false, fmt.Errorf("%w: %q matches %d session IDs", errSessionAmbiguous, prefix, len(matches))
	}
	return sessionRecord{}, false, nil
}

func (s *stateStore) updateSessionStatus(ctx context.Context, id string, status string, updatedAt time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE sessions SET status = ?, updated_at_unix = ? WHERE id = ?`, status, updatedAt.Unix(), id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errSessionNotFound
	}
	return nil
}

func (s *stateStore) archiveSession(ctx context.Context, id string, now time.Time) error {
	return s.updateSessionStatus(ctx, id, sessionStatusArchived, now)
}

func (s *stateStore) archiveSessionWithEvent(ctx context.Context, id string, sessionName string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(
		ctx,
		`UPDATE sessions SET status = ?, updated_at_unix = ? WHERE id = ? AND status != ?`,
		sessionStatusArchived,
		now.Unix(),
		id,
		sessionStatusArchived,
	)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var currentStatus string
		checkErr := tx.QueryRowContext(ctx, `SELECT status FROM sessions WHERE id = ?`, id).Scan(&currentStatus)
		if errors.Is(checkErr, sql.ErrNoRows) {
			return errSessionNotFound
		}
		if checkErr != nil {
			return checkErr
		}
		return newCLIError(
			ExitPolicyRefused,
			ErrCodePolicyRefused,
			fmt.Sprintf("session %q (%s) is already archived; run `work purge %s` to delete permanently or `work restore %s` to restore", sessionName, id, id, id),
			nil,
		)
	}
	if _, err := appendEventInTx(ctx, tx, id, sessionName, eventSessionArchived, nil); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *stateStore) restoreSession(ctx context.Context, id string, newName string, now time.Time) (sessionRecord, error) {
	return s.restoreSessionInternal(ctx, id, newName, now, false)
}

func (s *stateStore) restoreSessionWithEvent(ctx context.Context, id string, newName string, now time.Time) (sessionRecord, error) {
	return s.restoreSessionInternal(ctx, id, newName, now, true)
}

func (s *stateStore) restoreSessionInternal(ctx context.Context, id string, newName string, now time.Time, emitEvent bool) (sessionRecord, error) {
	if newName != "" {
		if err := validateSessionName(newName); err != nil {
			return sessionRecord{}, err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sessionRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, getSessionQuery, id)
	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRecord{}, errSessionNotFound
	}
	if err != nil {
		return sessionRecord{}, err
	}
	if session.Status != sessionStatusArchived {
		return sessionRecord{}, newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("session %q (%s) is not archived (status: %s)", session.Name, session.ID, session.Status),
			nil,
		)
	}

	targetName := newName
	if targetName == "" {
		targetName = session.Name
	}
	var existingID string
	checkErr := tx.QueryRowContext(
		ctx,
		`SELECT id FROM sessions WHERE name = ? AND status != 'archived' AND id != ? LIMIT 1`,
		targetName,
		session.ID,
	).Scan(&existingID)
	if checkErr == nil {
		return sessionRecord{}, newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("cannot restore session %s as %q: active session %s already uses that name; pass --name to choose a different name", session.ID, targetName, existingID),
			nil,
		)
	}
	if !errors.Is(checkErr, sql.ErrNoRows) {
		return sessionRecord{}, checkErr
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE sessions SET name = ?, status = ?, updated_at_unix = ? WHERE id = ?`,
		targetName,
		sessionStatusStopped,
		now.Unix(),
		session.ID,
	); err != nil {
		return sessionRecord{}, err
	}
	if emitEvent {
		if _, err := appendEventInTx(ctx, tx, session.ID, targetName, eventSessionRestored, map[string]any{
			"name": targetName,
		}); err != nil {
			return sessionRecord{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return sessionRecord{}, err
	}
	session.Name = targetName
	session.Status = sessionStatusStopped
	session.UpdatedAt = time.Unix(now.Unix(), 0)
	return session, nil
}

func (s *stateStore) updateSessionAttachedRepos(ctx context.Context, id string, repos []attachedRepo, updatedAt time.Time) error {
	attachedJSON, err := marshalAttachedRepos(repos)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE sessions SET attached_repos_json = ?, updated_at_unix = ? WHERE id = ?`, attachedJSON, updatedAt.Unix(), id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errSessionNotFound
	}
	return nil
}

func (s *stateStore) updateSessionWorkspaceMetadata(ctx context.Context, session sessionRecord) error {
	attachedJSON, err := marshalAttachedRepos(session.AttachedRepos)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(
		ctx,
		`UPDATE sessions SET repo_path = ?, attached_repos_json = ?, base_commit = ?, updated_at_unix = ? WHERE id = ?`,
		session.RepoPath,
		attachedJSON,
		session.BaseCommit,
		session.UpdatedAt.Unix(),
		session.ID,
	)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errSessionNotFound
	}
	return nil
}

func (s *stateStore) deleteSession(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errSessionNotFound
	}
	return nil
}

func (s *stateStore) deleteSessionWithEvent(
	ctx context.Context,
	id string,
	sessionName string,
	eventType string,
	payload map[string]any,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return errSessionNotFound
	}
	if _, err := appendEventInTx(ctx, tx, id, sessionName, eventType, payload); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *stateStore) setTrustedConfig(ctx context.Context, path string, sha256Hash string, trustedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO trusted_configs(path, sha256, trusted_at)
VALUES (?, ?, ?)
ON CONFLICT(path) DO UPDATE SET
	sha256 = excluded.sha256,
	trusted_at = excluded.trusted_at`, path, sha256Hash, trustedAt.UTC().Format(time.RFC3339))
	return err
}

func (s *stateStore) getTrustedConfig(ctx context.Context, path string) (trustedConfigRecord, bool, error) {
	var rec trustedConfigRecord
	err := s.db.QueryRowContext(ctx, `SELECT path, sha256, trusted_at FROM trusted_configs WHERE path = ?`, path).
		Scan(&rec.Path, &rec.SHA256, &rec.TrustedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return trustedConfigRecord{}, false, nil
	}
	if err != nil {
		return trustedConfigRecord{}, false, err
	}
	return rec, true, nil
}

func (s *stateStore) deleteTrustedConfig(ctx context.Context, path string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM trusted_configs WHERE path = ?`, path)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *stateStore) listTrustedConfigs(ctx context.Context) ([]trustedConfigRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, sha256, trusted_at FROM trusted_configs ORDER BY path ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var records []trustedConfigRecord
	for rows.Next() {
		var rec trustedConfigRecord
		if err := rows.Scan(&rec.Path, &rec.SHA256, &rec.TrustedAt); err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

type sessionScanner interface {
	Scan(dest ...any) error
}

func scanSession(scanner sessionScanner) (sessionRecord, error) {
	var session sessionRecord
	var attachedJSON string
	var labelsJSON string
	var offlineInt int
	var createdAtUnix int64
	var updatedAtUnix int64
	if err := scanner.Scan(
		&session.ID,
		&session.ProjectKey,
		&session.SourcePath,
		&session.Name,
		&session.RepoPath,
		&session.HomePath,
		&session.LogsPath,
		&session.ContainerProjectPath,
		&session.ContainerHome,
		&session.ContainerName,
		&session.Runtime,
		&session.WorkspaceMode,
		&attachedJSON,
		&session.Image,
		&session.Shell,
		&session.Branch,
		&session.BaseCommit,
		&session.Owner,
		&labelsJSON,
		&session.Profile,
		&offlineInt,
		&session.Status,
		&createdAtUnix,
		&updatedAtUnix,
	); err != nil {
		return sessionRecord{}, err
	}
	repos, err := unmarshalAttachedRepos(attachedJSON)
	if err != nil {
		return sessionRecord{}, fmt.Errorf("decode attached_repos_json for session %s: %w", session.ID, err)
	}
	labels, err := unmarshalLabels(labelsJSON)
	if err != nil {
		return sessionRecord{}, fmt.Errorf("decode labels_json for session %s: %w", session.ID, err)
	}
	session.AttachedRepos = repos
	session.Labels = labels
	session.Offline = offlineInt != 0
	session.CreatedAt = time.Unix(createdAtUnix, 0)
	session.UpdatedAt = time.Unix(updatedAtUnix, 0)
	return session, nil
}

func marshalLabels(labels map[string]string) (string, error) {
	if len(labels) == 0 {
		return "{}", nil
	}
	data, err := json.Marshal(labels)
	if err != nil {
		return "", fmt.Errorf("encode labels_json: %w", err)
	}
	return string(data), nil
}

func unmarshalLabels(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return map[string]string{}, nil
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(trimmed), &labels); err != nil {
		return nil, err
	}
	if len(labels) == 0 {
		return map[string]string{}, nil
	}
	return labels, nil
}

func marshalAttachedRepos(repos []attachedRepo) (string, error) {
	if len(repos) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(repos)
	if err != nil {
		return "", fmt.Errorf("encode attached_repos_json: %w", err)
	}
	return string(data), nil
}

func unmarshalAttachedRepos(raw string) ([]attachedRepo, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var repos []attachedRepo
	if err := json.Unmarshal([]byte(raw), &repos); err != nil {
		return nil, err
	}
	return repos, nil
}
