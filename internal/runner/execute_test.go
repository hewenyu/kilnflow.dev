package runner

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/actionkey"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// stepEnv 从日志中取出 step 打印的 `ENV:KEY=VALUE` 环境变量。
func stepEnv(log string) map[string]string {
	env := map[string]string{}
	for l := range strings.SplitSeq(log, "\n") {
		l = strings.TrimRight(l, "\r")
		if kv, ok := strings.CutPrefix(l, "ENV:"); ok {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
	}
	return env
}

func lookupStepEnv(env map[string]string, key string) (string, bool) {
	return lookupEnvMap(env, key)
}

const (
	printEnv     = "env | sed 's/^/ENV:/'"
	printEnvPwsh = `Get-ChildItem Env: | ForEach-Object { "ENV:$($_.Name)=$($_.Value)" }`
)

// host executor 的 step 只看到 Kiln 设置的环境变量（PLAN #8.5、#17.1）：Runner 自己的环境不会泄漏进去。
func TestExecuteHostEnv(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	if runtime.GOOS == "windows" {
		extra := []string{`C:\opt\extra\bin`}
		r := newTestRunner(t, fs, func(c *Config) { c.ExtraPath = extra })
		spec := hostJob(1, &runnerv1.Step{Name: "env", Run: printEnvPwsh, Env: map[string]string{"OVERRIDE": "step"}})
		spec.Env = map[string]string{"WS_FILE": workflow.WorkspacePlaceholder + "/x", "JOB_VAR": "job", "OVERRIDE": "job"}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

		root := r.workDir(1)
		ws := filepath.Join(root, attemptWorkspaceDir)
		home := filepath.Join(root, attemptHomeDir)
		tmp := filepath.Join(root, attemptTmpDir)
		want := map[string]string{
			"HOME":              home,
			"TMPDIR":            tmp,
			"TEMP":              tmp,
			"TMP":               tmp,
			"USERPROFILE":       home,
			"APPDATA":           filepath.Join(home, "AppData", "Roaming"),
			"LOCALAPPDATA":      filepath.Join(home, "AppData", "Local"),
			"KILN_WORKSPACE":    ws,
			"KILN_CPU_COUNT":    "7",
			"CI":                "true",
			"KILN":              "true",
			"TZ":                "UTC",
			"SOURCE_DATE_EPOCH": "315532800",
			"LANG":              "C.UTF-8",
			"PATH":              (&hostExec{extraPath: extra}).basePath(),
			"HTTP_PROXY":        noNetworkProxy,
			"HTTPS_PROXY":       noNetworkProxy,
			"ALL_PROXY":         noNetworkProxy,
			"NO_PROXY":          noNetworkNoProxy,
			"WS_FILE":           ws + "/x",
			"JOB_VAR":           "job",
			"OVERRIDE":          "step",
		}
		env := stepEnv(log)
		gotPath, _ := lookupStepEnv(env, "PATH")
		wantPath := (&hostExec{extraPath: extra}).basePath()
		if pwsh, err := exec.LookPath("pwsh"); err == nil {
			gotPath = strings.TrimPrefix(gotPath, filepath.Dir(pwsh)+";")
		}
		if gotPath != wantPath {
			t.Errorf("PATH = %q，期望 %q", gotPath, wantPath)
		}
		delete(want, "PATH")
		for k, v := range want {
			gotVal, _ := lookupStepEnv(env, k)
			if gotVal != v {
				t.Errorf("%s = %q，期望 %q", k, gotVal, v)
			}
		}
		want["PATH"] = wantPath
		if pe, _ := lookupStepEnv(env, "PATHEXT"); pe == "" {
			t.Error("PATHEXT 不应为空")
		}
		allowed := map[string]bool{}
		for _, k := range []string{
			"PATHEXT", "SYSTEMROOT", "WINDIR", "SYSTEMDRIVE", "COMSPEC",
			"PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMDATA",
			"NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS", "USERNAME",
			"PSMODULEPATH", "PSEXECUTIONPOLICYPREFERENCE", "POWERSHELL_DISTRIBUTION_CHANNEL",
			"GIT_EXEC_PATH", "GIT_TERMINAL_PROMPT",
			strings.ToUpper(gitSocketEnv), strings.ToUpper(gitRealExecEnv),
		} {
			allowed[k] = true
		}
		for k := range want {
			allowed[strings.ToUpper(k)] = true
		}
		for k, v := range env {
			uk := strings.ToUpper(k)
			if !allowed[uk] && !strings.HasPrefix(uk, "GIT_CONFIG_") {
				t.Errorf("step 中出现了不该有的环境变量 %s=%s", k, v)
			}
		}
		return
	}
	r := newTestRunner(t, fs, func(c *Config) { c.ExtraPath = []string{"/opt/extra/bin"} })
	spec := hostJob(1, &runnerv1.Step{Name: "env", Shell: "bash", Run: printEnv, Env: map[string]string{"OVERRIDE": "step"}})
	spec.Env = map[string]string{"WS_FILE": workflow.WorkspacePlaceholder + "/x", "JOB_VAR": "job", "OVERRIDE": "job"}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	root := r.workDir(1)
	ws := filepath.Join(root, attemptWorkspaceDir)
	lang := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		lang = "en_US.UTF-8"
	}
	want := map[string]string{
		"HOME":              filepath.Join(root, attemptHomeDir),
		"TMPDIR":            filepath.Join(root, attemptTmpDir),
		"KILN_WORKSPACE":    ws,
		"KILN_CPU_COUNT":    "7",
		"CI":                "true",
		"KILN":              "true",
		"TZ":                "UTC",
		"SOURCE_DATE_EPOCH": "315532800",
		"LANG":              lang,
		"SHELL":             "/bin/bash",
		"PATH":              "/opt/extra/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		// network: false 时代理指向不可用的地址，NO_PROXY 只有本机地址
		"HTTP_PROXY": noNetworkProxy, "HTTPS_PROXY": noNetworkProxy, "ALL_PROXY": noNetworkProxy,
		"http_proxy": noNetworkProxy, "https_proxy": noNetworkProxy, "all_proxy": noNetworkProxy,
		"NO_PROXY": noNetworkNoProxy, "no_proxy": noNetworkNoProxy,
		"WS_FILE":  ws + "/x", // 工作区占位符在执行时替换
		"JOB_VAR":  "job",
		"OVERRIDE": "step", // step 的 env 覆盖 job 的 env
	}
	env := stepEnv(log)
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q，期望 %q", k, env[k], v)
		}
	}
	if env["USER"] == "" || env["USER"] != env["LOGNAME"] {
		t.Errorf("USER = %q，LOGNAME = %q", env["USER"], env["LOGNAME"])
	}
	// bash 自己设置的变量之外，不能有其他变量
	allowed := map[string]bool{"USER": true, "LOGNAME": true, "PWD": true, "SHLVL": true, "_": true, "OLDPWD": true}
	// git 凭据通道的设置（值见 TestGitAccessApply、TestStepGitFetchPerTransport）
	for _, k := range []string{"GIT_EXEC_PATH", "GIT_TERMINAL_PROMPT", gitSocketEnv, gitRealExecEnv} {
		allowed[k] = true
	}
	for k := range env {
		if _, ok := want[k]; !ok && !allowed[k] && !strings.HasPrefix(k, "GIT_CONFIG_") {
			t.Errorf("step 中出现了不该有的环境变量 %s=%s", k, env[k])
		}
	}
}

