package runnerkit

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/npm"
	"github.com/hewenyu/kilnflow.dev/internal/upgrade"
)

// TestForegroundIntegrityFailure：不经过启动器运行时 integrity 不符记不进失败列表，仍然一直上报这一轮的
// failed（Server 据此结束请求），同一 generation 不再尝试；管理员重新请求时再试。
func TestForegroundIntegrityFailure(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.foreground("1.0.0")
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 1000)
	e.dist("1.1.0", func(d *npm.Dist) { d.Integrity = integrityOf([]byte("other")) })
	waitState(t, u, d)
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || st.Generation != 1000 || len(st.Failed) != 0 {
		t.Fatalf("integrity 不符应上报这一轮的 failed：%+v", st)
	}
	if u.handle(t.Context(), d) || u.StatusMsg().State != upgrade.StateFailed {
		t.Fatalf("同一 generation 不应再尝试：%+v", u.StatusMsg())
	}
	waitState(t, u, &runnerv1.UpgradeDirective{Version: "1.1.0", Generation: 1001})
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || st.Generation != 1001 {
		t.Fatalf("重新请求时应再试一次：%+v", st)
	}
}

// TestIntegrityFailureNotRecorded：经过启动器运行时 integrity 不符、但失败记不进 state.json
// （布局锁打不开）：同样一直上报这一轮的 failed，同一 generation 不再尝试。
func TestIntegrityFailureNotRecorded(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	lockPath := filepath.Join(e.l.dir, bootLockName)
	if err := os.Mkdir(lockPath, 0o755); err != nil { // 锁文件打不开
		t.Fatal(err)
	}
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 1000)
	e.dist("1.1.0", func(d *npm.Dist) { d.Integrity = integrityOf([]byte("other")) })
	waitState(t, u, d)
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || st.Generation != 1000 || len(st.Failed) != 0 {
		t.Fatalf("应上报这一轮的 failed（没有记下失败）：%+v", st)
	}
	if u.handle(t.Context(), d) || u.StatusMsg().State != upgrade.StateFailed {
		t.Fatalf("同一 generation 不应再尝试：%+v", u.StatusMsg())
	}
}

// TestUpgradeFailureKeepsFailed（PLAN #27.6、#27.7）：一轮中任何一步失败（这里是下载 404）
// 都一直上报这一轮的 failed，不论 Server 多久之后才收到（例如一直在执行长任务、没有 Acquire），Server 据此结束请求；
// 同一 generation 不再尝试，即使包恢复了；管理员重新请求（更大的 generation）时立即执行。
func TestUpgradeFailureKeepsFailed(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	data := goodPackage(t, "1.1.0")
	d := e.serve("1.1.0", data, 1000)
	e.setPkg("/kiln-runner-1.1.0.tgz", nil) // 404
	waitState(t, u, d)
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || st.Target != "1.1.0" || st.Generation != 1000 || len(st.Failed) != 0 || st.Error == "" {
		t.Fatalf("下载失败应上报这一轮的 failed（带原因）：%+v", st)
	}
	e.setPkg("/kiln-runner-1.1.0.tgz", data)
	if u.handle(t.Context(), d) {
		t.Fatal("同一 generation 不应再尝试")
	}
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || st.Generation != 1000 {
		t.Fatalf("一直上报这一轮的 failed：%+v", st)
	}
	// 请求结束后 Server 不再下发：失败结果仍然保留（页面显示原因）
	u.handle(t.Context(), nil)
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || st.Generation != 1000 {
		t.Fatalf("撤回指令后仍上报这一轮的 failed：%+v", st)
	}
	if !waitState(t, u, &runnerv1.UpgradeDirective{Version: "1.1.0", Generation: 1001}) || u.StatusMsg().State != upgrade.StateDraining {
		t.Fatalf("管理员重新请求应立即重新下载：%+v", u.StatusMsg())
	}
}

