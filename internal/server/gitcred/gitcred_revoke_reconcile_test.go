package gitcred

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
)

// Invalidate 之后客户端带同一 token 的 Close：只多一次幂等的吊销（GitHub 401，按已失效处理），不报错、不建记录、
// 不记 warn，attempt 仍是失效状态。
func TestClose_AfterInvalidateHarmless(t *testing.T) {
	f := newFixture(t)
	k := key("op-1")
	tok, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	f.reg.Invalidate(t.Context(), attempt)
	f.wait(t)
	if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, tok.Token); err != nil {
		t.Fatalf("失效后的 Close 不应报错：%v", err)
	}
	if !f.revoked(t, tok.Token) || f.revokeCalls() != 2 {
		t.Errorf("应吊销且只多一次吊销请求：%d 次", f.revokeCalls())
	}
	if w := f.logs.entries(t, "吊销 git 凭据失败，不重试，到期自然失效"); len(w) != 0 {
		t.Errorf("重复吊销不应记 warn：%v", w)
	}
	f.reg.mu.Lock()
	a := f.reg.attempts[attempt]
	f.reg.mu.Unlock()
	if a == nil || !a.invalid || len(a.ops) != 0 {
		t.Errorf("失效后的 Close 不应建出记录：%+v", a)
	}
	if _, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass); !errors.Is(err, ErrClosed) {
		t.Errorf("仍应拒绝签发：%v", err)
	}
}

