package runnerkit

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
)

func TestFakeProgramTrailerRoundTrip(t *testing.T) {
	t.Parallel()
	want := fakeProgramSpec{Prog: "kiln-runner", Version: "1.2.3", Code: ExitSwitchCode, WaitEOF: true}
	raw := appendTestFakeTrailer([]byte("MZ-stub-payload"), want)
	got, ok := readTestFakeSpecFromBytes(raw)
	if !ok || got != want {
		t.Fatalf("readTestFakeSpecFromBytes = %+v, %v；期望 %+v, true", got, ok, want)
	}
}

func TestChooseBoot(t *testing.T) {
	t.Parallel()
	usable := func(vs ...string) func(string) bool { return func(v string) bool { return slices.Contains(vs, v) } }
	cases := []struct {
		name     string
		st       BootState
		usable   func(string) bool
		want     string
		boots    int // 写回的 trial.boots（-1 表示 trial 已清掉）
		rollback string
		err      bool
	}{
		{name: "没有 trial：启动 current", st: BootState{Current: "1.0.0"}, usable: usable("1.0.0"), want: "1.0.0", boots: -1},
		{name: "trial 第 1 次", st: BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0"}}, usable: usable("1.0.0", "1.1.0"), want: "1.1.0", boots: 1},
		{name: "trial 第 3 次", st: BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Boots: 2}}, usable: usable("1.0.0", "1.1.0"), want: "1.1.0", boots: 3},
		{name: "3 次后回滚", st: BootState{
			Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Boots: 3, Generation: 5},
			Failed: []FailedVersion{{Version: "1.1.0", Generation: 1}, {Version: "0.8.0", Generation: 2}},
		}, usable: usable("1.0.0", "1.1.0"), want: "1.0.0", boots: -1, rollback: "1.1.0"},
		{name: "trial 文件不存在时回滚", st: BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0"}}, usable: usable("1.0.0"), want: "1.0.0", boots: -1, rollback: "1.1.0"},
		{name: "current 不存在时启动 previous", st: BootState{Current: "1.0.0", Previous: "0.9.0"}, usable: usable("0.9.0"), want: "0.9.0", boots: -1},
		{name: "都不能启动", st: BootState{Current: "1.0.0", Previous: "0.9.0"}, usable: usable(), err: true, boots: -1},
	}
	for _, tc := range cases {
		// 调用前的深拷贝：chooseBoot 是纯函数，不能改输入（trial 的计次、失败列表）
		before, err := json.Marshal(tc.st)
		if err != nil {
			t.Fatal(err)
		}
		d, err := chooseBoot(tc.st, tc.usable)
		if after, _ := json.Marshal(tc.st); !bytes.Equal(before, after) {
			t.Errorf("%s：不应修改输入：%s → %s", tc.name, before, after)
		}
		if (err != nil) != tc.err || d.Version != tc.want || d.RolledBack != tc.rollback {
			t.Errorf("%s：启动 %q 回滚 %q err=%v", tc.name, d.Version, d.RolledBack, err)
			continue
		}
		switch {
		case tc.boots < 0 && d.State.Trial != nil:
			t.Errorf("%s：trial 应已清掉", tc.name)
		case tc.boots >= 0 && (d.State.Trial == nil || d.State.Trial.Boots != tc.boots):
			t.Errorf("%s：trial = %+v，想要 boots %d", tc.name, d.State.Trial, tc.boots)
		}
		if tc.rollback != "" && (!d.State.failedAt(tc.rollback, tc.st.Trial.Generation) || d.State.RolledBack == nil) {
			t.Errorf("%s：回滚的版本应记入 failed：%+v", tc.name, d.State)
		}
	}
}

// TestLaunchExecRejected（U2，真实子进程）：current 的文件看起来可以执行（普通文件、有执行位）但内核
// 拒绝（内容损坏、架构不对）时改为启动 previous，并把它记为 current；只读的 bin/ 下试用版本写不了计次、current 又不在
// 时也启动 previous。
func TestLaunchExecRejected(t *testing.T) {
	t.Parallel()
	requireFakeProgram(t)
	t.Run("current 损坏", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		mark := filepath.Join(dir, "mark")
		l := newLayout(dir, "kiln-runner")
		installVersion(t, l, "0.9.0", 0)
		if err := writeFileAtomic(l.program("1.0.0"), []byte("not a program\x00\x01"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := l.save(&BootState{Current: "1.0.0", Previous: "0.9.0"}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if line, code := launchOnce(t, dir, mark); line != "0.9.0 run launcher=1" {
				t.Fatalf("current 不能执行时应启动 previous：%q（退出码 %d）", line, code)
			}
		}
		if st, err := l.load(); err != nil || st.Current != "0.9.0" {
			t.Fatalf("应把 previous 记为 current：%+v %v", st, err)
		}
	})
	t.Run("只读且 current 不在", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("Windows 目录只读属性不阻止写入")
		}
		if os.Geteuid() == 0 {
			t.Skip("root 不受目录权限限制")
		}
		dir := t.TempDir()
		mark := filepath.Join(dir, "mark")
		l := newLayout(dir, "kiln-runner")
		installVersion(t, l, "0.9.0", 0)
		installVersion(t, l, "1.1.0", 0)
		if err := l.save(&BootState{Current: "1.0.0", Previous: "0.9.0", Trial: &BootTrial{Version: "1.1.0", Generation: 1}}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(l.dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(l.dir, 0o755) })
		if line, code := launchOnce(t, dir, mark); line != "0.9.0 run launcher=1" {
			t.Fatalf("写不了计次、current 不在时应启动 previous：%q（退出码 %d）", line, code)
		}
	})
}

