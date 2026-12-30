package runner

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

// 签发的重试分类（③ 的错误码表）：只有 Unavailable 用同一个 op 重试，其余（包括没有收到响应的 DeadlineExceeded）只调用一次。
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

// 签发的回复没有到达时（真实的 runnerv1connect 客户端经 HTTP）：连接直接断开、网关回复普通的 502，Connect 客户端都合成
// Unavailable（不是 Server 发来的），操作的状态不明，不重试；只有 Server 明确返回的 Unavailable 用同一个 op 重试。
func TestIssueRetryTransport(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup func(fs *fakeServer)
		// requests 是 IssueGitToken 的 HTTP 请求数；ok 表示最终签发成功
		requests int
		ok       bool
	}{
		{"连接直接断开", func(fs *fakeServer) { fs.issueLost = 1 }, 1, false},
		{"网关回复普通的 502", func(fs *fakeServer) { fs.issueBadGateway = 1 }, 1, false},
		{"Server 已签发、回复的正文无法解码", func(fs *fakeServer) { fs.issueGarbled = 1 }, 1, false},
		// 认证层：来源不明的 401 不重新认证、不重放；Kiln 明确的鉴权拒绝（处理函数没有执行）重新认证后重放一次
		{"Server 已签发、代理回复普通的 401", func(fs *fakeServer) { fs.issueProxy401 = 1 }, 1, false},
		{"Kiln 明确的鉴权拒绝", func(fs *fakeServer) { fs.token = "rotated" }, 2, true},
		{"Server 明确返回 Unavailable", func(fs *fakeServer) {
			fs.issueErrs = []error{connect.NewError(connect.CodeUnavailable, errors.New("GitHub 确定没有签发"))}
		}, 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs, j := newTokenJob(t)
			// 先认证一次（客户端缓存 token）：Kiln 明确的鉴权拒绝要拒绝的是缓存的 token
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

// 真实的旧 Server（以及网关、代理）对不认识的 RPC 回复普通的 404：Connect 客户端合成 Unimplemented（不是 wire error）。
// 错误照样提示升级 Server，但这不是 Server 对这次签发的结论，不能据此跳过关闭。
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
	if n := len(fs.issueRequests()); n != 1 {
		t.Errorf("签发了 %d 次，期望 1 次", n)
	}
	// Server 明确发来的 Unimplemented（wire error）才算已有终态
	if !gitOpSettled(connect.NewWireError(connect.CodeUnimplemented, errors.New("x"))) {
		t.Error("Server 发来的 Unimplemented 应算已有终态")
	}
}

// newTokenJob 返回登记在 fakeServer 上的 job（任务仓库 o/r，依赖 o/dep），日志随测试关闭。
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

// revokesOf 返回操作 op 的关闭请求。
func revokesOf(fs *fakeServer, op string) []*runnerv1.RevokeGitTokenRequest {
	var out []*runnerv1.RevokeGitTokenRequest
	for _, m := range fs.revokeRequests() {
		if m.OpId == op {
			out = append(out, m)
		}
	}
	return out
}

// M1（源码）：签发的响应没收到（Server 已签出 token）、签发被取消时，仍按原 op 关闭一次；确定不需要关闭的错误不关闭。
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
			// Server 上已经签出的 token 都被这次关闭吊销了
			for _, o := range fs.gitOpStates() {
				if !o.revoked {
					t.Errorf("op %s 的 token 没有吊销", o.op)
				}
			}
		})
	}
}

