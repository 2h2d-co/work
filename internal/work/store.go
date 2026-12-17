package work

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	sessionSpecVersion     = 1
	sessionSpecFileName    = "session.json"
	sessionLockFileName    = ".lock"
	storeLockFileName      = ".store.lock"
	archiveTimestampFormat = "20060102T150405.000000000Z"
)

var (
	errSessionNotFound = errors.New("session not found")
	errSessionConflict = errors.New("session already exists")
	sessionNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// SessionRepo describes a single Git repository attached to a session.
type SessionRepo struct {
	Name          string `json:"name"`
	RelPath       string `json:"rel_path"`
	SourcePath    string `json:"source_path"`
	Branch        string `json:"branch"`
	BaseCommit    string `json:"base_commit"`
	ReviewRepoKey string `json:"review_repo_key"`
}

// SessionSpec is the single JSON source of truth persisted at <sessionDir>/session.json.
type SessionSpec struct {
	Version              int               `json:"version"`
	Name                 string            `json:"name"`
	ContainerName        string            `json:"container_name"`
	Runtime              string            `json:"runtime"`
	Image                string            `json:"image"`
	Shell                string            `json:"shell"`
	SourcePath           string            `json:"source_path"`
	ContainerProjectPath string            `json:"container_project_path"`
	ContainerHome        string            `json:"container_home"`
	Profile              string            `json:"profile"`
	Offline              bool              `json:"offline,omitempty"`
	SSH                  bool              `json:"ssh"`
	ReadOnlyRoot         bool              `json:"read_only_root"`
	CPUs                 int               `json:"cpus,omitempty"`
	Memory               string            `json:"memory,omitempty"`
	PidsLimit            int               `json:"pids_limit,omitempty"`
	Ports                []portSpec        `json:"ports,omitempty"`
	EnvPassthrough       []string          `json:"env_passthrough,omitempty"`
	TrustMise            bool              `json:"trust_mise,omitempty"`
	Repos                []SessionRepo     `json:"repos"`
	Labels               map[string]string `json:"labels,omitempty"`
	CreatedAt            time.Time         `json:"created_at"`
	UpdatedAt            time.Time         `json:"updated_at"`
	ArchivedAt           *time.Time        `json:"archived_at,omitempty"`
	ArchivedID           string            `json:"archived_id,omitempty"`
}

// sessionStore manages sessions purely on the local filesystem under <state.root>.
type sessionStore struct {
	root string
}

func validateSessionName(name string) error {
	if !sessionNamePattern.MatchString(name) || strings.Contains(name, "..") {
		return newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("invalid session name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$ and not contain '..'", name),
			nil,
		)
	}
	return nil
}