// Runner 不信任收到的 toolcache 配置（纵深防御）：name 中的 .. 会逃出缓存根目录，env 会覆写关键变量，
// 两者都必须在执行前以用户错误失败（workflow 解析层已在 Server 侧拦截）。
func TestExecuteRejectsUnsafeToolcache(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		tc   *runnerv1.ToolCache
	}{
		{"name 逃逸", &runnerv1.ToolCache{Name: "../../etc", Env: "GOCACHE"}},
		{"name 分隔符", &runnerv1.ToolCache{Name: "a/b", Env: "GOCACHE"}},
		{"env PATH", &runnerv1.ToolCache{Name: "x", Env: "PATH"}},
		{"env GIT", &runnerv1.ToolCache{Name: "x", Env: "GIT_CONFIG_GLOBAL"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			spec := hostJob(1, bash("x", "true"))
			spec.Toolcache = []*runnerv1.ToolCache{c.tc}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUser)
			if !strings.Contains(got.Message, "toolcache") {
				t.Errorf("错误信息应说明 toolcache：%q", got.Message)
			}
		})
	}
}

// network: true 且没有配置 [proxy.host] 时不注入代理变量（也不继承 Runner 进程的代理）。
func TestExecuteHostNetwork(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("env", printEnv))
	spec.Network = true
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, pair := range proxyEnvPairs {
		for _, k := range pair {
			if v, ok := stepEnv(log)[k]; ok {
				t.Errorf("network: true 时不应设置 %s（%s）", k, v)
			}
		}
	}
}

// [proxy.host]：network: true 的 host job 中注入两种大小写的代理变量；workflow 的 env
// 覆盖 Runner 的配置（只写一种大小写也覆盖另一种）；代理 URL 中的密码在日志中脱敏。
func TestExecuteHostProxy(t *testing.T) {
	t.Parallel()
	// 密码中有 userinfo 需要转义的字符：注入环境变量的是编码形式 proxy%3Asecret&pw，也要脱敏
	const pw = "proxy:secret&pw"
	proxy := "http://kiln:proxy%3Asecret&pw@127.0.0.1:3128"
	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) {
		c.Proxy.Host = ProxySettings{HTTPProxy: proxy, HTTPSProxy: proxy, NoProxy: "localhost,.internal"}
	})
	step2 := &runnerv1.Step{Name: "step env", Shell: "bash", Run: "echo STEP:$HTTP_PROXY:$http_proxy", Env: map[string]string{"http_proxy": "http://step:1"}}
	if runtime.GOOS == "windows" {
		step2 = &runnerv1.Step{Name: "step env", Run: `Write-Output "STEP:$($env:HTTP_PROXY):$($env:http_proxy)"`, Env: map[string]string{"http_proxy": "http://step:1"}}
	}
	spec := hostJob(1,
		bash("env", printEnv),
		step2)
	spec.Network = true
	spec.Env = map[string]string{"https_proxy": "http://workflow:8080"}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, v := range []string{pw, "proxy%3Asecret&pw", "secret"} {
		if strings.Contains(log, v) {
			t.Errorf("日志中出现了代理密码 %q：\n%s", v, log)
		}
	}
	env := stepEnv(log)
	masked := "http://kiln:***@127.0.0.1:3128"
	for k, v := range map[string]string{
		"HTTP_PROXY": masked, "http_proxy": masked,
		"HTTPS_PROXY": "http://workflow:8080", "https_proxy": "http://workflow:8080",
		"NO_PROXY": "localhost,.internal", "no_proxy": "localhost,.internal",
	} {
		if gotVal, _ := lookupStepEnv(env, k); gotVal != v {
			t.Errorf("%s = %q，期望 %q", k, gotVal, v)
		}
	}
	if v, ok := lookupStepEnv(env, "ALL_PROXY"); ok {
		t.Errorf("没有配置时不设置 ALL_PROXY：%q", v)
	}
	if !strings.Contains(log, "STEP:http://step:1:http://step:1") {
		t.Errorf("step 的 env 应覆盖两种大小写：\n%s", log)
	}
}

// 经带认证的代理执行 curl -v：调试输出中的 Proxy-Authorization: Basic base64(用户名:密码) 也要脱敏。
func TestExecuteHostProxyBasicAuthMasked(t *testing.T) {
	t.Parallel()
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("没有 curl")
	}
	const user, pw = "kiln-user", "kiln-proxy-pw"
	basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + pw))
	var mu sync.Mutex
	var gotAuth string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Proxy-Authorization")
		mu.Unlock()
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer proxy.Close()
	proxyURL := "http://" + user + ":" + pw + "@" + strings.TrimPrefix(proxy.URL, "http://")
	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) { c.Proxy.Host = ProxySettings{HTTPProxy: proxyURL} })
	spec := hostJob(1, bash("curl", "'"+filepath.ToSlash(curl)+"' -sS -v --max-time 10 http://kiln-proxy-test.invalid/"))
	spec.Network = true
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Basic "+basic {
		t.Fatalf("代理收到的 Proxy-Authorization = %q", gotAuth)
	}
	if !strings.Contains(log, "Proxy-Authorization: Basic ***") {
		t.Errorf("日志中应有脱敏后的 Proxy-Authorization：\n%s", log)
	}
	for _, v := range []string{basic, pw} {
		if strings.Contains(log, v) {
			t.Errorf("日志中出现了代理凭证 %q：\n%s", v, log)
		}
	}
}

// network: false 的 host job：配置了 [proxy.host]，workflow 或 step 的 env 写了代理或 NO_PROXY（大小写混用）
// 也不能恢复外网访问。
func TestExecuteHostNoNetworkLocked(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) {
		c.Proxy.Host = ProxySettings{HTTPProxy: "http://127.0.0.1:3128", HTTPSProxy: "http://127.0.0.1:3128"}
	})
	spec := hostJob(1, &runnerv1.Step{Name: "env", Shell: "bash", Run: printEnv, Env: map[string]string{"HTTP_PROXY": "http://step:1", "all_proxy": "socks5://step:1"}})
	spec.Env = map[string]string{"https_proxy": "http://workflow:8080", "NO_PROXY": "*", "no_proxy": "*"}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	env := stepEnv(log)
	for _, pair := range proxyEnvPairs {
		want := noNetworkProxy
		if pair[0] == "NO_PROXY" {
			want = noNetworkNoProxy
		}
		for _, k := range pair {
			if gotVal, _ := lookupStepEnv(env, k); gotVal != want {
				t.Errorf("%s = %q，期望 %q", k, gotVal, want)
			}
		}
	}
}

