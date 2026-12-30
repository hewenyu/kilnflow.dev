package runner

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
)

// M3：netrc 的来源（NETRC 指定的文件，相对路径按传输的工作目录；HOME 下的）都检查，default 和主机名不区分大小写。
func TestNetrcSources(t *testing.T) {
	t.Parallel()
	const u = "https://github.com/o/r.git"
	cases := []struct {
		name  string
		setup func(t *testing.T, home, dir string) []string
		want  string
	}{
		{name: "NETRC 指定的文件", setup: func(t *testing.T, _, _ string) []string {
			t.Helper()
			f := filepath.Join(t.TempDir(), "n")
			mustWrite(t, f, "machine github.com login x password p\n")
			return []string{"NETRC=" + f}
		}, want: "netrc 中的主机 github.com"},
		{name: "NETRC 相对路径按工作目录", setup: func(t *testing.T, _, dir string) []string {
			t.Helper()
			mustWrite(t, filepath.Join(dir, "rel-netrc"), "default login x password p\n")
			return []string{"NETRC=rel-netrc"}
		}, want: "netrc 中的 default"},
		{name: "大写的 DEFAULT", setup: func(t *testing.T, home, _ string) []string {
			t.Helper()
			mustWrite(t, filepath.Join(home, ".netrc"), "DEFAULT login x password p\n")
			return nil
		}, want: "netrc 中的 default"},
		{name: "大写的主机名", setup: func(t *testing.T, home, _ string) []string {
			t.Helper()
			mustWrite(t, filepath.Join(home, ".netrc"), "machine GITHUB.COM login x password p\n")
			return nil
		}, want: "netrc 中的主机 github.com"},
		{name: "NETRC 和 HOME 都检查", setup: func(t *testing.T, home, _ string) []string {
			t.Helper()
			mustWrite(t, filepath.Join(home, ".netrc"), "machine github.com login x password p\n")
			return []string{"NETRC=" + filepath.Join(t.TempDir(), "missing")}
		}, want: "netrc 中的主机 github.com"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			env, home := gitTestEnv(t)
			dir := t.TempDir()
			env = append(env, c.setup(t, home, dir)...)
			if got := joinConflicts(gitAuthConflicts(u, dir, env)); !strings.Contains(got, c.want) || strings.Contains(got, "password p") {
				t.Errorf("冲突 = %q，期望包含 %q、不含内容", got, c.want)
			}
		})
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		env, home := gitTestEnv(t)
		f := filepath.Join(home, ".netrc")
		mustWrite(t, f, "machine example.com\n")
		if err := os.Chmod(f, 0); err != nil {
			t.Fatal(err)
		}
		if got := joinConflicts(gitAuthConflicts(u, t.TempDir(), env)); !strings.Contains(got, "查询失败："+f+" 读不了") {
			t.Errorf("读不了的 netrc 应拒绝：%q", got)
		}
	}
}

// M6：诊断不回显地址中的用户名、密码、query、fragment，解析不了的地址、git 的输出和 helper 给的原始字符串。
func TestGitDiagnosticsRedacted(t *testing.T) {
	t.Parallel()
	const mark = "SENSITIVEMARK"
	scope := newGitScope(&runnerv1.JobSpec{Source: &runnerv1.Source{Repository: "o/r", CloneUrl: "https://github.com/o/r.git"}})
	for raw, want := range map[string]string{
		"https://u" + mark + ":p" + mark + "@github.com/o/r.git?x=" + mark + "#" + mark: "https://github.com/o/r",
		"https://github.com/o/" + mark + "/x/y?q=" + mark:                               "https://github.com/…",
		"https://github.com/o/%72" + mark + ".git":                                      "https://github.com/…",
		"::" + mark + "%zz": unparsableGitURL,
	} {
		if got := safeGitURL(raw); got != want {
			t.Errorf("safeGitURL(%q) = %q，期望 %q", raw, got, want)
		}
		_, reason := scope.approve(raw)
		if strings.Contains(reason, mark) {
			t.Errorf("approve 的原因回显了内容：%s", reason)
		}
	}
	env, home := gitTestEnv(t)
	mustWrite(t, filepath.Join(home, ".gitconfig"), "[http\n\textraHeader = X: "+mark+"\n")
	got := joinConflicts(gitAuthConflicts("https://u:"+mark+"@github.com/o/r.git?"+mark, t.TempDir(), env))
	if !strings.Contains(got, "查询失败") || !strings.Contains(got, "地址中的用户名或密码") || strings.Contains(got, mark) {
		t.Errorf("冲突的说明：%s", got)
	}
	// helper 给的地址与批准的仓库不一致：不拼接 helper 的原始字符串
	f := newChannelFixture(t)
	_, op := openRaw(t, f.ch, f.g.url("o/dep"))
	r := getRaw(t, f.ch, mark, op, "o/"+mark)
	if r.Password != "" || r.Error == "" || strings.Contains(r.Error, mark) {
		t.Errorf("不一致的请求：%+v", r)
	}
}