// TestLaunchRollback（U2、U3，真实子进程）：新版本启动后立即崩溃，启动器计次，3 次后回滚到 current 并记下失败；
// 之后一直启动 current，不再试新版本。exec 的是同一个进程（服务管理器只看到一个进程），带 KILN_LAUNCHER=1。
func TestLaunchRollback(t *testing.T) {
	t.Parallel()
	requireFakeProgram(t)
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	l := newLayout(dir, "kiln-runner")
	installVersion(t, l, "1.0.0", 0)
	installVersion(t, l, "1.1.0", 1) // 坏版本：立即退出
	if err := l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Generation: 7}}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= maxTrialBoots; i++ {
		line, code := launchOnce(t, dir, mark)
		if line != "1.1.0 run launcher=1" || code != 1 {
			t.Fatalf("第 %d 次启动：%q（退出码 %d），想要运行新版本", i, line, code)
		}
		st, err := l.load()
		if err != nil || st.Trial == nil || st.Trial.Boots != i {
			t.Fatalf("第 %d 次启动后 trial = %+v（%v）", i, st.Trial, err)
		}
	}
	for range 2 {
		line, code := launchOnce(t, dir, mark)
		if line != "1.0.0 run launcher=1" || code != 0 {
			t.Fatalf("回滚后：%q（退出码 %d），想要运行 1.0.0", line, code)
		}
	}
	st, err := l.load()
	if err != nil || st.Trial != nil || st.Current != "1.0.0" || !st.failedAt("1.1.0", 7) || st.RolledBack == nil {
		t.Fatalf("回滚后的状态：%+v（%v）", st, err)
	}
}

// TestLaunchStateReadOnly（U3）：写不了计次时不启动试用版本（否则坏版本会无限重启），退回 current。
func TestLaunchStateReadOnly(t *testing.T) {
	t.Parallel()
	requireFakeProgram(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows 目录只读属性不阻止写入")
	}
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限限制")
	}
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	l := newLayout(dir, "kiln-runner")
	installVersion(t, l, "1.0.0", 0)
	installVersion(t, l, "1.1.0", 1)
	if err := l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Generation: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(l.dir, 0o755) })
	if line, _ := launchOnce(t, dir, mark); line != "1.0.0 run launcher=1" {
		t.Fatalf("写不了计次时应启动 current：%q", line)
	}
	// 已经试了 3 次、要回滚时写不了：照常启动 current（不能什么都不启动，独立审查发现）
	_ = os.Chmod(l.dir, 0o755)
	if err := l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Boots: maxTrialBoots, Generation: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if line, code := launchOnce(t, dir, mark); line != "1.0.0 run launcher=1" || code != 0 {
		t.Fatalf("回滚时写不了状态也应启动 current：%q（退出码 %d）", line, code)
	}
	// current 也不在了：回滚到 previous
	_ = os.Chmod(l.dir, 0o755)
	installVersion(t, l, "0.9.0", 0)
	if err := os.RemoveAll(l.versionDir("1.0.0")); err != nil {
		t.Fatal(err)
	}
	if err := l.save(&BootState{Current: "1.0.0", Previous: "0.9.0", Trial: &BootTrial{Version: "1.1.0", Boots: maxTrialBoots}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if line, code := launchOnce(t, dir, mark); line != "0.9.0 run launcher=1" || code != 0 {
		t.Fatalf("回滚时 current 不在、写不了状态也应启动 previous：%q（退出码 %d）", line, code)
	}
}

// TestLaunchMissing：current 被删掉时启动 previous；都没有时启动器退出并说明原因。
func TestLaunchMissing(t *testing.T) {
	t.Parallel()
	requireFakeProgram(t)
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	l := newLayout(dir, "kiln-runner")
	installVersion(t, l, "0.9.0", 0)
	if err := l.save(&BootState{Current: "1.0.0", Previous: "0.9.0"}); err != nil {
		t.Fatal(err)
	}
	if line, _ := launchOnce(t, dir, mark); line != "0.9.0 run launcher=1" {
		t.Fatalf("应启动 previous：%q", line)
	}
	if err := os.RemoveAll(l.versionDir("0.9.0")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), launchTestEnv+"="+dir, "KILN_TEST_MARK="+mark)
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), ErrNoBootable.Error()) {
		t.Fatalf("都不能启动时应说明原因：%s", out)
	}
}

