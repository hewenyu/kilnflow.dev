//go:build windows

package runnerkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/upgrade"
)

func runLaunchTest(dir string) int {
	err := LaunchSupervisor(context.Background(), &Home{Dir: dir, Prog: testProgram}, []string{"run"}, 5*time.Second)
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	fmt.Fprintln(os.Stderr, "launch:", err)
	return 3
}

func TestWindowsSwitchToReturnsErrSwitchVersion(t *testing.T) {
	t.Parallel()
	e := newUpEnv(t)
	u := newUpgraderVersion(e.home(), true, slog.New(slog.DiscardHandler), "v1.0.0", true, nil)
	e.useRegistry(u)
	d := e.serve("1.1.0", goodPackage(t, "1.1.0"), 4)
	if !waitState(t, u, d) || u.StatusMsg().State != upgrade.StateDraining {
		t.Fatalf("下载核对后应排空：%+v", u.StatusMsg())
	}
	err := u.SwitchTo()
	if !errors.Is(err, ErrSwitchVersion) {
		t.Fatalf("Windows SwitchTo = %v，期望 ErrSwitchVersion", err)
	}
	if st := u.StatusMsg(); st.State != upgrade.StateSwitching || st.Target != "1.1.0" {
		t.Fatalf("切换后状态 = %+v", st)
	}
	boot, err := e.l.load()
	if err != nil || boot.Trial == nil || boot.Trial.Version != "1.1.0" || boot.Trial.Generation != 4 {
		t.Fatalf("Windows SwitchTo 不应撤销 trial：%+v %v", boot, err)
	}
}

func TestLaunchSupervisorSwitchAndGracefulStop(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	t.Setenv("KILN_TEST_MARK", mark)
	l := newLayout(dir, "kiln-runner")

	if err := writeFileAtomic(l.program("1.0.0"), fakeProgramWithSpec(fakeProgramSpec{
		Prog: "kiln-runner", Version: "1.0.0", Code: ExitSwitchCode,
		SwitchDir: dir, SwitchVersion: "1.1.0",
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(l.program("1.1.0"), fakeProgramWithSpec(fakeProgramSpec{
		Prog: "kiln-runner", Version: "1.1.0", Code: 0, WaitEOF: true,
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := l.save(&BootState{Current: "1.0.0"}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		errc <- LaunchSupervisor(ctx, &Home{Dir: dir, Prog: testProgram}, []string{"run"}, 5*time.Second)
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		data, _ := os.ReadFile(mark)
		if strings.Contains(string(data), "1.1.0 run launcher=1 stop_eof=1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("未观察到切换到 1.1.0：%q", string(data))
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("优雅停止返回错误：%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("优雅停止超时")
	}

	data, _ := os.ReadFile(mark)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "1.0.0 run launcher=1") || !strings.HasPrefix(lines[1], "1.1.0 run launcher=1") {
		t.Fatalf("执行记录不符合预期：%q", lines)
	}
}