// M1（step）：签发的响应没收到（或者收到了但正文无法解码）时操作也要关闭，两种先后都恰好一次：先收到 RPC 错误再断开连接；
// 先断开连接再收到错误。
func TestGitChannelClosesUnansweredIssue(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(fs *fakeServer){
		"先收到错误（响应丢失）":              func(fs *fakeServer) { fs.issueLost = 1 },
		"先收到错误（Server 已签发、正文无法解码）": func(fs *fakeServer) { fs.issueGarbled = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newChannelFixture(t)
			f.fs.mu.Lock()
			setup(f.fs)
			f.fs.mu.Unlock()
			cmd, out := f.git(t, "ls-remote", f.g.url("o/dep"))
			if err := cmd.Wait(); err == nil {
				t.Fatalf("签发失败时传输应失败：\n%s", out)
			}
			issues := f.fs.issueRequests()
			if len(issues) != 1 {
				t.Fatalf("签发了 %d 次，期望 1 次（不重试）", len(issues))
			}
			op := issues[0].OpId
			if m := f.waitRevoke(t, op); m.Token != "" {
				t.Error("没有收到 token，关闭时不应带 token")
			}
			f.ch.close()
			if n := len(revokesOf(f.fs, op)); n != 1 {
				t.Errorf("关闭了 %d 次，期望 1 次", n)
			}
			for _, o := range f.fs.gitOpStates() {
				if !o.revoked {
					t.Errorf("op %s 的 token 没有吊销", o.op)
				}
			}
		})
	}
	t.Run("先断开连接", func(t *testing.T) {
		t.Parallel()
		f := newChannelFixture(t)
		entered := make(chan string, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		f.fs.mu.Lock()
		f.fs.issueLost = 1
		f.fs.issueHook = func(m *runnerv1.IssueGitTokenRequest) {
			entered <- m.OpId
			<-release
		}
		f.fs.mu.Unlock()
		cmd, _ := f.git(t, "ls-remote", f.g.url("o/dep"))
		op := waitFor(t, entered, "签发")
		ops := f.ch.openOps()
		if len(ops) != 1 {
			t.Fatalf("打开的操作：%v", ops)
		}
		killWrapper(t, ops[0].pid)
		f.waitRevoke(t, op)
		releaseOnce.Do(func() { close(release) })
		f.ch.close()   // 等签发的错误返回
		_ = cmd.Wait() // 传输已经失败，退出状态没有意义（先放行签发：helper 还拿着 git 的输出管道）
		if n := len(revokesOf(f.fs, op)); n != 1 {
			t.Errorf("关闭了 %d 次，期望 1 次", n)
		}
	})
}

// killWrapper 结束传输包装（SIGKILL）；已经退出时忽略。
func killWrapper(t *testing.T, pid int) {
	t.Helper()
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill() // 可能已经随 git 退出
	}
}

// openRaw 以传输包装的身份开一个操作，返回连接（保持打开）和操作 id。
func openRaw(t *testing.T, ch *gitChannel, url string) (net.Conn, string) {
	t.Helper()
	conn, err := net.Dial("unix", ch.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := writeGitMsg(conn, gitMsg{Cmd: gitCmdOpen, URL: url}); err != nil {
		t.Fatal(err)
	}
	var r gitReply
	if err := readGitMsg(bufio.NewReader(conn), &r); err != nil || r.Op == "" {
		t.Fatalf("open = %+v，%v", r, err)
	}
	return conn, r.Op
}

// getRaw 以 credential helper 的身份要操作 op 的凭据（仓库 repo）。
func getRaw(t *testing.T, ch *gitChannel, host, op, repo string) gitReply {
	t.Helper()
	conn, err := net.Dial("unix", ch.sock)
	if err != nil {
		return gitReply{Error: err.Error()}
	}
	defer conn.Close()
	if err := writeGitMsg(conn, gitMsg{Cmd: gitCmdGet, Op: op, Protocol: "http", Host: host, Path: repo + ".git"}); err != nil {
		return gitReply{Error: err.Error()}
	}
	var r gitReply
	if err := readGitMsg(bufio.NewReader(conn), &r); err != nil {
		return gitReply{Error: err.Error()}
	}
	return r
}

// M4：收尾在锁内一次停止签发和交付——已经读到的 get 在收尾开始后不再签发；多个操作的关闭并发进行；在途的签发由 Server
// 收回（关闭后不交出）。
func TestGitChannelCloseInterleaving(t *testing.T) {
	t.Parallel()
	f := newChannelFixture(t)
	host := strings.TrimPrefix(f.g.srv.URL, "http://")
	_, opA := openRaw(t, f.ch, f.g.url("o/r"))
	_, opB := openRaw(t, f.ch, f.g.url("o/dep"))
	_, opC := openRaw(t, f.ch, f.g.url("o/r"))
	_, opD := openRaw(t, f.ch, f.g.url("o/dep"))
	a := getRaw(t, f.ch, host, opA, "o/r")
	if a.Password == "" {
		t.Fatalf("A 没有拿到凭据：%+v", a)
	}
	// B：Server 慢，签发在途
	slow := make(chan struct{}, 1)
	releaseB := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseB) }) })
	// A、B 的关闭都到了 Server 才放行：串行关闭时第一个会一直等下去
	var mu sync.Mutex
	arrived := map[string]bool{}
	both := make(chan struct{})
	f.fs.mu.Lock()
	f.fs.issueHook = func(m *runnerv1.IssueGitTokenRequest) {
		if m.OpId == opB {
			slow <- struct{}{}
			<-releaseB
		}
	}
	f.fs.revokeHook = func(m *runnerv1.RevokeGitTokenRequest) {
		mu.Lock()
		arrived[m.OpId] = true
		if arrived[opA] && arrived[opB] && !arrived["done"] {
			arrived["done"] = true
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(testWait):
		}
	}
	f.fs.mu.Unlock()
	bDone := make(chan gitReply, 1)
	go func() { bDone <- getRaw(t, f.ch, host, opB, "o/dep") }()
	waitFor(t, slow, "B 的签发")
	// D：get 已经读到，停在处理之前
	dRead := make(chan struct{}, 1)
	dGo := make(chan struct{})
	f.ch.beforeGet = func() {
		dRead <- struct{}{}
		<-dGo
	}
	dDone := make(chan gitReply, 1)
	go func() { dDone <- getRaw(t, f.ch, host, opD, "o/dep") }()
	waitFor(t, dRead, "D 的 get")

	start := time.Now()
	closed := make(chan struct{})
	go func() {
		f.ch.close()
		close(closed)
	}()
	waitFor(t, f.ch.stop, "收尾开始")
	close(dGo)
	if d := waitFor(t, dDone, "D 的回复"); d.Password != "" {
		t.Error("收尾开始后已读到的 get 仍拿到了凭据")
	}
	waitFor(t, both, "A、B 的关闭同时到达 Server")
	releaseOnce.Do(func() { close(releaseB) })
	waitFor(t, closed, "收尾结束")
	if d := time.Since(start); d > testWait/2 {
		t.Errorf("收尾用了 %s：关闭不是并发的", d)
	}
	if b := waitFor(t, bDone, "B 的回复"); b.Password != "" {
		t.Error("收尾后 B 仍拿到了凭据")
	}
	if got := revokesOf(f.fs, opA); len(got) != 1 || got[0].Token != a.Password {
		t.Errorf("A 应带 token 关闭一次：%v", got)
	}
	if got := revokesOf(f.fs, opB); len(got) != 1 || got[0].Token != "" {
		t.Errorf("B 应只带 op 关闭一次：%v", got)
	}
	for _, op := range []string{opC, opD} {
		if got := revokesOf(f.fs, op); len(got) != 0 {
			t.Errorf("没有签发过的操作 %s 不应关闭：%v", op, got)
		}
	}
	for _, m := range f.fs.issueRequests() {
		if m.OpId == opD || m.OpId == opC {
			t.Errorf("收尾开始后为 %s 签发了", m.OpId)
		}
	}
}

