package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
	"github.com/hewenyu/kilnflow.dev/internal/runner"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

// 所有用例共用一个损坏的 config.toml：不需要配置的命令不应受影响。
func TestRun(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("this is = = not toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILN_RUNNER_DIR", dir)

	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "无参数", args: nil, wantCode: exitUsage, wantStderr: "用法：kiln-runner"},
		{name: "未知命令", args: []string{"bogus"}, wantCode: exitUsage, wantStderr: "未知的命令 bogus"},
		{name: "version 不读配置", args: []string{"version"}, wantCode: exitOK, wantStdout: "kiln-runner"},
		{name: "help 不读配置", args: []string{"--help"}, wantCode: exitOK, wantStdout: "用法：kiln-runner"},
		{name: "service 缺少子命令", args: []string{"service"}, wantCode: exitUsage, wantStderr: "service install"},
		{name: "service 未知子命令", args: []string{"service", "bogus"}, wantCode: exitUsage, wantStderr: "未知的子命令"},
		{name: "drain 配置损坏", args: []string{"drain"}, wantCode: exitError, wantStderr: "config.toml"},
		{name: "enroll 配置损坏", args: []string{"enroll", "--token", "x"}, wantCode: exitError, wantStderr: "config.toml"},
		{name: "enroll -h 不读配置", args: []string{"enroll", "-h"}, wantCode: exitOK, wantStderr: "-server"},
		{name: "run-ephemeral -h 不读配置", args: []string{"run-ephemeral", "-h"}, wantCode: exitOK, wantStderr: "-cloud-metadata"},
		{name: "prepare-cache-disk -h 不读配置", args: []string{"prepare-cache-disk", "-h"}, wantCode: exitOK, wantStderr: "-device-name"},
		{name: "run --help 不启动", args: []string{"run", "--help"}, wantCode: exitOK, wantStderr: "kiln-runner run"},
		{name: "run 多余参数拒绝", args: []string{"run", "extra"}, wantCode: exitUsage, wantStderr: "多余的参数"},
		{name: "launch --help 不启动", args: []string{"launch", "--help"}, wantCode: exitOK, wantStderr: "kiln-runner launch"},
		{name: "launch 多余参数拒绝", args: []string{"launch", "--bogus"}, wantCode: exitUsage},
		{name: "drain --help 不改状态", args: []string{"drain", "--help"}, wantCode: exitOK, wantStderr: "kiln-runner drain"},
		{name: "drain 多余参数拒绝", args: []string{"drain", "--bogus"}, wantCode: exitUsage},
		{name: "undrain --help 不改状态", args: []string{"undrain", "--help"}, wantCode: exitOK, wantStderr: "kiln-runner undrain"},
		{name: "undrain 多余参数拒绝", args: []string{"undrain", "extra"}, wantCode: exitUsage, wantStderr: "多余的参数"},
		{name: "service --help", args: []string{"service", "--help"}, wantCode: exitOK, wantStdout: "service install"},
		{name: "service install --help 不安装", args: []string{"service", "install", "--help"}, wantCode: exitOK, wantStderr: "service install"},
		{name: "service install 多余参数拒绝", args: []string{"service", "install", "extra"}, wantCode: exitUsage, wantStderr: "多余的参数"},
		{name: "service uninstall --help 不卸载", args: []string{"service", "uninstall", "--help"}, wantCode: exitOK, wantStderr: "service uninstall"},
		{name: "service uninstall 多余参数拒绝", args: []string{"service", "uninstall", "extra"}, wantCode: exitUsage, wantStderr: "多余的参数"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tt.args, &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("退出码 = %d，期望 %d；stderr：%s", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q，应包含 %q", stdout.String(), tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q，应包含 %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestEnrollUsage(t *testing.T) {
	t.Setenv("KILN_RUNNER_DIR", t.TempDir())
	tests := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "缺少 token", args: []string{"enroll", "--server", "https://kiln.example.com"}, wantCode: exitUsage},
		{name: "未知参数", args: []string{"enroll", "--bogus"}, wantCode: exitUsage},
		{name: "多余位置参数", args: []string{"enroll", "--server", "s", "--token", "t", "extra"}, wantCode: exitUsage},
		{name: "-h", args: []string{"enroll", "-h"}, wantCode: exitOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr); code != tt.wantCode {
				t.Errorf("退出码 = %d，期望 %d；stderr：%s", code, tt.wantCode, stderr.String())
			}
		})
	}
}

