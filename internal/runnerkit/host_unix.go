//go:build !windows

package runnerkit

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

func totalMemory(ctx context.Context) (int64, bool) {
	switch runtime.GOOS {
	case "darwin":
		if n, err := strconv.ParseInt(CmdOut(ctx, "sysctl", "-n", "hw.memsize"), 10, 64); err == nil {
			return n, true
		}
	case "linux":
		return linuxMemTotal()
	}
	return 0, false
}

func linuxMemTotal() (int64, bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var kb int64
		if n, _ := fmt.Sscanf(sc.Text(), "MemTotal: %d kB", &kb); n == 1 {
			return kb << 10, true
		}
	}
	return 0, false
}

func hostFingerprint(ctx context.Context) map[string]string {
	fp := map[string]string{}
	switch runtime.GOOS {
	case "darwin":
		fp["macos"] = CmdOut(ctx, "sw_vers", "-productVersion")
		fp["macos_build"] = CmdOut(ctx, "sw_vers", "-buildVersion")
		fp["xcode"] = CmdOut(ctx, "xcode-select", "-p")
		fp["clang"] = FirstLine(CmdOut(ctx, "/usr/bin/clang", "--version"))
	case "linux":
		if b, err := os.ReadFile("/etc/os-release"); err == nil {
			for l := range strings.SplitSeq(string(b), "\n") {
				if k, v, ok := strings.Cut(l, "="); ok && (k == "ID" || k == "VERSION_ID") {
					fp[strings.ToLower(k)] = strings.Trim(v, `"`)
				}
			}
		}
		fp["glibc"] = FirstLine(CmdOut(ctx, "ldd", "--version"))
		fp["cc"] = FirstLine(CmdOut(ctx, "cc", "--version"))
	}
	return fp
}
