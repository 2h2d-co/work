//go:build darwin

package work

import (
	"os"

	"golang.org/x/sys/unix"
)

func cloneFileNative(srcPath string, dstPath string, perm os.FileMode) error {
	if err := unix.Clonefile(srcPath, dstPath, unix.CLONE_NOFOLLOW); err != nil {
		return err
	}
	if perm != 0 {
		_ = os.Chmod(dstPath, perm)
	}
	return nil
}

func cloneDirNative(srcDir string, dstDir string) error {
	return unix.Clonefile(srcDir, dstDir, unix.CLONE_NOFOLLOW)
}
