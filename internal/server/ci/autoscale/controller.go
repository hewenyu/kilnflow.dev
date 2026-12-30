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
	"slices"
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
	reasonQueueEmptyIdle     = "queue_empty_idle"
	reasonCreateFailed       = "create_failed"
	diskInUseCooldown        = 15 * time.Second
	cacheDiskNamePrefix      = "kiln-cache-"
	cacheDiskReuseRetrySlack = 3
	zoneStockoutPenalty      = 2
	zonePreemptPenalty       = 3
	historySampleLimit       = 20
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

type cachedProvider struct {
	client   cloud.Provider
	revision int64
}

type reconcilePass struct {
	c     *Controller
	conn  *pgxpool.Conn
	store *Store
	cache map[int64]cachedProvider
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
		cache: map[int64]cachedProvider{},
	}
	return fn(ctx, p)
}

// ReconcileOnce 执行一轮完整的实例回收、缓存盘策略与删盘、按需扩容及周期性孤儿资源对账。
func (c *Controller) ReconcileOnce(ctx context.Context) error {
	return c.withLock(ctx, func(ctx context.Context, p *reconcilePass) error {
		reclaimErr := p.reclaimInstances(ctx)
		policyErr := p.reconcileCacheDiskPolicy(ctx)
		diskErr := p.reclaimDisks(ctx)
		scaleErr := p.scaleUp(ctx)

		var orphanErr error
		if c.orphanDue() {
			orphanErr = p.reconcileOrphans(ctx)
			c.markOrphanDone()
		}
		return errors.Join(reclaimErr, policyErr, diskErr, scaleErr, orphanErr)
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
	if entry, ok := p.cache[prov.ID]; ok && entry.revision == prov.ConfigRevision {
		return entry.client, nil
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
	p.cache[prov.ID] = cachedProvider{client: opened, revision: prov.ConfigRevision}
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
	lastSeen       *time.Time
	lastFinishedAt *time.Time
	running        int
}

type fastIdleDemand struct {
	reqs        []scheduler.Requirements
	runnerSpecs map[int64]*scheduler.NativeRunner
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
	for rrows.Next() {
		var id int64
		var n int
		if err := rrows.Scan(&id, &n); err != nil {
			rrows.Close()
			return nil, err
		}
		st := info[id]
		st.running = n
		info[id] = st
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	frows, err := p.conn.Query(ctx, `SELECT runner_id, max(finished_at)
		FROM attempts
		WHERE runner_id=ANY($1) AND finished_at IS NOT NULL
		GROUP BY runner_id`, ids)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var id int64
		var finishedAt *time.Time
		if err := frows.Scan(&id, &finishedAt); err != nil {
			return nil, err
		}
		st := info[id]
		st.lastFinishedAt = finishedAt
		info[id] = st
	}
	return info, frows.Err()
}

func (p *reconcilePass) loadFastIdleDemand(ctx context.Context, runnerIDs []int64) (*fastIdleDemand, error) {
	jobs, err := cistore.QueryJobs(ctx, p.conn,
		`state IN ('pending','waiting') AND kind='normal' AND EXISTS (SELECT 1 FROM runs r WHERE r.id=jobs.run_id AND r.state='active')`)
	if err != nil {
		return nil, err
	}
	reqs := make([]scheduler.Requirements, 0, len(jobs))
	for _, job := range jobs {
		reqs = append(reqs, scheduler.RequirementsOf(job))
	}
	specs := make(map[int64]*scheduler.NativeRunner, len(runnerIDs))
	if len(reqs) == 0 || len(runnerIDs) == 0 {
		return &fastIdleDemand{reqs: reqs, runnerSpecs: specs}, nil
	}
	rows, err := p.conn.Query(ctx, `SELECT r.id, r.name, c.pool, c.ephemeral, c.spot, c.platforms, c.executors, c.capacity
		FROM runners r
		JOIN ci_runners c ON c.runner_id=r.id
		WHERE r.id=ANY($1)`, runnerIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			nr     scheduler.NativeRunner
			capRaw []byte
		)
		if err := rows.Scan(&nr.ID, &nr.Name, &nr.Pool, &nr.Ephemeral, &nr.Spot, &nr.Platforms, &nr.Executors, &capRaw); err != nil {
			return nil, err
		}
		nr.Online = true
		nr.Used = map[string]store.Resources{}
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				nr.Cap = &rc
			}
		}
		specs[nr.ID] = &nr
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &fastIdleDemand{reqs: reqs, runnerSpecs: specs}, nil
}

func emptyRunnerForInstance(inst CloudInstance, tpl CloudTemplate, runnerSpecs map[int64]*scheduler.NativeRunner) *scheduler.NativeRunner {
	fallback := templateRunner(TemplateSnapshot{
		ID:              tpl.ID,
		ProviderID:      tpl.ProviderID,
		Name:            tpl.Name,
		Pool:            tpl.Pool,
		Platforms:       tpl.Platforms,
		Executors:       tpl.Executors,
		CPU:             tpl.CPU,
		MemoryBytes:     tpl.MemoryBytes,
		MaxJobs:         tpl.MaxJobs,
		NominalCapacity: tpl.NominalCapacity,
		Spot:            tpl.Spot,
	})
	if inst.RunnerID == nil {
		return fallback
	}
	raw, ok := runnerSpecs[*inst.RunnerID]
	if !ok {
		return fallback
	}
	nr := *raw
	nr.Online = true
	nr.Drain = false
	nr.Running = 0
	nr.Exclusive = 0
	nr.Used = map[string]store.Resources{}
	if nr.Pool == "" {
		nr.Pool = fallback.Pool
	}
	if len(nr.Platforms) == 0 {
		nr.Platforms = fallback.Platforms
	}
	if len(nr.Executors) == 0 {
		nr.Executors = fallback.Executors
	}
	if nr.Cap == nil {
		nr.Cap = fallback.Cap
	}
	return &nr
}

func hasMatchingDemand(emptyRunner *scheduler.NativeRunner, reqs []scheduler.Requirements) bool {
	for _, req := range reqs {
		if canAcceptNow(emptyRunner, req) {
			return true
		}
	}
	return false
}

type reclaimAction uint8

const (
	reclaimNone reclaimAction = iota
	reclaimDrain
	reclaimDelete
)

func (c *Controller) reclaimDecision(
	inst CloudInstance,
	tpl CloudTemplate,
	hasTpl bool,
	rt map[int64]runnerRuntimeInfo,
	demand *fastIdleDemand,
	now time.Time,
) (reclaimAction, string) {
	var (
		info      runnerRuntimeInfo
		hasRunner bool
	)
	if inst.RunnerID != nil {
		info, hasRunner = rt[*inst.RunnerID]
	}
	switch inst.State {
	case InstanceDraining:
		if info.running == 0 || inst.TerminationReason == reasonPreempted {
			return reclaimDelete, cmp.Or(inst.TerminationReason, reasonIdle)
		}
	case InstanceDeleting:
		return reclaimDelete, cmp.Or(inst.TerminationReason, reasonIdle)
	case InstanceCreating, InstanceBooting:
		if now.Sub(inst.CreatedAt) > c.cfg.BootTimeout {
			return reclaimDelete, reasonBootTimeout
		}
	case InstanceOnline:
		return c.reclaimOnlineDecision(inst, tpl, hasTpl, info, hasRunner, demand, now)
	}
	return reclaimNone, ""
}

func (c *Controller) reclaimOnlineDecision(
	inst CloudInstance,
	tpl CloudTemplate,
	hasTpl bool,
	info runnerRuntimeInfo,
	hasRunner bool,
	demand *fastIdleDemand,
	now time.Time,
) (reclaimAction, string) {
	if info.running == 0 && inst.TerminationReason == reasonPreempted {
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
		if info.running > 0 {
			return reclaimDrain, reasonMaxLifetime
		}
		return reclaimDelete, reasonMaxLifetime
	}
	if info.running > 0 {
		return reclaimNone, ""
	}
	if now.Sub(onlineSeenRef(ref, info, hasRunner)) > offlineReclaimLimit(inst, tpl, hasTpl, idleSec) {
		return reclaimDelete, reasonIdle
	}
	return fastIdleDecision(inst, tpl, hasTpl, info, hasRunner, demand, now)
}

func onlineSeenRef(bootRef time.Time, info runnerRuntimeInfo, hasRunner bool) time.Time {
	if hasRunner && info.lastSeen != nil {
		return *info.lastSeen
	}
	return bootRef
}

func offlineReclaimLimit(inst CloudInstance, tpl CloudTemplate, hasTpl bool, idleSec int) time.Duration {
	if inst.JobsExecuted > 0 {
		return max(time.Duration(idleSec)*time.Second, defaultMinOfflineGrace)
	}
	firstIdleSec := defaultFirstIdleSec
	if hasTpl && tpl.FirstIdleTimeoutSeconds > 0 {
		firstIdleSec = tpl.FirstIdleTimeoutSeconds
	}
	return max(time.Duration(firstIdleSec)*time.Second+firstIdleOfflineBuffer, minFirstIdleOfflineGrace)
}

func fastIdleDecision(
	inst CloudInstance,
	tpl CloudTemplate,
	hasTpl bool,
	info runnerRuntimeInfo,
	hasRunner bool,
	demand *fastIdleDemand,
	now time.Time,
) (reclaimAction, string) {
	if !hasTpl || tpl.FastIdleTimeoutSeconds <= 0 {
		return reclaimNone, ""
	}
	if demand != nil && hasMatchingDemand(emptyRunnerForInstance(inst, tpl, demand.runnerSpecs), demand.reqs) {
		return reclaimNone, ""
	}
	idleSince := inst.CreatedAt
	if inst.BootedAt != nil && inst.BootedAt.After(idleSince) {
		idleSince = *inst.BootedAt
	}
	if hasRunner && info.lastFinishedAt != nil && info.lastFinishedAt.After(idleSince) {
		idleSince = *info.lastFinishedAt
	}
	if now.Sub(idleSince) >= time.Duration(tpl.FastIdleTimeoutSeconds)*time.Second {
		return reclaimDrain, reasonQueueEmptyIdle
	}
	return reclaimNone, ""
}

func templateArchKey(platforms []string) string {
	if len(platforms) == 0 {
		return ""
	}
	return strings.TrimSpace(platforms[0])
}

type cacheDiskPoolKey struct {
	providerID       int64
	archKey          string
	diskType         string
	sizeGB           int
	legacyTemplateID int64
}

func cacheDiskPoolKeyForDisk(d CloudCacheDisk) cacheDiskPoolKey {
	archKey := strings.TrimSpace(d.ArchKey)
	if archKey == "" {
		return cacheDiskPoolKey{
			providerID:       d.ProviderID,
			diskType:         d.DiskType,
			sizeGB:           d.SizeGB,
			legacyTemplateID: d.TemplateID,
		}
	}
	return cacheDiskPoolKey{
		providerID: d.ProviderID,
		archKey:    archKey,
		diskType:   d.DiskType,
		sizeGB:     d.SizeGB,
	}
}

func (c *Controller) parseTemplateCacheConfig(provKind string, raw json.RawMessage) cloud.TemplateCacheConfig {
	drv, _ := c.registry.Get(cloud.Kind(provKind))
	return cloud.ParseTemplateCacheConfig(drv, raw)
}

func (c *Controller) cacheDiskMatchesTemplate(disk CloudCacheDisk, tpl CloudTemplate, hasTpl bool, provKind string) bool {
	if !hasTpl || !tpl.CacheDiskEnabled || disk.ProviderID != tpl.ProviderID || disk.SizeGB != tpl.CacheDiskSizeGB {
		return false
	}
	cfg := c.parseTemplateCacheConfig(provKind, tpl.ProviderConfig)
	if disk.DiskType != cfg.DiskType {
		return false
	}
	return slices.Contains(cfg.Zones, disk.Zone)
}

func (c *Controller) cacheDiskMatchesPool(disk CloudCacheDisk, cfgMaps *providerMaps) bool {
	archKey := strings.TrimSpace(disk.ArchKey)
	if archKey == "" {
		tpl, hasTpl := cfgMaps.tplByID[disk.TemplateID]
		provKind := ""
		if hasTpl {
			if prov, ok := cfgMaps.provByID[tpl.ProviderID]; ok {
				provKind = prov.Kind
			}
		}
		return c.cacheDiskMatchesTemplate(disk, tpl, hasTpl, provKind)
	}
	prov, ok := cfgMaps.provByID[disk.ProviderID]
	if !ok {
		return false
	}
	for _, tpl := range cfgMaps.templates {
		if tpl.ProviderID != disk.ProviderID || !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != disk.SizeGB {
			continue
		}
		if templateArchKey(tpl.Platforms) != archKey {
			continue
		}
		cfg := c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		if disk.DiskType == cfg.DiskType && slices.Contains(cfg.Zones, disk.Zone) {
			return true
		}
	}
	return false
}

func (c *Controller) cacheDiskPoolCap(key cacheDiskPoolKey, cfgMaps *providerMaps) int {
	prov, ok := cfgMaps.provByID[key.providerID]
	if !ok {
		return 0
	}
	provCap := max(prov.MaxInstances, 0)
	if key.legacyTemplateID > 0 {
		tpl, hasTpl := cfgMaps.tplByID[key.legacyTemplateID]
		if !hasTpl || tpl.ProviderID != key.providerID || !tpl.CacheDiskEnabled {
			return 0
		}
		return min(max(tpl.MaxInstances, 0), provCap)
	}
	total := 0
	for _, tpl := range cfgMaps.templates {
		if tpl.ProviderID != key.providerID || !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != key.sizeGB {
			continue
		}
		if templateArchKey(tpl.Platforms) != key.archKey {
			continue
		}
		cfg := c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
		if cfg.DiskType != key.diskType {
			continue
		}
		total += max(tpl.MaxInstances, 0)
	}
	return min(total, provCap)
}

func zoneFailureScore(h ZoneHealth, cutoff time.Time) int {
	score := 0
	if h.StockoutCount > 0 && h.LastStockoutAt != nil && !h.LastStockoutAt.Before(cutoff) {
		score += h.StockoutCount * zoneStockoutPenalty
	}
	if h.PreemptCount > 0 && h.LastPreemptAt != nil && !h.LastPreemptAt.Before(cutoff) {
		score += h.PreemptCount * zonePreemptPenalty
	}
	return score
}

func sortZonesByHealth(zones []string, health []ZoneHealth, now time.Time) []string {
	if len(zones) <= 1 || len(health) == 0 {
		return slices.Clone(zones)
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-zoneHealthWindow)
	scores := make(map[string]int, len(health))
	for _, h := range health {
		scores[h.Zone] = zoneFailureScore(h, cutoff)
	}
	sorted := slices.Clone(zones)
	slices.SortStableFunc(sorted, func(a, b string) int {
		return cmp.Compare(scores[a], scores[b])
	})
	return sorted
}

func orphanCreatingDisks(disks []CloudCacheDisk, active []CloudInstance) []CloudCacheDisk {
	activeIDs := make(map[int64]struct{}, len(active))
	for _, inst := range active {
		activeIDs[inst.ID] = struct{}{}
	}
	var orphans []CloudCacheDisk
	for _, d := range disks {
		if d.State != CacheDiskCreating || d.AttachedInstanceID == nil {
			continue
		}
		if _, ok := activeIDs[*d.AttachedInstanceID]; !ok {
			orphans = append(orphans, d)
		}
	}
	return orphans
}

func (p *reconcilePass) confirmPendingCacheDisks(ctx context.Context, cfgMaps *providerMaps, active []CloudInstance, nonTerminalDisks []CloudCacheDisk) error {
	activeByID := make(map[int64]CloudInstance, len(active))
	for _, inst := range active {
		activeByID[inst.ID] = inst
	}
	remoteCache := map[int64][]cloud.RemoteDisk{}
	failedProviders := map[int64]bool{}
	var errs []error

	for _, d := range nonTerminalDisks {
		if d.State != CacheDiskCreating || d.AttachedInstanceID == nil {
			continue
		}
		inst, ok := activeByID[*d.AttachedInstanceID]
		if !ok {
			continue
		}
		switch inst.State {
		case InstanceBooting, InstanceOnline, InstanceDraining:
		case InstanceDeleting:
			if inst.RunnerID == nil {
				continue
			}
		default:
			continue
		}
		if failedProviders[d.ProviderID] {
			continue
		}
		prov, ok := cfgMaps.provByID[d.ProviderID]
		if !ok {
			continue
		}
		remotes, cached := remoteCache[prov.ID]
		if !cached {
			cloudProv, err := p.openProvider(ctx, prov)
			if err != nil {
				failedProviders[prov.ID] = true
				p.c.log.Warn("补确认创建中缓存盘时打开云账号驱动失败，留待下轮重试", "disk", d.Name, "provider", prov.Name, "err", err)
				continue
			}
			diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
			if !ok {
				failedProviders[prov.ID] = true
				continue
			}
			listed, lerr := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: p.c.providerClusterTag(prov)})
			if lerr != nil {
				failedProviders[prov.ID] = true
				p.c.log.Warn("补确认创建中缓存盘时列举远端磁盘失败，留待下轮重试", "disk", d.Name, "provider", prov.Name, "err", lerr)
				continue
			}
			remoteCache[prov.ID] = listed
			remotes = listed
		}
		found := false
		for _, r := range remotes {
			if r.Name != d.Name {
				continue
			}
			found = true
			if r.Zone == "" || r.ProviderRef == "" {
				p.c.log.Warn("远端缓存盘缺少可用区或引用，暂保留 creating 状态", "disk", d.Name, "provider", prov.Name)
				break
			}
			if cerr := p.store.ConfirmCacheDiskAttached(ctx, d.ID, r.Zone, r.ProviderRef); cerr != nil && !errors.Is(cerr, ErrInvalidTransition) && !errors.Is(cerr, ErrNotFound) {
				errs = append(errs, cerr)
				break
			}
			p.c.log.Info("已补确认创建中缓存数据盘云端挂载", "disk", d.Name, "instance", inst.Name, "zone", r.Zone)
			break
		}
		if !found {
			p.c.log.Warn("补确认时未在云端发现创建中缓存盘，暂保留 creating 状态", "disk", d.Name, "instance", inst.Name, "provider", prov.Name)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) loadFastIdleDemandIfNeeded(
	ctx context.Context,
	active []CloudInstance,
	cfgMaps *providerMaps,
	rt map[int64]runnerRuntimeInfo,
) (*fastIdleDemand, error) {
	var (
		needFastIdleDemand bool
		fastIdleRunnerIDs  []int64
	)
	for _, inst := range active {
		if inst.State != InstanceOnline {
			continue
		}
		running := 0
		if inst.RunnerID != nil {
			running = rt[*inst.RunnerID].running
		}
		tpl, hasTpl := cfgMaps.tplByID[inst.TemplateID]
		if running == 0 && hasTpl && tpl.FastIdleTimeoutSeconds > 0 {
			needFastIdleDemand = true
			if inst.RunnerID != nil {
				fastIdleRunnerIDs = append(fastIdleRunnerIDs, *inst.RunnerID)
			}
		}
	}
	if !needFastIdleDemand {
		return nil, nil
	}
	return p.loadFastIdleDemand(ctx, fastIdleRunnerIDs)
}

func (p *reconcilePass) drainReclaimInstance(ctx context.Context, inst CloudInstance, reason string) (bool, error) {
	if err := p.store.DrainInstanceAndRunner(ctx, inst.ID, reason); err != nil {
		if errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	if reason == reasonQueueEmptyIdle {
		p.c.log.Info("云端实例空队列闲置超时，触发主动排空回收", "instance", inst.Name, "reason", reason)
	} else {
		p.c.log.Info("云端实例达到最大存活时限，先排空运行中任务", "instance", inst.Name, "reason", reason)
	}
	return true, nil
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
	unbilledDisks, err := p.store.ListUnbilledTerminalCacheDisks(ctx)
	if err != nil {
		return err
	}
	nonTerminalDisks, err := p.store.ListNonTerminalCacheDisks(ctx)
	if err != nil {
		return err
	}
	orphanCreating := orphanCreatingDisks(nonTerminalDisks, active)
	if len(active) == 0 && len(unbilled) == 0 && len(unbilledDisks) == 0 && len(orphanCreating) == 0 {
		return nil
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}
	var (
		errs      []error
		notifyHub bool
	)
	if len(active) > 0 && len(nonTerminalDisks) > 0 {
		if cerr := p.confirmPendingCacheDisks(ctx, cfgMaps, active, nonTerminalDisks); cerr != nil {
			errs = append(errs, cerr)
		}
	}
	var (
		rt     map[int64]runnerRuntimeInfo
		demand *fastIdleDemand
	)
	if len(active) > 0 {
		rt, err = p.loadRunnerRuntime(ctx, active)
		if err != nil {
			return err
		}
		demand, err = p.loadFastIdleDemandIfNeeded(ctx, active, cfgMaps, rt)
		if err != nil {
			return err
		}
	}
	now := p.c.now()
	for _, inst := range active {
		tpl, hasTpl := cfgMaps.tplByID[inst.TemplateID]
		action, reason := p.c.reclaimDecision(inst, tpl, hasTpl, rt, demand, now)
		if action == reclaimNone {
			continue
		}
		if inst.TerminationReason == reasonPreempted {
			reason = reasonPreempted
		}
		if action == reclaimDrain {
			drained, derr := p.drainReclaimInstance(ctx, inst, reason)
			if derr != nil {
				errs = append(errs, derr)
				continue
			}
			notifyHub = notifyHub || drained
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
	for i := range orphanCreating {
		if _, rerr := p.resolveCreatingDiskOnTermination(ctx, cfgMaps, &orphanCreating[i], "所属实例已终结，清理孤立创建中缓存盘"); rerr != nil {
			errs = append(errs, rerr)
		}
	}
	errs = append(errs, p.reportUnbilledResources(ctx, cfgMaps, unbilled, unbilledDisks)...)
	if notifyHub && p.c.hub != nil {
		p.c.hub.All()
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) reportUnbilledResources(ctx context.Context, cfgMaps *providerMaps, unbilled []CloudInstance, unbilledDisks []CloudCacheDisk) []error {
	var errs []error
	for _, inst := range unbilled {
		if berr := p.reportInstanceUsage(ctx, cfgMaps, inst); berr != nil {
			errs = append(errs, berr)
		}
	}
	for _, disk := range unbilledDisks {
		if berr := p.reportCacheDiskUsage(ctx, cfgMaps, disk); berr != nil {
			errs = append(errs, berr)
		}
	}
	return errs
}

func (p *reconcilePass) deleteRemoteInstance(ctx context.Context, cfgMaps *providerMaps, inst *CloudInstance) (okToFinalize bool) {
	prov, ok := cfgMaps.provByID[inst.ProviderID]
	if !ok {
		p.c.log.Error("待删除云实例所属云账号不存在", "instance", inst.Name, "provider_id", inst.ProviderID)
		return false
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		p.c.log.Warn("打开云账号驱动失败，稍后重试删除实例", "instance", inst.Name, "provider", prov.Name, "err", err)
		_ = p.store.SetInstanceLastError(ctx, inst.ID, err.Error())
		return false
	}
	clusterTag := p.c.providerClusterTag(prov)
	if inst.Zone == "" {
		remote, found, lerr := p.lookupCreatedRemote(ctx, cloudProv, clusterTag, inst.Name)
		if lerr != nil {
			p.c.log.Warn("反查无可用区记录的云端实例失败，将在下轮重试", "instance", inst.Name, "provider", prov.Name, "err", lerr)
			_ = p.store.SetInstanceLastError(ctx, inst.ID, lerr.Error())
			return false
		}
		if found {
			inst.Zone = remote.Zone
			inst.ProviderRef = cmp.Or(inst.ProviderRef, remote.ProviderRef)
			_ = p.store.AttachInstanceCloudRef(ctx, inst.ID, inst.Zone, inst.ProviderRef)
		}
	}
	if inst.Zone == "" && inst.ProviderRef == "" {
		return true
	}
	delErr := cloudProv.DeleteInstance(ctx, cloud.DeleteSpec{
		Name:        inst.Name,
		Zone:        inst.Zone,
		ProviderRef: inst.ProviderRef,
		ClusterTag:  clusterTag,
	})
	if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
		p.c.log.Warn("删除云端实例失败，将在下轮重试", "instance", inst.Name, "zone", inst.Zone, "err", delErr)
		_ = p.store.SetInstanceLastError(ctx, inst.ID, delErr.Error())
		return false
	}
	return true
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

	if !p.deleteRemoteInstance(ctx, cfgMaps, &inst) {
		return stateChanged, nil
	}

	ready, diskCompatible, err := p.prepareAttachedDiskForFinalize(ctx, cfgMaps, inst.ID)
	if err != nil {
		return stateChanged, err
	}
	if !ready {
		return stateChanged, nil
	}

	finalInst, err := p.store.FinalizeTerminatedInstanceWithDiskPolicy(ctx, inst.ID, reason, p.c.now(), diskCompatible)
	if err != nil {
		return stateChanged, err
	}
	stateChanged = true
	if finalInst.TerminationReason == reasonPreempted && finalInst.Zone != "" {
		if zerr := p.store.RecordZonePreempt(ctx, finalInst.ProviderID, finalInst.TemplateID, finalInst.Zone, p.c.now()); zerr != nil {
			p.c.log.Warn("记录可用区抢占健康度失败", "provider_id", finalInst.ProviderID, "template_id", finalInst.TemplateID, "zone", finalInst.Zone, "err", zerr)
		}
	}
	p.c.log.Info("已回收并销毁云端实例", "instance", finalInst.Name, "reason", finalInst.TerminationReason, "jobs_executed", finalInst.JobsExecuted)
	return stateChanged, p.reportInstanceUsage(ctx, cfgMaps, *finalInst)
}

func (p *reconcilePass) prepareAttachedDiskForFinalize(ctx context.Context, cfgMaps *providerMaps, instID int64) (ready, compatible bool, err error) {
	attachedDisk, err := p.store.GetCacheDiskByInstance(ctx, instID)
	if errors.Is(err, ErrNotFound) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if attachedDisk.State == CacheDiskCreating {
		resolved, rerr := p.resolveCreatingDiskOnTermination(ctx, cfgMaps, attachedDisk, "实例终止时缓存盘未完成挂载确认")
		return resolved, false, rerr
	}
	return true, p.c.cacheDiskMatchesPool(*attachedDisk, cfgMaps), nil
}

func (p *reconcilePass) resolveCreatingDiskOnTermination(ctx context.Context, cfgMaps *providerMaps, disk *CloudCacheDisk, reason string) (bool, error) {
	prov, ok := cfgMaps.provByID[disk.ProviderID]
	if !ok {
		p.c.log.Error("创建中孤立缓存盘所属云账号不存在", "disk", disk.Name, "provider_id", disk.ProviderID)
		return false, nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		p.c.log.Warn("打开云账号驱动失败，稍后重试核实创建中缓存盘", "disk", disk.Name, "provider", prov.Name, "err", err)
		return false, nil
	}
	diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
	if !ok {
		if ferr := p.store.MarkCacheDiskFailed(ctx, disk.ID, reason, p.c.now()); ferr != nil && !errors.Is(ferr, ErrInvalidTransition) && !errors.Is(ferr, ErrNotFound) {
			return false, ferr
		}
		return true, nil
	}
	remote, found, lerr := p.lookupRemoteDisk(ctx, diskProv, p.c.providerClusterTag(prov), disk.Name)
	if lerr != nil {
		p.c.log.Warn("反查创建中孤立缓存盘失败，将在下轮重试", "disk", disk.Name, "provider", prov.Name, "err", lerr)
		return false, nil
	}
	if found {
		if derr := p.store.DetachCacheDiskForDeleting(ctx, disk.ID, remote.Zone, remote.ProviderRef, reason); derr != nil && !errors.Is(derr, ErrInvalidTransition) && !errors.Is(derr, ErrNotFound) {
			return false, derr
		}
		p.c.log.Warn("发现创建中孤立缓存盘已存在于云端，已转入待销毁", "disk", disk.Name, "provider", prov.Name, "zone", remote.Zone)
		return true, nil
	}
	if ferr := p.store.MarkCacheDiskFailed(ctx, disk.ID, reason, p.c.now()); ferr != nil && !errors.Is(ferr, ErrInvalidTransition) && !errors.Is(ferr, ErrNotFound) {
		return false, ferr
	}
	return true, nil
}

func (p *reconcilePass) reconcileCacheDiskPolicy(ctx context.Context) error {
	disks, err := p.store.ListNonTerminalCacheDisks(ctx)
	if err != nil || len(disks) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}

	var errs []error
	poolCount := map[cacheDiskPoolKey]int{}
	poolIdle := map[cacheDiskPoolKey][]CloudCacheDisk{}

	for _, d := range disks {
		key := cacheDiskPoolKeyForDisk(d)
		switch d.State {
		case CacheDiskCreating, CacheDiskAttached:
			poolCount[key]++
		case CacheDiskIdle:
			if !p.c.cacheDiskMatchesPool(d, cfgMaps) {
				if merr := p.store.MarkCacheDiskDeleting(ctx, d.ID, "缓存盘池配置不匹配，标记销毁"); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
					errs = append(errs, merr)
				}
				continue
			}
			poolCount[key]++
			poolIdle[key] = append(poolIdle[key], d)
		}
	}

	for key, idleDisks := range poolIdle {
		capLimit := p.c.cacheDiskPoolCap(key, cfgMaps)
		excess := poolCount[key] - capLimit
		if excess <= 0 {
			continue
		}
		slices.SortFunc(idleDisks, func(a, b CloudCacheDisk) int {
			if !a.LastUsedAt.Equal(b.LastUsedAt) {
				if a.LastUsedAt.Before(b.LastUsedAt) {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.ID, b.ID)
		})
		for i := range min(excess, len(idleDisks)) {
			d := idleDisks[i]
			if merr := p.store.MarkCacheDiskDeleting(ctx, d.ID, "超出缓存盘池数量上限，按最近使用时间淘汰"); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
				errs = append(errs, merr)
				continue
			}
			p.c.log.Info("缓存数据盘超出共享池上限，标记销毁",
				"disk", d.Name, "provider_id", key.providerID, "arch_key", key.archKey,
				"disk_type", key.diskType, "size_gb", key.sizeGB, "pool_cap", capLimit,
				"zone", d.Zone, "last_used_at", d.LastUsedAt)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) setCacheDiskLastError(ctx context.Context, diskID int64, lastErr string) {
	if _, err := p.conn.Exec(ctx, `UPDATE cloud_cache_disks SET last_error=$2 WHERE id=$1 AND state='deleting'`, diskID, lastErr); err != nil {
		p.c.log.Warn("记录缓存数据盘最近错误失败", "disk_id", diskID, "err", err)
	}
}

func (p *reconcilePass) attachDeletingDiskCloudRef(ctx context.Context, diskID int64, zone, providerRef string) {
	if _, err := p.conn.Exec(ctx, `UPDATE cloud_cache_disks
		SET zone=coalesce(nullif(zone, ''), $2),
			provider_ref=coalesce(nullif(provider_ref, ''), $3)
		WHERE id=$1 AND state='deleting'`, diskID, zone, providerRef); err != nil {
		p.c.log.Warn("补写待删除缓存数据盘云端引用失败", "disk_id", diskID, "err", err)
	}
}

func (p *reconcilePass) reclaimDisks(ctx context.Context) error {
	disks, err := p.store.ListDeletingCacheDisks(ctx)
	if err != nil || len(disks) == 0 {
		return err
	}
	cfgMaps, err := p.loadConfigMaps(ctx)
	if err != nil {
		return err
	}

	var (
		errs        []error
		remoteCache = map[int64][]cloud.RemoteDisk{}
	)
	for _, d := range disks {
		if rerr := p.reclaimSingleDisk(ctx, cfgMaps, d, remoteCache); rerr != nil {
			errs = append(errs, rerr)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) reclaimSingleDisk(ctx context.Context, cfgMaps *providerMaps, d CloudCacheDisk, remoteCache map[int64][]cloud.RemoteDisk) error {
	prov, ok := cfgMaps.provByID[d.ProviderID]
	if !ok {
		p.c.log.Error("待删除缓存数据盘所属云账号不存在", "disk", d.Name, "provider_id", d.ProviderID)
		return nil
	}
	cloudProv, err := p.openProvider(ctx, prov)
	if err != nil {
		p.c.log.Warn("打开云账号驱动失败，稍后重试删除缓存数据盘", "disk", d.Name, "provider", prov.Name, "err", err)
		p.setCacheDiskLastError(ctx, d.ID, err.Error())
		return nil
	}
	diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
	if !ok {
		p.c.log.Warn("云账号驱动不支持缓存数据盘接口，跳过删除", "disk", d.Name, "provider", prov.Name)
		return nil
	}
	clusterTag := p.c.providerClusterTag(prov)
	zone, ref, proceed, err := p.resolveDeletingDiskRef(ctx, cfgMaps, prov, diskProv, clusterTag, d, remoteCache)
	if err != nil || !proceed {
		return err
	}

	delErr := diskProv.DeleteDisk(ctx, cloud.DeleteDiskSpec{
		Name:        d.Name,
		Zone:        zone,
		ProviderRef: ref,
		ClusterTag:  clusterTag,
	})
	if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
		p.c.log.Warn("删除云端缓存数据盘失败，将在下轮重试", "disk", d.Name, "zone", zone, "err", delErr)
		p.setCacheDiskLastError(ctx, d.ID, delErr.Error())
		return nil
	}
	if merr := p.store.MarkCacheDiskDeleted(ctx, d.ID, "", p.c.now()); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
		return merr
	}
	p.c.log.Info("已删除云端缓存数据盘", "disk", d.Name, "provider", prov.Name, "zone", zone)
	return p.reportCacheDiskUsage(ctx, cfgMaps, d)
}

func (p *reconcilePass) resolveDeletingDiskRef(
	ctx context.Context,
	cfgMaps *providerMaps,
	prov CloudProvider,
	diskProv cloud.CacheDiskProvider,
	clusterTag string,
	d CloudCacheDisk,
	remoteCache map[int64][]cloud.RemoteDisk,
) (zone, ref string, proceed bool, err error) {
	zone, ref = d.Zone, d.ProviderRef
	if zone != "" && ref != "" {
		return zone, ref, true, nil
	}
	remotes, cached := remoteCache[prov.ID]
	if !cached {
		listed, lerr := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: clusterTag})
		if lerr != nil {
			p.c.log.Warn("反查待删除缓存数据盘失败，将在下轮重试", "disk", d.Name, "provider", prov.Name, "err", lerr)
			p.setCacheDiskLastError(ctx, d.ID, lerr.Error())
			return "", "", false, nil
		}
		remoteCache[prov.ID] = listed
		remotes = listed
	}
	for _, r := range remotes {
		if r.Name == d.Name {
			zone = cmp.Or(zone, r.Zone)
			ref = cmp.Or(ref, r.ProviderRef)
			p.attachDeletingDiskCloudRef(ctx, d.ID, zone, ref)
			return zone, ref, true, nil
		}
	}
	reason := ""
	if d.LastError == "" {
		reason = "云端不存在待删除缓存数据盘"
	}
	if merr := p.store.MarkCacheDiskDeleted(ctx, d.ID, reason, p.c.now()); merr != nil && !errors.Is(merr, ErrInvalidTransition) && !errors.Is(merr, ErrNotFound) {
		return "", "", false, merr
	}
	p.c.log.Info("云端未发现待删除缓存数据盘，已标记为已删除", "disk", d.Name, "provider", prov.Name)
	return "", "", false, p.reportCacheDiskUsage(ctx, cfgMaps, d)
}

func (p *reconcilePass) reportCacheDiskUsage(ctx context.Context, cfgMaps *providerMaps, disk CloudCacheDisk) error {
	provKind, provName := "unknown", "unknown"
	if prov, ok := cfgMaps.provByID[disk.ProviderID]; ok {
		provKind, provName = prov.Kind, prov.Name
	}
	tplName := "unknown"
	spot := false
	if t, ok := cfgMaps.tplByID[disk.TemplateID]; ok {
		tplName = t.Name
		spot = t.Spot
	}
	_, err := p.store.RecordCacheDiskMonthlyUsage(ctx, CacheDiskUsageReportInput{
		DiskID:       disk.ID,
		ProviderKind: provKind,
		ProviderName: provName,
		TemplateName: tplName,
		Spot:         spot,
	})
	return err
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
	var execSec int64
	if inst.RunnerID != nil {
		if err := p.conn.QueryRow(ctx, `SELECT coalesce(sum(greatest(extract(epoch FROM (coalesce(finished_at, now()) - started_at)), 0)), 0)::bigint
			FROM attempts WHERE runner_id=$1`, *inst.RunnerID).Scan(&execSec); err != nil {
			return err
		}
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
		ExecSeconds:    execSec,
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
	if len(planOut.Actions) > 0 || planOut.UncoveredJobs > 0 || planOut.SerialReuseCount > 0 {
		p.c.log.Info("弹性扩容规划完成",
			"policy", planIn.Policy,
			"pending_jobs", len(planIn.PendingJobs),
			"actions", len(planOut.Actions),
			"parallel_launches", planOut.ParallelLaunchCount,
			"serial_reuses", planOut.SerialReuseCount,
			"uncovered_jobs", planOut.UncoveredJobs,
			"incremental_cost_usd", planOut.TotalIncrementalCostUSD,
			"saved_seconds", planOut.TotalSavedSeconds,
			"estimated_makespan_sec", planOut.EstimatedMakespanSeconds,
		)
	}
	if len(planOut.Actions) == 0 {
		return nil
	}
	jobRepoByID := make(map[int64]int64, len(planIn.PendingJobs))
	for _, pj := range planIn.PendingJobs {
		jobRepoByID[pj.ID] = pj.RepoID
	}
	var errs []error
	for _, act := range planOut.Actions {
		p.c.log.Info("执行弹性扩容计划",
			"provider_id", act.ProviderID,
			"template_id", act.TemplateID,
			"count", act.Count,
			"trigger_reason", act.TriggerReason,
			"decision_kind", act.DecisionKind,
			"decision_reason", act.DecisionReason,
			"incremental_cost_usd", act.IncrementalCostUSD,
			"saved_seconds", act.SavedSeconds,
			"job_ids", act.JobIDs,
		)
		if err := p.executeScaleAction(ctx, cfgMaps, act, jobRepoByID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) buildPlanInput(ctx context.Context, cfgMaps *providerMaps, jobs []*cistore.Job) (PlanInput, error) {
	now := p.c.now()
	policy, err := p.store.ScalePolicy(ctx)
	if err != nil {
		return PlanInput{}, err
	}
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
				ID:          inst.ID,
				ProviderID:  inst.ProviderID,
				TemplateID:  inst.TemplateID,
				State:       inst.State,
				CreatedAt:   inst.CreatedAt,
				HasWarmDisk: inst.CacheDiskID != nil,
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
	tplIDs := make([]int64, 0, len(cfgMaps.templates))
	for _, t := range cfgMaps.templates {
		tplIDs = append(tplIDs, t.ID)
	}
	bootMedians, err := queryTemplateBootMedians(ctx, p.conn, tplIDs)
	if err != nil {
		return PlanInput{}, err
	}
	zoneHealth, err := p.store.ListZoneHealthByTemplates(ctx, tplIDs)
	if err != nil {
		return PlanInput{}, err
	}
	idleDisks, err := p.store.ListIdleCacheDisks(ctx, now)
	if err != nil {
		return PlanInput{}, err
	}
	warmDisks := toWarmCacheDiskSnapshots(idleDisks)

	templates := make([]TemplateSnapshot, 0, len(cfgMaps.templates))
	tplSpecs := make([]string, 0, len(cfgMaps.templates))
	seenSpec := make(map[string]struct{}, len(cfgMaps.templates))
	for _, t := range cfgMaps.templates {
		estBoot := bootMedians[t.ID]
		if estBoot <= 0 {
			estBoot = defaultEstimatedBoot
		}
		provKind := ""
		if prov, ok := cfgMaps.provByID[t.ProviderID]; ok {
			provKind = prov.Kind
		}
		cacheCfg := p.c.parseTemplateCacheConfig(provKind, t.ProviderConfig)
		machineSpec := parseTemplateMachineSpec(t.ProviderConfig, t.Name)
		if machineSpec != "" {
			if _, ok := seenSpec[machineSpec]; !ok {
				seenSpec[machineSpec] = struct{}{}
				tplSpecs = append(tplSpecs, machineSpec)
			}
		}
		templates = append(templates, TemplateSnapshot{
			ID:                        t.ID,
			ProviderID:                t.ProviderID,
			Name:                      t.Name,
			Pool:                      t.Pool,
			ScaleMode:                 t.ScaleMode,
			Platforms:                 t.Platforms,
			Executors:                 t.Executors,
			CPU:                       t.CPU,
			MemoryBytes:               t.MemoryBytes,
			MaxJobs:                   t.MaxJobs,
			NominalCapacity:           t.NominalCapacity,
			Spot:                      t.Spot,
			HourlyCostUSD:             t.HourlyCostUSD,
			OSLicensePerVCPUHourlyUSD: t.OSLicensePerVCPUHourlyUSD,
			DiskGBMonthlyUSD:          t.DiskGBMonthlyUSD,
			EphemeralIPHourlyUSD:      t.EphemeralIPHourlyUSD,
			BootDiskSizeGB:            parseTemplateBootDiskSizeGB(t.ProviderConfig),
			MinBillingSeconds:         t.MinBillingSeconds,
			Priority:                  t.Priority,
			MaxInstances:              t.MaxInstances,
			ActiveInstances:           tplActive[t.ID],
			QueueGrace:                time.Duration(t.QueueGraceSeconds) * time.Second,
			EstimatedBoot:             estBoot,
			CooldownUntil:             t.CooldownUntil,
			MachineSpec:               machineSpec,
			CacheDiskEnabled:          t.CacheDiskEnabled,
			CacheDiskSizeGB:           t.CacheDiskSizeGB,
			CacheDiskType:             cacheCfg.DiskType,
			ArchKey:                   templateArchKey(t.Platforms),
			Zones:                     cacheCfg.Zones,
			FastIdleTimeout:           time.Duration(max(t.FastIdleTimeoutSeconds, 0)) * time.Second,
		})
	}
	spotRates := computeTemplateSpotPreemptRates(templates, zoneHealth, now)
	for i := range templates {
		templates[i].SpotPreemptRate = spotRates[templates[i].ID]
	}

	runners, err := p.loadRunnerSnapshots(ctx, cfgMaps.tplByID, now)
	if err != nil {
		return PlanInput{}, err
	}
	pending, pendingKeys, repoRunning, repoMax, matrixRunning, matrixMax, err := p.loadJobQuotaSnapshots(ctx, jobs)
	if err != nil {
		return PlanInput{}, err
	}
	runningRefs, err := loadRunningJobRefs(ctx, p.conn)
	if err != nil {
		return PlanInput{}, err
	}
	allKeys := collectDurationKeys(pendingKeys, runningRefs)
	durEst, err := queryJobDurationProfiles(ctx, p.conn, allKeys)
	if err != nil {
		return PlanInput{}, err
	}
	for i := range pending {
		if k, ok := pendingKeys[pending[i].ID]; ok {
			pending[i].EstimatedDurationBySpec = durEst.specMapForJob(k, tplSpecs)
			if d := durEst.byJob[k]; d > 0 {
				pending[i].EstimatedDuration = d
			}
			if d := durEst.byRepoPlatform[repoPlatformKey{repoID: k.repoID, platform: k.platform}]; d > 0 {
				pending[i].RepoPlatformDuration = d
			}
		}
	}
	runningJobs := make([]RunningJobEstimate, 0, len(runningRefs))
	for _, r := range runningRefs {
		runningJobs = append(runningJobs, RunningJobEstimate{
			RunnerID:       r.runnerID,
			RunID:          r.runID,
			Elapsed:        max(now.Sub(r.startedAt), 0),
			EstimatedTotal: durEst.forJob(r.key, r.machineSpec),
		})
	}

	return PlanInput{
		GlobalEnabled:      true,
		GlobalMaxInstances: p.c.cfg.GlobalMaxInstances,
		Now:                now,
		Policy:             policy,
		Providers:          providers,
		Templates:          templates,
		InFlightInstances:  inFlight,
		Runners:            runners,
		RunningJobs:        runningJobs,
		PendingJobs:        pending,
		WarmCacheDisks:     warmDisks,
		RepoRunning:        repoRunning,
		RepoMaxConcurrency: repoMax,
		MatrixRunning:      matrixRunning,
		MatrixMaxParallel:  matrixMax,
	}, nil
}

func toWarmCacheDiskSnapshots(disks []CloudCacheDisk) []WarmCacheDiskSnapshot {
	if len(disks) == 0 {
		return nil
	}
	out := make([]WarmCacheDiskSnapshot, 0, len(disks))
	for _, d := range disks {
		var repoID int64
		if d.LastRepoID != nil {
			repoID = *d.LastRepoID
		}
		out = append(out, WarmCacheDiskSnapshot{
			ProviderID: d.ProviderID,
			ArchKey:    strings.TrimSpace(d.ArchKey),
			DiskType:   strings.TrimSpace(d.DiskType),
			SizeGB:     d.SizeGB,
			Zone:       strings.TrimSpace(d.Zone),
			LastRepoID: repoID,
		})
	}
	return out
}

func computeTemplateSpotPreemptRates(templates []TemplateSnapshot, health []ZoneHealth, now time.Time) map[int64]float64 {
	rates := make(map[int64]float64, len(templates))
	if len(health) == 0 {
		return rates
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-zoneHealthWindow)
	zonesByTpl := make(map[int64][]string, len(templates))
	spotTpl := make(map[int64]bool, len(templates))
	for _, t := range templates {
		if t.Spot {
			spotTpl[t.ID] = true
			zonesByTpl[t.ID] = t.Zones
		}
	}
	type totals struct{ preempts, successes int }
	agg := make(map[int64]totals, len(spotTpl))
	for _, h := range health {
		if !spotTpl[h.TemplateID] {
			continue
		}
		if zs := zonesByTpl[h.TemplateID]; len(zs) > 0 && !slices.Contains(zs, h.Zone) {
			continue
		}
		cur := agg[h.TemplateID]
		if h.PreemptCount > 0 && h.LastPreemptAt != nil && !h.LastPreemptAt.Before(cutoff) {
			cur.preempts += h.PreemptCount
		}
		if h.SuccessCount > 0 {
			cur.successes += h.SuccessCount
		}
		agg[h.TemplateID] = cur
	}
	for tplID, t := range agg {
		if t.preempts <= 0 {
			continue
		}
		denom := float64(t.preempts + max(t.successes, 1))
		rates[tplID] = min(float64(t.preempts)/denom, maxSpotPreemptRate)
	}
	return rates
}

func (p *reconcilePass) loadRunnerSnapshots(ctx context.Context, tplByID map[int64]CloudTemplate, now time.Time) ([]RunnerSnapshot, error) {
	rows, err := p.conn.Query(ctx, `SELECT r.id, r.name, c.pool, r.drain, c.ephemeral, c.spot, c.platforms, c.executors,
		c.capacity, c.capabilities, r.last_seen_at, ci.template_id, ci.created_at,
		coalesce(ci.state IN ('draining','deleting','terminated','failed'), false)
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
			ciCreatedAt  *time.Time
			ciTerminated bool
		)
		if err := rows.Scan(&snap.ID, &snap.Name, &snap.Pool, &snap.Drain, &snap.Ephemeral, &snap.Spot,
			&snap.Platforms, &snap.Executors, &capRaw, &capsRaw, &lastSeen, &tplID, &ciCreatedAt, &ciTerminated); err != nil {
			rows.Close()
			return nil, err
		}
		snap.Used = map[string]store.Resources{}
		snap.Online = lastSeen != nil && lastSeen.After(onlineCutoff)
		snap.Drain = snap.Drain || ciTerminated
		if tplID != nil {
			snap.TemplateID = *tplID
			if tpl, ok := tplByID[*tplID]; ok {
				snap.MachineSpec = parseTemplateMachineSpec(tpl.ProviderConfig, tpl.Name)
			}
		}
		if ciCreatedAt != nil {
			snap.CreatedAt = *ciCreatedAt
		}
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				snap.Cap = &rc
			}
		}
		if snap.Cap == nil && tplID != nil {
			if tpl, ok := tplByID[*tplID]; ok {
				snap.Cap = templateCapacity(tpl.CPU, tpl.MemoryBytes, tpl.MaxJobs, tpl.NominalCapacity)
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
		count(*) FILTER (WHERE j.executor_kind='host' AND (jsonb_array_length(coalesce(j.spec->'secrets','[]'))>0 OR j.spec->'signing' IS NOT NULL)),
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

type jobDurationKey struct {
	repoID   int64
	workflow string
	jobName  string
	platform string
}

type jobDurationSpecKey struct {
	repoID      int64
	workflow    string
	jobName     string
	platform    string
	machineSpec string
}

type repoPlatformKey struct {
	repoID   int64
	platform string
}

type durationEstimates struct {
	bySpec         map[jobDurationSpecKey]time.Duration
	byJob          map[jobDurationKey]time.Duration
	byRepoPlatform map[repoPlatformKey]time.Duration
}

func (d durationEstimates) forJob(k jobDurationKey, machineSpec string) time.Duration {
	if machineSpec != "" {
		sk := jobDurationSpecKey{
			repoID:      k.repoID,
			workflow:    k.workflow,
			jobName:     k.jobName,
			platform:    k.platform,
			machineSpec: machineSpec,
		}
		if v := d.bySpec[sk]; v > 0 {
			return v
		}
	}
	if v := d.byJob[k]; v > 0 {
		return v
	}
	if v := d.byRepoPlatform[repoPlatformKey{repoID: k.repoID, platform: k.platform}]; v > 0 {
		return v
	}
	return defaultEstimatedJobDuration
}

func (d durationEstimates) specMapForJob(k jobDurationKey, specs []string) map[string]time.Duration {
	var out map[string]time.Duration
	for _, sp := range specs {
		if sp == "" {
			continue
		}
		sk := jobDurationSpecKey{
			repoID:      k.repoID,
			workflow:    k.workflow,
			jobName:     k.jobName,
			platform:    k.platform,
			machineSpec: sp,
		}
		if v := d.bySpec[sk]; v > 0 {
			if out == nil {
				out = make(map[string]time.Duration)
			}
			out[sp] = v
		}
	}
	return out
}

type runningJobRef struct {
	runnerID    int64
	runID       int64
	key         jobDurationKey
	machineSpec string
	startedAt   time.Time
}

func collectDurationKeys(pendingKeys map[int64]jobDurationKey, runningRefs []runningJobRef) []jobDurationKey {
	seen := make(map[jobDurationKey]struct{}, len(pendingKeys)+len(runningRefs))
	out := make([]jobDurationKey, 0, len(pendingKeys)+len(runningRefs))
	for _, k := range pendingKeys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, r := range runningRefs {
		if _, ok := seen[r.key]; !ok {
			seen[r.key] = struct{}{}
			out = append(out, r.key)
		}
	}
	return out
}

func loadRunningJobRefs(ctx context.Context, q store.Querier) ([]runningJobRef, error) {
	rows, err := q.Query(ctx, `SELECT a.runner_id, j.run_id, r.repo_id, r.workflow, j.job_name, j.platform,
		coalesce(nullif(btrim(a.machine_type), ''), nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), ''), ''),
		a.started_at
		FROM jobs j
		JOIN runs r ON r.id=j.run_id
		JOIN attempts a ON a.id=j.current_attempt_id
		LEFT JOIN ci_runners c ON c.runner_id=a.runner_id
		LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
		LEFT JOIN cloud_templates t ON t.id=ci.template_id
		WHERE j.state='running' AND a.runner_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []runningJobRef
	for rows.Next() {
		var r runningJobRef
		if err := rows.Scan(&r.runnerID, &r.runID, &r.key.repoID, &r.key.workflow, &r.key.jobName, &r.key.platform, &r.machineSpec, &r.startedAt); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}

func queryJobDurationProfiles(ctx context.Context, q store.Querier, keys []jobDurationKey) (durationEstimates, error) {
	est := durationEstimates{
		bySpec:         map[jobDurationSpecKey]time.Duration{},
		byJob:          map[jobDurationKey]time.Duration{},
		byRepoPlatform: map[repoPlatformKey]time.Duration{},
	}
	if len(keys) == 0 {
		return est, nil
	}
	repoIDs := make([]int64, len(keys))
	workflows := make([]string, len(keys))
	jobNames := make([]string, len(keys))
	platforms := make([]string, len(keys))
	seenRP := make(map[repoPlatformKey]struct{}, len(keys))
	rpRepoIDs := make([]int64, 0, len(keys))
	rpPlatforms := make([]string, 0, len(keys))
	for i, k := range keys {
		repoIDs[i] = k.repoID
		workflows[i] = k.workflow
		jobNames[i] = k.jobName
		platforms[i] = k.platform
		rp := repoPlatformKey{repoID: k.repoID, platform: k.platform}
		if _, ok := seenRP[rp]; !ok {
			seenRP[rp] = struct{}{}
			rpRepoIDs = append(rpRepoIDs, rp.repoID)
			rpPlatforms = append(rpPlatforms, rp.platform)
		}
	}

	// Level 1: (repo_id, workflow, job_name, platform, machine_spec)，样本 >= 3 取 P50
	specRows, err := q.Query(ctx, `WITH keys(repo_id, workflow, job_name, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[])
		),
		samples AS (
			SELECT k.repo_id, k.workflow, k.job_name, k.platform,
				coalesce(nullif(btrim(a.machine_type), ''), nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), '')) AS machine_spec,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				a.finished_at, a.id
			FROM keys k
			JOIN runs r ON r.repo_id=k.repo_id AND r.workflow=k.workflow
			JOIN jobs j ON j.run_id=r.id AND j.job_name=k.job_name AND j.platform=k.platform
			JOIN attempts a ON a.job_id=j.id
			LEFT JOIN ci_runners c ON c.runner_id=a.runner_id
			LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
			LEFT JOIN cloud_templates t ON t.id=ci.template_id
			WHERE a.outcome='succeeded' AND a.finished_at IS NOT NULL
		),
		ranked AS (
			SELECT repo_id, workflow, job_name, platform, machine_spec, dur_sec,
				row_number() OVER (
					PARTITION BY repo_id, workflow, job_name, platform, machine_spec
					ORDER BY finished_at DESC, id DESC
				) AS rn
			FROM samples
			WHERE machine_spec IS NOT NULL
		)
		SELECT repo_id, workflow, job_name, platform, machine_spec,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $5
		GROUP BY repo_id, workflow, job_name, platform, machine_spec
		HAVING count(*) >= $6`,
		repoIDs, workflows, jobNames, platforms, historySampleLimit, machineSpecMinSamples)
	if err != nil {
		return durationEstimates{}, err
	}
	for specRows.Next() {
		var (
			k   jobDurationSpecKey
			sec float64
		)
		if err := specRows.Scan(&k.repoID, &k.workflow, &k.jobName, &k.platform, &k.machineSpec, &sec); err != nil {
			specRows.Close()
			return durationEstimates{}, err
		}
		if sec > 0 {
			est.bySpec[k] = time.Duration(sec * float64(time.Second))
		}
	}
	specRows.Close()
	if err := specRows.Err(); err != nil {
		return durationEstimates{}, err
	}

	// Level 2: (repo_id, workflow, job_name, platform)，样本 >= 1 取 P50
	jobRows, err := q.Query(ctx, `WITH keys(repo_id, workflow, job_name, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[])
		),
		ranked AS (
			SELECT k.repo_id, k.workflow, k.job_name, k.platform,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				row_number() OVER (
					PARTITION BY k.repo_id, k.workflow, k.job_name, k.platform
					ORDER BY a.finished_at DESC, a.id DESC
				) AS rn
			FROM keys k
			JOIN runs r ON r.repo_id=k.repo_id AND r.workflow=k.workflow
			JOIN jobs j ON j.run_id=r.id AND j.job_name=k.job_name AND j.platform=k.platform
			JOIN attempts a ON a.job_id=j.id
			WHERE a.outcome='succeeded' AND a.finished_at IS NOT NULL
		)
		SELECT repo_id, workflow, job_name, platform,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $5
		GROUP BY repo_id, workflow, job_name, platform`,
		repoIDs, workflows, jobNames, platforms, historySampleLimit)
	if err != nil {
		return durationEstimates{}, err
	}
	for jobRows.Next() {
		var (
			k   jobDurationKey
			sec float64
		)
		if err := jobRows.Scan(&k.repoID, &k.workflow, &k.jobName, &k.platform, &sec); err != nil {
			jobRows.Close()
			return durationEstimates{}, err
		}
		if sec > 0 {
			est.byJob[k] = time.Duration(sec * float64(time.Second))
		}
	}
	jobRows.Close()
	if err := jobRows.Err(); err != nil {
		return durationEstimates{}, err
	}

	// Level 3: (repo_id, platform)，样本 >= 1 取 P50
	rpRows, err := q.Query(ctx, `WITH keys(repo_id, platform) AS (
			SELECT * FROM unnest($1::bigint[], $2::text[])
		),
		ranked AS (
			SELECT k.repo_id, k.platform,
				greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
				row_number() OVER (
					PARTITION BY k.repo_id, k.platform
					ORDER BY a.finished_at DESC, a.id DESC
				) AS rn
			FROM keys k
			JOIN runs r ON r.repo_id=k.repo_id
			JOIN jobs j ON j.run_id=r.id AND j.platform=k.platform
			JOIN attempts a ON a.job_id=j.id
			WHERE a.outcome='succeeded' AND a.finished_at IS NOT NULL
		)
		SELECT repo_id, platform,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY dur_sec)
		FROM ranked
		WHERE rn <= $3
		GROUP BY repo_id, platform`,
		rpRepoIDs, rpPlatforms, historySampleLimit)
	if err != nil {
		return durationEstimates{}, err
	}
	for rpRows.Next() {
		var (
			k   repoPlatformKey
			sec float64
		)
		if err := rpRows.Scan(&k.repoID, &k.platform, &sec); err != nil {
			rpRows.Close()
			return durationEstimates{}, err
		}
		if sec > 0 {
			est.byRepoPlatform[k] = time.Duration(sec * float64(time.Second))
		}
	}
	rpRows.Close()
	return est, rpRows.Err()
}

func queryTemplateBootMedians(ctx context.Context, q store.Querier, tplIDs []int64) (map[int64]time.Duration, error) {
	medians := make(map[int64]time.Duration, len(tplIDs))
	if len(tplIDs) == 0 {
		return medians, nil
	}
	rows, err := q.Query(ctx, `WITH ranked AS (
			SELECT template_id,
				greatest(extract(epoch FROM (booted_at - created_at)), 0) AS boot_sec,
				row_number() OVER (
					PARTITION BY template_id
					ORDER BY booted_at DESC, id DESC
				) AS rn
			FROM cloud_instances
			WHERE template_id=ANY($1) AND booted_at IS NOT NULL
		)
		SELECT template_id,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY boot_sec)
		FROM ranked
		WHERE rn <= $2
		GROUP BY template_id`, tplIDs, historySampleLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			tplID int64
			sec   float64
		)
		if err := rows.Scan(&tplID, &sec); err != nil {
			return nil, err
		}
		if sec > 0 {
			medians[tplID] = time.Duration(sec * float64(time.Second))
		}
	}
	return medians, rows.Err()
}

func (p *reconcilePass) loadJobQuotaSnapshots(ctx context.Context, jobs []*cistore.Job) (
	pending []PendingJob,
	pendingKeys map[int64]jobDurationKey,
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

	type runInfo struct {
		repoID   int64
		workflow string
	}
	runMeta := make(map[int64]runInfo, len(runIDs))
	rows, err := p.conn.Query(ctx, `SELECT id, repo_id, workflow FROM runs WHERE id=ANY($1)`, runIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	for rows.Next() {
		var runID int64
		var info runInfo
		if err := rows.Scan(&runID, &info.repoID, &info.workflow); err != nil {
			rows.Close()
			return nil, nil, nil, nil, nil, nil, err
		}
		runMeta[runID] = info
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	repoIDs := make([]int64, 0, len(runMeta))
	seenRepo := make(map[int64]struct{}, len(runMeta))
	for _, info := range runMeta {
		if _, ok := seenRepo[info.repoID]; !ok {
			seenRepo[info.repoID] = struct{}{}
			repoIDs = append(repoIDs, info.repoID)
		}
	}

	repoMax = make(map[int64]int, len(repoIDs))
	mrows, err := p.conn.Query(ctx, `SELECT id, max_concurrency FROM repos WHERE id=ANY($1)`, repoIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	for mrows.Next() {
		var rid int64
		var mc int
		if err := mrows.Scan(&rid, &mc); err != nil {
			mrows.Close()
			return nil, nil, nil, nil, nil, nil, err
		}
		repoMax[rid] = mc
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	repoRunning = make(map[int64]int, len(repoIDs))
	rrows, err := p.conn.Query(ctx, `SELECT r.repo_id, count(*) FROM jobs j JOIN runs r ON r.id=j.run_id
		WHERE j.state='running' AND r.repo_id=ANY($1) GROUP BY 1`, repoIDs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	for rrows.Next() {
		var rid int64
		var n int
		if err := rrows.Scan(&rid, &n); err != nil {
			rrows.Close()
			return nil, nil, nil, nil, nil, nil, err
		}
		repoRunning[rid] = n
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	matrixRunning = map[MatrixKey]int{}
	matrixMax = map[MatrixKey]int{}
	if len(parallelRuns) > 0 {
		prows, err := p.conn.Query(ctx, `SELECT run_id, rerun, job_name, count(*) FROM jobs
			WHERE state='running' AND run_id=ANY($1) GROUP BY 1, 2, 3`, parallelRuns)
		if err != nil {
			return nil, nil, nil, nil, nil, nil, err
		}
		for prows.Next() {
			var runID int64
			var rerun, n int
			var jobName string
			if err := prows.Scan(&runID, &rerun, &jobName, &n); err != nil {
				prows.Close()
				return nil, nil, nil, nil, nil, nil, err
			}
			matrixRunning[MatrixKey{RunID: runID, Group: matrixGroupKey(rerun, jobName)}] = n
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return nil, nil, nil, nil, nil, nil, err
		}
	}

	preemptedCount, err := p.loadJobPreemptedCounts(ctx, jobs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}

	pending = make([]PendingJob, 0, len(jobs))
	pendingKeys = make(map[int64]jobDurationKey, len(jobs))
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
		meta := runMeta[j.RunID]
		pendingKeys[j.ID] = jobDurationKey{
			repoID:   meta.repoID,
			workflow: meta.workflow,
			jobName:  j.JobName,
			platform: j.Platform,
		}
		pending = append(pending, PendingJob{
			ID:             j.ID,
			RepoID:         meta.repoID,
			RunID:          j.RunID,
			MatrixGroup:    group,
			Priority:       j.Priority,
			PreemptedCount: preemptedCount[j.ID],
			CreatedAt:      j.CreatedAt,
			QueuedAt:       queuedAt,
			Req:            scheduler.RequirementsOf(j),
		})
	}
	return pending, pendingKeys, repoRunning, repoMax, matrixRunning, matrixMax, nil
}

func (p *reconcilePass) loadJobPreemptedCounts(ctx context.Context, jobs []*cistore.Job) (map[int64]int, error) {
	counts := make(map[int64]int, len(jobs))
	if len(jobs) == 0 {
		return counts, nil
	}
	jobIDs := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		jobIDs = append(jobIDs, j.ID)
	}
	rows, err := p.conn.Query(ctx, `SELECT job_id, count(*)
		FROM attempts
		WHERE job_id=ANY($1) AND error_class='infra.preempted'
		GROUP BY job_id`, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var jobID int64
		var n int
		if err := rows.Scan(&jobID, &n); err != nil {
			return nil, err
		}
		counts[jobID] = n
	}
	return counts, rows.Err()
}

func matrixGroupKey(rerun int, jobName string) string {
	return fmt.Sprintf("%d:%s", rerun, jobName)
}

func preferRepoForAction(act ScaleAction, idx int, jobRepoByID map[int64]int64) int64 {
	if len(act.JobIDs) == 0 {
		return 0
	}
	if idx < len(act.JobIDs) {
		return jobRepoByID[act.JobIDs[idx]]
	}
	return jobRepoByID[act.JobIDs[0]]
}

func (p *reconcilePass) sortedCandidateZones(ctx context.Context, providerID, templateID int64, zones []string) []string {
	if len(zones) <= 1 {
		return slices.Clone(zones)
	}
	health, err := p.store.ListZoneHealth(ctx, providerID, templateID)
	if err != nil {
		p.c.log.Warn("读取可用区健康度失败，回退模板原序", "provider_id", providerID, "template_id", templateID, "err", err)
		return slices.Clone(zones)
	}
	return sortZonesByHealth(zones, health, p.c.now())
}

func (p *reconcilePass) recordZonesStockout(ctx context.Context, providerID, templateID int64, zones []string) {
	now := p.c.now()
	for _, z := range zones {
		if strings.TrimSpace(z) == "" {
			continue
		}
		if err := p.store.RecordZoneStockout(ctx, providerID, templateID, z, now); err != nil {
			p.c.log.Warn("记录可用区缺货健康度失败", "provider_id", providerID, "template_id", templateID, "zone", z, "err", err)
		}
	}
}

func (p *reconcilePass) recordZoneCreateSuccess(ctx context.Context, providerID, templateID int64, attemptedZones []string, chosenZone string) {
	now := p.c.now()
	if idx := slices.Index(attemptedZones, chosenZone); idx > 0 {
		p.recordZonesStockout(ctx, providerID, templateID, attemptedZones[:idx])
	}
	if strings.TrimSpace(chosenZone) == "" {
		return
	}
	if err := p.store.RecordZoneSuccess(ctx, providerID, templateID, chosenZone, now); err != nil {
		p.c.log.Warn("记录可用区成功健康度失败", "provider_id", providerID, "template_id", templateID, "zone", chosenZone, "err", err)
	}
}

func (p *reconcilePass) executeScaleAction(ctx context.Context, cfgMaps *providerMaps, act ScaleAction, jobRepoByID map[int64]int64) error {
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
	archKey := templateArchKey(tpl.Platforms)
	clusterTag := p.c.providerClusterTag(prov)
	tokenTTL := p.c.enrollTokenTTL()
	diskProv, supportsCacheDisk := cloudProv.(cloud.CacheDiskProvider)
	useCacheDisk := tpl.CacheDiskEnabled && supportsCacheDisk

	for idx := range act.Count {
		preferRepoID := preferRepoForAction(act, idx, jobRepoByID)
		var (
			succeeded bool
			stepErr   error
		)
		if useCacheDisk {
			succeeded, stepErr = p.createInstanceWithCacheDisk(ctx, prov, tpl, cloudProv, diskProv, platform, archKey, preferRepoID, clusterTag, tokenTTL, act.TriggerReason)
		} else {
			succeeded, stepErr = p.createInstanceWithoutCacheDisk(ctx, prov, tpl, cloudProv, platform, clusterTag, tokenTTL, act.TriggerReason)
		}
		if stepErr != nil {
			return stepErr
		}
		if !succeeded {
			return nil
		}
	}
	return nil
}

func (p *reconcilePass) createInstanceWithoutCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	platform, clusterTag string,
	tokenTTL time.Duration,
	triggerReason string,
) (bool, error) {
	tplCfg := p.c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
	sortedZones := p.sortedCandidateZones(ctx, prov.ID, tpl.ID, tplCfg.Zones)

	name := generateInstanceName(tpl.Name)
	reqID := newUUIDv4()
	inst, rawToken, _, err := p.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID:                prov.ID,
		TemplateID:                tpl.ID,
		ExpectedProviderRevision:  prov.ConfigRevision,
		ExpectedTemplateRevision:  tpl.ConfigRevision,
		Name:                      name,
		Pool:                      tpl.Pool,
		RequestID:                 reqID,
		Spot:                      tpl.Spot,
		CPU:                       tpl.CPU,
		BootDiskSizeGB:            parseTemplateBootDiskSizeGB(tpl.ProviderConfig),
		HourlyCostUSD:             tpl.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: tpl.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          tpl.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      tpl.EphemeralIPHourlyUSD,
		MinBillingSeconds:         tpl.MinBillingSeconds,
		TriggerReason:             triggerReason,
		EnrollTokenTTL:            tokenTTL,
	})
	if errors.Is(err, ErrConfigChanged) {
		p.c.log.Info("云账号或模板配置已变更，中止本次建机意图待下轮重算", "provider", prov.Name, "template", tpl.Name)
		return false, nil
	}
	if err != nil {
		return false, err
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
		CandidateZones:          sortedZones,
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
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, sortedZones, res.Zone)
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, inst.ID, name, res, triggerReason, ""); err != nil {
			return false, err
		}
		return true, nil
	}
	if cloud.IsKind(createErr, cloud.ErrStockout) || cloud.IsKind(createErr, cloud.ErrQuota) {
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, sortedZones)
	}
	return false, p.failCreatedInstance(ctx, prov, tpl, inst.ID, name, createErr)
}

type cacheDiskReuseOutcome uint8

const (
	reuseSucceeded cacheDiskReuseOutcome = iota
	reuseContinue
	reuseStop
)

func (p *reconcilePass) createInstanceWithCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	diskProv cloud.CacheDiskProvider,
	platform, archKey string,
	preferRepoID int64,
	clusterTag string,
	tokenTTL time.Duration,
	triggerReason string,
) (bool, error) {
	tplCfg := p.c.parseTemplateCacheConfig(prov.Kind, tpl.ProviderConfig)
	name := generateInstanceName(tpl.Name)
	reqID := newUUIDv4()
	inst, rawToken, _, err := p.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID:                prov.ID,
		TemplateID:                tpl.ID,
		ExpectedProviderRevision:  prov.ConfigRevision,
		ExpectedTemplateRevision:  tpl.ConfigRevision,
		Name:                      name,
		Pool:                      tpl.Pool,
		RequestID:                 reqID,
		Spot:                      tpl.Spot,
		CPU:                       tpl.CPU,
		BootDiskSizeGB:            parseTemplateBootDiskSizeGB(tpl.ProviderConfig),
		HourlyCostUSD:             tpl.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: tpl.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          tpl.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      tpl.EphemeralIPHourlyUSD,
		MinBillingSeconds:         tpl.MinBillingSeconds,
		TriggerReason:             triggerReason,
		EnrollTokenTTL:            tokenTTL,
	})
	if errors.Is(err, ErrConfigChanged) {
		p.c.log.Info("云账号或模板配置已变更，中止本次建机意图待下轮重算", "provider", prov.Name, "template", tpl.Name)
		return false, nil
	}
	if err != nil {
		return false, err
	}

	baseSpec := cloud.CreateSpec{
		Name:                    name,
		ClusterTag:              clusterTag,
		ProviderID:              prov.ID,
		TemplateID:              tpl.ID,
		Platform:                platform,
		Spot:                    tpl.Spot,
		TemplateConfig:          tpl.ProviderConfig,
		ServerURL:               p.c.cfg.PublicURL,
		EnrollToken:             rawToken,
		RunnerName:              name,
		IdleTimeoutSeconds:      tpl.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds: tpl.FirstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      tpl.MaxLifetimeSeconds,
	}
	remainingZones := p.sortedCandidateZones(ctx, prov.ID, tpl.ID, tplCfg.Zones)
	maxAttempts := len(tplCfg.Zones) + cacheDiskReuseRetrySlack
	var lastErr error

	for attempt := range maxAttempts {
		if attempt > 0 {
			reqID = newUUIDv4()
			if uerr := p.store.UpdateInstanceRequestID(ctx, inst.ID, reqID); uerr != nil {
				return false, uerr
			}
		}

		disk, cerr := p.store.ClaimIdleCacheDiskForInstance(ctx, inst.ID, tpl.ID, archKey, tpl.CacheDiskSizeGB, tplCfg.DiskType, remainingZones, preferRepoID, p.c.now())
		if cerr != nil {
			return false, cerr
		}
		if disk != nil {
			outcome, createErr, dbErr := p.tryReuseCacheDisk(ctx, prov, tpl, cloudProv, baseSpec, inst.ID, reqID, disk, &remainingZones, triggerReason)
			if dbErr != nil {
				return false, dbErr
			}
			if outcome == reuseSucceeded {
				return true, nil
			}
			lastErr = createErr
			if outcome == reuseContinue {
				continue
			}
			break
		}

		succeeded, createErr, dbErr := p.tryCreateNewCacheDisk(ctx, prov, tpl, cloudProv, diskProv, baseSpec, inst.ID, reqID, archKey, tplCfg.DiskType, remainingZones, triggerReason)
		if dbErr != nil {
			return false, dbErr
		}
		if succeeded {
			return true, nil
		}
		lastErr = createErr
		break
	}

	if lastErr == nil {
		lastErr = errors.New("缓存数据盘选盘重试次数耗尽")
	}
	return false, p.failCreatedInstance(ctx, prov, tpl, inst.ID, name, lastErr)
}

