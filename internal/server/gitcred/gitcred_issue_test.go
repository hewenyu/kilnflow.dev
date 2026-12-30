package gitcred

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
)

// 同一 op_id 并发签发只调用一次 GitHub：后到的请求等同一个结果，拿到同一枚 token；之后的重复请求也是这一枚。
func TestIssue_SameOpConcurrent(t *testing.T) {
	f := newFixture(t)
	const n = 8
	entered, release := f.pause(fakegithub.Fault{})
	k, s := key("op-1"), f.scope(f.repo, "read")
	results := []<-chan result{f.issueAsync(t.Context(), k, s)}
	<-entered
	for range n - 1 {
		results = append(results, f.issueAsync(t.Context(), k, s))
	}
	f.waitWaiters(t, k, n-1)
	close(release)
	var first string
	for _, ch := range results {
		r := <-ch
		if r.err != nil {
			t.Fatal(r.err)
		}
		if first == "" {
			first = r.tok.Token
		}
		if r.tok.Token != first {
			t.Errorf("同一操作拿到了不同的 token")
		}
	}
	again, err := f.reg.Issue(t.Context(), k, s, pass)
	if err != nil || again.Token != first {
		t.Fatalf("重复请求应返回同一枚：%v", err)
	}
	if got := f.createCalls(); got != 1 {
		t.Errorf("应只调用 GitHub 1 次，实际 %d 次", got)
	}
	tok := f.onlyIssued(t)
	if tok.Token != first || len(tok.RepoIDs) != 1 || tok.RepoIDs[0] != f.repo.ID || tok.Permissions["contents"] != "read" || len(tok.Permissions) != 1 {
		t.Errorf("签发的范围：%+v", tok)
	}
	if !again.ExpiresAt.Equal(tok.ExpiresAt) {
		t.Errorf("过期时间 %v，GitHub 给的是 %v", again.ExpiresAt, tok.ExpiresAt)
	}
}

// 重复请求的仓库或权限与第一次不同：拒绝，原 token 不受影响。
func TestIssue_ScopeMismatch(t *testing.T) {
	f := newFixture(t)
	k := key("op-1")
	tok, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]Scope{
		"权限不同":            f.scope(f.repo, "write"),
		"仓库不同":            f.scope(f.other, "read"),
		"installation 不同": {Installation: 9, RepoID: f.repo.ID, Permissions: map[string]string{"contents": "read"}},
	} {
		if _, err := f.reg.Issue(t.Context(), k, s, pass); !errors.Is(err, ErrScopeMismatch) {
			t.Errorf("%s：应拒绝，实际 %v", name, err)
		}
	}
	if f.createCalls() != 1 || f.revoked(t, tok.Token) {
		t.Errorf("范围不一致的请求不应签发或吊销：签发 %d 次", f.createCalls())
	}
}

// 先关闭（只带 op_id）后签发：拒绝，不调用 GitHub。
func TestIssue_ClosedBeforeIssue(t *testing.T) {
	f := newFixture(t)
	k := key("op-1")
	if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass); !errors.Is(err, ErrClosed) {
		t.Fatalf("应拒绝：%v", err)
	}
	if got := f.createCalls(); got != 0 {
		t.Errorf("不应调用 GitHub，实际 %d 次", got)
	}
}

// 签发在途时操作被关闭或 attempt 失效（AI 任务结束、CI job 退出）：GitHub 迟到的 token 立即吊销、不交出；之后同键被拒绝。
func TestIssue_ClosedWhileIssuing(t *testing.T) {
	tests := []struct {
		name  string
		close func(f *fixture, k Key)
	}{
		{"关闭操作", func(f *fixture, k Key) {
			if err := f.reg.Close(context.Background(), k, f.fake.InstallationID, ""); err != nil {
				panic(err)
			}
		}},
		{"attempt 失效", func(f *fixture, k Key) { f.reg.Invalidate(context.Background(), k.AttemptID) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			k, s := key("op-1"), f.scope(f.repo, "read")
			entered, release := f.pause(fakegithub.Fault{})
			ch := f.issueAsync(t.Context(), k, s)
			<-entered
			tt.close(f, k)
			close(release)
			r := <-ch
			if !errors.Is(r.err, ErrClosed) || r.tok != nil {
				t.Fatalf("在途时关闭应不交出：%+v %v", r.tok, r.err)
			}
			if tok := f.onlyIssued(t); !tok.Revoked {
				t.Error("迟到的 token 应被吊销")
			}
			if _, err := f.reg.Issue(t.Context(), k, s, pass); !errors.Is(err, ErrClosed) {
				t.Errorf("关闭后再签发应被拒绝：%v", err)
			}
			if f.createCalls() != 1 || f.revokeCalls() != 1 {
				t.Errorf("签发 %d 次、吊销 %d 次，应各 1 次", f.createCalls(), f.revokeCalls())
			}
		})
	}
}

