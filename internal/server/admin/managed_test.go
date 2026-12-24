package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/fakecloudbuild"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/managed"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/managed/gcpcloudbuild"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const testPoolProvider = "fake"

type noProvider struct{}

func (noProvider) Platforms() []string       { return nil }
func (noProvider) Account() string           { return "" }
func (noProvider) MaxTimeout() time.Duration { return 0 }

func (noProvider) Submit(context.Context, managed.Submission) (managed.Submitted, error) {
	return managed.Submitted{}, errors.New("测试中不提交")
}

func (noProvider) Observe(context.Context, string, string) (managed.Observation, error) {
	return managed.Observation{State: managed.StateAbsent}, nil
}
func (noProvider) Cancel(context.Context, string) error { return nil }

// withManaged 给测试环境接上托管池（Provider 不访问任何平台）。
func (e *testEnv) withManaged() {
	e.svc.managed = managed.New(managed.Config{PublicURL: "https://kiln.example.com", MasterKey: testMasterKey}, managed.Deps{
		DB: e.db, Engine: e.svc.engine, Hub: e.svc.hub, Log: slog.New(slog.DiscardHandler),
		Providers: map[string]managed.Factory{testPoolProvider: func(json.RawMessage, []byte) (managed.Provider, error) { return noProvider{}, nil }},
	})
}

func poolMsg() *apiv1.ManagedPool {
	return &apiv1.ManagedPool{
		Key: "cloud", Provider: testPoolProvider, Enabled: true, Platforms: []string{"linux/amd64"}, Capabilities: []string{"services"},
		Cpu: 2, MemoryBytes: 8 << 30, MaxConcurrent: 3, MonthlyMinutes: 2500, Config: `{"project":"p"}`,
	}
}