func (p *reconcilePass) tryReuseCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	baseSpec cloud.CreateSpec,
	instID int64,
	reqID string,
	disk *CloudCacheDisk,
	remainingZones *[]string,
	triggerReason string,
) (cacheDiskReuseOutcome, error, error) {
	spec := baseSpec
	spec.RequestID = reqID
	spec.CandidateZones = []string{disk.Zone}
	spec.CacheDisk = &cloud.CacheDiskAttachment{
		Name:        disk.Name,
		Zone:        disk.Zone,
		ProviderRef: disk.ProviderRef,
		DeviceName:  cloud.DefaultCacheDiskDeviceName,
		SizeGB:      int64(disk.SizeGB),
		DiskType:    disk.DiskType,
	}
	res, createErr := cloudProv.CreateInstance(ctx, spec)
	if createErr != nil && cloud.IsKind(createErr, cloud.ErrTransient) {
		if adopted, ok := p.findCreatedRemote(ctx, cloudProv, spec.ClusterTag, spec.Name); ok {
			res = adopted
			createErr = nil
		}
	}
	if createErr == nil {
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, spec.CandidateZones, res.Zone)
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, instID, spec.Name, res, triggerReason, disk.Name); err != nil {
			return reuseStop, nil, err
		}
		return reuseSucceeded, nil, nil
	}

	switch {
	case cloud.IsKind(createErr, cloud.ErrDiskInUse):
		until := p.c.now().Add(diskInUseCooldown)
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, &until, createErr.Error()); rerr != nil {
			return reuseStop, nil, rerr
		}
		p.c.log.Info("缓存数据盘短暂占用中，已放回空闲并设置短冷却",
			"disk", disk.Name, "zone", disk.Zone, "cooldown_until", until, "err", createErr)
		return reuseContinue, createErr, nil
	case cloud.IsKind(createErr, cloud.ErrNotFound):
		if merr := p.store.MarkAttachedCacheDiskMissingDeleted(ctx, disk.ID, createErr.Error(), p.c.now()); merr != nil {
			return reuseStop, nil, merr
		}
		if _, berr := p.store.RecordCacheDiskMonthlyUsage(ctx, CacheDiskUsageReportInput{
			DiskID:       disk.ID,
			ProviderKind: prov.Kind,
			ProviderName: prov.Name,
			TemplateName: tpl.Name,
			Spot:         tpl.Spot,
		}); berr != nil {
			return reuseStop, nil, berr
		}
		p.c.log.Warn("缓存数据盘在云端已不存在，已标记为已删除并将继续尝试",
			"disk", disk.Name, "zone", disk.Zone, "err", createErr)
		return reuseContinue, createErr, nil
	case cloud.IsKind(createErr, cloud.ErrStockout), cloud.IsKind(createErr, cloud.ErrQuota):
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, []string{disk.Zone})
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, createErr.Error()); rerr != nil {
			return reuseStop, nil, rerr
		}
		*remainingZones = slices.DeleteFunc(*remainingZones, func(z string) bool { return z == disk.Zone })
		p.c.log.Info("缓存数据盘所在可用区容量或配额不足，已放回空闲并回退其余可用区",
			"disk", disk.Name, "zone", disk.Zone, "remaining_zones", *remainingZones, "err", createErr)
		if len(*remainingZones) > 0 {
			return reuseContinue, createErr, nil
		}
		return reuseStop, createErr, nil
	default:
		if rerr := p.store.ReleaseCacheDiskToIdle(ctx, disk.ID, nil, createErr.Error()); rerr != nil {
			return reuseStop, nil, rerr
		}
		return reuseStop, createErr, nil
	}
}