// TestUpgradeRecordedFailureKeepsFailed：上一轮（generation 1000）下载失败，管理员重新请求（1001）后 integrity 不符
// 记入失败列表：一直上报 1001 的 failed，同一 generation 不再尝试。
func TestUpgradeRecordedFailureKeepsFailed(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	data := goodPackage(t, "1.1.0")
	d := e.serve("1.1.0", data, 1000)
	e.setPkg("/kiln-runner-1.1.0.tgz", nil)
	waitState(t, u, d)
	e.dist("1.1.0", func(d *npm.Dist) { d.Integrity = integrityOf([]byte("other")) })
	e.setPkg("/kiln-runner-1.1.0.tgz", data)
	retry := &runnerv1.UpgradeDirective{Version: "1.1.0", Generation: 1001}
	waitState(t, u, retry)
	st := u.StatusMsg()
	if st.State != upgrade.StateFailed || st.Generation != 1001 || !slices.ContainsFunc(st.Failed, func(f *runnerv1.FailedVersion) bool {
		return f.Version == "1.1.0" && f.Generation == 1001
	}) {
		t.Fatalf("记入失败列表的失败应一直上报 failed：%+v", st)
	}
	if u.handle(t.Context(), retry) || u.StatusMsg().State != upgrade.StateFailed {
		t.Fatalf("同一 generation 不应再尝试：%+v", u.StatusMsg())
	}
}

// TestUpgradeRejectsBadPackages（U1、威胁模型）：integrity、大小不符，路径穿越、符号链接、硬链接、目录、空文件、
// 版本不符的包都不会替换现有程序；路径穿越的条目不会写到任何地方。
func TestUpgradeRejectsBadPackages(t *testing.T) {
	t.Parallel()
	good := fakeProgram("1.1.0", 0)
	cases := []struct {
		name   string
		data   func(t *testing.T) []byte
		mutate func(e *upEnv)
		final  bool // 是否记入失败（同一 generation 不再重试）
	}{
		{
			name: "integrity 不符", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "1.1.0") },
			mutate: func(e *upEnv) { e.dist("1.1.0", func(d *npm.Dist) { d.Integrity = integrityOf([]byte("other")) }) }, final: true,
		},
		{
			name: "多出字节", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "1.1.0") },
			mutate: func(e *upEnv) { e.mu.Lock(); e.extra["/kiln-runner-1.1.0.tgz"] = []byte("x"); e.mu.Unlock() }, final: true,
		},
		{name: "路径穿越", data: func(t *testing.T) []byte {
			t.Helper()
			return makePackage(t, tarEntry{name: "package/../../evil", typ: tar.TypeReg, data: []byte("x")},
				tarEntry{name: "../evil2", typ: tar.TypeReg, data: []byte("x")})
		}, final: true},
		{name: "符号链接", data: func(t *testing.T) []byte {
			t.Helper()
			return makePackage(t, tarEntry{name: upgrade.PackageFile("kiln-runner"), typ: tar.TypeSymlink, linkname: "/bin/sh"})
		}, final: true},
		{name: "硬链接", data: func(t *testing.T) []byte {
			t.Helper()
			return makePackage(t, tarEntry{name: "package/x", typ: tar.TypeReg, data: good},
				tarEntry{name: upgrade.PackageFile("kiln-runner"), typ: tar.TypeLink, linkname: "package/x"})
		}, final: true},
		{name: "同名目录", data: func(t *testing.T) []byte {
			t.Helper()
			return makePackage(t, tarEntry{name: upgrade.PackageFile("kiln-runner"), typ: tar.TypeDir})
		}, final: true},
		{name: "有内容的非普通文件（连续文件类型）", data: func(t *testing.T) []byte {
			t.Helper()
			return makePackage(t, tarEntry{name: upgrade.PackageFile("kiln-runner"), typ: tar.TypeCont, data: good})
		}, final: true},
		{name: "版本不符", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "6.6.6") }, final: true},
		{
			name: "下载失败（404）", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "1.1.0") },
			mutate: func(e *upEnv) { e.dist("1.1.0", func(d *npm.Dist) { d.Tarball += ".missing" }) },
		},
		{
			name: "registry 中没有这个版本", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "1.1.0") },
			mutate: func(e *upEnv) { e.mu.Lock(); delete(e.dists, "1.1.0"); e.mu.Unlock() },
		},
		{
			name: "integrity 不是 sha512", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "1.1.0") },
			mutate: func(e *upEnv) { e.dist("1.1.0", func(d *npm.Dist) { d.Integrity = "sha1-abc" }) },
		},
		{
			name: "registry 出错", data: func(t *testing.T) []byte { t.Helper(); return goodPackage(t, "1.1.0") },
			mutate: func(e *upEnv) { e.mu.Lock(); e.status = http.StatusInternalServerError; e.mu.Unlock() },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newUpEnv(t)
			u := e.upgraderAt("1.0.0")
			d := e.serve("1.1.0", tc.data(t), 3)
			if tc.mutate != nil {
				tc.mutate(e)
			}
			if waitState(t, u, d) {
				t.Fatal("坏的包不应进入排空")
			}
			if s := u.StatusMsg(); s.State != upgrade.StateFailed || s.Error == "" {
				t.Fatalf("应上报失败：%+v", s)
			}
			if e.l.usable("1.1.0") {
				t.Fatal("坏的包不应装成版本")
			}
			for _, p := range []string{filepath.Join(e.dir, "evil"), filepath.Join(filepath.Dir(e.dir), "evil2"), filepath.Join(e.dir, binDirName, "evil")} {
				if _, err := os.Stat(p); err == nil {
					t.Fatalf("路径穿越写出了 %s", p)
				}
			}
			st, _ := e.l.load()
			if got := st.failedAt("1.1.0", 3); got != tc.final {
				t.Fatalf("记入失败 = %v，想要 %v（%+v）", got, tc.final, st.Failed)
			}
			if st.Current != "1.0.0" || st.Trial != nil {
				t.Fatalf("现有程序不应受影响：%+v", st)
			}
			if tc.final {
				// 同一 generation 不再下载；generation 变大后重新下载
				if u.handle(t.Context(), d); u.StatusMsg().State != upgrade.StateFailed {
					t.Fatalf("同一 generation 不应重试：%+v", u.StatusMsg())
				}
				e.mu.Lock()
				delete(e.extra, "/kiln-runner-1.1.0.tgz")
				e.mu.Unlock()
				d = e.serve("1.1.0", goodPackage(t, "1.1.0"), 4)
				if !waitState(t, u, d) {
					t.Fatalf("generation 变大后应重新下载：%+v", u.StatusMsg())
				}
			}
		})
	}
}

