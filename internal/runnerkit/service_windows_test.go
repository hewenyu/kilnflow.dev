//go:build windows

package runnerkit

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

type fakeWinService struct {
	states  []svc.State
	idx     int
	stopped bool
}

func (f *fakeWinService) Query() (svc.Status, error) {
	st := f.states[min(f.idx, len(f.states)-1)]
	f.idx++
	return svc.Status{State: st}, nil
}

func (f *fakeWinService) Control(c svc.Cmd) (svc.Status, error) {
	if c == svc.Stop {
		f.stopped = true
	}
	return svc.Status{State: svc.StopPending}, nil
}

func TestWaitWindowsServiceStop(t *testing.T) {
	t.Parallel()
	t.Run("遵循传入的停止超时并等待排空结束", func(t *testing.T) {
		f := &fakeWinService{states: []svc.State{svc.Running, svc.StopPending, svc.StopPending, svc.Stopped}}
		if err := waitWindowsServiceStop(t.Context(), f, "kiln-runner", 200*time.Millisecond, 5*time.Millisecond); err != nil {
			t.Fatalf("应等待服务停止成功：%v", err)
		}
		if !f.stopped {
			t.Fatal("应发送 svc.Stop 指令")
		}
	})

	t.Run("超时错误携带当前状态与排查指引", func(t *testing.T) {
		f := &fakeWinService{states: []svc.State{svc.Running, svc.StopPending}}
		err := waitWindowsServiceStop(t.Context(), f, "kiln-runner", 20*time.Millisecond, 5*time.Millisecond)
		if err == nil {
			t.Fatal("期望返回超时错误")
		}
		for _, want := range []string{"kiln-runner", "StopPending", "Get-Service"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("错误信息 %q 应包含 %q", err.Error(), want)
			}
		}
	})
}
