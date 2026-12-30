package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// CloudTemplateDetail 是弹性模板的管理视图。
type CloudTemplateDetail struct {
	ID                        int64
	ProviderID                int64
	ProviderName              string
	ProviderKind              string
	Name                      string
	Pool                      string
	ScaleMode                 autoscale.ScaleMode
	Platforms                 []string
	Executors                 []string
	CPU                       float64
	MemoryBytes               int64
	MaxJobs                   int
	NominalCapacity           bool
	Spot                      bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         int
	Priority                  int
	MaxInstances              int
	QueueGraceSeconds         int
	IdleTimeoutSeconds        int
	FirstIdleTimeoutSeconds   int
	FastIdleTimeoutSeconds    int
	MaxLifetimeSeconds        int
	MachineType               string
	Image                     string
	DiskSizeGB                int64
	DiskType                  string
	CacheDiskEnabled          bool
	CacheDiskSizeGB           int
	CacheDiskType             string
	Zones                     []string
	ExternalIP                bool
	NetworkTier               string
	RunnerDownloadURL         string
	StartupExtra              string
	NetworkTags               []string
	CooldownUntil             *time.Time
	LastError                 string
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

// CreateCloudTemplateParams 是创建弹性模板的输入参数。
type CreateCloudTemplateParams struct {
	ProviderID                int64
	ProviderName              string
	Name                      string
	Pool                      string
	ScaleMode                 autoscale.ScaleMode
	Platforms                 []string
	Executors                 []string
	CPU                       float64
	MemoryBytes               int64
	MaxJobs                   *int
	NominalCapacity           bool
	Spot                      *bool
	HourlyCostUSD             float64
	OSLicensePerVCPUHourlyUSD float64
	DiskGBMonthlyUSD          float64
	EphemeralIPHourlyUSD      float64
	MinBillingSeconds         *int
	Priority                  *int
	MaxInstances              *int
	QueueGraceSeconds         *int
	IdleTimeoutSeconds        *int
	FirstIdleTimeoutSeconds   *int
	FastIdleTimeoutSeconds    *int
	MaxLifetimeSeconds        *int
	MachineType               string
	Image                     string
	DiskSizeGB                *int64
	DiskType                  string
	CacheDiskEnabled          bool
	CacheDiskSizeGB           *int
	CacheDiskType             string
	Zones                     []string
	ExternalIP                *bool
	NetworkTier               string
	RunnerDownloadURL         string
	StartupExtra              string
	NetworkTags               []string
}

// UpdateCloudTemplateParams 是更新弹性模板的输入参数（nil 字段保持原值）。
type UpdateCloudTemplateParams struct {
	ProviderID                *int64
	ProviderName              *string
	Name                      *string
	Pool                      *string
	ScaleMode                 *autoscale.ScaleMode
	Platforms                 []string
	SetPlatforms              bool
	Executors                 []string
	SetExecutors              bool
	CPU                       *float64
	MemoryBytes               *int64
	MaxJobs                   *int
	NominalCapacity           *bool
	Spot                      *bool
	HourlyCostUSD             *float64
	OSLicensePerVCPUHourlyUSD *float64
	DiskGBMonthlyUSD          *float64
	EphemeralIPHourlyUSD      *float64
	MinBillingSeconds         *int
	Priority                  *int
	MaxInstances              *int
	QueueGraceSeconds         *int
	IdleTimeoutSeconds        *int
	FirstIdleTimeoutSeconds   *int
	FastIdleTimeoutSeconds    *int
	MaxLifetimeSeconds        *int
	MachineType               *string
	Image                     *string
	DiskSizeGB                *int64
	DiskType                  *string
	CacheDiskEnabled          *bool
	CacheDiskSizeGB           *int
	CacheDiskType             *string
	Zones                     []string
	SetZones                  bool
	ExternalIP                *bool
	NetworkTier               *string
	RunnerDownloadURL         *string
	StartupExtra              *string
	NetworkTags               []string
	SetNetworkTags            bool
}

func toCloudTemplateDetail(tpl autoscale.CloudTemplate, prov autoscale.CloudProvider) CloudTemplateDetail {
	var cfg gcp.TemplateConfig
	if len(tpl.ProviderConfig) > 0 {
		_ = json.Unmarshal(tpl.ProviderConfig, &cfg)
	}
	platforms := slices.Clone(tpl.Platforms)
	if platforms == nil {
		platforms = []string{}
	}
	executors := slices.Clone(tpl.Executors)
	if executors == nil {
		executors = []string{}
	}
	zones := slices.Clone(cfg.Zones)
	if zones == nil {
		zones = []string{}
	}
	tags := slices.Clone(cfg.NetworkTags)
	if tags == nil {
		tags = []string{}
	}
	return CloudTemplateDetail{
		ID:                        tpl.ID,
		ProviderID:                tpl.ProviderID,
		ProviderName:              prov.Name,
		ProviderKind:              prov.Kind,
		Name:                      tpl.Name,
		Pool:                      tpl.Pool,
		ScaleMode:                 tpl.ScaleMode,
		Platforms:                 platforms,
		Executors:                 executors,
		CPU:                       tpl.CPU,
		MemoryBytes:               tpl.MemoryBytes,
		MaxJobs:                   tpl.MaxJobs,
		NominalCapacity:           tpl.NominalCapacity,
		Spot:                      tpl.Spot,
		HourlyCostUSD:             tpl.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: tpl.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          tpl.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      tpl.EphemeralIPHourlyUSD,
		MinBillingSeconds:         tpl.MinBillingSeconds,
		Priority:                  tpl.Priority,
		MaxInstances:              tpl.MaxInstances,
		QueueGraceSeconds:         tpl.QueueGraceSeconds,
		IdleTimeoutSeconds:        tpl.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds:   tpl.FirstIdleTimeoutSeconds,
		FastIdleTimeoutSeconds:    tpl.FastIdleTimeoutSeconds,
		MaxLifetimeSeconds:        tpl.MaxLifetimeSeconds,
		MachineType:               cfg.MachineType,
		Image:                     cfg.Image,
		DiskSizeGB:                cfg.DiskSizeGB,
		DiskType:                  cfg.DiskType,
		CacheDiskEnabled:          tpl.CacheDiskEnabled,
		CacheDiskSizeGB:           tpl.CacheDiskSizeGB,
		CacheDiskType:             cfg.CacheDiskType,
		Zones:                     zones,
		ExternalIP:                cfg.HasExternalIP(),
		NetworkTier:               cfg.EffectiveNetworkTier(),
		RunnerDownloadURL:         cfg.RunnerDownloadURL,
		StartupExtra:              cfg.StartupExtra,
		NetworkTags:               tags,
		CooldownUntil:             tpl.CooldownUntil,
		LastError:                 tpl.LastError,
		CreatedAt:                 tpl.CreatedAt,
		UpdatedAt:                 tpl.UpdatedAt,
	}
}

func templateActiveDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 台活跃弹性实例，请先将模板切换为 off 并等待或手动终止后再删除", name, count))
}

func templateActiveCacheDisksDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 块未释放缓存数据盘，请先执行 kiln cloud disk list --template %s 查看并通过 kiln cloud disk delete <盘名> 清理后再删除", name, count, name))
}

func templateUnbilledDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 条未结算的弹性实例记录，请等待月度账本结算后再删除", name, count))
}

func templateActiveProviderChangeError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 台活跃弹性实例，存在活跃实例时禁止切换所属云账号，请先将模板切换为 off 并等待或手动终止后再修改", name, count))
}

func templateActiveCacheDisksProviderChangeError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 块未释放缓存数据盘，存在未释放缓存盘时禁止切换所属云账号，请先执行 kiln cloud disk list --template %s 查看并通过 kiln cloud disk delete <盘名> 清理后再修改", name, count, name))
}

func (s *Service) resolveTemplate(ctx context.Context, id int64, name string) (*autoscale.CloudTemplate, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if id <= 0 && name == "" {
		return nil, invalid(errors.New("需要提供模板 ID 或名称"))
	}
	var (
		tpl *autoscale.CloudTemplate
		err error
	)
	if id > 0 {
		tpl, err = s.autoscale.GetTemplate(ctx, id)
	} else {
		tpl, err = s.autoscale.GetTemplateByName(ctx, name)
	}
	if errors.Is(err, autoscale.ErrNotFound) {
		if id > 0 {
			return nil, notFound("模板 #%d 不存在", id)
		}
		return nil, notFound("模板 %s 不存在", name)
	}
	return tpl, err
}

// ListCloudTemplates 列出全部或指定云账号下的弹性模板。
func (s *Service) ListCloudTemplates(ctx context.Context, providerID int64, providerName string) ([]CloudTemplateDetail, error) {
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
	filterID := providerID
	if filterID <= 0 && strings.TrimSpace(providerName) != "" {
		prov, err := s.resolveProvider(ctx, 0, providerName)
		if err != nil {
			return nil, err
		}
		filterID = prov.ID
	}
	var templates []autoscale.CloudTemplate
	if filterID > 0 {
		templates, err = s.autoscale.ListTemplatesByProvider(ctx, filterID)
	} else {
		templates, err = s.autoscale.ListTemplates(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]CloudTemplateDetail, 0, len(templates))
	for _, tpl := range templates {
		out = append(out, toCloudTemplateDetail(tpl, provByID[tpl.ProviderID]))
	}
	return out, nil
}