// gc 只清理数据目录中的工作区，未注册的机器上也能执行。
func TestGCWithoutEnroll(t *testing.T) {
	t.Setenv("KILN_RUNNER_DIR", t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := run([]string{"gc"}, &stdout, &stderr); code != exitOK {
		t.Errorf("退出码 = %d，期望 %d；stderr：%s", code, exitOK, stderr.String())
	}
}

// gc 删除超过 12 小时的工作区，保留新的。磁盘用量注入为空闲（低于水位），只验证按时间的清理，与测试机器的磁盘占用无关
// （按磁盘水位回收见 runner 的 TestEvictDiskWatermark）。
func TestGCRemovesOldWorkspaces(t *testing.T) {
	dir := dataDir(t, "")
	old, fresh := filepath.Join(dir, "work", "1"), filepath.Join(dir, "work", "2")
	for _, d := range []string{old, fresh} {
		if err := os.MkdirAll(filepath.Join(d, "ws"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-13 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	a := &app{stdout: &out, stderr: &errOut, runGC: func(ctx context.Context, c *runner.Config, opts runner.GCOptions, log *slog.Logger) *runner.GCReport {
		if !opts.Evict {
			t.Error("服务没有运行时应按容量回收")
		}
		opts.DiskUsage = func(string) (total, free int64, ok bool) { return 1 << 40, 1 << 40, true }
		return runner.GC(ctx, c, opts, log)
	}}
	if code := a.exitCode(a.execute(t.Context(), []string{"gc"})); code != exitOK {
		t.Fatalf("退出码 = %d；stderr：%s", code, errOut.String())
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("过期的工作区没有删除：%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("新的工作区被删除：%v", err)
	}
}

// 服务正在运行（数据目录被锁住）时 gc 只按保留期清理并给出说明；服务没有运行时 gc 结束后释放锁。
func TestGCWhileServiceRunning(t *testing.T) {
	dir := dataDir(t, "")
	cfg, err := runner.LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, running, err := runner.TryLockDataDir(cfg)
	if err != nil || running {
		t.Fatalf("TryLockDataDir = %v %v", running, err)
	}
	var out, errOut strings.Builder
	called := false
	a := &app{stdout: &out, stderr: &errOut, runGC: func(ctx context.Context, c *runner.Config, opts runner.GCOptions, log *slog.Logger) *runner.GCReport {
		called = true
		return runner.GC(ctx, c, opts, log)
	}}
	code := a.exitCode(a.execute(t.Context(), []string{"gc"}))
	stdout, stderr := out.String(), errOut.String()
	unlock()
	if code != exitOK || called || !strings.Contains(stdout, "服务正在运行") {
		t.Errorf("退出码 = %d，called = %v，stdout = %q，stderr = %q", code, called, stdout, stderr)
	}

	if code, _, stderr := runCmd("gc"); code != exitOK {
		t.Fatalf("退出码 = %d；stderr：%s", code, stderr)
	}
	unlock, running, err = runner.TryLockDataDir(cfg)
	if err != nil || running {
		t.Errorf("gc 结束后应释放数据目录的锁：%v %v", running, err)
	}
	if unlock != nil {
		unlock()
	}
}

// 服务没有运行时 gc 在整个清理期间持有数据目录的锁：清理进行中服务无法启动（不会与按容量回收、残留容器的清理同时进行）。
func TestGCHoldsLockDuringCleanup(t *testing.T) {
	dir := dataDir(t, "")
	cfg, err := runner.LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	called := false
	a := &app{stdout: &out, stderr: &errOut, runGC: func(ctx context.Context, c *runner.Config, opts runner.GCOptions, log *slog.Logger) *runner.GCReport {
		called = true
		// 在清理期间从另一个文件描述符取锁：应该已经被 gc 锁住
		unlock, running, err := runner.TryLockDataDir(cfg)
		if unlock != nil {
			unlock()
		}
		if err != nil || !running {
			t.Errorf("清理期间 TryLockDataDir = running %v，%v；数据目录应被 gc 锁住", running, err)
		}
		if !opts.Evict {
			t.Error("服务没有运行时应按容量回收")
		}
		return runner.GC(ctx, c, opts, log)
	}}
	if code := a.exitCode(a.execute(t.Context(), []string{"gc"})); code != exitOK {
		t.Fatalf("退出码 = %d；stderr：%s", code, errOut.String())
	}
	if !called {
		t.Fatal("没有执行清理")
	}
	unlock, running, err := runner.TryLockDataDir(cfg)
	if err != nil || running {
		t.Errorf("gc 结束后应释放数据目录的锁：%v %v", running, err)
	}
	if unlock != nil {
		unlock()
	}
}

// enroll：注册成功后保存身份信息并提示下一步；--server 可以省略（取 config.toml 中的 server）。
func TestEnroll(t *testing.T) {
	fs, url := newFakeServer(t)
	t.Run("参数给出 server", func(t *testing.T) {
		dir := dataDir(t, "")
		code, stdout, stderr := runCmd("enroll", "--server", url, "--token", "good-token", "--name", "mini-01")
		if code != exitOK {
			t.Fatalf("退出码 = %d；stderr：%s", code, stderr)
		}
		if !strings.Contains(stdout, "已注册：mini-01（id 7，pool default）") || !strings.Contains(stdout, "配置在 "+dir) {
			t.Errorf("stdout = %q", stdout)
		}
		if _, err := os.Stat(filepath.Join(dir, "runner.json")); err != nil {
			t.Errorf("没有保存身份信息：%v", err)
		}
	})
	t.Run("server 来自 config.toml", func(t *testing.T) {
		dataDir(t, "server = \""+url+"\"\n")
		if code, _, stderr := runCmd("enroll", "--token", "good-token", "--name", "mini-02"); code != exitOK {
			t.Fatalf("退出码 = %d；stderr：%s", code, stderr)
		}
	})
	t.Run("令牌无效", func(t *testing.T) {
		dataDir(t, "")
		code, _, stderr := runCmd("enroll", "--server", url, "--token", "bad-token")
		if code != exitError || !strings.Contains(stderr, "注册失败") {
			t.Errorf("退出码 = %d，stderr = %q", code, stderr)
		}
	})
	fs.mu.Lock()
	n := len(fs.enrolls)
	fs.mu.Unlock()
	if n != 3 {
		t.Errorf("Server 收到 %d 次注册，期望 3 次", n)
	}
}

// drain / undrain 设置和清除数据目录中的 drain 标记。
func TestDrainUndrain(t *testing.T) {
	dir := dataDir(t, "")
	marker := filepath.Join(dir, "drain")
	code, stdout, _ := runCmd("drain")
	if code != exitOK || !strings.Contains(stdout, "已设置 drain") {
		t.Fatalf("drain：%d %q", code, stdout)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("没有 drain 标记：%v", err)
	}
	code, stdout, _ = runCmd("undrain")
	if code != exitOK || !strings.Contains(stdout, "已恢复领取任务") {
		t.Fatalf("undrain：%d %q", code, stdout)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("drain 标记没有删除：%v", err)
	}
}

// 需要注册的命令在未注册时退出码为 1，并提示先注册；service install 不会调用 launchctl / systemctl。
func TestCommandsRequireEnroll(t *testing.T) {
	for _, args := range [][]string{{"run"}, {"service", "install"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			dataDir(t, "")
			code, _, stderr := runCmd(args...)
			if code != exitError || !strings.Contains(stderr, "kiln-runner enroll") {
				t.Errorf("退出码 = %d，stderr = %q", code, stderr)
			}
		})
	}
}

// doctor 有检查项不通过时退出码为 1，同时输出解析后的缓存目录。
func TestDoctorNotEnrolled(t *testing.T) {
	dataDir(t, "")
	cacheDir := t.TempDir()
	t.Setenv(runner.CacheDirEnv, cacheDir)
	code, stdout, stderr := runCmd("doctor")
	if code != exitError || !strings.Contains(stderr, "运行环境检查未通过") {
		t.Errorf("退出码 = %d，stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "✗ 注册") || !strings.Contains(stdout, "✓ git") || !strings.Contains(stdout, "缓存目录") || !strings.Contains(stdout, cacheDir) {
		t.Errorf("stdout = %q", stdout)
	}
}

// run：Runner 已被吊销时退出码为 0（避免服务管理器反复重启），日志说明需要重新注册。
func TestRunRevoked(t *testing.T) {
	fs, url := newFakeServer(t)
	dataDir(t, "")
	if code, _, stderr := runCmd("enroll", "--server", url, "--token", "good-token", "--name", "x"); code != exitOK {
		t.Fatalf("enroll：%d %s", code, stderr)
	}
	fs.mu.Lock()
	fs.revoked = true
	fs.mu.Unlock()
	code, _, stderr := runCmd("run")
	if code != exitOK || !strings.Contains(stderr, "已被吊销") {
		t.Errorf("退出码 = %d，stderr = %q", code, stderr)
	}
}

// KILN_LOG_FORMAT 无效是用法错误。
func TestLogFormatInvalid(t *testing.T) {
	for _, cmd := range []string{"run", "gc"} {
		t.Run(cmd, func(t *testing.T) {
			dataDir(t, "")
			t.Setenv("KILN_LOG_FORMAT", "xml")
			if code, _, stderr := runCmd(cmd); code != exitUsage {
				t.Errorf("退出码 = %d，期望 %d；stderr：%s", code, exitUsage, stderr)
			}
		})
	}
}

func TestVersionAndHelp(t *testing.T) {
	dataDir(t, "")
	for _, arg := range []string{"version", "--version", "-v"} {
		code, stdout, _ := runCmd(arg)
		if code != exitOK || stdout != "kiln-runner "+buildinfo.Version()+"\n" {
			t.Errorf("%s：%d %q", arg, code, stdout)
		}
	}
	for _, arg := range []string{"help", "-h", "--help"} {
		code, stdout, _ := runCmd(arg)
		if code != exitOK || stdout != usage {
			t.Errorf("%s：%d %q", arg, code, stdout)
		}
	}
}

func TestExitCodeSwitchVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	a := &app{stdout: &stdout, stderr: &stderr}
	if code := a.exitCode(runnerkit.ErrSwitchVersion); code != runnerkit.ExitSwitchCode {
		t.Errorf("退出码 = %d，期望 %d", code, runnerkit.ExitSwitchCode)
	}
	if stderr.Len() != 0 {
		t.Errorf("切换版本退出不应输出 stderr：%q", stderr.String())
	}
}

func TestEnrollRuntimeSources(t *testing.T) {
	fs, url := newFakeServer(t)

	t.Run("命令行参数持久化与重注册保留和清除", func(t *testing.T) {
		dir := dataDir(t, "")
		code, stdout, stderr := runCmd(
			"enroll", "--server", url, "--token", "good-token", "--name", "mac-01",
			"--runtime-source", "https://deploy:secretpw@proxy.corp.example.com/cache/",
			"--go-source", "official",
			"--node-source", "https://npmmirror.com/mirrors/node/",
			"--pnpm-source", "https://registry.npmmirror.com",
			"--cmake-source", "https://mirror.example.com/cmake",
			"--ninja-source", "https://mirror.example.com/ninja",
			"--sccache-source", "https://mirror.example.com/sccache",
			"--runtime-fallback",
		)
		if code != exitOK {
			t.Fatalf("退出码 = %d；stderr：%s", code, stderr)
		}
		if strings.Contains(stdout, "secretpw") || !strings.Contains(stdout, "https://***@proxy.corp.example.com/cache") {
			t.Errorf("stdout 未正确脱敏：%q", stdout)
		}
		cfg, err := runner.LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := toolchain.Sources{
			Default:            "https://deploy:secretpw@proxy.corp.example.com/cache",
			Go:                 "official",
			Node:               "https://npmmirror.com/mirrors/node",
			Pnpm:               "https://registry.npmmirror.com",
			CMake:              "https://mirror.example.com/cmake",
			Ninja:              "https://mirror.example.com/ninja",
			Sccache:            "https://mirror.example.com/sccache",
			FallbackToOfficial: true,
		}
		if cfg.RuntimeSources != want {
			t.Fatalf("RuntimeSources = %+v，期望 %+v", cfg.RuntimeSources, want)
		}

		code, _, stderr = runCmd("enroll", "--token", "good-token", "--name", "mac-01", "--node-source", "-")
		if code != exitOK {
			t.Fatalf("重新注册退出码 = %d；stderr：%s", code, stderr)
		}
		cfg2, err := runner.LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		want.Node = ""
		if cfg2.RuntimeSources != want {
			t.Errorf("重新注册后 RuntimeSources = %+v，期望 %+v", cfg2.RuntimeSources, want)
		}
	})

	t.Run("交互式配置", func(t *testing.T) {
		dir := dataDir(t, "")
		input := strings.Join([]string{
			"https://proxy.example.com/dl",
			"official",
			"https://npmmirror.com/mirrors/node",
			"",
			"",
			"https://mirror.example.com/cmake",
			"",
			"official",
			"y",
		}, "\n") + "\n"
		var out, errOut bytes.Buffer
		a := &app{stdin: strings.NewReader(input), stdout: &out, stderr: &errOut}
		code := a.exitCode(a.execute(t.Context(), []string{
			"enroll", "--server", url, "--token", "good-token", "--name", "mac-02", "--interactive",
		}))
		if code != exitOK {
			t.Fatalf("交互注册退出码 = %d；stderr：%s", code, errOut.String())
		}
		cfg, err := runner.LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := toolchain.Sources{
			Default:            "https://proxy.example.com/dl",
			Go:                 "official",
			Node:               "https://npmmirror.com/mirrors/node",
			CMake:              "https://mirror.example.com/cmake",
			Sccache:            "official",
			FallbackToOfficial: true,
		}
		if cfg.RuntimeSources != want {
			t.Errorf("交互保存的 RuntimeSources = %+v，期望 %+v", cfg.RuntimeSources, want)
		}
	})

	t.Run("无效配置或中断输入时不消耗注册令牌且不泄露密码", func(t *testing.T) {
		cases := []struct {
			name     string
			args     []string
			stdin    string
			wantCode int
		}{
			{
				name:     "非法scheme",
				args:     []string{"enroll", "--server", url, "--token", "good-token", "--node-source", "ftp://user:secretpw@mirror.example.com/node"},
				wantCode: exitError,
			},
			{
				name:     "单斜杠畸形地址配合interactive提前拦截",
				args:     []string{"enroll", "--server", url, "--token", "good-token", "--node-source", "https:/user:secretpw@mirror.example.com/node", "--interactive"},
				wantCode: exitError,
			},
			{
				name:     "空字符串flag拒绝",
				args:     []string{"enroll", "--server", url, "--token", "good-token", "--node-source", "   "},
				wantCode: exitUsage,
			},
			{
				name:     "交互中途EOF中止",
				args:     []string{"enroll", "--server", url, "--token", "good-token", "--interactive"},
				stdin:    "",
				wantCode: exitError,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dataDir(t, "")
				fs.mu.Lock()
				before := len(fs.enrolls)
				fs.mu.Unlock()

				var out, errOut bytes.Buffer
				a := &app{stdin: strings.NewReader(tc.stdin), stdout: &out, stderr: &errOut}
				code := a.exitCode(a.execute(t.Context(), tc.args))
				if code != tc.wantCode {
					t.Errorf("退出码 = %d，期望 %d；stderr：%s", code, tc.wantCode, errOut.String())
				}
				if strings.Contains(out.String(), "secretpw") || strings.Contains(errOut.String(), "secretpw") {
					t.Errorf("输出泄露了密码：stdout=%q stderr=%q", out.String(), errOut.String())
				}

				fs.mu.Lock()
				after := len(fs.enrolls)
				fs.mu.Unlock()
				if after != before {
					t.Errorf("失败时不应向 Server 发起 Enroll（%d → %d）", before, after)
				}
			})
		}
	})
}

func TestRunEphemeralUsage(t *testing.T) {
	dataDir(t, "")
	t.Setenv("KILN_SERVER", "")
	t.Setenv("KILN_ENROLL_TOKEN", "")
	t.Setenv("KILN_RUNNER_NAME", "")

	tests := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "缺少 server 和 token", args: []string{"run-ephemeral"}, wantCode: exitUsage},
		{name: "缺少 token", args: []string{"run-ephemeral", "--server", "https://kiln.example.com"}, wantCode: exitUsage},
		{name: "未知参数", args: []string{"run-ephemeral", "--bogus"}, wantCode: exitUsage},
		{name: "多余位置参数", args: []string{"run-ephemeral", "--server", "s", "--token", "t", "extra"}, wantCode: exitUsage},
		{name: "不支持的 cloud-metadata", args: []string{"run-ephemeral", "--server", "s", "--token", "t", "--cloud-metadata", "aws"}, wantCode: exitUsage},
		{name: "非法 idle-timeout", args: []string{"run-ephemeral", "--server", "s", "--token", "t", "--idle-timeout", "0s"}, wantCode: exitUsage},
		{name: "非法 first-idle-timeout", args: []string{"run-ephemeral", "--server", "s", "--token", "t", "--first-idle-timeout", "-1s"}, wantCode: exitUsage},
		{name: "非法 max-lifetime", args: []string{"run-ephemeral", "--server", "s", "--token", "t", "--max-lifetime", "0s"}, wantCode: exitUsage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr); code != tt.wantCode {
				t.Errorf("退出码 = %d，期望 %d；stderr：%s", code, tt.wantCode, stderr.String())
			}
		})
	}
}

