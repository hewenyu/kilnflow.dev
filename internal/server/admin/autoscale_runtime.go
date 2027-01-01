package admin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// CloudOIDCInfo 描述 Server 自托管 OIDC Issuer 状态与已发布公钥信息（不含私钥）。
type CloudOIDCInfo struct {
	IssuerURI     string
	JWKSURI       string
	HTTPSReady    bool
	Initialized   bool
	ActiveKid     string
	SubjectPrefix string
	JWKSJSON      string
	Keys          []oidc.KeyMeta
}

// CloudInstanceDetail 是弹性实例的管理视图。
type CloudInstanceDetail struct {
	ID                int64
	ProviderID        int64
	ProviderName      string
	ProviderKind      string
	TemplateID        int64
	TemplateName      string
	Name              string
	Zone              string
	ProviderRef       string
	RunnerID          *int64
	CacheDiskID       *int64
	CacheDiskName     string
	State             autoscale.InstanceState
	Spot              bool
	HourlyCostUSD     float64
	TriggerReason     string
	TerminationReason string
	JobsExecuted      int
	CreatedAt         time.Time
	BootedAt          *time.Time
	TerminatedAt      *time.Time
	ZoneFallbackNote  string
	LastError         string
}

// CloudCacheDiskDetail 是缓存数据盘的管理视图。
type CloudCacheDiskDetail struct {
	ID                   int64
	ProviderID           int64
	ProviderName         string
	ProviderKind         string
	TemplateID           int64
	TemplateName         string
	Name                 string
	Zone                 string
	ProviderRef          string
	SizeGB               int
	DiskType             string
	ArchKey              string
	State                autoscale.CacheDiskState
	AttachedInstanceID   *int64
	AttachedInstanceName string
	BootFailures         int
	CooldownUntil        *time.Time
	LastUsedAt           time.Time
	CreatedAt            time.Time
	DeletedAt            *time.Time
	DeletionReason       string
	ErrorKind            string
	LastError            string
}

// CloudUsageSummary 是月度用量明细与当月聚合摘要。
type CloudUsageSummary struct {
	MonthlyUsage []autoscale.MonthlyUsage
	CurrentMonth CloudMonthSummary
}

func toCloudInstanceDetail(inst autoscale.CloudInstance, prov autoscale.CloudProvider, tpl autoscale.CloudTemplate) CloudInstanceDetail {
	return CloudInstanceDetail{
		ID:                inst.ID,
		ProviderID:        inst.ProviderID,
		ProviderName:      prov.Name,
		ProviderKind:      prov.Kind,
		TemplateID:        inst.TemplateID,
		TemplateName:      tpl.Name,
		Name:              inst.Name,
		Zone:              inst.Zone,
		ProviderRef:       inst.ProviderRef,
		RunnerID:          inst.RunnerID,
		CacheDiskID:       inst.CacheDiskID,
		CacheDiskName:     inst.CacheDiskName,
		State:             inst.State,
		Spot:              inst.Spot,
		HourlyCostUSD:     inst.HourlyCostUSD,
		TriggerReason:     inst.TriggerReason,
		TerminationReason: inst.TerminationReason,
		JobsExecuted:      inst.JobsExecuted,
		CreatedAt:         inst.CreatedAt,
		BootedAt:          inst.BootedAt,
		TerminatedAt:      inst.TerminatedAt,
		ZoneFallbackNote:  inst.ZoneFallbackNote,
		LastError:         inst.LastError,
	}
}

func isNormalDiskRetirementReason(reason string) bool {
	switch reason {
	case autoscale.DiskDeletionPoolCap,
		autoscale.DiskDeletionAccountBudget,
		autoscale.DiskDeletionGlobalBudget,
		autoscale.DiskDeletionIdleExpired,
		autoscale.DiskDeletionConfigMismatch,
		autoscale.DiskDeletionManual:
		return true
	default:
		return false
	}
}

