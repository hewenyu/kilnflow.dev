package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

const (
	msvcSetupTimeout = 2 * time.Minute
	msvcEnvMarker    = "__KILN_MSVC_ENV_BEGIN__"
)

var (
	runnerMSVCSDKRe     = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}$`)
	runnerMSVCToolsetRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)
)

type msvcLocator struct {
	goos            string
	goarch          string
	programFiles    string
	programFilesX86 string
	vswherePath     string
	fileExists      func(string) bool
	runCmd          func(ctx context.Context, dir, name string, args, env []string) ([]byte, error)
}

func defaultMSVCLocator() msvcLocator {
	return msvcLocator{
		goos:            runtime.GOOS,
		goarch:          runtime.GOARCH,
		programFiles:    os.Getenv("ProgramFiles"),
		programFilesX86: os.Getenv("ProgramFiles(x86)"),
		fileExists:      msvcRegularFile,
		runCmd:          runMSVCCmd,
	}
}

func msvcRegularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func runMSVCCmd(ctx context.Context, dir, name string, args, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	return cmd.CombinedOutput()
}

func msvcSupported(ctx context.Context) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := findVCVarsAll(pctx, defaultMSVCLocator())
	return err == nil && p != ""
}

func findVSWhere(loc msvcLocator) string {
	if loc.vswherePath != "" && loc.fileExists(loc.vswherePath) {
		return loc.vswherePath
	}
	for _, base := range []string{loc.programFilesX86, loc.programFiles} {
		if base == "" {
			continue
		}
		cand := filepath.Join(base, "Microsoft Visual Studio", "Installer", "vswhere.exe")
		if loc.fileExists(cand) {
			return cand
		}
	}
	if p, err := exec.LookPath("vswhere.exe"); err == nil && loc.fileExists(p) {
		return p
	}
	return ""
}

func findVCVarsAll(ctx context.Context, loc msvcLocator) (string, error) {
	if vswhere := findVSWhere(loc); vswhere != "" {
		queries := [][]string{
			{"-utf8", "-products", "*", "-latest", "-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "-property", "installationPath"},
			{"-utf8", "-products", "*", "-latest", "-property", "installationPath"},
			{"-products", "*", "-latest", "-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "-property", "installationPath"},
			{"-products", "*", "-latest", "-property", "installationPath"},
		}
		for _, args := range queries {
			out, err := loc.runCmd(ctx, "", vswhere, args, nil)
			if err != nil {
				continue
			}
			for line := range strings.SplitSeq(string(out), "\n") {
				dir := strings.TrimSpace(line)
				if dir == "" {
					continue
				}
				cand := filepath.Join(dir, "VC", "Auxiliary", "Build", "vcvarsall.bat")
				if loc.fileExists(cand) {
					return cand, nil
				}
			}
		}
	}
	years := []string{"18", "2026", "2022", "2019"}
	editions := []string{"BuildTools", "Enterprise", "Professional", "Community"}
	for _, base := range []string{loc.programFiles, loc.programFilesX86} {
		if base == "" {
			continue
		}
		for _, yr := range years {
			for _, ed := range editions {
				cand := filepath.Join(base, "Microsoft Visual Studio", yr, ed, "VC", "Auxiliary", "Build", "vcvarsall.bat")
				if loc.fileExists(cand) {
					return cand, nil
				}
			}
		}
	}
	return "", errors.New("未找到 Visual Studio 的 vcvarsall.bat（请安装 Visual Studio C++ Build Tools）")
}

func vcvarsArgs(hostArch string, spec *runnerv1.MSVC) ([]string, error) {
	arch := strings.ToLower(strings.TrimSpace(spec.GetArch()))
	if arch == "" {
		switch hostArch {
		case "arm64":
			arch = "arm64"
		default:
			arch = "x64"
		}
	}
	var archArg string
	switch hostArch {
	case "amd64":
		switch arch {
		case "x64", "amd64":
			archArg = "x64"
		case "arm64":
			archArg = "amd64_arm64"
		case "x86":
			archArg = "amd64_x86"
		default:
			return nil, fmt.Errorf("不支持的 msvc 目标架构 %q", arch)
		}
	case "arm64":
		switch arch {
		case "arm64":
			archArg = "arm64"
		case "x64", "amd64":
			archArg = "arm64_amd64"
		case "x86":
			archArg = "arm64_x86"
		default:
			return nil, fmt.Errorf("不支持的 msvc 目标架构 %q", arch)
		}
	default:
		return nil, fmt.Errorf("不支持的 Windows 宿主机架构 %q", hostArch)
	}
	args := []string{archArg}
	if sdk := strings.TrimSpace(spec.GetSdk()); sdk != "" {
		if !runnerMSVCSDKRe.MatchString(sdk) {
			return nil, fmt.Errorf("无效的 msvc.sdk %q", sdk)
		}
		args = append(args, sdk)
	}
	if toolset := strings.TrimSpace(spec.GetToolset()); toolset != "" {
		if !runnerMSVCToolsetRe.MatchString(toolset) {
			return nil, fmt.Errorf("无效的 msvc.toolset %q", toolset)
		}
		args = append(args, "-vcvars_ver="+toolset)
	}
	if spec.GetSpectre() {
		args = append(args, "-vcvars_spectre_libs=spectre")
	}
	return args, nil
}

func parseMSVCEnvOutput(out []byte) (map[string]string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	found := false
	captured := map[string]string{}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if !found {
			if strings.TrimSpace(line) == msvcEnvMarker {
				found = true
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "=") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" {
			continue
		}
		captured[k] = v
	}
	return captured, found
}

var msvcPreservedEnv = []string{
	"HOME", "TMPDIR", "TEMP", "TMP", "TZ", "CI", "KILN", "KILN_WORKSPACE",
	"SOURCE_DATE_EPOCH", "LANG", "USERPROFILE", "APPDATA", "LOCALAPPDATA",
}

func isPreservedForMSVC(k string) bool {
	up := strings.ToUpper(k)
	if strings.HasPrefix(up, "KILN_") {
		return true
	}
	return slices.Contains(msvcPreservedEnv, up)
}

func mergeMSVCEnv(dst, captured map[string]string) {
	for k, v := range captured {
		if isPreservedForMSVC(k) {
			continue
		}
		setEnv(dst, k, v)
	}
}

func captureMSVCEnv(ctx context.Context, loc msvcLocator, tmpDir string, baseEnv map[string]string, spec *runnerv1.MSVC) (map[string]string, error) {
	if loc.goos != "windows" {
		return nil, errors.New("msvc 只能在 Windows 宿主机上激活")
	}
	vcvars, err := findVCVarsAll(ctx, loc)
	if err != nil {
		return nil, err
	}
	args, err := vcvarsArgs(loc.goarch, spec)
	if err != nil {
		return nil, err
	}
	scriptName := "kiln-msvc-init.cmd"
	scriptPath := filepath.Join(tmpDir, scriptName)
	script := fmt.Sprintf("@echo off\r\nchcp 65001 >nul\r\nset \"VSCMD_SKIP_SENDTELEMETRY=1\"\r\nset \"VSCMD_ARG_no_logo=1\"\r\ncall \"%s\" %s\r\nif errorlevel 1 exit /b %%errorlevel%%\r\necho %s\r\nset\r\n",
		vcvars, strings.Join(args, " "), msvcEnvMarker)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(scriptPath) }()

	mctx, cancel := context.WithTimeout(ctx, msvcSetupTimeout)
	defer cancel()
	comspec := cmp.Or(baseEnv["COMSPEC"], baseEnv["ComSpec"], "cmd.exe")
	out, err := loc.runCmd(mctx, tmpDir, comspec, []string{"/D", "/E:ON", "/V:OFF", "/C", `.\` + scriptName}, envList(baseEnv))
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return nil, fmt.Errorf("激活 MSVC 环境（%s %s）失败：%w：%s", vcvars, strings.Join(args, " "), err, detail)
		}
		return nil, fmt.Errorf("激活 MSVC 环境（%s %s）失败：%w", vcvars, strings.Join(args, " "), err)
	}
	captured, ok := parseMSVCEnvOutput(out)
	if !ok {
		return nil, fmt.Errorf("激活 MSVC 环境失败：未读取到环境变量输出（%s）", strings.TrimSpace(string(out)))
	}
	return captured, nil
}

func (e *execution) applyMSVC(ctx context.Context, env map[string]string) error {
	m := e.j.spec.GetMsvc()
	if m == nil {
		return nil
	}
	if _, ok := e.ex.(*hostExec); !ok {
		return userErrorf("msvc 只能用于在 Windows 宿主机上执行的 job")
	}
	e.j.prog.set(runnerv1.Phase_PHASE_PREPARE, "激活 MSVC 开发环境")
	t := time.Now()
	captured, err := captureMSVCEnv(ctx, defaultMSVCLocator(), e.dirs.tmp, env, m)
	if err != nil {
		return infra(classPrepare, err)
	}
	mergeMSVCEnv(env, captured)
	e.j.log.Printf("MSVC 开发环境已激活（arch=%s，%s）", m.GetArch(), time.Since(t).Round(time.Millisecond))
	return nil
}
