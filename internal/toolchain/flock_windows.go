//go:build windows

package toolchain

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

func tryFlock(f *os.File) (func(), bool, error) {
	var ol windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
	runtime.KeepAlive(f)
	if err == nil {
		return func() {
			var uol windows.Overlapped
			_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol)
			runtime.KeepAlive(f)
			_ = f.Close()
		}, true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return nil, false, nil
	}
	return nil, false, err
}