func (p *reconcilePass) tryCreateNewCacheDisk(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	cloudProv cloud.Provider,
	diskProv cloud.CacheDiskProvider,
	baseSpec cloud.CreateSpec,
	instID int64,
	reqID, archKey, diskType string,
	remainingZones []string,
	triggerReason string,
) (succeeded bool, createErr, dbErr error) {
	diskName := generateCacheDiskName(tpl.Name)
	newDisk, err := p.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID:       prov.ID,
		TemplateID:       tpl.ID,
		InstanceID:       instID,
		Name:             diskName,
		SizeGB:           tpl.CacheDiskSizeGB,
		DiskType:         diskType,
		ArchKey:          archKey,
		DiskGBMonthlyUSD: tpl.DiskGBMonthlyUSD,
	})
	if err != nil {
		return false, nil, err
	}

	spec := baseSpec
	spec.RequestID = reqID
	spec.CandidateZones = slices.Clone(remainingZones)
	spec.CacheDisk = &cloud.CacheDiskAttachment{
		Name:       diskName,
		DeviceName: cloud.DefaultCacheDiskDeviceName,
		SizeGB:     int64(tpl.CacheDiskSizeGB),
		DiskType:   diskType,
	}
	res, createErr := cloudProv.CreateInstance(ctx, spec)
	if createErr != nil && cloud.IsKind(createErr, cloud.ErrTransient) {
		if adopted, ok := p.findCreatedRemote(ctx, cloudProv, spec.ClusterTag, spec.Name); ok {
			res = adopted
			createErr = nil
		}
	}
	if createErr == nil {
		p.recordZoneCreateSuccess(ctx, prov.ID, tpl.ID, spec.CandidateZones, res.Zone)
		if err := p.confirmNewCacheDiskAttached(ctx, diskProv, spec.ClusterTag, newDisk.ID, spec.Name, diskName, res); err != nil {
			return false, nil, err
		}
		if err := p.finalizeCreatedInstance(ctx, prov, tpl, instID, spec.Name, res, triggerReason, diskName); err != nil {
			return false, nil, err
		}
		return true, nil, nil
	}

	if cloud.IsKind(createErr, cloud.ErrStockout) || cloud.IsKind(createErr, cloud.ErrQuota) {
		p.recordZonesStockout(ctx, prov.ID, tpl.ID, spec.CandidateZones)
	}
	if err := p.cleanupFailedNewDisk(ctx, diskProv, spec.ClusterTag, newDisk, createErr); err != nil {
		return false, nil, err
	}
	return false, createErr, nil
}

