package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const (
	// defaultReconcileInterval 是托管执行对账的周期。
	defaultReconcileInterval = 15 * time.Second
	// defaultReconcileTimeout 是对账时单次平台调用（Cancel、Observe 各自独立计时）的时限，防止单个故障平台请求无限期挂死。
	defaultReconcileTimeout = 30 * time.Second
	// maxReconcilePools 是并发对账的最大托管池数。
	maxReconcilePools    = 8
	defaultSubmitTimeout = 30 * time.Second
	// defaultAbsentAfter 是提交之后平台上多久查不到这次执行，才认定它不存在。
	defaultAbsentAfter = 5 * time.Minute
	// defaultRejectPause 是平台拒绝一次提交之后，池暂停派发的时间。
	defaultRejectPause = 5 * time.Minute
	// defaultTimeoutMargin 是 job 的时限之外留给一次性 Runner 拉镜像、上传产物和交回结果的时间。
	defaultTimeoutMargin = 15 * time.Minute
	// recordTimeout 是提交返回之后记录结果的时限（Server 正在退出时也要记下）。
	recordTimeout = 10 * time.Second
	// dispatchErrBackoffMin / dispatchErrBackoffMax 是派发遇临时错误后的指数退避范围。
	dispatchErrBackoffMin = 500 * time.Millisecond
	dispatchErrBackoffMax = 30 * time.Second
	// maxProgressBatchesPerPool 是单次派发中单个池最多连续执行的有进展预留批次数，防止繁忙的池饿死排在后面的空闲池。
	maxProgressBatchesPerPool = 4

	errClassRejected = "infra.managed_rejected"
	errClassAbsent   = "infra.managed_absent"
	errClassLost     = "infra.managed_lost"
	errClassExpired  = "infra.managed_expired"
	errClassTimeout  = "timeout"
)

// Config 是 Service 的配置；时间为零值时用默认值。
type Config struct {
	// PublicURL 是一次性 Runner 连接 Server 的地址。
	PublicURL string
	// MasterKey 解密池的平台凭据。
	MasterKey         []byte
	ReconcileInterval time.Duration
	ReconcileTimeout  time.Duration
	SubmitTimeout     time.Duration
	AbsentAfter       time.Duration
	RejectPause       time.Duration
	TimeoutMargin     time.Duration
}

// Deps 是 Service 的依赖。
type Deps struct {
	DB     *store.DB
	Engine *engine.Engine
	// Providers 是这个 Server 支持的 Provider（名称 → 构造函数）。
	Providers map[string]Factory
	Hub       *notify.Hub
	Log       *slog.Logger
}

// Service 管理托管池：向调度核心提供池的快照，把预留提交给平台，并按平台的观察对账。
type Service struct {
	cfg       Config
	db        *store.DB
	engine    *engine.Engine
	factories map[string]Factory
	hub       *notify.Hub
	log       *slog.Logger

	// reserver、prepare 由 Bind 设置（Reserver 依赖本 Service 提供的池快照，只能在它之后构造）。
	reserver *scheduler.Reserver
	prepare  scheduler.Prepare[struct{}]

	mu          sync.Mutex
	providers   map[string]cachedProvider
	localPauses map[string]localPause
	inflight    map[string]map[*cacheTicket]struct{}
	reconciling map[string]bool
}

type cachedProvider struct {
	version int64
	p       Provider
}

type localPause struct {
	version int64
	until   time.Time
	reason  string
}

type cacheTicket struct {
	version int64
	stale   bool
}

var _ scheduler.ManagedSource = (*Service)(nil)