func looksLikeLegacyVMCreateError(lastErr string) bool {
	lower := strings.ToLower(lastErr)
	for _, kw := range []string{"stockout", "resource_pool_exhausted", "quota", "insufficient", "创建实例", "配额", "缺货"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func looksLikeLegacyRetirementProse(lastErr string) bool {
	for _, kw := range []string{"管理员手动删除", "超出缓存盘池数量上限", "闲置", "过期", "配置不匹配", "配置已变更"} {
		if strings.Contains(lastErr, kw) {
			return true
		}
	}
	return false
}

// classifyCacheDiskErrorKind 对缓存数据盘状态做确定性故障分类（兼容新字段与历史遗留文本）：
// ""（正常）| "retired"（正常生命周期淘汰）| "create_failed"（建机失败未建盘）| "disk_fault"（真实盘故障）。
func classifyCacheDiskErrorKind(d autoscale.CloudCacheDisk) string {
	reason := strings.TrimSpace(d.DeletionReason)
	lastErr := strings.TrimSpace(d.LastError)
	if reason == autoscale.DiskDeletionCreateFailed || (d.State == autoscale.CacheDiskFailed && strings.TrimSpace(d.ProviderRef) == "") {
		return CacheDiskErrorCreateFailed
	}
	if reason == autoscale.DiskDeletionToxic {
		return CacheDiskErrorDiskFault
	}
	if lastErr != "" {
		if d.State == autoscale.CacheDiskIdle && d.BootFailures == 0 && looksLikeLegacyVMCreateError(lastErr) {
			return CacheDiskErrorCreateFailed
		}
		if reason == "" && d.State == autoscale.CacheDiskFailed && looksLikeLegacyVMCreateError(lastErr) {
			return CacheDiskErrorCreateFailed
		}
		if reason == "" && (d.State == autoscale.CacheDiskDeleting || d.State == autoscale.CacheDiskDeleted) && looksLikeLegacyRetirementProse(lastErr) {
			return CacheDiskErrorRetired
		}
		return CacheDiskErrorDiskFault
	}
	if isNormalDiskRetirementReason(reason) {
		return CacheDiskErrorRetired
	}
	if d.State == autoscale.CacheDiskFailed {
		return CacheDiskErrorDiskFault
	}
	return ""
}

func toCloudCacheDiskDetail(
	d autoscale.CloudCacheDisk,
	prov autoscale.CloudProvider,
	tpl autoscale.CloudTemplate,
	attachedInstanceName string,
) CloudCacheDiskDetail {
	return CloudCacheDiskDetail{
		ID:                   d.ID,
		ProviderID:           d.ProviderID,
		ProviderName:         prov.Name,
		ProviderKind:         prov.Kind,
		TemplateID:           d.TemplateID,
		TemplateName:         tpl.Name,
		Name:                 d.Name,
		Zone:                 d.Zone,
		ProviderRef:          d.ProviderRef,
		SizeGB:               d.SizeGB,
		DiskType:             d.DiskType,
		ArchKey:              d.ArchKey,
		State:                d.State,
		AttachedInstanceID:   d.AttachedInstanceID,
		AttachedInstanceName: attachedInstanceName,
		BootFailures:         d.BootFailures,
		CooldownUntil:        d.CooldownUntil,
		LastUsedAt:           d.LastUsedAt,
		CreatedAt:            d.CreatedAt,
		DeletedAt:            d.DeletedAt,
		DeletionReason:       d.DeletionReason,
		ErrorKind:            classifyCacheDiskErrorKind(d),
		LastError:            d.LastError,
	}
}

func buildMonthSummary(month string, active []autoscale.CloudInstance, usage []autoscale.MonthlyUsage) CloudMonthSummary {
	sum := CloudMonthSummary{Month: month}
	for _, inst := range active {
		sum.ActiveInstances++
		if inst.State == autoscale.InstanceCreating || inst.State == autoscale.InstanceBooting {
			sum.BootingInstances++
		}
	}
	for _, u := range usage {
		if u.Month != month {
			continue
		}
		sum.Launches += u.Launches
		sum.Preemptions += u.Preemptions
		sum.RuntimeSeconds += u.RuntimeSeconds
		sum.ExecSeconds += u.ExecSeconds
		sum.ComputeCostUSD += u.ComputeCostUSD
		sum.LicenseCostUSD += u.LicenseCostUSD
		sum.DiskCostUSD += u.DiskCostUSD
		sum.IPCostUSD += u.IPCostUSD
		sum.EstimatedCostUSD += u.EstimatedCostUSD
	}
	return sum
}

// ListCloudInstances 查询活跃或近期弹性云实例。
func (s *Service) ListCloudInstances(ctx context.Context, activeOnly bool, limit int) ([]CloudInstanceDetail, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	providers, err := s.autoscale.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	provByID := make(map[int64]autoscale.CloudProvider, len(providers))
	for _, p := range providers {
		provByID[p.ID] = p
	}
	templates, err := s.autoscale.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	tplByID := make(map[int64]autoscale.CloudTemplate, len(templates))
	for _, t := range templates {
		tplByID[t.ID] = t
	}

	var instances []autoscale.CloudInstance
	if activeOnly {
		instances, err = s.autoscale.ListActiveInstances(ctx)
	} else {
		if limit <= 0 {
			limit = defaultCloudInstanceLimit
		} else if limit > maxCloudInstanceLimit {
			limit = maxCloudInstanceLimit
		}
		instances, err = s.autoscale.ListRecentInstances(ctx, limit)
	}
	if err != nil {
		return nil, err
	}
	out := make([]CloudInstanceDetail, 0, len(instances))
	for _, inst := range instances {
		out = append(out, toCloudInstanceDetail(inst, provByID[inst.ProviderID], tplByID[inst.TemplateID]))
	}
	return out, nil
}

// TerminateCloudInstance 手动排空并终止一台弹性云实例及其关联 Runner。
func (s *Service) TerminateCloudInstance(ctx context.Context, id int64, name string, actor string) (*CloudInstanceDetail, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if id <= 0 && name == "" {
		return nil, invalid(errors.New("需要提供实例 ID 或名称"))
	}
	var (
		inst *autoscale.CloudInstance
		err  error
	)
	if id > 0 {
		inst, err = s.autoscale.GetInstance(ctx, id)
	} else {
		inst, err = s.autoscale.GetInstanceByName(ctx, name)
	}
	if errors.Is(err, autoscale.ErrNotFound) {
		if id > 0 {
			return nil, notFound("弹性实例 #%d 不存在", id)
		}
		return nil, notFound("弹性实例 %s 不存在", name)
	}
	if err != nil {
		return nil, err
	}
	var refreshed *autoscale.CloudInstance
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.DrainInstanceAndRunner(ctx, inst.ID, "manual"); qerr != nil {
			return qerr
		}
		got, gerr := as.GetInstance(ctx, inst.ID)
		if gerr != nil {
			got = inst
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.instance.terminate", map[string]any{
			"id": got.ID, "name": got.Name,
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		if errors.Is(err, autoscale.ErrInvalidTransition) {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("弹性实例 %s 当前状态为 %s，无法终止", inst.Name, inst.State))
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("弹性实例 #%d 不存在", inst.ID)
		}
		return nil, err
	}
	prov, _ := s.autoscale.GetProvider(ctx, refreshed.ProviderID)
	tpl, _ := s.autoscale.GetTemplate(ctx, refreshed.TemplateID)
	var provVal autoscale.CloudProvider
	var tplVal autoscale.CloudTemplate
	if prov != nil {
		provVal = *prov
	}
	if tpl != nil {
		tplVal = *tpl
	}
	s.kickAll()
	detail := toCloudInstanceDetail(*refreshed, provVal, tplVal)
	return &detail, nil
}

func (s *Service) enrichCacheDiskDetails(
	ctx context.Context,
	disks []autoscale.CloudCacheDisk,
	provByID map[int64]autoscale.CloudProvider,
	tplByID map[int64]autoscale.CloudTemplate,
	knownInstNames map[int64]string,
) ([]CloudCacheDiskDetail, error) {
	missingInstIDs := make([]int64, 0)
	seen := make(map[int64]bool)
	for _, d := range disks {
		if d.AttachedInstanceID == nil {
			continue
		}
		id := *d.AttachedInstanceID
		if _, ok := knownInstNames[id]; ok || seen[id] {
			continue
		}
		seen[id] = true
		missingInstIDs = append(missingInstIDs, id)
	}
	instNames := make(map[int64]string, len(knownInstNames)+len(missingInstIDs))
	maps.Copy(instNames, knownInstNames)
	if len(missingInstIDs) > 0 {
		rows, err := s.db.Query(ctx, `SELECT id, name FROM cloud_instances WHERE id = ANY($1)`, missingInstIDs)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				return nil, err
			}
			instNames[id] = name
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]CloudCacheDiskDetail, 0, len(disks))
	for _, d := range disks {
		instName := ""
		if d.AttachedInstanceID != nil {
			instName = instNames[*d.AttachedInstanceID]
		}
		out = append(out, toCloudCacheDiskDetail(d, provByID[d.ProviderID], tplByID[d.TemplateID], instName))
	}
	return out, nil
}

