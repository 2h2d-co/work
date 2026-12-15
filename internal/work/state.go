package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3" // register sqlite3 database driver
)

const (
	stateDBVersion              = 5
	currentContainerSpecVersion = 2
	minSessionIDPrefixLen       = 4
)

const (
	workspaceModeWorktree  = "worktree"
	workspaceModeWorkspace = "workspace"
	workspaceModeClone     = "clone"
)

var (
	errSessionNotFound  = errors.New("session not found")
	errSessionAmbiguous = errors.New("session reference is ambiguous")
)

type stateStore struct {
	db                      *sql.DB
	hasContainerSpecVersion bool
}

type projectRecord struct {
	Key        string
	SourcePath string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type attachedRepo struct {
	Name              string `json:"name"`
	SourcePath        string `json:"source_path"`
	WorktreePath      string `json:"worktree_path"`
	Branch            string `json:"branch"`
	BranchCreated     *bool  `json:"branch_created,omitempty"`
	BaseCommit        string `json:"base_commit,omitempty"`
	GitDir            string `json:"git_dir"`
	PendingPrep       bool   `json:"pending_prep,omitempty"`
	PendingNoDeps     bool   `json:"pending_no_deps,omitempty"`
	PendingMountCheck bool   `json:"pending_mount_check,omitempty"`
}

func boolPtr(v bool) *bool {
	return &v
}

// wasBranchCreated reports whether the attached repository's branch was created
// by this session. For pre-v0.5.2 sessions where branch_created was omitted
// (nil), a branch matching the session's generated default work/<name>-<id>
// name is treated as session-created.
func (r attachedRepo) wasBranchCreated(session sessionRecord) bool {
	if r.BranchCreated != nil {
		return *r.BranchCreated
	}
	if strings.TrimSpace(session.Name) == "" || strings.TrimSpace(session.ID) == "" {
		return false
	}
	return strings.TrimSpace(r.Branch) != "" && r.Branch == defaultWorkBranch(session.Name, session.ID)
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
	IsolationMode        string
	AttachedRepos        []attachedRepo
	Image                string
	Shell                string
	Branch               string
	BaseCommit           string
	Owner                string
	Labels               map[string]string
	Profile              string
	Offline              bool
	ContainerSpecVersion int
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
	if _, err := store.db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return nil, errors.Join(fmt.Errorf("enable WAL mode on state database %s: %w", stateDBPath(root), err), store.close())
	}
	if err := migrateStateDB(store.db); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate state database %s: %w", stateDBPath(root), err), store.close())
	}
	store.hasContainerSpecVersion = true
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
	if version < 1 || version > stateDBVersion {
		return nil, version, errors.Join(fmt.Errorf("unsupported state database version %d", version), store.close())
	}
	hasSpecCol, err := tableHasColumn(store.db, "sessions", "container_spec_version")
	if err != nil {
		return nil, version, errors.Join(fmt.Errorf("inspect sessions columns %s: %w", dbPath, err), store.close())
	}
	store.hasContainerSpecVersion = hasSpecCol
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
	query.Set("_journal_mode", "WAL")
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

	if version == 0 {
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
	isolation_mode TEXT NOT NULL DEFAULT 'worktree',
	attached_repos_json TEXT NOT NULL DEFAULT '[]',
	image TEXT NOT NULL,
	shell TEXT NOT NULL,
	branch TEXT NOT NULL,
	base_commit TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	labels_json TEXT NOT NULL DEFAULT '{}',
	profile TEXT NOT NULL DEFAULT '',
	offline INTEGER NOT NULL DEFAULT 0,
	container_spec_version INTEGER NOT NULL DEFAULT 0,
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
			`CREATE UNIQUE INDEX IF NOT EXISTS sessions_name_unique_idx ON sessions(name)`,
			`CREATE INDEX IF NOT EXISTS sessions_updated_idx ON sessions(updated_at_unix DESC)`,
			`PRAGMA user_version = 5`,
		}
		for _, statement := range statements {
			if _, err := tx.Exec(statement); err != nil {
				return err
			}
		}
		if err := ensureV040SchemaInTx(tx); err != nil {
			return err
		}
		if err := ensureEventsSchemaInTx(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	if version == 1 {
		v1ToV2 := []string{
			`ALTER TABLE sessions ADD COLUMN runtime TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN workspace_mode TEXT NOT NULL DEFAULT 'clone'`,
			`ALTER TABLE sessions ADD COLUMN attached_repos_json TEXT NOT NULL DEFAULT '[]'`,
			`ALTER TABLE sessions ADD COLUMN container_home TEXT NOT NULL DEFAULT '/home/work'`,
			`ALTER TABLE sessions ADD COLUMN source_path TEXT NOT NULL DEFAULT ''`,
			`UPDATE sessions SET source_path = COALESCE((SELECT source_path FROM projects WHERE projects.project_key = sessions.project_key), '') WHERE source_path = ''`,
			`PRAGMA user_version = 2`,
		}
		for _, statement := range v1ToV2 {
			if _, err := tx.Exec(statement); err != nil {
				return err
			}
		}
		version = 2
	}

	if version == 2 {
		v2ToV3Prefix := []string{
			`ALTER TABLE sessions ADD COLUMN base_commit TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN owner TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN labels_json TEXT NOT NULL DEFAULT '{}'`,
		}
		for _, statement := range v2ToV3Prefix {
			if _, err := tx.Exec(statement); err != nil {
				return err
			}
		}
		if err := deduplicateSessionNamesInTx(tx); err != nil {
			return err
		}
		v2ToV3Suffix := []string{
			`DROP INDEX IF EXISTS sessions_name_idx`,
			`CREATE UNIQUE INDEX IF NOT EXISTS sessions_name_unique_idx ON sessions(name)`,
			`PRAGMA user_version = 3`,
		}
		for _, statement := range v2ToV3Suffix {
			if _, err := tx.Exec(statement); err != nil {
				return err
			}
		}
	}

	if err := ensureV040SchemaInTx(tx); err != nil {
		return err
	}
	if err := ensureEventsSchemaInTx(tx); err != nil {
		return err
	}
	if version < stateDBVersion {
		if _, err := tx.Exec(`PRAGMA user_version = 5`); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func ensureV040SchemaInTx(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS trusted_configs (
	path TEXT PRIMARY KEY,
	sha256 TEXT NOT NULL,
	trusted_at TEXT NOT NULL
)`); err != nil {
		return err
	}
	cols, err := tableColumnsInTx(tx, "sessions")
	if err != nil {
		return err
	}
	if _, ok := cols["isolation_mode"]; !ok {
		if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN isolation_mode TEXT NOT NULL DEFAULT 'worktree'`); err != nil {
			return err
		}
	}
	if _, ok := cols["profile"]; !ok {
		if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN profile TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, ok := cols["offline"]; !ok {
		if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN offline INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, ok := cols["container_spec_version"]; !ok {
		if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN container_spec_version INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

func tableHasColumn(db *sql.DB, table string, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var cid int
		var name string
		var colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func tableColumnsInTx(tx *sql.Tx, table string) (map[string]struct{}, error) {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name string
		var colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

type duplicateSessionRow struct {
	id   string
	name string
}

func queryDuplicateSessionNamesInTx(tx *sql.Tx) ([]duplicateSessionRow, error) {
	rows, err := tx.Query(`SELECT id, name FROM sessions
WHERE name IN (SELECT name FROM sessions GROUP BY name HAVING COUNT(*) > 1)
ORDER BY name, updated_at_unix DESC, created_at_unix DESC, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var dups []duplicateSessionRow
	for rows.Next() {
		var r duplicateSessionRow
		if scanErr := rows.Scan(&r.id, &r.name); scanErr != nil {
			return nil, scanErr
		}
		dups = append(dups, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return dups, nil
}

func deduplicateSessionNamesInTx(tx *sql.Tx) error {
	dups, err := queryDuplicateSessionNamesInTx(tx)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(dups))
	for _, r := range dups {
		if _, ok := seen[r.name]; !ok {
			seen[r.name] = struct{}{}
			continue
		}
		suffix := r.id
		if len(suffix) > 8 {
			suffix = suffix[:8]
		}
		newName := r.name + "-" + suffix
		if _, err := tx.Exec(`UPDATE sessions SET name = ? WHERE id = ?`, newName, r.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *stateStore) close() error {
	return s.db.Close()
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
	if session.IsolationMode == "" {
		session.IsolationMode = isolationWorktree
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
	workspace_mode, isolation_mode, attached_repos_json, image, shell, branch, base_commit,
	owner, labels_json, profile, offline, container_spec_version, status, created_at_unix, updated_at_unix
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.ID, project.Key, session.SourcePath, session.Name, session.RepoPath, session.HomePath, session.LogsPath,
		session.ContainerProjectPath, session.ContainerHome, session.ContainerName, session.Runtime,
		session.WorkspaceMode, session.IsolationMode, attachedJSON, session.Image, session.Shell, session.Branch, session.BaseCommit,
		session.Owner, labelsJSON, strings.TrimSpace(session.Profile), boolToSQLiteInt(session.Offline), session.ContainerSpecVersion, session.Status, session.CreatedAt.Unix(), session.UpdatedAt.Unix()); err != nil {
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
	sessionSelectColumnsWithSpec = `s.id, s.project_key, COALESCE(NULLIF(s.source_path, ''), p.source_path, ''), s.name, s.repo_path, s.home_path, s.logs_path, s.container_project_path, s.container_home, s.container_name, s.runtime, s.workspace_mode, COALESCE(NULLIF(s.isolation_mode, ''), 'worktree'), s.attached_repos_json, s.image, s.shell, s.branch, s.base_commit, s.owner, s.labels_json, s.profile, s.offline, s.container_spec_version, s.status, s.created_at_unix, s.updated_at_unix`
	sessionSelectColumnsLegacy   = `s.id, s.project_key, COALESCE(NULLIF(s.source_path, ''), p.source_path, ''), s.name, s.repo_path, s.home_path, s.logs_path, s.container_project_path, s.container_home, s.container_name, s.runtime, s.workspace_mode, COALESCE(NULLIF(s.isolation_mode, ''), 'worktree'), s.attached_repos_json, s.image, s.shell, s.branch, s.base_commit, s.owner, s.labels_json, s.profile, s.offline, 0, s.status, s.created_at_unix, s.updated_at_unix`

	listSessionsQueryWithSpec = `SELECT ` + sessionSelectColumnsWithSpec + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
ORDER BY s.updated_at_unix DESC, s.created_at_unix DESC, s.id`
	listSessionsQueryLegacy = `SELECT ` + sessionSelectColumnsLegacy + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
ORDER BY s.updated_at_unix DESC, s.created_at_unix DESC, s.id`

	getSessionQueryWithSpec = `SELECT ` + sessionSelectColumnsWithSpec + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.id = ?`
	getSessionQueryLegacy = `SELECT ` + sessionSelectColumnsLegacy + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.id = ?`

	findSessionByNameQueryWithSpec = `SELECT ` + sessionSelectColumnsWithSpec + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.name = ?
ORDER BY s.updated_at_unix DESC
LIMIT 1`
	findSessionByNameQueryLegacy = `SELECT ` + sessionSelectColumnsLegacy + `
FROM sessions s
LEFT JOIN projects p ON p.project_key = s.project_key
WHERE s.name = ?
ORDER BY s.updated_at_unix DESC
LIMIT 1`
)

func (s *stateStore) listSessions(ctx context.Context) ([]sessionRecord, error) {
	query := listSessionsQueryLegacy
	if s.hasContainerSpecVersion {
		query = listSessionsQueryWithSpec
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
	query := getSessionQueryLegacy
	if s.hasContainerSpecVersion {
		query = getSessionQueryWithSpec
	}
	row := s.db.QueryRowContext(ctx, query, id)
	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRecord{}, errSessionNotFound
	}
	return session, err
}

func (s *stateStore) findSessionByName(ctx context.Context, name string) (sessionRecord, bool, error) {
	query := findSessionByNameQueryLegacy
	if s.hasContainerSpecVersion {
		query = findSessionByNameQueryWithSpec
	}
	row := s.db.QueryRowContext(ctx, query, name)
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

	sessions, err := s.listSessions(ctx)
	if err != nil {
		return sessionRecord{}, err
	}

	var nameMatches []sessionRecord
	for _, candidate := range sessions {
		if candidate.Name == trimmed {
			nameMatches = append(nameMatches, candidate)
		}
	}
	if len(nameMatches) == 1 {
		return nameMatches[0], nil
	}
	if len(nameMatches) > 1 {
		return sessionRecord{}, fmt.Errorf("%w: %q matches %d sessions by name; pass the session ID", errSessionAmbiguous, trimmed, len(nameMatches))
	}

	if len(trimmed) >= minSessionIDPrefixLen {
		var prefixMatches []sessionRecord
		for _, candidate := range sessions {
			if strings.HasPrefix(candidate.ID, trimmed) {
				prefixMatches = append(prefixMatches, candidate)
			}
		}
		if len(prefixMatches) == 1 {
			return prefixMatches[0], nil
		}
		if len(prefixMatches) > 1 {
			return sessionRecord{}, fmt.Errorf("%w: %q matches %d session IDs", errSessionAmbiguous, trimmed, len(prefixMatches))
		}
	}

	return sessionRecord{}, errSessionNotFound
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

func (s *stateStore) updateSessionContainerSpecVersion(ctx context.Context, id string, specVersion int, updatedAt time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE sessions SET container_spec_version = ?, updated_at_unix = ? WHERE id = ?`, specVersion, updatedAt.Unix(), id)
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
		&session.IsolationMode,
		&attachedJSON,
		&session.Image,
		&session.Shell,
		&session.Branch,
		&session.BaseCommit,
		&session.Owner,
		&labelsJSON,
		&session.Profile,
		&offlineInt,
		&session.ContainerSpecVersion,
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