// step 的执行：退出码、continue-on-error、shell、working-directory。
func TestExecuteSteps(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		steps    []*runnerv1.Step
		outcome  runnerv1.Outcome
		class    string
		exitCode int32
		logHas   []string
		logLacks []string
	}{
		{
			name:    "全部成功，按顺序执行",
			steps:   []*runnerv1.Step{bash("one", "echo first-step"), bash("", "echo second-step")},
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
			// 没有名称的 step 用脚本的第一行作为名称
			logHas: []string{"[1/2] one", "first-step", "[2/2] echo second-step", "second-step", "结果：成功"},
		},
		{
			name:     "非零退出码使 job 失败，之后的 step 不执行",
			steps:    []*runnerv1.Step{bash("fail", "echo before\nexit 3\necho after"), bash("next", "echo not-run")},
			outcome:  runnerv1.Outcome_OUTCOME_FAILED,
			class:    classUser,
			exitCode: 3,
			logHas:   []string{"before", `step "fail" 失败，退出码 3`},
			logLacks: []string{"after", "not-run"},
		},
		{
			name:     "bash 带 -eo pipefail：管道中的失败也会让 step 失败",
			steps:    []*runnerv1.Step{bash("pipe", "false | true\necho unreachable")},
			outcome:  runnerv1.Outcome_OUTCOME_FAILED,
			class:    classUser,
			exitCode: 1,
			logLacks: []string{"unreachable"},
		},
		{
			name: "continue-on-error 的 step 失败后继续",
			steps: []*runnerv1.Step{
				{Name: "flaky", Run: "exit 5", ContinueOnError: true},
				bash("next", "echo still-runs"),
			},
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
			logHas:  []string{"退出码 5（continue-on-error，继续）", "still-runs"},
		},
		{
			name:    "shell: sh",
			steps:   []*runnerv1.Step{{Name: "sh", Run: "echo from-sh", Shell: "sh"}},
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
			logHas:  []string{"from-sh"},
		},
		{
			name:    "自定义 shell 模板替换为脚本路径",
			steps:   []*runnerv1.Step{{Name: "custom", Run: "echo custom-shell", Shell: "bash --noprofile {0}"}},
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
			logHas:  []string{"custom-shell"},
		},
		{
			name:    "不支持的 shell 是用户错误",
			steps:   []*runnerv1.Step{{Name: "fish", Run: "echo x", Shell: "fish"}},
			outcome: runnerv1.Outcome_OUTCOME_FAILED,
			class:   classUser,
			logHas:  []string{`不支持的 shell "fish"`},
		},
		{
			name: "working-directory 相对工作区",
			steps: []*runnerv1.Step{
				bash("mk", "mkdir -p sub/dir && echo inner > sub/dir/f"),
				{Name: "cd", Run: "cat f", WorkingDirectory: "sub/dir"},
			},
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
			logHas:  []string{"inner"},
		},
		{
			name:    "working-directory 不存在是用户错误",
			steps:   []*runnerv1.Step{{Name: "cd", Run: "true", WorkingDirectory: "missing"}},
			outcome: runnerv1.Outcome_OUTCOME_FAILED,
			class:   classUser,
			logHas:  []string{`working-directory "missing" 不存在`},
		},
		{
			name:    "命令不在 PATH 中",
			steps:   []*runnerv1.Step{{Name: "py", Run: "x", Shell: "no-such-interpreter-kiln {0}"}},
			outcome: runnerv1.Outcome_OUTCOME_FAILED,
			class:   classUser,
			logHas:  []string{"启动 no-such-interpreter-kiln 失败"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			got, log := runJob(t, r, fs, hostJob(1, c.steps...))
			wantOutcome(t, got, log, c.outcome, c.class)
			if got.ExitCode != c.exitCode {
				t.Errorf("exit_code = %d，期望 %d", got.ExitCode, c.exitCode)
			}
			for _, s := range c.logHas {
				if !strings.Contains(log, s) {
					t.Errorf("日志中没有 %q：\n%s", s, log)
				}
			}
			for _, s := range c.logLacks {
				if strings.Contains(log, s) {
					t.Errorf("日志中不应有 %q：\n%s", s, log)
				}
			}
		})
	}
}

// 超时后结束 step 的整个进程组，结果为 timed_out。
func TestExecuteTimeout(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("slow", "sleep 30"), bash("next", "echo not-run"))
	spec.TimeoutSeconds = 1
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_TIMED_OUT, classTimeout)
	if !strings.Contains(got.Message, "超过 1s") {
		t.Errorf("message = %q", got.Message)
	}
	if strings.Contains(log, "not-run") {
		t.Error("超时后不应继续执行之后的 step")
	}
	if el := time.Since(start); el > 15*time.Second {
		t.Errorf("超时后用了 %s 才结束", el)
	}
}

// heartbeatAtStep 返回一个心跳钩子：Runner 上报已经开始执行 step 后调用 f 一次。
func heartbeatAtStep(f func() (*runnerv1.HeartbeatResponse, error)) func(*runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
	return func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
		if req.CurrentStep < 0 {
			return nil, nil
		}
		return f()
	}
}

// 心跳响应中带取消指令时，结束正在执行的 step，结果为 cancelled；step 收到的是 SIGTERM。
func TestExecuteCancelByHeartbeat(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	// 租约 1 秒：心跳间隔为 250ms
	spec := hostJob(1, bash("wait", "trap 'echo got-sigterm; exit 1' TERM\necho started\nsleep 30 &\nwait"), bash("next", "echo not-run"))
	spec.LeaseTtlSeconds = 1
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		return &runnerv1.HeartbeatResponse{CancelRequested: true}, nil
	})
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_CANCELLED, "")
	for _, s := range []string{"收到取消指令", "结果：已取消"} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
	if strings.Contains(log, "not-run") {
		t.Error("取消后不应继续执行之后的 step")
	}
	if el := time.Since(start); el > 15*time.Second {
		t.Errorf("取消后用了 %s 才结束", el)
	}
	if got.Ref.Epoch != testEpoch {
		t.Errorf("提交的 epoch = %d，期望 %d", got.Ref.Epoch, testEpoch)
	}
}

// 心跳返回 STALE_EPOCH：attempt 已不属于本 Runner，立即停止并且不提交结果。
func TestExecuteStaleEpoch(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("wait", "sleep 30"))
	spec.LeaseTtlSeconds = 1
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		return nil, rpcerr.StaleEpoch()
	})
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	if got != nil {
		t.Fatalf("epoch 过期后不应提交结果，实际提交了 %s；日志：\n%s", got.Outcome, log)
	}
	if el := time.Since(start); el > 15*time.Second {
		t.Errorf("epoch 过期后用了 %s 才结束", el)
	}
}

// 连续连不上 Server 超过上限（PLAN #6.3）：Runner 自行停止 job，结果为 infra.disconnected。
// 普通 job 的上限是 runner_max_disconnected，有副作用的 job 是租约时长（#6.7）。
func TestExecuteDisconnected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		effects bool
		limit   time.Duration // Runner 的 runner_max_disconnected
	}{
		{"普通 job", false, time.Second},
		{"有副作用的 job 按租约时长", true, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			r.maxDisconnected = tc.limit
			spec := hostJob(1, bash("wait", "sleep 30"), bash("next", "echo not-run"))
			spec.LeaseTtlSeconds, spec.Effects = 1, tc.effects
			var stepBeats int
			var beatMu sync.Mutex
			fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
				if tc.effects {
					beatMu.Lock()
					stepBeats++
					first := stepBeats == 1
					beatMu.Unlock()
					if first {
						return nil, nil
					}
				}
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("网络不通"))
			})
			start := time.Now()
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classDisconnected)
			if el := time.Since(start); el > 15*time.Second {
				t.Errorf("连不上 Server 后用了 %s 才停止", el)
			}
			if !strings.Contains(log, "连不上 Kiln Server（上限 1s），停止执行") || strings.Contains(log, "not-run") {
				t.Errorf("日志：\n%s", log)
			}
		})
	}
}

// Server 不响应（心跳一直等不到结果）时同样按上限停止，不会因为等待单次心跳（heartbeatTimeout）而超过上限。
func TestExecuteDisconnectedHang(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("wait", "sleep 30"))
	spec.LeaseTtlSeconds, spec.Effects = 1, true
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // 先于 fake server 关闭执行，让挂起的请求返回
	var hangBeats int
	var hangMu sync.Mutex
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		hangMu.Lock()
		hangBeats++
		first := hangBeats == 1
		hangMu.Unlock()
		if first {
			return nil, nil
		}
		<-release
		return nil, nil
	})
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classDisconnected)
	if el := time.Since(start); el > heartbeatTimeout/2 {
		t.Errorf("Server 不响应时用了 %s 才停止（上限 1s）", el)
	}
}

