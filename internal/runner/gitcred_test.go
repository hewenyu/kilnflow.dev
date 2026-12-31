package runner

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestSourceFetchTokenRevoked(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
	r := newTestRunner(t, fs)
	job := func(attempt int64) *runnerv1.JobSpec {
		spec := hostJob(attempt, bash("build", `test "$(cat a.txt)" = hello`))
		spec.Source = g.source(1, "o/r", sha)
		return spec
	}
	got, log := runJob(t, r, fs, job(1))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	ops := opsFor(fs, "o/r")
	if len(ops) != 2 {
		t.Fatalf("签发了 %d 个操作，期望 2 个（fetchSource + step 凭据）：%+v", len(ops), ops)
	}
	fetchOp, stepOp := ops[0], ops[1]
	if !fetchOp.revoked || !stepOp.revoked {
		t.Errorf("token 未全部吊销：%+v", ops)
	}
	if !slices.Contains(g.usedTokens(), fetchOp.token) {
		t.Error("fetchSource 没有用签发的 token")
	}
	if rv, iss := fs.eventIndex("revoke "+fetchOp.op), fs.eventIndex("issue "+stepOp.op); rv < 0 || rv > iss {
		t.Errorf("fetchSource token 应在 setupGit 签发前吊销（revoke=%d, issue=%d）", rv, iss)
	}
	for _, s := range []string{"git 凭据：签发只读 token（o/r，op " + fetchOp.op, "git 凭据：已请求 Server 关闭操作、回收 token（o/r，op " + fetchOp.op} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
	for _, s := range []string{"吊销 token", "已吊销"} {
		if strings.Contains(log, s) {
			t.Errorf("任务日志中有断言吊销结果的措辞 %q：\n%s", s, log)
		}
	}

	usedBefore := len(g.usedTokens())
	issuedBefore := len(fs.issueRequests())
	got, log = runJob(t, r, fs, job(2))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if n := len(fs.issueRequests()) - issuedBefore; n != 1 {
		t.Errorf("缓存命中时期望仅签发 1 次（job 级 step 凭据），实际 %d 次", n)
	}
	if len(g.usedTokens()) != usedBefore {
		t.Error("缓存命中时不应再请求远端拉取源码")
	}
}

func TestStepGitFetchAuthAndCleanup(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
	g.addRepo(t, "o/dep", map[string]string{"dep.txt": "dep\n"})
	r := newTestRunner(t, fs, func(c *Config) { c.KeepWorkspaces = true })
	step := &runnerv1.Step{
		Name:  "fetch",
		Shell: "bash",
		Run: `git init -q d && cd d
git fetch -q "$DEP" main && test "$(git show FETCH_HEAD:dep.txt)" = dep
git fetch -q "$SELF" main && test "$(git show FETCH_HEAD:a.txt)" = hello
git ls-remote "$SELF_NO_DOT_GIT" >/dev/null
env > "$KILN_WORKSPACE/env.txt"`,
		Env: map[string]string{
			"DEP":             g.url("o/dep"),
			"SELF":            g.url("o/r"),
			"SELF_NO_DOT_GIT": strings.TrimSuffix(g.url("o/r"), ".git"),
		},
	}
	spec := hostJob(1, step)
	spec.Source = g.source(1, "o/r", sha)
	spec.Repositories = []string{"o/dep"}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	self, dep := opsFor(fs, "o/r"), opsFor(fs, "o/dep")
	if len(self) != 2 || len(dep) != 1 {
		t.Fatalf("o/r 签发了 %d 个操作（期望 2），o/dep %d 个（期望 1）", len(self), len(dep))
	}
	used := g.usedTokens()
	for _, o := range append(self, dep...) {
		if !o.revoked {
			t.Errorf("op %s（%s）的 token 未吊销", o.op, o.repo)
		}
		if !slices.Contains(used, o.token) {
			t.Errorf("op %s（%s）的 token 未用于 git 传输", o.op, o.repo)
		}
	}
	credPath := filepath.Join(r.workDir(1), gitCredDirName, gitCredFileName)
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Errorf("job 结束后凭据文件 %s 应已删除：%v", credPath, err)
	}
	env, err := os.ReadFile(filepath.Join(r.workDir(1), attemptWorkspaceDir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "git credential-store --file="} {
		if !strings.Contains(string(env), s) {
			t.Errorf("step 环境中缺少 %q：\n%s", s, env)
		}
	}
	tokens := issuedTokens(fs)
	if hits := scanTokens(env, tokens); len(hits) > 0 {
		t.Errorf("step 环境变量中包含 token：%v", hits)
	}
	if hits := scanTreeForTokens(t, r.cfg.Dir, tokens); len(hits) > 0 {
		t.Errorf("job 结束后 Runner 数据目录中残留 token：%v", hits)
	}
	if found := scanTokens([]byte(log), tokens); len(found) > 0 {
		t.Errorf("日志中泄露了 token：%v", found)
	}
}