// ListCloudCacheDisks 查询缓存数据盘列表，支持按云账号与模板名称筛选及是否包含终态记录。
func (s *Service) ListCloudCacheDisks(ctx context.Context, includeTerminal bool, provider, template string, limit int) ([]CloudCacheDiskDetail, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultCloudCacheDiskLimit
	} else if limit > maxCloudCacheDiskLimit {
		limit = maxCloudCacheDiskLimit
	}
	providers, err := s.autoscale.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	provByID := make(map[int64]autoscale.CloudProvider, len(providers))
	provider = strings.TrimSpace(provider)
	var filterProviderID int64
	for _, p := range providers {
		provByID[p.ID] = p
		if provider != "" && p.Name == provider {
			filterProviderID = p.ID
		}
	}
	if provider != "" && filterProviderID == 0 {
		return nil, notFound("云账号 %s 不存在", provider)
	}
	templates, err := s.autoscale.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	tplByID := make(map[int64]autoscale.CloudTemplate, len(templates))
	template = strings.TrimSpace(template)
	var filterTemplateID int64
	for _, t := range templates {
		tplByID[t.ID] = t
		if template != "" && t.Name == template {
			filterTemplateID = t.ID
		}
	}
	if template != "" && filterTemplateID == 0 {
		return nil, notFound("模板 %s 不存在", template)
	}
	disks, err := s.autoscale.ListCacheDisksFiltered(ctx, filterProviderID, filterTemplateID, includeTerminal, limit)
	if err != nil {
		return nil, err
	}
	return s.enrichCacheDiskDetails(ctx, disks, provByID, tplByID, nil)
}

