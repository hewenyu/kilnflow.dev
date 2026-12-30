//go:build !linux && !windows

package runner

import (
	"context"
	"fmt"
	"runtime"
)

func preparePlatformCacheDisk(_ context.Context, opts CacheDiskOptions) string {
	fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk auto-setup is not supported on %s, falling back to boot disk\n", runtime.GOOS)
	return ""
}
