package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const readOnlyOverlayInodesFileName = "ro-overlay-inodes.json"

type readOnlyOverlayInodeRecord struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Dev    string `json:"dev"`
	Ino    uint64 `json:"ino"`
}

func fileDevIno(info os.FileInfo) (string, uint64, bool) {
	if info == nil {
		return "", 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return "", 0, false
	}
	return fmt.Sprintf("%d", stat.Dev), stat.Ino, true
}

func collectReadOnlyOverlayInodes(mounts []mountSpec) []readOnlyOverlayInodeRecord {
	var records []readOnlyOverlayInodeRecord
	seen := make(map[string]struct{})
	for _, m := range mounts {
		if !m.ReadOnly {
			continue
		}
		src := filepath.Clean(strings.TrimSpace(m.Source))
		if src == "" || src == "." {
			continue
		}
		info, err := os.Stat(src)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		dev, ino, ok := fileDevIno(info)
		if !ok {
			continue
		}
		key := src + "\x00" + m.Target
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		records = append(records, readOnlyOverlayInodeRecord{
			Source: src,
			Target: m.Target,
			Dev:    dev,
			Ino:    ino,
		})
	}
	return records
}

func saveReadOnlyOverlayInodes(sessionDir string, records []readOnlyOverlayInodeRecord) error {
	cleanDir := filepath.Clean(strings.TrimSpace(sessionDir))
	if cleanDir == "" || cleanDir == "." {
		return nil
	}
	info, err := os.Stat(cleanDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	if records == nil {
		records = []readOnlyOverlayInodeRecord{}
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("encode read-only overlay inodes: %w", err)
	}
	data = append(data, '\n')
	return atomicWritePrivateFile(filepath.Join(cleanDir, readOnlyOverlayInodesFileName), data)
}

func detectDetachedReadOnlyOverlays(sessionDir string) ([]string, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(sessionDir))
	if cleanDir == "" || cleanDir == "." {
		return nil, nil
	}
	metaPath := filepath.Clean(filepath.Join(cleanDir, readOnlyOverlayInodesFileName))
	data, err := os.ReadFile(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", metaPath, err)
	}
	var records []readOnlyOverlayInodeRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("parse %s: %w", metaPath, err)
	}
	var detached []string
	seen := make(map[string]struct{})
	for _, rec := range records {
		src := filepath.Clean(strings.TrimSpace(rec.Source))
		if src == "" || src == "." {
			continue
		}
		info, statErr := os.Stat(src)
		changed := statErr != nil || !info.Mode().IsRegular()
		if !changed {
			dev, ino, ok := fileDevIno(info)
			if !ok || dev != rec.Dev || ino != rec.Ino {
				changed = true
			}
		}
		if changed {
			if _, dup := seen[src]; !dup {
				seen[src] = struct{}{}
				detached = append(detached, src)
			}
		}
	}
	return detached, nil
}

func startSessionContainer(ctx context.Context, rt containerRuntime, stateRoot string, session sessionRecord, spec containerStartSpec) error {
	records := collectReadOnlyOverlayInodes(spec.Mounts)
	if err := rt.StartContainer(ctx, spec); err != nil {
		return err
	}
	if strings.TrimSpace(stateRoot) != "" && strings.TrimSpace(session.ProjectKey) != "" && strings.TrimSpace(session.ID) != "" {
		if err := saveReadOnlyOverlayInodes(sessionDirForRecord(stateRoot, session), records); err != nil {
			return fmt.Errorf("save read-only overlay inodes: %w", err)
		}
	}
	return nil
}

func gitDirHasWorktreeConfigEnabled(ctx context.Context, gitDir string) bool {
	configPath := filepath.Clean(filepath.Join(gitDir, "config"))
	info, err := os.Lstat(configPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err = runProcess(ctx, "git", gitArgsNoHooks("config", "--file", configPath, "--includes", "--type=bool", "--get", "extensions.worktreeConfig"), processOptions{
		Dir:    gitDir,
		Env:    safeGitEnv(),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(stdout.String()), "true")
}

func createEmptyRegularFileIfNotExist(filePath string) error {
	clean := filepath.Clean(filePath)
	if _, err := os.Lstat(clean); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	return f.Close()
}
