package gitcred

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
)

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// logBuffer 收集 JSON 日志（并发安全）。
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// entries 返回消息为 msg 的日志。
func (b *logBuffer) entries(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(b.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("日志不是 JSON：%q", line)
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// logTime 解析日志中的时间字段。
func logTime(t *testing.T, v any) time.Time {
	t.Helper()
	s, _ := v.(string)
	tm, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("日志中的时间 %v：%v", v, err)
	}
	return tm
}

// clock 是可以拨动的时钟。
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	fake  *fakegithub.Server
	repo  *fakegithub.Repo
	other *fakegithub.Repo
	reg   *Registry
	logs  *logBuffer
	clock *clock
}

// wait 等 Invalidate 在后台发起的吊销全部结束。
func (f *fixture) wait(t *testing.T) {
	t.Helper()
	if err := f.reg.Wait(t.Context()); err != nil {
		t.Fatalf("等待后台吊销：%v", err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, Config{})
}

func newFixtureWith(t *testing.T, cfg Config) *fixture {
	t.Helper()
	fake := fakegithub.New("alice")
	t.Cleanup(fake.Close)
	repo := &fakegithub.Repo{ID: 1, Owner: "alice", Name: "demo", Dir: t.TempDir(), Private: true}
	other := &fakegithub.Repo{ID: 2, Owner: "alice", Name: "dep", Dir: t.TempDir(), Private: true}
	fake.AddRepo(repo)
	fake.AddRepo(other)
	client := &gh.Client{AppID: fake.AppID, Key: testKey(), APIURL: fake.URL, UploadURL: fake.URL}
	logs := &logBuffer{}
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	reg := New(cfg, Deps{GitHub: client, Log: slog.New(slog.NewJSONHandler(logs, nil)), Now: c.now})
	f := &fixture{fake: fake, repo: repo, other: other, reg: reg, logs: logs, clock: c}
	t.Cleanup(func() { f.assertNoTokenInLogs(t) })
	return f
}

const attempt int64 = 7

func key(op string) Key { return Key{AttemptID: attempt, Epoch: 3, Op: op} }

func (f *fixture) scope(r *fakegithub.Repo, perm string) Scope {
	return Scope{Installation: f.fake.InstallationID, RepoID: r.ID, Repository: r.FullName(), Permissions: map[string]string{"contents": perm}}
}

func pass(context.Context) error { return nil }

// createCalls 返回向 GitHub 请求签发 token 的次数（含失败的）。
func (f *fixture) createCalls() int {
	n := 0
	for _, r := range f.fake.Requests() {
		if r == fakegithub.CreateTokenRoute(f.fake.InstallationID) {
			n++
		}
	}
	return n
}

// revokeCalls 返回吊销请求的次数。
func (f *fixture) revokeCalls() int {
	n := 0
	for _, r := range f.fake.Requests() {
		if r == fakegithub.RevokeTokenRoute {
			n++
		}
	}
	return n
}

// revoked 返回模拟 GitHub 中 token 是否已经吊销。
func (f *fixture) revoked(t *testing.T, token string) bool {
	t.Helper()
	tok, ok := f.fake.IssuedToken(token)
	if !ok {
		t.Fatalf("模拟 GitHub 没有签发过 %s", Fingerprint(token))
	}
	return tok.Revoked
}

// onlyIssued 断言模拟 GitHub 只签发过一枚 token 并返回它。
func (f *fixture) onlyIssued(t *testing.T) fakegithub.Token {
	t.Helper()
	toks := f.fake.IssuedTokens()
	if len(toks) != 1 {
		t.Fatalf("应只签发 1 枚 token，实际 %d 枚", len(toks))
	}
	return toks[0]
}

func (f *fixture) assertNoTokenInLogs(t *testing.T) {
	t.Helper()
	logs := f.logs.String()
	for _, tok := range f.fake.IssuedTokens() {
		if strings.Contains(logs, tok.Token) {
			t.Errorf("日志中出现了 token %s", Fingerprint(tok.Token))
		}
	}
}

// pause 让下一次签发停在模拟 GitHub 中：返回的 entered 在请求到达时关闭，关闭 release 后继续处理。
func (f *fixture) pause(fault fakegithub.Fault) (entered <-chan struct{}, release chan<- struct{}) {
	in, out := make(chan struct{}), make(chan struct{})
	fault.Pause = func() {
		close(in)
		<-out
	}
	f.fake.SetFault(fakegithub.CreateTokenRoute(f.fake.InstallationID), fault)
	return in, out
}

type result struct {
	tok *gh.AccessToken
	err error
}

// issueAsync 在后台签发，结果写到返回的 channel。
func (f *fixture) issueAsync(ctx context.Context, k Key, s Scope) <-chan result {
	ch := make(chan result, 1)
	go func() {
		tok, err := f.reg.Issue(ctx, k, s, pass)
		ch <- result{tok, err}
	}()
	return ch
}

// waitLimit 是测试等待后台请求进入等待状态的上限（超过即失败，而不是挂到测试超时）。
const waitLimit = 10 * time.Second

// waitWaiters 等到签发在途的操作 k 上有 n 个请求在等待。
func (f *fixture) waitWaiters(t *testing.T, k Key, n int) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		f.reg.mu.Lock()
		got := 0
		if o := f.reg.attempts[k.AttemptID].ops[opKey{k.Epoch, k.Op}]; o != nil {
			got = o.waiters
		}
		f.reg.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待的请求只有 %d 个，应为 %d 个", got, n)
		}
		runtime.Gosched()
	}
}