// New 返回 Service。调用 Run 之前先 Bind。
func New(cfg Config, d Deps) *Service {
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&cfg.ReconcileInterval, defaultReconcileInterval)
	def(&cfg.ReconcileTimeout, defaultReconcileTimeout)
	def(&cfg.SubmitTimeout, defaultSubmitTimeout)
	def(&cfg.AbsentAfter, defaultAbsentAfter)
	def(&cfg.RejectPause, defaultRejectPause)
	def(&cfg.TimeoutMargin, defaultTimeoutMargin)
	return &Service{
		cfg: cfg, db: d.DB, engine: d.Engine, factories: d.Providers, hub: d.Hub, log: d.Log,
		providers: map[string]cachedProvider{}, localPauses: map[string]localPause{},
		inflight: map[string]map[*cacheTicket]struct{}{}, reconciling: map[string]bool{},
	}
}

// Bind 接上原子预留入口和预留之前对 job 的检查（生成不了 JobSpec 的 job 直接失败，不占用平台的执行）。
func (s *Service) Bind(r *scheduler.Reserver, prepare scheduler.Prepare[struct{}]) {
	s.reserver, s.prepare = r, prepare
}

// ProviderNames 返回这个 Server 支持的 Provider。
func (s *Service) ProviderNames() []string { return slices.Sorted(maps.Keys(s.factories)) }

// Pools 实现 scheduler.ManagedSource。
func (s *Service) Pools(ctx context.Context) ([]scheduler.ManagedPool, error) {
	now := time.Now()
	s.pruneExpiredLocalPauses(now)
	list, err := ListPools(ctx, s.db)
	if err != nil {
		return nil, err
	}
	out := make([]scheduler.ManagedPool, 0, len(list))
	for _, p := range list {
		out = append(out, s.poolSnapshot(ctx, s.db, p, now, true))
	}
	return out, nil
}

func (s *Service) beginVersionOp(key string, version int64) *cacheTicket {
	t := &cacheTicket{version: version}
	s.mu.Lock()
	set := s.inflight[key]
	if set == nil {
		set = map[*cacheTicket]struct{}{}
		s.inflight[key] = set
	}
	set[t] = struct{}{}
	s.mu.Unlock()
	return t
}

func (s *Service) endVersionOp(key string, t *cacheTicket) {
	if t == nil {
		return
	}
	s.mu.Lock()
	if set := s.inflight[key]; set != nil {
		delete(set, t)
		if len(set) == 0 {
			delete(s.inflight, key)
		}
	}
	s.mu.Unlock()
}

func (s *Service) setLocalPauseIfActive(key string, version int64, ticket *cacheTicket, until time.Time, reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ticket == nil || ticket.stale {
		return false
	}
	if cur, ok := s.localPauses[key]; !ok || cur.version <= version {
		s.localPauses[key] = localPause{version: version, until: until, reason: reason}
	}
	return true
}

func (s *Service) pruneExpiredLocalPauses(now time.Time) {
	s.mu.Lock()
	for k, lp := range s.localPauses {
		if !lp.until.After(now) {
			delete(s.localPauses, k)
		}
	}
	s.mu.Unlock()
}

func (s *Service) clearLocalPause(key string, version int64) {
	if version <= 0 {
		return
	}
	s.mu.Lock()
	if cur, ok := s.localPauses[key]; ok && cur.version <= version {
		delete(s.localPauses, key)
	}
	s.mu.Unlock()
}

func (s *Service) clearPoolVersion(key string, oldVersion int64) {
	if oldVersion <= 0 {
		return
	}
	s.mu.Lock()
	if cur, ok := s.providers[key]; ok && cur.version <= oldVersion {
		delete(s.providers, key)
	}
	if cur, ok := s.localPauses[key]; ok && cur.version <= oldVersion {
		delete(s.localPauses, key)
	}
	for t := range s.inflight[key] {
		if t.version <= oldVersion {
			t.stale = true
		}
	}
	s.mu.Unlock()
}