// 签发的响应在 Server 到客户端之间丢失：只带 op_id 关闭，Server 已拿到的 token 被吊销；Server 重启丢了登记时，客户端带
// token 的关闭仍能吊销，并且之后同键被拒绝。
func TestClose_RevokesKnownToken(t *testing.T) {
	f := newFixture(t)
	k := key("op-1")
	tok, err := f.reg.Issue(t.Context(), k, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, ""); err != nil {
		t.Fatal(err)
	}
	if !f.revoked(t, tok.Token) {
		t.Error("只带 op_id 关闭应吊销 Server 已拿到的 token")
	}
	// 重复关闭不再吊销
	if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, tok.Token); err != nil {
		t.Fatal(err)
	}
	if got := f.revokeCalls(); got != 1 {
		t.Errorf("重复关闭不应再吊销，吊销 %d 次", got)
	}

	// 重启：新的登记中没有这个操作
	k2 := key("op-2")
	tok2, err := f.reg.Issue(t.Context(), k2, f.scope(f.repo, "read"), pass)
	if err != nil {
		t.Fatal(err)
	}
	restarted := New(Config{}, Deps{GitHub: f.reg.gh, Log: f.reg.log, Now: f.clock.now})
	if err := restarted.Close(t.Context(), k2, f.fake.InstallationID, tok2.Token); err != nil {
		t.Fatal(err)
	}
	if !f.revoked(t, tok2.Token) {
		t.Error("重启后带 token 的关闭应吊销")
	}
	if _, err := restarted.Issue(t.Context(), k2, f.scope(f.repo, "read"), pass); !errors.Is(err, ErrClosed) {
		t.Errorf("重启后关闭的操作再签发应被拒绝：%v", err)
	}
}

