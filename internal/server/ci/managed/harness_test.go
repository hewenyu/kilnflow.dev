package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// 测试环境：真实的 Postgres（pgtest）、Engine、Reserver 和 Service；平台由 fakeProvider 代替。

const (
	testLeaseTTL    = 2 * time.Minute
	testProvider    = "fake"
	testPool        = "cloud"
	testPublicURL   = "https://kiln.example.com"
	testJobMinutes  = 10
	testAbsentAfter = 5 * time.Minute
	testNextProject = "next"
	gib             = int64(1 << 30)
)

var testMasterKey = []byte("0123456789abcdef0123456789abcdef")

// fakeBuild 是 fakeProvider 上的一次执行。
type fakeBuild struct {
	id  string
	obs Observation
}

// fakeProvider 是内存中的平台。
type fakeProvider struct {
	mu      sync.Mutex
	submits []Submission
	// submitErr 非 nil 时 Submit 返回它；created 决定这次提交在平台上是否其实创建了执行（响应丢失）。
	submitErr error
	created   bool
	// hidden 为 true 时按 tag 查不到（平台的列表还没有收敛）。
	hidden     bool
	platforms  []string
	account    string
	maxTimeout time.Duration
	cancelErr  error
	observeErr error
	builds     map[string]*fakeBuild
	cancels    []string
	observes   int
	// onSubmit、onObserve、onObserveTag、onCancel 在对应方法开始/返回之前调用（不持锁）。
	onSubmit     func(context.Context, Submission)
	onObserve    func()
	onObserveTag func(tag, externalID string)
	onCancel     func(context.Context, string) error
}

func newFakeProvider() *fakeProvider { return &fakeProvider{builds: map[string]*fakeBuild{}} }

func (f *fakeProvider) Platforms() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.platforms...)
}

func (f *fakeProvider) Account() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.account
}

func (f *fakeProvider) MaxTimeout() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxTimeout
}

func (f *fakeProvider) Submit(ctx context.Context, s Submission) (Submitted, error) {
	if f.onSubmit != nil {
		f.onSubmit(ctx, s)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submits = append(f.submits, s)
	if f.submitErr == nil || f.created {
		f.builds[s.Tag] = &fakeBuild{id: "b-" + s.Tag, obs: Observation{State: StateQueued}}
	}
	if f.submitErr != nil {
		return Submitted{}, f.submitErr
	}
	return Submitted{ExternalID: "b-" + s.Tag, URL: "https://console.example.com/b-" + s.Tag}, nil
}

func (f *fakeProvider) Observe(ctx context.Context, tag, externalID string) (Observation, error) {
	if f.onObserve != nil {
		f.onObserve()
	}
	if f.onObserveTag != nil {
		f.onObserveTag(tag, externalID)
	}
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observes++
	if f.observeErr != nil {
		return Observation{}, f.observeErr
	}
	for t, b := range f.builds {
		if (externalID != "" && b.id == externalID) || (externalID == "" && t == tag && !f.hidden) {
			o := b.obs
			o.ExternalID, o.URL = b.id, "https://console.example.com/"+b.id
			return o, nil
		}
	}
	return Observation{State: StateAbsent}, nil
}

func (f *fakeProvider) Cancel(ctx context.Context, externalID string) error {
	f.mu.Lock()
	f.cancels = append(f.cancels, externalID)
	hook := f.onCancel
	err := f.cancelErr
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, externalID)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// set 设置 tag 对应的执行在平台上的状态。
func (f *fakeProvider) set(tag string, o Observation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.builds[tag].obs = o
}

func (f *fakeProvider) submitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submits)
}

// credProvider 为测试中的同一账号凭据轮换模拟独立密钥状态（共享底层 builds，各自带账号与失效开关）。
type credProvider struct {
	*fakeProvider
	acct    string
	revoked func() bool
}

func (c *credProvider) Account() string { return c.acct }