// 短暂连不上 Server（没有超过上限）后恢复：job 照常执行完。
func TestExecuteDisconnectedRecovers(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	r.maxDisconnected = 2 * time.Second
	spec := hostJob(1, bash("wait", "sleep 3"))
	spec.LeaseTtlSeconds = 1 // 心跳间隔 250ms
	var mu sync.Mutex
	n := 0
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		// 每 4 次心跳（约 1 秒）中失败 3 次：断续连不上约 0.75 秒，每次都没有超过上限；总时长超过上限
		if n++; n%4 != 0 {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("网络不通"))
		}
		return nil, nil
	})
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
}

// Runner 退出（parent ctx 结束）时中断 step，仍然提交 infra.runner_shutdown 的结果。
func TestExecuteRunnerShutdown(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("wait", "sleep 30"))
	spec.LeaseTtlSeconds = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		cancel()
		return nil, nil
	})
	fs.register(spec)
	r.newJob(spec).run(ctx)
	got, log := completedJob(fs, 1)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classRunnerShutdown)
}

// 提交结果遇到临时错误时重试；结果只提交一次，带领取时的 epoch。
func TestExecuteCompleteRetry(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	fs.completeErrs = []error{connect.NewError(connect.CodeUnavailable, errors.New("Server 重启中"))}
	got, log := runJob(t, r, fs, hostJob(1, bash("ok", "true")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if n := len(fs.completeCalls()); n != 1 {
		t.Errorf("提交了 %d 次结果，期望 1 次", n)
	}
	if got.Ref.AttemptId != 1 || got.Ref.Epoch != testEpoch {
		t.Errorf("ref = %v", got.Ref)
	}
}

func TestExecuteEffectsConfirmsStepStart(t *testing.T) {
	t.Parallel()
	newEffectSpec := func(marker string) *runnerv1.JobSpec {
		spec := hostJob(1, bash("effect", `echo done > "$MARKER"`))
		spec.Effects = true
		spec.LeaseTtlSeconds = 60 // 周期心跳为 5s，远长于短 step 的执行时间
		spec.Env = map[string]string{"MARKER": marker}
		return spec
	}

	t.Run("step 0 启动前同步心跳确认落库", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)

		var (
			mu            sync.Mutex
			confirmed     bool
			existedAtBeat bool
		)
		fs.heartbeatHook = func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
			if req.CurrentStep == 0 {
				mu.Lock()
				if !confirmed {
					confirmed = true
					_, err := os.Stat(marker)
					existedAtBeat = err == nil
				}
				mu.Unlock()
			}
			return nil, nil
		}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		mu.Lock()
		defer mu.Unlock()
		if !confirmed {
			t.Fatal("effects job 在 step 0 启动前应同步上报 CurrentStep=0")
		}
		if existedAtBeat {
			t.Fatal("同步确认心跳应在 step 0 执行副作用之前完成")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("step 0 应已执行并写入标记文件：%v", err)
		}
	})

	t.Run("确认失败不执行副作用且不泄漏 started_step", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)

		var (
			mu    sync.Mutex
			steps []int32
		)
		fs.heartbeatHook = func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
			mu.Lock()
			steps = append(steps, req.CurrentStep)
			mu.Unlock()
			if req.CurrentStep >= 0 {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("网络中断"))
			}
			return nil, nil
		}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classExec)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("确认失败时绝不应执行 step 0 副作用（stat err=%v）", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(steps) < 2 || steps[len(steps)-1] != -1 {
			t.Fatalf("确认失败后收尾心跳不应上报 step>=0：steps=%v", steps)
		}
	})

	t.Run("确认时收到取消指令不执行副作用", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)
		fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
			return &runnerv1.HeartbeatResponse{CancelRequested: true}, nil
		})
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_CANCELLED, "")
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("取消时不应执行 step 0 副作用（stat err=%v）", err)
		}
	})

	t.Run("确认时收到 STALE_EPOCH 不执行副作用且不提交结果", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)
		fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
			return nil, rpcerr.StaleEpoch()
		})
		got, log := runJob(t, r, fs, spec)
		if got != nil {
			t.Fatalf("STALE_EPOCH 后不应提交结果：%s\n%s", got.Outcome, log)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("STALE_EPOCH 时不应执行 step 0 副作用（stat err=%v）", err)
		}
	})
}

type lockedLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// 提交结果时 epoch 已过期（例如 sweeper 已经回收了 attempt）：不再重试且按 Warn 记录日志。
func TestExecuteCompleteStale(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	var logs lockedLogBuf
	r.log = slog.New(slog.NewTextHandler(&logs, nil))
	fs.completeErrs = []error{rpcerr.StaleEpoch(), rpcerr.StaleEpoch()}
	got, _ := runJob(t, r, fs, hostJob(1, bash("ok", "true")))
	if got != nil {
		t.Fatalf("不应提交成功：%v", got)
	}
	fs.mu.Lock()
	rest := len(fs.completeErrs)
	fs.mu.Unlock()
	if rest != 1 {
		t.Errorf("STALE_EPOCH 后又重试了（剩余注入的错误 %d 个，期望 1 个）", rest)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "提交结果被拒") {
		t.Errorf("STALE_EPOCH 应按 WARN 记录提交结果被拒，实际日志：%s", out)
	}
	if strings.Contains(out, "level=ERROR") {
		t.Errorf("STALE_EPOCH 不应记录 ERROR 级别日志，实际日志：%s", out)
	}
}

// 基础设施错误按阶段分类（PLAN #6.4）。
func TestExecuteInfraErrors(t *testing.T) {
	t.Parallel()
	rtDigest := cas.Digest([]byte("runtime"))
	cases := []struct {
		name  string
		setup func(t *testing.T, fs *fakeServer, r *Runner, spec *runnerv1.JobSpec)
		class string
	}{
		{
			name: "获取凭证失败",
			setup: func(_ *testing.T, fs *fakeServer, _ *Runner, _ *runnerv1.JobSpec) {
				fs.secretsErr = connect.NewError(connect.CodeNotFound, errors.New("attempt 不存在"))
			},
			class: classCredentials,
		},
		{
			name: "源码拉取失败",
			setup: func(t *testing.T, _ *fakeServer, _ *Runner, spec *runnerv1.JobSpec) {
				t.Helper()
				spec.Source = &runnerv1.Source{RepoId: 1, Repository: "o/r", CloneUrl: "file://" + filepath.Join(t.TempDir(), "missing"), Sha: strings.Repeat("a", 40)}
			},
			class: classFetch,
		},
		{
			name: "不支持的 executor",
			setup: func(_ *testing.T, _ *fakeServer, _ *Runner, spec *runnerv1.JobSpec) {
				spec.Executor.Kind = "tart"
			},
			class: classPrepare,
		},
		{
			name: "不支持的 runtime",
			setup: func(_ *testing.T, _ *fakeServer, _ *Runner, spec *runnerv1.JobSpec) {
				spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "ruby", Version: "3.3.0", Platform: runnerkit.NativePlatform(), Digest: rtDigest}}
			},
			class: classRuntime,
		},
		{
			name: "runtime 的环境变量冲突",
			setup: func(t *testing.T, _ *fakeServer, r *Runner, spec *runnerv1.JobSpec) {
				t.Helper()
				a, b := cas.Digest([]byte("a")), cas.Digest([]byte("b"))
				installRuntime(t, r, "go", a, map[string]toolchain.EnvSpec{"GOROOT": {Path: "."}})
				installRuntime(t, r, "node", b, map[string]toolchain.EnvSpec{"GOROOT": {Path: "x"}})
				spec.Runtimes = []*runnerv1.RuntimeRef{
					{Name: "go", Version: "1", Platform: runnerkit.NativePlatform(), Digest: a},
					{Name: "node", Version: "1", Platform: runnerkit.NativePlatform(), Digest: b},
				}
			},
			class: classRuntime,
		},
		{
			name: "上游输出不存在",
			setup: func(_ *testing.T, _ *fakeServer, _ *Runner, spec *runnerv1.JobSpec) {
				spec.Fetch = []*runnerv1.FetchSpec{{From: "build.out", To: "deps", ManifestDigest: cas.Digest([]byte("missing"))}}
			},
			class: classFetch,
		},
		{
			name: "job 需要 buildkit 但 Runner 没有开启",
			setup: func(t *testing.T, _ *fakeServer, r *Runner, spec *runnerv1.JobSpec) {
				t.Helper()
				r.cfg.Docker, _ = fakeDocker(t)
				spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "alpine@sha256:abc", Platform: "linux/arm64", BuildkitImage: "moby/buildkit@sha256:" + strings.Repeat("b", 64)}
			},
			class: classPrepare,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			spec := hostJob(1, bash("never", "echo step-ran"))
			c.setup(t, fs, r, spec)
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, c.class)
			if strings.Contains(log, "step-ran") {
				t.Errorf("准备阶段失败后不应执行 step：\n%s", log)
			}
			if _, err := os.Stat(r.workDir(1)); err == nil {
				t.Error("失败后工作区应删除")
			}
		})
	}
}

