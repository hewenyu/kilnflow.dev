//go:build windows

package runner

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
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
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol,
	)
	runtime.KeepAlive(f)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol)
		runtime.KeepAlive(f)
		_ = f.Close()
	}, true, nil
}