func TestStepGitIsolatesOtherRepoAndHost(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
	g.addRepo(t, "o/other", map[string]string{"x": "x\n"})

	var otherHostMu sync.Mutex
	var otherHostAuth []string
	otherHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHostMu.Lock()
		otherHostAuth = append(otherHostAuth, r.Header.Get("Authorization"))
		otherHostMu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="other"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer otherHost.Close()

	r := newTestRunner(t, fs)
	ws := workflow.WorkspacePlaceholder
	step := &runnerv1.Step{
		Name:  "isolation",
		Shell: "bash",
		Run: `cat > "$KILN_WORKSPACE/askpass.sh" <<'EOF'
#!/bin/sh
touch "$KILN_WORKSPACE/askpass-called"
echo p
EOF
chmod +x "$KILN_WORKSPACE/askpass.sh"
git config --global credential.helper '!f() { touch "$KILN_WORKSPACE/personal-helper"; echo username=u; echo password=p; }; f'
git config --global core.askPass "$KILN_WORKSPACE/askpass.sh"
if git ls-remote "$OTHER_REPO" >/dev/null 2>&1; then echo "同域未声明仓库不应拿到凭据"; exit 1; fi
test ! -e "$KILN_WORKSPACE/personal-helper"
test ! -e "$KILN_WORKSPACE/askpass-called"
if git ls-remote "$OTHER_HOST" >/dev/null 2>&1; then echo "异域仓库不应拿到凭据"; exit 1; fi
git ls-remote "$SELF" >/dev/null`,
		Env: map[string]string{
			"OTHER_REPO":  g.url("o/other"),
			"OTHER_HOST":  otherHost.URL + "/o/r.git",
			"SELF":        g.url("o/r"),
			"GIT_ASKPASS": ws + "/askpass.sh",
			"SSH_ASKPASS": ws + "/askpass.sh",
		},
	}
	spec := hostJob(1, step)
	spec.Source = g.source(1, "o/r", sha)
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	otherHostMu.Lock()
	defer otherHostMu.Unlock()
	for _, a := range otherHostAuth {
		if a != "" {
			for _, tok := range issuedTokens(fs) {
				if strings.Contains(a, tok) {
					t.Fatalf("向其他域名发送了 Kiln token：%q", a)
				}
			}
		}
	}
	for _, m := range fs.issueRequests() {
		if m.Repository == "o/other" {
			t.Errorf("不应为未声明仓库签发 token：%v", m)
		}
	}
}