// TestUpgradeRetriesBusyProgram：刚解出的程序暂时不能执行（ETXTBSY）时等一会儿再核对，重试次数用完之前成功就照常完成。
func TestUpgradeRetriesBusyProgram(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	staged := e.l.programIn(e.l.stagingDir("1.1.0"))
	var runs atomic.Int32
	u.runVersion = func(ctx context.Context, program string) ([]byte, error) {
		if program == staged && runs.Add(1) <= versionBusyRetries {
			return nil, errTextBusy(program)
		}
		return runProgramVersion(ctx, program)
	}
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 4)
	if !waitState(t, u, d) || u.StatusMsg().State != upgrade.StateDraining {
		t.Fatalf("程序暂时不能执行时应重试后完成核对：%+v", u.StatusMsg())
	}
	if got := runs.Load(); got != versionBusyRetries+1 {
		t.Fatalf("核对运行了 %d 次，想要 %d 次", got, versionBusyRetries+1)
	}
}

// TestUpgradeBusyProgramNotRecordedAsBadPackage：程序一直暂时不能执行时这一轮失败，但不把这个版本记成内容不符的包；
// 下一轮照常下载、核对。
func TestUpgradeBusyProgramNotRecordedAsBadPackage(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	staged := e.l.programIn(e.l.stagingDir("1.1.0"))
	var busy atomic.Bool
	busy.Store(true)
	u.runVersion = func(ctx context.Context, program string) ([]byte, error) {
		if program == staged && busy.Load() {
			return nil, errTextBusy(program)
		}
		return runProgramVersion(ctx, program)
	}
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 3)
	if waitState(t, u, d) {
		t.Fatal("核对没有完成不应进入排空")
	}
	s := u.StatusMsg()
	if s.State != upgrade.StateFailed || !strings.Contains(s.Error, busyExecErrno.Error()) {
		t.Fatalf("应上报这一轮失败和暂时的原因：%+v", s)
	}
	if strings.Contains(s.Error, errIntegrity.Error()) {
		t.Fatalf("暂时不能执行不是内容不符：%s", s.Error)
	}
	if st, _ := e.l.load(); st.failedAt("1.1.0", 3) {
		t.Fatalf("暂时不能执行不应记入失败的版本：%+v", st.Failed)
	}
	if e.l.usable("1.1.0") {
		t.Fatal("没有核对通过的程序不应装成版本")
	}
	busy.Store(false)
	d = e.serve("1.1.0", goodPackage(t, "1.1.0"), 4)
	if !waitState(t, u, d) {
		t.Fatalf("下一轮应照常下载、核对：%+v", u.StatusMsg())
	}
}