func (p *reconcilePass) confirmNewCacheDiskAttached(
	ctx context.Context,
	diskProv cloud.CacheDiskProvider,
	clusterTag string,
	diskID int64,
	instName, diskName string,
	res cloud.CreateResult,
) error {
	diskZone := res.Zone
	diskRef := res.DiskProviderRef
	if diskRef == "" {
		if remote, found, lerr := p.lookupRemoteDisk(ctx, diskProv, clusterTag, diskName); lerr == nil && found {
			diskZone = cmp.Or(diskZone, remote.Zone)
			diskRef = remote.ProviderRef
		}
	}
	if diskZone == "" || diskRef == "" {
		p.c.log.Warn("创建实例成功但未能补全缓存数据盘云端引用，暂保留 creating 状态等待后续核实",
			"instance", instName, "disk", diskName, "zone", diskZone)
		return nil
	}
	return p.store.ConfirmCacheDiskAttached(ctx, diskID, diskZone, diskRef)
}

func (p *reconcilePass) cleanupFailedNewDisk(ctx context.Context, diskProv cloud.CacheDiskProvider, clusterTag string, disk *CloudCacheDisk, createErr error) error {
	if cloud.IsKind(createErr, cloud.ErrTransient) {
		remote, found, lerr := p.lookupRemoteDisk(ctx, diskProv, clusterTag, disk.Name)
		if lerr != nil {
			return p.store.DetachCacheDiskForDeleting(ctx, disk.ID, "", "", "建机与反查缓存盘均遇瞬态错误，转待清理核实")
		}
		if found {
			p.c.log.Warn("建机遇瞬态错误但云端已建出缓存数据盘，已转入待销毁",
				"disk", disk.Name, "zone", remote.Zone, "err", createErr)
			return p.store.DetachCacheDiskForDeleting(ctx, disk.ID, remote.Zone, remote.ProviderRef, "建机瞬态异常但远端已建出缓存盘，转待清理")
		}
	}
	return p.store.MarkCacheDiskFailed(ctx, disk.ID, createErr.Error(), p.c.now())
}

