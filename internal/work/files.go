package work

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func atomicWritePrivateFile(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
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

	if err := tmp.Chmod(0o600); err != nil {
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

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func ensurePrivateDir(path string, label string) error {
	info, err := os.Lstat(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("stat %s %s: %w", label, path, err)
	}
	return ensurePrivateInfo(path, label, info, true, 0o700)
}

func ensurePrivateDirIfExists(path string, label string) error {
	info, err := os.Lstat(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s %s: %w", label, path, err)
	}
	return ensurePrivateInfo(path, label, info, true, 0o700)
}

func ensurePrivateFile(path string, label string) error {
	info, err := os.Lstat(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("stat %s %s: %w", label, path, err)
	}
	return ensurePrivateInfo(path, label, info, false, 0o600)
}

func createPrivateFileIfMissing(path string, label string) error {
	cleaned := filepath.Clean(path)
	info, err := os.Lstat(cleaned)
	if err == nil {
		return ensurePrivateInfo(path, label, info, false, 0o600)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	file, err := os.OpenFile(cleaned, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		return errors.Join(err, file.Close())
	}
	return file.Close()
}

func ensurePrivateInfo(path string, label string, info os.FileInfo, wantDir bool, privateMode os.FileMode) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s %s must not be a symlink", label, path)
	}
	if wantDir {
		if !info.IsDir() {
			return fmt.Errorf("%s %s is not a directory", label, path)
		}
	} else {
		if info.IsDir() {
			return fmt.Errorf("%s %s is a directory", label, path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s %s is not a regular file", label, path)
		}
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf("%s %s is accessible by group or others; set mode %04o", label, path, privateMode)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s %s owner could not be determined", label, path)
	}
	if ownerUID, currentUID := int(stat.Uid), os.Getuid(); ownerUID != currentUID {
		return fmt.Errorf("%s %s is owned by uid %d, want uid %d", label, path, ownerUID, currentUID)
	}
	return nil
}

// removeAllWithRetry removes path and retries briefly on transient permission/busy
// errors caused by macOS Docker/VirtioFS releasing nested bind-mount points
// asynchronously after container removal.
func removeAllWithRetry(path string) error {
	backoffs := []time.Duration{
		50 * time.Millisecond,
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		600 * time.Millisecond,
		800 * time.Millisecond,
	}
	err := os.RemoveAll(path)
	for _, wait := range backoffs {
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrPermission) &&
			!errors.Is(err, syscall.EACCES) &&
			!errors.Is(err, syscall.EBUSY) &&
			!errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
		time.Sleep(wait)
		err = os.RemoveAll(path)
	}
	return err
}

func validateRealDirRoot(root string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(root))
	if cleaned == "" {
		return "", errors.New("root directory path must not be empty")
	}
	info, err := os.Lstat(cleaned)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("root directory %s must not be a symlink", root)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root path %s is not a directory", root)
	}
	return filepath.EvalSymlinks(cleaned)
}

// validateSubpathNoSymlinks checks every existing path component of relPath
// beneath root using an FD-pinned os.Root and Lstat, rejecting any symlink
// component (intermediate or leaf) and any non-directory intermediate component.
//
// When requireLeafDir is true, the final component must exist and be a real
// directory (missing paths return a wrapped os.ErrNotExist). When false, missing
// intermediate or leaf components are allowed.
func validateSubpathNoSymlinks(root string, relPath string, requireLeafDir bool) (string, error) {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("invalid relative path %q", relPath)
	}
	cleanedRel := filepath.Clean(filepath.FromSlash(trimmed))
	if cleanedRel == "" || cleanedRel == "." || filepath.IsAbs(cleanedRel) || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid relative path %q", relPath)
	}

	canonicalRoot, err := validateRealDirRoot(root)
	if err != nil {
		return "", err
	}
	rootFS, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return "", fmt.Errorf("open root %s: %w", canonicalRoot, err)
	}
	defer func() { _ = rootFS.Close() }()

	parts := strings.Split(cleanedRel, string(filepath.Separator))
	curRel := ""
	for i, part := range parts {
		if i == 0 {
			curRel = part
		} else {
			curRel = filepath.Join(curRel, part)
		}
		info, lstatErr := rootFS.Lstat(curRel)
		isLeaf := i == len(parts)-1
		if errors.Is(lstatErr, os.ErrNotExist) {
			if requireLeafDir {
				return "", fmt.Errorf("path %q under %s: %w", relPath, root, lstatErr)
			}
			break
		}
		if lstatErr != nil {
			return "", fmt.Errorf("stat %q under %s: %w", curRel, root, lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("path %q under %s traverses symlink component %q", relPath, root, part)
		}
		if !isLeaf && !info.IsDir() {
			return "", fmt.Errorf("path %q under %s has non-directory component %q", relPath, root, part)
		}
		if isLeaf && requireLeafDir && !info.IsDir() {
			return "", fmt.Errorf("path %q under %s is not a directory", relPath, root)
		}
	}
	return filepath.Join(canonicalRoot, cleanedRel), nil
}

