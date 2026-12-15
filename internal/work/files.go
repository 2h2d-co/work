package work

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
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

// makeDirsWritable walks path without following symlinks and ensures every
// directory has owner rwx (0700) bits so read-only trees (such as Go module
// caches with 0555 directories) can be removed cleanly.
func makeDirsWritable(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(path, info.Mode().Perm()|0o700)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeDirsWritable(filepath.Join(path, entry.Name()))
	}
}

func makeDirsWritableInRoot(rootFS *os.Root, relPath string) {
	info, err := rootFS.Lstat(relPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = rootFS.Chmod(relPath, info.Mode().Perm()|0o700)
	}
	subRoot, err := rootFS.OpenRoot(relPath)
	if err != nil {
		return
	}
	defer func() { _ = subRoot.Close() }()
	makeOpenRootDirsWritable(subRoot)
}

func makeOpenRootDirsWritable(dirRoot *os.Root) {
	entries, err := readDirInRoot(dirRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		info, lstatErr := dirRoot.Lstat(name)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o700 != 0o700 {
			_ = dirRoot.Chmod(name, info.Mode().Perm()|0o700)
		}
		child, openErr := dirRoot.OpenRoot(name)
		if openErr != nil {
			continue
		}
		makeOpenRootDirsWritable(child)
		_ = child.Close()
	}
}

// removeAllWithRetry removes path and retries briefly on transient permission/busy
// errors caused by macOS Docker/VirtioFS releasing nested bind-mount points
// asynchronously after container removal, making read-only subdirectories
// user-writable when permission errors occur.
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
	if err != nil && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES)) {
		makeDirsWritable(path)
		err = os.RemoveAll(path)
	}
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
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) {
			makeDirsWritable(path)
		}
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
	if err != nil && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES)) {
		makeDirsWritableInRoot(rootFS, cleanedRel)
		err = rootFS.RemoveAll(cleanedRel)
	}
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
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) {
			makeDirsWritableInRoot(rootFS, cleanedRel)
		}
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

func randomTempSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate temp suffix: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func validateRootEntryName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`+"\x00") {
		return fmt.Errorf("invalid root entry name %q", name)
	}
	return nil
}

func openRealDirRoot(dir string, label string) (*os.Root, error) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return nil, fmt.Errorf("%s path is required", label)
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, fmt.Errorf("stat %s %s: %w", label, clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%s %s must be a real directory", label, clean)
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		return nil, fmt.Errorf("open %s root %s: %w", label, clean, err)
	}
	return root, nil
}

func openRealSubdirRoot(parent *os.Root, name string, label string) (*os.Root, error) {
	if err := validateRootEntryName(name); err != nil {
		return nil, err
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("stat %s %q: %w", label, name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%s %q must be a real directory", label, name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("open %s %q: %w", label, name, err)
	}
	return sub, nil
}

// ensureDirInRoot creates (if missing) and opens a nested subdirectory under root
// with mode 0700, verifying every component is a real directory and never
// following a symlink. The caller must close the returned *os.Root.
func ensureDirInRoot(root *os.Root, relDir string) (*os.Root, error) {
	return ensureDirInRootMode(root, relDir, 0o700)
}

// ensureDirInRootMode creates (if missing) and opens a nested subdirectory under
// root with perm, verifying every component is a real directory and never
// following a symlink. The caller must close the returned *os.Root.
func ensureDirInRootMode(root *os.Root, relDir string, perm os.FileMode) (*os.Root, error) {
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(relDir)))
	if cleaned == "" || cleaned == "." {
		return root.OpenRoot(".")
	}
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid relative directory %q", relDir)
	}
	if perm == 0 {
		perm = 0o700
	}

	cur := root
	ownsCur := false
	closeCur := func() {
		if ownsCur && cur != nil {
			_ = cur.Close()
		}
	}
	for _, comp := range strings.Split(cleaned, "/") {
		if err := validateRootEntryName(comp); err != nil {
			closeCur()
			return nil, err
		}
		info, err := cur.Lstat(comp)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if mkErr := cur.Mkdir(comp, perm); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				closeCur()
				return nil, fmt.Errorf("create directory %q: %w", comp, mkErr)
			}
		case err != nil:
			closeCur()
			return nil, fmt.Errorf("stat directory %q: %w", comp, err)
		case info.Mode()&os.ModeSymlink != 0 || !info.IsDir():
			closeCur()
			return nil, fmt.Errorf("directory component %q must be a real directory, not a symlink", comp)
		}
		next, err := cur.OpenRoot(comp)
		closeCur()
		if err != nil {
			return nil, fmt.Errorf("open directory %q: %w", comp, err)
		}
		cur = next
		ownsCur = true
	}
	return cur, nil
}

// openRealSubpathRoot opens an existing nested subdirectory under root
// component-by-component, rejecting any symlink or non-directory component.
// The caller must close the returned *os.Root.
func openRealSubpathRoot(root *os.Root, relDir string, label string) (*os.Root, error) {
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(relDir)))
	if cleaned == "" || cleaned == "." {
		return root.OpenRoot(".")
	}
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid %s relative path %q", label, relDir)
	}

	cur := root
	ownsCur := false
	closeCur := func() {
		if ownsCur && cur != nil {
			_ = cur.Close()
		}
	}
	for _, comp := range strings.Split(cleaned, "/") {
		next, err := openRealSubdirRoot(cur, comp, label)
		closeCur()
		if err != nil {
			return nil, err
		}
		cur = next
		ownsCur = true
	}
	return cur, nil
}

// openSubpathRegularFileInRoot walks parent components under root without
// following any symlink, opens the final component with O_NOFOLLOW|O_NONBLOCK,
// and verifies via fstat that the opened descriptor is a regular file.
func openSubpathRegularFileInRoot(root *os.Root, relPath string, label string) (*os.File, os.FileInfo, error) {
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(relPath)))
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, nil, fmt.Errorf("invalid %s relative path %q", label, relPath)
	}
	parentRel := path.Dir(cleaned)
	leaf := path.Base(cleaned)
	if err := validateRootEntryName(leaf); err != nil {
		return nil, nil, err
	}

	parentRoot := root
	if parentRel != "." {
		sub, err := openRealSubpathRoot(root, parentRel, label)
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = sub.Close() }()
		parentRoot = sub
	}

	f, err := parentRoot.OpenFile(leaf, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s %q is not a regular file", label, relPath)
	}
	return f, info, nil
}

func sha256RegularFileInRoot(root *os.Root, name string) (string, error) {
	if err := validateRootEntryName(name); err != nil {
		return "", err
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", name)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readDirInRoot(root *os.Root) ([]os.DirEntry, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.ReadDir(-1)
}

func readRegularFileInRoot(root *os.Root, name string) ([]byte, error) {
	if err := validateRootEntryName(name); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", name)
	}
	return io.ReadAll(f)
}

func atomicWriteFileInRoot(root *os.Root, name string, data []byte, mode os.FileMode) (err error) {
	if err := validateRootEntryName(name); err != nil {
		return err
	}
	if info, lstatErr := root.Lstat(name); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination %q must not be a symlink", name)
		}
		if info.IsDir() {
			return fmt.Errorf("destination %q is a directory", name)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}

	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o600
	}
	tmpName := "." + name + "." + suffix + ".tmp"
	tmp, err := root.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return fmt.Errorf("create temp file %q: %w", tmpName, err)
	}
	defer func() {
		if removeErr := root.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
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
	if err := root.Rename(tmpName, name); err != nil {
		return fmt.Errorf("replace %q: %w", name, err)
	}
	return nil
}

func atomicWritePrivateFileInRoot(root *os.Root, name string, data []byte) error {
	return atomicWriteFileInRoot(root, name, data, 0o600)
}

func copyFileToRoot(srcPath string, dstRoot *os.Root, dstName string, perm os.FileMode) (err error) {
	if err := validateRootEntryName(dstName); err != nil {
		return err
	}
	if info, lstatErr := dstRoot.Lstat(dstName); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination %q must not be a symlink", dstName)
		}
		if info.IsDir() {
			return fmt.Errorf("destination %q is a directory", dstName)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return lstatErr
	}

	in, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	inInfo, err := in.Stat()
	if err != nil {
		return err
	}
	if !inInfo.Mode().IsRegular() {
		return fmt.Errorf("source %s is not a regular file", srcPath)
	}

	mode := perm
	if mode == 0 {
		mode = 0o600
	}
	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	tmpName := "." + dstName + "." + suffix + ".tmp"
	out, err := dstRoot.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := dstRoot.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()

	if err := out.Chmod(mode); err != nil {
		return errors.Join(err, out.Close())
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		return errors.Join(copyErr, out.Close())
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := dstRoot.Rename(tmpName, dstName); err != nil {
		return fmt.Errorf("replace %q: %w", dstName, err)
	}
	return nil
}
