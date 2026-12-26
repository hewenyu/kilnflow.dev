//go:build windows

package runnerkit

import (
	"context"
	"errors"

	"golang.org/x/sys/windows"
)

const busyExecErrno = windows.ERROR_SHARING_VIOLATION

func isBusyExecErr(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func execRejected(err error) bool {
	if isBusyExecErr(err) {
		return false
	}
	for _, transient := range []error{
		windows.ERROR_NOT_ENOUGH_MEMORY,
		windows.ERROR_OUTOFMEMORY,
		windows.ERROR_COMMITMENT_LIMIT,
		windows.ERROR_TOO_MANY_OPEN_FILES,
		context.DeadlineExceeded,
		context.Canceled,
	} {
		if errors.Is(err, transient) {
			return false
		}
	}
	return true
}
