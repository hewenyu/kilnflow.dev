//go:build windows

package runnerkit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
	"github.com/hewenyu/kilnflow.dev/internal/logging"
)

const (
	winServicePollInterval  = 300 * time.Millisecond
	winRecoveryDelay        = 5 * time.Second
	winRecoveryResetSeconds = 86400
)

func installWindowsService(ctx context.Context, h *Home, self string, stop time.Duration) (string, error) {
	m, err := mgr.Connect()
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return "", fmt.Errorf("打开 Windows 服务管理器权限不足，请以管理员权限运行：%w", err)
		}
		return "", fmt.Errorf("连接 Windows 服务管理器：%w", err)
	}
	defer func() { _ = m.Disconnect() }()

	name := h.Prog.SystemdUnit
	s, err := m.OpenService(name)
	exists := false
	switch {
	case err == nil:
		exists = true
		if err := stopWindowsService(ctx, s, name, stop); err != nil {
			_ = s.Close()
			return "", err
		}
	case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
	default:
		return "", fmt.Errorf("打开服务 %s：%w", name, err)
	}

	if err := os.MkdirAll(h.LogDir(), 0o755); err != nil {
		if s != nil {
			_ = s.Close()
		}
		return "", err
	}
	launcher, err := installLayout(h.Dir, h.Prog.Name, self, buildinfo.Version())
	if err != nil {
		if s != nil {
			_ = s.Close()
		}
		return "", fmt.Errorf("建立自升级目录：%w", err)
	}

	if !exists {
		cfg := mgr.Config{
			StartType:   mgr.StartAutomatic,
			DisplayName: h.Prog.Description,
			Description: h.Prog.Description,
		}
		s, err = m.CreateService(name, launcher, cfg, "launch")
		if err != nil {
			return "", fmt.Errorf("创建服务 %s：%w", name, err)
		}
	} else {
		cfg, err := s.Config()
		if err != nil {
			_ = s.Close()
			return "", fmt.Errorf("读取服务配置 %s：%w", name, err)
		}
		cfg.StartType = mgr.StartAutomatic
		cfg.DisplayName = h.Prog.Description
		cfg.Description = h.Prog.Description
		cfg.BinaryPathName = windows.EscapeArg(launcher) + " launch"
		if err := s.UpdateConfig(cfg); err != nil {
			_ = s.Close()
			return "", fmt.Errorf("更新服务配置 %s：%w", name, err)
		}
	}
	defer func() { _ = s.Close() }()

	if err := writeServiceEnv(name, []string{
		h.Prog.DirEnv + "=" + h.Dir,
		logging.EnvDir + "=" + h.LogDir(),
		"PATH=" + os.Getenv("PATH"),
	}); err != nil {
		return "", fmt.Errorf("写入服务环境变量：%w", err)
	}

	actions := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: winRecoveryDelay},
		{Type: mgr.ServiceRestart, Delay: winRecoveryDelay},
		{Type: mgr.ServiceRestart, Delay: winRecoveryDelay},
	}
	if err := s.SetRecoveryActions(actions, winRecoveryResetSeconds); err != nil {
		return "", fmt.Errorf("设置服务恢复策略：%w", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return "", fmt.Errorf("设置非崩溃恢复策略：%w", err)
	}
	if err := s.Start(); err != nil {
		return "", fmt.Errorf("启动服务 %s：%w", name, err)
	}
	return "Windows 服务 " + name + "（开机自启）", nil
}

func uninstallWindowsService(ctx context.Context, h *Home, stop time.Duration) error {
	m, err := mgr.Connect()
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return fmt.Errorf("打开 Windows 服务管理器权限不足，请以管理员权限运行：%w", err)
		}
		return fmt.Errorf("连接 Windows 服务管理器：%w", err)
	}
	defer func() { _ = m.Disconnect() }()

	name := h.Prog.SystemdUnit
	s, err := m.OpenService(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		return fmt.Errorf("打开服务 %s：%w", name, err)
	}
	defer func() { _ = s.Close() }()

	if err := stopWindowsService(ctx, s, name, stop); err != nil {
		return err
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("删除服务 %s：%w", name, err)
	}
	return nil
}

type winServiceController interface {
	Query() (svc.Status, error)
	Control(c svc.Cmd) (svc.Status, error)
}

func stopWindowsService(ctx context.Context, s winServiceController, name string, stop time.Duration) error {
	return waitWindowsServiceStop(ctx, s, name, windowsStopTimeout(stop), winServicePollInterval)
}

func waitWindowsServiceStop(ctx context.Context, s winServiceController, name string, timeout, poll time.Duration) error {
	st, err := s.Query()
	if err != nil {
		return fmt.Errorf("查询服务状态：%w", err)
	}
	if st.State == svc.Stopped {
		return nil
	}
	if st.State != svc.StopPending {
		if _, err := s.Control(svc.Stop); err != nil {
			if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
				return nil
			}
			return fmt.Errorf("停止服务：%w", err)
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
		st, err = s.Query()
		if err != nil {
			return fmt.Errorf("查询服务状态：%w", err)
		}
		if st.State == svc.Stopped {
			return nil
		}
	}
	return fmt.Errorf("等待服务 %s 停止超时（%s，当前状态 %s）；如有长任务正在执行请稍后重试，或以管理员 PowerShell 运行 Get-Service %s / Stop-Service %s 排查",
		name, timeout, winServiceStateName(st.State), name, name)
}

func winServiceStateName(st svc.State) string {
	switch st {
	case svc.Stopped:
		return "Stopped"
	case svc.StartPending:
		return "StartPending"
	case svc.StopPending:
		return "StopPending"
	case svc.Running:
		return "Running"
	case svc.ContinuePending:
		return "ContinuePending"
	case svc.PausePending:
		return "PausePending"
	case svc.Paused:
		return "Paused"
	default:
		return fmt.Sprintf("unknown(%d)", st)
	}
}

func writeServiceEnv(name string, env []string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+name, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	return k.SetStringsValue("Environment", env)
}