// installRuntime 在 Runner 的 runtime 目录中放一个"已安装"的 runtime（带元数据），不访问网络。
func installRuntime(t *testing.T, r *Runner, name, digest string, env map[string]toolchain.EnvSpec) string {
	t.Helper()
	dir := r.cfg.path(rtDirName, strings.TrimPrefix(digest, cas.DigestPrefix))
	m := toolchain.Meta{Name: name, Version: "1", Platform: runnerkit.NativePlatform(), Digest: digest, Env: env}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, ".kiln-runtime.json"), string(b))
	return dir
}

// runtime 的环境变量按挂载点展开：PATH 前置、path、value。
func TestExecuteRuntimes(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	d := cas.Digest([]byte("go-runtime"))
	dir := installRuntime(t, r, "go", d, map[string]toolchain.EnvSpec{
		"PATH":        {PrependPaths: []string{"bin"}},
		"GOROOT":      {Path: "."},
		"GOTOOLCHAIN": {Value: "local", IsValue: true},
	})
	mustWrite(t, filepath.Join(dir, "bin", "kiln-test-tool"), "#!/bin/sh\necho tool-ran\n")
	if err := os.Chmod(filepath.Join(dir, "bin", "kiln-test-tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	step := bash("env", printEnv+"\nkiln-test-tool")
	wantPath := dir + "/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if runtime.GOOS == "windows" {
		mustWrite(t, filepath.Join(dir, "bin", "kiln-test-tool.cmd"), "@echo off\r\necho tool-ran\r\n")
		step = &runnerv1.Step{Name: "env", Run: printEnvPwsh + "\nkiln-test-tool"}
		wantPath = filepath.Join(dir, "bin") + ";" + (&hostExec{}).basePath()
	}
	spec := hostJob(1, step)
	spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "go", Version: "1", Platform: runnerkit.NativePlatform(), Digest: d}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	env := stepEnv(log)
	gotPath, _ := lookupStepEnv(env, "PATH")
	if runtime.GOOS == "windows" {
		if pwsh, err := exec.LookPath("pwsh"); err == nil {
			gotPath = strings.TrimPrefix(gotPath, filepath.Dir(pwsh)+";")
		}
	}
	if gotPath != wantPath {
		t.Errorf("PATH = %q，期望 %q", gotPath, wantPath)
	}
	if env["GOROOT"] != dir || env["GOTOOLCHAIN"] != "local" {
		t.Errorf("GOROOT = %q，GOTOOLCHAIN = %q", env["GOROOT"], env["GOTOOLCHAIN"])
	}
	if !strings.Contains(log, "tool-ran") {
		t.Errorf("runtime 中的命令没有执行：\n%s", log)
	}
	// 已经装好的 runtime：日志写明直接使用
	if want := "runtime go 1（" + runnerkit.NativePlatform() + "）：已安装，直接使用"; !strings.Contains(log, want) {
		t.Errorf("日志中没有 %q：\n%s", want, log)
	}
}

// toolcache 目录按 执行身份/仓库/平台/名称 持久保存，不随工作区删除（PLAN #4.6）。
func TestExecuteToolcache(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("tc", `echo "TC=$GOMODCACHE"; echo cached > "$GOMODCACHE/marker"`))
	spec.Source = &runnerv1.Source{RepoId: 42}
	spec.Toolcache = []*runnerv1.ToolCache{{Name: "gomod", Env: "GOMODCACHE"}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	dir := r.cfg.path(toolcacheDirName, "host", "42", strings.ReplaceAll(runnerkit.NativePlatform(), "/", "-"), "gomod")
	if !strings.Contains(log, "TC="+dir) {
		t.Errorf("GOMODCACHE 应为 %s：\n%s", dir, log)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "marker")); err != nil || string(b) != "cached\n" {
		t.Errorf("toolcache 中的文件：%q，%v", b, err)
	}
}

// secret 替换进脚本和 env，日志中的原文、base64 都被脱敏（PLAN #16.3）。
func TestExecuteSecrets(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const secret = "s3cr3t-value-123"
	fs.secrets = map[string]string{"TOKEN": secret}
	step := &runnerv1.Step{
		Name:  "use",
		Shell: "bash",
		Run:   `echo "env=$FROM_ENV"; echo "inline=${{ secrets.TOKEN }}"; printf %s "$FROM_ENV" | base64; test "$FROM_ENV" = "` + secret + `"`,
		Env:   map[string]string{"FROM_ENV": "${{ secrets.TOKEN }}"},
	}
	got, log := runJob(t, r, fs, hostJob(1, step))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, leak := range []string{secret, "czNjcjN0LXZhbHVlLTEyMw"} {
		if strings.Contains(log, leak) {
			t.Errorf("日志中出现了 secret（%s）：\n%s", leak, log)
		}
	}
	for _, s := range []string{"env=***", "inline=***"} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
}

// 提交给 Server 的结果说明（会显示在 Dashboard 和 Check Run 中）与日志一样脱敏：错误信息中可能带有命令输出。
func TestExecuteResultMessageMasked(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const secret = "s3cr3t-in-error-456"
	fs.secrets = map[string]string{"TOKEN": secret}
	spec := hostJob(1, bash("never", "true"))
	// git 的错误信息中带有 clone 地址
	spec.Source = &runnerv1.Source{RepoId: 1, Repository: "o/r", CloneUrl: "file://" + filepath.Join(t.TempDir(), secret), Sha: strings.Repeat("a", 40)}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classFetch)
	if strings.Contains(got.Message, secret) || !strings.Contains(got.Message, "***") {
		t.Errorf("结果说明没有脱敏：%s", got.Message)
	}
}