func TestManagedPool(t *testing.T) {
	e := newEnv(t)
	e.withManaged()
	const secret = "service-account-key-do-not-log"

	got, err := e.svc.SetManagedPool(e.ctx, poolMsg(), []byte(secret), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != "cloud" || got.MaxConcurrent != 3 || got.MonthlyMinutes != 2500 || got.Unavailable != "" || got.UpdatedAt == 0 {
		t.Fatalf("保存的池 = %+v", got)
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(got.Config), &cfg); err != nil || cfg["project"] != "p" {
		t.Fatalf("config = %q，err=%v", got.Config, err)
	}

	// 不带凭据的更新保留已有的凭据；停用之后列表里给出原因
	upd := poolMsg()
	upd.Enabled, upd.MaxConcurrent = false, 5
	if _, err := e.svc.SetManagedPool(e.ctx, upd, nil, "bob"); err != nil {
		t.Fatal(err)
	}
	pools, providers, err := e.svc.ListManagedPools(e.ctx)
	if err != nil || len(pools) != 1 || len(providers) != 1 || providers[0] != testPoolProvider {
		t.Fatalf("列表 = %+v，providers=%v，err=%v", pools, providers, err)
	}
	if pools[0].MaxConcurrent != 5 || !strings.Contains(pools[0].Unavailable, "已停用") {
		t.Fatalf("更新后的池 = %+v", pools[0])
	}

	var audits int
	var leaked bool
	if err := e.db.QueryRow(e.ctx, `SELECT count(*), coalesce(bool_or(detail::text LIKE '%' || $1 || '%'), false) FROM audit_log
		WHERE action LIKE 'managed_pool.%'`, secret).Scan(&audits, &leaked); err != nil {
		t.Fatal(err)
	}
	if audits != 2 || leaked {
		t.Fatalf("审计记录 %d 条，凭据出现在其中：%v", audits, leaked)
	}

	if err := e.svc.DeleteManagedPool(e.ctx, "cloud", "alice"); err != nil {
		t.Fatal(err)
	}
	var notFound *PoolNotFoundError
	if err := e.svc.DeleteManagedPool(e.ctx, "cloud", "alice"); !errors.As(err, &notFound) {
		t.Fatalf("删除不存在的池：err = %v", err)
	}
}

func TestManagedPoolRejects(t *testing.T) {
	e := newEnv(t)
	if _, _, err := e.svc.ListManagedPools(e.ctx); !errors.Is(err, errNoManaged) || managedCode(err) != connect.CodeFailedPrecondition {
		t.Fatalf("没有启用托管执行：err = %v", err)
	}
	e.withManaged()
	for name, tc := range map[string]struct {
		mutate func(*apiv1.ManagedPool)
		cred   []byte
	}{
		"config 不是 JSON 对象": {func(p *apiv1.ManagedPool) { p.Config = `[1]` }, []byte("k")},
		"config 为空":         {func(p *apiv1.ManagedPool) { p.Config = `` }, []byte("k")},
		"凭据太长":              {func(*apiv1.ManagedPool) {}, make([]byte, maxPoolCredential+1)},
		"新建没有凭据":            {func(*apiv1.ManagedPool) {}, nil},
		"平台":                {func(p *apiv1.ManagedPool) { p.Platforms = []string{"darwin/arm64"} }, []byte("k")},
	} {
		m := poolMsg()
		tc.mutate(m)
		_, err := e.svc.SetManagedPool(e.ctx, m, tc.cred, "alice")
		if !errors.Is(err, managed.ErrInvalid) || managedCode(err) != connect.CodeInvalidArgument {
			t.Errorf("%s：err = %v，期望 ErrInvalid", name, err)
		}
	}
	if _, err := e.svc.SetManagedPool(e.ctx, nil, []byte("k"), "alice"); !errors.Is(err, errPoolMissing) {
		t.Errorf("缺少池：err = %v", err)
	}
	if pools, _, err := e.svc.ListManagedPools(e.ctx); err != nil || len(pools) != 0 {
		t.Fatalf("无效的请求保存了池：%+v，err=%v", pools, err)
	}
}

func TestManagedPoolGCPPlatformConstraint(t *testing.T) {
	e := newEnv(t)
	e.svc.managed = managed.New(managed.Config{PublicURL: "https://kiln.example.com", MasterKey: testMasterKey}, managed.Deps{
		DB: e.db, Engine: e.svc.engine, Hub: e.svc.hub, Log: slog.New(slog.DiscardHandler),
		Providers: map[string]managed.Factory{gcpcloudbuild.Name: gcpcloudbuild.New},
	})
	f := fakecloudbuild.New()
	t.Cleanup(f.Close)

	cfg := `{"project":"demo-project-1","region":"us-central1","runner_image":"ghcr.io/o/r@sha256:` + strings.Repeat("a", 64) + `"}`
	bad := &apiv1.ManagedPool{
		Key: "gcp", Provider: gcpcloudbuild.Name, Enabled: true, Platforms: []string{"linux/arm64"},
		Cpu: 2, MemoryBytes: 8 << 30, MaxConcurrent: 2, Config: cfg,
	}
	_, err := e.svc.SetManagedPool(e.ctx, bad, f.KeyJSON(), "alice")
	if !errors.Is(err, managed.ErrInvalid) || managedCode(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "linux/amd64") {
		t.Fatalf("Cloud Build 声明 linux/arm64：err = %v，期望拒绝并提示 linux/amd64", err)
	}
	if pools, _, err := e.svc.ListManagedPools(e.ctx); err != nil || len(pools) != 0 {
		t.Fatalf("被拒绝的 Cloud Build 池不应保存：%+v，err=%v", pools, err)
	}

	ok := bad
	ok.Platforms = []string{"linux/amd64"}
	if _, err := e.svc.SetManagedPool(e.ctx, ok, f.KeyJSON(), "alice"); err != nil {
		t.Fatalf("Cloud Build 声明 linux/amd64：%v", err)
	}

	// 同名不同大小写字段（project + Project）必须在保存前直接拒绝，避免入库 jsonb 重排后改变目标项目
	ok.Config = `{"project":"demo-project-1","Project":"demo-project-2","region":"us-central1","runner_image":"ghcr.io/o/r@sha256:` + strings.Repeat("a", 64) + `"}`
	if _, err := e.svc.SetManagedPool(e.ctx, ok, f.KeyJSON(), "alice"); !errors.Is(err, managed.ErrInvalid) {
		t.Fatalf("大小写冲突字段应拒绝保存：err=%v", err)
	}
}

func TestManagedPoolAuditAtomic(t *testing.T) {
	t.Run("保存时写审计失败回滚且不唤醒", func(t *testing.T) {
		e := newEnv(t)
		e.withManaged()
		if _, err := e.db.Exec(e.ctx, `ALTER TABLE audit_log ADD CONSTRAINT test_fail_managed_audit CHECK (action NOT LIKE 'managed_pool.%') NOT VALID`); err != nil {
			t.Fatal(err)
		}
		changed := e.svc.hub.JobsChanged()
		if _, err := e.svc.SetManagedPool(e.ctx, poolMsg(), []byte("cred"), "alice"); err == nil {
			t.Fatal("审计写入失败时 SetManagedPool 应返回错误")
		}
		if pools, _, err := e.svc.ListManagedPools(e.ctx); err != nil || len(pools) != 0 {
			t.Fatalf("审计失败后池不应落库：pools=%+v err=%v", pools, err)
		}
		select {
		case <-changed:
			t.Fatal("保存回滚后不应唤醒调度器")
		default:
		}
	})

	t.Run("删除时写审计失败回滚", func(t *testing.T) {
		e := newEnv(t)
		e.withManaged()
		if _, err := e.svc.SetManagedPool(e.ctx, poolMsg(), []byte("cred"), "alice"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(e.ctx, `ALTER TABLE audit_log ADD CONSTRAINT test_fail_managed_audit CHECK (action NOT LIKE 'managed_pool.%') NOT VALID`); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.DeleteManagedPool(e.ctx, "cloud", "alice"); err == nil {
			t.Fatal("审计写入失败时 DeleteManagedPool 应返回错误")
		}
		if pools, _, err := e.svc.ListManagedPools(e.ctx); err != nil || len(pools) != 1 {
			t.Fatalf("审计失败后池不应被删除：pools=%+v err=%v", pools, err)
		}
	})
}

func TestManagedPoolSetReturnsCommittedSnapshot(t *testing.T) {
	e := newEnv(t)
	e.withManaged()

	// 并发保存与删除同一个空闲池：每次成功的 SetManagedPool 都应返回当次事务写入的完整非空快照
	const rounds = 20
	var wg sync.WaitGroup
	wg.Go(func() {
		for range rounds * 2 {
			_ = e.svc.DeleteManagedPool(e.ctx, "cloud", "bob")
			time.Sleep(time.Millisecond)
		}
	})
	for i := range rounds {
		m := poolMsg()
		m.MaxConcurrent = int32(i + 1)
		got, err := e.svc.SetManagedPool(e.ctx, m, []byte("cred"), "alice")
		if err != nil {
			t.Fatalf("第 %d 轮 SetManagedPool：%v", i, err)
		}
		if got == nil || got.Key != "cloud" || got.Provider != testPoolProvider || got.MaxConcurrent != m.MaxConcurrent || got.Unavailable != "" {
			t.Fatalf("第 %d 轮返回了缺失、错配或状态异常的池快照：got=%+v wantMax=%d", i, got, m.MaxConcurrent)
		}
	}
	wg.Wait()
}

func TestManagedPoolConcurrentDelete(t *testing.T) {
	e := newEnv(t)
	e.withManaged()
	if _, err := e.svc.SetManagedPool(e.ctx, poolMsg(), []byte("cred"), "alice"); err != nil {
		t.Fatal(err)
	}

	// 先持住池锁，让两个并发删除请求都在池锁上排队，释放后应恰有 1 次成功、1 次 PoolNotFoundError、1 条删除审计
	holdTx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdTx.Rollback(e.ctx) }()
	if err := store.LockXact(e.ctx, holdTx, scheduler.PoolLockKey("cloud")); err != nil {
		t.Fatal(err)
	}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, actor := range []string{"alice", "bob"} {
		wg.Go(func() {
			errs[i] = e.svc.DeleteManagedPool(e.ctx, "cloud", actor)
		})
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holdTx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	var okCount, notFoundCount int
	for _, err := range errs {
		var nf *PoolNotFoundError
		switch {
		case err == nil:
			okCount++
		case errors.As(err, &nf) && managedCode(err) == connect.CodeNotFound:
			notFoundCount++
		default:
			t.Fatalf("意外错误：%v", err)
		}
	}
	var audits int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action='managed_pool.delete'`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if okCount != 1 || notFoundCount != 1 || audits != 1 {
		t.Fatalf("并发删除结果 ok=%d notFound=%d audits=%d（errs=%v），期望 1/1/1", okCount, notFoundCount, audits, errs)
	}
}

func TestManagedPoolListReportsProviderInitFailure(t *testing.T) {
	e := newEnv(t)
	e.withManaged()
	if _, err := e.svc.SetManagedPool(e.ctx, poolMsg(), []byte("cred"), "alice"); err != nil {
		t.Fatal(err)
	}
	// 模拟重启后 Provider 初始化失败（例如持久化配置不再通过校验或主密钥不匹配）
	e.svc.managed = managed.New(managed.Config{PublicURL: "https://kiln.example.com", MasterKey: testMasterKey}, managed.Deps{
		DB: e.db, Engine: e.svc.engine, Hub: e.svc.hub, Log: slog.New(slog.DiscardHandler),
		Providers: map[string]managed.Factory{
			testPoolProvider: func(json.RawMessage, []byte) (managed.Provider, error) {
				return nil, errors.New("配置校验失败")
			},
		},
	})
	pools, _, err := e.svc.ListManagedPools(e.ctx)
	if err != nil || len(pools) != 1 {
		t.Fatalf("ListManagedPools：%v %+v", err, pools)
	}
	if !strings.Contains(pools[0].Unavailable, "初始化 Provider 失败") || !strings.Contains(pools[0].Unavailable, "配置校验失败") {
		t.Fatalf("列表应展示 Provider 初始化失败原因：unavailable=%q", pools[0].Unavailable)
	}
}

type credReadTracer struct {
	mu         sync.Mutex
	inTx       bool
	sawCommit  bool
	onPostRead func()
}

func (t *credReadTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := strings.ToLower(strings.TrimSpace(data.SQL))
	t.mu.Lock()
	switch {
	case strings.HasPrefix(sql, "begin"):
		t.inTx = true
	case sql == "commit":
		t.inTx = false
		t.sawCommit = true
	case sql == "rollback":
		t.inTx = false
	}
	postRead := t.sawCommit && !t.inTx && strings.Contains(data.SQL, "SELECT ciphertext, wrapped_dek FROM ci_managed_pools")
	t.mu.Unlock()
	if postRead && t.onPostRead != nil {
		t.onPostRead()
	}
	return ctx
}

func (*credReadTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestManagedPoolSetDoesNotRereadAfterCommit：SetManagedPool 在保存事务内完成快照与状态计算，
// 事务提交后不再重读凭据；即使提交后瞬间有并发删除，响应的 Unavailable 仍准确反映本次提交的池版本。
func TestManagedPoolSetDoesNotRereadAfterCommit(t *testing.T) {
	e := newEnv(t)
	e.withManaged()
	deleter := e.svc.managed

	var (
		mu             sync.Mutex
		postCommitRead bool
	)
	cfg := e.db.Pool.Config().Copy()
	cfg.ConnConfig.Tracer = &credReadTracer{
		onPostRead: func() {
			mu.Lock()
			postCommitRead = true
			mu.Unlock()
			// 若 SetManagedPool 在提交后仍回库读凭据，这里在独立连接上立即删除空闲池以复现误报初始化失败
			_ = deleter.Delete(e.ctx, "cloud")
		},
	}
	tracedPool, err := pgxpool.NewWithConfig(e.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracedPool.Close)
	e.svc.managed = managed.New(managed.Config{PublicURL: "https://kiln.example.com", MasterKey: testMasterKey}, managed.Deps{
		DB: store.New(tracedPool), Engine: e.svc.engine, Hub: e.svc.hub, Log: slog.New(slog.DiscardHandler),
		Providers: map[string]managed.Factory{testPoolProvider: func(json.RawMessage, []byte) (managed.Provider, error) { return noProvider{}, nil }},
	})

	got, err := e.svc.SetManagedPool(e.ctx, poolMsg(), []byte("cred"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	reread := postCommitRead
	mu.Unlock()
	if got == nil || got.Unavailable != "" || reread {
		t.Fatalf("SetManagedPool 应在事务内完成状态计算，提交后不得重读凭据：got=%+v postCommitRead=%v", got, reread)
	}
}