// withLocalPause 在数据库暂停写入失败回滚时，为同一版本的池套用进程内退避截止时间，
// 防止普通唤醒在退避期内绕过池级暂停继续提交同池其他任务；版本不匹配时只忽略而不删除，仅到期或确认替换/删除旧版本时清理。
func (s *Service) withLocalPause(p *Pool, now time.Time) *Pool {
	s.mu.Lock()
	lp, ok := s.localPauses[p.Key]
	if ok && !lp.until.After(now) {
		delete(s.localPauses, p.Key)
		ok = false
	}
	s.mu.Unlock()
	if !ok || lp.version != p.Version || (p.PausedUntil != nil && !lp.until.After(*p.PausedUntil)) {
		return p
	}
	cp := *p
	until := lp.until
	cp.PausedUntil = &until
	cp.LastError = lp.reason
	return &cp
}

// poolSnapshot 构造池 p 的调度快照，附带 Provider 声明的平台时限上限（扣除余量）。
// Provider 无法初始化时（例如重启后主密钥不匹配或配置损坏）标记池不可用，避免在缺失时限约束的情况下误接任务。
func (s *Service) poolSnapshot(ctx context.Context, q store.Querier, p *Pool, now time.Time, cacheProvider bool) scheduler.ManagedPool {
	p = s.withLocalPause(p, now)
	_, known := s.factories[p.Provider]
	snap := p.snapshot(known, now)
	if known {
		prov, err := s.providerWith(ctx, q, p, cacheProvider)
		if err != nil {
			snap.Unavailable = "初始化 Provider 失败：" + err.Error()
			snap.StructuralUnavailable = true
			return snap
		}
		if limit := prov.MaxTimeout(); limit > 0 {
			if limit <= s.cfg.TimeoutMargin {
				snap.Unavailable = fmt.Sprintf("平台最长时限（%s）不足以容纳余量（%s）", limit, s.cfg.TimeoutMargin)
				snap.StructuralUnavailable = true
			} else {
				snap.MaxTimeout = limit - s.cfg.TimeoutMargin
			}
		}
	}
	return snap
}

// Save 校验并保存一个池；cred 为 nil 时保留已有的凭据。配置和凭据交给 Provider 校验（不访问平台）。池有已经提交、还没结束的
// 执行时不能改 Provider、配置或更换其他账号的凭据（ErrInUse）；允许在目标不变时轮换同一账号的新凭据以恢复对账。
// hooks 在同一事务提交前执行（例如写入审计日志）；提交失败或回滚时不清除缓存也不唤醒派发。
func (s *Service) Save(ctx context.Context, p *Pool, cred []byte, hooks ...func(pgx.Tx) error) error {
	if err := p.validate(); err != nil {
		return err
	}
	f, ok := s.factories[p.Provider]
	if !ok {
		return fmt.Errorf("%w：不支持 Provider %q（可以用 %v）", ErrInvalid, p.Provider, s.ProviderNames())
	}
	check := cred
	if check == nil {
		old, err := credential(ctx, s.db, s.cfg.MasterKey, p.Key)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("%w：新建托管池必须提供凭据", ErrInvalid)
		case err != nil:
			return err
		}
		check = old
	}
	prov, err := f(p.Config, check)
	if err != nil {
		return fmt.Errorf("%w：%w", ErrInvalid, err)
	}
	if supported := prov.Platforms(); len(supported) > 0 {
		for _, pl := range p.Platforms {
			if !slices.Contains(supported, pl) {
				return fmt.Errorf("%w：Provider %s 不支持平台 %s（只支持 %s）", ErrInvalid, p.Provider, pl, strings.Join(supported, "、"))
			}
		}
	}
	sameAccount := func(oldProvider string, oldConfig json.RawMessage, oldCred []byte) bool {
		newAcct := prov.Account()
		if newAcct == "" {
			return false
		}
		oldFactory, ok := s.factories[oldProvider]
		if !ok {
			return false
		}
		oldProv, err := oldFactory(oldConfig, oldCred)
		if err != nil {
			return false
		}
		return oldProv.Account() == newAcct
	}
	oldVersion, err := savePool(ctx, s.db, s.cfg.MasterKey, p, cred, sameAccount, hooks...)
	if err != nil {
		return err
	}
	s.clearPoolVersion(p.Key, oldVersion)
	s.hub.All()
	return nil
}