// RevokeEnded：attempt 已结束时的补吊销不建任何记录（重启后登记为空）；登记中仍活动时关闭这个操作并吊销 Server 已知的
// token。
func TestRevokeEnded(t *testing.T) {
	f := newFixture(t)
	k := key("op-1")
	tok, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	restarted := New(Config{}, Deps{GitHub: f.reg.gh, Log: f.reg.log, Now: f.clock.now})
	if err := restarted.RevokeEnded(t.Context(), k, f.fake.InstallationID, tok.Token); err != nil {
		t.Fatal(err)
	}
	if !f.revoked(t, tok.Token) {
		t.Error("补吊销应吊销客户端带来的 token")
	}
	restarted.mu.Lock()
	n := len(restarted.attempts)
	restarted.mu.Unlock()
	if n != 0 {
		t.Errorf("补吊销不应建记录，登记中有 %d 个 attempt", n)
	}

	// 登记中仍活动（失效处理还没运行）：只带 op_id 也吊销 Server 已知的 token，并关闭这个操作
	k2 := key("op-2")
	tok2, err := f.reg.Issue(t.Context(), k2, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.RevokeEnded(t.Context(), k2, f.fake.InstallationID, ""); err != nil {
		t.Fatal(err)
	}
	if !f.revoked(t, tok2.Token) {
		t.Error("应吊销登记中的 token")
	}
	if _, err := f.reg.Issue(t.Context(), k2, f.scope(f.repo, "read"), pass); !errors.Is(err, ErrClosed) {
		t.Errorf("补吊销后操作应关闭：%v", err)
	}
	if err := f.reg.RevokeEnded(t.Context(), Key{AttemptID: attempt}, 1, ""); err == nil {
		t.Error("没有 op_id 应拒绝")
	}
}

// GitHub 的异常响应中带着 token（解析错误回显响应中的值、错误正文回显）：返回的错误和日志都不含 token。
func TestNoTokenInErrorsAndLogs(t *testing.T) {
	const secret = "ghs_ECHOED_SECRET"
	var mode atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch m, _ := mode.Load().(string); {
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"cannot revoke ` + r.Header.Get("Authorization") + `"}`))
		case m == "echo":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"` + secret + `","expires_at":"` + secret + `"}`))
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"` + secret + `","expires_at":"2099-01-01T00:00:00Z"}`))
		}
	}))
	t.Cleanup(srv.Close)
	logs := &logBuffer{}
	reg := New(Config{}, Deps{
		GitHub: &gh.Client{AppID: 1, Key: testKey(), APIURL: srv.URL},
		Log:    slog.New(slog.NewJSONHandler(logs, nil)), Now: time.Now,
	})
	s := Scope{Installation: 7, RepoID: 1, Repository: "o/r", Permissions: map[string]string{"contents": "read"}}

	mode.Store("echo")
	_, err := reg.Issue(t.Context(), key("op-1"), s, pass)
	if !errors.Is(err, ErrUnknown) {
		t.Fatalf("解析失败应是结果不明：%v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("返回的错误中有 token：%v", err)
	}

	mode.Store("ok")
	if _, err := reg.Issue(t.Context(), key("op-2"), s, pass); err != nil {
		t.Fatal(err)
	}
	if err := reg.Close(t.Context(), key("op-2"), 7, ""); err != nil {
		t.Fatal(err)
	}
	if len(logs.entries(t, "吊销 git 凭据失败，不重试，到期自然失效")) != 1 {
		t.Fatalf("应有吊销失败的 warn：%s", logs.String())
	}
	if strings.Contains(logs.String(), secret) {
		t.Errorf("日志中有 token：%s", logs.String())
	}
}

// 吊销失败只记 warn（带过期时间和指纹），不重试。
func TestRevokeFailureLogged(t *testing.T) {
	f := newFixture(t)
	k := key("op-1")
	tok, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	f.fake.SetFault(fakegithub.RevokeTokenRoute, fakegithub.Fault{Status: http.StatusInternalServerError})
	if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, ""); err != nil {
		t.Fatal(err)
	}
	if f.revoked(t, tok.Token) || f.revokeCalls() != 1 {
		t.Fatalf("注入的吊销失败：吊销请求 %d 次", f.revokeCalls())
	}
	warns := f.logs.entries(t, "吊销 git 凭据失败，不重试，到期自然失效")
	if len(warns) != 1 {
		t.Fatalf("应记 1 条 warn，实际 %d 条", len(warns))
	}
	w := warns[0]
	if w["level"] != "WARN" || !logTime(t, w["expires_at"]).Equal(tok.ExpiresAt) || w["token_fingerprint"] != Fingerprint(tok.Token) || w["op"] != "op-1" {
		t.Errorf("warn 的字段：%v", w)
	}
	// 签发与吊销的日志按指纹配对
	issued := f.logs.entries(t, "签发 git 凭据")
	if len(issued) != 1 || issued[0]["token_fingerprint"] != Fingerprint(tok.Token) {
		t.Errorf("签发日志：%v", issued)
	}
}

// 已失效 attempt 的记录保留 Retention 后删除；保留期内拒绝签发。
func TestInvalidate_Retention(t *testing.T) {
	f := newFixture(t)
	f.reg.Invalidate(t.Context(), attempt)
	if _, err := f.reg.Issue(t.Context(), key("op-1"), f.scope(f.repo, "read"), pass); !errors.Is(err, ErrClosed) {
		t.Fatalf("失效后应拒绝：%v", err)
	}
	f.clock.add(DefaultRetention - time.Second)
	f.reg.Invalidate(t.Context(), 1)
	f.reg.mu.Lock()
	_, kept := f.reg.attempts[attempt]
	f.reg.mu.Unlock()
	if !kept {
		t.Fatal("保留期内不应删除")
	}
	f.clock.add(time.Second)
	f.reg.Invalidate(t.Context(), 2)
	f.reg.mu.Lock()
	_, kept = f.reg.attempts[attempt]
	n := len(f.reg.attempts)
	f.reg.mu.Unlock()
	if kept || n != 2 {
		t.Errorf("保留期满应删除：仍保留 %v，共 %d 个", kept, n)
	}
}

// 参数不完整时拒绝，不调用 GitHub。
func TestIssue_InvalidArguments(t *testing.T) {
	f := newFixture(t)
	s := f.scope(f.repo, "read")
	for name, call := range map[string]func() error{
		"没有 op_id": func() error { _, err := f.reg.Issue(t.Context(), Key{AttemptID: attempt}, s, pass); return err },
		"没有权限": func() error {
			_, err := f.reg.Issue(t.Context(), key("op"), Scope{Installation: 1, RepoID: 1}, pass)
			return err
		},
		"没有最终检查":     func() error { _, err := f.reg.Issue(t.Context(), key("op"), s, nil); return err },
		"关闭没有 op_id": func() error { return f.reg.Close(t.Context(), Key{AttemptID: attempt}, 1, "") },
	} {
		if call() == nil {
			t.Errorf("%s：应拒绝", name)
		}
	}
	if f.createCalls() != 0 {
		t.Error("不应调用 GitHub")
	}
}

// pauseRevoke 让接下来 times 次吊销请求在 GitHub 处理之前停住，直到 release 关闭；entered 在第一次停住时关闭。
func (f *fixture) pauseRevoke(t *testing.T, times int) (entered <-chan struct{}, release chan<- struct{}) {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.fake.SetFault(fakegithub.RevokeTokenRoute, fakegithub.Fault{Times: times, Pause: func() {
		once.Do(func() { close(in) })
		<-out
	}})
	return in, out
}

// Invalidate 同步完成失效（之后的签发被拒绝），对 GitHub 的吊销在后台：吊销被挡住时 Invalidate 已经返回，放行后 Wait
// 返回、token 已吊销。
func TestInvalidate_RevokesInBackground(t *testing.T) {
	f := newFixture(t)
	s := f.scope(f.repo, "read")
	tok, err := f.reg.Issue(t.Context(), key("op-1"), s, pass)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := f.pauseRevoke(t, 1)
	f.reg.Invalidate(t.Context(), attempt) // 同步吊销时会在这里停住
	if _, err := f.reg.Issue(t.Context(), key("op-2"), s, pass); !errors.Is(err, ErrClosed) {
		t.Fatalf("Invalidate 返回后签发应被拒绝：%v", err)
	}
	<-entered
	if f.revoked(t, tok.Token) {
		t.Fatal("吊销被挡住时 token 不应已经吊销")
	}
	close(release)
	f.wait(t)
	if !f.revoked(t, tok.Token) {
		t.Fatal("放行后 token 应被吊销")
	}
}

// 一次失效的全部吊销共用 InvalidateTimeout 的总时限（不按 token 数累乘）：吊销一直被挡住时 Wait 在总时限后返回，
// 每枚 token 记一条 warn。
func TestInvalidate_TotalDeadline(t *testing.T) {
	f := newFixtureWith(t, Config{InvalidateTimeout: 50 * time.Millisecond})
	s := f.scope(f.repo, "read")
	for _, op := range []string{"op-1", "op-2"} {
		if _, err := f.reg.Issue(t.Context(), key(op), s, pass); err != nil {
			t.Fatal(err)
		}
	}
	_, release := f.pauseRevoke(t, 2)
	defer close(release)
	f.reg.Invalidate(t.Context(), attempt)
	f.wait(t)
	if w := f.logs.entries(t, "吊销 git 凭据失败，不重试，到期自然失效"); len(w) != 2 {
		t.Fatalf("两枚 token 的吊销都应在总时限内结束并记 warn：%d 条", len(w))
	}
}

// 最终检查自己的时限到了：操作关闭、token 吊销，错误是 ErrCheckFailed，错误链中没有 context 的错误（调用方不会当成
// 客户端取消、给出可重放的信号）；同一 op_id 重放被拒绝。
func TestIssue_CheckTimeout(t *testing.T) {
	f := newFixtureWith(t, Config{CheckTimeout: 10 * time.Millisecond})
	k, s := key("op-1"), f.scope(f.repo, "read")
	_, err := f.reg.Issue(t.Context(), k, s, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, ErrCheckFailed) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，应为 ErrCheckFailed 且不含 context 的错误", err)
	}
	if !f.revoked(t, f.onlyIssued(t).Token) {
		t.Error("token 应被吊销")
	}
	if _, err := f.reg.Issue(t.Context(), k, s, pass); !errors.Is(err, ErrClosed) {
		t.Errorf("同一 op_id 重放应被拒绝：%v", err)
	}
}

// 签发在途时操作被关闭，GitHub 随后确定没有签发或结果不明：优先报告已关闭（不给出可以同键重试的信号）；结果不明的
// 同时满足 ErrUnknown（调用方据此记审计），仍记 warn。
func TestIssue_ClosedWins(t *testing.T) {
	tests := []struct {
		name        string
		fault       fakegithub.Fault
		wantUnknown bool
	}{
		{"确定没有签发", fakegithub.Fault{Status: http.StatusForbidden}, false},
		{"结果不明", fakegithub.Fault{Lost: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			k, s := key("op-1"), f.scope(f.repo, "read")
			entered, release := f.pause(tt.fault)
			ch := f.issueAsync(t.Context(), k, s)
			<-entered
			if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, ""); err != nil {
				t.Fatal(err)
			}
			close(release)
			r := <-ch
			if !errors.Is(r.err, ErrClosed) || errors.Is(r.err, ErrUnknown) != tt.wantUnknown || gh.NotApplied(r.err) {
				t.Fatalf("错误 = %v，应为 ErrClosed（结果不明 %v），不能是可重试的 NotApplied", r.err, tt.wantUnknown)
			}
			warned := len(f.logs.entries(t, "GitHub 签发 git 凭据的结果不明，不重试，操作以错误关闭；可能有一枚谁也没拿到的 token，到期自然失效")) > 0
			if warned != tt.wantUnknown {
				t.Errorf("结果不明的 warn：%v，期望 %v", warned, tt.wantUnknown)
			}
		})
	}
}

// Discard 关闭已登记的操作并吊销它的 token；操作不存在时不新建记录（之后同键仍可签发）。
func TestDiscard(t *testing.T) {
	f := newFixture(t)
	s := f.scope(f.repo, "read")
	tok, err := f.reg.Issue(t.Context(), key("op-1"), s, pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Discard(t.Context(), key("op-1")); err != nil {
		t.Fatal(err)
	}
	if !f.revoked(t, tok.Token) {
		t.Error("token 应被吊销")
	}
	if _, err := f.reg.Issue(t.Context(), key("op-1"), s, pass); !errors.Is(err, ErrClosed) {
		t.Errorf("Discard 之后同一 op_id 应被拒绝：%v", err)
	}
	if err := f.reg.Discard(t.Context(), key("op-2")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Issue(t.Context(), key("op-2"), s, pass); err != nil {
		t.Errorf("对不存在的操作 Discard 不应留下记录：%v", err)
	}
}

// 对账：没有记录时不查询；查询失败时不失效、下一次补上；仍在执行的不动；已经结束（查询结果中没有）的失效并吊销 token；
// 只处理指定的领域。
func TestReconcile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	calls := 0
	var running []int64
	var fail error
	live := func(_ context.Context, ids []int64) ([]int64, error) {
		calls++
		return running, fail
	}
	if n, err := f.reg.Reconcile(t.Context(), live); n != 0 || err != nil || calls != 0 {
		t.Fatalf("没有记录时不应查询：n=%d err=%v calls=%d", n, err, calls)
	}
	if _, err := f.reg.Issue(t.Context(), key("op"), f.scope(f.repo, "read"), pass); err != nil {
		t.Fatal(err)
	}
	const other int64 = attempt + 1
	f.reg.mu.Lock()
	f.reg.attemptLocked(other)
	f.reg.mu.Unlock()
	tok := f.onlyIssued(t)
	// 查询失败：不失效
	fail = errors.New("数据库不可用")
	if n, err := f.reg.Reconcile(t.Context(), live); n != 0 || !errors.Is(err, fail) {
		t.Fatalf("查询失败时：n=%d err=%v", n, err)
	}
	// 仍在执行：不动
	fail, running = nil, []int64{attempt, other}
	if n, err := f.reg.Reconcile(t.Context(), live); n != 0 || err != nil {
		t.Fatalf("仍在执行时：n=%d err=%v", n, err)
	}
	f.wait(t)
	if f.revoked(t, tok.Token) {
		t.Fatal("仍在执行的 attempt 的 token 不应被吊销")
	}
	// 已经结束：失效、吊销，之后不再签发
	running = []int64{other}
	if n, err := f.reg.Reconcile(t.Context(), live); n != 1 || err != nil {
		t.Fatalf("已经结束时：n=%d err=%v", n, err)
	}
	f.wait(t)
	if !f.revoked(t, tok.Token) {
		t.Fatal("已经结束的 attempt 的 token 应被吊销")
	}
	if _, err := f.reg.Issue(t.Context(), key("op2"), f.scope(f.repo, "read"), pass); !errors.Is(err, ErrClosed) {
		t.Fatalf("失效后不应再签发：%v", err)
	}
	if got := f.reg.holding(); len(got) != 1 || got[0] != other {
		t.Errorf("失效后应只剩另一个 attempt：%v", got)
	}
	running = nil
	if n, err := f.reg.Reconcile(t.Context(), live); n != 1 || err != nil {
		t.Fatalf("另一个 attempt 结束后：n=%d err=%v", n, err)
	}
	if got := f.reg.holding(); len(got) != 0 {
		t.Errorf("全部失效后不应再有记录：%v", got)
	}
	before := calls
	if _, err := f.reg.Reconcile(t.Context(), live); err != nil || calls != before {
		t.Errorf("没有记录时不应查询：err=%v calls=%d→%d", err, before, calls)
	}
}

// 对账分批查询，每批最多 reconcileBatch 个。
func TestReconcile_Batches(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	total := 2*reconcileBatch + 1
	f.reg.mu.Lock()
	for i := range total {
		f.reg.attemptLocked(int64(i + 1))
	}
	f.reg.mu.Unlock()
	var sizes []int
	live := func(_ context.Context, ids []int64) ([]int64, error) {
		sizes = append(sizes, len(ids))
		return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return id == 1 }), nil
	}
	n, err := f.reg.Reconcile(t.Context(), live)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !slices.Equal(sizes, []int{reconcileBatch, reconcileBatch, 1}) {
		t.Errorf("每批的数量：%v", sizes)
	}
	if got := f.reg.holding(); len(got) != total-1 || slices.Contains(got, 1) {
		t.Errorf("只有 attempt 1 应失效，剩下 %d 个", len(got))
	}
}

type stubGitHub struct {
	mu      sync.Mutex
	seq     int
	revoked map[string]bool
}

func (s *stubGitHub) CreateToken(context.Context, int64, []int64, map[string]string) (*gh.AccessToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return &gh.AccessToken{Token: "ghs_stub_" + string(rune('a'+s.seq)), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (s *stubGitHub) RevokeToken(_ context.Context, _ int64, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked == nil {
		s.revoked = map[string]bool{}
	}
	s.revoked[token] = true
	return nil
}

func TestMaxOpsPerAttempt(t *testing.T) {
	t.Parallel()
	stub := &stubGitHub{}
	reg := New(Config{MaxOpsPerAttempt: 2}, Deps{GitHub: stub, Log: slog.New(slog.DiscardHandler)})
	sc := Scope{Installation: 1, RepoID: 1, Repository: "alice/demo", Permissions: map[string]string{"contents": "read"}}

	tok1, err := reg.Issue(t.Context(), key("op-1"), sc, pass)
	if err != nil {
		t.Fatalf("op-1：%v", err)
	}
	if err := reg.Close(t.Context(), key("op-2"), sc.Installation, ""); err != nil {
		t.Fatalf("op-2 Close：%v", err)
	}
	if _, err := reg.Issue(t.Context(), key("op-3"), sc, pass); !errors.Is(err, ErrTooManyOps) {
		t.Fatalf("超出 op 上限时 Issue 应返回 ErrTooManyOps：%v", err)
	} else if connect.CodeOf(RPCError(err)) != connect.CodeResourceExhausted {
		t.Fatalf("ErrTooManyOps 应映射为 ResourceExhausted：%v", RPCError(err))
	}
	// 已登记的 op 重试仍成功
	if again, err := reg.Issue(t.Context(), key("op-1"), sc, pass); err != nil || again.Token != tok1.Token {
		t.Fatalf("已有 op 重试应返回原 token：%v %v", again, err)
	}
	// Close 对超限的新 op 不再新增墓碑，但客户端携带的 token 仍会被吊销
	if err := reg.Close(t.Context(), key("op-4"), sc.Installation, tok1.Token); !errors.Is(err, ErrTooManyOps) {
		t.Fatalf("超出 op 上限时 Close 应返回 ErrTooManyOps：%v", err)
	}
	stub.mu.Lock()
	revoked := stub.revoked[tok1.Token]
	stub.mu.Unlock()
	if !revoked {
		t.Fatal("Close 超限时仍应吊销客户端传入的 token")
	}
	reg.mu.Lock()
	gotOps := len(reg.attempts[attempt].ops)
	reg.mu.Unlock()
	if gotOps != 2 {
		t.Fatalf("ops 数量应保持在上限 2，实际 %d", gotOps)
	}
}