func (s *Service) deleteCacheDiskRejectError(ctx context.Context, disk *autoscale.CloudCacheDisk) error {
	switch disk.State {
	case autoscale.CacheDiskCreating, autoscale.CacheDiskAttached:
		instName := ""
		if disk.AttachedInstanceID != nil {
			if inst, err := s.autoscale.GetInstance(ctx, *disk.AttachedInstanceID); err == nil {
				instName = inst.Name
			}
		}
		if instName != "" {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("缓存数据盘 %s 当前状态为 %s，正绑定实例 %s，请先执行 kiln cloud instance terminate %s 终止实例后再删除", disk.Name, disk.State, instName, instName))
		}
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("缓存数据盘 %s 当前状态为 %s，正绑定运行中的实例，请先执行 kiln cloud instance terminate <实例名> 终止实例后再删除", disk.Name, disk.State))
	case autoscale.CacheDiskDeleted, autoscale.CacheDiskFailed:
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("缓存数据盘 %s 已处于终态 %s，无需再次删除", disk.Name, disk.State))
	default:
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("缓存数据盘 %s 当前状态为 %s，无法删除", disk.Name, disk.State))
	}
}

// DeleteCloudCacheDisk 标记闲置（或幂等 deleting）缓存数据盘待销毁，记录审计日志并唤醒控制器立即删除云盘。
func (s *Service) DeleteCloudCacheDisk(ctx context.Context, name string, actor string) (*CloudCacheDiskDetail, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, invalid(errors.New("需要提供缓存数据盘名称"))
	}
	disk, err := s.autoscale.GetCacheDiskByName(ctx, name)
	if errors.Is(err, autoscale.ErrNotFound) {
		return nil, notFound("缓存数据盘 %s 不存在", name)
	}
	if err != nil {
		return nil, err
	}
	var refreshed *autoscale.CloudCacheDisk
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.MarkCacheDiskDeleting(ctx, disk.ID, autoscale.DiskDeletionManual); qerr != nil {
			return qerr
		}
		got, gerr := as.GetCacheDisk(ctx, disk.ID)
		if gerr != nil {
			got = disk
		}
		if aerr := store.Audit(ctx, tx, actor, "cloud.cache_disk.delete", map[string]any{
			"id": got.ID, "name": got.Name,
			"provider_id": got.ProviderID, "template_id": got.TemplateID,
			"zone": got.Zone, "previous_state": string(disk.State),
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("缓存数据盘 %s 不存在", name)
		}
		if errors.Is(err, autoscale.ErrInvalidTransition) {
			cur, rerr := s.autoscale.GetCacheDisk(ctx, disk.ID)
			if rerr == nil {
				disk = cur
			}
			return nil, s.deleteCacheDiskRejectError(ctx, disk)
		}
		return nil, err
	}
	prov, _ := s.autoscale.GetProvider(ctx, refreshed.ProviderID)
	tpl, _ := s.autoscale.GetTemplate(ctx, refreshed.TemplateID)
	var provVal autoscale.CloudProvider
	var tplVal autoscale.CloudTemplate
	if prov != nil {
		provVal = *prov
	}
	if tpl != nil {
		tplVal = *tpl
	}
	s.kickAll()
	detail := toCloudCacheDiskDetail(*refreshed, provVal, tplVal, "")
	return &detail, nil
}