// Delete 删除一个池；还有没结束的执行时返回 ErrInUse。hooks 在同一事务提交前执行。
func (s *Service) Delete(ctx context.Context, key string, hooks ...func(pgx.Tx) error) error {
	oldVersion, err := deletePool(ctx, s.db, key, hooks...)
	if err != nil {
		return err
	}
	s.clearPoolVersion(key, oldVersion)
	return nil
}

// provider 返回池的 Provider；池的配置没有变时复用同一个实例（它缓存着平台的 access token）。
func (s *Service) provider(ctx context.Context, p *Pool) (Provider, error) {
	return s.providerWith(ctx, s.db, p, true)
}

func (s *Service) providerWith(ctx context.Context, q store.Querier, p *Pool, cacheProvider bool) (Provider, error) {
	var ticket *cacheTicket
	if cacheProvider {
		s.mu.Lock()
		c, ok := s.providers[p.Key]
		s.mu.Unlock()
		if ok && c.version == p.Version {
			return c.p, nil
		}
		ticket = s.beginVersionOp(p.Key, p.Version)
		defer s.endVersionOp(p.Key, ticket)
	}
	f, ok := s.factories[p.Provider]
	if !ok {
		return nil, fmt.Errorf("这个 Server 不支持 Provider %s", p.Provider)
	}
	cred, dbVersion, err := credentialWithVersion(ctx, q, s.cfg.MasterKey, p.Key)
	if err != nil {
		return nil, fmt.Errorf("读取托管池 %s 的凭据：%w", p.Key, err)
	}
	prov, err := f(p.Config, cred)
	if err != nil {
		return nil, fmt.Errorf("托管池 %s 的配置：%w", p.Key, err)
	}
	if cacheProvider && dbVersion == p.Version {
		s.mu.Lock()
		if ticket != nil && !ticket.stale {
			if cur, ok := s.providers[p.Key]; !ok || cur.version <= p.Version {
				s.providers[p.Key] = cachedProvider{version: p.Version, p: prov}
			}
		}
		s.mu.Unlock()
	}
	return prov, nil
}

// Run 并发运行派发循环与定时对账循环，直到 ctx 结束：慢提交不会阻塞其他池的对账与取消。
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { s.runReconcile(ctx) })
	s.runDispatch(ctx)
	wg.Wait()
}

func (s *Service) runDispatch(ctx context.Context) {
	backoff := dispatchErrBackoffMin
	for {
		changed := s.hub.JobsChanged()
		retryAt, err := s.dispatch(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("托管池派发失败", "err", err)
			retryAt = earlier(retryAt, time.Now().Add(backoff))
			backoff = min(backoff*2, dispatchErrBackoffMax)
		} else {
			backoff = dispatchErrBackoffMin
		}
		var (
			retry <-chan time.Time
			timer *time.Timer
		)
		if !retryAt.IsZero() {
			timer = time.NewTimer(max(time.Until(retryAt), 0))
			retry = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *Service) runReconcile(ctx context.Context) {
	tick := time.NewTicker(s.cfg.ReconcileInterval)
	defer tick.Stop()
	q := newReconcileQueue()
	var wg sync.WaitGroup
	for range maxReconcilePools {
		wg.Go(func() { s.reconcileWorker(ctx, q) })
	}
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			batches, err := s.loadInflightPools(ctx)
			if err != nil {
				if ctx.Err() == nil {
					s.log.Error("托管执行对账失败", "err", err)
				}
				continue
			}
			q.enqueue(s, batches)
		}
	}
}

func earlier(a, b time.Time) time.Time {
	if b.IsZero() || (!a.IsZero() && a.Before(b)) {
		return a
	}
	return b
}

