package runnerkit

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/npm"
	"github.com/hewenyu/kilnflow.dev/internal/upgrade"
)

// 自升级的 Runner 端测试（PLAN #27.7、#27.10）：启动器用真实子进程（本测试程序以 launch 模式运行，exec 测试中写的
// 脚本程序），下载核对用 httptest 和构造的 tarball（含恶意条目），切换和确认用替换的 exec。
// launchTestEnv 设置时测试程序作为启动器运行（TestMain）。
const (
	launchTestEnv      = "KILN_TEST_LAUNCH_DIR"
	testFakeMagicLen   = 18
	testFakeFooterLen  = 4 + testFakeMagicLen
	testFakeMaxPayload = 4096
)

type fakeProgramSpec struct {
	Prog          string `json:"prog"`
	Version       string `json:"version"`
	Code          int    `json:"code"`
	WaitEOF       bool   `json:"wait_eof,omitempty"`
	SwitchDir     string `json:"switch_dir,omitempty"`
	SwitchVersion string `json:"switch_version,omitempty"`
}

func testFakeMagic() []byte {
	return append([]byte("KILN_RKIT_"), []byte("FAKE_V1!")...)
}

var testSelfBytes = sync.OnceValues(func() ([]byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return nil, err
	}
	if len(b) >= testFakeFooterLen && bytes.Equal(b[len(b)-testFakeFooterLen+4:], testFakeMagic()) {
		n := int(binary.BigEndian.Uint32(b[len(b)-testFakeFooterLen : len(b)-testFakeFooterLen+4]))
		if n > 0 && n <= testFakeMaxPayload && len(b) >= testFakeFooterLen+n {
			b = b[:len(b)-testFakeFooterLen-n]
		}
	}
	return b, nil
})

func readTestFakeSpecFromBytes(b []byte) (fakeProgramSpec, bool) {
	if len(b) < testFakeFooterLen {
		return fakeProgramSpec{}, false
	}
	footer := b[len(b)-testFakeFooterLen:]
	if !bytes.Equal(footer[4:], testFakeMagic()) {
		return fakeProgramSpec{}, false
	}
	n := int(binary.BigEndian.Uint32(footer[:4]))
	if n <= 0 || n > testFakeMaxPayload || len(b) < testFakeFooterLen+n {
		return fakeProgramSpec{}, false
	}
	var spec fakeProgramSpec
	if err := json.Unmarshal(b[len(b)-testFakeFooterLen-n:len(b)-testFakeFooterLen], &spec); err != nil {
		return fakeProgramSpec{}, false
	}
	return spec, true
}

func appendTestFakeTrailer(base []byte, spec fakeProgramSpec) []byte {
	payload, err := json.Marshal(spec)
	if err != nil {
		panic(err)
	}
	out := make([]byte, 0, len(base)+len(payload)+testFakeFooterLen)
	out = append(out, base...)
	out = append(out, payload...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(payload)))
	out = append(out, testFakeMagic()...)
	return out
}

func readTestFakeSpec() (fakeProgramSpec, bool) {
	exe, err := os.Executable()
	if err != nil {
		return fakeProgramSpec{}, false
	}
	f, err := os.Open(exe)
	if err != nil {
		return fakeProgramSpec{}, false
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || st.Size() < testFakeFooterLen {
		return fakeProgramSpec{}, false
	}
	var footer [testFakeFooterLen]byte
	if _, err := f.ReadAt(footer[:], st.Size()-testFakeFooterLen); err != nil {
		return fakeProgramSpec{}, false
	}
	if !bytes.Equal(footer[4:], testFakeMagic()) {
		return fakeProgramSpec{}, false
	}
	n := int64(binary.BigEndian.Uint32(footer[:4]))
	if n <= 0 || n > testFakeMaxPayload || st.Size() < testFakeFooterLen+n {
		return fakeProgramSpec{}, false
	}
	payload := make([]byte, n)
	if _, err := f.ReadAt(payload, st.Size()-testFakeFooterLen-n); err != nil {
		return fakeProgramSpec{}, false
	}
	var spec fakeProgramSpec
	if err := json.Unmarshal(payload, &spec); err != nil {
		return fakeProgramSpec{}, false
	}
	return spec, true
}

func maybeRunFakeProgram() {
	spec, ok := readTestFakeSpec()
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
		if mf, err := os.OpenFile(mark, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			if spec.WaitEOF {
				fmt.Fprintf(mf, "%s %s launcher=%s stop_eof=%s\n", spec.Version, strings.Join(os.Args[1:], " "), os.Getenv(launcherEnv), os.Getenv(StopEOFEnv))
			} else {
				fmt.Fprintf(mf, "%s %s launcher=%s\n", spec.Version, strings.Join(os.Args[1:], " "), os.Getenv(launcherEnv))
			}
			_ = mf.Close()
		}
	}
	if spec.SwitchDir != "" && spec.SwitchVersion != "" {
		l := newLayout(spec.SwitchDir, spec.Prog)
		if boot, err := l.load(); err == nil {
			boot.Trial = &BootTrial{Version: spec.SwitchVersion, Generation: 1}
			_ = l.save(boot)
		}
	}
	if spec.WaitEOF {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	os.Exit(spec.Code)
}

func TestMain(m *testing.M) {
	maybeRunFakeProgram()
	if dir := os.Getenv(launchTestEnv); dir != "" {
		os.Exit(runLaunchTest(dir))
	}
	os.Exit(m.Run())
}

func requireFakeProgram(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if _, err := exec.LookPath("sh"); err != nil {
			t.Skip("没有 sh")
		}
	}
}

