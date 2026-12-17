package work

import (
	"context"
	"crypto/rand"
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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	sessionSpecVersion     = 1
	sessionSpecFileName    = "session.json"
	storeLockFileName      = ".store.lock"
	archiveTimestampFormat = "20060102T150405.000000000Z"
	stageDirPrefix         = ".stage-"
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
	SessionID            string            `json:"session_id,omitempty"`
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
	if !sessionNamePattern.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") {
		return newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("invalid session name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$, not contain '..', and not end with '.'", name),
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

func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func containerNameForSession(stateRoot string, name string, sessionID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(filepath.Clean(strings.TrimSpace(stateRoot))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(name))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sessionID))
	sum := h.Sum(nil)
	slug := slugifyName(name)
	if len(slug) > 32 {
		slug = strings.TrimRight(slug[:32], "-")
	}
	if slug == "" {
		slug = "session"
	}
	return "work-" + slug + "-" + hex.EncodeToString(sum[:8])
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
		return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	canonicalRoot, err := resolveCanonicalPathWithAncestor(cleaned)
	if err != nil {
		return nil, fmt.Errorf("resolve state root %s: %w", cleaned, err)
	}
	for _, sub := range []string{"sessions", "archive", "locks", "cache"} {
		dir := filepath.Join(canonicalRoot, sub)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create state %s directory: %w", sub, err)
		}
		if err := ensurePrivateDir(dir, "state "+sub+" directory"); err != nil {
			return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
		}
	}
	// Create container-writable <state.root>/cache/shared beneath the host-private
	// 0700 <state.root>/cache parent without enforcing 0700 mode bits on shared,
	// so a container running `chmod 755 /cache` can never brick host commands.
	cacheParentRoot, err := openRealDirRoot(filepath.Join(canonicalRoot, "cache"), "state cache directory")
	if err != nil {
		return nil, err
	}
	defer func() { _ = cacheParentRoot.Close() }()
	sharedCacheRoot, err := ensureDirInRoot(cacheParentRoot, "shared")
	if err != nil {
		return nil, fmt.Errorf("create shared cache directory: %w", err)
	}
	_ = sharedCacheRoot.Close()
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

func (s *sessionStore) LocksDir() string {
	return filepath.Join(s.root, "locks")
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

// LockSessionName acquires an exclusive advisory flock at <state.root>/locks/<name>.lock
// outside the session directory so archiving, purging, restoring, or recreating the
// session never unlinks or invalidates the lock.
func (s *sessionStore) LockSessionName(name string) (func(), error) {
	return s.LockSessionNameContext(context.Background(), name)
}

// LockSessionNameContext acquires the per-session lock while honoring ctx cancellation.
func (s *sessionStore) LockSessionNameContext(ctx context.Context, name string) (func(), error) {
	if err := validateSessionName(name); err != nil {
		return nil, err
	}
	unlock, err := acquireFileLockContext(ctx, filepath.Join(s.LocksDir(), name+".lock"))
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(unlock)
	}, nil
}