func (p *reconcilePass) finalizeCreatedInstance(
	ctx context.Context,
	prov CloudProvider,
	tpl CloudTemplate,
	instID int64,
	name string,
	res cloud.CreateResult,
	triggerReason, cacheDiskName string,
) error {
	if merr := p.store.MarkInstanceBooting(ctx, instID, res.Zone, res.ProviderRef); errors.Is(merr, ErrInvalidTransition) {
		if aerr := p.store.AttachInstanceCloudRef(ctx, instID, res.Zone, res.ProviderRef); aerr != nil {
			return aerr
		}
	} else if merr != nil {
		return merr
	}
	p.c.clearTemplateFailure(tpl.ID)
	if cerr := p.store.SetTemplateCooldown(ctx, tpl.ID, nil, ""); cerr != nil {
		return cerr
	}
	if cacheDiskName != "" {
		p.c.log.Info("已创建云端弹性实例并挂载缓存数据盘",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", triggerReason, "cache_disk", cacheDiskName)
		return nil
	}
	p.c.log.Info("已创建云端弹性实例", "instance", name, "provider", prov.Name, "template", tpl.Name, "zone", res.Zone, "trigger", triggerReason)
	return nil
}

func (p *reconcilePass) failCreatedInstance(ctx context.Context, prov CloudProvider, tpl CloudTemplate, instID int64, name string, createErr error) error {
	if ferr := p.store.MarkInstanceFailedAt(ctx, instID, reasonCreateFailed, createErr.Error(), p.c.now()); ferr != nil {
		return ferr
	}
	if _, uerr := p.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:   instID,
		ProviderKind: prov.Kind,
		ProviderName: prov.Name,
		TemplateName: tpl.Name,
		Failed:       true,
	}); uerr != nil {
		return uerr
	}
	if cloud.IsKind(createErr, cloud.ErrDiskInUse) {
		p.c.log.Warn("缓存数据盘持续占用导致选盘重试耗尽，本次不触发模板冷却",
			"instance", name, "provider", prov.Name, "template", tpl.Name, "err", createErr)
		return nil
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
	res, found, err := p.lookupCreatedRemote(ctx, cloudProv, clusterTag, name)
	if err != nil {
		return cloud.CreateResult{}, false
	}
	return res, found
}