// 授权的边界：不规范化地址，显式的默认端口、主机名末尾的点、路径中间多余的 / 都不算声明的仓库。
func TestGitScopeNonCanonical(t *testing.T) {
	t.Parallel()
	s := newGitScope(&runnerv1.JobSpec{Source: &runnerv1.Source{Repository: "o/r", CloneUrl: "https://github.com/o/r.git"}})
	for raw, want := range map[string]string{
		"https://github.com/o/r":         "o/r",
		"https://github.com//o/r.git":    "o/r", // 开头多余的 / 去掉
		"https://github.com/o/r.git//":   "o/r", // 结尾多余的 / 去掉
		"https://github.com:443/o/r":     "",
		"https://github.com./o/r":        "",
		"https://github.com/o//r.git":    "",
		"https://github.com/o/r.GIT":     "",
		"https://github.com/o/./r.git":   "",
		"https://github.com/o/r/../r":    "",
		"https://github.com/o/r.git.git": "",
	} {
		if got, _ := s.approve(raw); got != want {
			t.Errorf("approve(%s) = %q，期望 %q", raw, got, want)
		}
	}
}

// netrc 的分界是 libcurl 的全部 ASCII 空白（含 \v、\f、\r）和引号；引号中有转义时无法按词法判断，也算冲突。
func TestNetrcSeparators(t *testing.T) {
	t.Parallel()
	const u = "https://github.com/o/r.git"
	for name, content := range map[string]string{
		"垂直制表符":         "machine\vgithub.com\vlogin x password p\n",
		"换页":            "machine\fgithub.com\flogin x password p\n",
		"回车":            "machine github.com\rlogin x password p\r\n",
		"default 与 \\v": "x\vDEFAULT\vlogin x password p\n",
		"引号中的转义":        "machine \"git\\hub.com\" login x password p\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, home := gitTestEnv(t)
			mustWrite(t, filepath.Join(home, ".netrc"), content)
			if got := joinConflicts(gitAuthConflicts(u, t.TempDir(), env)); !strings.Contains(got, "netrc") || strings.Contains(got, "password p") {
				t.Errorf("冲突 = %q", got)
			}
		})
	}
	env, home := gitTestEnv(t)
	mustWrite(t, filepath.Join(home, ".netrc"), "machine\vgithub.community login x password p\n")
	if got := gitAuthConflicts(u, t.TempDir(), env); len(got) != 0 {
		t.Errorf("别的主机不应算冲突：%v", got)
	}
}

// netrcCases 与 kiln-orca/test/gitops.test.ts 的 netrcCases 是同一组用例（同样的输入、同样的期望），两边要保持同步：AI 与
// CI 的 netrc 判定语义相同（主机 github.com）。
var netrcCases = []struct {
	name     string
	content  string
	conflict bool
}{
	{"主机名", "machine github.com login x password p\n", true},
	{"带引号、大小写不同的主机名", "machine \"GitHub.com\" login x password p\n", true},
	{"单引号为界", "machine 'github.com' login x password p\n", true},
	{"垂直制表符分界", "machine\vgithub.com\vlogin x password p\n", true},
	{"换页分界", "machine\fgithub.com\flogin x password p\n", true},
	{"回车分界", "machine github.com\rlogin x password p\r\n", true},
	{"default", "machine a.example login x password p\n\ndefault login y password z\n", true},
	{"大写 DEFAULT 与垂直制表符", "x\vDEFAULT\vlogin x password p\n", true},
	{"宏正文中的主机名", "macdef init\ncd github.com\n\n", true},
	{"引号中的转义", "machine \"git\\hub.com\" login x password p\n", true},
	{"别的主机的值中有反斜杠", "machine a.example login x password \"p\\q\"\n", true},
	{"主机名是别的词的一部分", "machine notgithub.com login x password github.com.evil\n", false},
	{"垂直制表符后是别的主机", "machine\vgithub.community login x password p\n", false},
	{"不间断空格不是分界", "machine\u00a0github.com\u00a0login x password p\n", false},
	{"引号外的反斜杠", "machine a.example login x password p\\q\n", false},
	{"空文件", "", false},
}

func TestNetrcSharedCases(t *testing.T) {
	t.Parallel()
	const u = "https://github.com/o/r.git"
	for _, c := range netrcCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			env, home := gitTestEnv(t)
			mustWrite(t, filepath.Join(home, ".netrc"), c.content)
			got := gitAuthConflicts(u, t.TempDir(), env)
			if (len(got) > 0) != c.conflict {
				t.Errorf("冲突 = %v，期望 %v", got, c.conflict)
			}
			if strings.Contains(joinConflicts(got), "password p") {
				t.Errorf("诊断中出现了 netrc 的内容：%v", got)
			}
		})
	}
}

// 真实的 git（libcurl）按 \v 分界读 netrc、带上其中的凭据时，冲突检查必须拒绝。
func TestNetrcVerticalTabRealGit(t *testing.T) {
	t.Parallel()
	env, home := gitTestEnv(t)
	seen := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			select {
			case seen <- a:
			default:
			}
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	mustWrite(t, filepath.Join(home, ".netrc"), "machine\v127.0.0.1\vlogin user password pass\n")
	raw := srv.URL + "/o/r.git"
	cmd := exec.Command("git", "ls-remote", raw)
	cmd.Env = append(slices.Clone(env), "GIT_TERMINAL_PROMPT=0")
	out, _ := cmd.CombinedOutput()
	select {
	case <-seen:
	default:
		t.Skipf("这个平台的 libcurl 不按 \\v 分界读 netrc：%s", out)
	}
	if got := gitAuthConflicts(raw, t.TempDir(), env); len(got) == 0 {
		t.Fatal("git 用了 netrc 中的凭据，冲突检查却没有拒绝")
	}
}