func TestRunEphemeralEnrollsAndRetires(t *testing.T) {
	fs, url := newFakeServer(t)
	fs.enrollEphemeral = true
	fs.enrollSpot = true
	fs.enrollIdleSec = 600
	fs.enrollFirstSec = 1
	fs.enrollMaxSec = 3600

	dir := dataDir(t, "")
	t.Setenv("KILN_SERVER", url)
	t.Setenv("KILN_ENROLL_TOKEN", "good-token")
	t.Setenv("KILN_RUNNER_NAME", "ep-from-env")

	var poweredOff atomic.Int32
	var out, errOut bytes.Buffer
	a := &app{
		stdout: &out,
		stderr: &errOut,
		poweroffFn: func() error {
			poweredOff.Add(1)
			return nil
		},
	}
	code := a.exitCode(a.execute(t.Context(), []string{
		"run-ephemeral",
		"--first-idle-timeout", "120ms",
		"--poweroff-on-exit",
	}))
	if code != exitOK {
		t.Fatalf("退出码 = %d；stderr：%s", code, errOut.String())
	}
	if poweredOff.Load() != 1 {
		t.Errorf("poweroffFn 调用 %d 次，期望 1 次", poweredOff.Load())
	}

	cfg, err := runner.LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upgrade != nil || !cfg.UpgradeEnabled() {
		t.Errorf("run-ephemeral 不应向 config.toml 持久化 upgrade = false：Upgrade=%v UpgradeEnabled=%v", cfg.Upgrade, cfg.UpgradeEnabled())
	}
	rawCfg, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), "upgrade = false") {
		t.Errorf("config.toml 不应被写入 upgrade = false：\n%s", rawCfg)
	}
	st, err := cfg.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if !st.Ephemeral || !st.Spot || st.Name != "ep-from-env" || st.IdleTimeoutSeconds != 600 || st.FirstIdleTimeoutSeconds != 1 || st.MaxLifetimeSeconds != 3600 {
		t.Errorf("保存的状态 = %+v", st)
	}
	fs.mu.Lock()
	retires := slices.Clone(fs.retires)
	fs.mu.Unlock()
	if !slices.Equal(retires, []string{"first_idle"}) {
		t.Errorf("retires = %v，期望 [first_idle]", retires)
	}
}

