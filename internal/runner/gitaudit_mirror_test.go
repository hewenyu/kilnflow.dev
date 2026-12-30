package runner

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

// host 的 git exec 镜像按每个 step 的 PATH 中的 git 选（换了 git 时用它的 exec 目录），同一个 exec 目录只建一次。
func TestHostGitPerStepPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("使用 /bin/sh 假 git")
	}
	fs := newFakeServer(t)
	log := newTestShipper(t, fs)
	defer log.Close()
	exe := testExe(t)
	realDir, err := gitExecPath(t.Context(), "git", "", os.Environ())
	if err != nil {
		t.Skip(err)
	}
	// 另一个 git：exec 目录是 realDir 的副本（逐个符号链接），其余照常交给系统的 git
	other := t.TempDir()
	if err := buildGitExecMirrorWith(filepath.Join(other, "core"), realDir, "/bin/false", os.Symlink); err != nil {
		t.Fatal(err)
	}
	sys, err := lookPathOrSkip(t, "git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(other, "bin")
	mustWrite(t, filepath.Join(bin, "git"), "#!/bin/sh\nif [ \"$1\" = --exec-path ]; then echo '"+filepath.Join(other, "core")+"'; exit 0; fi\nexec '"+sys+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := newTestDirs(t)
	root := d.root
	h := &hostExec{d: d}
	if err := h.useGit(t.Context(), gitPlan{scope: "https://github.com", sock: "/s", exe: exe}, log); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	a1 := h.gitAccess(t.Context(), map[string]string{"PATH": path}, "", log)
	a2 := h.gitAccess(t.Context(), map[string]string{"PATH": bin + ":" + path}, "", log)
	a3 := h.gitAccess(t.Context(), map[string]string{"PATH": path}, "", log)
	if a1.realExecPath != realDir || a2.realExecPath != filepath.Join(other, "core") {
		t.Errorf("真实的 exec 目录：%s、%s", a1.realExecPath, a2.realExecPath)
	}
	if a1.execPath == a2.execPath || a3.execPath != a1.execPath {
		t.Errorf("镜像：%s、%s、%s", a1.execPath, a2.execPath, a3.execPath)
	}
	for _, a := range []*gitAccess{a1, a2} {
		target, err := os.Readlink(filepath.Join(a.execPath, "git-remote-https"))
		if err != nil {
			t.Fatalf("镜像 %s 中的 git-remote-https：%v", a.execPath, err)
		}
		if target != exe {
			t.Errorf("%s 中 git-remote-https → %s，期望 %s", a.execPath, target, exe)
		}
	}
	mirrors, err := filepath.Glob(filepath.Join(root, gitExecMirrorDir+"-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(mirrors) != 2 {
		t.Errorf("建了 %d 个镜像，期望 2 个", len(mirrors))
	}
	// 第二个 git 实际走一次 HTTPS 的远程助手分派：到达 kiln-runner 的传输包装（没有凭据通道，包装在连接之前就停下，不联网）
	env, _ := gitTestEnv(t, "GIT_TERMINAL_PROMPT=0", "GIT_EXEC_PATH="+a2.execPath, gitSocketEnv+"=")
	env[0] = "PATH=" + bin + ":" + path
	cmd := exec.Command("git", "ls-remote", "https://127.0.0.1:9/o/r.git")
	cmd.Env, cmd.Dir = env, t.TempDir()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "kiln-runner：无法连接 git 凭据通道") {
		t.Errorf("第二个 git 的 HTTPS 传输没有经过 kiln-runner 的包装：%v\n%s", err, out)
	}
}

// lookPathOrSkip 返回 name 的绝对路径（解析符号链接）；没有时跳过。
func lookPathOrSkip(t *testing.T, name string) (string, error) {
	t.Helper()
	p := lookPathIn(name, os.Getenv("PATH"), "")
	if !filepath.IsAbs(p) {
		t.Skipf("需要 %s", name)
	}
	return filepath.EvalSymlinks(p)
}

// 凭据通道没能打开（socket 路径太长）：没有声明依赖的 job 照常运行，git 要凭据时得到说明；声明了的 job 失败。
func TestGitChannelUnavailableDegrades(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "a\n"})
	r := newTestRunner(t, fs)
	r.gitSocketParent = filepath.Join(t.TempDir(), strings.Repeat("d", gitSocketPathMax()))
	if err := os.MkdirAll(r.gitSocketParent, 0o700); err != nil {
		t.Skipf("文件系统不支持这么长的目录名：%v", err)
	}
	step := &runnerv1.Step{
		Name: "fetch", Shell: "bash", Run: `if git ls-remote "$SELF" 2>err.txt; then exit 1; fi; cat err.txt; grep -q '凭据通道不可用' err.txt`,
		Env: map[string]string{"SELF": g.url("o/r")},
	}
	spec := hostJob(1, step)
	spec.Source = g.source(1, "o/r", sha)
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	spec2 := hostJob(2, bash("noop", "true"))
	spec2.Source = g.source(1, "o/r", sha)
	spec2.Repositories = []string{"o/dep"}
	got, log = runJob(t, r, fs, spec2)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classPrepare)
	if !strings.Contains(got.Message, "上限") {
		t.Errorf("结果说明 = %q", got.Message)
	}
	if slices.ContainsFunc(fs.issueRequests(), func(m *runnerv1.IssueGitTokenRequest) bool { return m.Ref.AttemptId == 2 }) {
		t.Error("声明了依赖、通道不可用的 job 不应签发")
	}
}

