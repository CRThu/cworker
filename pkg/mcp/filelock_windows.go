//go:build windows

package mcp

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// withFileLock 使用 Win32 LockFileEx 对 sidecar .lock 文件加跨进程排他锁
func withFileLock(path string, fn func() error) error {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open lock file failed: %w", err)
	}
	defer f.Close()

	var ol windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK,
		0,
		1,
		0,
		&ol,
	); err != nil {
		return fmt.Errorf("acquire file lock failed: %w", err)
	}
	defer func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	}()
	return fn()
}