func validateArchiveID(id string) error {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`+"\x00") {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid archived session id %q", id), nil)
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid archived session id %q", id), nil)
		}
	}
	return nil
}

func containerNameForSession(name string) string {
	sum := sha256.Sum256([]byte(name))
	slug := slugifyName(name)
	if len(slug) > 32 {
		slug = strings.TrimRight(slug[:32], "-")
	}
	if slug == "" {
		slug = "session"
	}
	return "work-" + slug + "-" + hex.EncodeToString(sum[:4])
}

func openSessionStore(stateRoot string) (*sessionStore, error) {
	cleaned := filepath.Clean(strings.TrimSpace(stateRoot))
	if cleaned == "" || cleaned == "." {
		return nil, errors.New("state.root is required")
	}
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return nil, fmt.Errorf("create state root %s: %w", cleaned, err)
	}
	if err := ensurePrivateDir(cleaned, "state root"); err != nil {
		return nil, err
	}
	canonicalRoot, err := resolveCanonicalPathWithAncestor(cleaned)
	if err != nil {
		return nil, fmt.Errorf("resolve state root %s: %w", cleaned, err)
	}
	for _, sub := range []string{"sessions", "archive", "cache"} {
		dir := filepath.Join(canonicalRoot, sub)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create state %s directory: %w", sub, err)
		}
		if err := ensurePrivateDir(dir, "state "+sub+" directory"); err != nil {
			return nil, err
		}
	}
	return &sessionStore{root: canonicalRoot}, nil
}

func (s *sessionStore) Root() string {
	return s.root
}

func (s *sessionStore) SessionsDir() string {
	return filepath.Join(s.root, "sessions")
}

func (s *sessionStore) ArchiveDir() string {
	return filepath.Join(s.root, "archive")
}

func (s *sessionStore) SessionDir(name string) string {
	return filepath.Join(s.SessionsDir(), name)
}

func (s *sessionStore) ArchiveEntryDir(archivedID string) string {
	return filepath.Join(s.ArchiveDir(), archivedID)
}

func (s *sessionStore) lockStore() (func(), error) {
	return acquireFileLock(filepath.Join(s.root, storeLockFileName))
}

func (s *sessionStore) LockSession(name string) (func(), error) {
	if err := validateSessionName(name); err != nil {
		return nil, err
	}
	dir := s.SessionDir(name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", errSessionNotFound, name)
	}
	return acquireFileLock(filepath.Join(dir, sessionLockFileName))
}

// CreateStage creates a host-private staging directory under <state.root> for
// assembling a new session before atomic publication via PublishStage.
func (s *sessionStore) CreateStage(name string) (string, error) {
	if err := validateSessionName(name); err != nil {
		return "", err
	}
	suffix, err := randomTempSuffix()
	if err != nil {
		return "", err
	}
	stageDir := filepath.Join(s.root, ".stage-"+name+"-"+suffix)
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return "", fmt.Errorf("create session stage dir: %w", err)
	}
	for _, sub := range []string{"workspace", "home", "review"} {
		if err := os.Mkdir(filepath.Join(stageDir, sub), 0o700); err != nil {
			_ = removeAllWithRetry(stageDir)
			return "", fmt.Errorf("create staged %s dir: %w", sub, err)
		}
	}
	return stageDir, nil
}

// PublishStage writes session.json into stageDir and atomically renames
// stageDir into <state.root>/sessions/<spec.Name>. Returns ExitConflict if
// a session with spec.Name already exists.
func (s *sessionStore) PublishStage(stageDir string, spec SessionSpec) (string, error) {
	if err := validateSessionName(spec.Name); err != nil {
		return "", err
	}
	spec.Version = sessionSpecVersion
	if spec.CreatedAt.IsZero() {
		spec.CreatedAt = time.Now().UTC()
	}
	if spec.UpdatedAt.IsZero() {
		spec.UpdatedAt = spec.CreatedAt
	}
	if spec.ContainerName == "" {
		spec.ContainerName = containerNameForSession(spec.Name)
	}
	if err := writeSessionSpec(stageDir, spec); err != nil {
		return "", err
	}

	unlock, err := s.lockStore()
	if err != nil {
		return "", err
	}
	defer unlock()

	targetDir := s.SessionDir(spec.Name)
	if _, err := os.Lstat(targetDir); err == nil {
		return "", newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists", spec.Name), errSessionConflict)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat target session %s: %w", targetDir, err)
	}

	if err := os.Rename(stageDir, targetDir); err != nil {
		return "", fmt.Errorf("publish session %q: %w", spec.Name, err)
	}
	return targetDir, nil
}

func (s *sessionStore) Get(name string) (SessionSpec, string, error) {
	if err := validateSessionName(name); err != nil {
		return SessionSpec{}, "", err
	}
	dir := s.SessionDir(name)
	spec, err := readSessionSpec(dir)
	if errors.Is(err, os.ErrNotExist) {
		return SessionSpec{}, "", newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", name), errSessionNotFound)
	}
	if err != nil {
		return SessionSpec{}, "", err
	}
	return spec, dir, nil
}

func (s *sessionStore) Save(spec SessionSpec) error {
	if err := validateSessionName(spec.Name); err != nil {
		return err
	}
	dir := s.SessionDir(spec.Name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", spec.Name), errSessionNotFound)
	}
	spec.Version = sessionSpecVersion
	spec.UpdatedAt = time.Now().UTC()
	return writeSessionSpec(dir, spec)
}

func (s *sessionStore) List(includeArchived bool) ([]SessionSpec, error) {
	var sessions []SessionSpec
	active, err := readSpecsInDir(s.SessionsDir())
	if err != nil {
		return nil, err
	}
	sessions = append(sessions, active...)
	if includeArchived {
		archived, err := readSpecsInDir(s.ArchiveDir())
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, archived...)
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].Name != sessions[j].Name {
			return sessions[i].Name < sessions[j].Name
		}
		return sessions[i].CreatedAt.After(sessions[j].CreatedAt)
	})
	return sessions, nil
}

// Archive atomically renames sessions/<name> into archive/<name>.<utc-ns>/.
func (s *sessionStore) Archive(name string) (SessionSpec, string, error) {
	if err := validateSessionName(name); err != nil {
		return SessionSpec{}, "", err
	}
	unlock, err := s.lockStore()
	if err != nil {
		return SessionSpec{}, "", err
	}
	defer unlock()

	srcDir := s.SessionDir(name)
	spec, err := readSessionSpec(srcDir)
	if errors.Is(err, os.ErrNotExist) {
		return SessionSpec{}, "", newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", name), errSessionNotFound)
	}
	if err != nil {
		return SessionSpec{}, "", err
	}

	now := time.Now().UTC()
	archivedID := name + "." + now.Format(archiveTimestampFormat)
	dstDir := s.ArchiveEntryDir(archivedID)
	for seq := 1; seq <= 10; seq++ {
		if _, statErr := os.Lstat(dstDir); errors.Is(statErr, os.ErrNotExist) {
			break
		}
		now = now.Add(time.Nanosecond)
		archivedID = name + "." + now.Format(archiveTimestampFormat)
		dstDir = s.ArchiveEntryDir(archivedID)
	}

	spec.ArchivedAt = &now
	spec.ArchivedID = archivedID
	spec.UpdatedAt = now
	if err := writeSessionSpec(srcDir, spec); err != nil {
		return SessionSpec{}, "", err
	}
	if err := os.Rename(srcDir, dstDir); err != nil {
		return SessionSpec{}, "", fmt.Errorf("archive session %q: %w", name, err)
	}
	return spec, dstDir, nil
}

// Restore atomically renames archive/<archivedID> back into sessions/<targetName>.
func (s *sessionStore) Restore(archivedID string, newName string) (SessionSpec, string, error) {
	if err := validateArchiveID(archivedID); err != nil {
		return SessionSpec{}, "", err
	}
	unlock, err := s.lockStore()
	if err != nil {
		return SessionSpec{}, "", err
	}
	defer unlock()

	srcDir := s.ArchiveEntryDir(archivedID)
	spec, err := readSessionSpec(srcDir)
	if errors.Is(err, os.ErrNotExist) {
		return SessionSpec{}, "", newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("archived session %q not found", archivedID), errSessionNotFound)
	}
	if err != nil {
		return SessionSpec{}, "", err
	}

	targetName := strings.TrimSpace(newName)
	if targetName == "" {
		targetName = spec.Name
	}
	if err := validateSessionName(targetName); err != nil {
		return SessionSpec{}, "", err
	}

	dstDir := s.SessionDir(targetName)
	if _, statErr := os.Lstat(dstDir); statErr == nil {
		return SessionSpec{}, "", newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists", targetName), errSessionConflict)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return SessionSpec{}, "", fmt.Errorf("stat target session %s: %w", dstDir, statErr)
	}

	if targetName != spec.Name {
		spec.Name = targetName
		spec.ContainerName = containerNameForSession(targetName)
	}
	spec.ArchivedAt = nil
	spec.ArchivedID = ""
	spec.UpdatedAt = time.Now().UTC()
	if err := writeSessionSpec(srcDir, spec); err != nil {
		return SessionSpec{}, "", err
	}
	if err := os.Rename(srcDir, dstDir); err != nil {
		return SessionSpec{}, "", fmt.Errorf("restore archived session %q as %q: %w", archivedID, targetName, err)
	}
	return spec, dstDir, nil
}

// PurgeActive permanently deletes an active session directory.
func (s *sessionStore) PurgeActive(name string) error {
	if err := validateSessionName(name); err != nil {
		return err
	}
	unlock, err := s.lockStore()
	if err != nil {
		return err
	}
	defer unlock()

	if _, err := os.Lstat(s.SessionDir(name)); errors.Is(err, os.ErrNotExist) {
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", name), errSessionNotFound)
	}
	return removeAllInRootWithRetry(s.SessionsDir(), name)
}

// PurgeArchived permanently deletes an archived session directory.
func (s *sessionStore) PurgeArchived(archivedID string) error {
	if err := validateArchiveID(archivedID); err != nil {
		return err
	}
	unlock, err := s.lockStore()
	if err != nil {
		return err
	}
	defer unlock()

	if _, err := os.Lstat(s.ArchiveEntryDir(archivedID)); errors.Is(err, os.ErrNotExist) {
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("archived session %q not found", archivedID), errSessionNotFound)
	}
	return removeAllInRootWithRetry(s.ArchiveDir(), archivedID)
}

// PurgeAllArchived permanently deletes every archived session under archive/.
// Active sessions under sessions/ are never touched.
func (s *sessionStore) PurgeAllArchived() ([]string, error) {
	entries, err := os.ReadDir(s.ArchiveDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read archive directory: %w", err)
	}
	var purged []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		id := entry.Name()
		if validateArchiveID(id) != nil {
			continue
		}
		if err := s.PurgeArchived(id); err != nil {
			return purged, err
		}
		purged = append(purged, id)
	}
	sort.Strings(purged)
	return purged, nil
}

// PruneArchived permanently removes archived sessions older than olderThan
// based on archived_at in session.json. Active sessions are never touched.
func (s *sessionStore) PruneArchived(olderThan time.Duration, now time.Time) ([]string, error) {
	if olderThan <= 0 {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "older-than duration must be positive", nil)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-olderThan)

	entries, err := os.ReadDir(s.ArchiveDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read archive directory: %w", err)
	}

	var purged []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		id := entry.Name()
		if validateArchiveID(id) != nil {
			continue
		}
		spec, readErr := readSessionSpec(s.ArchiveEntryDir(id))
		if readErr != nil || spec.ArchivedAt == nil {
			continue
		}
		if spec.ArchivedAt.Before(cutoff) {
			if err := s.PurgeArchived(id); err != nil {
				return purged, err
			}
			purged = append(purged, id)
		}
	}
	sort.Strings(purged)
	return purged, nil
}

func readSpecsInDir(parent string) ([]SessionSpec, error) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", parent, err)
	}
	var specs []SessionSpec
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		spec, readErr := readSessionSpec(filepath.Join(parent, entry.Name()))
		if readErr != nil {
			continue
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func writeSessionSpec(sessionDir string, spec SessionSpec) error {
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return fmt.Errorf("encode session spec: %w", err)
	}
	root, err := openRealDirRoot(sessionDir, "session directory")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return atomicWritePrivateFileInRoot(root, sessionSpecFileName, append(data, '\n'))
}

func readSessionSpec(sessionDir string) (SessionSpec, error) {
	p := filepath.Clean(filepath.Join(sessionDir, sessionSpecFileName))
	data, err := os.ReadFile(p)
	if err != nil {
		return SessionSpec{}, err
	}
	var spec SessionSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return SessionSpec{}, fmt.Errorf("decode %s: %w", p, err)
	}
	return spec, nil
}
