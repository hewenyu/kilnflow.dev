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
	defaultOrphanGrace       = 2 * time.Minute
	defaultOrphanRetryBase   = time.Minute
	maxOrphanRetryBackoff    = maxTemplateCooldown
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

type orphanProviderState struct {
	nextAt         time.Time
	failStreak     int
	configRevision int64
}

// Controller 负责多云弹性临时 Runner 的按需创建、回收销毁与孤儿实例对账。
type Controller struct {
	cfg      ControllerConfig
	db       *store.DB
	store    *Store
	registry *cloud.Registry
	hub      *notify.Hub
	log      *slog.Logger

	mu           sync.Mutex
	orphanInitAt time.Time
	nextOrphanAt time.Time
	orphanState  map[int64]orphanProviderState
	failStreak   map[int64]int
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
		cfg.ClusterTag = cloud.DefaultClusterTag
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
	initAt := cfg.Now()
	return &Controller{
		cfg:          cfg,
		db:           deps.DB,
		store:        deps.Store,
		registry:     deps.Registry,
		hub:          deps.Hub,
		log:          log,
		orphanInitAt: initAt,
		nextOrphanAt: initAt.Add(cfg.OrphanInterval),
		orphanState:  map[int64]orphanProviderState{},
		failStreak:   map[int64]int{},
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

	cfgMaps          *providerMaps
	activeInstances  []CloudInstance
	activeValid      bool
	nonTerminalDisks []CloudCacheDisk
	disksValid       bool
	diskReclaimTried map[int64]bool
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

// ReconcileOnce 执行一轮完整的实例回收、不兼容盘清理、按需扩容、三层缓存盘预算淘汰及周期性孤儿资源对账。
func (c *Controller) ReconcileOnce(ctx context.Context) error {
	return c.withLock(ctx, func(ctx context.Context, p *reconcilePass) error {
		reclaimErr := p.reclaimInstances(ctx)
		incompatErr := p.reconcileIncompatibleCacheDisks(ctx)
		diskErr1 := p.reclaimDisks(ctx)
		scaleErr := p.scaleUp(ctx)
		budgetErr := p.reconcileCacheDiskBudgets(ctx)
		diskErr2 := p.reclaimDisks(ctx)

		var orphanErr error
		if c.orphanDue() {
			orphanErr = p.reconcileOrphans(ctx, false)
		}
		return errors.Join(reclaimErr, incompatErr, diskErr1, scaleErr, budgetErr, diskErr2, orphanErr)
	})
}

// ReconcileOrphansOnce 立即执行一次孤儿云实例对账与清理。
func (c *Controller) ReconcileOrphansOnce(ctx context.Context) error {
	return c.withLock(ctx, func(ctx context.Context, p *reconcilePass) error {
		return p.reconcileOrphans(ctx, true)
	})
}

func (c *Controller) orphanDue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.now().Before(c.nextOrphanAt)
}

func (c *Controller) orphanProviderDue(provID, configRev int64, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.orphanState[provID]
	if !ok {
		return !now.Before(c.orphanInitAt.Add(c.cfg.OrphanInterval))
	}
	if st.failStreak > 0 && st.configRevision != configRev {
		return true
	}
	return !now.Before(st.nextAt)
}

func (c *Controller) recordOrphanProviderSuccess(provID, configRev int64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.orphanState[provID] = orphanProviderState{
		nextAt:         now.Add(c.cfg.OrphanInterval),
		failStreak:     0,
		configRevision: configRev,
	}
}

func (c *Controller) recordOrphanProviderFailure(provID, configRev int64, now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.orphanState[provID]
	streak := prev.failStreak + 1
	if prev.configRevision != configRev {
		streak = 1
	}
	base := min(defaultOrphanRetryBase, c.cfg.OrphanInterval)
	maxBackoff := max(maxOrphanRetryBackoff, c.cfg.OrphanInterval)
	shift := min(streak-1, maxCooldownShift)
	backoff := min(base<<shift, maxBackoff)
	nextAt := now.Add(backoff)
	c.orphanState[provID] = orphanProviderState{
		nextAt:         nextAt,
		failStreak:     streak,
		configRevision: configRev,
	}
	return nextAt
}

func (c *Controller) finalizeOrphanSchedule(liveIDs map[int64]bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.orphanState {
		if !liveIDs[id] {
			delete(c.orphanState, id)
		}
	}
	if len(liveIDs) == 0 {
		c.nextOrphanAt = now.Add(c.cfg.OrphanInterval)
		return
	}
	var earliest time.Time
	for id := range liveIDs {
		t := c.orphanInitAt.Add(c.cfg.OrphanInterval)
		if st, ok := c.orphanState[id]; ok {
			t = st.nextAt
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	c.nextOrphanAt = earliest
}

type providerMaps struct {
	providers []CloudProvider
	templates []CloudTemplate
	provByID  map[int64]CloudProvider
	tplByID   map[int64]CloudTemplate
}

func (p *reconcilePass) loadConfigMaps(ctx context.Context) (*providerMaps, error) {
	if p.cfgMaps != nil {
		return p.cfgMaps, nil
	}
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
	p.cfgMaps = m
	return m, nil
}

func (p *reconcilePass) listProviders(ctx context.Context) ([]CloudProvider, error) {
	if p.cfgMaps != nil {
		return p.cfgMaps.providers, nil
	}
	return p.store.ListProviders(ctx)
}

func (p *reconcilePass) listActiveInstances(ctx context.Context) ([]CloudInstance, error) {
	if p.activeValid {
		return p.activeInstances, nil
	}
	active, err := p.store.ListActiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	p.activeInstances = active
	p.activeValid = true
	return active, nil
}

func (p *reconcilePass) listNonTerminalCacheDisks(ctx context.Context) ([]CloudCacheDisk, error) {
	if p.disksValid {
		return p.nonTerminalDisks, nil
	}
	disks, err := p.store.ListNonTerminalCacheDisks(ctx)
	if err != nil {
		return nil, err
	}
	p.nonTerminalDisks = disks
	p.disksValid = true
	return disks, nil
}

func (p *reconcilePass) listDeletingCacheDisks(ctx context.Context) ([]CloudCacheDisk, error) {
	if !p.disksValid {
		return p.store.ListDeletingCacheDisks(ctx)
	}
	var deleting []CloudCacheDisk
	for _, d := range p.nonTerminalDisks {
		if d.State == CacheDiskDeleting {
			deleting = append(deleting, d)
		}
	}
	return deleting, nil
}

func (p *reconcilePass) listIdleCacheDisks(ctx context.Context, now time.Time) ([]CloudCacheDisk, error) {
	if !p.disksValid {
		return p.store.ListIdleCacheDisks(ctx, now)
	}
	if now.IsZero() {
		now = time.Now()
	}
	var idle []CloudCacheDisk
	for _, d := range p.nonTerminalDisks {
		if d.State == CacheDiskIdle && (d.CooldownUntil == nil || !d.CooldownUntil.After(now)) {
			idle = append(idle, d)
		}
	}
	slices.SortFunc(idle, func(a, b CloudCacheDisk) int {
		if !a.LastUsedAt.Equal(b.LastUsedAt) {
			if a.LastUsedAt.After(b.LastUsedAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.ID, a.ID)
	})
	return idle, nil
}

func (p *reconcilePass) invalidateConfigMaps() { p.cfgMaps = nil }

func (p *reconcilePass) invalidateInstances() {
	p.activeInstances = nil
	p.activeValid = false
}

func (p *reconcilePass) invalidateDisks() {
	p.nonTerminalDisks = nil
	p.disksValid = false
}

func (p *reconcilePass) invalidateAfterCloudIO() {
	p.invalidateConfigMaps()
	p.invalidateInstances()
	p.invalidateDisks()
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

func (p *reconcilePass) reconcileOrphans(ctx context.Context, force bool) error {
	now := p.c.now()
	providers, err := p.listProviders(ctx)
	if err != nil {
		return err
	}
	if len(providers) == 0 {
		p.c.finalizeOrphanSchedule(nil, now)
		return nil
	}
	active, err := p.listActiveInstances(ctx)
	if err != nil {
		return err
	}
	nonTerminalDisks, err := p.listNonTerminalCacheDisks(ctx)
	if err != nil {
		return err
	}
	activeNames := make(map[string]struct{}, len(active))
	trackedProviders := make(map[int64]bool, len(active)+len(nonTerminalDisks))
	for _, inst := range active {
		activeNames[inst.Name] = struct{}{}
		trackedProviders[inst.ProviderID] = true
	}
	activeDiskNames := make(map[string]struct{}, len(nonTerminalDisks))
	for _, d := range nonTerminalDisks {
		activeDiskNames[d.Name] = struct{}{}
		trackedProviders[d.ProviderID] = true
	}
	liveIDs := make(map[int64]bool, len(providers))
	var errs []error
	for _, prov := range providers {
		liveIDs[prov.ID] = true
		if !force && !p.c.orphanProviderDue(prov.ID, prov.ConfigRevision, now) {
			continue
		}
		cloudProv, err := p.openProvider(ctx, prov)
		if err != nil {
			if !prov.Enabled && !trackedProviders[prov.ID] {
				p.c.log.Warn("孤儿对账跳过已停用且无活跃资源的异常云账号", "provider", prov.Name, "err", err)
				p.c.recordOrphanProviderSuccess(prov.ID, prov.ConfigRevision, now)
				continue
			}
			nextAt := p.c.recordOrphanProviderFailure(prov.ID, prov.ConfigRevision, now)
			p.c.log.Warn("孤儿对账跳过无法打开的云账号，进入账号级退避", "provider", prov.Name, "next_retry_at", nextAt, "err", err)
			errs = append(errs, fmt.Errorf("打开云账号 %s：%w", prov.Name, err))
			continue
		}
		clusterTag := p.c.providerClusterTag(prov)
		instErr := p.reconcileOrphanInstances(ctx, prov, cloudProv, clusterTag, activeNames, now)
		diskErr := p.reconcileOrphanDisks(ctx, prov, cloudProv, clusterTag, activeDiskNames, now)
		provErr := errors.Join(instErr, diskErr)
		if provErr != nil {
			if !prov.Enabled && !trackedProviders[prov.ID] && isOnlyAuthErrors(instErr, diskErr) {
				p.c.log.Warn("孤儿对账跳过已停用且鉴权失效的空云账号", "provider", prov.Name, "err", provErr)
				p.c.recordOrphanProviderSuccess(prov.ID, prov.ConfigRevision, now)
				continue
			}
			p.c.recordOrphanProviderFailure(prov.ID, prov.ConfigRevision, now)
			errs = append(errs, provErr)
			continue
		}
		p.c.recordOrphanProviderSuccess(prov.ID, prov.ConfigRevision, now)
	}
	p.c.finalizeOrphanSchedule(liveIDs, now)
	return errors.Join(errs...)
}

func isOnlyAuthErrors(errs ...error) bool {
	hasErr := false
	for _, err := range errs {
		if err == nil {
			continue
		}
		hasErr = true
		if !cloud.IsKind(err, cloud.ErrAuth) {
			return false
		}
	}
	return hasErr
}

func (p *reconcilePass) reconcileOrphanInstances(ctx context.Context, prov CloudProvider, cloudProv cloud.Provider, clusterTag string, activeNames map[string]struct{}, now time.Time) error {
	remotes, err := cloudProv.ListInstances(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		p.c.log.Warn("孤儿对账列举远端实例失败", "provider", prov.Name, "err", err)
		return fmt.Errorf("列举云账号 %s 远端实例：%w", prov.Name, err)
	}
	var errs []error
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
			errs = append(errs, fmt.Errorf("删除孤儿云实例 %s/%s：%w", prov.Name, remote.Name, delErr))
			continue
		}
		p.c.log.Warn("已清理孤儿云实例", "provider", prov.Name, "instance", remote.Name, "zone", remote.Zone, "created_at", remote.CreatedAt)
	}
	return errors.Join(errs...)
}

func (p *reconcilePass) reconcileOrphanDisks(ctx context.Context, prov CloudProvider, cloudProv cloud.Provider, clusterTag string, activeDiskNames map[string]struct{}, now time.Time) error {
	diskProv, ok := cloudProv.(cloud.CacheDiskProvider)
	if !ok {
		return nil
	}
	remotes, err := diskProv.ListDisks(ctx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		p.c.log.Warn("孤儿对账列举远端缓存数据盘失败", "provider", prov.Name, "err", err)
		return fmt.Errorf("列举云账号 %s 远端缓存数据盘：%w", prov.Name, err)
	}
	var errs []error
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
			errs = append(errs, fmt.Errorf("删除孤儿缓存数据盘 %s/%s：%w", prov.Name, remote.Name, delErr))
			continue
		}
		p.c.log.Warn("已清理孤儿缓存数据盘", "provider", prov.Name, "disk", remote.Name, "zone", remote.Zone, "created_at", remote.CreatedAt)
	}
	return errors.Join(errs...)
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