func (c *credProvider) Submit(ctx context.Context, s Submission) (Submitted, error) {
	if c.revoked != nil && c.revoked() {
		if c.onSubmit != nil {
			c.onSubmit(ctx, s)
		}
		c.mu.Lock()
		c.submits = append(c.submits, s)
		c.mu.Unlock()
		return Submitted{}, &RejectedError{Err: errors.New("401 service account key revoked")}
	}
	return c.fakeProvider.Submit(ctx, s)
}

func (c *credProvider) Observe(ctx context.Context, tag, externalID string) (Observation, error) {
	if c.revoked != nil && c.revoked() {
		return Observation{}, errors.New("401 service account key revoked")
	}
	return c.fakeProvider.Observe(ctx, tag, externalID)
}

func (c *credProvider) Cancel(ctx context.Context, externalID string) error {
	if c.revoked != nil && c.revoked() {
		return errors.New("401 service account key revoked")
	}
	return c.fakeProvider.Cancel(ctx, externalID)
}

type harness struct {
	t    *testing.T
	ctx  context.Context
	db   *store.DB
	eng  *engine.Engine
	svc  *Service
	prov *fakeProvider
	// next 是池的配置改到 testNextProject 之后用的平台。
	next *fakeProvider
	// revokedKeys 记录被撤销的测试凭据（格式 "acct:<account>:<keyID>" 中的 keyID）。
	revokedMu   sync.Mutex
	revokedKeys map[string]bool
	seq         atomic.Int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, ctx: t.Context(), db: store.New(pgtest.Pool(t)), prov: newFakeProvider(), next: newFakeProvider(), revokedKeys: map[string]bool{}}
	h.restart()
	return h
}

// restart 模拟 Server 重启：新建 Engine、Reserver 和 Service（数据库和平台不变）。
func (h *harness) restart() {
	log := slog.New(slog.DiscardHandler)
	hub, ob := notify.NewHub(), outbox.NewWriter(true)
	h.eng = engine.New(engine.Config{InfraRetryMax: 2, LeaseTTL: testLeaseTTL, CancelGrace: 30 * time.Second, SweepInterval: time.Hour},
		engine.Deps{DB: h.db, CAS: &cas.FSStore{Root: h.t.TempDir()}, Outbox: ob, Hub: hub, Log: log})
	h.svc = New(Config{PublicURL: testPublicURL, MasterKey: testMasterKey, AbsentAfter: testAbsentAfter}, Deps{
		DB: h.db, Engine: h.eng, Hub: hub, Log: log,
		Providers: map[string]Factory{testProvider: h.factory, "other": h.factory},
	})
	r := scheduler.New(scheduler.Config{LeaseTTL: testLeaseTTL}, scheduler.Deps{DB: h.db, Engine: h.eng, Outbox: ob, Managed: h.svc, Log: log})
	h.svc.Bind(r, func(context.Context, store.Querier, *cistore.Job, int64, int64) (struct{}, error) {
		return struct{}{}, nil
	})
}

func (h *harness) revokeKey(keyID string) {
	h.revokedMu.Lock()
	h.revokedKeys[keyID] = true
	h.revokedMu.Unlock()
}

func (h *harness) isRevoked(keyID string) bool {
	h.revokedMu.Lock()
	defer h.revokedMu.Unlock()
	return h.revokedKeys[keyID]
}

