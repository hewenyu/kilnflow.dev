//go:build unix

package runnerkit

import (
	"context"
	"syscall"
	"time"
)

func LaunchService(_ context.Context, h *Home, args []string, _ time.Duration) error {
	return Launch(h.Dir, h.Prog.Name, args, syscall.Exec)
}

func defaultExec(argv0 string, argv, env []string) error {
	return syscall.Exec(argv0, argv, env)
}