func TestPrepareCacheDiskCommand(t *testing.T) {
	t.Run("参数校验错误返回退出码 2", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"缺少 cloud", []string{"prepare-cache-disk"}},
			{"不支持的 cloud", []string{"prepare-cache-disk", "--cloud", "aws"}},
			{"非法 device-name 路径穿越", []string{"prepare-cache-disk", "--cloud", "gcp", "--device-name", "../bad"}},
			{"空 device-name", []string{"prepare-cache-disk", "--cloud", "gcp", "--device-name", " "}},
			{"负数 size-gb", []string{"prepare-cache-disk", "--cloud", "gcp", "--size-gb", "-1"}},
			{"多余位置参数", []string{"prepare-cache-disk", "--cloud", "gcp", "extra"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				if code := run(tc.args, &stdout, &stderr); code != exitUsage {
					t.Fatalf("退出码 = %d，期望 %d；stderr=%s", code, exitUsage, stderr.String())
				}
				if stdout.Len() != 0 {
					t.Fatalf("错误时 stdout 应为空，实际 %q", stdout.String())
				}
			})
		}
	})

	t.Run("成功仅向 stdout 输出 KILN_CACHE_DIR 且透传参数", func(t *testing.T) {
		var gotOpts runner.CacheDiskOptions
		var stdout, stderr bytes.Buffer
		a := &app{
			stdout: &stdout,
			stderr: &stderr,
			prepareCacheDiskFn: func(_ context.Context, opts runner.CacheDiskOptions) string {
				gotOpts = opts
				_, _ = opts.Stderr.Write([]byte("kiln: info: mounted\n"))
				return `K:\kiln`
			},
		}
		code := a.exitCode(a.execute(t.Context(), []string{
			"prepare-cache-disk", "--cloud", "GCP", "--device-name", "my-cache", "--size-gb", "150", "--metadata-url", "http://127.0.0.1:9999/disks",
		}))
		if code != exitOK {
			t.Fatalf("退出码 = %d，期望 0；stderr=%s", code, stderr.String())
		}
		if stdout.String() != "K:\\kiln\n" {
			t.Fatalf("stdout = %q，期望 \"K:\\\\kiln\\n\"", stdout.String())
		}
		if !strings.Contains(stderr.String(), "mounted") {
			t.Fatalf("日志应输出到 stderr：%q", stderr.String())
		}
		if gotOpts.Cloud != "gcp" || gotOpts.DeviceName != "my-cache" || gotOpts.SizeGB != 150 || gotOpts.MetadataURL != "http://127.0.0.1:9999/disks" {
			t.Fatalf("透传参数不符：%+v", gotOpts)
		}
	})

	t.Run("降级失败时 stdout 为空、stderr 有告警、退出码 0", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		a := &app{
			stdout: &stdout,
			stderr: &stderr,
			prepareCacheDiskFn: func(_ context.Context, opts runner.CacheDiskOptions) string {
				_, _ = opts.Stderr.Write([]byte("kiln: warning: fallback\n"))
				return ""
			},
		}
		code := a.exitCode(a.execute(t.Context(), []string{"prepare-cache-disk", "--cloud", "gcp"}))
		if code != exitOK || stdout.Len() != 0 || !strings.Contains(stderr.String(), "fallback") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})
}
