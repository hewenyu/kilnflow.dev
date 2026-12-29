package autoscale

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	defaultReconcileInterval = 30 * time.Second
	defaultOrphanInterval    = 5 * time.Minute
	defaultBootTimeout       = 12 * time.Minute
	defaultStockoutCooldown  = 2 * time.Minute
	defaultTransientCooldown = time.Minute
	defaultAuthCooldown      = 5 * time.Minute
	maxTemplateCooldown      = 15 * time.Minute
	maxCooldownShift         = 4
	defaultGlobalMaxInst     = 20
	defaultClusterTag        = "kiln"
	defaultOrphanGrace       = 2 * time.Minute
	defaultMinOfflineGrace   = 15 * time.Minute
	firstIdleOfflineBuffer   = 2 * time.Minute
	minFirstIdleOfflineGrace = 5 * time.Minute
	enrollTokenBootMargin    = 3 * time.Minute
	autoscaleLockKey         = "kiln:ci-autoscale"
	maxInstanceNameLen       = 63
	reasonPreempted          = "preempted"
	reasonBootTimeout        = "boot_timeout"
	reasonMaxLifetime        = "max_lifetime"
	reasonIdle               = "idle"
	reasonCreateFailed       = "create_failed"
)

// ControllerConfig 是弹性伸缩控制器的运行参数，零值字段均取默认配置。
type ControllerConfig struct {
	Interval           time.Duration
	OrphanInterval     time.Duration
	BootTimeout        time.Duration
	StockoutCooldown   time.Duration
	GlobalMaxInstances int
	PublicURL          string
	ClusterTag         string
	OrphanGrace        time.Duration
	Now                func() time.Time
}

// ControllerDeps 是弹性伸缩控制器的外部依赖。
type ControllerDeps struct {
	DB       *store.DB
	Store    *Store
	Registry *cloud.Registry
	Hub      *notify.Hub
	Log      *slog.Logger
}

// Controller 负责多云弹性临时 Runner 的按需创建、回收销毁与孤儿实例对账。
type Controller struct {
	cfg      ControllerConfig
	db       *store.DB
	store    *Store
	registry *cloud.Registry
	hub      *notify.Hub
	log      *slog.Logger

	mu         sync.Mutex
	lastOrphan time.Time
	failStreak map[int64]int
}

// NewController 构造弹性伸缩控制器并填充缺省配置。
func NewController(cfg ControllerConfig, deps ControllerDeps) *Controller {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultReconcileInterval
	}
	if cfg.OrphanInterval <= 0 {
		cfg.OrphanInterval = defaultOrphanInterval
	}
	if cfg.BootTimeout <= 0 {
		cfg.BootTimeout = defaultBootTimeout
	}
	if cfg.StockoutCooldown <= 0 {
		cfg.StockoutCooldown = defaultStockoutCooldown
	}
	if cfg.GlobalMaxInstances <= 0 {
		cfg.GlobalMaxInstances = defaultGlobalMaxInst
	}
	if strings.TrimSpace(cfg.ClusterTag) == "" {
		cfg.ClusterTag = defaultClusterTag
	}
	if cfg.OrphanGrace <= 0 {
		cfg.OrphanGrace = defaultOrphanGrace
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	log := deps.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Controller{
		cfg:        cfg,
		db:         deps.DB,
		store:      deps.Store,
		registry:   deps.Registry,
		hub:        deps.Hub,
		log:        log,
		lastOrphan: cfg.Now(),
		failStreak: map[int64]int{},
	}
}

func (c *Controller) now() time.Time { return c.cfg.Now() }

func (c *Controller) enrollTokenTTL() time.Duration {
	return max(c.cfg.BootTimeout+enrollTokenBootMargin, defaultEnrollTokenTTL)
}

func (c *Controller) recordTemplateFailure(tplID int64, base time.Duration) time.Time {
	c.mu.Lock()
	streak := c.failStreak[tplID] + 1
	c.failStreak[tplID] = streak
	c.mu.Unlock()
	shift := min(streak-1, maxCooldownShift)
	d := min(base<<shift, maxTemplateCooldown)
	return c.now().Add(d)
}

func (c *Controller) clearTemplateFailure(tplID int64) {
	c.mu.Lock()
	delete(c.failStreak, tplID)
	c.mu.Unlock()
}

// Run 运行事件驱动的弹性伸缩协调循环，直到 ctx 取消。
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.Interval)
	defer ticker.Stop()
	for {
		var ch <-chan struct{}
		if c.hub != nil {
			ch = c.hub.JobsChanged()
		}
		if err := c.ReconcileOnce(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("弹性伸缩协调周期失败", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-ch:
		}
	}
}

