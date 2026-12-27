package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

func TestVCVarsArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		hostArch string
		spec     *runnerv1.MSVC
		want     []string
		wantErr  bool
	}{
		{
			name:     "amd64 原生 x64",
			hostArch: "amd64",
			spec:     &runnerv1.MSVC{Arch: "x64"},
			want:     []string{"x64"},
		},
		{
			name:     "amd64 交叉编译 arm64 带参数",
			hostArch: "amd64",
			spec:     &runnerv1.MSVC{Arch: "arm64", Sdk: "10.0.22621.0", Toolset: "14.42", Spectre: true},
			want:     []string{"amd64_arm64", "10.0.22621.0", "-vcvars_ver=14.42", "-vcvars_spectre_libs=spectre"},
		},
		{
			name:     "arm64 交叉编译 x64",
			hostArch: "arm64",
			spec:     &runnerv1.MSVC{Arch: "x64"},
			want:     []string{"arm64_amd64"},
		},
		{
			name:     "非法 SDK 参数拒绝",
			hostArch: "amd64",
			spec:     &runnerv1.MSVC{Arch: "x64", Sdk: "10.0 & echo bad"},
			wantErr:  true,
		},
		{
			name:     "非法 Toolset 参数拒绝",
			hostArch: "amd64",
			spec:     &runnerv1.MSVC{Arch: "x64", Toolset: "14.42&bad"},
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := vcvarsArgs(tc.hostArch, tc.spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("vcvarsArgs = (%v, %v)，wantErr=%v", got, err, tc.wantErr)
			}
			if !tc.wantErr && !slices.Equal(got, tc.want) {
				t.Errorf("vcvarsArgs = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestWindowsMSVCFindAndCaptureEnvPrecedence(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vsRoot := filepath.Join(root, "VS2022")
	vcvars := filepath.Join(vsRoot, "VC", "Auxiliary", "Build", "vcvarsall.bat")
	mustWrite(t, vcvars, "@echo off\r\n")
	vswhere := filepath.Join(root, "Installer", "vswhere.exe")
	mustWrite(t, vswhere, "fake")

	var ranScript string
	loc := msvcLocator{
		goos:        "windows",
		goarch:      "amd64",
		vswherePath: vswhere,
		fileExists:  msvcRegularFile,
		runCmd: func(_ context.Context, dir, name string, args, _ []string) ([]byte, error) {
			if name == vswhere {
				return []byte(vsRoot + "\r\n"), nil
			}
			scriptFile := filepath.Join(dir, "kiln-msvc-init.cmd")
			b, err := os.ReadFile(scriptFile)
			if err != nil {
				return nil, err
			}
			ranScript = string(b)
			out := strings.Join([]string{
				"**********************************************************************",
				"** Visual Studio 2022 Developer Command Prompt v17.12",
				msvcEnvMarker,
				"=C:=C:\\temp",
				"PATH=C:\\VS\\VC\\Tools\\MSVC\\bin\\Hostx64\\x64;C:\\VS\\Common7\\IDE\\CommonExtensions\\Microsoft\\CMake\\CMake\\bin;C:\\Windows\\System32",
				"INCLUDE=C:\\VS\\VC\\include;C:\\WinSDK\\Include",
				"LIB=C:\\VS\\VC\\lib\\x64;C:\\WinSDK\\Lib",
				"HOME=C:\\should-not-overwrite",
				"KILN_WORKSPACE=C:\\should-not-overwrite",
			}, "\r\n")
			return []byte(out), nil
		},
	}

	gotPath, err := findVCVarsAll(context.Background(), loc)
	if err != nil || gotPath != vcvars {
		t.Fatalf("findVCVarsAll = (%q, %v)，期望 %q", gotPath, err, vcvars)
	}

	baseEnv := map[string]string{
		"HOME":           `C:\work\home`,
		"KILN_WORKSPACE": `C:\work\ws`,
		"PATH":           `C:\Windows\System32`,
		"COMSPEC":        `C:\Windows\System32\cmd.exe`,
	}
	captured, err := captureMSVCEnv(context.Background(), loc, t.TempDir(), baseEnv, &runnerv1.MSVC{
		Arch:    "arm64",
		Sdk:     "10.0.22621.0",
		Toolset: "14.42",
		Spectre: true,
	})
	if err != nil {
		t.Fatalf("captureMSVCEnv = %v", err)
	}
	if !strings.Contains(ranScript, "amd64_arm64 10.0.22621.0 -vcvars_ver=14.42 -vcvars_spectre_libs=spectre") {
		t.Errorf("临时批处理参数异常：%q", ranScript)
	}

	mergeMSVCEnv(baseEnv, captured)
	// Kiln 隔离变量不被 vcvarsall 覆盖
	if baseEnv["HOME"] != `C:\work\home` || baseEnv["KILN_WORKSPACE"] != `C:\work\ws` {
		t.Errorf("Kiln 隔离变量被篡改：%+v", baseEnv)
	}
	if baseEnv["INCLUDE"] != `C:\VS\VC\include;C:\WinSDK\Include` || baseEnv["LIB"] != `C:\VS\VC\lib\x64;C:\WinSDK\Lib` {
		t.Errorf("INCLUDE/LIB 未注入：%+v", baseEnv)
	}

	// 锁定的 Kiln cmake/ninja runtime 在 mergeMSVCEnv 之后应用，必须在 PATH 中排在 VS 自带旧版 CMake 之前
	mounts := []toolchain.Mounted{
		{
			Mount: `C:\kiln\rt\cmake`,
			Meta:  &toolchain.Meta{Env: map[string]toolchain.EnvSpec{"PATH": {PrependPaths: []string{"bin"}}}},
		},
	}
	if err := toolchain.ApplyEnvWithSep(baseEnv, mounts, ";"); err != nil {
		t.Fatal(err)
	}
	pathParts := strings.Split(baseEnv["PATH"], ";")
	if len(pathParts) < 2 || pathParts[0] != `C:\kiln\rt\cmake\bin` {
		t.Errorf("锁定 CMake 应排在 VS 自带 CMake 之前，实际 PATH = %q", baseEnv["PATH"])
	}
}

func TestCaptureMSVCEnvFailurePropagatesOutput(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vcvars := filepath.Join(root, "Microsoft Visual Studio", "2022", "BuildTools", "VC", "Auxiliary", "Build", "vcvarsall.bat")
	mustWrite(t, vcvars, "@echo off\r\n")

	loc := msvcLocator{
		goos:         "windows",
		goarch:       "amd64",
		programFiles: root,
		fileExists:   msvcRegularFile,
		runCmd: func(context.Context, string, string, []string, []string) ([]byte, error) {
			return []byte("[ERROR:vcvars.bat] Windows SDK 10.0.99999.0 : Directory not found"), errors.New("exit status 1")
		},
	}
	_, err := captureMSVCEnv(context.Background(), loc, t.TempDir(), map[string]string{"PATH": `C:\Windows\System32`}, &runnerv1.MSVC{
		Arch: "x64",
		Sdk:  "10.0.99999.0",
	})
	if err == nil || !strings.Contains(err.Error(), "Windows SDK 10.0.99999.0") {
		t.Fatalf("应带出 vcvarsall 失败诊断，实际 %v", err)
	}
}

func TestWindowsMSVCRealHostCompile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅在 Windows 宿主机运行")
	}
	ctx := t.Context()
	if !msvcSupported(ctx) {
		t.Skip("本机未安装 Visual Studio C++ Build Tools")
	}
	dirs, err := newAttemptDirs(filepath.Join(t.TempDir(), "attempt"))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME": dirs.home, "TMPDIR": dirs.tmp, "TZ": "UTC", "CI": "true", "KILN": "true",
		"KILN_WORKSPACE": dirs.ws, "PATH": hostBasePath(nil),
	}
	applyHostOSJobEnv(env, dirs)
	captured, err := captureMSVCEnv(ctx, defaultMSVCLocator(), dirs.tmp, env, &runnerv1.MSVC{Arch: "x64"})
	if err != nil {
		t.Fatalf("captureMSVCEnv = %v", err)
	}
	mergeMSVCEnv(env, captured)
	if env["INCLUDE"] == "" || env["LIB"] == "" {
		t.Fatalf("未提取到 INCLUDE/LIB：INCLUDE=%q LIB=%q", env["INCLUDE"], env["LIB"])
	}
	src := `#include <iostream>
#include <vector>
consteval int answer() { return 42; }
int main() {
    std::vector<int> v{answer()};
    std::cout << "kiln-msvc-ok:" << v[0] << std::endl;
    return 0;
}
`
	mustWrite(t, filepath.Join(dirs.ws, "main.cpp"), src)
	clPath := lookPathIn("cl.exe", env["PATH"], dirs.ws)
	cmd := exec.CommandContext(ctx, clPath, "/nologo", "/std:c++20", "/EHsc", "/Fe:app.exe", "main.cpp")
	cmd.Dir = dirs.ws
	cmd.Env = envList(env)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cl.exe 编译失败：%v\n%s", err, out)
	}
	runCmd := exec.CommandContext(ctx, filepath.Join(dirs.ws, "app.exe"))
	runCmd.Dir = dirs.ws
	runCmd.Env = envList(env)
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("运行 app.exe 失败：%v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "kiln-msvc-ok:42" {
		t.Fatalf("app.exe 输出 = %q，期望 kiln-msvc-ok:42", got)
	}
}