// TestUpgradeCrashLeftovers（崩溃点）：下载、解包中崩溃留下的 bin/tmp（包括其中的解包目录）在启动、持有数据目录锁之后清掉；
// rename 完成、写 state.json 之前崩溃时目录已存在且 version 正确，直接复用。
func TestUpgradeCrashLeftovers(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	for _, p := range []string{filepath.Join(e.l.tmpDir(), "partial"), filepath.Join(e.l.stagingDir("1.1.0"), "kiln-runner")} {
		if err := writeFileAtomic(p, []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	installVersion(t, e.l, "1.1.0", 0) // 上一次已经 rename 完成
	u := e.upgraderAt("1.0.0")
	// 构造时不清理（还没有持有数据目录锁，可能是因为锁冲突就要退出的第二个实例，独立审查发现）
	if _, err := os.Stat(e.l.stagingDir("1.1.0")); err != nil {
		t.Fatalf("没有持有锁之前不应清理：%v", err)
	}
	u.Cleanup()
	for _, p := range []string{e.l.tmpDir(), e.l.stagingDir("1.1.0")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s 应已清掉", p)
		}
	}
	d := &runnerv1.UpgradeDirective{Version: "1.1.0", Generation: 1} // registry 中没有这个版本：不能下载
	if !waitState(t, u, d) {
		t.Fatalf("已经装好的版本应直接复用（不下载）：%+v", u.StatusMsg())
	}
}

// TestUpgradeTmpLikeVersion（独立审查发现）：版本名以 .tmp 结尾（合法的预发布版本）时，启动清理不会把它当成解包残留
// 删掉：解包目录在 bin/tmp 下，与 versions/ 中的版本目录分开。
func TestUpgradeTmpLikeVersion(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	const v = "1.1.0-rc.tmp"
	if !upgrade.Valid(v) {
		t.Fatalf("%s 应是合法版本", v)
	}
	u := e.upgraderAt("1.0.0")
	d := e.serve(v, goodPackage(t, v), 1)
	if !waitState(t, u, d) {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	var st *BootState
	u.exec = func(string, []string, []string) error {
		st, _ = e.l.load()
		return errors.New("exec 被测试替换")
	}
	_ = u.SwitchTo()
	if st == nil || st.Trial == nil || st.Trial.Version != v {
		t.Fatalf("exec 前应写 trial：%+v", st)
	}
	if err := e.l.save(st); err != nil {
		t.Fatal(err)
	}
	nu := e.upgraderAt(v)
	nu.Cleanup() // 新版本启动（Run 持有数据目录锁之后）：清理残留，不能删掉名字像临时目录的版本
	if !e.l.usable(v) {
		t.Fatalf("启动清理删掉了版本 %s", v)
	}
	if err := nu.Confirm(); err != nil {
		t.Fatal(err)
	}
	st, _ = e.l.load()
	d2, err := chooseBoot(*st, e.l.usable)
	if err != nil || d2.Version != v {
		t.Fatalf("确认后下次启动 %q（%v），想要 %s", d2.Version, err, v)
	}
}

// TestUpgradeVersionLenMatchesLauncher（独立审查发现）：升级接受的版本号启动器都认（同一个长度上限），
// 超过上限的版本号在 Server 和下载之前就被拒绝，不会写进 trial。
func TestUpgradeVersionLenMatchesLauncher(t *testing.T) {
	t.Parallel()
	l := newLayout(t.TempDir(), "kiln-runner")
	ok := "1.1.0-alpha." + strings.Repeat("a", upgrade.MaxVersionLen-len("1.1.0-alpha."))
	tooLong := ok + "a"
	if !upgrade.Valid(ok) || !l.isLocalName(ok) {
		t.Fatalf("%d 个字符的版本号应合法且启动器认：%v %v", len(ok), upgrade.Valid(ok), l.isLocalName(ok))
	}
	if upgrade.Valid(tooLong) {
		t.Fatalf("%d 个字符的版本号应不合法", len(tooLong))
	}
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	d := e.serve(tooLong, goodPackage(t, tooLong), 1)
	if u.handle(t.Context(), d) || u.StatusMsg().State != upgrade.StateFailed {
		t.Fatalf("超长的版本号应拒绝：%+v", u.StatusMsg())
	}
}

func TestUpgraderResolveRejectsHTTPSDowngrade(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")

	var plainHits atomic.Int32
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(plainSrv.Close)

	crossTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(crossTLS.Close)

	var tarballURL string
	regTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":      u.pkg,
			"dist-tags": map[string]string{"latest": "1.1.0"},
			"versions": map[string]any{
				"1.1.0": map[string]any{
					"version": "1.1.0",
					"dist": map[string]string{
						"tarball":   tarballURL,
						"integrity": "sha512-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA==",
					},
				},
			},
		})
	}))
	t.Cleanup(regTLS.Close)

	u.client = regTLS.Client()
	u.npmOpts = []npm.Option{npm.WithHTTPClient(regTLS.Client()), npm.WithRetry(1, time.Millisecond)}

	tarballURL = plainSrv.URL + "/pkg.tgz"
	if err := u.prepare(t.Context(), "1.1.0", regTLS.URL); err == nil || !strings.Contains(err.Error(), "降级") {
		t.Fatalf("HTTPS registry 返回 HTTP tarball 应拒绝，实际：%v", err)
	}
	if plainHits.Load() != 0 {
		t.Fatalf("降级被拒后不应向明文地址发起请求：%d 次", plainHits.Load())
	}

	tarballURL = crossTLS.URL + "/pkg.tgz"
	dist, err := u.resolve(t.Context(), "1.1.0", regTLS.URL)
	if err != nil {
		t.Fatalf("跨主机 HTTPS tarball 应允许，实际：%v", err)
	}
	if dist.Tarball != tarballURL {
		t.Fatalf("dist.Tarball = %q，期望 %q", dist.Tarball, tarballURL)
	}
}

