//go:build !darwin && !linux

package work

import (
	"os"
	"syscall"
)

func cloneFileNative(_ string, _ string, _ os.FileMode) error {
	return syscall.EOPNOTSUPP
}

func cloneDirNative(_ string, _ string) error {
	return syscall.EOPNOTSUPP
}

func cloneOpenFileToRootNative(_ *os.File, _ *os.Root, _ string, _ os.FileMode) error {
	return syscall.EOPNOTSUPP
}

func supportsCoWStatfs(_ string) bool {
	return false
}
