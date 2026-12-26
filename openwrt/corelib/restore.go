// SPDX-License-Identifier: AGPL-3.0-only
package routercore

import (
	"errors"
	"os"
	"syscall"
)

// The daemon and LuCI helpers share the private config directory. An advisory
// lock on its descriptor needs no marker writes and vanishes on process exit.
func RestoreLock(directory string, exclusive bool) (*os.File, error) {
	fd, err := syscall.Open(directory, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), directory)
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(fd, mode|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func Restoring(directory string) bool {
	lock, err := RestoreLock(directory, false)
	if err == nil {
		lock.Close()
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}