// fakeProgram 返回一个假的 kiln-runner：version 输出 "kiln-runner v<version>"，其他命令把版本和 KILN_LAUNCHER
// 追加到 $KILN_TEST_MARK，然后以 code 退出。
func fakeProgram(version string, code int) []byte {
	return fakeProgramFor("kiln-runner", version, code)
}

// fakeProgramFor 与 fakeProgram 相同，程序名为 prog。
func fakeProgramFor(prog, version string, code int) []byte {
	return fakeProgramWithSpec(fakeProgramSpec{Prog: prog, Version: version, Code: code})
}

func fakeProgramWithSpec(spec fakeProgramSpec) []byte {
	if runtime.GOOS != "windows" {
		return fmt.Appendf(nil, `#!/bin/sh
if [ "$1" = version ]; then echo "%s v%s"; exit 0; fi
echo "%s $* launcher=$KILN_LAUNCHER" >> "$KILN_TEST_MARK"
exit %d
`, spec.Prog, spec.Version, spec.Version, spec.Code)
	}
	base, err := testSelfBytes()
	if err != nil {
		panic("读取测试二进制失败：" + err.Error())
	}
	return appendTestFakeTrailer(base, spec)
}

// installVersion 把假程序装到 versions/<v>/kiln-runner。
func installVersion(t *testing.T, l layout, v string, code int) {
	t.Helper()
	if err := writeFileAtomic(l.program(v), fakeProgram(v, code), 0o755); err != nil {
		t.Fatal(err)
	}
}

// launchOnce 以子进程运行一次启动器，返回假程序写下的记录（最后一行）和退出码。
func launchOnce(t *testing.T, dir, mark string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), launchTestEnv+"="+dir, "KILN_TEST_MARK="+mark)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(mark)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	_ = out
	return lines[len(lines)-1], code
}

// pkg 构造 npm 包（gzip 的 tar）。
type tarEntry struct {
	name     string
	typ      byte
	data     []byte
	linkname string
}

