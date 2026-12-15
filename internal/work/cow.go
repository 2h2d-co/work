package work

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const cowCapableMarkerName = ".cow-capable"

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

	supported := cloneFileNative(srcPath, dstPath, 0o600) == nil
	writeCoWCapableMarker(cleaned, supported)
	return supported
}

func cowCapableMarkerPath(dir string) string {
	return filepath.Join(filepath.Clean(dir), cowCapableMarkerName)
}

func readCoWCapableMarker(dir string) (bool, bool) {
	data, err := os.ReadFile(cowCapableMarkerPath(dir))
	if err != nil {
		return false, false
	}
	switch strings.TrimSpace(string(data)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func writeCoWCapableMarker(dir string, capable bool) {
	val := "false\n"
	if capable {
		val = "true\n"
	}
	_ = atomicWritePrivateFile(cowCapableMarkerPath(dir), []byte(val))
}

// supportsCoWReadOnly determines copy-on-write support for dir's filesystem
// without creating or modifying any files on disk. It first consults a cached
// <dir>/.cow-capable marker written by prior mutating operations, then falls
// back to a read-only OS statfs check on the nearest existing ancestor.
func supportsCoWReadOnly(dir string) bool {
	cleaned := filepath.Clean(dir)
	if capable, ok := readCoWCapableMarker(cleaned); ok {
		return capable
	}
	probeDir := cleaned
	for {
		info, err := os.Stat(probeDir)
		if err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(probeDir)
		if parent == probeDir {
			return false
		}
		probeDir = parent
	}
	return supportsCoWStatfs(probeDir)
}

// cloneFileCoW copies a regular file using filesystem copy-on-write when
// supported, falling back transparently to a regular byte copy.
func cloneFileCoW(srcPath string, dstPath string, perm os.FileMode) error {
	cleanSrc := filepath.Clean(srcPath)
	cleanDst := filepath.Clean(dstPath)
	srcInfo, err := os.Lstat(cleanSrc)
	if err != nil {
		return err
	}
	if !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("source %s is not a regular file", cleanSrc)
	}
	if err := os.Remove(cleanDst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := cloneFileNative(cleanSrc, cleanDst, perm); err == nil {
		return nil
	} else if errors.Is(err, syscall.ELOOP) {
		return err
	} else if !isCoWUnsupportedErr(err) {
		// Retry with a standard copy if native clone failed on an edge case
		// (e.g. non-regular source or cross-filesystem rename).
		_ = os.Remove(cleanDst)
	}
	return copyFile(cleanSrc, cleanDst, perm)
}

// cloneFileBetweenRoots copies a regular file from srcRoot/srcName into
// dstRoot/dstName using FD-pinned descriptors (O_NOFOLLOW on source, atomic
// temp-file + Rename inside dstRoot), preferring native CoW cloning when
// supported.
func cloneFileBetweenRoots(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, perm os.FileMode) (err error) {
	if err := validateRootEntryName(srcName); err != nil {
		return err
	}
	if err := validateRootEntryName(dstName); err != nil {
		return err
	}
	in, err := srcRoot.OpenFile(srcName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
		return fmt.Errorf("source %q is not a regular file", srcName)
	}

	mode := perm
	if mode == 0 {
		mode = inInfo.Mode().Perm()
	}
	if mode == 0 {
		mode = 0o600
	}

	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	tmpName := "." + dstName + "." + suffix + ".tmp"
	defer func() {
		if removeErr := dstRoot.Remove(tmpName); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()

	if cloneErr := cloneOpenFileToRootNative(in, dstRoot, tmpName, mode); cloneErr != nil {
		_ = dstRoot.Remove(tmpName)
		out, openErr := dstRoot.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, mode)
		if openErr != nil {
			return openErr
		}
		if chmodErr := out.Chmod(mode); chmodErr != nil {
			return errors.Join(chmodErr, out.Close())
		}
		if _, copyErr := io.Copy(out, in); copyErr != nil {
			return errors.Join(copyErr, out.Close())
		}
		if closeErr := out.Close(); closeErr != nil {
			return closeErr
		}
	}

	if err := dstRoot.Rename(tmpName, dstName); err != nil {
		return fmt.Errorf("replace %q: %w", dstName, err)
	}
	return nil
}

func validateInternalRelativeSymlink(relDir string, target string) error {
	if target == "" || strings.ContainsRune(target, '\x00') || filepath.IsAbs(target) || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`) {
		return fmt.Errorf("symlink target %q must be a relative path", target)
	}
	baseDir := ""
	if trimmed := strings.TrimSpace(relDir); trimmed != "" && trimmed != "." {
		baseDir = path.Clean(filepath.ToSlash(trimmed))
	}
	resolved := path.Clean(path.Join(baseDir, filepath.ToSlash(target)))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("symlink target %q escapes root from %q", target, relDir)
	}
	return nil
}

// cloneTreeBetweenRoots recursively clones regular files, directories, and
// internal relative symlinks from srcRoot into dstRoot strictly through
// FD-pinned *os.Root handles without ever following symlinks during traversal.
func cloneTreeBetweenRoots(srcRoot *os.Root, dstRoot *os.Root, relDir string) error {
	entries, err := readDirInRoot(srcRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			return err
		}
		info, lstatErr := srcRoot.Lstat(name)
		if lstatErr != nil {
			return lstatErr
		}
		childRel := name
		if relDir != "" && relDir != "." {
			childRel = path.Join(relDir, name)
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, linkErr := srcRoot.Readlink(name)
			if linkErr != nil {
				return linkErr
			}
			if valErr := validateInternalRelativeSymlink(relDir, target); valErr != nil {
				return fmt.Errorf("refuse symlink %q: %w", childRel, valErr)
			}
			if symErr := dstRoot.Symlink(target, name); symErr != nil {
				return symErr
			}
		case info.IsDir():
			origMode := info.Mode().Perm()
			if origMode == 0 {
				origMode = 0o750
			}
			workMode := origMode | 0o700
			if err := dstRoot.Mkdir(name, workMode); err != nil {
				return err
			}
			srcChild, err := openRealSubdirRoot(srcRoot, name, "source subdirectory")
			if err != nil {
				return err
			}
			dstChild, err := openRealSubdirRoot(dstRoot, name, "destination subdirectory")
			if err != nil {
				_ = srcChild.Close()
				return err
			}
			walkErr := cloneTreeBetweenRoots(srcChild, dstChild, childRel)
			if walkErr == nil && origMode != workMode {
				walkErr = dstChild.Chmod(".", origMode)
			}
			_ = srcChild.Close()
			_ = dstChild.Close()
			if walkErr != nil {
				return walkErr
			}
		case info.Mode().IsRegular():
			if fileErr := cloneFileBetweenRoots(srcRoot, name, dstRoot, name, info.Mode().Perm()); fileErr != nil {
				return fileErr
			}
		}
	}
	return nil
}

// cloneTreeCoW clones an entire directory tree (preserving symlinks, regular
// files, and permissions) using native CoW when available. dstDir must not
// exist yet.
func cloneTreeCoW(srcDir string, dstDir string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	srcInfo, err := os.Lstat(cleanSrc)
	if err != nil {
		return fmt.Errorf("stat source directory %s: %w", cleanSrc, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return fmt.Errorf("source %s must be a real directory", cleanSrc)
	}
	if err := os.MkdirAll(filepath.Dir(cleanDst), 0o750); err != nil {
		return fmt.Errorf("create parent for %s: %w", cleanDst, err)
	}
	if err := cloneDirNative(cleanSrc, cleanDst); err == nil {
		return nil
	}
	_ = os.RemoveAll(cleanDst)
	return cloneTreeWalk(cleanSrc, cleanDst)
}

// cloneTreeCoWNoSymlinks clones regular files and directories from srcDir to
// dstDir using native file-level CoW when available, skipping all symlinks and
// non-regular entries. dstDir must not exist yet.
func cloneTreeCoWNoSymlinks(srcDir string, dstDir string) error {
	cleanSrc := filepath.Clean(srcDir)
	cleanDst := filepath.Clean(dstDir)
	srcInfo, err := os.Lstat(cleanSrc)
	if err != nil {
		return fmt.Errorf("stat source directory %s: %w", cleanSrc, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return fmt.Errorf("source %s must be a real directory", cleanSrc)
	}
	if err := os.MkdirAll(filepath.Dir(cleanDst), 0o750); err != nil {
		return fmt.Errorf("create parent for %s: %w", cleanDst, err)
	}
	return cloneTreeWalkWithOptions(cleanSrc, cleanDst, true)
}

type cloneFileJob struct {
	srcPath string
	dstPath string
	perm    os.FileMode
}

type dirPermFix struct {
	path string
	mode os.FileMode
}

func cloneWorkerCount(jobCount int) int {
	if jobCount <= 1 {
		return 1
	}
	workers := min(max(runtime.NumCPU(), 1), 8)
	return min(workers, jobCount)
}

func collectCloneTreeJobs(srcDir string, dstDir string, skipSymlinks bool, jobs *[]cloneFileJob, permFixes *[]dirPermFix) error {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	mode := srcInfo.Mode().Perm()
	if mode == 0 {
		mode = 0o750
	}
	mkdirMode := mode
	if mode&0o700 != 0o700 {
		mkdirMode = mode | 0o700
		*permFixes = append(*permFixes, dirPermFix{path: dstDir, mode: mode})
	}
	if err := os.MkdirAll(dstDir, mkdirMode); err != nil {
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
			if skipSymlinks {
				continue
			}
			target, linkErr := os.Readlink(srcPath)
			if linkErr != nil {
				return linkErr
			}
			if symErr := os.Symlink(target, dstPath); symErr != nil {
				return symErr
			}
		case info.IsDir():
			if dirErr := collectCloneTreeJobs(srcPath, dstPath, skipSymlinks, jobs, permFixes); dirErr != nil {
				return dirErr
			}
		case info.Mode().IsRegular():
			*jobs = append(*jobs, cloneFileJob{
				srcPath: srcPath,
				dstPath: dstPath,
				perm:    info.Mode().Perm(),
			})
		}
	}
	return nil
}

func runCloneFileJobs(jobs []cloneFileJob, cloneFn func(srcPath string, dstPath string, perm os.FileMode) error) error {
	if len(jobs) == 0 {
		return nil
	}
	workers := cloneWorkerCount(len(jobs))
	if workers == 1 {
		for _, job := range jobs {
			if err := cloneFn(job.srcPath, job.dstPath, job.perm); err != nil {
				return err
			}
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	jobCh := make(chan cloneFileJob)
	var firstErr error
	var errOnce sync.Once
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if ctx.Err() != nil {
					return
				}
				if err := cloneFn(job.srcPath, job.dstPath, job.perm); err != nil {
					recordErr(err)
					return
				}
			}
		}()
	}

sendLoop:
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			break sendLoop
		case jobCh <- job:
		}
	}
	close(jobCh)
	wg.Wait()
	return firstErr
}

func cloneTreeWalk(srcDir string, dstDir string) error {
	return cloneTreeWalkWithOptions(srcDir, dstDir, false)
}

func cloneTreeWalkWithOptions(srcDir string, dstDir string, skipSymlinks bool) error {
	var jobs []cloneFileJob
	var permFixes []dirPermFix
	if err := collectCloneTreeJobs(srcDir, dstDir, skipSymlinks, &jobs, &permFixes); err != nil {
		return err
	}
	if err := runCloneFileJobs(jobs, cloneFileCoW); err != nil {
		return err
	}
	for i := len(permFixes) - 1; i >= 0; i-- {
		if err := os.Chmod(permFixes[i].path, permFixes[i].mode); err != nil {
			return err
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

// acquireFileLockNonBlocking attempts a non-blocking exclusive advisory flock
// on lockPath. It returns (unlock, true, nil) when acquired, or (nil, false, nil)
// when another holder currently owns the lock.
func acquireFileLockNonBlocking(lockPath string) (func(), bool, error) {
	cleaned := filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(cleaned), 0o700); err != nil {
		return nil, false, fmt.Errorf("create lock directory for %s: %w", cleaned, err)
	}
	file, err := os.OpenFile(cleaned, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open lock file %s: %w", cleaned, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %s: %w", cleaned, err)
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, true, nil
}

// acquireFileLockIfParentExists acquires an exclusive advisory flock on
// lockPath without creating missing parent directories. When the parent
// directory does not exist (or is not a directory), it returns a no-op unlock.
func acquireFileLockIfParentExists(lockPath string) (func(), error) {
	cleaned := filepath.Clean(lockPath)
	file, err := os.OpenFile(cleaned, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return func() {}, nil
		}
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

// acquireFileLockNonBlockingIfParentExists attempts a non-blocking exclusive
// advisory flock on lockPath without creating missing parent directories.
// When the parent directory does not exist (or is not a directory), it returns
// a no-op unlock with acquired=true.
func acquireFileLockNonBlockingIfParentExists(lockPath string) (func(), bool, error) {
	cleaned := filepath.Clean(lockPath)
	file, err := os.OpenFile(cleaned, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return func() {}, true, nil
		}
		return nil, false, fmt.Errorf("open lock file %s: %w", cleaned, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %s: %w", cleaned, err)
	}
	return func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}, true, nil
}
