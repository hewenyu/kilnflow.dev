//go:build windows

package runnerkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/sys/windows/svc"
)

const (
	winStopHintMs       = 30000
	winStopTickInterval = 10 * time.Second
)

func defaultExec(string, []string, []string) error {
	return errors.New("当前平台不支持进程内 exec，请使用 LaunchService")
}

func ctxDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func LaunchService(ctx context.Context, h *Home, args []string, stopTimeout time.Duration) error {
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if isSvc {
		return svc.Run(h.Prog.SystemdUnit, &winServiceHandler{h: h, args: args, stopTimeout: stopTimeout})
	}
	return LaunchSupervisor(ctx, h, args, stopTimeout)
}

func LaunchSupervisor(ctx context.Context, h *Home, args []string, stopTimeout time.Duration) error {
	return launchSupervisor(ctx, h, args, stopTimeout, nil)
}

func launchSupervisor(ctx context.Context, h *Home, args []string, stopTimeout time.Duration, console io.Writer) error {
	outWriter := io.Writer(os.Stdout)
	errWriter := io.Writer(os.Stderr)
	if console != nil {
		outWriter, errWriter = console, console
	}
	l := newLayout(h.Dir, h.Prog.Name)
	rejected := map[string]bool{}
	usable := func(v string) bool { return !rejected[v] && l.usable(v) }
	env := append(os.Environ(), launcherEnv+"=1", StopEOFEnv+"=1")
	for {
		if ctxDone(ctx) {
			return nil
		}
		d, err := l.choose(usable)
		if err != nil {
			return err
		}
		if d.RolledBack != "" {
			fmt.Fprintf(errWriter, "kiln launcher：%s 没有完成确认，回滚到 %s\n", d.RolledBack, d.Version)
		}
		rPipe, wPipe, err := os.Pipe()
		if err != nil {
			return err
		}
		var closeOnce sync.Once
		closeWrite := func() error {
			var cerr error
			closeOnce.Do(func() { cerr = wPipe.Close() })
			return cerr
		}
		cmd := exec.CommandContext(ctx, l.program(d.Version), args...)
		cmd.Stdin = rPipe
		cmd.Stdout = outWriter
		cmd.Stderr = errWriter
		cmd.Env = env
		cmd.Cancel = closeWrite
		if stopTimeout > 0 {
			cmd.WaitDelay = stopTimeout
		}
		err = cmd.Start()
		_ = rPipe.Close()
		if err != nil {
			_ = closeWrite()
			if ctxDone(ctx) {
				return nil
			}
			if execRejected(err) {
				fmt.Fprintf(errWriter, "kiln launcher：%s 不能执行（%v），改为启动其他版本\n", d.Version, err)
				rejected[d.Version] = true
				continue
			}
			return err
		}
		err = cmd.Wait()
		_ = closeWrite()
		if err == nil {
			return nil
		}
		if ctxDone(ctx) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
			return nil
		}
		if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == ExitSwitchCode {
			if ctxDone(ctx) {
				return nil
			}
			clear(rejected)
			continue
		}
		return err
	}
}

type winServiceHandler struct {
	h           *Home
	args        []string
	stopTimeout time.Duration
}

func (w *winServiceHandler) Execute(_ []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown
	s <- svc.Status{State: svc.StartPending}

	var console *os.File
	if err := os.MkdirAll(w.h.LogDir(), 0o755); err == nil {
		if f, ferr := os.OpenFile(w.h.ConsolePath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); ferr == nil {
			console = f
			defer func() { _ = f.Close() }()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- launchSupervisor(ctx, w.h, w.args, w.stopTimeout, console)
	}()

	s <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

	var (
		stopping bool
		cp       uint32
		ticker   *time.Ticker
		tickC    <-chan time.Time
	)
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		select {
		case err := <-done:
			if stopping {
				if err != nil && console != nil {
					fmt.Fprintf(console, "kiln service：%v\n", err)
				}
				return false, 0
			}
			if err != nil {
				if console != nil {
					fmt.Fprintf(console, "kiln service：%v\n", err)
				}
				return true, 1
			}
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				s <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				if !stopping {
					stopping = true
					cancel()
					cp = 1
					s <- svc.Status{State: svc.StopPending, WaitHint: winStopHintMs, CheckPoint: cp}
					ticker = time.NewTicker(winStopTickInterval)
					tickC = ticker.C
				}
			}
		case <-tickC:
			cp++
			s <- svc.Status{State: svc.StopPending, WaitHint: winStopHintMs, CheckPoint: cp}
		}
	}
}