// 输出收集：目录、glob、单个文件，上传到 Server 的 CAS；Server 已有的对象不重复上传。
func TestExecuteOutputs(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	fs.putBlob([]byte("a")) // Server 已有 a.txt 的内容
	buildStep := bash("build", `mkdir -p dist/sub
printf a > dist/a.txt
printf b > dist/sub/b.bin && chmod +x dist/sub/b.bin
ln -s a.txt dist/link
printf r > report.txt`)
	buildStep.Env = map[string]string{"MSYS": "winsymlinks:nativestrict"}
	spec := hostJob(1, buildStep)
	spec.Outputs = []*runnerv1.OutputSpec{
		{Name: "dist", Path: "dist/"},
		{Name: "bins", Path: "dist/**/*.bin"},
		{Name: "report", Path: "report.txt"},
	}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !cas.ValidDigest(got.ResultManifestDigest) {
		t.Fatalf("result_manifest_digest = %q", got.ResultManifestDigest)
	}
	outs := readResult(t, fs, got.ResultManifestDigest)
	wantExec := runtime.GOOS != "windows"
	want := map[string][]cas.FileEntry{
		"dist": {
			{Path: "a.txt", Digest: cas.Digest([]byte("a")), Size: 1},
			{Path: "link", Symlink: "a.txt"},
			{Path: "sub/b.bin", Digest: cas.Digest([]byte("b")), Size: 1, Exec: wantExec},
		},
		"bins":   {{Path: "sub/b.bin", Digest: cas.Digest([]byte("b")), Size: 1, Exec: wantExec}},
		"report": {{Path: "report.txt", Digest: cas.Digest([]byte("r")), Size: 1}},
	}
	if len(outs) != len(want) {
		t.Fatalf("输出 = %v", outs)
	}
	for name, files := range want {
		om := outs[name]
		if om.Schema != cas.OutputSchema || !slices.Equal(om.Files, files) {
			t.Errorf("输出 %s = %+v，期望 %+v", name, om, files)
		}
	}
	for _, c := range []string{"b", "r"} {
		if b, ok := fs.blob(cas.Digest([]byte(c))); !ok || string(b) != c {
			t.Errorf("Server 的 CAS 中没有内容 %q", c)
		}
	}
	// b.bin 在两个输出中只上传一次，a.txt 不上传：b、r、3 个输出 manifest、1 个结果 manifest
	fs.mu.Lock()
	puts := fs.putCalls
	fs.mu.Unlock()
	if puts != 6 {
		t.Errorf("上传了 %d 个对象，期望 6 个", puts)
	}
	if !strings.Contains(log, "输出 dist：3 个文件") {
		t.Errorf("日志中没有输出的统计：\n%s", log)
	}
}

// 输出路径的错误是用户错误：不存在、没有匹配、符号链接指向工作区或输出目录之外。
func TestExecuteOutputErrors(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret"), "x")
	cases := []struct {
		name   string
		script string
		path   string
	}{
		{name: "不存在", script: "true", path: "dist/"},
		{name: "glob 没有匹配", script: "mkdir dist", path: "dist/*.zip"},
		{name: "符号链接指向输出目录之外", script: "mkdir dist && echo x > top && ln -s ../top dist/escape", path: "dist"},
		{name: "目录经由符号链接指向工作区之外", script: "ln -s '" + filepath.ToSlash(outside) + "' leak", path: "leak/secret"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			buildStep := bash("build", c.script)
			buildStep.Env = map[string]string{"MSYS": "winsymlinks:nativestrict"}
			spec := hostJob(1, buildStep)
			spec.Outputs = []*runnerv1.OutputSpec{{Name: "out", Path: c.path}}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUser)
			if !strings.HasPrefix(got.Message, "输出 out：") {
				t.Errorf("message = %q", got.Message)
			}
		})
	}
}

// fetch：上游输出从 Server 的 CAS 下载到工作区，step 可以直接使用；本地缓存的对象不再下载。
func TestExecuteFetch(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	toolContent, readmeContent := "#!/bin/sh\necho tool-from-upstream\n", "upstream readme\n"
	tool := fs.putBlob([]byte(toolContent))
	readme := fs.putBlob([]byte(readmeContent))
	mb, err := actionkey.Canonical(cas.OutputManifest{Schema: cas.OutputSchema, Files: []cas.FileEntry{
		{Path: "README", Digest: readme, Size: int64(len(readmeContent))},
		{Path: "bin/tool", Digest: tool, Size: int64(len(toolContent)), Exec: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m := fs.putBlob(mb)
	spec := hostJob(1, bash("use", "cat deps/README\n./deps/bin/tool"))
	spec.Fetch = []*runnerv1.FetchSpec{{From: "build.out", To: "deps", ManifestDigest: m}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, s := range []string{"fetch build.out → deps（2 个文件）", "upstream readme", "tool-from-upstream"} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
	for _, d := range []string{m, tool, readme} {
		if has, err := r.casStore().Has(t.Context(), d); err != nil || !has {
			t.Errorf("本地 CAS 缓存中没有 %s：%v", d, err)
		}
	}
	// 第二个 job：对象都在本地缓存中，Server 上删掉也不影响
	fs.mu.Lock()
	clear(fs.blobs)
	fs.mu.Unlock()
	got, log = runJob(t, r, fs, func() *runnerv1.JobSpec {
		s := hostJob(2, bash("use", "./deps/bin/tool"))
		s.Fetch = spec.Fetch
		return s
	}())
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
}

// 源码检出：用本地 git 仓库作为 clone 地址，只检出 inputs 选中的文件，没有 .git；输入摘要必须一致。
func TestExecuteSource(t *testing.T) {
	t.Parallel()
	repo, _ := newTestRepo(t)
	sha := commitFiles(t, repo, map[string]string{
		"src/main.go":           "package main\n",
		"docs/guide.md":         "# guide\n",
		".kiln/workflows/c.yml": "on: push\n",
	})
	// 与 Planner 相同的算法计算期望的输入摘要
	digestOf := func(inputs []string) string {
		m := workflow.NewInputMatcher(inputs)
		var sel []actionkey.TreeEntry
		for _, e := range parseLsTree([]byte(runGit(t, repo, "", "ls-tree", "-r", "-z", "--full-tree", sha))) {
			if m.Match(e.Path) {
				sel = append(sel, e)
			}
		}
		return actionkey.InputDigest(sel)
	}
	cases := []struct {
		name        string
		inputs      []string
		digest      string
		check       string
		outcome     runnerv1.Outcome
		class       string
		logContains string
	}{
		{
			name:    "只检出 inputs 选中的文件",
			inputs:  []string{"src/**"},
			digest:  digestOf([]string{"src/**"}),
			check:   "test -f src/main.go && test ! -e docs && test ! -e a.txt && test ! -e .git",
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
		},
		{
			name:    "默认 inputs：整个仓库，不含 .kiln/workflows",
			digest:  digestOf(nil),
			check:   "test -f src/main.go && test -f docs/guide.md && test -x bin/run.sh && test -L link && test ! -e .kiln/workflows/c.yml",
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
		},
		{
			name:        "输入摘要不一致",
			inputs:      []string{"src/**"},
			digest:      digestOf(nil),
			check:       "true",
			outcome:     runnerv1.Outcome_OUTCOME_INFRA_ERROR,
			class:       classFetch,
			logContains: "输入摘要不一致",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			spec := hostJob(1, bash("check", c.check))
			spec.Source = &runnerv1.Source{RepoId: 9, Repository: "o/r", CloneUrl: "file://" + repo, Sha: sha, Inputs: c.inputs, InputDigest: c.digest}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, c.outcome, c.class)
			if c.logContains != "" && !strings.Contains(got.Message, c.logContains) {
				t.Errorf("message = %q，应包含 %q", got.Message, c.logContains)
			}
		})
	}
}

// 同一个仓库的 commit 已在 bare 镜像中时不再拉取。
func TestExecuteSourceReusesMirror(t *testing.T) {
	t.Parallel()
	repo, _ := newTestRepo(t)
	sha := runGit(t, repo, "", "rev-parse", "HEAD")
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	src := &runnerv1.Source{RepoId: 9, Repository: "o/r", CloneUrl: "file://" + repo, Sha: sha}
	for i, wantFetch := range []bool{true, false} {
		spec := hostJob(int64(i+1), bash("check", "test -f a.txt"))
		spec.Source = src
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		if fetched := strings.Contains(log, "拉取 o/r@"); fetched != wantFetch {
			t.Errorf("第 %d 个 job：拉取 = %v，期望 %v", i+1, fetched, wantFetch)
		}
	}
	if _, err := os.Stat(r.cfg.path(gitDirName, "9.git", "HEAD")); err != nil {
		t.Errorf("没有 bare 镜像：%v", err)
	}
}

// 工作区清理：成功时删除；失败且 keep_on_failure 或配置了 keep_workspaces 时保留（PLAN #8.9）。
func TestExecuteWorkspaceCleanup(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		fail           bool
		keepOnFailure  bool
		keepWorkspaces bool
		kept           bool
	}{
		{name: "成功时删除"},
		{name: "失败时删除", fail: true},
		{name: "失败且 keep_on_failure 时保留", fail: true, keepOnFailure: true, kept: true},
		{name: "成功时 keep_on_failure 不生效", keepOnFailure: true},
		{name: "keep_workspaces 时保留", keepWorkspaces: true, kept: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs, func(cfg *Config) { cfg.KeepWorkspaces = c.keepWorkspaces })
			// 只读目录（例如 Go 模块缓存）也要能删除
			script := "mkdir -p ro/sub && touch ro/sub/f && chmod 555 ro/sub ro"
			if c.fail {
				script += "\nexit 1"
			}
			spec := hostJob(1, bash("work", script))
			spec.KeepOnFailure = c.keepOnFailure
			got, log := runJob(t, r, fs, spec)
			if got == nil {
				t.Fatalf("没有提交结果：\n%s", log)
			}
			_, err := os.Stat(filepath.Join(r.workDir(1), attemptWorkspaceDir, "ro", "sub", "f"))
			if kept := err == nil; kept != c.kept {
				t.Errorf("工作区保留 = %v，期望 %v", kept, c.kept)
			}
			if c.kept && !strings.Contains(log, "保留工作区："+r.workDir(1)) {
				t.Errorf("日志中没有保留工作区的说明：\n%s", log)
			}
			if c.kept {
				_ = runnerkit.RemoveTree(r.workDir(1)) // 让 t.TempDir 能清理
			}
		})
	}
}

