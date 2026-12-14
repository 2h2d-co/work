//go:build linux

package work

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func cloneFileNative(srcPath string, dstPath string, perm os.FileMode) (err error) {
	in, err := os.OpenFile(filepath.Clean(srcPath), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	mode := perm
	if mode == 0 {
		mode = 0o600
	}
	out, err := os.OpenFile(filepath.Clean(dstPath), os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if cloneErr := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); cloneErr != nil {
		_ = out.Close()
		_ = os.Remove(filepath.Clean(dstPath))
		return cloneErr
	}
	return out.Close()
}

func cloneDirNative(_ string, _ string) error {
	// Linux FICLONE operates on regular files; fall back to recursive directory walk + FICLONE.
	return syscall.EOPNOTSUPP
}

func cloneOpenFileToRootNative(src *os.File, dstRoot *os.Root, tmpName string, mode os.FileMode) error {
	out, err := dstRoot.OpenFile(tmpName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if cloneErr := unix.IoctlFileClone(int(out.Fd()), int(src.Fd())); cloneErr != nil {
		_ = out.Close()
		_ = dstRoot.Remove(tmpName)
		return cloneErr
	}
	if chmodErr := out.Chmod(mode); chmodErr != nil {
		_ = out.Close()
		_ = dstRoot.Remove(tmpName)
		return chmodErr
	}
	return out.Close()
}

const (
	linuxXFSSuperMagic   int64 = 0x58465342
	linuxBtrfsSuperMagic int64 = 0x9123683e
)

func supportsCoWStatfs(dir string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return false
	}
	return stat.Type == linuxXFSSuperMagic || stat.Type == linuxBtrfsSuperMagic
}
