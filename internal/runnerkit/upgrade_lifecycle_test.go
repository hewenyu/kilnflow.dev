package runnerkit

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/npm"
	"github.com/hewenyu/kilnflow.dev/internal/upgrade"
)

// TestUpgradeSwitchAndConfirm（U2、U4）：下载核对 → 排空 → 写 trial 后 exec 启动器；新版本第一次 Acquire 成功后确认，
// current / previous 前移、清掉其他版本目录。
func TestUpgradeSwitchAndConfirm(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	installVersion(t, e.l, "0.5.0", 0) // 不在 current / previous 中的旧版本，确认后删除
	u := e.upgraderAt("1.0.0")
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 4)
	if !waitState(t, u, d) || u.StatusMsg().State != upgrade.StateDraining {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	if err := u.SwitchTo(); err == nil {
		t.Fatal("exec 被替换为失败，switchTo 应返回错误")
	}
	if len(e.execs) != 1 || e.execs[0][0] != e.l.launcher() || e.execs[0][1] != "launch" {
		t.Fatalf("应 exec 启动器：%v", e.execs)
	}
	// exec 失败时撤销 trial
	if st, _ := e.l.load(); st.Trial != nil {
		t.Fatalf("exec 失败后应撤销 trial：%+v", st.Trial)
	}
	// exec 时 trial 已经落盘（exec 成功不会返回：在 exec 中取下状态，模拟进程被替换）
	var st *BootState
	u.exec = func(string, []string, []string) error {
		st, _ = e.l.load()
		return errors.New("exec 被测试替换")
	}
	_ = u.SwitchTo()
	if st == nil || st.Trial == nil || st.Trial.Version != "1.1.0" || st.Trial.Generation != 4 {
		t.Fatalf("exec 前应写 trial：%+v", st)
	}
	st.Trial.Boots = 1 // 启动器计了一次
	if err := e.l.save(st); err != nil {
		t.Fatal(err)
	}
	nu := e.upgraderAt("1.1.0")
	if !nu.Trial() || nu.handle(t.Context(), d) {
		t.Fatal("新版本确认前是试用状态，不处理指令")
	}
	if err := nu.Confirm(); err != nil {
		t.Fatal(err)
	}
	st, _ = e.l.load()
	if st.Current != "1.1.0" || st.Previous != "1.0.0" || st.Trial != nil || nu.Trial() {
		t.Fatalf("确认后：%+v", st)
	}
	if _, err := os.Stat(e.l.versionDir("0.5.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("确认后应删除其他版本目录：%v", err)
	}
	if !e.l.usable("1.0.0") || !e.l.usable("1.1.0") {
		t.Error("current 和 previous 应保留")
	}
	if s := nu.StatusMsg(); s.State != upgrade.StateConfirmed || s.Current != "1.1.0" || s.Previous != "1.0.0" || !s.Launcher {
		t.Errorf("上报的状态：%+v", s)
	}
}

// TestUpgradeWithdrawn（独立审查发现）：下载好、排空中的版本的指令被撤回（没有指令，或者指令是当前版本，例如单台指定为
// 当前版本）时不再排空、改回 idle，Server 据此让出逐台推进的名额；再次下发时直接排空（已经下载好，不再下载）。
func TestUpgradeWithdrawn(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)
	if !waitState(t, u, d) {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	for _, w := range []*runnerv1.UpgradeDirective{nil, {Version: "1.0.0", Generation: 2}} {
		if u.handle(t.Context(), w) {
			t.Fatal("指令撤回后不应排空")
		}
		if st := u.StatusMsg(); st.State != upgrade.StateIdle || st.Target != "" {
			t.Fatalf("指令撤回后应改回 idle：%+v", st)
		}
		if !u.handle(t.Context(), d) || u.StatusMsg().State != upgrade.StateDraining {
			t.Fatalf("再次下发时应直接排空：%+v", u.StatusMsg())
		}
	}
	e.setPkg("/kiln-runner-1.1.0.tgz", nil) // 不应再下载
	if !u.handle(t.Context(), d) {
		t.Fatal("已经下载好的版本应直接排空")
	}
}

// TestUpgradeReadyUsesLatestGeneration（U3）：已经下载好的版本被新一轮指令（generation 更大）复用时，
// trial 和回滚后的失败记录用新一轮的 generation，同一条指令不会再试一次回滚过的版本。
func TestUpgradeReadyUsesLatestGeneration(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	d1 := e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)
	if !waitState(t, u, d1) {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	u.handle(t.Context(), nil) // 撤回（例如暂停）
	d2 := e.serve("1.1.0", goodPackage(t, "1.1.0"), 2)
	if !u.handle(t.Context(), d2) {
		t.Fatalf("已经下载好的版本应直接排空：%+v", u.StatusMsg())
	}
	var written *BootState // exec 启动器时磁盘上的启动状态（exec 被替换为失败后 trial 会撤销）
	u.exec = func(string, []string, []string) error {
		st, err := e.l.load()
		if err != nil {
			t.Error(err)
		}
		written = st
		return errors.New("exec 被测试替换")
	}
	_ = u.SwitchTo()
	if written == nil || written.Trial == nil || written.Trial.Generation != 2 {
		t.Fatalf("切换时写的 trial 应是 generation 2：%+v", written)
	}
	st := *written
	// 启动器三次启动都没有确认，回滚
	for range maxTrialBoots + 1 {
		dec, err := chooseBoot(st, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		st = *dec.State
	}
	if st.Trial != nil || !st.failedAt("1.1.0", 2) {
		t.Fatalf("回滚后应记下 generation 2 的失败：%+v", st)
	}
	if err := e.l.save(&st); err != nil {
		t.Fatal(err)
	}
	u2 := e.upgraderAt("1.0.0")
	if u2.handle(t.Context(), d2) {
		t.Fatalf("同一 generation 的指令不应再试回滚过的版本：%+v", u2.StatusMsg())
	}
}

// TestUpgradeStaleDownloadKeepsDrainTarget（U3）：已下载 1.1.0 后目标改为 1.2.0（后台慢慢下载），
// 下载完成前又改回 1.1.0（generation 3）并开始排空；旧的 1.2.0 下载完成时不能替换排空目标，切换写的是 1.1.0 / 3，
// 1.1.0 的目录也不会被清理。
func TestUpgradeStaleDownloadKeepsDrainTarget(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	if !waitState(t, u, e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)) {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	gate, entered := make(chan struct{}), make(chan struct{})
	slowPkg := goodPackage(t, "1.2.0")
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-gate
		_, _ = w.Write(slowPkg)
	}))
	t.Cleanup(slow.Close)
	d12 := e.serveURL("1.2.0", slow.URL+"/p.tgz", slowPkg, 2)
	if u.handle(t.Context(), d12) {
		t.Fatal("还没下载好的版本不应排空")
	}
	<-entered
	if !u.handle(t.Context(), &runnerv1.UpgradeDirective{Version: "1.1.0", Generation: 3}) {
		t.Fatalf("改回已下载好的版本应直接排空：%+v", u.StatusMsg())
	}
	close(gate)
	deadline := time.Now().Add(20 * time.Second)
	for {
		u.mu.Lock()
		busy := u.busy
		u.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("下载没有结束")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := u.StatusMsg(); st.State != upgrade.StateDraining || st.Target != "1.1.0" {
		t.Fatalf("旧下载完成后排空目标应仍是 1.1.0：%+v", st)
	}
	var written *BootState
	u.exec = func(string, []string, []string) error {
		written, _ = e.l.load()
		return errors.New("exec 被测试替换")
	}
	_ = u.SwitchTo()
	if written == nil || written.Trial == nil || *written.Trial != (BootTrial{Version: "1.1.0", Generation: 3}) {
		t.Fatalf("切换写的 trial 应是 1.1.0 / generation 3：%+v", written)
	}
	if !e.l.usable("1.1.0") {
		t.Fatal("排空目标 1.1.0 的目录被删掉了")
	}
}

