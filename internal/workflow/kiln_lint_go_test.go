package workflow

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 跨平台文件清单生成或比对失败时，不能把未检查的包当成没有差异。
func TestKilnLintPlatformFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("lint-go.sh 依赖 Unix shell 环境")
	}
	const goStub = `#!/bin/sh
case "$1 $2" in
  "tool -n") echo echo ;;
  "env GOOS") echo linux ;;
  "env GOARCH") echo amd64 ;;
  "list -f")
    if [ "$GOOS" = darwin ] && [ "$FAIL" = list ]; then echo list-failed >&2; exit 1; fi
    echo "$MOD/extra [file_$GOOS.go] [] [] []" ;;
  *) exit 2 ;;
esac
`
	for _, jobs := range []string{"1", "2"} {
		for _, fail := range []string{"none", "list", "comm"} {
			t.Run("jobs="+jobs+"/"+fail, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "go"), []byte(goStub), 0o700); err != nil {
					t.Fatal(err)
				}
				if fail == "comm" {
					if err := os.WriteFile(filepath.Join(dir, "comm"), []byte("#!/bin/sh\necho comm-failed >&2\nexit 1\n"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.CommandContext(t.Context(), "bash", "../../.kiln/scripts/lint-go.sh")
				cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"),
					"MOD=example.com/repo", "TARGETS=linux/amd64 darwin/arm64", "LINT_JOBS="+jobs, "FAIL="+fail)
				out, err := cmd.CombinedOutput()
				if fail == "none" {
					if err != nil || !strings.Contains(string(out), " ./extra") {
						t.Fatalf("应全量检查平台差异包：%v\n%s", err, out)
					}
				} else if err == nil || !strings.Contains(string(out), fail+"-failed") {
					t.Fatalf("应报告 %s 失败：%v\n%s", fail, err, out)
				}
			})
		}
	}
}
