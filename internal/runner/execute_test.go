package runner

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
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
			"GIT_TERMINAL_PROMPT",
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
	allowed := map[string]bool{"USER": true, "LOGNAME": true, "PWD": true, "SHLVL": true, "_": true, "OLDPWD": true, "GIT_TERMINAL_PROMPT": true}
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

func TestExecuteStepRunSubstWorkspaceOnly(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const secret = "top-secret-token-xyz"
	fs.secrets = map[string]string{"TOKEN": secret}
	step := &runnerv1.Step{
		Name:  "check",
		Shell: "bash",
		Run: `lit='${{ secrets.TOKEN }}'
want='$''{{ secrets.TOKEN }}'
test "$lit" = "$want"
test "${{ kiln.workspace }}" = "$KILN_WORKSPACE"
test "$JOB_SECRET" = "` + secret + `"
echo "ws=${{ kiln.workspace }}"
echo "lit=$lit"`,
	}
	spec := hostJob(1, step)
	spec.Env = map[string]string{"JOB_SECRET": "${{ secrets.TOKEN }}"}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if strings.Contains(log, secret) {
		t.Errorf("日志中不应出现 secret 明文：\n%s", log)
	}
	ws := filepath.Join(r.workDir(1), attemptWorkspaceDir)
	if !strings.Contains(log, "ws="+ws) {
		t.Errorf("st.Run 中的工作区占位符未替换，日志：\n%s", log)
	}
	if !strings.Contains(log, "lit=${{ secrets.TOKEN }}") {
		t.Errorf("st.Run 中的字面 secret 占位符不应被替换，日志：\n%s", log)
	}
}