// token 到期后同一 op_id 重放：关闭记录不随 token 到期删除，仍被拒绝；没有关闭的操作不续签。
func TestIssue_ReplayAfterExpiry(t *testing.T) {
	f := newFixture(t)
	closed, open := key("op-1"), key("op-2")
	s := f.scope(f.repo, "read")
	if _, err := f.reg.Issue(t.Context(), closed, s, pass); err != nil {
		t.Fatal(err)
	}
	first, err := f.reg.Issue(t.Context(), open, s, pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Close(t.Context(), closed, f.fake.InstallationID, ""); err != nil {
		t.Fatal(err)
	}
	f.clock.add(2 * gh.TokenLifetime)
	if _, err := f.reg.Issue(t.Context(), closed, s, pass); !errors.Is(err, ErrClosed) {
		t.Errorf("到期后重放应被拒绝：%v", err)
	}
	again, err := f.reg.Issue(t.Context(), open, s, pass)
	if err != nil || again.Token != first.Token {
		t.Errorf("没有关闭的操作不续签，应返回原来那枚：%v", err)
	}
	if got := f.createCalls(); got != 2 {
		t.Errorf("签发 %d 次，应为 2 次", got)
	}
}

// 最终检查不通过：不交出，吊销，操作关闭。
func TestIssue_FinalCheckFails(t *testing.T) {
	f := newFixture(t)
	k, s := key("op-1"), f.scope(f.repo, "read")
	errStale := errors.New("attempt 已经不在执行中")
	tok, err := f.reg.Issue(t.Context(), k, s, func(context.Context) error { return errStale })
	if !errors.Is(err, errStale) || tok != nil {
		t.Fatalf("应返回检查的错误、不交出：%+v %v", tok, err)
	}
	if !f.onlyIssued(t).Revoked {
		t.Error("检查不通过的 token 应被吊销")
	}
	if _, err := f.reg.Issue(t.Context(), k, s, pass); !errors.Is(err, ErrClosed) {
		t.Errorf("检查不通过后操作应关闭：%v", err)
	}
}

// attempt 结束与签发交错：结束先于最终检查（检查不通过）、最终检查之后交出之前结束、交出之后结束，token 都被吊销且只吊销一次；
// 失效之后的签发一律拒绝，不调用 GitHub。
func TestInvalidate_InterleavedWithIssue(t *testing.T) {
	errEnded := errors.New("attempt 已经结束")
	tests := []struct {
		name      string
		check     func(f *fixture) Check
		wantErr   error
		handedOut bool
	}{
		{"结束先于最终检查", func(f *fixture) Check {
			return func(ctx context.Context) error {
				f.reg.Invalidate(ctx, attempt)
				return errEnded
			}
		}, errEnded, false},
		{"最终检查之后、交出之前结束", func(f *fixture) Check {
			return func(ctx context.Context) error {
				f.reg.Invalidate(ctx, attempt)
				return nil
			}
		}, ErrClosed, false},
		{"交出之后结束", func(*fixture) Check { return pass }, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			k, s := key("op-1"), f.scope(f.repo, "read")
			tok, err := f.reg.Issue(t.Context(), k, s, tt.check(f))
			if !errors.Is(err, tt.wantErr) || (tok != nil) != tt.handedOut {
				t.Fatalf("Issue = %+v, %v；应为交出 %v、错误 %v", tok, err, tt.handedOut, tt.wantErr)
			}
			issued := f.onlyIssued(t)
			if tt.handedOut {
				if issued.Revoked {
					t.Fatal("交出时 token 不应已经吊销")
				}
				f.reg.Invalidate(t.Context(), attempt)
			}
			f.wait(t)
			if !f.revoked(t, issued.Token) {
				t.Error("token 应被吊销")
			}
			if got := f.revokeCalls(); got != 1 {
				t.Errorf("应只吊销 1 次，实际 %d 次", got)
			}
			for _, op := range []string{"op-1", "op-new"} {
				if _, err := f.reg.Issue(t.Context(), key(op), s, pass); !errors.Is(err, ErrClosed) {
					t.Errorf("失效后 %s 的签发应被拒绝：%v", op, err)
				}
			}
			if got := f.createCalls(); got != 1 {
				t.Errorf("失效后不应调用 GitHub，签发 %d 次", got)
			}
		})
	}
}

// 失效只影响这个 attempt；并发的操作互不吊销：关闭一个操作不影响同一 attempt 的另一个操作。
func TestOpsIndependent(t *testing.T) {
	f := newFixture(t)
	s := f.scope(f.repo, "read")
	a, err := f.reg.Issue(t.Context(), key("op-a"), s, pass)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.reg.Issue(t.Context(), key("op-b"), s, pass)
	if err != nil {
		t.Fatal(err)
	}
	otherAttempt := Key{AttemptID: attempt + 1, Epoch: 3, Op: "op-a"}
	c, err := f.reg.Issue(t.Context(), otherAttempt, s, pass)
	if err != nil {
		t.Fatal(err)
	}
	if a.Token == b.Token || a.Token == c.Token {
		t.Fatal("不同操作应各签一枚")
	}
	if err := f.reg.Close(t.Context(), key("op-a"), f.fake.InstallationID, a.Token); err != nil {
		t.Fatal(err)
	}
	if !f.revoked(t, a.Token) || f.revoked(t, b.Token) || f.revoked(t, c.Token) {
		t.Error("关闭 op-a 只应吊销它自己的 token")
	}
	f.reg.Invalidate(t.Context(), attempt)
	f.wait(t)
	if !f.revoked(t, b.Token) || f.revoked(t, c.Token) {
		t.Error("attempt 失效应吊销它的 op-b，不影响另一个 attempt")
	}
}

