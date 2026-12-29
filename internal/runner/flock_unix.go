//go:build unix

package runner

import (
	"errors"
	"os"
	"syscall"
)

func tryFlockFile(p string) (unlock func(), locked bool, err error) {
	return tryFlockOpen(p, os.O_CREATE|os.O_RDWR)
}

func tryFlockExisting(p string) (unlock func(), locked bool, err error) {
	return tryFlockOpen(p, os.O_RDWR)
}

func tryFlockOpen(p string, flag int) (unlock func(), locked bool, err error) {
	f, err := os.OpenFile(p, flag, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true, nil
}