// TestLaunchInvalidTrial（独立审查发现）：state.json 中的 trial 不是启动器认的目录名时（例如旧版本写入的超长版本号）
// 回滚到 current，而不是拒绝读取整个状态、什么也不启动。
func TestLaunchInvalidTrial(t *testing.T) {
	t.Parallel()
	requireFakeProgram(t)
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	l := newLayout(dir, "kiln-runner")
	installVersion(t, l, "1.0.0", 0)
	bad := "1.1.0-alpha." + strings.Repeat("a", 60)
	if err := l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: bad, Generation: 3}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		line, code := launchOnce(t, dir, mark)
		if line != "1.0.0 run launcher=1" || code != 0 {
			t.Fatalf("应回滚并启动 1.0.0：%q（退出码 %d）", line, code)
		}
	}
	st, err := l.load()
	if err != nil || st.Trial != nil || st.Current != "1.0.0" || !st.failedAt(bad, 3) {
		t.Fatalf("回滚后的状态：%+v（%v）", st, err)
	}
	// 路径穿越的 trial 同样不会被当成程序运行
	if l.usable("../../x") {
		t.Fatal("不合法的名字不应可用")
	}
}

// TestInstallLayout：service install 建立布局（启动器、当前版本、state.json），再次安装时原来的 current 记为 previous。
func TestInstallLayout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "kiln-runner-src")
	if err := os.WriteFile(exe, fakeProgram("1.0.0", 0), 0o755); err != nil {
		t.Fatal(err)
	}
	launcher, err := installLayout(dir, "kiln-runner", exe, "v1.0.0")
	l := newLayout(dir, "kiln-runner")
	if err != nil || launcher != l.launcher() || !l.installed() || !l.usable("1.0.0") {
		t.Fatalf("installLayout：%q %v", launcher, err)
	}
	if _, err := installLayout(dir, "kiln-runner", exe, "dev-abc123"); err != nil {
		t.Fatal(err)
	}
	st, err := l.load()
	if err != nil || st.Current != "dev-abc123" || st.Previous != "1.0.0" {
		t.Fatalf("再次安装：%+v（%v）", st, err)
	}
	if _, err := installLayout(dir, "kiln-runner", exe, "weird/../version"); err != nil {
		t.Fatal(err)
	}
	if st, _ := l.load(); st.Current != "local" {
		t.Fatalf("不合法的版本名应记为 local：%+v", st)
	}
}

// TestTrialRetry（U3）：试用的新版本只在网络错误、并且没超过试用期限时重试；被拒绝或一直连不上超过期限就退出计次
// （新版本自己的网络处理坏了时不会永远不回滚，独立审查发现）。
func TestTrialRetry(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	if err := e.l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Boots: 1}}); err != nil {
		t.Fatal(err)
	}
	installVersion(t, e.l, "1.1.0", 0)
	u := e.upgraderAt("1.1.0")
	if !u.Trial() {
		t.Fatal("应是试用状态")
	}
	network := connect.NewError(connect.CodeUnavailable, errors.New("连不上"))
	denied := connect.NewError(connect.CodePermissionDenied, errors.New("拒绝"))
	now := u.started
	if !u.TrialRetry(network, now.Add(time.Minute)) {
		t.Error("期限内的网络错误应重试")
	}
	if u.TrialRetry(network, now.Add(trialTimeout)) {
		t.Error("超过试用期限应退出")
	}
	if u.TrialRetry(denied, now) {
		t.Error("被拒绝应退出")
	}
	if err := u.Confirm(); err != nil {
		t.Fatal(err)
	}
	if !u.TrialRetry(denied, now.Add(time.Hour)) {
		t.Error("确认后不再按试用处理")
	}
}

// TestTrialDeadlineCancelsHangingRequest（独立审查发现）：试用的新版本在试用期限到期时取消进行中的认证（Server 或代理
// 返回了响应头、正文一直不结束），退出由启动器计次，不会一直挂着不回滚。
func TestTrialDeadlineCancelsHangingRequest(t *testing.T) {
	t.Parallel()
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		hang.CloseClientConnections()
		hang.Close()
	})
	e := newUpEnv(t)
	installVersion(t, e.l, "1.1.0", 0)
	if err := e.l.save(&BootState{Current: "1.0.0", Trial: &BootTrial{Version: "1.1.0", Boots: 1}}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(hang.URL, 7, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize)))
	u := e.upgraderAt("1.1.0")
	u.started = time.Now().Add(-trialTimeout + 200*time.Millisecond) // 200ms 后到期
	errc := make(chan error, 1)
	go func() { errc <- AuthenticateTrial(t.Context(), c, u, func(string, ...any) {}) }()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("到期时应返回错误")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("试用期限到期后认证仍然挂着")
	}
}
