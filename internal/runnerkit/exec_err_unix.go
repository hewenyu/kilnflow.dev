//go:build unix

package runnerkit

import (
	"context"
	"errors"
	"syscall"
)

const busyExecErrno = syscall.ETXTBSY

func isBusyExecErr(err error) bool {
	return errors.Is(err, syscall.ETXTBSY)
}

func execRejected(err error) bool {
	for _, transient := range []error{
		syscall.ETXTBSY,
		syscall.ENOMEM,
		syscall.EAGAIN,
		syscall.EINTR,
		syscall.EMFILE,
		syscall.ENFILE,
		context.DeadlineExceeded,
		context.Canceled,
	} {
		if errors.Is(err, transient) {
			return false
		}
	}
	return true
}