// TestServiceInstallDuringDownload（U2）：经过启动器运行的 1.0.0 正在后台下载 1.1.0 时执行
// service install 安装 1.2.0；下载完成后的清理按磁盘上的 state.json 保留刚安装的 current，旧进程之后也不在它上面切换。
func TestServiceInstallDuringDownload(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	gate, entered := make(chan struct{}), make(chan struct{})
	pkg := goodPackage(t, "1.1.0")
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-gate
		_, _ = w.Write(pkg)
	}))
	t.Cleanup(slow.Close)
	d := e.serveURL("1.1.0", slow.URL+"/p.tgz", pkg, 1)
	u.handle(t.Context(), d)
	<-entered
	exe := filepath.Join(t.TempDir(), "kiln-runner")
	if err := os.WriteFile(exe, fakeProgram("1.2.0", 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := installLayout(e.dir, "kiln-runner", exe, "v1.2.0"); err != nil {
		t.Fatal(err)
	}
	close(gate)
	if !waitState(t, u, d) {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	st, err := e.l.load()
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := chooseBoot(*st, e.l.usable); err != nil || dec.Version != "1.2.0" {
		t.Fatalf("服务应启动刚安装的 1.2.0：%+v %v（state %+v）", dec, err, st)
	}
	if err := u.SwitchTo(); err == nil || len(e.execs) != 0 {
		t.Fatalf("启动状态被 service install 改过后不应切换：%v %v", err, e.execs)
	}
	if st2, _ := e.l.load(); st2 == nil || st2.Trial != nil || st2.Current != "1.2.0" {
		t.Fatalf("不应在刚安装的版本上写 trial：%+v", st2)
	}
}

// TestServiceInstallThenFailureRecorded：service install 写好了布局但没能重启服务（服务文件写不了），
// 旧进程接着下载、integrity 不符记入失败（会把 state.json 重新读进来），retry 后下载成功：仍按本进程启动时的
// current / previous 判断布局被改过，不在刚安装的版本上切换到旧目标。
func TestServiceInstallThenFailureRecorded(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	exe := filepath.Join(t.TempDir(), "kiln-runner")
	if err := os.WriteFile(exe, fakeProgram("1.2.0", 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := installLayout(e.dir, "kiln-runner", exe, "v1.2.0"); err != nil {
		t.Fatal(err)
	}
	bad := e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)
	e.dist("1.1.0", func(d *npm.Dist) { d.Integrity = integrityOf([]byte("other")) })
	waitState(t, u, bad)
	if st := u.StatusMsg(); st.State != upgrade.StateFailed || len(st.Failed) != 1 {
		t.Fatalf("integrity 不符应记入失败：%+v", st)
	}
	if !waitState(t, u, e.serve("1.1.0", goodPackage(t, "1.1.0"), 2)) {
		t.Fatalf("retry 后下载核对应排空：%+v", u.StatusMsg())
	}
	if err := u.SwitchTo(); err == nil || len(e.execs) != 0 {
		t.Fatalf("布局被 service install 改过后不应切换：%v %v", err, e.execs)
	}
	if st, err := e.l.load(); err != nil || st.Current != "1.2.0" || st.Trial != nil {
		t.Fatalf("应保留 service install 写下的状态：%+v %v", st, err)
	}
}

// TestConfirmAfterServiceInstall：试用中的新版本确认之前执行了 service install（清掉 trial、换了
// current）：不确认、不覆盖安装写下的状态，本进程照常运行（不再按试用处理）。
func TestConfirmAfterServiceInstall(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	installVersion(t, e.l, "1.1.0", 0)
	if err := e.l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Boots: 1, Generation: 1}}); err != nil {
		t.Fatal(err)
	}
	u := e.upgraderAt("1.1.0")
	if !u.Trial() {
		t.Fatal("应是试用版本")
	}
	exe := filepath.Join(t.TempDir(), "kiln-runner")
	if err := os.WriteFile(exe, fakeProgram("1.2.0", 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := installLayout(e.dir, "kiln-runner", exe, "v1.2.0"); err != nil {
		t.Fatal(err)
	}
	if err := u.Confirm(); err != nil || u.Trial() {
		t.Fatalf("不应确认，也不应再按试用处理：%v trial=%v", err, u.Trial())
	}
	st, err := e.l.load()
	if err != nil || st.Current != "1.2.0" || st.Previous != "1.0.0" || st.Trial != nil {
		t.Fatalf("应保留 service install 写下的状态：%+v %v", st, err)
	}
	if !e.l.usable("1.1.0") {
		t.Fatal("不确认时不应清理版本")
	}
}

// TestFallbackThenUpgradeKeepsPrevious（U2）：current 启动不了、启动器改为启动 previous（0.9.0）后
// 再升级到 1.1.0 并确认：previous 是实际运行过的 0.9.0，它的目录不会被清理。
func TestFallbackThenUpgradeKeepsPrevious(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	installVersion(t, e.l, "0.9.0", 0)
	if err := os.Remove(e.l.program("1.0.0")); err != nil {
		t.Fatal(err)
	}
	dec, err := chooseBoot(BootState{Current: "1.0.0", Previous: "0.9.0"}, e.l.usable)
	if err != nil || dec.Version != "0.9.0" || !dec.Changed || dec.State.Current != "0.9.0" || dec.State.Previous != "" {
		t.Fatalf("应启动 previous 并把它记为 current：%+v %+v %v", dec, dec.State, err)
	}
	if err := e.l.save(dec.State); err != nil {
		t.Fatal(err)
	}
	u := e.upgraderAt("0.9.0")
	if !waitState(t, u, e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)) {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	var written *BootState // exec 启动器时的启动状态（exec 被替换为失败后 trial 会撤销，这里写回，模拟切换成功）
	u.exec = func(string, []string, []string) error {
		written, _ = e.l.load()
		return errors.New("exec 被测试替换")
	}
	_ = u.SwitchTo()
	if written == nil || written.Trial == nil {
		t.Fatalf("切换时应写 trial：%+v", written)
	}
	if err := e.l.save(written); err != nil {
		t.Fatal(err)
	}
	u2 := e.upgraderAt("1.1.0")
	if err := u2.Confirm(); err != nil {
		t.Fatal(err)
	}
	st, err := e.l.load()
	if err != nil || st.Current != "1.1.0" || st.Previous != "0.9.0" {
		t.Fatalf("确认后 previous 应是实际运行过的 0.9.0：%+v %v", st, err)
	}
	if !e.l.usable("0.9.0") {
		t.Fatal("0.9.0 被清理了")
	}
}

// TestUpgradeManual：没有经过启动器（前台 run）或本地关闭了自动升级时不切换，上报需要手动升级。
func TestUpgradeManual(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 1)
	fg := newUpgraderVersion(e.home(), true, slog.New(slog.DiscardHandler), "v1.0.0", false, nil)
	e.useRegistry(fg)
	if waitState(t, fg, d) {
		t.Fatal("前台运行不应排空")
	}
	if !fg.handle(t.Context(), d) && fg.StatusMsg().State != upgrade.StateManual {
		t.Fatalf("前台运行应上报需要手动升级：%+v", fg.StatusMsg())
	}
	off := false
	dis := e.upgraderAt("1.0.0", func(c *Common) { c.Upgrade = &off })
	if dis.handle(t.Context(), d) || dis.StatusMsg().State != upgrade.StateManual {
		t.Fatalf("upgrade = false 时应上报需要手动升级：%+v", dis.StatusMsg())
	}
}

// TestUpgradePrunesDownloads（独立审查发现）：目标换了几次、一直不切换（前台运行只下载、上报需要手动升级）时，之前下载的
// 版本在下一次下载完成时删掉，只保留本进程的版本和最新下载好的版本，磁盘占用有上限。
func TestUpgradePrunesDownloads(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.foreground("1.0.0")
	for i, v := range []string{"1.1.0", "1.2.0", "1.3.0", "1.4.0"} {
		waitState(t, u, e.serve(v, goodPackage(t, v), int64(i+1)))
	}
	entries, err := os.ReadDir(e.l.versionsRoot())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, en := range entries {
		got = append(got, en.Name())
	}
	if want := []string{"1.0.0", "1.4.0"}; !slices.Equal(got, want) {
		t.Fatalf("保留的版本 %v，想要 %v", got, want)
	}
}

// TestUpgradeForegroundKeepsBootVersions（U2）：不经过启动器运行（前台 run）时下载完成后的清理也保留
// 磁盘上 state.json 引用的 current、previous、trial，服务的启动器照常能启动；state.json 读不出时一个版本也不删。
func TestUpgradeForegroundKeepsBootVersions(t *testing.T) {
	t.Parallel()
	t.Run("保留启动状态中的版本", func(t *testing.T) {
		t.Parallel()
		e := newUpEnv(t)
		installVersion(t, e.l, "0.9.0", 0)
		installVersion(t, e.l, "0.8.0", 0)
		installVersion(t, e.l, "1.0.5", 0)
		boot := BootState{Current: "1.0.0", Previous: "0.9.0", Trial: &BootTrial{Version: "1.0.5", Generation: 1}}
		if err := e.l.save(&boot); err != nil {
			t.Fatal(err)
		}
		u := e.foreground("1.1.0")
		waitState(t, u, e.serve("1.2.0", goodPackage(t, "1.2.0"), 1))
		for _, v := range []string{"1.0.0", "0.9.0", "1.0.5", "1.2.0"} {
			if !e.l.usable(v) {
				t.Errorf("版本 %s 被删掉了", v)
			}
		}
		if e.l.usable("0.8.0") {
			t.Error("没有引用的旧版本应删掉")
		}
		boot.Trial = nil
		if dec, err := chooseBoot(boot, e.l.usable); err != nil || dec.Version != "1.0.0" {
			t.Fatalf("服务应照常启动 current：%+v %v", dec, err)
		}
	})
	t.Run("读不出启动状态时不删", func(t *testing.T) {
		t.Parallel()
		e := newUpEnv(t)
		installVersion(t, e.l, "0.9.0", 0)
		if err := os.WriteFile(e.l.statePath(), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		u := e.foreground("1.1.0")
		waitState(t, u, e.serve("1.2.0", goodPackage(t, "1.2.0"), 1))
		for _, v := range []string{"1.0.0", "0.9.0", "1.2.0"} {
			if !e.l.usable(v) {
				t.Errorf("版本 %s 被删掉了", v)
			}
		}
	})
}

// TestUpgradeCheckLatest（PLAN #27.12）：Runner 查询自己的包的 dist-tags.latest 并上报；只认正式版本；包不存在时说明
// 暂无升级包；registry 出错时保留上一次查到的 latest 并上报错误；检查序号、registry 变了时立即重新查询，否则按间隔。
func TestUpgradeCheckLatest(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := e.upgraderAt("1.0.0")
	reg := e.srv.URL + "/"
	queries := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.queries
	}
	set := func(f func()) {
		e.mu.Lock()
		defer e.mu.Unlock()
		f()
	}
	set(func() { e.latest = "1.2.0" })
	st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 2})
	if st.Latest != "1.2.0" || st.CheckError != "" || st.CheckedAt == 0 || st.CheckSeq != 2 || st.Package != u.pkg ||
		!strings.HasPrefix(st.Package, "@yuebanlaosiji/kilnflow-runner-") {
		t.Fatalf("应上报查到的 latest：%+v", st)
	}
	if st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 2}); queries() != 1 || st.Latest != "1.2.0" {
		t.Fatalf("间隔之内不应重新查询：%d 次", queries())
	}
	// 管理员点了检查更新：预发布不算
	set(func() { e.latest = "1.3.0-rc.1" })
	if st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 3}); st.Latest != "" ||
		!strings.Contains(st.CheckError, "不是正式版本") || st.CheckSeq != 3 {
		t.Fatalf("latest 是预发布时不应作为最新版本：%+v", st)
	}
	set(func() { e.latest, e.gone = "1.2.0", true })
	if st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 4}); st.Latest != "" ||
		!strings.Contains(st.CheckError, "暂无升级包") {
		t.Fatalf("包不存在：%+v", st)
	}
	set(func() { e.gone = false })
	if st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 5}); st.Latest != "1.2.0" || st.CheckError != "" {
		t.Fatalf("恢复：%+v", st)
	}
	set(func() { e.status = http.StatusBadGateway })
	checkedAt := u.StatusMsg().CheckedAt
	if st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 6}); st.Latest != "1.2.0" ||
		st.CheckError == "" || st.CheckedAt != checkedAt {
		t.Fatalf("registry 出错时应保留上一次的 latest 和成功时间并上报错误：%+v", st)
	}
	// 失败后按较短的间隔重试；registry 变了立即查询（空表示官方 registry，这里换成同一个替身的另一种写法）
	n := queries()
	u.mu.Lock()
	u.lastCheck = time.Now().Add(-checkRetryInterval)
	u.mu.Unlock()
	waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: reg, UpgradeCheck: 6})
	if queries() != n+1 {
		t.Fatalf("失败后到了重试间隔应重新查询：%d 次", queries()-n)
	}
	set(func() { e.status = 0 })
	if st := waitCheck(t, u, &runnerv1.RunnerDirectives{UpgradeRegistry: e.srv.URL, UpgradeCheck: 6}); queries() != n+2 || st.CheckError != "" {
		t.Fatalf("registry 变了应立即查询：%d 次 %+v", queries()-n, st)
	}
	if u.registry != e.srv.URL {
		t.Fatalf("下载应使用下发的 registry：%s", u.registry)
	}
	def := e.upgraderAt("1.0.0")
	def.checking = true // 不真的查询官方 registry
	if def.Directives(t.Context(), &runnerv1.RunnerDirectives{}) || def.registry != upgrade.DefaultRegistry {
		t.Fatalf("没有设置 registry 时应使用官方 registry：%s", def.registry)
	}
}

// TestUpgradeStatusReportsDisabled：upgrade = false 与不经过启动器分开上报（Server 据此给出具体的处理步骤）。
func TestUpgradeStatusReportsDisabled(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	off := false
	if st := e.upgraderAt("1.0.0", func(c *Common) { c.Upgrade = &off }).StatusMsg(); !st.Launcher || !st.Disabled {
		t.Fatalf("经过启动器、本地关闭：%+v", st)
	}
	if st := e.foreground("1.0.0").StatusMsg(); st.Launcher || st.Disabled {
		t.Fatalf("前台运行：%+v", st)
	}
}