type reconcilePass struct {
	c     *Controller
	conn  *pgxpool.Conn
	store *Store
	cache map[int64]cloud.Provider
}

func (c *Controller) withLock(ctx context.Context, fn func(context.Context, *reconcilePass) error) (err error) {
	conn, err := c.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	unlock, locked, err := store.TryAdvisoryLock(ctx, conn, autoscaleLockKey)
	if err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer func() {
		if uerr := unlock(ctx); uerr != nil {
			err = errors.Join(err, fmt.Errorf("释放弹性伸缩控制器锁：%w", uerr))
		}
	}()
	p := &reconcilePass{
		c:     c,
		conn:  conn,
		store: c.store.WithConn(conn),
		cache: map[int64]cloud.Provider{},
	}
	return fn(ctx, p)
}

// ReconcileOnce 执行一轮完整的回收销毁、按需扩容与周期性孤儿实例对账。
func (c *Controller) ReconcileOnce(ctx context.Context) error {
	return c.withLock(ctx, func(ctx context.Context, p *reconcilePass) error {
		reclaimErr := p.reclaimInstances(ctx)
		scaleErr := p.scaleUp(ctx)

		var orphanErr error
		if c.orphanDue() {
			orphanErr = p.reconcileOrphans(ctx)
			c.markOrphanDone()
		}
		return errors.Join(reclaimErr, scaleErr, orphanErr)
	})
}

// ReconcileOrphansOnce 立即执行一次孤儿云实例对账与清理。
func (c *Controller) ReconcileOrphansOnce(ctx context.Context) error {
	return c.withLock(ctx, func(ctx context.Context, p *reconcilePass) error {
		err := p.reconcileOrphans(ctx)
		c.markOrphanDone()
		return err
	})
}

func (c *Controller) orphanDue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now().Sub(c.lastOrphan) >= c.cfg.OrphanInterval
}

func (c *Controller) markOrphanDone() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastOrphan = c.now()
}

type providerMaps struct {
	providers []CloudProvider
	templates []CloudTemplate
	provByID  map[int64]CloudProvider
	tplByID   map[int64]CloudTemplate
}

func (p *reconcilePass) loadConfigMaps(ctx context.Context) (*providerMaps, error) {
	providers, err := p.store.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	templates, err := p.store.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	m := &providerMaps{
		providers: providers,
		templates: templates,
		provByID:  make(map[int64]CloudProvider, len(providers)),
		tplByID:   make(map[int64]CloudTemplate, len(templates)),
	}
	for _, prov := range providers {
		m.provByID[prov.ID] = prov
	}
	for _, t := range templates {
		m.tplByID[t.ID] = t
	}
	return m, nil
}

func (p *reconcilePass) openProvider(ctx context.Context, prov CloudProvider) (cloud.Provider, error) {
	if cp, ok := p.cache[prov.ID]; ok {
		return cp, nil
	}
	drv, ok := p.c.registry.Get(cloud.Kind(prov.Kind))
	if !ok {
		return nil, fmt.Errorf("未注册云厂商驱动 %q", prov.Kind)
	}
	creds, err := p.store.DecryptProviderCredentials(ctx, prov.ID)
	if err != nil {
		return nil, err
	}
	opened, err := drv.Open(prov.Config, creds)
	if err != nil {
		return nil, err
	}
	p.cache[prov.ID] = opened
	return opened, nil
}

func (c *Controller) providerClusterTag(prov CloudProvider) string {
	if len(prov.Config) > 0 {
		var cfg struct {
			ClusterTag string `json:"cluster_tag"`
		}
		if json.Unmarshal(prov.Config, &cfg) == nil && strings.TrimSpace(cfg.ClusterTag) != "" {
			return strings.TrimSpace(cfg.ClusterTag)
		}
	}
	return c.cfg.ClusterTag
}

type runnerRuntimeInfo struct {
	lastSeen *time.Time
	running  int
}