// Dispatch 为每个可用的池预留并提交 job。返回最早需要再次尝试派发的时间（延迟调度到期、行锁竞争短重试、已启用池的暂停/月预算恢复，或遇临时错误时的退避时间；零值表示没有）。
func (s *Service) Dispatch(ctx context.Context) (time.Time, error) {
	retryAt, err := s.dispatch(ctx)
	if err != nil {
		retryAt = earlier(retryAt, time.Now().Add(dispatchErrBackoffMin))
	}
	return retryAt, err
}

func (s *Service) dispatch(ctx context.Context) (time.Time, error) {
	now := time.Now()
	s.pruneExpiredLocalPauses(now)
	pools, err := ListPools(ctx, s.db)
	if err != nil {
		return time.Time{}, err
	}
	var (
		retryAt time.Time
		errs    []error
	)
	for _, p := range pools {
		if !p.Enabled {
			continue
		}
		p = s.withLocalPause(p, now)
		_, known := s.factories[p.Provider]
		if p.unavailable(known, now) != "" {
			retryAt = earlier(retryAt, p.resumeAt(known, now))
			continue
		}
		at, err := s.dispatchPool(ctx, p)
		retryAt = earlier(retryAt, at)
		if err != nil {
			errs = append(errs, fmt.Errorf("托管池 %s：%w", p.Key, err))
		}
	}
	return retryAt, errors.Join(errs...)
}

func (s *Service) dispatchPool(ctx context.Context, p *Pool) (time.Time, error) {
	// Server 重启前留下的预留先提交：不会为同一个 job 再建预留
	left, err := scheduler.Reserved(ctx, s.db, p.Key)
	if err != nil {
		return time.Time{}, err
	}
	for _, r := range left {
		if paused := s.submit(ctx, p.Key, r); paused {
			return time.Now().Add(s.cfg.RejectPause), nil
		}
	}
	var (
		cursor   *scheduler.Cursor
		retryAt  time.Time
		progress int
	)
	for ctx.Err() == nil {
		res, err := scheduler.Reserve(ctx, s.reserver, scheduler.Trigger{Managed: &scheduler.ManagedTrigger{Pool: p.Key, Max: p.MaxConcurrent}}, cursor, s.prepare)
		if err != nil {
			return retryAt, err
		}
		if res.Failed > 0 || len(res.Claims) > 0 {
			s.hub.All()
		}
		for _, c := range res.Claims {
			if paused := s.submit(ctx, p.Key, scheduler.Reservation{JobID: c.Job.ID, AttemptID: c.AttemptID, Epoch: c.Epoch}); paused {
				return earlier(retryAt, time.Now().Add(s.cfg.RejectPause)), nil
			}
		}
		retryAt = earlier(retryAt, res.RetryAt)
		switch {
		case res.Unavailable != "":
			return earlier(retryAt, time.Now().Add(s.cfg.RejectPause)), nil
		case res.Failed > 0 || len(res.Claims) > 0:
			progress++
			if progress >= maxProgressBatchesPerPool {
				return earlier(retryAt, time.Now()), nil
			}
			cursor = nil
		case res.Next != nil:
			cursor = res.Next
		default:
			return retryAt, nil
		}
	}
	return retryAt, ctx.Err()
}