// 检查缓存的 git cat-file 被信号终止（不是 git 正常退出说没有这个对象）：不当作缓存缺失，不签发、不 fetch，返回错误。
// 改 PATH（本进程中找 git 的路径）：不能与别的测试并行。
func TestSourceCatFileKilledIsNotMiss(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("使用 /bin/sh 假 git")
	}
	sysGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("需要 git")
	}
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "a\n"})
	bin := t.TempDir()
	mustWrite(t, filepath.Join(bin, "git"), "#!/bin/sh\nif [ \"$1\" = cat-file ]; then kill -KILL $$; fi\nexec '"+sysGit+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := newTestRunner(t, fs)
	spec := hostJob(1)
	spec.Source = g.source(1, "o/r", sha)
	fs.register(spec)
	j := r.newJob(spec)
	j.log = runnerkit.NewLogShipper(j.appendLog)
	defer j.log.Close()
	err = r.fetchSource(t.Context(), spec.Source, j, t.TempDir(), j.log)
	if err == nil || !strings.Contains(err.Error(), "检查 bare 镜像") {
		t.Fatalf("err = %v", err)
	}
	if n := len(fs.issueRequests()); n != 0 {
		t.Errorf("被信号终止的 cat-file 不是缓存缺失，却签发了 %d 次", n)
	}
}

// 建 host 的 git exec 镜像时符号链接中途失败：不留下不完整的目录、不占用目录名，后面的 step 照常建出镜像；残留的同名目录
// （例如之前的版本留下的）被跳过。
func TestHostGitMirrorPartialFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("使用 os.Symlink 测试 Unix 镜像路径")
	}
	fs := newFakeServer(t)
	log := newTestShipper(t, fs)
	defer log.Close()
	if _, err := gitExecPath(t.Context(), "git", "", os.Environ()); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	// 残留：git-exec-0 已经存在
	if err := os.Mkdir(filepath.Join(root, gitExecMirrorDir+"-0"), 0o700); err != nil {
		t.Fatal(err)
	}
	g := newHostGit(gitAccess{scope: "https://github.com", helper: "h", socket: "/s"}, root, testExe(t))
	n := 0
	g.link = func(oldname, newname string) error {
		if n++; n == 3 {
			return errors.New("注入的失败")
		}
		return os.Symlink(oldname, newname)
	}
	env := map[string]string{"PATH": os.Getenv("PATH")}
	if a := g.access(t.Context(), env, "", log); a.execPath != "" {
		t.Fatalf("建镜像失败时不应设置 GIT_EXEC_PATH：%+v", a)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != gitExecMirrorDir+"-0" {
		t.Errorf("失败后留下了：%v", entries)
	}
	g.link = os.Symlink
	a := g.access(t.Context(), env, "", log)
	if a.execPath == "" || filepath.Base(a.execPath) == gitExecMirrorDir+"-0" {
		t.Fatalf("之后的 step 应建出新的镜像（跳过残留的名字）：%+v", a)
	}
	target, err := os.Readlink(filepath.Join(a.execPath, "git-remote-https"))
	if err != nil {
		t.Fatal(err)
	}
	if target != testExe(t) {
		t.Errorf("git-remote-https → %s", target)
	}
}

