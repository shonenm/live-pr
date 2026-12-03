//go:build !windows

package filelock

import (
	"os"
	"syscall"
)

func lock(file *os.File, wait bool) (func() error, bool, error) {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(file.Fd()), how)
		if err == syscall.EINTR {
			continue
		}
		if !wait && err == syscall.EWOULDBLOCK {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		break
	}
	return func() error { return syscall.Flock(int(file.Fd()), syscall.LOCK_UN) }, true, nil
}