// submit 把池 key 的一个预留提交给平台（至多一次）：先写下意图和 token，再调用平台，最后按结果推进。返回 true 表示平台拒绝了
// 提交、池已暂停，这一轮不再向它提交（剩下的预留在下一轮复核时撤销，或者到期后撤销）。
//
// 提交用的池配置在写下意图的事务里、在池的锁之下重新读取，不用调用方在锁外读到的快照：保存配置（savePool）也在这把锁之下，
// 并且在有已提交的 attempt 时拒绝改 Provider、配置和凭据，所以提交和之后的对账用的一定是同一份。预留之后池可能已经改了
// （规格、平台、能力、停用、删除）：按读到的配置用调度的同一套规则复核，job 不再放得下时撤销预留（engine.Release），它按
// 原来的排队位置重新调度。
func (s *Service) submit(ctx context.Context, key string, r scheduler.Reservation) (paused bool) {
	log := s.log.With("pool", key, "job", r.JobID, "attempt", r.AttemptID)
	token, hash := cistore.NewAttemptToken(r.AttemptID)
	tag := NewSubmitTag(r.AttemptID, r.Epoch)
	var (
		timeout time.Duration
		p       *Pool
		// released 非空时预留已撤销，内容是原因。
		released string
		ticket   *cacheTicket
	)
	defer func() {
		if ticket != nil {
			s.endVersionOp(key, ticket)
		}
	}()
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		released = ""
		if ticket != nil {
			s.endVersionOp(key, ticket)
			ticket = nil
		}
		if err := store.LockXact(ctx, tx, scheduler.PoolLockKey(key)); err != nil {
			return err
		}
		if _, err := cistore.LockRunsOfJob(ctx, tx, r.JobID); err != nil {
			return err
		}
		j, err := s.current(ctx, tx, r)
		if err != nil {
			return err
		}
		if p, err = GetPool(ctx, tx, key); err != nil {
			return err
		}
		if released = s.unfit(ctx, tx, p, key, j); released != "" {
			return s.engine.Release(ctx, tx, j, released)
		}
		var inflight int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
			WHERE j.state=$1 AND a.managed_pool=$2 AND a.phase <> $3 AND a.outcome IS NULL`,
			store.JobRunning, key, cistore.PhaseReserved).Scan(&inflight); err != nil {
			return err
		}
		if inflight >= p.MaxConcurrent {
			released = fmt.Sprintf("%s%s 已达到并发上限（%d）", cistore.ManagedPoolLabel, key, p.MaxConcurrent)
			return s.engine.Release(ctx, tx, j, released)
		}
		minutes := j.Spec.TimeoutMinutes
		if minutes <= 0 {
			minutes = workflow.DefaultTimeoutMinutes
		}
		timeout = time.Duration(minutes)*time.Minute + s.cfg.TimeoutMargin
		if err := s.engine.MarkSubmitting(ctx, tx, r.JobID, r.AttemptID, r.Epoch, hash, tag); err != nil {
			return err
		}
		ticket = s.beginVersionOp(key, p.Version)
		return nil
	})
	if errors.Is(err, engine.ErrStale) {
		return false
	}
	if err != nil {
		log.Error("写下提交意图失败，预留到期后撤销", "err", err)
		return false
	}
	s.hub.All()
	if released != "" {
		log.Info("预留之后池变了，撤销预留", "reason", released)
		return false
	}

	var sub Submitted
	prov, err := s.provider(ctx, p)
	if err != nil {
		err = &RejectedError{Err: err}
	} else {
		sctx, cancel := context.WithTimeout(ctx, s.cfg.SubmitTimeout)
		sub, err = prov.Submit(sctx, Submission{Tag: tag, ServerURL: s.cfg.PublicURL, Token: token, Timeout: timeout})
		cancel()
	}

	// Server 正在退出时也要把结果记下：没记下的留在 submitting，重启后按结果不明对账
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	var rejected *RejectedError
	switch {
	case err == nil:
		log.Info("已提交到托管池", "external", sub.ExternalID)
		var queued bool
		if err := s.db.Tx(rctx, func(tx pgx.Tx) error {
			queued = false
			err := s.engine.MarkQueued(rctx, tx, r.JobID, r.AttemptID, r.Epoch, sub.ExternalID, sub.URL)
			if errors.Is(err, engine.ErrStale) {
				// 一次性 Runner 可能在 Submit 回包前就已经完成并结束这次 attempt：保留其结果与后续 attempt 状态，只补齐缺失的平台标识和链接
				_, berr := tx.Exec(rctx, `UPDATE attempts SET external_id=coalesce(nullif(external_id, ''), nullif($4, '')),
					external_url=coalesce(nullif(external_url, ''), nullif($5, ''))
					WHERE id=$1 AND job_id=$2 AND epoch=$3 AND submit_tag=$6`,
					r.AttemptID, r.JobID, r.Epoch, sub.ExternalID, sub.URL, tag)
				return berr
			}
			if err != nil {
				return err
			}
			queued = true
			return nil
		}); err != nil {
			log.Error("记录提交结果失败，等待对账", "err", err)
		} else if queued {
			s.hub.All()
		}
		return false
	case errors.As(err, &rejected):
		log.Warn("平台拒绝了提交，暂停这个池", "err", err, "pause", s.cfg.RejectPause)
		paused, err := s.finishRejected(rctx, p, r, rejected)
		if err != nil {
			if s.setLocalPauseIfActive(p.Key, p.Version, ticket, time.Now().Add(s.cfg.RejectPause), rejected.Error()) {
				log.Error("记录提交被拒绝并暂停托管池失败，已在本地暂停该版本池并等待对账", "err", err)
			} else {
				log.Error("记录提交被拒绝并暂停托管池失败，该池版本已更新或删除，等待对账", "err", err)
			}
		} else {
			s.clearLocalPause(p.Key, p.Version)
		}
		return paused
	default:
		log.Warn("提交结果不明，等待对账（不会重新提交）", "err", err)
		if err := s.markUnknown(rctx, r); err != nil {
			if !errors.Is(err, engine.ErrStale) {
				log.Error("记录提交结果不明失败，等待对账", "err", err)
			}
		} else {
			s.hub.All()
		}
		return false
	}
}

// finishRejected 在同一事务内按提交时的池版本暂停池并结束被拒绝的 attempt（重排 job）。暂停写入失败时整笔事务回滚、
// 不唤醒派发，attempt 留在 submitting 等待对账恢复，避免未暂停而连续重试耗尽额度；池已更新时不暂停新配置。
func (s *Service) finishRejected(ctx context.Context, p *Pool, r scheduler.Reservation, rejected *RejectedError) (paused bool, err error) {
	msg := "托管池 " + p.Key + " 拒绝了提交：" + rejected.Error()
	res := engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassRejected, Message: msg}
	var finished bool
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		paused, finished = false, false
		if err := store.LockXact(ctx, tx, scheduler.PoolLockKey(p.Key)); err != nil {
			return err
		}
		runs, err := cistore.LockRunsOfJob(ctx, tx, r.JobID)
		if err != nil {
			return err
		}
		j, err := s.current(ctx, tx, r)
		if err != nil && !errors.Is(err, engine.ErrStale) {
			return err
		}
		if err == nil {
			if err := s.engine.FinishObserved(ctx, tx, j, res, runs); err != nil {
				if !errors.Is(err, engine.ErrStale) {
					return err
				}
			} else {
				finished = true
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE ci_managed_pools SET paused_until=clock_timestamp()+make_interval(secs => $2), last_error=$3 WHERE key=$1 AND version=$4`,
			p.Key, s.cfg.RejectPause.Seconds(), rejected.Error(), p.Version)
		if err != nil {
			return err
		}
		paused = tag.RowsAffected() > 0
		return nil
	})
	if err != nil {
		return true, err
	}
	if finished {
		s.engine.AttemptEnded(ctx, r.AttemptID)
	}
	s.hub.All()
	return paused, nil
}