func TestStepGitCleanupOnFailureAndCancel(t *testing.T) {
	t.Parallel()
	t.Run("failed step", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		g := newGitHTTP(t, fs, "")
		sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
		r := newTestRunner(t, fs, func(c *Config) { c.KeepWorkspaces = true })
		spec := hostJob(1, bash("fail", "exit 1"))
		spec.Source = g.source(1, "o/r", sha)
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUser)

		credPath := filepath.Join(r.workDir(1), gitCredDirName, gitCredFileName)
		if _, err := os.Stat(credPath); !os.IsNotExist(err) {
			t.Errorf("失败后凭据文件未删除：%v", err)
		}
		for _, o := range opsFor(fs, "o/r") {
			if !o.revoked {
				t.Errorf("失败后 op %s 未吊销", o.op)
			}
		}
	})

	t.Run("cancelled job", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		g := newGitHTTP(t, fs, "")
		sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
		r := newTestRunner(t, fs, func(c *Config) { c.KeepWorkspaces = true })
		ready := filepath.Join(t.TempDir(), "ready")
		spec := hostJob(2, bash("wait", "touch "+shQuote(ready)+"; sleep 60"))
		spec.Source = g.source(1, "o/r", sha)
		fs.register(spec)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.newJob(spec).run(ctx)
		}()
		if err := pollUntil(t.Context(), testWait, 20_000_000, func() (bool, error) {
			_, err := os.Stat(ready)
			return err == nil, nil
		}); err != nil {
			t.Fatalf("等待 step 启动失败：%v", err)
		}
		credPath := filepath.Join(r.workDir(2), gitCredDirName, gitCredFileName)
		if st, err := os.Stat(credPath); err != nil {
			t.Fatalf("运行中应存在凭据文件：%v", err)
		} else if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
			t.Errorf("凭据文件权限 = %#o，期望 0600", st.Mode().Perm())
		}
		cancel()
		waitFor(t, done, "取消后的 job")
		if _, err := os.Stat(credPath); !os.IsNotExist(err) {
			t.Errorf("取消后凭据文件未删除：%v", err)
		}
		for _, o := range opsFor(fs, "o/r") {
			if !o.revoked {
				t.Errorf("取消后 op %s 未吊销", o.op)
			}
		}
	})
}

func TestOCIGitCredMountAndEnv(t *testing.T) {
	t.Parallel()
	docker, calls := fakeDocker(t)
	d := newTestDirs(t)
	log := newTestShipper(t, newFakeServer(t))
	defer log.Close()
	o := newOCIExec(docker, d, ociSpec(), testRunnerID)
	credFile := filepath.Join(d.root, gitCredDirName, gitCredFileName)
	mustWrite(t, credFile, "https://x-access-token:tok@github.com/o/r.git\n")
	o.useGit(gitPlan{
		scope:    "https://github.com",
		repoURLs: []string{"https://github.com/o/r", "https://github.com/o/r.git"},
		credFile: credFile,
	})
	if err := o.prepare(t.Context(), log); err != nil {
		t.Fatal(err)
	}
	wantMount := "-v " + credFile + ":" + ociGitCredFile + ":ro"
	found := false
	for _, c := range dockerCalls(t, calls) {
		if strings.HasPrefix(c, "run -d ") && strings.Contains(c, wantMount) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("docker run 缺少只读凭据文件挂载 %q：\n%s", wantMount, strings.Join(dockerCalls(t, calls), "\n"))
	}
	env := map[string]string{}
	o.gitAccess().apply(env)
	wantHelper := gitStoreHelperFor(ociGitCredFile, "linux")
	if env["GIT_CONFIG_NOSYSTEM"] != "1" || env["GIT_TERMINAL_PROMPT"] != "0" {
		t.Errorf("git 基础环境变量缺失：%v", env)
	}
	if env["GIT_CONFIG_KEY_0"] != "credential.https://github.com.useHttpPath" || env["GIT_CONFIG_VALUE_0"] != "true" {
		t.Errorf("useHttpPath 配置不正确：%v", env)
	}
	if env["GIT_CONFIG_KEY_2"] != "credential.https://github.com/o/r.helper" || env["GIT_CONFIG_VALUE_2"] != wantHelper {
		t.Errorf("仓库 helper 配置不正确：%v", env)
	}
	if env["GIT_CONFIG_KEY_3"] != "credential.https://github.com/o/r.git.helper" || env["GIT_CONFIG_VALUE_3"] != wantHelper {
		t.Errorf("仓库 .git helper 配置不正确：%v", env)
	}
}

