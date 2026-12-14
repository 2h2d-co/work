package work

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	sessionManifestSchemaVersion = 1
	sessionManifestDirName       = "manifest"
	sessionManifestFileName      = "session.json"
	containerManifestMountDir    = "/run/work"
)

type sessionManifestRepo struct {
	Name          string `json:"name"`
	ContainerPath string `json:"container_path"`
	Branch        string `json:"branch"`
	BaseCommit    string `json:"base_commit"`
}

type sessionManifest struct {
	SchemaVersion       int                   `json:"schema_version"`
	SessionID           string                `json:"session_id"`
	Name                string                `json:"name"`
	WorkspaceMode       string                `json:"workspace_mode"`
	IsolationMode       string                `json:"isolation_mode"`
	Profile             string                `json:"profile,omitempty"`
	Offline             bool                  `json:"offline"`
	CanonicalPath       string                `json:"canonical_path"`
	ContainerHome       string                `json:"container_home"`
	Branch              string                `json:"branch"`
	BaseCommit          string                `json:"base_commit"`
	Owner               string                `json:"owner"`
	Labels              map[string]string     `json:"labels"`
	AttachedRepos       []sessionManifestRepo `json:"attached_repos"`
	AvailableRepos      []string              `json:"available_repos"`
	ControlAttachHelper string                `json:"control_attach_helper,omitempty"`
	UpdatedAt           string                `json:"updated_at"`
}

func sessionManifestDir(stateRoot string, session sessionRecord) string {
	return filepath.Join(sessionDirForRecord(stateRoot, session), sessionManifestDirName)
}

func sessionManifestFilePath(stateRoot string, session sessionRecord) string {
	return filepath.Join(sessionManifestDir(stateRoot, session), sessionManifestFileName)
}

func effectiveSessionOffline(cfg *Config, session sessionRecord) bool {
	if session.Offline {
		return true
	}
	if strings.TrimSpace(session.Profile) == "" {
		return false
	}
	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return false
	}
	return profile.Network == networkNone
}

func buildSessionManifest(cfg *Config, session sessionRecord) sessionManifest {
	containerHome := strings.TrimSpace(session.ContainerHome)
	if containerHome == "" {
		containerHome = defaultContainerHome
	}

	labels := map[string]string{}
	if len(session.Labels) > 0 {
		labels = maps.Clone(session.Labels)
	}

	attached := make([]sessionManifestRepo, 0, len(session.AttachedRepos))
	attachedSet := make(map[string]struct{}, len(session.AttachedRepos))
	for _, repo := range session.AttachedRepos {
		attachedSet[repo.Name] = struct{}{}
		attached = append(attached, sessionManifestRepo{
			Name:          repo.Name,
			ContainerPath: containerRepoWorkdir(session, repo),
			Branch:        repo.Branch,
			BaseCommit:    repo.BaseCommit,
		})
	}

	available := []string{}
	if session.WorkspaceMode == workspaceModeWorkspace && strings.TrimSpace(session.SourcePath) != "" {
		if discovered, err := discoverChildGitRepos(session.SourcePath); err == nil {
			for _, relRepo := range discovered {
				if _, isAttached := attachedSet[relRepo]; isAttached {
					continue
				}
				available = append(available, relRepo)
			}
			sort.Strings(available)
		}
	}

	updatedAt := session.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}

	var controlHelper string
	if sessionControlEnabled(cfg, session) {
		controlHelper = containerControlAttachHelperPath
	}

	return sessionManifest{
		SchemaVersion:       sessionManifestSchemaVersion,
		SessionID:           session.ID,
		Name:                session.Name,
		WorkspaceMode:       session.WorkspaceMode,
		IsolationMode:       effectiveSessionIsolationMode(session),
		Profile:             strings.TrimSpace(session.Profile),
		Offline:             effectiveSessionOffline(cfg, session),
		CanonicalPath:       session.ContainerProjectPath,
		ContainerHome:       containerHome,
		Branch:              session.Branch,
		BaseCommit:          session.BaseCommit,
		Owner:               session.Owner,
		Labels:              labels,
		AttachedRepos:       attached,
		AvailableRepos:      available,
		ControlAttachHelper: controlHelper,
		UpdatedAt:           updatedAt.UTC().Format(time.RFC3339),
	}
}

// writeSessionManifest atomically writes <sessionDir>/manifest/session.json with
// container-readable permissions (0644) inside a host-private session directory
// so non-root users inside the container can read /run/work/session.json through
// a read-only directory bind mount even across atomic updates on `work attach`.
func writeSessionManifest(stateRoot string, cfg *Config, session sessionRecord) (string, error) {
	if strings.TrimSpace(stateRoot) == "" {
		return "", errors.New("state root is required to write session manifest")
	}
	if strings.TrimSpace(session.ProjectKey) == "" || strings.TrimSpace(session.ID) == "" {
		return "", errors.New("session project key and id are required to write session manifest")
	}

	dir := sessionManifestDir(stateRoot, session)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create session manifest directory %s: %w", dir, err)
	}
	// Make the mounted manifest directory traversable by UID 1000 inside the
	// container; host isolation is enforced by the 0700 parent session directory.
	dirMode := os.FileMode(0o755)
	if err := os.Chmod(dir, dirMode); err != nil {
		return "", fmt.Errorf("set permissions on session manifest directory %s: %w", dir, err)
	}
	if canonical, err := evalSymlinksOrAbs(dir); err == nil {
		dir = canonical
	}

	manifest := buildSessionManifest(cfg, session)
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode session manifest: %w", err)
	}
	data = append(data, '\n')

	manifestPath := filepath.Join(dir, sessionManifestFileName)
	fileMode := os.FileMode(0o644)
	if err := atomicWriteFileWithMode(manifestPath, data, fileMode); err != nil {
		return "", fmt.Errorf("write session manifest %s: %w", manifestPath, err)
	}
	if err := writeControlAttachHelper(dir, sessionControlEnabled(cfg, session)); err != nil {
		return "", err
	}
	return dir, nil
}

func atomicWriteFileWithMode(path string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if removeErr := os.Remove(tmpPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