// GetCloudUsage 查询月度用量明细（month 为空表示全部月份）以及当月汇总。
func (s *Service) GetCloudUsage(ctx context.Context, month string) (*CloudUsageSummary, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	month = strings.TrimSpace(month)
	if month != "" {
		if _, err := time.Parse("2006-01", month); err != nil {
			return nil, invalid(fmt.Errorf("无效的月份格式 %q，需要 YYYY-MM", month))
		}
	}
	usage, err := s.autoscale.ListMonthlyUsage(ctx, month)
	if err != nil {
		return nil, err
	}
	curMonth := time.Now().UTC().Format("2006-01")
	curUsage := usage
	if month != "" && month != curMonth {
		curUsage, err = s.autoscale.ListMonthlyUsage(ctx, curMonth)
		if err != nil {
			return nil, err
		}
	}
	active, err := s.autoscale.ListActiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	return &CloudUsageSummary{
		MonthlyUsage: usage,
		CurrentMonth: buildMonthSummary(curMonth, active, curUsage),
	}, nil
}

func (s *Service) requireOIDC() error {
	if s.oidc == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("自托管 OIDC Issuer 未初始化"))
	}
	return nil
}

func (s *Service) buildCloudOIDCInfo(ctx context.Context, ensureKey bool) (*CloudOIDCInfo, error) {
	if err := s.requireOIDC(); err != nil {
		return nil, err
	}
	var jwksBytes []byte
	var err error
	if ensureKey {
		if err := s.requireMasterKey(); err != nil {
			return nil, err
		}
		jwksBytes, err = s.oidc.ExportJWKSJSON(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		jwksBytes, err = s.oidc.PublishedJWKSJSON(ctx)
		if err != nil {
			return nil, err
		}
	}
	st, err := s.oidc.Status(ctx)
	if err != nil {
		return nil, err
	}
	return &CloudOIDCInfo{
		IssuerURI:     st.IssuerURL,
		JWKSURI:       st.JWKSURL,
		HTTPSReady:    s.oidc.HTTPSReady(),
		Initialized:   st.Initialized,
		ActiveKid:     st.ActiveKid,
		SubjectPrefix: DefaultGCPOIDCSubjectPrefix,
		JWKSJSON:      string(jwksBytes),
		Keys:          st.Keys,
	}, nil
}

// GetCloudOIDCInfo 返回 Server 自托管 OIDC Issuer 的状态、端点地址与公钥；ensureKey 为 true 时按需生成密钥并导出 JWKS。
func (s *Service) GetCloudOIDCInfo(ctx context.Context, ensureKey bool) (*CloudOIDCInfo, error) {
	return s.buildCloudOIDCInfo(ctx, ensureKey)
}

// RotateCloudOIDCKey 轮换 Server OIDC 签名密钥（保留旧公钥于 retiring 重叠窗口）并同事务写审计日志。
func (s *Service) RotateCloudOIDCKey(ctx context.Context, actor string) (*CloudOIDCInfo, error) {
	if err := s.requireOIDC(); err != nil {
		return nil, err
	}
	if err := s.requireMasterKey(); err != nil {
		return nil, err
	}
	if _, err := s.oidc.RotateKeyWithTx(ctx, func(ctx context.Context, tx pgx.Tx, meta oidc.KeyMeta) error {
		return store.Audit(ctx, tx, actor, "autoscaling.oidc.rotate", map[string]any{
			"active_kid": meta.Kid, "alg": meta.Alg,
		})
	}); err != nil {
		return nil, err
	}
	return s.buildCloudOIDCInfo(ctx, false)
}