func TestGitStoreHelperReadOnlyAndNoErase(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	dirName := "ro dir"
	if runtime.GOOS != "windows" {
		dirName = "ro 'dir' space"
	}
	roDir := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(roDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(roDir, gitCredFileName)
	const tok = "ghs_readonly_keep_token_12345"
	if err := os.WriteFile(credFile, []byte("http://x-access-token:"+tok+"@127.0.0.1:9999/o/r.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(credFile, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(roDir, 0o700)
			_ = os.Chmod(credFile, 0o600)
		})
	}

	env := map[string]string{
		"PATH": os.Getenv("PATH"),
		"HOME": t.TempDir(),
	}
	(&gitAccess{
		scope:    "http://127.0.0.1:9999",
		repoURLs: []string{"http://127.0.0.1:9999/o/r", "http://127.0.0.1:9999/o/r.git"},
		credFile: credFile,
		goos:     runtime.GOOS,
	}).apply(env)

	runCred := func(action, stdin string) (string, string) {
		t.Helper()
		cmd := exec.Command("git", "credential", action)
		cmd.Env = envList(env)
		cmd.Stdin = strings.NewReader(stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git credential %s 失败：%v（stderr=%q）", action, err, stderr.String())
		}
		return stdout.String(), stderr.String()
	}

	query := "url=http://127.0.0.1:9999/o/r.git\n\n"
	out, errOut := runCred("fill", query)
	if errOut != "" || !strings.Contains(out, "password="+tok+"\n") {
		t.Fatalf("初次 fill 异常：out=%q stderr=%q", out, errOut)
	}
	if _, errOut := runCred("approve", out+"\n"); errOut != "" {
		t.Errorf("approve 在只读凭据上不应报错或写 stderr：%q", errOut)
	}
	if _, errOut := runCred("reject", query); errOut != "" {
		t.Errorf("reject 不应报错或写 stderr：%q", errOut)
	}
	out2, errOut2 := runCred("fill", query)
	if errOut2 != "" || !strings.Contains(out2, "password="+tok+"\n") {
		t.Fatalf("reject 后 fill 应仍能取回原 token：out=%q stderr=%q", out2, errOut2)
	}
}

func TestOldServerRejected(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
	r := newTestRunner(t, fs)
	job := func(attempt int64) *runnerv1.JobSpec {
		spec := hostJob(attempt, bash("build", "true"))
		spec.Source = g.source(1, "o/r", sha)
		return spec
	}
	got, log := runJob(t, r, fs, job(1))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	issued := len(fs.issueRequests())
	fs.mu.Lock()
	fs.legacy = true
	fs.mu.Unlock()
	got, log = runJob(t, r, fs, job(2))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classCredentials)
	if !strings.Contains(got.Message, errServerTooOld.Error()) {
		t.Errorf("结果说明 = %q", got.Message)
	}
	fs.mu.Lock()
	calls := fs.credCalls
	fs.mu.Unlock()
	if calls != 0 || len(fs.issueRequests()) != issued {
		t.Errorf("FetchCredentials 调用了 %d 次（期望 0），IssueGitToken 多调用了 %d 次", calls, len(fs.issueRequests())-issued)
	}
}