// unfit 返回 j 不能提交到池 p 的原因（空表示可以）：池不存在、现在不接 job，或者 j 的平台、能力、资源、时限不再符合它。判断与
// 预留时相同（scheduler.ManagedPool）。
func (s *Service) unfit(ctx context.Context, q store.Querier, p *Pool, key string, j *cistore.Job) string {
	if p == nil {
		return cistore.ManagedPoolLabel + key + " 已删除"
	}
	snap := s.poolSnapshot(ctx, q, p, time.Now(), true)
	req := scheduler.RequirementsOf(j)
	if why := snap.Mismatch(req); why != "" {
		return why
	}
	if !snap.Fits(req) {
		return fmt.Sprintf("%s%s 的执行槽（%g CPU / %d 字节内存）放不下这个 job", cistore.ManagedPoolLabel, key, p.PerJob.CPU, p.PerJob.Memory)
	}
	return ""
}

func (s *Service) markUnknown(ctx context.Context, r scheduler.Reservation) error {
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		j, err := s.current(ctx, tx, r)
		if err != nil {
			return err
		}
		return s.engine.MarkUnknown(ctx, tx, j)
	})
}

// current 锁住 r 的 job 并确认 r 仍是它当前的 attempt；否则返回 engine.ErrStale。
func (s *Service) current(ctx context.Context, tx pgx.Tx, r scheduler.Reservation) (*cistore.Job, error) {
	j, err := cistore.GetJob(ctx, tx, r.JobID, true)
	if err != nil {
		return nil, err
	}
	if j.State != store.JobRunning || j.Epoch != r.Epoch || j.CurrentAttemptID == nil || *j.CurrentAttemptID != r.AttemptID {
		return nil, engine.ErrStale
	}
	return j, nil
}