// factory 是测试中的 Provider 构造函数：配置里 bad 为真时拒绝；project 为 testNextProject 时返回另一个平台 next（模拟池改到
// 别的项目），否则返回 prov。凭据形如 "acct:<account>:<keyID>" 时返回绑定账号身份和撤销状态的包装器。
func (h *harness) factory(cfg json.RawMessage, cred []byte) (Provider, error) {
	var c struct {
		Bad     bool
		Project string
	}
	if err := json.Unmarshal(cfg, &c); err != nil || c.Bad {
		return nil, errors.New("配置被 Provider 拒绝")
	}
	base := h.prov
	if c.Project == testNextProject {
		base = h.next
	}
	if rest, ok := strings.CutPrefix(string(cred), "acct:"); ok {
		acct, keyID, hasKey := strings.Cut(rest, ":")
		if !hasKey || acct == "" || keyID == "" {
			return nil, errors.New("凭据格式无效")
		}
		return &credProvider{fakeProvider: base, acct: acct, revoked: func() bool { return h.isRevoked(keyID) }}, nil
	}
	return base, nil
}

func (h *harness) nextSeq() int64 { return h.seq.Add(1) }

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.Exec(h.ctx, sql, args...); err != nil {
		h.t.Fatalf("%s：%v", sql, err)
	}
}

// pool 返回默认的池配置：linux/amd64、services 和 effects、2 CPU / 8 GiB、并发 2。
func pool(opts ...func(*Pool)) *Pool {
	p := &Pool{
		Key: testPool, Provider: testProvider, Enabled: true, Platforms: []string{"linux/amd64"},
		Capabilities: []string{scheduler.CapServices, scheduler.CapEffects}, PerJob: store.Resources{CPU: 2, Memory: 8 * gib},
		MaxConcurrent: 2, Config: json.RawMessage(`{}`),
	}
	for _, f := range opts {
		f(p)
	}
	return p
}

func (h *harness) savePool(opts ...func(*Pool)) {
	h.t.Helper()
	if err := h.svc.Save(h.ctx, pool(opts...), []byte("credential")); err != nil {
		h.t.Fatalf("保存托管池：%v", err)
	}
}

// resave 在默认的 8 CPU 池上应用 opts 后保存（不换凭据）。
func (h *harness) resave(opts ...func(*Pool)) {
	h.t.Helper()
	all := append([]func(*Pool){func(p *Pool) { p.PerJob.CPU = 8 }}, opts...)
	if err := h.svc.Save(h.ctx, pool(all...), nil); err != nil {
		h.t.Fatalf("修改托管池：%v", err)
	}
}

// addJob 创建一个仓库、一个 active 的 run 和其中一个排队已久的 pending job（linux/amd64、oci、1 CPU / 1 GiB），返回 job ID。
func (h *harness) addJob(opts ...func(*workflow.Spec)) int64 {
	h.t.Helper()
	n := h.nextSeq()
	repo := 1000 + n
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency) VALUES ($1, 1, 1, 'o', $2, 'x', 8)`,
		repo, fmt.Sprintf("r%d", repo))
	var run int64
	if err := h.db.QueryRow(h.ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', $2, 'active') RETURNING id`, repo, fmt.Sprintf("run-%d", n)).Scan(&run); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO run_reruns (run_id, rerun, state) VALUES ($1, 0, 'active')`, run)
	spec := workflow.Spec{
		Platform: "linux/amd64", Executor: workflow.ExecutorOCI, Container: "alpine", CPU: 1, MemoryBytes: gib,
		Steps: []workflow.StepSpec{{Name: "build", Run: "make", Shell: "sh"}}, TimeoutMinutes: testJobMinutes,
	}
	for _, f := range opts {
		f(&spec)
	}
	var id int64
	name := fmt.Sprintf("job%d", n)
	err := h.db.QueryRow(h.ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state,
		priority, effects, input_digest, queued_at, needs, rerun)
		VALUES ('normal', $1, $2, $2, $2, $3, $4, $5, 'pending', 1, $6, 'in', now() - make_interval(secs => $7), '{}', 0) RETURNING id`,
		run, name, store.MustJSON(spec), spec.Platform, spec.Executor, spec.Effects, (2 * scheduler.SchedDelay).Seconds()).Scan(&id)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

func withEffects(s *workflow.Spec) { s.Effects = true }