// M4：收尾有总期限：Server 的签发和关闭都不返回时，到期取消，不无界地拖住 job 的结束。
func TestGitChannelCloseDeadline(t *testing.T) {
	t.Parallel()
	f := newChannelFixture(t)
	host := strings.TrimPrefix(f.g.srv.URL, "http://")
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	entered := make(chan struct{}, 4)
	f.fs.mu.Lock()
	f.fs.issueHook = func(*runnerv1.IssueGitTokenRequest) { entered <- struct{}{}; <-hang }
	f.fs.revokeHook = func(*runnerv1.RevokeGitTokenRequest) { <-hang }
	f.fs.mu.Unlock()
	f.ch.closeTimeout = 200 * time.Millisecond
	for _, repo := range []string{"o/r", "o/dep"} {
		_, op := openRaw(t, f.ch, f.g.url(repo))
		go getRaw(t, f.ch, host, op, repo)
		waitFor(t, entered, "签发")
	}
	start := time.Now()
	f.ch.close()
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("收尾用了 %s，期望在总期限后很快结束", d)
	}
}

// M2：取消缓存缺失的 fetch 时结束整个进程组（真实的远程助手阻塞在请求上），关闭一次操作、释放仓库锁。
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
		case <-req.Context().Done(): // 远程助手的连接断开：进程被结束了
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
	// 已经取消的 ctx：cat-file 失败不当作缓存缺失，不开操作（签发请求发不出去时也会按原 op 关闭，所以两者都要是 0）
	issues, revokes := len(fs.issueRequests()), len(fs.revokeRequests())
	if err := r.fetchSource(ctx, spec.Source, j, t.TempDir(), j.log); err == nil {
		t.Fatal("ctx 已取消时应失败")
	}
	if n, m := len(fs.issueRequests())-issues, len(fs.revokeRequests())-revokes; n != 0 || m != 0 {
		t.Errorf("ctx 已取消时签发了 %d 次、关闭了 %d 次", n, m)
	}
}

// gitTokensFunc 是用函数实现的 gitTokens。
type gitTokensFunc struct {
	issue  func(ctx context.Context, op, repo string) (string, time.Time, error)
	revoke func(ctx context.Context, op, token string) error
}

