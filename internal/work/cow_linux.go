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
	if chmodErr := out.Chmod(mode); chmodErr != nil {
		_ = out.Close()
		_ = os.Remove(filepath.Clean(dstPath))
		return chmodErr
	}
	return out.Close()
}

func cloneDirNative(_ string, _ string) error {
	return syscall.EOPNOTSUPP
}
