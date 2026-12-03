// Package filelock serializes file transactions across processes.
package filelock

import "os"

// Acquire holds a sidecar lock until release. The sidecar must not be removed:
// unlinking it would let another process lock a different inode at the same path.
func Acquire(path string) (release func() error, err error) {
	release, _, err = acquire(path, true)
	return release, err
}

// TryAcquire is Acquire that does not wait: held is false, with no error,
// while another holder has the lock.
func TryAcquire(path string) (release func() error, held bool, err error) {
	return acquire(path, false)
}

func acquire(path string, wait bool) (func() error, bool, error) {
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	unlock, held, err := lock(file, wait)
	if err != nil || !held {
		_ = file.Close()
		return nil, false, err
	}
	return func() error {
		unlockErr := unlock()
		closeErr := file.Close()
		if unlockErr != nil {
			return unlockErr
		}
		return closeErr
	}, true, nil
}
