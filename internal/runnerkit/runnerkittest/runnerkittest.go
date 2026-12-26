// Package runnerkittest 是 Runner 测试共用的替身：自升级布局中的假程序。只在测试中使用。
package runnerkittest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	fakeMagicLen   = 18
	fakeFooterLen  = 4 + fakeMagicLen
	maxFakePayload = 4096
)

type fakeSpec struct {
	Prog    string `json:"prog"`
	Version string `json:"version"`
	Code    int    `json:"code"`
}

func fakeMagic() []byte {
	return append([]byte("KILN_FAKE_"), []byte("PROG_V1!")...)
}

var baseSelfBytes = sync.OnceValues(func() ([]byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return nil, err
	}
	return stripFakeTrailer(b), nil
})

func stripFakeTrailer(b []byte) []byte {
	if len(b) < fakeFooterLen {
		return b
	}
	footer := b[len(b)-fakeFooterLen:]
	if !bytes.Equal(footer[4:], fakeMagic()) {
		return b
	}
	n := int(binary.BigEndian.Uint32(footer[:4]))
	if n <= 0 || n > maxFakePayload || len(b) < fakeFooterLen+n {
		return b
	}
	return b[:len(b)-fakeFooterLen-n]
}

func readFakeSpec() (fakeSpec, bool) {
	exe, err := os.Executable()
	if err != nil {
		return fakeSpec{}, false
	}
	f, err := os.Open(exe)
	if err != nil {
		return fakeSpec{}, false
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || st.Size() < fakeFooterLen {
		return fakeSpec{}, false
	}
	var footer [fakeFooterLen]byte
	if _, err := f.ReadAt(footer[:], st.Size()-fakeFooterLen); err != nil {
		return fakeSpec{}, false
	}
	if !bytes.Equal(footer[4:], fakeMagic()) {
		return fakeSpec{}, false
	}
	n := int64(binary.BigEndian.Uint32(footer[:4]))
	if n <= 0 || n > maxFakePayload || st.Size() < fakeFooterLen+n {
		return fakeSpec{}, false
	}
	payload := make([]byte, n)
	if _, err := f.ReadAt(payload, st.Size()-fakeFooterLen-n); err != nil {
		return fakeSpec{}, false
	}
	var spec fakeSpec
	if err := json.Unmarshal(payload, &spec); err != nil {
		return fakeSpec{}, false
	}
	return spec, true
}

// MaybeRunFake 在 Windows 测试二进制的 TestMain 开头调用：如果当前可执行文件带有 FakeProgram 附加的尾部元数据，
// 按假程序契约执行并直接退出进程。
func MaybeRunFake() {
	spec, ok := readFakeSpec()
	if !ok {
		if runtime.GOOS == "windows" {
			if exe, err := os.Executable(); err == nil && !strings.HasSuffix(strings.ToLower(filepath.Base(exe)), ".test.exe") {
				fmt.Fprintln(os.Stderr, "invalid fake binary without trailer")
				os.Exit(99)
			}
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Printf("%s v%s\n", spec.Prog, spec.Version)
		os.Exit(0)
	}
	if mark := os.Getenv("KILN_TEST_MARK"); mark != "" {
		if mf, err := os.OpenFile(mark, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil { //nolint:gosec // G703：测试替身按环境变量记录标记文件
			fmt.Fprintf(mf, "%s %s launcher=%s\n", spec.Version, strings.Join(os.Args[1:], " "), os.Getenv("KILN_LAUNCHER"))
			_ = mf.Close()
		}
	}
	if os.Getenv("KILN_TEST_WAIT_EOF") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	os.Exit(spec.Code)
}

// FakeProgram 返回一个假的程序 prog：version 输出 "<prog> v<version>"，其他命令把版本和 KILN_LAUNCHER
// 追加到 $KILN_TEST_MARK，然后以 code 退出。
func FakeProgram(prog, version string, code int) []byte {
	if runtime.GOOS != "windows" {
		return fmt.Appendf(nil, `#!/bin/sh
if [ "$1" = version ]; then echo "%s v%s"; exit 0; fi
echo "%s $* launcher=$KILN_LAUNCHER" >> "$KILN_TEST_MARK"
exit %d
`, prog, version, version, code)
	}
	base, err := baseSelfBytes()
	if err != nil {
		panic("读取测试二进制失败：" + err.Error())
	}
	payload, err := json.Marshal(fakeSpec{Prog: prog, Version: version, Code: code})
	if err != nil {
		panic(err)
	}
	out := make([]byte, 0, len(base)+len(payload)+fakeFooterLen)
	out = append(out, base...)
	out = append(out, payload...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(payload))) //nolint:gosec // payload 长度远小于 uint32 上限
	out = append(out, fakeMagic()...)
	return out
}

// InstallLayout 在数据目录 dir 中建立程序 prog 的升级布局：启动器和 versions 中的各版本都是假程序，
// state.json 为 st。
func InstallLayout(t *testing.T, dir, prog string, st *runnerkit.BootState, versions ...string) {
	t.Helper()
	for _, v := range versions {
		if err := runnerkit.WriteFileAtomic(runnerkit.ProgramPath(dir, prog, v), FakeProgram(prog, v, 0), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := runnerkit.WriteFileAtomic(runnerkit.LauncherPath(dir, prog), FakeProgram(prog, st.Current, 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runnerkit.SaveBootState(dir, prog, st); err != nil {
		t.Fatal(err)
	}
}
