package runner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

func TestShellCommandMultiShell(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		shell     string
		script    string
		container bool
		goos      string
		want      []string
		userErr   bool
	}{
		{
			name:   "Windows 默认 pwsh",
			shell:  "",
			script: `C:\tmp\kiln-step-0.ps1`,
			goos:   "windows",
			want:   []string{"pwsh", "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", `C:\tmp\kiln-step-0.ps1`},
		},
		{
			name:   "pwsh 路径含单引号",
			shell:  "pwsh",
			script: `C:\a'b\kiln-step-0.ps1`,
			goos:   "windows",
			want:   []string{"pwsh", "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", `C:\a'b\kiln-step-0.ps1`},
		},
		{
			name:   "powershell",
			shell:  "powershell",
			script: `C:\tmp\kiln-step-1.ps1`,
			goos:   "windows",
			want:   []string{"powershell", "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", `C:\tmp\kiln-step-1.ps1`},
		},
		{
			name:   "cmd Windows host",
			shell:  "cmd",
			script: `C:\tmp\kiln-step-2.cmd`,
			goos:   "windows",
			want:   []string{"cmd.exe", "/D", "/E:ON", "/V:OFF", "/C", `C:\tmp\kiln-step-2.cmd`},
		},
		{
			name:    "cmd Unix 拒绝",
			shell:   "cmd",
			script:  "/tmp/kiln-step-2.cmd",
			goos:    "linux",
			userErr: true,
		},
		{
			name:      "cmd 容器拒绝",
			shell:     "cmd",
			script:    "/kiln/tmp/kiln-step-2.cmd",
			container: true,
			goos:      "windows",
			userErr:   true,
		},
		{
			name:   "bash Windows host 路径转斜杠",
			shell:  "bash",
			script: `C:\work\tmp\kiln-step-0.sh`,
			goos:   "windows",
			want:   []string{"bash", "--noprofile", "--norc", "-eo", "pipefail", "C:/work/tmp/kiln-step-0.sh"},
		},
		{
			name:   "sh Windows host 路径转斜杠",
			shell:  "sh",
			script: `C:\work\tmp\kiln-step-0.sh`,
			goos:   "windows",
			want:   []string{"sh", "-e", "C:/work/tmp/kiln-step-0.sh"},
		},
		{
			name:   "python Windows host",
			shell:  "python",
			script: `C:\work\tmp\kiln-step-0.py`,
			goos:   "windows",
			want:   []string{"python", `C:\work\tmp\kiln-step-0.py`},
		},
		{
			name:   "python Unix host",
			shell:  "python",
			script: "/tmp/kiln-step-0.py",
			goos:   "linux",
			want:   []string{"python3", "/tmp/kiln-step-0.py"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := shellCommandFor(tc.shell, tc.script, tc.container, tc.goos)
			if tc.userErr {
				if _, ok := errors.AsType[*userError](err); !ok {
					t.Fatalf("期望 userError，实际 %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got = %q, want = %q", got, tc.want)
			}
		})
	}
}

func TestPrepareStepScript(t *testing.T) {
	t.Parallel()
	t.Run("pwsh 与 Windows 默认", func(t *testing.T) {
		name, content := prepareStepScript("", "echo hi", 3, false, "windows")
		if name != "kiln-step-3.ps1" {
			t.Fatalf("name = %q", name)
		}
		s := string(content)
		if !strings.HasPrefix(s, "\xef\xbb\xbf$ErrorActionPreference = 'Stop'\necho hi\n") {
			t.Errorf("prefix mismatch: %q", s)
		}
		if !strings.Contains(s, "variable:\\LASTEXITCODE") {
			t.Errorf("missing LASTEXITCODE check: %q", s)
		}
	})
	t.Run("cmd CRLF 归一化", func(t *testing.T) {
		name, content := prepareStepScript("cmd", "echo a\necho b\r\necho c\recho d", 1, false, "windows")
		if name != "kiln-step-1.cmd" {
			t.Fatalf("name = %q", name)
		}
		want := "@echo off\r\necho a\r\necho b\r\necho c\r\necho d"
		if string(content) != want {
			t.Errorf("content = %q, want = %q", string(content), want)
		}
	})
	t.Run("python", func(t *testing.T) {
		name, content := prepareStepScript("python", "print(1)", 2, false, "windows")
		if name != "kiln-step-2.py" || string(content) != "print(1)" {
			t.Errorf("got %q %q", name, string(content))
		}
	})
}

func TestSetEnvCaseInsensitive(t *testing.T) {
	t.Parallel()
	env := map[string]string{"PATH": `C:\Windows`, "TEMP": `C:\Temp`}
	setEnv(env, "Path", `C:\Custom`)
	if len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
	if _, hasUpper := env["PATH"]; hasUpper {
		t.Errorf("旧键 PATH 未被覆写移除：%v", env)
	}
	if env["Path"] != `C:\Custom` {
		t.Errorf("Path = %q", env["Path"])
	}
}