func (f gitTokensFunc) issueGitToken(ctx context.Context, op, repo string) (string, time.Time, error) {
	return f.issue(ctx, op, repo)
}

func (f gitTokensFunc) revokeGitToken(ctx context.Context, op, token string) error {
	return f.revoke(ctx, op, token)
}

// 收尾中所有的关闭、吊销（收尾派发的、迟到 token 的）共用 gitCloseParallel 个位置。
func TestGitChannelRevokeParallelLimit(t *testing.T) {
	t.Parallel()
	f := newChannelFixture(t)
	const n = gitCloseParallel + 1
	entered := make(chan struct{}, n)
	deliver := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var active, peak atomic.Int64
	f.ch.tokens = gitTokensFunc{
		issue: func(_ context.Context, op, _ string) (string, time.Time, error) {
			entered <- struct{}{}
			<-deliver
			return "ghs_late_" + op, time.Now().Add(time.Hour), nil
		},
		revoke: func(ctx context.Context, _, _ string) error {
			cur := active.Add(1)
			defer active.Add(-1)
			for p := peak.Load(); cur > p && !peak.CompareAndSwap(p, cur); p = peak.Load() {
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	host := strings.TrimPrefix(f.g.srv.URL, "http://")
	for range n {
		_, op := openRaw(t, f.ch, f.g.url("o/dep"))
		go getRaw(t, f.ch, host, op, "o/dep")
		waitFor(t, entered, "签发")
	}
	done := make(chan struct{})
	go func() { f.ch.close(); close(done) }()
	waitFor(t, f.ch.stop, "收尾开始")
	close(deliver)
	// 收尾派发的 n 个关闭和 n 个迟到 token 的吊销都在等位置：占满之后不再增加
	if err := pollUntil(t.Context(), testWait, time.Millisecond, func() (bool, error) { return active.Load() == gitCloseParallel, nil }); err != nil {
		t.Fatalf("同时进行的吊销 = %d：%v", active.Load(), err)
	}
	releaseOnce.Do(func() { close(release) })
	waitFor(t, done, "收尾结束")
	if p := peak.Load(); p > gitCloseParallel {
		t.Errorf("同时进行的吊销最多 %d 个，期望不超过 %d", p, gitCloseParallel)
	}
}

// 收尾到了期限就返回：即使签发卡在 runnerkit.Client 的认证锁上（另一个请求持锁、认证的响应正文不返回），不响应取消。
func TestGitChannelCloseReturnsAtDeadline(t *testing.T) {
	t.Parallel()
	f := newChannelFixture(t)
	authing := make(chan struct{})
	var authOnce sync.Once
	// releaseAuth 让挂住的认证请求返回：Close 已经按期限返回之后才放行，测试结束时认证随之很快结束（不必等
	// runnerkit.Client 的认证期限，它有意不继承取消）。
	releaseAuth := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		authOnce.Do(func() { close(authing) })
		<-releaseAuth
	}))
	// 先于下面放开认证的 Cleanup 注册、后于它执行：Close 要等阻塞的认证请求结束
	t.Cleanup(srv.Close)
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := runnerkit.NewClient(srv.URL, 1, key)
	actx, acancel := context.WithCancel(t.Context())
	authDone := make(chan struct{})
	go func() { _, _ = client.Authenticate(actx); close(authDone) }()
	// 测试结束时放开认证锁，留下的签发随之结束
	t.Cleanup(func() { close(releaseAuth); acancel(); <-authDone })
	waitFor(t, authing, "另一个请求持有认证锁")
	j, ok := f.ch.tokens.(*job)
	if !ok {
		t.Fatal("通道的 tokens 不是 job")
	}
	f.ch.tokens = &job{r: &Runner{c: client}, spec: j.spec, log: j.log}
	f.ch.closeTimeout = 100 * time.Millisecond
	_, op := openRaw(t, f.ch, f.g.url("o/dep"))
	go getRaw(t, f.ch, strings.TrimPrefix(f.g.srv.URL, "http://"), op, "o/dep")
	if err := pollUntil(t.Context(), testWait, time.Millisecond, func() (bool, error) {
		f.ch.mu.Lock()
		defer f.ch.mu.Unlock()
		return f.ch.ops[op] != nil && f.ch.ops[op].ready != nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { f.ch.close(); close(done) }()
	waitFor(t, done, "收尾在期限后返回")
	j.log.Close()
	if log := f.fs.log(1); !strings.Contains(log, "不再等待") {
		t.Errorf("job 日志中没有记下没结束的操作：\n%s", log)
	}
}