// GetCloudTemplate 按 ID 或名称返回单个弹性模板。
func (s *Service) GetCloudTemplate(ctx context.Context, id int64, name string) (*CloudTemplateDetail, error) {
	tpl, err := s.resolveTemplate(ctx, id, name)
	if err != nil {
		return nil, err
	}
	prov, _ := s.autoscale.GetProvider(ctx, tpl.ProviderID)
	var provVal autoscale.CloudProvider
	if prov != nil {
		provVal = *prov
	}
	detail := toCloudTemplateDetail(*tpl, provVal)
	return &detail, nil
}

// CreateCloudTemplate 校验并创建弹性规格模板。
func (s *Service) CreateCloudTemplate(ctx context.Context, params CreateCloudTemplateParams, actor string) (*CloudTemplateDetail, error) {
	prov, err := s.resolveProvider(ctx, params.ProviderID, params.ProviderName)
	if err != nil {
		return nil, err
	}
	drv, err := s.cloudDriver(prov.Kind)
	if err != nil {
		return nil, err
	}
	pool := cmp.Or(strings.TrimSpace(params.Pool), store.DefaultPool)
	mode := params.ScaleMode
	if mode == "" {
		mode = autoscale.ScaleModeAuto
	}
	maxJobs := DefaultTemplateMaxJobs
	if params.MaxJobs != nil {
		maxJobs = *params.MaxJobs
	}
	spot := true
	if params.Spot != nil {
		spot = *params.Spot
	}
	priority := DefaultTemplatePriority
	if params.Priority != nil {
		priority = *params.Priority
	}
	maxInst := DefaultTemplateMaxInstances
	if params.MaxInstances != nil {
		maxInst = *params.MaxInstances
	}
	queueGrace := DefaultTemplateQueueGraceSec
	if params.QueueGraceSeconds != nil {
		queueGrace = *params.QueueGraceSeconds
	}
	idleSec := DefaultTemplateIdleTimeoutSec
	if params.IdleTimeoutSeconds != nil {
		idleSec = *params.IdleTimeoutSeconds
	}
	firstIdleSec := DefaultTemplateFirstIdleSec
	if params.FirstIdleTimeoutSeconds != nil {
		firstIdleSec = *params.FirstIdleTimeoutSeconds
	}
	maxLifeSec := DefaultTemplateMaxLifetimeSec
	if params.MaxLifetimeSeconds != nil {
		maxLifeSec = *params.MaxLifetimeSeconds
	}
	diskSizeGB := int64(DefaultTemplateDiskSizeGB)
	if params.DiskSizeGB != nil && *params.DiskSizeGB != 0 {
		diskSizeGB = *params.DiskSizeGB
	}
	diskType := cmp.Or(strings.TrimSpace(params.DiskType), DefaultTemplateDiskType)
	externalIP := true
	if params.ExternalIP != nil {
		externalIP = *params.ExternalIP
	}
	cacheDiskSizeGB := 0
	if params.CacheDiskSizeGB != nil {
		cacheDiskSizeGB = *params.CacheDiskSizeGB
	} else if params.CacheDiskEnabled {
		cacheDiskSizeGB = DefaultTemplateCacheDiskSizeGB
	}

	platforms := cleanStringList(params.Platforms)
	var fastIdleSec int
	if params.FastIdleTimeoutSeconds != nil {
		fastIdleSec = *params.FastIdleTimeoutSeconds
	} else {
		fastIdleSec = defaultFastIdleTimeoutSec(platforms, idleSec)
	}
	networkTier, err := normalizeNetworkTier(params.NetworkTier)
	if err != nil {
		return nil, err
	}
	minBillingSec := DefaultTemplateMinBillingSec
	if params.MinBillingSeconds != nil {
		minBillingSec = *params.MinBillingSeconds
	}

	in := autoscale.TemplateInput{
		ProviderID:                prov.ID,
		Name:                      strings.TrimSpace(params.Name),
		Pool:                      pool,
		ScaleMode:                 mode,
		Platforms:                 platforms,
		Executors:                 cleanStringList(params.Executors),
		CPU:                       params.CPU,
		MemoryBytes:               params.MemoryBytes,
		MaxJobs:                   maxJobs,
		NominalCapacity:           params.NominalCapacity,
		Spot:                      spot,
		HourlyCostUSD:             params.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: params.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          params.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      params.EphemeralIPHourlyUSD,
		MinBillingSeconds:         minBillingSec,
		Priority:                  priority,
		MaxInstances:              maxInst,
		QueueGraceSeconds:         queueGrace,
		IdleTimeoutSeconds:        idleSec,
		FirstIdleTimeoutSeconds:   firstIdleSec,
		FastIdleTimeoutSeconds:    fastIdleSec,
		MaxLifetimeSeconds:        maxLifeSec,
		CacheDiskEnabled:          params.CacheDiskEnabled,
		CacheDiskSizeGB:           cacheDiskSizeGB,
	}
	if err := validateTemplateFields(in); err != nil {
		return nil, err
	}

	tplCfg := gcp.TemplateConfig{
		MachineType:       strings.TrimSpace(params.MachineType),
		Image:             strings.TrimSpace(params.Image),
		DiskSizeGB:        diskSizeGB,
		DiskType:          diskType,
		CacheDiskType:     params.CacheDiskType,
		Zones:             cleanStringList(params.Zones),
		ExternalIP:        new(externalIP),
		NetworkTier:       networkTier,
		RunnerDownloadURL: strings.TrimSpace(params.RunnerDownloadURL),
		StartupExtra:      params.StartupExtra,
		NetworkTags:       cleanStringList(params.NetworkTags),
	}
	cfgJSON, err := validateAndNormalizeTemplateConfig(prov.Kind, drv, tplCfg)
	if err != nil {
		return nil, err
	}
	in.ProviderConfig = cfgJSON

	var tpl *autoscale.CloudTemplate
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		created, qerr := s.autoscale.WithTx(tx).CreateTemplate(ctx, in)
		if qerr != nil {
			return qerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.template.create", map[string]any{
			"id": created.ID, "name": created.Name, "provider_id": created.ProviderID, "scale_mode": string(created.ScaleMode),
			"nominal_capacity":   created.NominalCapacity,
			"cache_disk_enabled": created.CacheDiskEnabled, "cache_disk_size_gb": created.CacheDiskSizeGB,
			"fast_idle_timeout_seconds": created.FastIdleTimeoutSeconds, "network_tier": networkTier,
		}); aerr != nil {
			return aerr
		}
		tpl = created
		return nil
	})
	if err != nil {
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "模板", Name: in.Name})
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudTemplateDetail(*tpl, *prov)
	return &detail, nil
}

