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

func cloneOpenFileToRootNative(src *os.File, dstRoot *os.Root, tmpName string, mode os.FileMode) error {
	dstDir, err := dstRoot.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dstDir.Close() }()

	if err := unix.Fclonefileat(int(src.Fd()), int(dstDir.Fd()), tmpName, 0); err != nil {
		return err
	}
	if mode != 0 {
		if err := dstRoot.Chmod(tmpName, mode); err != nil {
			_ = dstRoot.Remove(tmpName)
			return err
		}
	}
	return nil
}

func supportsCoWStatfs(dir string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return false
	}
	return unix.ByteSliceToString(stat.Fstypename[:]) == "apfs"
}
