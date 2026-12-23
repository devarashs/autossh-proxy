package osutil

import (
	"errors"
	"os"
)

// ErrLocked means that another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// Lock takes an exclusive lock on the file at path, creating it if needed. The
// system releases the lock when the process ends, however it ends. With wait
// set, Lock blocks until the lock is free; otherwise it returns ErrLocked.
func Lock(path string, wait bool) (unlock func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(file, wait); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}