func TestServerRolledBackAfterProbe(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "hello\n"})
	r := newTestRunner(t, fs)
	job := func(attempt int64, steps ...*runnerv1.Step) *runnerv1.JobSpec {
		spec := hostJob(attempt, steps...)
		spec.Source = g.source(1, "o/r", sha)
		return spec
	}
	got, log := runJob(t, r, fs, job(1, bash("build", "true")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	fs.mu.Lock()
	fs.legacyGit = true
	fs.mu.Unlock()
	got, log = runJob(t, r, fs, job(2, bash("build", "true")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classCredentials)
	if !strings.Contains(got.Message, errServerTooOld.Error()) {
		t.Errorf("结果说明 = %q", got.Message)
	}
	fs.mu.Lock()
	calls := fs.credCalls
	fs.mu.Unlock()
	if calls != 0 {
		t.Errorf("FetchCredentials 调用了 %d 次", calls)
	}
}

func TestGitScope(t *testing.T) {
	t.Parallel()
	s := newGitScope(&runnerv1.JobSpec{
		Source:       &runnerv1.Source{Repository: "Org/Repo", CloneUrl: "https://github.com/Org/Repo.git"},
		Repositories: []string{"org/dep"},
	})
	if s.url() != "https://github.com" {
		t.Errorf("url = %q", s.url())
	}
	for raw, want := range map[string]string{
		"https://github.com/org/repo":         "Org/Repo",
		"https://GitHub.com/ORG/REPO.git/":    "Org/Repo",
		"https://github.com/org/dep.git":      "org/dep",
		"https://github.com/org/other.git":    "",
		"http://github.com/org/repo.git":      "",
		"https://evil.example/org/repo.git":   "",
		"https://github.com/org/repo/sub.git": "",
	} {
		if got, reason := s.approve(raw); got != want || (want == "" && reason == "") {
			t.Errorf("approve(%s) = %q（%s），期望 %q", raw, got, reason, want)
		}
	}
	if d := newGitScope(&runnerv1.JobSpec{Repositories: []string{"o/x"}}); d.url() != defaultGitURL {
		t.Errorf("没有源码的 job：url = %q", d.url())
	}
}

func TestGitAccessApply(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "user.name", "GIT_CONFIG_VALUE_0": "wf",
		"GIT_ASKPASS": "/x", "SSH_ASKPASS": "/y",
	}
	a := gitAccess{
		scope:    "https://github.com",
		repoURLs: []string{"https://github.com/o/r", "https://github.com/o/r.git"},
		credFile: "/tmp/git/credentials",
		goos:     "linux",
	}
	a.apply(env)
	wantHelper := gitStoreHelperFor("/tmp/git/credentials", "linux")
	want := map[string]string{
		"GIT_CONFIG_COUNT":    "6",
		"GIT_CONFIG_KEY_0":    "user.name",
		"GIT_CONFIG_VALUE_0":  "wf",
		"GIT_CONFIG_KEY_1":    "credential.https://github.com.useHttpPath",
		"GIT_CONFIG_VALUE_1":  "true",
		"GIT_CONFIG_KEY_2":    "credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_2":  "",
		"GIT_CONFIG_KEY_3":    "credential.https://github.com/o/r.helper",
		"GIT_CONFIG_VALUE_3":  wantHelper,
		"GIT_CONFIG_KEY_4":    "credential.https://github.com/o/r.git.helper",
		"GIT_CONFIG_VALUE_4":  wantHelper,
		"GIT_CONFIG_KEY_5":    "core.askPass",
		"GIT_CONFIG_VALUE_5":  "",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_TERMINAL_PROMPT": "0",
	}
	for k, v := range want {
		if got, ok := env[k]; !ok || got != v {
			t.Errorf("%s = %q，期望 %q", k, got, v)
		}
	}
	for _, k := range []string{"GIT_ASKPASS", "SSH_ASKPASS"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s 应去掉", k)
		}
	}
	bad := map[string]string{"GIT_CONFIG_COUNT": "x", "GIT_CONFIG_KEY_0": "user.name", "GIT_CONFIG_VALUE_0": "img"}
	appendGitConfig(bad, [][2]string{{"a.b", "c"}})
	if len(bad) != 3 || bad["GIT_CONFIG_COUNT"] != "x" || bad["GIT_CONFIG_KEY_0"] != "user.name" {
		t.Errorf("无效的 GIT_CONFIG_COUNT：%v", bad)
	}
}

func newTokenJob(t *testing.T) (*fakeServer, *job) {
	t.Helper()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1)
	spec.Source = &runnerv1.Source{RepoId: 1, Repository: "o/r", CloneUrl: "http://127.0.0.1:1/o/r.git"}
	spec.Repositories = []string{"o/dep"}
	fs.register(spec)
	j := r.newJob(spec)
	j.log = runnerkit.NewLogShipper(j.appendLog)
	t.Cleanup(j.log.Close)
	return fs, j
}

func revokesOf(fs *fakeServer, op string) []*runnerv1.RevokeGitTokenRequest {
	var out []*runnerv1.RevokeGitTokenRequest
	for _, m := range fs.revokeRequests() {
		if m.OpId == op {
			out = append(out, m)
		}
	}
	return out
}