// UpdateCloudTemplate 更新弹性模板，未指定的字段保留原值。
func (s *Service) UpdateCloudTemplate(ctx context.Context, id int64, targetName string, params UpdateCloudTemplateParams, actor string) (*CloudTemplateDetail, error) {
	existing, err := s.resolveTemplate(ctx, id, targetName)
	if err != nil {
		return nil, err
	}

	provID := existing.ProviderID
	var provName string
	if params.ProviderID != nil {
		provID = *params.ProviderID
	}
	if params.ProviderName != nil && strings.TrimSpace(*params.ProviderName) != "" {
		provName = strings.TrimSpace(*params.ProviderName)
		if params.ProviderID == nil {
			provID = 0
		}
	}
	prov, err := s.resolveProvider(ctx, provID, provName)
	if err != nil {
		return nil, err
	}
	drv, err := s.cloudDriver(prov.Kind)
	if err != nil {
		return nil, err
	}

	in := autoscale.TemplateInput{
		ProviderID:                prov.ID,
		Name:                      existing.Name,
		Pool:                      existing.Pool,
		ScaleMode:                 existing.ScaleMode,
		Platforms:                 slices.Clone(existing.Platforms),
		Executors:                 slices.Clone(existing.Executors),
		CPU:                       existing.CPU,
		MemoryBytes:               existing.MemoryBytes,
		MaxJobs:                   existing.MaxJobs,
		NominalCapacity:           existing.NominalCapacity,
		Spot:                      existing.Spot,
		HourlyCostUSD:             existing.HourlyCostUSD,
		OSLicensePerVCPUHourlyUSD: existing.OSLicensePerVCPUHourlyUSD,
		DiskGBMonthlyUSD:          existing.DiskGBMonthlyUSD,
		EphemeralIPHourlyUSD:      existing.EphemeralIPHourlyUSD,
		MinBillingSeconds:         existing.MinBillingSeconds,
		Priority:                  existing.Priority,
		MaxInstances:              existing.MaxInstances,
		QueueGraceSeconds:         existing.QueueGraceSeconds,
		IdleTimeoutSeconds:        existing.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds:   existing.FirstIdleTimeoutSeconds,
		FastIdleTimeoutSeconds:    existing.FastIdleTimeoutSeconds,
		MaxLifetimeSeconds:        existing.MaxLifetimeSeconds,
		CacheDiskEnabled:          existing.CacheDiskEnabled,
		CacheDiskSizeGB:           existing.CacheDiskSizeGB,
	}
	applyTemplateInputPatch(&in, params)
	if err := validateTemplateFields(in); err != nil {
		return nil, err
	}

	var tplCfg gcp.TemplateConfig
	if len(existing.ProviderConfig) > 0 {
		_ = json.Unmarshal(existing.ProviderConfig, &tplCfg)
	}
	if err := applyTemplateConfigPatch(&tplCfg, params); err != nil {
		return nil, err
	}
	cfgJSON, err := validateAndNormalizeTemplateConfig(prov.Kind, drv, tplCfg)
	if err != nil {
		return nil, err
	}
	in.ProviderConfig = cfgJSON

	providerChanged := prov.ID != existing.ProviderID
	var tpl *autoscale.CloudTemplate
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		updated, qerr := s.autoscale.WithTx(tx).UpdateTemplateGuarded(ctx, existing.ID, in, providerChanged)
		if qerr != nil {
			return qerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.template.update", map[string]any{
			"id": updated.ID, "name": updated.Name, "provider_id": updated.ProviderID, "scale_mode": string(updated.ScaleMode),
			"nominal_capacity":   updated.NominalCapacity,
			"cache_disk_enabled": updated.CacheDiskEnabled, "cache_disk_size_gb": updated.CacheDiskSizeGB,
			"fast_idle_timeout_seconds": updated.FastIdleTimeoutSeconds, "network_tier": tplCfg.EffectiveNetworkTier(),
		}); aerr != nil {
			return aerr
		}
		tpl = updated
		return nil
	})
	if err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, templateActiveProviderChangeError(existing.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, templateActiveCacheDisksProviderChangeError(existing.Name, derr.Count)
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("模板 #%d 不存在", existing.ID)
		}
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "模板", Name: in.Name})
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudTemplateDetail(*tpl, *prov)
	return &detail, nil
}

