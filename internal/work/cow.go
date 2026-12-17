package work

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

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
// (APFS clonefile on macOS; XFS/Btrfs FICLONE on Linux).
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
// supported, falling back transparently to an O_NOFOLLOW byte copy and
// preserving mtime.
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
	if perm == 0 {
		perm = srcInfo.Mode().Perm()
	}
	if err := os.Remove(cleanDst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := cloneFileNative(cleanSrc, cleanDst, perm); err == nil {
		_ = os.Chtimes(cleanDst, srcInfo.ModTime(), srcInfo.ModTime())
		return nil
	} else if errors.Is(err, syscall.ELOOP) {
		return err
	} else if !isCoWUnsupportedErr(err) {
		_ = os.Remove(cleanDst)
	}
	if err := copyFileNoFollow(cleanSrc, cleanDst, perm); err != nil {
		return err
	}
	_ = os.Chtimes(cleanDst, srcInfo.ModTime(), srcInfo.ModTime())
	return nil
}

func copyFileNoFollow(srcPath string, dstPath string, perm os.FileMode) (err error) {
	in, err := os.OpenFile(filepath.Clean(srcPath), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source %s is not a regular file", srcPath)
	}
	mode := perm
	if mode == 0 {
		mode = info.Mode().Perm()
	}
	if mode == 0 {
		mode = 0o600
	}
	out, err := os.OpenFile(filepath.Clean(dstPath), os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if chmodErr := out.Chmod(mode); chmodErr != nil {
		return errors.Join(chmodErr, out.Close())
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		return errors.Join(copyErr, out.Close())
	}
	return out.Close()
}

func hardlinkKeyForInfo(info os.FileInfo) (string, bool) {
	if info == nil || !info.Mode().IsRegular() {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink <= 1 {
		return "", false
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), true
}

// cloneTreeCoW clones an entire directory tree (preserving symlinks, FIFOs,
// regular files, hardlinks, permissions, and mtimes) using native CoW when
// available. dstDir must not exist yet.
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
	_ = removeAllWithRetry(cleanDst)
	return cloneTreeWalk(cleanSrc, cleanDst)
}

type cloneFileJob struct {
	srcPath string
	dstPath string
	perm    os.FileMode
}

type cloneHardlinkJob struct {
	existingDst string
	dstPath     string
	srcPath     string
	perm        os.FileMode
}

type dirMetaFix struct {
	path  string
	mode  os.FileMode
	mtime time.Time
}

func cloneWorkerCount(jobCount int) int {
	if jobCount <= 1 {
		return 1
	}
	workers := min(max(runtime.NumCPU(), 1), 8)
	return min(workers, jobCount)
}

func collectCloneTreeJobs(
	srcDir string,
	dstDir string,
	jobs *[]cloneFileJob,
	hardlinks *[]cloneHardlinkJob,
	seenHardlinks map[string]string,
	metaFixes *[]dirMetaFix,
) error {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	mode := srcInfo.Mode().Perm()
	if mode == 0 {
		mode = 0o750
	}
	*metaFixes = append(*metaFixes, dirMetaFix{path: dstDir, mode: mode, mtime: srcInfo.ModTime()})
	if err := os.MkdirAll(dstDir, mode|0o700); err != nil {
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
		case info.Mode()&os.ModeNamedPipe != 0:
			fifoPerm := uint32(info.Mode().Perm() & 0o777)
			if fifoErr := unix.Mkfifo(dstPath, fifoPerm); fifoErr != nil {
				return fifoErr
			}
			_ = os.Chtimes(dstPath, info.ModTime(), info.ModTime())
		case info.IsDir():
			if dirErr := collectCloneTreeJobs(srcPath, dstPath, jobs, hardlinks, seenHardlinks, metaFixes); dirErr != nil {
				return dirErr
			}
		case info.Mode().IsRegular():
			if hlKey, isHL := hardlinkKeyForInfo(info); isHL {
				if firstDst, seen := seenHardlinks[hlKey]; seen {
					*hardlinks = append(*hardlinks, cloneHardlinkJob{
						existingDst: firstDst,
						dstPath:     dstPath,
						srcPath:     srcPath,
						perm:        info.Mode().Perm(),
					})
					continue
				}
				seenHardlinks[hlKey] = dstPath
			}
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
	var jobs []cloneFileJob
	var hardlinks []cloneHardlinkJob
	seenHardlinks := make(map[string]string)
	var metaFixes []dirMetaFix
	if err := collectCloneTreeJobs(srcDir, dstDir, &jobs, &hardlinks, seenHardlinks, &metaFixes); err != nil {
		return err
	}
	if err := runCloneFileJobs(jobs, cloneFileCoW); err != nil {
		return err
	}
	for _, hl := range hardlinks {
		if err := os.Link(hl.existingDst, hl.dstPath); err != nil {
			if cloneErr := cloneFileCoW(hl.srcPath, hl.dstPath, hl.perm); cloneErr != nil {
				return cloneErr
			}
		}
	}
	for i := len(metaFixes) - 1; i >= 0; i-- {
		_ = os.Chtimes(metaFixes[i].path, metaFixes[i].mtime, metaFixes[i].mtime)
		if err := os.Chmod(metaFixes[i].path, metaFixes[i].mode); err != nil {
			return err
		}
	}
	return nil
}

// acquireFileLock acquires an exclusive advisory flock on lockPath and returns
// an unlock function.
func acquireFileLock(lockPath string) (func(), error) {
	return acquireFileLockContext(context.Background(), lockPath)
}

// acquireFileLockContext acquires an exclusive advisory flock on lockPath while
// respecting context cancellation so blocked destructive commands abort cleanly.
func acquireFileLockContext(ctx context.Context, lockPath string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleaned := filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(cleaned), 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory for %s: %w", cleaned, err)
	}
	file, err := os.OpenFile(cleaned, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", cleaned, err)
	}
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
				_ = file.Close()
				return nil, ctxErr
			}
			return func() {
				_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
				_ = file.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", cleaned, err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