func TestIssueRetryClassification(t *testing.T) {
	t.Parallel()
	once := map[string]connect.Code{
		"Aborted": connect.CodeAborted, "Internal": connect.CodeInternal, "FailedPrecondition": connect.CodeFailedPrecondition,
		"PermissionDenied": connect.CodePermissionDenied, "InvalidArgument": connect.CodeInvalidArgument,
		"Unimplemented": connect.CodeUnimplemented, "DeadlineExceeded": connect.CodeDeadlineExceeded,
	}
	for name, code := range once {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fs, j := newTokenJob(t)
			fs.mu.Lock()
			fs.issueErrs = []error{connect.NewError(code, errors.New("注入"))}
			fs.mu.Unlock()
			if _, _, err := j.issueGitToken(t.Context(), "op-1", "o/r"); err == nil {
				t.Fatal("应失败")
			}
			if n := len(fs.issueRequests()); n != 1 {
				t.Errorf("%s 调用了 %d 次，期望 1 次（不重试）", name, n)
			}
		})
	}
	t.Run("Unavailable", func(t *testing.T) {
		t.Parallel()
		fs, j := newTokenJob(t)
		unavailable := connect.NewError(connect.CodeUnavailable, errors.New("GitHub 确定没有签发"))
		fs.mu.Lock()
		fs.issueErrs = []error{unavailable, unavailable}
		fs.mu.Unlock()
		tok, _, err := j.issueGitToken(t.Context(), "op-1", "o/r")
		if err != nil || tok == "" {
			t.Fatalf("重试后应签发：%v", err)
		}
		reqs := fs.issueRequests()
		if len(reqs) != 3 {
			t.Fatalf("调用了 %d 次，期望 3 次", len(reqs))
		}
		for _, r := range reqs {
			if r.OpId != "op-1" {
				t.Errorf("重试换了 op：%s", r.OpId)
			}
		}
	})
}

func TestIssueRetryTransport(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		setup    func(fs *fakeServer)
		requests int
		ok       bool
	}{
		{"连接直接断开", func(fs *fakeServer) { fs.issueLost = 1 }, 1, false},
		{"网关回复普通的 502", func(fs *fakeServer) { fs.issueBadGateway = 1 }, 1, false},
		{"Server 已签发、回复的正文无法解码", func(fs *fakeServer) { fs.issueGarbled = 1 }, 1, false},
		{"Server 已签发、代理回复普通的 401", func(fs *fakeServer) { fs.issueProxy401 = 1 }, 1, false},
		{"Kiln 明确的鉴权拒绝", func(fs *fakeServer) { fs.token = "rotated" }, 2, true},
		{"Server 明确返回 Unavailable", func(fs *fakeServer) {
			fs.issueErrs = []error{connect.NewError(connect.CodeUnavailable, errors.New("GitHub 确定没有签发"))}
		}, 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs, j := newTokenJob(t)
			if _, err := j.r.c.Authenticate(t.Context()); err != nil {
				t.Fatal(err)
			}
			fs.mu.Lock()
			c.setup(fs)
			fs.mu.Unlock()
			tok, _, err := j.issueGitToken(t.Context(), "op-1", "o/r")
			if (err == nil) != c.ok || (c.ok && tok == "") {
				t.Fatalf("token %q，err = %v", tok, err)
			}
			if !c.ok && (connect.IsWireError(err) || gitOpSettled(err)) {
				t.Errorf("err = %v（%v）：应是客户端合成的错误，且要按原 op 关闭", err, connect.CodeOf(err))
			}
			fs.mu.Lock()
			n := fs.issueHTTP
			fs.mu.Unlock()
			if n != c.requests {
				t.Errorf("IssueGitToken 请求了 %d 次，期望 %d 次", n, c.requests)
			}
		})
	}
}

func TestIssueOldServerNotFound(t *testing.T) {
	t.Parallel()
	fs, j := newTokenJob(t)
	fs.mu.Lock()
	fs.legacyGit = true
	fs.mu.Unlock()
	_, _, err := j.issueGitToken(t.Context(), "op-1", "o/r")
	if !errors.Is(err, errServerTooOld) || connect.CodeOf(err) != connect.CodeUnimplemented || connect.IsWireError(err) {
		t.Fatalf("err = %v", err)
	}
	if gitOpSettled(err) {
		t.Error("本地合成的 Unimplemented 不能跳过关闭")
	}
	if !gitOpSettled(connect.NewWireError(connect.CodeUnimplemented, errors.New("x"))) {
		t.Error("Server 发来的 Unimplemented 应算已有终态")
	}
}