// GitHub 签发结果不明：不重试，操作以错误关闭，记 warn（过期时间是估计值）；同一 op_id 重放被拒绝、不再调用 GitHub。
func TestIssue_UnknownOutcome(t *testing.T) {
	f := newFixture(t)
	k, s := key("op-1"), f.scope(f.repo, "read")
	f.fake.SetFault(fakegithub.CreateTokenRoute(f.fake.InstallationID), fakegithub.Fault{Lost: true})
	tok, err := f.reg.Issue(t.Context(), k, s, pass)
	if !errors.Is(err, ErrUnknown) || tok != nil {
		t.Fatalf("应返回结果不明：%+v %v", tok, err)
	}
	if _, err := f.reg.Issue(t.Context(), k, s, pass); !errors.Is(err, ErrClosed) {
		t.Errorf("结果不明后重放应被拒绝：%v", err)
	}
	if got := f.createCalls(); got != 1 {
		t.Errorf("结果不明时不重试，签发 %d 次", got)
	}
	warns := f.logs.entries(t, "GitHub 签发 git 凭据的结果不明，不重试，操作以错误关闭；可能有一枚谁也没拿到的 token，到期自然失效")
	if len(warns) != 1 {
		t.Fatalf("应记 1 条 warn，实际 %d 条：%s", len(warns), f.logs.String())
	}
	w := warns[0]
	if w["level"] != "WARN" || w["expires_at_estimated"] != true || !logTime(t, w["expires_at"]).Equal(f.clock.now().Add(gh.TokenLifetime)) ||
		w["op"] != "op-1" || w["attempt"] != float64(attempt) || w["repository"] != f.repo.FullName() {
		t.Errorf("warn 的字段：%v", w)
	}
	// 模拟 GitHub 中有一枚谁也没拿到的 token：登记中没有它，关闭不吊销它（只能到期）
	if err := f.reg.Close(t.Context(), k, f.fake.InstallationID, ""); err != nil {
		t.Fatal(err)
	}
	if got := f.revokeCalls(); got != 0 {
		t.Errorf("没有拿到的 token 无法吊销，吊销请求 %d 次", got)
	}
}

// GitHub 返回了 token 却没有过期时间，补吊销又失败（被限流、403）：签发已经生效，按结果不明处理——操作以错误关闭、记
// warn，同一 op_id 的重放被拒绝、不再调用创建接口（补吊销的错误不能让它像"确定没有签发"一样可以同键再签）。
func TestIssue_MissingExpiryRevokeFails(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"限流": http.StatusTooManyRequests, "403": http.StatusForbidden} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var creates, deletes atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					if status == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "60")
					}
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"message":"no"}`))
					return
				}
				creates.Add(1)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"token":"ghs_noexp_secret"}`))
			}))
			t.Cleanup(srv.Close)
			logs := &logBuffer{}
			c := &clock{t: time.Unix(1_800_000_000, 0)}
			reg := New(Config{}, Deps{GitHub: &gh.Client{AppID: 1, Key: testKey(), APIURL: srv.URL}, Log: slog.New(slog.NewJSONHandler(logs, nil)), Now: c.now})
			k := key("op-1")
			s := Scope{Installation: 9, RepoID: 1, Repository: "alice/demo", Permissions: map[string]string{"contents": "read"}}
			tok, err := reg.Issue(t.Context(), k, s, pass)
			if !errors.Is(err, ErrUnknown) || tok != nil || gh.NotApplied(err) {
				t.Fatalf("应返回结果不明：%+v %v", tok, err)
			}
			if _, err := reg.Issue(t.Context(), k, s, pass); !errors.Is(err, ErrClosed) {
				t.Errorf("结果不明后同一 op_id 的重放应被拒绝：%v", err)
			}
			if creates.Load() != 1 || deletes.Load() != 1 {
				t.Errorf("签发 %d 次、吊销 %d 次，期望各 1 次", creates.Load(), deletes.Load())
			}
			if got := RPCError(err); connect.CodeOf(got) != connect.CodeAborted {
				t.Errorf("RPC 错误码 = %v，期望 Aborted（不可重试）", connect.CodeOf(got))
			}
			warns := logs.entries(t, "GitHub 签发 git 凭据的结果不明，不重试，操作以错误关闭；可能有一枚谁也没拿到的 token，到期自然失效")
			if len(warns) != 1 {
				t.Errorf("应记 1 条 warn：%s", logs.String())
			}
			if strings.Contains(logs.String(), "ghs_noexp_secret") {
				t.Error("日志中有 token")
			}
		})
	}
}

