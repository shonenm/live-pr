//go:build windows

package filelock

import (
	"os"

	"golang.org/x/sys/windows"
)

func lock(file *os.File, wait bool) (func() error, bool, error) {
	var overlapped windows.Overlapped
	handle := windows.Handle(file.Fd())
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if !wait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	if err := windows.LockFileEx(handle, flags, 0, 1, 0, &overlapped); err != nil {
		if !wait && err == windows.ERROR_LOCK_VIOLATION {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() error { return windows.UnlockFileEx(handle, 0, 1, 0, &overlapped) }, true, nil
}