func TestSourceFetchClosesUnansweredIssue(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup func(fs *fakeServer, cancel context.CancelFunc)
		close bool
	}{
		{name: "响应丢失", setup: func(fs *fakeServer, _ context.CancelFunc) { fs.issueLost = 1 }, close: true},
		{name: "Server 已签发、回复的正文无法解码", setup: func(fs *fakeServer, _ context.CancelFunc) { fs.issueGarbled = 1 }, close: true},
		{name: "Server 已签发、代理回复普通的 401", setup: func(fs *fakeServer, _ context.CancelFunc) { fs.issueProxy401 = 1 }, close: true},
		{name: "签发途中取消", setup: func(fs *fakeServer, cancel context.CancelFunc) {
			fs.issueHook = func(*runnerv1.IssueGitTokenRequest) { cancel() }
		}, close: true},
		{name: "未声明的仓库", setup: func(fs *fakeServer, _ context.CancelFunc) {
			fs.issueErrs = []error{connect.NewError(connect.CodePermissionDenied, errors.New("未声明"))}
		}},
		{name: "结果不明", setup: func(fs *fakeServer, _ context.CancelFunc) {
			fs.issueErrs = []error{connect.NewError(connect.CodeAborted, errors.New("结果不明"))}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			g := newGitHTTP(t, fs, "")
			sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "a\n"})
			r := newTestRunner(t, fs)
			spec := hostJob(1)
			spec.Source = g.source(1, "o/r", sha)
			fs.register(spec)
			j := r.newJob(spec)
			j.log = runnerkit.NewLogShipper(j.appendLog)
			defer j.log.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fs.mu.Lock()
			c.setup(fs, cancel)
			fs.mu.Unlock()
			if err := r.fetchSource(ctx, spec.Source, j, t.TempDir(), j.log); err == nil {
				t.Fatal("签发失败时拉取应失败")
			}
			issues := fs.issueRequests()
			if len(issues) != 1 {
				t.Fatalf("签发了 %d 次", len(issues))
			}
			got := revokesOf(fs, issues[0].OpId)
			switch {
			case c.close && (len(got) != 1 || got[0].Token != ""):
				t.Errorf("应按原 op 关闭一次（不带 token），实际 %v", got)
			case !c.close && len(got) != 0:
				t.Errorf("不应关闭：%v", got)
			}
			for _, o := range fs.gitOpStates() {
				if !o.revoked {
					t.Errorf("op %s 的 token 没有吊销", o.op)
				}
			}
		})
	}
}

func TestSourceFetchCancelKillsHelper(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")
	sha := g.addRepo(t, "o/r", map[string]string{"a.txt": "a\n"})
	r := newTestRunner(t, fs)
	spec := hostJob(1)
	spec.Source = g.source(5, "o/r", sha)
	fs.register(spec)
	j := r.newJob(spec)
	j.log = runnerkit.NewLogShipper(j.appendLog)
	defer j.log.Close()
	held := make(chan struct{}, 1)
	gone := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	g.setHold(func(req *http.Request, _ string) {
		held <- struct{}{}
		select {
		case <-req.Context().Done():
			gone <- struct{}{}
		case <-release:
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.fetchSource(ctx, spec.Source, j, t.TempDir(), j.log) }()
	waitFor(t, held, "fetch 的请求")
	cancel()
	waitFor(t, gone, "远程助手被结束")
	if err := waitFor(t, done, "fetchSource 返回"); err == nil {
		t.Fatal("取消后应失败")
	}
	ops := opsFor(fs, "o/r")
	if len(ops) != 1 || !ops[0].revoked {
		t.Fatalf("操作：%+v", ops)
	}
	if n := len(revokesOf(fs, ops[0].op)); n != 1 {
		t.Errorf("关闭了 %d 次，期望 1 次", n)
	}
	mu := r.repoLock(5)
	if !mu.TryLock() {
		t.Fatal("仓库锁没有释放")
	}
	mu.Unlock()
	issues, revokes := len(fs.issueRequests()), len(fs.revokeRequests())
	if err := r.fetchSource(ctx, spec.Source, j, t.TempDir(), j.log); err == nil {
		t.Fatal("ctx 已取消时应失败")
	}
	if n, m := len(fs.issueRequests())-issues, len(fs.revokeRequests())-revokes; n != 0 || m != 0 {
		t.Errorf("ctx 已取消时签发了 %d 次、关闭了 %d 次", n, m)
	}
}