// SetCloudTemplateScaleMode 切换弹性模板的扩容策略。
func (s *Service) SetCloudTemplateScaleMode(ctx context.Context, id int64, name string, mode autoscale.ScaleMode, actor string) (*CloudTemplateDetail, error) {
	if !ValidScaleMode(mode) {
		return nil, invalid(errors.New("扩容模式必须是 off、missing_only 或 auto"))
	}
	existing, err := s.resolveTemplate(ctx, id, name)
	if err != nil {
		return nil, err
	}
	var refreshed *autoscale.CloudTemplate
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.SetTemplateScaleMode(ctx, existing.ID, mode); qerr != nil {
			return qerr
		}
		got, gerr := as.GetTemplate(ctx, existing.ID)
		if gerr != nil {
			return gerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.template.mode", map[string]any{
			"id": got.ID, "name": got.Name, "scale_mode": string(mode),
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		return nil, err
	}
	prov, _ := s.autoscale.GetProvider(ctx, refreshed.ProviderID)
	var provVal autoscale.CloudProvider
	if prov != nil {
		provVal = *prov
	}
	s.kickAll()
	detail := toCloudTemplateDetail(*refreshed, provVal)
	return &detail, nil
}

// DeleteCloudTemplate 在事务行锁下校验无活跃实例、未释放缓存盘与未结算记录后删除弹性模板。
func (s *Service) DeleteCloudTemplate(ctx context.Context, id int64, name string, actor string) (*CloudTemplateDetail, error) {
	target, err := s.resolveTemplate(ctx, id, name)
	if err != nil {
		return nil, err
	}
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if qerr := s.autoscale.WithTx(tx).DeleteTemplateGuarded(ctx, target.ID); qerr != nil {
			return qerr
		}
		return store.Audit(ctx, tx, actor, "autoscaling.template.delete", map[string]any{"id": target.ID, "name": target.Name})
	}); err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, templateActiveDeleteError(target.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, templateActiveCacheDisksDeleteError(target.Name, derr.Count)
		}
		if uerr, ok := errors.AsType[*autoscale.UnbilledInstancesError](err); ok {
			return nil, templateUnbilledDeleteError(target.Name, uerr.Count)
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("模板 #%d 不存在", target.ID)
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudTemplateDetail(*target, autoscale.CloudProvider{})
	return &detail, nil
}