// 日志按 offset 分段上传：超过单次上限的输出分多次追加，Server 上的内容完整、连续。
func TestExecuteLogChunks(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const lines = 250000 // 每行 11 字节，约 2.6MB，超过 maxAppendChunk
	got, log := runJob(t, r, fs, hostJob(1, bash("big", "awk 'BEGIN { for (i = 0; i < "+strconv.Itoa(lines)+"; i++) print \"abcdefghij\" }'")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if n := strings.Count(log, "abcdefghij\n"); n != lines {
		t.Errorf("日志中有 %d 行输出，期望 %d 行", n, lines)
	}
	fs.mu.Lock()
	calls := fs.appendCalls
	fs.mu.Unlock()
	if calls < 3 {
		t.Errorf("AppendLog 调用了 %d 次，期望分段上传（至少 3 次）", calls)
	}
	// 头部和结果行都在
	if !strings.HasPrefix(log, "\x1b[36m[kiln]\x1b[0m ci · test · run #1 · job #101 · attempt #1 · Runner test-runner\n") {
		t.Errorf("日志开头：%q", log[:min(len(log), 200)])
	}
	if !strings.Contains(log, "结果：成功") {
		t.Error("日志中没有结果行")
	}
}

// step 结束后，发送剩余日志和提交结果很慢时心跳仍要续约，否则 Server 可能在结果提交前判定租约过期、
// 把已经成功的 job 当作丢失重新调度。收尾期间收到的取消指令不再改变结果。
func TestHeartbeatDuringFinish(t *testing.T) {
	t.Parallel()
	const block = 1500 * time.Millisecond // 超过 1 秒的租约
	cases := []struct {
		name    string
		slowLog bool
		cancel  bool
		outcome runnerv1.Outcome
	}{
		{name: "发送剩余日志慢", slowLog: true, outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED},
		{name: "提交结果慢", outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED},
		{name: "取消后发送剩余日志慢", slowLog: true, cancel: true, outcome: runnerv1.Outcome_OUTCOME_CANCELLED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			script := "echo done"
			if tc.cancel {
				script = "sleep 30"
			}
			spec := hostJob(1, bash("build", script))
			spec.LeaseTtlSeconds = 1 // 心跳间隔 250ms

			var mu sync.Mutex
			var beats []time.Time
			var blockedFrom, blockedTo time.Time
			fs.heartbeatHook = func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
				mu.Lock()
				defer mu.Unlock()
				beats = append(beats, time.Now())
				return &runnerv1.HeartbeatResponse{CancelRequested: tc.cancel && req.CurrentStep >= 0}, nil
			}
			slow := func() {
				mu.Lock()
				if !blockedFrom.IsZero() {
					mu.Unlock()
					return
				}
				blockedFrom = time.Now()
				mu.Unlock()
				time.Sleep(block)
				mu.Lock()
				blockedTo = time.Now()
				mu.Unlock()
			}
			if tc.slowLog {
				fs.appendHook = func(req *runnerv1.AppendLogRequest) {
					if strings.Contains(string(req.Data), "结果：") {
						slow()
					}
				}
			} else {
				fs.completeHook = func(*runnerv1.CompleteRequest) { slow() }
			}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, tc.outcome, "")
			mu.Lock()
			defer mu.Unlock()
			if blockedFrom.IsZero() {
				t.Fatal("收尾时没有经过慢请求")
			}
			n := 0
			for _, b := range beats {
				if b.After(blockedFrom) && b.Before(blockedTo) {
					n++
				}
			}
			if n < 3 {
				t.Fatalf("收尾的 %s 内只收到 %d 次心跳，租约 1 秒会过期", block, n)
			}
			if strings.Count(log, "收到取消指令") > 1 {
				t.Errorf("取消指令只应记录一次：\n%s", log)
			}
		})
	}
}