func makePackage(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	level := gzip.DefaultCompression
	if runtime.GOOS == "windows" {
		level = gzip.NoCompression
	}
	zw, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o755, Size: int64(len(e.data)), Linkname: e.linkname}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if len(e.data) > 0 {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func integrityOf(b []byte) string {
	sum := sha512.Sum512(b)
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

// upEnv 是 Upgrader 的测试环境：数据目录、已安装的布局（current 1.0.0）和进程内的 registry 替身（packument 和 tarball）。
type upEnv struct {
	t   *testing.T
	dir string
	l   layout
	srv *httptest.Server
	// mu 保护下面的 registry 内容（后台下载、查询与测试并发访问）。
	mu    sync.Mutex
	pkgs  map[string][]byte // 路径 → 内容
	extra map[string][]byte // 路径 → 多返回的字节（integrity 不符）
	dists map[string]*npm.Dist
	// latest 是 dist-tags.latest；gone 为真时包不存在（404），status 非 0 时 packument 返回这个状态码。
	latest  string
	gone    bool
	status  int
	queries int
	execs   [][]string
}

func newUpEnv(t *testing.T) *upEnv {
	t.Helper()
	requireFakeProgram(t)
	e := &upEnv{t: t, dir: t.TempDir(), pkgs: map[string][]byte{}, extra: map[string][]byte{}, dists: map[string]*npm.Dist{}}
	e.l = newLayout(e.dir, "kiln-runner")
	installVersion(t, e.l, "1.0.0", 0)
	if err := writeFileAtomic(e.l.launcher(), fakeProgram("1.0.0", 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := e.l.save(&BootState{Current: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if name, ok := strings.CutPrefix(r.URL.Path, "/@"); ok {
			e.packument(w, "@"+name)
			return
		}
		data, ok := e.pkgs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(append(slices.Clone(data), e.extra[r.URL.Path]...))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// packument 返回包 name 的元数据（调用方持有 mu）。
func (e *upEnv) packument(w http.ResponseWriter, name string) {
	e.queries++
	switch {
	case e.status != 0:
		w.WriteHeader(e.status)
		return
	case e.gone:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	versions := map[string]npm.Version{}
	for v, d := range e.dists {
		versions[v] = npm.Version{Name: name, Version: v, Dist: *d}
	}
	_ = json.NewEncoder(w).Encode(npm.Packument{Name: name, DistTags: map[string]string{"latest": e.latest}, Versions: versions})
}

// dist 修改 registry 中 version 的 dist。
func (e *upEnv) dist(version string, f func(d *npm.Dist)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f(e.dists[version])
}

// home 返回测试环境的数据目录（kiln-runner）。
func (e *upEnv) home() *Home { return &Home{Dir: e.dir, Prog: testProgram} }

// upgraderAt 返回本进程版本为 version、经过启动器运行的 Upgrader（exec 被替换为记录）。
func (e *upEnv) upgraderAt(version string, opts ...func(*Common)) *Upgrader {
	var c Common
	for _, o := range opts {
		o(&c)
	}
	u := newUpgraderVersion(e.home(), c.UpgradeEnabled(), slog.New(slog.DiscardHandler), "v"+version, true, nil)
	e.useRegistry(u)
	u.exec = func(argv0 string, argv, _ []string) error {
		e.execs = append(e.execs, argv)
		return errors.New("exec 被测试替换")
	}
	return u
}

// foreground 返回本进程版本为 version、不经过启动器运行（前台 run）的 Upgrader。
func (e *upEnv) foreground(version string) *Upgrader {
	u := newUpgraderVersion(e.home(), true, slog.New(slog.DiscardHandler), "v"+version, false, nil)
	e.useRegistry(u)
	return u
}

// setPkg 设置下载地址 path 的内容（data 为 nil 时删除：下载返回 404）。
func (e *upEnv) setPkg(path string, data []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if data == nil {
		delete(e.pkgs, path)
		return
	}
	e.pkgs[path] = data
}

// useRegistry 让 u 使用 registry 替身（不重试）。
func (e *upEnv) useRegistry(u *Upgrader) {
	u.registry, u.npmOpts = e.srv.URL+"/", []npm.Option{npm.WithRetry(1, 0)}
}

// serve 在 registry 中发布一个版本，返回指令。
func (e *upEnv) serve(version string, data []byte, gen int64) *runnerv1.UpgradeDirective {
	path := "/kiln-runner-" + version + ".tgz"
	e.mu.Lock()
	e.pkgs[path] = data
	e.mu.Unlock()
	return e.serveURL(version, e.srv.URL+path, data, gen)
}

// serveURL 在 registry 中登记一个版本，下载地址是 url（内容 data），返回指令。
func (e *upEnv) serveURL(version, url string, data []byte, gen int64) *runnerv1.UpgradeDirective {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dists[version] = &npm.Dist{Tarball: url, Integrity: integrityOf(data)}
	return &runnerv1.UpgradeDirective{Version: version, Generation: gen}
}

func goodPackage(t *testing.T, version string) []byte {
	t.Helper()
	return makePackage(t, tarEntry{name: "package/package.json", typ: tar.TypeReg, data: []byte(`{}`)},
		tarEntry{name: upgrade.PackageFile("kiln-runner"), typ: tar.TypeReg, data: fakeProgram(version, 0)})
}

// waitState 处理指令直到下载结束（不再是 downloading），返回最后一次 handle 的结果。
func waitState(t *testing.T, u *Upgrader, d *runnerv1.UpgradeDirective) bool {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		drain := u.handle(t.Context(), d)
		st := u.StatusMsg()
		if st.State != upgrade.StateDownloading {
			return drain
		}
		if time.Now().After(deadline) {
			t.Fatal("下载没有结束")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func errTextBusy(program string) error {
	return &os.PathError{Op: "fork/exec", Path: program, Err: busyExecErrno}
}

func runProgramVersion(ctx context.Context, program string) ([]byte, error) {
	return exec.CommandContext(ctx, program, "version").Output()
}

// waitCheck 处理一次指令，等后台的查询结束，返回上报的状态。
func waitCheck(t *testing.T, u *Upgrader, d *runnerv1.RunnerDirectives) *runnerv1.UpgradeStatus {
	t.Helper()
	u.Directives(t.Context(), d)
	deadline := time.Now().Add(20 * time.Second)
	for {
		u.mu.Lock()
		checking := u.checking
		u.mu.Unlock()
		if !checking {
			return u.StatusMsg()
		}
		if time.Now().After(deadline) {
			t.Fatal("查询没有结束")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testProgram 是测试用的程序（与 kiln-runner 同名：假程序和 npm 包都按这个名字生成）。
var testProgram = &Program{
	Name: "kiln-runner", Kind: "ci", DirEnv: "KILN_RUNNER_DIR", DefaultDir: "kiln", LogName: "runner",
	LaunchdLabel: "dev.kiln.runner", SystemdUnit: "kiln-runner", Description: "Kiln runner",
}