func (p *reconcilePass) lookupCreatedRemote(ctx context.Context, cloudProv cloud.Provider, clusterTag, name string) (cloud.CreateResult, bool, error) {
	remotes, err := cloudProv.ListInstances(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		return cloud.CreateResult{}, false, err
	}
	for _, r := range remotes {
		if r.Name == name {
			return cloud.CreateResult{Zone: r.Zone, ProviderRef: r.ProviderRef}, true, nil
		}
	}
	return cloud.CreateResult{}, false, nil
}

func (p *reconcilePass) lookupRemoteDisk(ctx context.Context, diskProv cloud.CacheDiskProvider, clusterTag, name string) (cloud.RemoteDisk, bool, error) {
	remotes, err := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		return cloud.RemoteDisk{}, false, err
	}
	for _, r := range remotes {
		if r.Name == name {
			return r, true, nil
		}
	}
	return cloud.RemoteDisk{}, false, nil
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
	nonTerminalDisks, err := p.store.ListNonTerminalCacheDisks(ctx)
	if err != nil {
		return err
	}
	activeNames := make(map[string]struct{}, len(active))
	for _, inst := range active {
		activeNames[inst.Name] = struct{}{}
	}
	activeDiskNames := make(map[string]struct{}, len(nonTerminalDisks))
	for _, d := range nonTerminalDisks {
		activeDiskNames[d.Name] = struct{}{}
	}
	now := p.c.now()
	for _, prov := range providers {
		cloudProv, err := p.openProvider(ctx, prov)
		if err != nil {
			p.c.log.Warn("孤儿对账跳过无法打开的云账号", "provider", prov.Name, "err", err)
			continue
		}
		clusterTag := p.c.providerClusterTag(prov)
		p.reconcileOrphanInstances(ctx, prov, cloudProv, clusterTag, activeNames, now)
		p.reconcileOrphanDisks(ctx, prov, cloudProv, clusterTag, activeDiskNames, now)
	}
	return nil
}

