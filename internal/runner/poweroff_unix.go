//go:build unix

package runner

import (
	"context"
	"os/exec"
)

func poweroffSystem() error {
	ctx, cancel := context.WithTimeout(context.Background(), poweroffCommandTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "shutdown", "-h", "now").Run()
}