func TestCollectOutputRejectsBackslash(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mustWrite(t, filepath.Join(ws, "dist", "a.txt"), "ok")
	_, err := collectOutput(ws, `dist\a.txt`)
	if _, ok := errors.AsType[*userError](err); !ok {
		t.Fatalf("期望 userError，实际 %v", err)
	}
}

func TestPlaceFetchRejectsBackslash(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1)
	fs.register(spec)
	j := r.newJob(spec)
	_, err := j.placeFetch(t.Context(), &runnerv1.FetchSpec{From: "build", To: `sub\dir`, ManifestDigest: "sha256:0"}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "反斜杠") {
		t.Fatalf("期望拒绝反斜杠，实际 %v", err)
	}
}

func TestWindowsNetrcFiles(t *testing.T) {
	t.Parallel()
	env := []string{
		`home=C:\Users\alice`,
		`userprofile=C:\Users\profile`,
		`netrc=custom.netrc`,
	}
	got := netrcFilesFor(`C:\work`, env, "windows")
	for _, want := range []string{
		joinRaw(`C:\work`, "custom.netrc"),
		joinRaw(`C:\Users\alice`, ".netrc"),
		joinRaw(`C:\Users\alice`, "_netrc"),
		joinRaw(`C:\Users\profile`, ".netrc"),
		joinRaw(`C:\Users\profile`, "_netrc"),
	} {
		if !slices.Contains(got, want) {
			t.Errorf("netrcFilesFor 缺少 %q，实际 %v", want, got)
		}
	}
}

func TestGitEnvDroppedWindowsCaseInsensitive(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"USERPROFILE", "userprofile", "HomeDrive", "homepath", "git_config_key_0", "kiln_git_socket"} {
		if !gitEnvDroppedFor(name, "windows") {
			t.Errorf("Windows 应丢弃 %q", name)
		}
	}
	if gitEnvDroppedFor("userprofile", "linux") {
		t.Error("Linux 大小写敏感，不应丢弃小写的 userprofile")
	}
}

func TestGitRemoteHelperExeMatching(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"git-remote-http.exe", "git-remote-https.exe", "GIT-REMOTE-FTP.EXE", "git-remote-ftps"} {
		if !isGitRemoteHelperFileFor(name, "windows") {
			t.Errorf("Windows isGitRemoteHelperFileFor(%q) = false", name)
		}
	}
	if isGitRemoteHelperFileFor("git-remote-https.exe", "linux") {
		t.Error("Linux 不应把 .exe 识别为远程助手")
	}
	if isGitRemoteHelperFileFor("git-upload-pack.exe", "windows") {
		t.Error("git-upload-pack.exe 不是远程助手")
	}
	name, ok := matchGitRemoteHelper(`C:\kiln\git-exec-0\GIT-REMOTE-HTTPS.EXE`, "windows")
	if !ok || name != "git-remote-https" {
		t.Errorf("matchGitRemoteHelper = (%q, %v)", name, ok)
	}
	if got := gitHelperCmdFor(`C:\Program Files\kiln\kiln-runner.exe`, "windows"); got != `!'C:/Program Files/kiln/kiln-runner.exe' git-credential` {
		t.Errorf("gitHelperCmdFor = %q", got)
	}
}

func TestParseGitExecPath(t *testing.T) {
	t.Parallel()
	win := parseGitExecPath([]byte("C:/Program Files/Git/mingw64/libexec/git-core\r\n"), "windows")
	if win != `C:\Program Files\Git\mingw64\libexec\git-core` {
		t.Errorf("windows parseGitExecPath = %q", win)
	}
	unix := parseGitExecPath([]byte("/usr/lib/git-core\r\n"), "linux")
	if unix != "/usr/lib/git-core\r" {
		t.Errorf("linux parseGitExecPath = %q", unix)
	}
}

func TestLinkOrCopyGitEntry(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := t.TempDir()
	mustWrite(t, filepath.Join(src, "lib.dll"), "dll-bytes")
	mustWrite(t, filepath.Join(src, "mergetools", "tool"), "tool-bytes")
	if err := linkOrCopyGitEntry(filepath.Join(src, "lib.dll"), filepath.Join(dst, "lib.dll")); err != nil {
		t.Fatal(err)
	}
	if err := linkOrCopyGitEntry(filepath.Join(src, "mergetools"), filepath.Join(dst, "mergetools")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "lib.dll")); err != nil || string(b) != "dll-bytes" {
		t.Errorf("lib.dll = %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "mergetools", "tool")); err != nil || string(b) != "tool-bytes" {
		t.Errorf("mergetools/tool = %q, %v", b, err)
	}
}