func (p *reconcilePass) reconcileOrphanInstances(ctx context.Context, prov CloudProvider, cloudProv cloud.Provider, clusterTag string, activeNames map[string]struct{}, now time.Time) {
	remotes, err := cloudProv.ListInstances(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		p.c.log.Warn("孤儿对账列举远端实例失败", "provider", prov.Name, "err", err)
		return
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

func (p *reconcilePass) reconcileOrphanDisks(ctx context.Context, prov CloudProvider, cloudProv cloud.Provider, clusterTag string, activeDiskNames map[string]struct{}, now time.Time) {
	diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
	if !ok {
		return
	}
	remotes, err := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		p.c.log.Warn("孤儿对账列举远端缓存数据盘失败", "provider", prov.Name, "err", err)
		return
	}
	for _, remote := range remotes {
		if _, ok := activeDiskNames[remote.Name]; ok {
			continue
		}
		if len(remote.Users) > 0 {
			continue
		}
		if remote.CreatedAt.IsZero() || now.Sub(remote.CreatedAt) <= p.c.cfg.OrphanGrace {
			continue
		}
		delErr := diskProv.DeleteDisk(ctx, cloud.DeleteDiskSpec{
			Name:        remote.Name,
			Zone:        remote.Zone,
			ProviderRef: remote.ProviderRef,
			ClusterTag:  clusterTag,
		})
		if delErr != nil && !cloud.IsKind(delErr, cloud.ErrNotFound) {
			p.c.log.Warn("删除孤儿缓存数据盘失败", "provider", prov.Name, "disk", remote.Name, "zone", remote.Zone, "err", delErr)
			continue
		}
		p.c.log.Warn("已清理孤儿缓存数据盘", "provider", prov.Name, "disk", remote.Name, "zone", remote.Zone, "created_at", remote.CreatedAt)
	}
}

func generateInstanceName(tplName string) string {
	return generateResourceName("kiln-", tplName)
}

func generateCacheDiskName(tplName string) string {
	return generateResourceName(cacheDiskNamePrefix, tplName)
}

func generateResourceName(prefix, tplName string) string {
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
	const suffixBytes = 4
	maxSlugLen := maxInstanceNameLen - len(prefix) - 1 - suffixBytes*2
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