func (s *sessionStore) tryLockSessionName(name string) (func(), bool, error) {
	if err := validateSessionName(name); err != nil {
		return nil, false, err
	}
	locksRoot, err := openRealDirRoot(s.LocksDir(), "session locks directory")
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = locksRoot.Close() }()

	lockName := name + ".lock"
	file, err := locksRoot.OpenFile(lockName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open session lock %s: %w", lockName, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("try lock %s: %w", lockName, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
			_ = file.Close()
		})
	}, true, nil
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
	stageDir := filepath.Join(s.root, stageDirPrefix+name+"-"+suffix)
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
	if spec.SessionID == "" {
		id, err := newSessionID()
		if err != nil {
			return "", err
		}
		spec.SessionID = id
	}
	if spec.ContainerName == "" {
		spec.ContainerName = containerNameForSession(s.root, spec.Name, spec.SessionID)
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

// Archive atomically renames sessions/<name> into archive/<name>.<utc-ns>/
// and updates archived metadata, rolling back the rename if writing session.json fails.
func (s *sessionStore) Archive(name string) (SessionSpec, string, error) {
	return s.archiveSession(name, false, "")
}

// ArchiveWithID archives sessions/<name> only if its persisted SessionID matches expectedSessionID.
func (s *sessionStore) ArchiveWithID(name string, expectedSessionID string) (SessionSpec, string, error) {
	return s.archiveSession(name, true, expectedSessionID)
}

func (s *sessionStore) archiveSession(name string, checkID bool, expectedSessionID string) (SessionSpec, string, error) {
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
	if checkID && spec.SessionID != expectedSessionID {
		return SessionSpec{}, "", newCLIError(
			ExitConflict,
			ErrCodeConflict,
			fmt.Sprintf("session %q changed concurrently (session id mismatch)", name),
			errSessionConflict,
		)
	}

	now := time.Now().UTC()
	var archivedID, dstDir string
	foundFree := false
	for seq := 0; seq < 100; seq++ {
		archivedID = name + "." + now.Format(archiveTimestampFormat)
		dstDir = s.ArchiveEntryDir(archivedID)
		if _, statErr := os.Lstat(dstDir); errors.Is(statErr, os.ErrNotExist) {
			foundFree = true
			break
		}
		now = now.Add(time.Nanosecond)
	}
	if !foundFree {
		return SessionSpec{}, "", fmt.Errorf("archive session %q: could not allocate unique archive id", name)
	}

	if err := os.Rename(srcDir, dstDir); err != nil {
		return SessionSpec{}, "", fmt.Errorf("archive session %q: %w", name, err)
	}

	spec.ArchivedAt = &now
	spec.ArchivedID = archivedID
	spec.UpdatedAt = now
	if err := writeSessionSpec(dstDir, spec); err != nil {
		if rbErr := os.Rename(dstDir, srcDir); rbErr != nil {
			return SessionSpec{}, "", errors.Join(
				fmt.Errorf("write archived session spec %q: %w", archivedID, err),
				fmt.Errorf("rollback archive rename %s -> %s: %w", dstDir, srcDir, rbErr),
			)
		}
		return SessionSpec{}, "", fmt.Errorf("write archived session spec %q: %w", archivedID, err)
	}
	return spec, dstDir, nil
}

// PeekArchivedTargetName resolves and validates the destination session name
// for an archived session so callers can acquire LockSessionName before Restore.
func (s *sessionStore) PeekArchivedTargetName(archivedID string, newName string) (string, error) {
	if err := validateArchiveID(archivedID); err != nil {
		return "", err
	}
	if trimmed := strings.TrimSpace(newName); trimmed != "" {
		if err := validateSessionName(trimmed); err != nil {
			return "", err
		}
		return trimmed, nil
	}
	spec, err := readSessionSpec(s.ArchiveEntryDir(archivedID))
	if errors.Is(err, os.ErrNotExist) {
		return "", newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("archived session %q not found", archivedID), errSessionNotFound)
	}
	if err != nil {
		return "", err
	}
	if err := validateSessionName(spec.Name); err != nil {
		return "", err
	}
	return spec.Name, nil
}

// Restore atomically renames archive/<archivedID> back into sessions/<targetName>,
// minting a fresh 128-bit SessionID and unique ContainerName, and rolling back
// the rename if writing session.json fails.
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

	freshID, err := newSessionID()
	if err != nil {
		return SessionSpec{}, "", err
	}

	if err := os.Rename(srcDir, dstDir); err != nil {
		return SessionSpec{}, "", fmt.Errorf("restore archived session %q as %q: %w", archivedID, targetName, err)
	}

	spec.Name = targetName
	spec.SessionID = freshID
	spec.ContainerName = containerNameForSession(s.root, targetName, freshID)
	spec.ArchivedAt = nil
	spec.ArchivedID = ""
	spec.UpdatedAt = time.Now().UTC()
	if err := writeSessionSpec(dstDir, spec); err != nil {
		if rbErr := os.Rename(dstDir, srcDir); rbErr != nil {
			return SessionSpec{}, "", errors.Join(
				fmt.Errorf("write restored session spec %q: %w", targetName, err),
				fmt.Errorf("rollback restore rename %s -> %s: %w", dstDir, srcDir, rbErr),
			)
		}
		return SessionSpec{}, "", fmt.Errorf("write restored session spec %q: %w", targetName, err)
	}
	return spec, dstDir, nil
}

// PurgeActive permanently deletes an active session directory.
func (s *sessionStore) PurgeActive(name string) error {
	return s.purgeActiveSession(context.Background(), name, false, "")
}

// PurgeActiveWithID deletes an active session only if its persisted SessionID matches expectedSessionID.
func (s *sessionStore) PurgeActiveWithID(name string, expectedSessionID string) error {
	return s.purgeActiveSession(context.Background(), name, true, expectedSessionID)
}

// PurgeActiveWithIDContext deletes an active session while honoring ctx cancellation.
func (s *sessionStore) PurgeActiveWithIDContext(ctx context.Context, name string, expectedSessionID string) error {
	return s.purgeActiveSession(ctx, name, true, expectedSessionID)
}

func (s *sessionStore) purgeActiveSession(ctx context.Context, name string, checkID bool, expectedSessionID string) error {
	if err := validateSessionName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := s.lockStoreContext(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	srcDir := s.SessionDir(name)
	if _, err := os.Lstat(srcDir); errors.Is(err, os.ErrNotExist) {
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", name), errSessionNotFound)
	}
	if checkID {
		spec, err := readSessionSpec(srcDir)
		if errors.Is(err, os.ErrNotExist) {
			return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("session %q not found", name), errSessionNotFound)
		}
		if err != nil {
			return err
		}
		if spec.SessionID != expectedSessionID {
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("session %q changed concurrently (session id mismatch)", name),
				errSessionConflict,
			)
		}
	}
	return removeAllInRootWithRetry(s.SessionsDir(), name)
}