// 选镜像目录名：正常时是 git-exec-0；残留的名字跳过；父目录不可遍历、不是目录时立即返回错误（不会一直循环）；已存在的名字
// 达到上限时返回错误。
func TestHostGitNextMirrorDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	g := newHostGit(gitAccess{}, root, "")
	if dir, err := g.nextMirrorDir(); err != nil || dir != filepath.Join(root, gitExecMirrorDir+"-0") {
		t.Errorf("正常：%q %v", dir, err)
	}
	// 残留的 git-exec-1、git-exec-2 跳过
	for _, n := range []string{"1", "2"} {
		if err := os.Mkdir(filepath.Join(root, gitExecMirrorDir+"-"+n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if dir, err := g.nextMirrorDir(); err != nil || dir != filepath.Join(root, gitExecMirrorDir+"-3") {
		t.Errorf("跳过残留：%q %v", dir, err)
	}
	// 已存在的名字达到上限
	full := t.TempDir()
	for i := range maxMirrorDirTries {
		if err := os.Mkdir(filepath.Join(full, gitExecMirrorDir+"-"+strconv.Itoa(i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := newHostGit(gitAccess{}, full, "").nextMirrorDir(); err == nil {
		t.Error("名字都被占用时应返回错误")
	}
	// 父目录不是目录
	file := filepath.Join(t.TempDir(), "f")
	mustWrite(t, file, "")
	if _, err := newHostGit(gitAccess{}, file, "").nextMirrorDir(); err == nil {
		t.Error("父目录不是目录时应返回错误")
	}
	// 父目录不可遍历（root 用户不受权限限制，跳过这一项）
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		locked := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		sub := filepath.Join(locked, "a")
		g := newHostGit(gitAccess{scope: "https://github.com", helper: "h", socket: "/s"}, sub, "")
		if _, err := g.nextMirrorDir(); err == nil || !errors.Is(err, fs.ErrPermission) {
			t.Errorf("父目录不可遍历：%v", err)
		}
		// access 照常返回（不设置 GIT_EXEC_PATH），不会卡住
		log := newTestShipper(t, newFakeServer(t))
		defer log.Close()
		done := make(chan *gitAccess, 1)
		go func() { done <- g.access(t.Context(), map[string]string{"PATH": os.Getenv("PATH")}, "", log) }()
		select {
		case a := <-done:
			if a.execPath != "" {
				t.Errorf("建不成镜像时不应设置 GIT_EXEC_PATH：%+v", a)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("access 卡住")
		}
	}
}

// bare 镜像的配置损坏：cat-file 以 128 退出（对象其实在）。不能当作缓存缺失去签发：零签发，错误说明是本地镜像检查失败。
// 对象确实缺失时照常签发。
func TestSourceMirrorCheckFailureIsNotMiss(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "a\n"})
	r := newTestRunner(t, fs)
	run := func(id int64) error {
		spec := hostJob(id)
		spec.Source = g.source(1, "o/r", sha) // 同一个仓库（同一个 bare 镜像）
		fs.register(spec)
		j := r.newJob(spec)
		j.log = runnerkit.NewLogShipper(j.appendLog)
		defer j.log.Close()
		return r.fetchSource(t.Context(), spec.Source, j, t.TempDir(), j.log)
	}
	// 对象缺失：照常签发一次、fetch
	if err := run(1); err != nil {
		t.Fatal(err)
	}
	if n := len(fs.issueRequests()); n != 1 {
		t.Fatalf("缓存缺失时签发了 %d 次，期望 1 次", n)
	}
	// 损坏镜像的配置：对象在，但 cat-file 以 128 退出
	mirror := r.cfg.path(gitDirName, "1.git")
	mustWrite(t, filepath.Join(mirror, "config"), "[[[ broken\n")
	err := run(2)
	if err == nil || !strings.Contains(err.Error(), "检查 bare 镜像") || !strings.Contains(err.Error(), "没有申请凭据") {
		t.Fatalf("err = %v", err)
	}
	if n := len(fs.issueRequests()); n != 1 {
		t.Errorf("镜像检查失败时又签发了（共 %d 次）", n)
	}
}

// step 的 PATH 中的相对项（以及表示当前目录的空项）按 step 的工作目录解析，与 step 的 shell 找到的 git 相同：项目自带的
// git（step 目录下的 tools/git）被选中，不是 Runner 当前目录下解析出来的系统 git。
func TestHostGitRelativePath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("使用 /bin/sh 假 git")
	}
	fs := newFakeServer(t)
	log := newTestShipper(t, fs)
	defer log.Close()
	realDir, err := gitExecPath(t.Context(), "git", "", os.Environ())
	if err != nil {
		t.Skip(err)
	}
	sys, err := lookPathOrSkip(t, "git")
	if err != nil {
		t.Fatal(err)
	}
	d := newTestDirs(t)
	h := &hostExec{d: d}
	if err := h.useGit(t.Context(), gitPlan{scope: "https://github.com", sock: "/s", exe: testExe(t)}, log); err != nil {
		t.Fatal(err)
	}
	// 项目自带的 git：exec 目录是 realDir 的副本，其余照常交给系统的 git
	projectGit := func(bin, core string) {
		if err := buildGitExecMirrorWith(core, realDir, "/bin/false", os.Symlink); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(bin, "git"), "#!/bin/sh\nif [ \"$1\" = --exec-path ]; then pwd > '"+core+".cwd'; echo '"+core+"'; exit 0; fi\nexec '"+sys+"' \"$@\"\n")
		if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	step := filepath.Join(d.ws, "sub")
	projectGit(filepath.Join(step, "tools"), filepath.Join(d.root, "core-tools"))
	path := os.Getenv("PATH")
	a := h.gitAccess(t.Context(), map[string]string{"PATH": "tools:" + path}, "sub", log)
	if a.realExecPath != filepath.Join(d.root, "core-tools") {
		t.Errorf("相对的 PATH 项：选中的 exec 目录是 %q，期望 step 目录下 tools/git 的", a.realExecPath)
	}
	// git --exec-path 在 step 的工作目录中执行
	if b, err := os.ReadFile(filepath.Join(d.root, "core-tools.cwd")); err != nil {
		t.Error(err)
	} else if got, _ := filepath.EvalSymlinks(strings.TrimSpace(string(b))); got != mustEvalSymlinks(t, step) {
		t.Errorf("git --exec-path 的工作目录是 %s，期望 %s", got, step)
	}
	// 空项表示当前目录：step 目录下的 git
	projectGit(step, filepath.Join(d.root, "core-empty"))
	if a := h.gitAccess(t.Context(), map[string]string{"PATH": ":" + path}, "sub", log); a.realExecPath != filepath.Join(d.root, "core-empty") {
		t.Errorf("空的 PATH 项：选中的 exec 目录是 %q，期望 step 目录下 git 的", a.realExecPath)
	}
	// 不合法的 working-directory：不建镜像（run 随后以同一个原因失败）
	if a := h.gitAccess(t.Context(), map[string]string{"PATH": path}, "../x", log); a.execPath != "" {
		t.Errorf("working-directory 不合法时不应建镜像：%+v", a)
	}
}

func mustEvalSymlinks(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
