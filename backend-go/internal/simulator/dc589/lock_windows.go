//go:build windows

package dc589

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func acquireFileLock(f *os.File) error {
	var ol windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
	if err != nil {
		return fmt.Errorf("无法锁定模拟器状态，可能已有其他模拟器在使用: %w", err)
	}
	return nil
}

func syncDir(string) error {
	return nil
}
