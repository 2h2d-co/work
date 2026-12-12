package work

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func isCoWUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES)
}

// supportsCoW probes whether dir's filesystem supports copy-on-write cloning
// (APFS clonefile on macOS; XFS/Btrfs/ZFS FICLONE on Linux).
func supportsCoW(dir string) bool {
	cleaned := filepath.Clean(dir)
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return false
	}
	src, err := os.CreateTemp(cleaned, ".work-cow-probe-src-*")
	if err != nil {
		return false
	}
	srcPath := src.Name()
	defer func() { _ = os.Remove(srcPath) }()

	if _, err := src.WriteString("cow-probe"); err != nil {
		_ = src.Close()
		return false
	}
	if err := src.Close(); err != nil {
		return false
	}

	dstPath := srcPath + ".dst"
	defer func() { _ = os.Remove(dstPath) }()

	return cloneFileNative(srcPath, dstPath, 0o600) == nil
}

// cloneFileCoW copies a regular file using filesystem copy-on-write when
// supported, falling back transparently to a regular byte copy.
func cloneFileCoW(srcPath string, dstPath string, perm os.FileMode) error {
	cleanSrc := filepath.Clean(srcPath)
	cleanDst := filepath.Clean(dstPath)
	if err := os.Remove(cleanDst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := cloneFileNative(cleanSrc, cleanDst, perm); err == nil {
		return nil
	} else if !isCoWUnsupportedErr(err) {
		// Retry with a standard copy if native clone failed on an edge case
		// (e.g. non-regular source or cross-filesystem rename).
		_ = os.Remove(cleanDst)
	}
	return copyFile(cleanSrc, cleanDst, perm)
}

// cloneTreeCoW clones an entire directory tree (preserving symlinks, regular
// files, and permissions) using native CoW when available. dstDir must not
// exist yet.
func cloneTreeCoW(srcDir string, dstDir string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	if err := os.MkdirAll(filepath.Dir(cleanDst), 0o750); err != nil {
		return fmt.Errorf("create parent for %s: %w", cleanDst, err)
	}
	if err := cloneDirNative(cleanSrc, cleanDst); err == nil {
		return nil
	}
	_ = os.RemoveAll(cleanDst)
	return cloneTreeWalk(cleanSrc, cleanDst)
}

func cloneTreeWalk(srcDir string, dstDir string) error {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	mode := srcInfo.Mode().Perm()
	if mode == 0 {
		mode = 0o750
	}
	if err := os.MkdirAll(dstDir, mode); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		info, lstatErr := os.Lstat(srcPath)
		if lstatErr != nil {
			return lstatErr
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, linkErr := os.Readlink(srcPath)
			if linkErr != nil {
				return linkErr
			}
			if symErr := os.Symlink(target, dstPath); symErr != nil {
				return symErr
			}
		case info.IsDir():
			if dirErr := cloneTreeWalk(srcPath, dstPath); dirErr != nil {
				return dirErr
			}
		case info.Mode().IsRegular():
			if fileErr := cloneFileCoW(srcPath, dstPath, info.Mode().Perm()); fileErr != nil {
				return fileErr
			}
		}
	}
	return nil
}

// acquireFileLock acquires an exclusive advisory flock on lockPath and returns
// an unlock function.
func acquireFileLock(lockPath string) (func(), error) {
	cleaned := filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(cleaned), 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory for %s: %w", cleaned, err)
	}
	file, err := os.OpenFile(cleaned, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", cleaned, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock %s: %w", cleaned, err)
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, nil
}
