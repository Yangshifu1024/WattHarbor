//go:build unix

package dc589

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func acquireFileLock(f *os.File) error {
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("无法锁定模拟器状态，可能已有其他模拟器在使用: %w", err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