func (h *harness) dispatch() {
	h.t.Helper()
	if _, err := h.svc.Dispatch(h.ctx); err != nil {
		h.t.Fatalf("派发：%v", err)
	}
}

func (h *harness) reconcile() {
	h.t.Helper()
	if err := h.svc.Reconcile(h.ctx); err != nil {
		h.t.Fatalf("对账：%v", err)
	}
}

// jobState 是测试关心的 job 和它最近一次 attempt 的字段。
type jobState struct {
	State    store.JobState
	Reason   string
	Lease    *time.Time
	Started  *time.Time
	Attempts int
	// 以下是最近一次 attempt（不一定还是当前的）。
	AttemptID  int64
	Epoch      int64
	Phase      string
	Outcome    string
	ErrClass   string
	ExternalID string
	SubmitTag  string
	HasToken   bool
}

func (h *harness) jobErr(id int64) (jobState, error) {
	var s jobState
	err := h.db.QueryRow(h.ctx, `SELECT j.state, coalesce(j.reason, ''), j.lease_expires_at, j.started_at, (SELECT count(*) FROM attempts WHERE job_id=j.id),
			a.id, a.epoch, a.phase, coalesce(a.outcome, ''), coalesce(a.error_class, ''), coalesce(a.external_id, ''), coalesce(a.submit_tag, ''), a.token_hash IS NOT NULL
		FROM jobs j JOIN attempts a ON a.job_id=j.id WHERE j.id=$1 ORDER BY a.id DESC LIMIT 1`, id).
		Scan(&s.State, &s.Reason, &s.Lease, &s.Started, &s.Attempts, &s.AttemptID, &s.Epoch, &s.Phase, &s.Outcome, &s.ErrClass, &s.ExternalID, &s.SubmitTag, &s.HasToken)
	if err != nil {
		return jobState{}, fmt.Errorf("读取 job %d：%w", id, err)
	}
	return s, nil
}

func (h *harness) job(id int64) jobState {
	h.t.Helper()
	s, err := h.jobErr(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

func (s jobState) tag() string {
	if s.SubmitTag != "" {
		return s.SubmitTag
	}
	return TagFor(s.AttemptID, s.Epoch)
}

func (h *harness) startErr(id int64) error {
	s, err := h.jobErr(id)
	if err != nil {
		return err
	}
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error { return h.eng.MarkStarted(h.ctx, tx, id, s.AttemptID, s.Epoch) }); err != nil {
		return fmt.Errorf("开始执行：%w", err)
	}
	return nil
}

// start 模拟一次性 Runner 取到任务（StartAttempt）。
func (h *harness) start(id int64) {
	h.t.Helper()
	if err := h.startErr(id); err != nil {
		h.t.Fatal(err)
	}
}

// submittedAgo 把 job 最近一次 attempt 的提交时间改成 d 之前。
func (h *harness) submittedAgo(id int64, d time.Duration) {
	h.t.Helper()
	h.exec(`UPDATE attempts SET submitted_at=now() - make_interval(secs => $2) WHERE id=$1`, h.job(id).AttemptID, d.Seconds())
}

func (h *harness) tokenValid(token string) bool {
	h.t.Helper()
	_, ok, err := cistore.AttemptOfToken(h.ctx, h.db, token)
	if err != nil {
		h.t.Fatal(err)
	}
	return ok
}

func waitLockHeld(t *testing.T, lockHeld <-chan struct{}, releaseLock chan struct{}, lockErr <-chan error) {
	t.Helper()
	select {
	case <-lockHeld:
	case err := <-lockErr:
		t.Fatalf("持锁准备失败：%v", err)
	case <-time.After(2 * time.Second):
		close(releaseLock)
		select {
		case err := <-lockErr:
			t.Fatalf("等待持锁就绪超时（lockErr=%v）", err)
		case <-time.After(200 * time.Millisecond):
			t.Fatal("等待持锁就绪超时（持锁协程未退出）")
		}
	}
}