// GitHub 确定没有签发（明确拒绝）：返回它的错误，操作不变，同一 op_id 可以再试。
func TestIssue_NotIssued(t *testing.T) {
	f := newFixture(t)
	k, s := key("op-1"), f.scope(f.repo, "read")
	f.fake.SetFault(fakegithub.CreateTokenRoute(f.fake.InstallationID), fakegithub.Fault{Status: http.StatusUnprocessableEntity})
	if _, err := f.reg.Issue(t.Context(), k, s, pass); err == nil || !gh.NotApplied(err) || errors.Is(err, ErrUnknown) {
		t.Fatalf("应返回 GitHub 的拒绝：%v", err)
	}
	// 范围仍按第一次绑定：换仓库或权限的重放被拒绝，不调用 GitHub
	for name, other := range map[string]Scope{"换仓库": f.scope(f.other, "read"), "换权限": f.scope(f.repo, "write")} {
		if _, err := f.reg.Issue(t.Context(), k, other, pass); !errors.Is(err, ErrScopeMismatch) {
			t.Errorf("确定没有签发后%s应被拒绝：%v", name, err)
		}
	}
	if got := f.createCalls(); got != 1 {
		t.Fatalf("范围不一致的重放不应调用 GitHub，签发 %d 次", got)
	}
	// 同范围重试：在途时后到的同键请求等这一次的结果
	entered, release := f.pause(fakegithub.Fault{})
	retry := f.issueAsync(t.Context(), k, s)
	<-entered
	waiter := f.issueAsync(t.Context(), k, s)
	f.waitWaiters(t, k, 1)
	close(release)
	r1, r2 := <-retry, <-waiter
	if r1.err != nil || r2.err != nil || r1.tok.Token != r2.tok.Token {
		t.Fatalf("同范围重试：%v / %v", r1.err, r2.err)
	}
	if f.createCalls() != 2 || f.onlyIssued(t).Token != r1.tok.Token {
		t.Errorf("签发 %d 次，应为 2 次", f.createCalls())
	}
}

// 发起请求的客户端取消（RPC 断开）不是 attempt 失效的证据：被取消的调用拿不到 token，但操作不关闭；未取消的同键重放
// 拿到同一枚，token 没有被吊销。最终检查在不随客户端取消的 context 中执行。
func TestIssue_CallerCanceled(t *testing.T) {
	f := newFixture(t)
	k, s := key("op-1"), f.scope(f.repo, "read")
	entered, release := f.pause(fakegithub.Fault{})
	ctx, cancel := context.WithCancel(t.Context())
	ch := make(chan result, 1)
	go func() {
		// 检查像数据库查询一样遵守 context：如果用的是客户端的 context，取消之后它会失败
		tok, err := f.reg.Issue(ctx, k, s, func(c context.Context) error { return c.Err() })
		ch <- result{tok, err}
	}()
	<-entered
	cancel()
	close(release)
	r := <-ch
	if !errors.Is(r.err, context.Canceled) || r.tok != nil {
		t.Fatalf("被取消的调用应不交出：%+v %v", r.tok, r.err)
	}
	tok, err := f.reg.Issue(t.Context(), k, s, pass)
	if err != nil {
		t.Fatalf("未取消的重放应拿到 token：%v", err)
	}
	issued := f.onlyIssued(t)
	if tok.Token != issued.Token || issued.Revoked || f.revokeCalls() != 0 {
		t.Errorf("重放应拿到同一枚且未被吊销：吊销 %d 次", f.revokeCalls())
	}
}