func parseStageSessionName(stageName string) (string, bool) {
	rest, ok := strings.CutPrefix(stageName, stageDirPrefix)
	if !ok {
		return "", false
	}
	lastDash := strings.LastIndexByte(rest, '-')
	if lastDash <= 0 {
		return "", false
	}
	sessName := rest[:lastDash]
	if validateSessionName(sessName) != nil {
		return "", false
	}
	return sessName, true
}

// ListStaleStages returns the sorted directory names of all top-level .stage-*
// directories under <state.root>.
func (s *sessionStore) ListStaleStages() ([]string, error) {
	rootFS, err := openRealDirRoot(s.root, "state root")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rootFS.Close() }()

	entries, err := readDirInRoot(rootFS)
	if err != nil {
		return nil, fmt.Errorf("read state root: %w", err)
	}
	var stages []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, stageDirPrefix) {
			continue
		}
		info, lstatErr := rootFS.Lstat(name)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		stages = append(stages, name)
	}
	sort.Strings(stages)
	return stages, nil
}

// CleanStaleStages removes orphaned .stage-* directories under <state.root>
// that are older than maxAge and whose session lock is not currently held.
func (s *sessionStore) CleanStaleStages(maxAge time.Duration) ([]string, error) {
	if maxAge < 0 {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "max-age duration must not be negative", nil)
	}
	stages, err := s.ListStaleStages()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UTC().Add(-maxAge)
	var removed []string

	for _, stageName := range stages {
		var unlockSess func()
		if sessName, ok := parseStageSessionName(stageName); ok {
			u, locked, lockErr := s.tryLockSessionName(sessName)
			if lockErr != nil {
				return removed, lockErr
			}
			if !locked {
				continue
			}
			unlockSess = u
		}

		unlockStore, storeErr := s.lockStore()
		if storeErr != nil {
			if unlockSess != nil {
				unlockSess()
			}
			return removed, storeErr
		}

		rootFS, rootErr := openRealDirRoot(s.root, "state root")
		if rootErr != nil {
			unlockStore()
			if unlockSess != nil {
				unlockSess()
			}
			return removed, rootErr
		}
		info, statErr := rootFS.Lstat(stageName)
		_ = rootFS.Close()
		shouldRemove := statErr == nil &&
			info.Mode()&os.ModeSymlink == 0 &&
			info.IsDir() &&
			(maxAge == 0 || !info.ModTime().UTC().After(cutoff))

		var rmErr error
		if shouldRemove {
			rmErr = removeAllInRootWithRetry(s.root, stageName)
		}
		unlockStore()
		if unlockSess != nil {
			unlockSess()
		}
		if rmErr != nil {
			return removed, rmErr
		}
		if shouldRemove {
			removed = append(removed, stageName)
		}
	}
	sort.Strings(removed)
	return removed, nil
}

func (s *sessionStore) lockStoreContext(ctx context.Context) (func(), error) {
	return acquireFileLockContext(ctx, filepath.Join(s.root, ".store.lock"))
}

// PurgeArchived permanently deletes an archived session directory.
func (s *sessionStore) PurgeArchived(archivedID string) error {
	return s.PurgeArchivedContext(context.Background(), archivedID)
}

// PurgeArchivedContext permanently deletes an archived session directory while
// honoring context cancellation before acquiring the lock and before deleting.
func (s *sessionStore) PurgeArchivedContext(ctx context.Context, archivedID string) error {
	if err := validateArchiveID(archivedID); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := s.lockStoreContext(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	if _, err := os.Lstat(s.ArchiveEntryDir(archivedID)); errors.Is(err, os.ErrNotExist) {
		return newCLIError(ExitNotFound, ErrCodeNotFound, fmt.Sprintf("archived session %q not found", archivedID), errSessionNotFound)
	}
	return removeAllInRootWithRetry(s.ArchiveDir(), archivedID)
}

// PurgeAllArchived permanently deletes every archived session under archive/.
// Active sessions under sessions/ are never touched.
func (s *sessionStore) PurgeAllArchived() ([]string, error) {
	return s.PurgeAllArchivedContext(context.Background())
}

// PurgeAllArchivedContext permanently deletes every archived session under
// archive/, checking context cancellation between entries.
func (s *sessionStore) PurgeAllArchivedContext(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(s.ArchiveDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read archive directory: %w", err)
	}
	var purged []string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return purged, err
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		id := entry.Name()
		if validateArchiveID(id) != nil {
			continue
		}
		if err := s.PurgeArchivedContext(ctx, id); err != nil {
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
	return s.PruneArchivedContext(context.Background(), olderThan, now)
}

// PruneArchivedContext permanently removes expired archived sessions while
// checking context cancellation before locking and between deletions.
func (s *sessionStore) PruneArchivedContext(ctx context.Context, olderThan time.Duration, now time.Time) ([]string, error) {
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
		if err := ctx.Err(); err != nil {
			return purged, err
		}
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
			if err := s.PurgeArchivedContext(ctx, id); err != nil {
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