func (p *reconcilePass) loadRunnerRuntime(ctx context.Context, active []CloudInstance) (map[int64]runnerRuntimeInfo, error) {
	ids := make([]int64, 0, len(active))
	for _, inst := range active {
		if inst.RunnerID != nil {
			ids = append(ids, *inst.RunnerID)
		}
	}
	info := make(map[int64]runnerRuntimeInfo, len(ids))
	if len(ids) == 0 {
		return info, nil
	}
	rows, err := p.conn.Query(ctx, `SELECT id, last_seen_at FROM runners WHERE id=ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var lastSeen *time.Time
		if err := rows.Scan(&id, &lastSeen); err != nil {
			rows.Close()
			return nil, err
		}
		info[id] = runnerRuntimeInfo{lastSeen: lastSeen}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rrows, err := p.conn.Query(ctx, `SELECT a.runner_id, count(*)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
		WHERE j.state='running' AND a.runner_id=ANY($1)
		GROUP BY a.runner_id`, ids)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	for rrows.Next() {
		var id int64
		var n int
		if err := rrows.Scan(&id, &n); err != nil {
			return nil, err
		}
		st := info[id]
		st.running = n
		info[id] = st
	}
	return info, rrows.Err()
}

type reclaimAction uint8

const (
	reclaimNone reclaimAction = iota
	reclaimDrain
	reclaimDelete
)

func (c *Controller) reclaimDecision(inst CloudInstance, tpl CloudTemplate, hasTpl bool, rt map[int64]runnerRuntimeInfo, now time.Time) (reclaimAction, string) {
	running := 0
	var lastSeen *time.Time
	hasRunner := false
	if inst.RunnerID != nil {
		if r, ok := rt[*inst.RunnerID]; ok {
			running = r.running
			lastSeen = r.lastSeen
			hasRunner = true
		}
	}
	switch inst.State {
	case InstanceDraining:
		if running == 0 || inst.TerminationReason == reasonPreempted {
			return reclaimDelete, cmp.Or(inst.TerminationReason, reasonIdle)
		}
	case InstanceDeleting:
		return reclaimDelete, cmp.Or(inst.TerminationReason, reasonIdle)
	case InstanceCreating, InstanceBooting:
		if now.Sub(inst.CreatedAt) > c.cfg.BootTimeout {
			return reclaimDelete, reasonBootTimeout
		}
	case InstanceOnline:
		if running == 0 && inst.TerminationReason == reasonPreempted {
			return reclaimDelete, reasonPreempted
		}
		ref := inst.CreatedAt
		if inst.BootedAt != nil {
			ref = *inst.BootedAt
		}
		maxLifeSec := defaultMaxLifetimeSec
		idleSec := defaultIdleTimeoutSec
		if hasTpl {
			if tpl.MaxLifetimeSeconds > 0 {
				maxLifeSec = tpl.MaxLifetimeSeconds
			}
			if tpl.IdleTimeoutSeconds > 0 {
				idleSec = tpl.IdleTimeoutSeconds
			}
		}
		if now.Sub(ref) > time.Duration(maxLifeSec)*time.Second {
			if running > 0 {
				return reclaimDrain, reasonMaxLifetime
			}
			return reclaimDelete, reasonMaxLifetime
		}
		if running == 0 {
			var offlineLimit time.Duration
			if inst.JobsExecuted == 0 {
				firstIdleSec := defaultFirstIdleSec
				if hasTpl && tpl.FirstIdleTimeoutSeconds > 0 {
					firstIdleSec = tpl.FirstIdleTimeoutSeconds
				}
				offlineLimit = max(time.Duration(firstIdleSec)*time.Second+firstIdleOfflineBuffer, minFirstIdleOfflineGrace)
			} else {
				offlineLimit = max(time.Duration(idleSec)*time.Second, defaultMinOfflineGrace)
			}
			seenRef := ref
			if hasRunner && lastSeen != nil {
				seenRef = *lastSeen
			}
			if now.Sub(seenRef) > offlineLimit {
				return reclaimDelete, reasonIdle
			}
		}
	}
	return reclaimNone, ""
}

func (p *reconcilePass) reclaimInstances(ctx context.Context) error {
	active, err := p.store.ListActiveInstances(ctx)
	if err != nil {
		return err
	}
	unbilled, err := p.store.ListUnbilledTerminalInstances(ctx)
	if err != nil {
		return err
	}
	if len(active) == 0 && len(unbilled) == 0 {
		return nil
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}
	rt, err := p.loadRunnerRuntime(ctx, active)
	if err != nil {
		return err
	}
	now := p.c.now()
	var (
		errs      []error
		notifyHub bool
	)
	for _, inst := range active {
		tpl, hasTpl := cfgMaps.tplByID[inst.TemplateID]
		action, reason := p.c.reclaimDecision(inst, tpl, hasTpl, rt, now)
		if action == reclaimNone {
			continue
		}
		if inst.TerminationReason == reasonPreempted {
			reason = reasonPreempted
		}
		if action == reclaimDrain {
			if derr := p.store.DrainInstanceAndRunner(ctx, inst.ID, reason); derr != nil && !errors.Is(derr, ErrInvalidTransition) && !errors.Is(derr, ErrNotFound) {
				errs = append(errs, derr)
				continue
			}
			p.c.log.Info("云端实例达到最大存活时限，先排空运行中任务", "instance", inst.Name, "reason", reason)
			notifyHub = true
			continue
		}
		changed, derr := p.deleteAndFinalizeInstance(ctx, cfgMaps, inst, reason)
		if changed {
			notifyHub = true
		}
		if derr != nil {
			errs = append(errs, derr)
		}
	}
	for _, inst := range unbilled {
		if berr := p.reportInstanceUsage(ctx, cfgMaps, inst); berr != nil {
			errs = append(errs, berr)
		}
	}
	if notifyHub && p.c.hub != nil {
		p.c.hub.All()
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) deleteAndFinalizeInstance(ctx context.Context, cfgMaps *providerMaps, inst CloudInstance, reason string) (stateChanged bool, err error) {
	if inst.State != InstanceDeleting {
		if err := p.store.MarkInstanceDeleting(ctx, inst.ID, reason); err != nil {
			if errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		stateChanged = true
	}

	if inst.Zone != "" || inst.ProviderRef != "" {
		prov, ok := cfgMaps.provByID[inst.ProviderID]
		if !ok {
			p.c.log.Error("待删除云实例所属云账号不存在", "instance", inst.Name, "provider_id", inst.ProviderID)
			return stateChanged, nil
		}
		cloudProv, err := p.openProvider(ctx, prov)
		if err != nil {
			p.c.log.Warn("打开云账号驱动失败，稍后重试删除实例", "instance", inst.Name, "provider", prov.Name, "err", err)
			_ = p.store.SetInstanceLastError(ctx, inst.ID, err.Error())
			return stateChanged, nil
		}
		delErr := cloudProv.DeleteInstance(ctx, cloud.DeleteSpec{
			Name:        inst.Name,
			Zone:        inst.Zone,
			ProviderRef: inst.ProviderRef,
			ClusterTag:  p.c.providerClusterTag(prov),
		})
		if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
			p.c.log.Warn("删除云端实例失败，将在下轮重试", "instance", inst.Name, "zone", inst.Zone, "err", delErr)
			_ = p.store.SetInstanceLastError(ctx, inst.ID, delErr.Error())
			return stateChanged, nil
		}
	}

	finalInst, err := p.store.FinalizeTerminatedInstance(ctx, inst.ID, reason, p.c.now())
	if err != nil {
		return stateChanged, err
	}
	stateChanged = true
	p.c.log.Info("已回收并销毁云端实例", "instance", finalInst.Name, "reason", finalInst.TerminationReason, "jobs_executed", finalInst.JobsExecuted)
	return stateChanged, p.reportInstanceUsage(ctx, cfgMaps, *finalInst)
}

func (p *reconcilePass) reportInstanceUsage(ctx context.Context, cfgMaps *providerMaps, inst CloudInstance) error {
	provKind, provName := "unknown", "unknown"
	if prov, ok := cfgMaps.provByID[inst.ProviderID]; ok {
		provKind, provName = prov.Kind, prov.Name
	}
	tplName := "unknown"
	if t, ok := cfgMaps.tplByID[inst.TemplateID]; ok {
		tplName = t.Name
	}
	var runtimeSec int64
	if inst.State != InstanceFailed || inst.BootedAt != nil {
		end := p.c.now()
		if inst.TerminatedAt != nil {
			end = *inst.TerminatedAt
		}
		runtimeSec = max(int64(end.Sub(inst.CreatedAt).Seconds()), int64(0))
	}
	_, err := p.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:     inst.ID,
		ProviderKind:   provKind,
		ProviderName:   provName,
		TemplateName:   tplName,
		Failed:         inst.State == InstanceFailed || inst.TerminationReason == reasonBootTimeout,
		Preempted:      inst.TerminationReason == reasonPreempted,
		JobsExecuted:   inst.JobsExecuted,
		RuntimeSeconds: runtimeSec,
	})
	return err
}

func (p *reconcilePass) scaleUp(ctx context.Context) error {
	enabled, err := p.store.GlobalEnabled(ctx)
	if err != nil || !enabled {
		return err
	}
	jobs, err := cistore.QueryJobs(ctx, p.conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
	if err != nil || len(jobs) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil || len(cfgMaps.templates) == 0 {
		return err
	}
	planIn, err := p.buildPlanInput(ctx, cfgMaps, jobs)
	if err != nil {
		return err
	}
	planOut := Plan(planIn)
	if len(planOut.Actions) == 0 {
		return nil
	}
	var errs []error
	for _, act := range planOut.Actions {
		if err := p.executeScaleAction(ctx, cfgMaps, act); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) buildPlanInput(ctx context.Context, cfgMaps *providerMaps, jobs []*cistore.Job) (PlanInput, error) {
	now := p.c.now()
	active, err := p.store.ListActiveInstances(ctx)
	if err != nil {
		return PlanInput{}, err
	}
	provActive := map[int64]int{}
	tplActive := map[int64]int{}
	var inFlight []InstanceSnapshot
	for _, inst := range active {
		provActive[inst.ProviderID]++
		tplActive[inst.TemplateID]++
		if inst.State == InstanceCreating || inst.State == InstanceBooting {
			inFlight = append(inFlight, InstanceSnapshot{
				ID:         inst.ID,
				ProviderID: inst.ProviderID,
				TemplateID: inst.TemplateID,
				State:      inst.State,
			})
		}
	}

	providers := make([]ProviderSnapshot, 0, len(cfgMaps.providers))
	for _, prov := range cfgMaps.providers {
		providers = append(providers, ProviderSnapshot{
			ID:              prov.ID,
			Name:            prov.Name,
			Kind:            prov.Kind,
			Enabled:         prov.Enabled,
			MaxInstances:    prov.MaxInstances,
			ActiveInstances: provActive[prov.ID],
		})
	}
	templates := make([]TemplateSnapshot, 0, len(cfgMaps.templates))
	for _, t := range cfgMaps.templates {
		templates = append(templates, TemplateSnapshot{
			ID:              t.ID,
			ProviderID:      t.ProviderID,
			Name:            t.Name,
			Pool:            t.Pool,
			ScaleMode:       t.ScaleMode,
			Platforms:       t.Platforms,
			Executors:       t.Executors,
			CPU:             t.CPU,
			MemoryBytes:     t.MemoryBytes,
			MaxJobs:         t.MaxJobs,
			Spot:            t.Spot,
			HourlyCostUSD:   t.HourlyCostUSD,
			Priority:        t.Priority,
			MaxInstances:    t.MaxInstances,
			ActiveInstances: tplActive[t.ID],
			QueueGrace:      time.Duration(t.QueueGraceSeconds) * time.Second,
			CooldownUntil:   t.CooldownUntil,
		})
	}

	runners, err := p.loadRunnerSnapshots(ctx, cfgMaps.tplByID, now)
	if err != nil {
		return PlanInput{}, err
	}
	pending, repoRunning, repoMax, matrixRunning, matrixMax, err := p.loadJobQuotaSnapshots(ctx, jobs)
	if err != nil {
		return PlanInput{}, err
	}
	return PlanInput{
		GlobalEnabled:      true,
		GlobalMaxInstances: p.c.cfg.GlobalMaxInstances,
		Now:                now,
		Providers:          providers,
		Templates:          templates,
		InFlightInstances:  inFlight,
		Runners:            runners,
		PendingJobs:        pending,
		RepoRunning:        repoRunning,
		RepoMaxConcurrency: repoMax,
		MatrixRunning:      matrixRunning,
		MatrixMaxParallel:  matrixMax,
	}, nil
}

func (p *reconcilePass) loadRunnerSnapshots(ctx context.Context, tplByID map[int64]CloudTemplate, now time.Time) ([]RunnerSnapshot, error) {
	rows, err := p.conn.Query(ctx, `SELECT r.id, r.name, c.pool, r.drain, c.ephemeral, c.spot, c.platforms, c.executors,
		c.capacity, c.capabilities, r.last_seen_at, ci.template_id, coalesce(ci.state IN ('draining','deleting','terminated','failed'), false)
		FROM runners r
		JOIN ci_runners c ON c.runner_id=r.id
		LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
		WHERE r.state='active' AND c.archived_at IS NULL
		ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	var list []RunnerSnapshot
	byID := map[int64]int{}
	onlineCutoff := now.Add(-store.RunnerOnlineWindow)
	for rows.Next() {
		var (
			snap         RunnerSnapshot
			capRaw       []byte
			capsRaw      []byte
			lastSeen     *time.Time
			tplID        *int64
			ciTerminated bool
		)
		if err := rows.Scan(&snap.ID, &snap.Name, &snap.Pool, &snap.Drain, &snap.Ephemeral, &snap.Spot,
			&snap.Platforms, &snap.Executors, &capRaw, &capsRaw, &lastSeen, &tplID, &ciTerminated); err != nil {
			rows.Close()
			return nil, err
		}
		snap.Used = map[string]store.Resources{}
		snap.Online = lastSeen != nil && lastSeen.After(onlineCutoff)
		snap.Drain = snap.Drain || ciTerminated
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				snap.Cap = &rc
			}
		}
		if snap.Cap == nil && tplID != nil {
			if tpl, ok := tplByID[*tplID]; ok {
				snap.Cap = &store.RunnerCapacity{
					Machine: store.Resources{CPU: tpl.CPU, Memory: tpl.MemoryBytes},
					MaxJobs: max(tpl.MaxJobs, 1),
				}
			}
		}
		if snap.Cap == nil {
			snap.LegacyFree = scheduler.LegacyFree(capsRaw)
		}
		byID[snap.ID] = len(list)
		list = append(list, snap)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return list, nil
	}

	lrows, err := p.conn.Query(ctx, `SELECT a.runner_id, j.executor_kind, count(*),
		count(*) FILTER (WHERE j.executor_kind='host' AND jsonb_array_length(coalesce(j.spec->'secrets','[]'))>0),
		coalesce(sum((j.spec->>'cpu')::float8), 0), coalesce(sum((j.spec->>'memory_bytes')::bigint), 0)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
		WHERE j.state='running' AND a.runner_id IS NOT NULL
		GROUP BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var (
			runnerID int64
			executor string
			n, excl  int
			used     store.Resources
		)
		if err := lrows.Scan(&runnerID, &executor, &n, &excl, &used.CPU, &used.Memory); err != nil {
			return nil, err
		}
		idx, ok := byID[runnerID]
		if !ok {
			continue
		}
		list[idx].Running += n
		list[idx].Exclusive += excl
		if list[idx].Cap != nil {
			list[idx].Used[executor] = list[idx].Used[executor].Add(used)
		}
	}
	return list, lrows.Err()
}

func (p *reconcilePass) loadJobQuotaSnapshots(ctx context.Context, jobs []*cistore.Job) (
	pending []PendingJob,
	repoRunning map[int64]int,
	repoMax map[int64]int,
	matrixRunning map[MatrixKey]int,
	matrixMax map[MatrixKey]int,
	err error,
) {
	runIDs := make([]int64, 0, len(jobs))
	seenRun := make(map[int64]struct{}, len(jobs))
	var parallelRuns []int64
	seenParallel := map[int64]struct{}{}
	for _, j := range jobs {
		if _, ok := seenRun[j.RunID]; !ok {
			seenRun[j.RunID] = struct{}{}
			runIDs = append(runIDs, j.RunID)
		}
		if j.Spec.MaxParallel > 0 {
			if _, ok := seenParallel[j.RunID]; !ok {
				seenParallel[j.RunID] = struct{}{}
				parallelRuns = append(parallelRuns, j.RunID)
			}
		}
	}

	repoOf := make(map[int64]int64, len(runIDs))
	rows, err := p.conn.Query(ctx, `SELECT id, repo_id FROM runs WHERE id=ANY($1)`, runIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	for rows.Next() {
		var runID, repoID int64
		if err := rows.Scan(&runID, &repoID); err != nil {
			rows.Close()
			return nil, nil, nil, nil, nil, err
		}
		repoOf[runID] = repoID
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}

	repoIDs := make([]int64, 0, len(repoOf))
	seenRepo := make(map[int64]struct{}, len(repoOf))
	for _, rid := range repoOf {
		if _, ok := seenRepo[rid]; !ok {
			seenRepo[rid] = struct{}{}
			repoIDs = append(repoIDs, rid)
		}
	}

	repoMax = make(map[int64]int, len(repoIDs))
	mrows, err := p.conn.Query(ctx, `SELECT id, max_concurrency FROM repos WHERE id=ANY($1)`, repoIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	for mrows.Next() {
		var rid int64
		var mc int
		if err := mrows.Scan(&rid, &mc); err != nil {
			mrows.Close()
			return nil, nil, nil, nil, nil, err
		}
		repoMax[rid] = mc
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}

	repoRunning = make(map[int64]int, len(repoIDs))
	rrows, err := p.conn.Query(ctx, `SELECT r.repo_id, count(*) FROM jobs j JOIN runs r ON r.id=j.run_id
		WHERE j.state='running' AND r.repo_id=ANY($1) GROUP BY 1`, repoIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	for rrows.Next() {
		var rid int64
		var n int
		if err := rrows.Scan(&rid, &n); err != nil {
			rrows.Close()
			return nil, nil, nil, nil, nil, err
		}
		repoRunning[rid] = n
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}

	matrixRunning = map[MatrixKey]int{}
	matrixMax = map[MatrixKey]int{}
	if len(parallelRuns) > 0 {
		prows, err := p.conn.Query(ctx, `SELECT run_id, rerun, job_name, count(*) FROM jobs
			WHERE state='running' AND run_id=ANY($1) GROUP BY 1, 2, 3`, parallelRuns)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for prows.Next() {
			var runID int64
			var rerun, n int
			var jobName string
			if err := prows.Scan(&runID, &rerun, &jobName, &n); err != nil {
				prows.Close()
				return nil, nil, nil, nil, nil, err
			}
			matrixRunning[MatrixKey{RunID: runID, Group: matrixGroupKey(rerun, jobName)}] = n
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return nil, nil, nil, nil, nil, err
		}
	}

	pending = make([]PendingJob, 0, len(jobs))
	for _, j := range jobs {
		queuedAt := j.CreatedAt
		if j.QueuedAt != nil {
			queuedAt = *j.QueuedAt
		}
		group := ""
		if j.Spec.MaxParallel > 0 {
			group = matrixGroupKey(j.Rerun, j.JobName)
			matrixMax[MatrixKey{RunID: j.RunID, Group: group}] = j.Spec.MaxParallel
		}
		pending = append(pending, PendingJob{
			ID:          j.ID,
			RepoID:      repoOf[j.RunID],
			RunID:       j.RunID,
			MatrixGroup: group,
			Priority:    j.Priority,
			QueuedAt:    queuedAt,
			Req:         scheduler.RequirementsOf(j),
		})
	}
	return pending, repoRunning, repoMax, matrixRunning, matrixMax, nil
}

func matrixGroupKey(rerun int, jobName string) string {
	return fmt.Sprintf("%d:%s", rerun, jobName)
}

func (p *reconcilePass) executeScaleAction(ctx context.Context, cfgMaps *providerMaps, act ScaleAction) error {
	prov, ok := cfgMaps.provByID[act.ProviderID]
	if !ok {
		return nil
	}
	tpl, ok := cfgMaps.tplByID[act.TemplateID]
	if !ok {
		return nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		until := p.c.recordTemplateFailure(tpl.ID, defaultAuthCooldown)
		p.c.log.Warn("打开云账号驱动失败，模板进入冷却期", "provider", prov.Name, "template", tpl.Name, "cooldown_until", until, "err", err)
		_ = p.store.SetTemplateCooldown(ctx, tpl.ID, &until, err.Error())
		return nil
	}
	platform := ""
	if len(tpl.Platforms) > 0 {
		platform = tpl.Platforms[0]
	}
	clusterTag := p.c.providerClusterTag(prov)
	tokenTTL := p.c.enrollTokenTTL()

	for range act.Count {
		name := generateInstanceName(tpl.Name)
		reqID := newUUIDv4()
		inst, rawToken, _, err := p.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID:     prov.ID,
			TemplateID:     tpl.ID,
			Name:           name,
			Pool:           tpl.Pool,
			RequestID:      reqID,
			Spot:           tpl.Spot,
			HourlyCostUSD:  tpl.HourlyCostUSD,
			TriggerReason:  act.TriggerReason,
			EnrollTokenTTL: tokenTTL,
		})
		if err != nil {
			return err
		}
		res, createErr := cloudProv.CreateInstance(ctx, cloud.CreateSpec{
			Name:                    name,
			ClusterTag:              clusterTag,
			ProviderID:              prov.ID,
			TemplateID:              tpl.ID,
			Platform:                platform,
			Spot:                    tpl.Spot,
			RequestID:               reqID,
			TemplateConfig:          tpl.ProviderConfig,
			ServerURL:               p.c.cfg.PublicURL,
			EnrollToken:             rawToken,
			RunnerName:              name,
			IdleTimeoutSeconds:      tpl.IdleTimeoutSeconds,
			FirstIdleTimeoutSeconds: tpl.FirstIdleTimeoutSeconds,
			MaxLifetimeSeconds:      tpl.MaxLifetimeSeconds,
		})
		if createErr != nil && cloud.IsKind(createErr, cloud.ErrTransient) {
			if adopted, ok := p.findCreatedRemote(ctx, cloudProv, clusterTag, name); ok {
				res = adopted
				createErr = nil
			}
		}
		if createErr == nil {
			if merr := p.store.MarkInstanceBooting(ctx, inst.ID, res.Zone, res.ProviderRef); errors.Is(merr, ErrInvalidTransition) {
				if aerr := p.store.AttachInstanceCloudRef(ctx, inst.ID, res.Zone, res.ProviderRef); aerr != nil {
					return aerr
				}
			} else if merr != nil {
				return merr
			}
			p.c.clearTemplateFailure(tpl.ID)
			if cerr := p.store.SetTemplateCooldown(ctx, tpl.ID, nil, ""); cerr != nil {
				return cerr
			}
			p.c.log.Info("已创建云端弹性实例", "instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", act.TriggerReason)
			continue
		}

		if ferr := p.store.MarkInstanceFailedAt(ctx, inst.ID, reasonCreateFailed, createErr.Error(), p.c.now()); ferr != nil {
			return ferr
		}
		if _, uerr := p.store.RecordMonthlyUsage(ctx, UsageReportInput{
			InstanceID:   inst.ID,
			ProviderKind: prov.Kind,
			ProviderName: prov.Name,
			TemplateName: tpl.Name,
			Failed:       true,
		}); uerr != nil {
			return uerr
		}
		base := p.c.cooldownBaseFor(createErr)
		until := p.c.recordTemplateFailure(tpl.ID, base)
		if cerr := p.store.SetTemplateCooldown(ctx, tpl.ID, &until, createErr.Error()); cerr != nil {
			return cerr
		}
		p.c.log.Warn("创建云端实例失败，模板进入冷却期",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "cooldown_until", until, "err", createErr)
		return nil
	}
	return nil
}

func (c *Controller) cooldownBaseFor(err error) time.Duration {
	switch {
	case cloud.IsKind(err, cloud.ErrStockout), cloud.IsKind(err, cloud.ErrQuota):
		return c.cfg.StockoutCooldown
	case cloud.IsKind(err, cloud.ErrAuth), cloud.IsKind(err, cloud.ErrInvalidConfig):
		return defaultAuthCooldown
	default:
		return defaultTransientCooldown
	}
}

func (p *reconcilePass) findCreatedRemote(ctx context.Context, cloudProv cloud.Provider, clusterTag, name string) (cloud.CreateResult, bool) {
	remotes, err := cloudProv.ListInstances(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		return cloud.CreateResult{}, false
	}
	for _, r := range remotes {
		if r.Name == name {
			return cloud.CreateResult{Zone: r.Zone, ProviderRef: r.ProviderRef}, true
		}
	}
	return cloud.CreateResult{}, false
}

func (p *reconcilePass) reconcileOrphans(ctx context.Context) error {
	providers, err := p.store.ListProviders(ctx)
	if err != nil || len(providers) == 0 {
		return err
	}
	active, err := p.store.ListActiveInstances(ctx)
	if err != nil {
		return err
	}
	activeNames := make(map[string]struct{}, len(active))
	for _, inst := range active {
		activeNames[inst.Name] = struct{}{}
	}
	now := p.c.now()
	for _, prov := range providers {
		cloudProv, err := p.openProvider(ctx, prov)
		if err != nil {
			p.c.log.Warn("孤儿对账跳过无法打开的云账号", "provider", prov.Name, "err", err)
			continue
		}
		clusterTag := p.c.providerClusterTag(prov)
		remotes, err := cloudProv.ListInstances(ctx, cloud.ListFilter{ClusterTag: clusterTag})
		if err != nil {
			p.c.log.Warn("孤儿对账列举远端实例失败", "provider", prov.Name, "err", err)
			continue
		}
		for _, remote := range remotes {
			if _, ok := activeNames[remote.Name]; ok {
				continue
			}
			if remote.CreatedAt.IsZero() || now.Sub(remote.CreatedAt) <= p.c.cfg.OrphanGrace {
				continue
			}
			delErr := cloudProv.DeleteInstance(ctx, cloud.DeleteSpec{
				Name:        remote.Name,
				Zone:        remote.Zone,
				ProviderRef: remote.ProviderRef,
				ClusterTag:  clusterTag,
			})
			if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
				p.c.log.Warn("删除孤儿云实例失败", "provider", prov.Name, "instance", remote.Name, "zone", remote.Zone, "err", delErr)
				continue
			}
			p.c.log.Warn("已清理孤儿云实例", "provider", prov.Name, "instance", remote.Name, "zone", remote.Zone, "created_at", remote.CreatedAt)
		}
	}
	return nil
}

func generateInstanceName(tplName string) string {
	var b strings.Builder
	for i := range len(tplName) {
		ch := tplName[i]
		switch {
		case ch >= 'A' && ch <= 'Z':
			b.WriteByte(ch - 'A' + 'a')
		case (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9'):
			b.WriteByte(ch)
		default:
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	const (
		prefix      = "kiln-"
		suffixBytes = 4
		maxSlugLen  = maxInstanceNameLen - len(prefix) - 1 - suffixBytes*2
	)
	if len(slug) > maxSlugLen {
		slug = strings.TrimRight(slug[:maxSlugLen], "-")
	}
	var raw [suffixBytes]byte
	_, _ = rand.Read(raw[:])
	suffix := hex.EncodeToString(raw[:])
	if slug == "" {
		return prefix + suffix
	}
	return prefix + slug + "-" + suffix
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