func mkdirAllInRoot(rootDir string, relDir string, perm os.FileMode) error {
	cleanedRel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(relDir)))
	if cleanedRel == "" || cleanedRel == "." {
		return nil
	}
	canonicalRoot, err := validateRealDirRoot(rootDir)
	if err != nil {
		return err
	}
	rootFS, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return fmt.Errorf("open root %s: %w", canonicalRoot, err)
	}
	defer func() { _ = rootFS.Close() }()
	return rootFS.MkdirAll(cleanedRel, perm)
}

func removeAllInRootWithRetry(rootDir string, relPath string) error {
	cleanedRel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(relPath)))
	if cleanedRel == "" || cleanedRel == "." || filepath.IsAbs(cleanedRel) || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("invalid relative path %q for root removal", relPath)
	}
	canonicalRoot, err := validateRealDirRoot(rootDir)
	if err != nil {
		return err
	}
	rootFS, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return fmt.Errorf("open root %s: %w", canonicalRoot, err)
	}
	defer func() { _ = rootFS.Close() }()

	backoffs := []time.Duration{
		50 * time.Millisecond,
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		600 * time.Millisecond,
		800 * time.Millisecond,
	}
	err = rootFS.RemoveAll(cleanedRel)
	for _, wait := range backoffs {
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrPermission) &&
			!errors.Is(err, syscall.EACCES) &&
			!errors.Is(err, syscall.EBUSY) &&
			!errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
		time.Sleep(wait)
		err = rootFS.RemoveAll(cleanedRel)
	}
	return err
}

// resolveSessionWorktreeRel verifies that worktreePath is lexically inside
// sessionRoot and has no symlink components anywhere between sessionRoot and
// worktreePath (inclusive). Returns canonicalSessionRoot and the relative path
// ("." when worktreePath is sessionRoot itself).
func resolveSessionWorktreeRel(sessionRoot string, worktreePath string) (string, string, error) {
	canonicalRoot, err := validateRealDirRoot(sessionRoot)
	if err != nil {
		return "", "", err
	}
	cleanSession := filepath.Clean(strings.TrimSpace(sessionRoot))
	cleanWT := filepath.Clean(strings.TrimSpace(worktreePath))

	rel, relErr := filepath.Rel(cleanSession, cleanWT)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		rel, relErr = filepath.Rel(canonicalRoot, cleanWT)
	}
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("worktree path %s is outside session workspace %s", worktreePath, sessionRoot)
	}
	if rel == "." {
		return canonicalRoot, ".", nil
	}
	if _, err := validateSubpathNoSymlinks(canonicalRoot, rel, false); err != nil {
		return "", "", err
	}
	return canonicalRoot, rel, nil
}

func rejectSymlinkPathOrParent(targetPath string) error {
	cleaned := filepath.Clean(strings.TrimSpace(targetPath))
	if cleaned == "" {
		return errors.New("path must not be empty")
	}
	if parent := filepath.Dir(cleaned); parent != cleaned {
		if info, err := os.Lstat(parent); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("parent path %s must not be a symlink", parent)
		}
	}
	if info, err := os.Lstat(cleaned); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path %s must not be a symlink", cleaned)
	}
	return nil
}