func TestUpgraderFailedGenerationDoesNotPolluteTarget(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	u.mu.Lock()
	u.target, u.targetGen = "1.1.0", 2
	u.failedGen = 1
	u.mu.Unlock()

	if drain := u.handle(t.Context(), &runnerv1.UpgradeDirective{Version: "1.0.1", Generation: 1}); drain {
		t.Fatal("已失败的 generation 不应触发 drain")
	}
	u.mu.Lock()
	gotTarget, gotGen := u.target, u.targetGen
	u.mu.Unlock()
	if gotTarget != "1.1.0" || gotGen != 2 {
		t.Fatalf("过期 generation 污染了 target：got=(%q, %d)，期望 (1.1.0, 2)", gotTarget, gotGen)
	}
}

func TestUpgraderPrepareProtectsActiveVersionDir(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)
	installVersion(t, e.l, "1.1.0", 0)
	if err := e.l.save(&BootState{Current: "1.0.0", Previous: "1.1.0"}); err != nil {
		t.Fatal(err)
	}

	u := e.upgraderAt("1.0.0")
	finalBin := e.l.program("1.1.0")
	u.runVersion = func(_ context.Context, program string) ([]byte, error) {
		if program == finalBin {
			return nil, errors.New("transient check failure")
		}
		return []byte("kiln-runner v1.1.0\n"), nil
	}

	err := u.prepare(t.Context(), "1.1.0", e.srv.URL)
	if err == nil || !strings.Contains(err.Error(), "拒绝删除既有目录") {
		t.Fatalf("在用/可回滚版本目录校验瞬时失败时应拒绝删除，实际：%v", err)
	}
	if _, statErr := os.Stat(finalBin); statErr != nil {
		t.Fatalf("受保护版本目录被误删：%v", statErr)
	}
}