func testNodeTarGz(t *testing.T, archiveDir, script string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     archiveDir + "/bin/node",
		Mode:     0o755,
		Size:     int64(len(script)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testNodeZip(t *testing.T, archiveDir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		archiveDir + "/node.cmd": "@echo off\r\necho mirror-node-ok\r\n",
		archiveDir + "/node":     "#!/bin/sh\necho mirror-node-ok\n",
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExecuteRuntimeSources(t *testing.T) {
	t.Parallel()
	plat := runnerkit.NativePlatform()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	var fileName string
	var tarball []byte
	if runtime.GOOS == "windows" {
		np := "win-" + arch
		fileName = "node-v24.24.0-" + np + ".zip"
		tarball = testNodeZip(t, "node-v24.24.0-"+np)
	} else {
		np := runtime.GOOS + "-" + arch
		fileName = "node-v24.24.0-" + np + ".tar.gz"
		tarball = testNodeTarGz(t, "node-v24.24.0-"+np, "#!/bin/sh\necho mirror-node-ok\n")
	}
	sumBytes := sha256.Sum256(tarball)
	sumHex := hex.EncodeToString(sumBytes[:])
	digest := cas.Digest(tarball)

	var (
		mu       sync.Mutex
		requests int
		corrupt  bool
	)
	const secretPw = "mirror-s3cr3t-9876"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("kiln:"+secretPw))
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		isCorrupt := corrupt
		mu.Unlock()
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/node/v24.24.0/SHASUMS256.txt":
			_, _ = w.Write([]byte(sumHex + "  " + fileName + "\n"))
		case "/node/v24.24.0/" + fileName:
			if isCorrupt {
				_, _ = w.Write([]byte("tampered-bytes"))
				return
			}
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mirror.Close)

	mirrorWithCreds := strings.Replace(mirror.URL, "http://", "http://kiln:"+secretPw+"@", 1) + "/node"
	redactedMirror := strings.Replace(mirror.URL, "http://", "http://***@", 1) + "/node"

	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) {
		c.RuntimeSources = toolchain.Sources{Node: mirrorWithCreds}
	})

	t.Run("摘要不匹配以infra.runtime失败并脱敏", func(t *testing.T) {
		mu.Lock()
		corrupt = true
		mu.Unlock()
		spec := hostJob(1, bash("check", "node"))
		spec.Network = false
		spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "node", Version: "24.24.0", Platform: plat, Digest: digest}}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classRuntime)
		if strings.Contains(log, secretPw) || strings.Contains(got.Message, secretPw) {
			t.Fatalf("失败日志或上报消息泄露了密码：\nlog=%s\nmsg=%s", log, got.Message)
		}
		if !strings.Contains(got.Message, toolchain.StageVerify) {
			t.Errorf("上报消息未包含校验失败环节：%s", got.Message)
		}
	})

	t.Run("镜像恢复后冷安装并执行", func(t *testing.T) {
		mu.Lock()
		corrupt = false
		requests = 0
		mu.Unlock()
		spec := hostJob(2, bash("check", "node"))
		spec.Network = false
		spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "node", Version: "24.24.0", Platform: plat, Digest: digest}}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		if strings.Contains(log, secretPw) {
			t.Fatalf("成功日志泄露了密码：\n%s", log)
		}
		if !strings.Contains(log, "从 "+redactedMirror+" 下载并安装") || !strings.Contains(log, "mirror-node-ok") {
			t.Errorf("日志缺少脱敏下载源或运行输出：\n%s", log)
		}
	})

	t.Run("相同摘要本地复用不访问镜像", func(t *testing.T) {
		mu.Lock()
		beforeReuse := requests
		mu.Unlock()
		spec := hostJob(3, bash("check", "node"))
		spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "node", Version: "24.24.0", Platform: plat, Digest: digest}}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		mu.Lock()
		afterReuse := requests
		mu.Unlock()
		if afterReuse != beforeReuse {
			t.Errorf("本地复用时仍访问了镜像源（%d → %d）", beforeReuse, afterReuse)
		}
		if !strings.Contains(log, "已安装，直接使用") {
			t.Errorf("复用日志未标明直接使用：\n%s", log)
		}
	})
}

// 缓存目录独立时：installRuntimes 先查 cacheDir/rt，未命中再只读回查 Dir/rt（Golden Image 预装），
// 命中预装版本时不调用 Touch、不被缓存盘 GC 淘汰、日志明确标明只读复用。
func TestExecutePreinstalledRuntimeFallback(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	cacheDir := t.TempDir()
	r := newTestRunner(t, fs, func(c *Config) { c.CacheDir = cacheDir })
	plat := runnerkit.NativePlatform()
	digest := cas.Digest([]byte("golden-image-go"))
	hex := strings.TrimPrefix(digest, cas.DigestPrefix)

	preDir := r.cfg.path(rtDirName, hex)
	envSpec := map[string]toolchain.EnvSpec{
		"PATH":        {PrependPaths: []string{"bin"}},
		"GOROOT":      {Path: "."},
		"GOTOOLCHAIN": {Value: "local", IsValue: true},
	}
	metaBytes, err := json.Marshal(toolchain.Meta{Name: "go", Version: "1.24.0", Platform: plat, Digest: digest, Env: envSpec})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(preDir, ".kiln-runtime.json"), string(metaBytes))
	if runtime.GOOS == "windows" {
		mustWrite(t, filepath.Join(preDir, "bin", "golden-tool.cmd"), "@echo off\r\necho from-golden\r\n")
	} else {
		mustWrite(t, filepath.Join(preDir, "bin", "golden-tool"), "#!/bin/sh\necho from-golden\n")
		if err := os.Chmod(filepath.Join(preDir, "bin", "golden-tool"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-40 * 24 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(preDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	step := bash("run", "golden-tool && echo GOROOT=$GOROOT")
	if runtime.GOOS == "windows" {
		step = &runnerv1.Step{Name: "run", Run: "golden-tool; Write-Output \"GOROOT=$env:GOROOT\""}
	}
	spec := hostJob(1, step)
	spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "go", Version: "1.24.0", Platform: plat, Digest: digest}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !strings.Contains(log, "from-golden") || !strings.Contains(log, "复用镜像预装版本（只读）") {
		t.Fatalf("日志应包含预装执行输出与只读复用标记：\n%s", log)
	}
	st, err := os.Stat(preDir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(oldTime) {
		t.Errorf("复用预装版本不应 Touch 修改 mtime：实际 %v，期望 %v", st.ModTime(), oldTime)
	}
	if exists(r.cfg.cachePath(rtDirName, hex)) {
		t.Error("命中系统盘预装版本时不应在缓存盘创建副本")
	}

	// 即使系统盘预装目录 mtime 超过 30 天，GC 与 Purge 也绝不扫描或删除它
	rep := GC(t.Context(), r.cfg, GCOptions{Evict: true}, slog.New(slog.DiscardHandler))
	if err := rep.Err(); err != nil {
		t.Fatal(err)
	}
	if !exists(preDir) {
		t.Fatal("GC 不应淘汰系统盘预装 runtime")
	}
	if inv, err := Inventory(t.Context(), r.cfg, ""); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range inv.Entries {
			if e.Kind == kindRuntime && e.Name == hex {
				t.Errorf("系统盘预装 runtime 不应计入缓存清单：%v", e)
			}
		}
	}

	// 缓存盘同时存在相同摘要时，优先复用缓存盘并刷新 mtime
	cacheRtDir := r.cfg.cachePath(rtDirName, hex)
	mustWrite(t, filepath.Join(cacheRtDir, ".kiln-runtime.json"), string(metaBytes))
	if runtime.GOOS == "windows" {
		mustWrite(t, filepath.Join(cacheRtDir, "bin", "golden-tool.cmd"), "@echo off\r\necho from-cache-disk\r\n")
	} else {
		mustWrite(t, filepath.Join(cacheRtDir, "bin", "golden-tool"), "#!/bin/sh\necho from-cache-disk\n")
		if err := os.Chmod(filepath.Join(cacheRtDir, "bin", "golden-tool"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(cacheRtDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	spec2 := hostJob(2, step)
	spec2.Runtimes = []*runnerv1.RuntimeRef{{Name: "go", Version: "1.24.0", Platform: plat, Digest: digest}}
	got2, log2 := runJob(t, r, fs, spec2)
	wantOutcome(t, got2, log2, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !strings.Contains(log2, "from-cache-disk") || !strings.Contains(log2, "已安装，直接使用") {
		t.Fatalf("缓存盘存在时应优先命中缓存盘：\n%s", log2)
	}
	st2, err := os.Stat(cacheRtDir)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().After(oldTime.Add(time.Hour)) {
		t.Errorf("命中缓存盘时应刷新 mtime：实际 %v", st2.ModTime())
	}
}