// finishEnded 按平台的终态确认结束 r，并在同一锁内补齐此前尚未记下的平台标识与链接。
func (s *Service) finishEnded(ctx context.Context, r scheduler.Reservation, extID, extURL string, res engine.AttemptResult) error {
	return s.finishWith(ctx, r, extID, extURL, func(bool, time.Duration) (engine.AttemptResult, bool) { return res, true })
}

// finishWith 与 finishEnded 相同，但结果由 choose 在锁住 job 之后决定（与 StartAttempt 互斥）：started 是一次性 Runner 是否已经
// 取走任务，running 是从那时起经过的时间；choose 返回 false 时不结束。
func (s *Service) finishWith(ctx context.Context, r scheduler.Reservation, extID, extURL string, choose func(started bool, running time.Duration) (engine.AttemptResult, bool)) error {
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(ctx, tx, r.JobID)
		if err != nil {
			return err
		}
		j, err := s.current(ctx, tx, r)
		if err != nil {
			return err
		}
		var started bool
		var seconds float64
		if err := tx.QueryRow(ctx, `SELECT exec_started_at IS NOT NULL, coalesce(extract(epoch FROM clock_timestamp() - exec_started_at), 0)::float8
			FROM attempts WHERE id=$1`, r.AttemptID).Scan(&started, &seconds); err != nil {
			return err
		}
		res, ok := choose(started, time.Duration(seconds*float64(time.Second)))
		if !ok {
			return engine.ErrStale
		}
		if extID != "" || extURL != "" {
			if _, err := tx.Exec(ctx, `UPDATE attempts SET external_id=coalesce(nullif(external_id, ''), nullif($2, '')),
				external_url=coalesce(nullif(external_url, ''), nullif($3, '')) WHERE id=$1`, r.AttemptID, extID, extURL); err != nil {
				return err
			}
		}
		return s.engine.FinishObserved(ctx, tx, j, res, runs)
	})
	if errors.Is(err, engine.ErrStale) {
		return nil
	}
	if err != nil {
		return err
	}
	s.engine.AttemptEnded(ctx, r.AttemptID)
	s.hub.All()
	return nil
}

// Status 返回池现在不接 job 的原因（空表示可以接），与调度快照使用同一套初始化与时限检查。
func (s *Service) Status(ctx context.Context, p *Pool) string {
	snap := s.poolSnapshot(ctx, s.db, p, time.Now(), true)
	return snap.Unusable()
}

// StatusInTx 在当前持有池锁的事务内计算池状态（不写入 Provider 缓存，避免事务回滚污染缓存），
// 用于保存响应在提交前确定快照状态，不受提交后并发删除影响。
func (s *Service) StatusInTx(ctx context.Context, tx pgx.Tx, p *Pool) string {
	snap := s.poolSnapshot(ctx, tx, p, time.Now(), false)
	return snap.Unusable()
}
