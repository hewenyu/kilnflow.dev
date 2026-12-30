package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const (
	ProviderTestTimeout = 15 * time.Second

	DefaultProviderMaxInstances       = 5
	DefaultTemplateMaxJobs            = 1
	DefaultTemplatePriority           = 100
	DefaultTemplateMaxInstances       = 2
	DefaultTemplateQueueGraceSec      = 60
	DefaultTemplateIdleTimeoutSec     = 600
	DefaultTemplateFirstIdleSec       = 300
	DefaultTemplateFastIdleSec        = 60
	DefaultTemplateWindowsFastIdleSec = 30
	DefaultTemplateMaxLifetimeSec     = 21600
	DefaultTemplateDiskSizeGB         = 50
	DefaultTemplateDiskType           = "pd-balanced"
	DefaultTemplateCacheDiskSizeGB    = 60
	DefaultTemplateMinBillingSec      = autoscale.DefaultMinBillingSeconds

	DefaultReplayDays          = 14
	MinReplayDays              = 1
	MaxReplayDays              = 90
	MaxReplayScenarios         = 36
	defaultReplayGlobalMaxInst = 20

	MinIdleTimeoutSec          = 60
	MinFastIdleTimeoutSec      = 15
	MinMaxLifetimeSec          = 300
	MinTemplateCacheDiskSizeGB = 10
	MaxTemplateCacheDiskSizeGB = 65536

	// DefaultGCPOIDCSubjectPrefix 是 GCP WIF 默认的确定性 OIDC subject 前缀（<prefix><provider_name>）。
	DefaultGCPOIDCSubjectPrefix = "kiln:cloud:gcp:"

	defaultCloudInstanceLimit   = 100
	maxCloudInstanceLimit       = 500
	defaultCloudCacheDiskLimit  = 100
	maxCloudCacheDiskLimit      = 500
	manualCacheDiskDeleteReason = "管理员手动删除"
	pgErrUniqueViolation        = "23505"
)

// CloudDuplicateNameError 表示云账号或模板名称与已有记录冲突。
type CloudDuplicateNameError struct {
	Resource string
	Name     string
}

func (e *CloudDuplicateNameError) Error() string {
	return fmt.Sprintf("%s名称 %s 已存在", e.Resource, e.Name)
}

// AutoscaleStatus 描述弹性算力的全局开关状态、策略档位与当月摘要。
type AutoscaleStatus struct {
	Configured     bool
	GlobalEnabled  bool
	Policy         string
	SupportedKinds []string
	CurrentMonth   CloudMonthSummary
}

// ReplayAutoscaleParams 是离线历史负载回放的输入参数。
type ReplayAutoscaleParams struct {
	Days            int
	Policies        []string
	FastIdleSeconds []int
}

// AutoscaleOverview 汇总弹性算力管理页所需的完整只读快照。
type AutoscaleOverview struct {
	AutoscaleStatus
	Providers    []CloudProviderDetail
	Templates    []CloudTemplateDetail
	Instances    []CloudInstanceDetail
	CacheDisks   []CloudCacheDiskDetail
	MonthlyUsage []autoscale.MonthlyUsage
}

// CloudMonthSummary 是当月弹性算力的聚合摘要。
type CloudMonthSummary struct {
	Month            string
	ActiveInstances  int
	BootingInstances int
	Launches         int
	Preemptions      int
	RuntimeSeconds   int64
	ExecSeconds      int64
	ComputeCostUSD   float64
	LicenseCostUSD   float64
	DiskCostUSD      float64
	IPCostUSD        float64
	EstimatedCostUSD float64
}

// CloudProviderDetail 是云账号的脱敏管理视图（不含明文凭据）。
type CloudProviderDetail struct {
	ID                        int64
	Name                      string
	Kind                      string
	Enabled                   bool
	MaxInstances              int
	ProjectID                 string
	Network                   string
	Subnetwork                string
	ClusterTag                string
	VMServiceAccountEmail     string
	AuthMode                  string
	WIFAudience               string
	ImpersonateServiceAccount string
	WIFSubject                string
	HasCredentials            bool
	CredentialsHint           string
	LastError                 string
	LastCheckedAt             *time.Time
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

// CreateCloudProviderParams 是创建云账号的输入参数。
type CreateCloudProviderParams struct {
	Name                      string
	Kind                      string
	Enabled                   *bool
	MaxInstances              *int
	ProjectID                 string
	Network                   string
	Subnetwork                string
	ClusterTag                string
	VMServiceAccountEmail     string
	Credentials               []byte
	AuthMode                  string
	WIFAudience               string
	ImpersonateServiceAccount string
	WIFSubject                string
	ValidateConnection        bool
}

// UpdateCloudProviderParams 是更新云账号的输入参数（nil 字段保持原值，空 Credentials 保留原凭据）。
type UpdateCloudProviderParams struct {
	Name                      *string
	Kind                      *string
	Enabled                   *bool
	MaxInstances              *int
	ProjectID                 *string
	Network                   *string
	Subnetwork                *string
	ClusterTag                *string
	VMServiceAccountEmail     *string
	Credentials               []byte
	AuthMode                  *string
	WIFAudience               *string
	ImpersonateServiceAccount *string
	WIFSubject                *string
	ValidateConnection        bool
}

// CloudProviderWriteResult 返回新建或更新后的云账号视图及可选先探后写诊断报告。
type CloudProviderWriteResult struct {
	Provider *CloudProviderDetail
	Report   *cloud.ConnectionReport
}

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

// CloudProviderTestResult 返回刷新后的云账号视图与结构化连通性诊断报告。
type CloudProviderTestResult struct {
	Provider *CloudProviderDetail
	Report   *cloud.ConnectionReport
}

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
	State                autoscale.CacheDiskState
	AttachedInstanceID   *int64
	AttachedInstanceName string
	BootFailures         int
	CooldownUntil        *time.Time
	LastUsedAt           time.Time
	CreatedAt            time.Time
	DeletedAt            *time.Time
	LastError            string
}

// CloudUsageSummary 是月度用量明细与当月聚合摘要。
type CloudUsageSummary struct {
	MonthlyUsage []autoscale.MonthlyUsage
	CurrentMonth CloudMonthSummary
}

// ValidScaleMode 判断扩容模式是否合法。
func ValidScaleMode(mode autoscale.ScaleMode) bool {
	switch mode {
	case autoscale.ScaleModeOff, autoscale.ScaleModeMissingOnly, autoscale.ScaleModeAuto:
		return true
	}
	return false
}

// ValidNetworkTier 判断模板公网网络层级是否合法（忽略大小写与前后空白）。
func ValidNetworkTier(raw string) bool {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case gcp.NetworkTierStandard, gcp.NetworkTierPremium:
		return true
	}
	return false
}

func (s *Service) masterKeyConfigured() bool {
	return len(s.cfg.MasterKey) == secretbox.KeySize
}

func (s *Service) requireAutoscale() error {
	if s.autoscale == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("弹性伸缩存储未初始化"))
	}
	return nil
}

func (s *Service) requireMasterKey() error {
	if !s.masterKeyConfigured() {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("未配置 KILN_MASTER_KEY，无法加密保存云账号凭据"))
	}
	return nil
}

func (s *Service) supportedCloudKinds() []string {
	if s.cloud == nil {
		return []string{}
	}
	kinds := s.cloud.Kinds()
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, string(k))
	}
	return out
}

func (s *Service) cloudDriver(kind string) (cloud.Driver, error) {
	drv, ok := s.cloud.Get(cloud.Kind(kind))
	if !ok {
		return nil, invalid(fmt.Errorf("不支持的云厂商类型：%s", kind))
	}
	return drv, nil
}

func isPGUniqueViolation(err error) bool {
	pe, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pe.Code == pgErrUniqueViolation
}

func toCloudProviderDetail(prov autoscale.CloudProvider) CloudProviderDetail {
	var cfg gcp.ProviderConfig
	if len(prov.Config) > 0 {
		_ = json.Unmarshal(prov.Config, &cfg)
	}
	return CloudProviderDetail{
		ID:                        prov.ID,
		Name:                      prov.Name,
		Kind:                      prov.Kind,
		Enabled:                   prov.Enabled,
		MaxInstances:              prov.MaxInstances,
		ProjectID:                 cfg.ProjectID,
		Network:                   cfg.Network,
		Subnetwork:                cfg.Subnetwork,
		ClusterTag:                cfg.ClusterTag,
		VMServiceAccountEmail:     cfg.ServiceAccountEmail,
		AuthMode:                  cfg.EffectiveAuthMode(),
		WIFAudience:               cfg.WIFAudience,
		ImpersonateServiceAccount: cfg.ImpersonateServiceAccount,
		WIFSubject:                cfg.WIFSubject,
		HasCredentials:            prov.HasCredentials,
		CredentialsHint:           prov.CredentialsHint,
		LastError:                 prov.LastError,
		LastCheckedAt:             prov.LastCheckedAt,
		CreatedAt:                 prov.CreatedAt,
		UpdatedAt:                 prov.UpdatedAt,
	}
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
		LastError:         inst.LastError,
	}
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
		State:                d.State,
		AttachedInstanceID:   d.AttachedInstanceID,
		AttachedInstanceName: attachedInstanceName,
		BootFailures:         d.BootFailures,
		CooldownUntil:        d.CooldownUntil,
		LastUsedAt:           d.LastUsedAt,
		CreatedAt:            d.CreatedAt,
		DeletedAt:            d.DeletedAt,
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

// AutoscaleOverview 返回弹性算力管理页与总览所需的全部快照数据。
func (s *Service) AutoscaleOverview(ctx context.Context) (*AutoscaleOverview, error) {
	month := time.Now().UTC().Format("2006-01")
	out := &AutoscaleOverview{
		Providers:    []CloudProviderDetail{},
		Templates:    []CloudTemplateDetail{},
		Instances:    []CloudInstanceDetail{},
		CacheDisks:   []CloudCacheDiskDetail{},
		MonthlyUsage: []autoscale.MonthlyUsage{},
	}
	out.Configured = s.masterKeyConfigured() && s.autoscale != nil
	out.Policy = string(autoscale.ScalePolicyBalanced)
	out.SupportedKinds = s.supportedCloudKinds()
	out.CurrentMonth = CloudMonthSummary{Month: month}
	if s.autoscale == nil {
		return out, nil
	}
	var err error
	if out.GlobalEnabled, err = s.autoscale.GlobalEnabled(ctx); err != nil {
		return nil, err
	}
	policy, err := s.autoscale.ScalePolicy(ctx)
	if err != nil {
		return nil, err
	}
	out.Policy = string(policy)
	providers, err := s.autoscale.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	provByID := make(map[int64]autoscale.CloudProvider, len(providers))
	for _, p := range providers {
		provByID[p.ID] = p
		out.Providers = append(out.Providers, toCloudProviderDetail(p))
	}
	templates, err := s.autoscale.ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	tplByID := make(map[int64]autoscale.CloudTemplate, len(templates))
	for _, t := range templates {
		tplByID[t.ID] = t
		out.Templates = append(out.Templates, toCloudTemplateDetail(t, provByID[t.ProviderID]))
	}
	active, err := s.autoscale.ListActiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	activeNameByID := make(map[int64]string, len(active))
	for _, inst := range active {
		activeNameByID[inst.ID] = inst.Name
		out.Instances = append(out.Instances, toCloudInstanceDetail(inst, provByID[inst.ProviderID], tplByID[inst.TemplateID]))
	}
	disks, err := s.autoscale.ListCacheDisks(ctx, false, defaultCloudCacheDiskLimit)
	if err != nil {
		return nil, err
	}
	out.CacheDisks, err = s.enrichCacheDiskDetails(ctx, disks, provByID, tplByID, activeNameByID)
	if err != nil {
		return nil, err
	}
	usage, err := s.autoscale.ListMonthlyUsage(ctx, "")
	if err != nil {
		return nil, err
	}
	out.MonthlyUsage = usage
	out.CurrentMonth = buildMonthSummary(month, active, usage)
	return out, nil
}

// AutoscaleStatus 返回全局弹性开关、策略档位、配置就绪状态、支持的云驱动类型和当月汇总。
func (s *Service) AutoscaleStatus(ctx context.Context) (*AutoscaleStatus, error) {
	month := time.Now().UTC().Format("2006-01")
	st := &AutoscaleStatus{
		Configured:     s.masterKeyConfigured() && s.autoscale != nil,
		Policy:         string(autoscale.ScalePolicyBalanced),
		SupportedKinds: s.supportedCloudKinds(),
		CurrentMonth:   CloudMonthSummary{Month: month},
	}
	if s.autoscale == nil {
		return st, nil
	}
	var err error
	if st.GlobalEnabled, err = s.autoscale.GlobalEnabled(ctx); err != nil {
		return nil, err
	}
	policy, err := s.autoscale.ScalePolicy(ctx)
	if err != nil {
		return nil, err
	}
	st.Policy = string(policy)
	active, err := s.autoscale.ListActiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	usage, err := s.autoscale.ListMonthlyUsage(ctx, month)
	if err != nil {
		return nil, err
	}
	st.CurrentMonth = buildMonthSummary(month, active, usage)
	return st, nil
}

// SetAutoscaleGlobalEnabled 设置全局弹性扩容开关并唤醒控制器。
func (s *Service) SetAutoscaleGlobalEnabled(ctx context.Context, enabled bool, actor string) (bool, error) {
	if err := s.requireAutoscale(); err != nil {
		return false, err
	}
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.autoscale.WithTx(tx).SetGlobalEnabled(ctx, enabled); err != nil {
			return err
		}
		return store.Audit(ctx, tx, actor, "autoscaling.global", map[string]any{"enabled": enabled})
	}); err != nil {
		return false, err
	}
	s.kickAll()
	return enabled, nil
}

// SetAutoscalePolicy 校验并更新全局弹性扩容策略档位，同事务记录审计日志并唤醒控制器。
func (s *Service) SetAutoscalePolicy(ctx context.Context, rawPolicy, actor string) (*AutoscaleStatus, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	policy, err := autoscale.ParseScalePolicy(rawPolicy)
	if err != nil {
		return nil, invalid(err)
	}
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.autoscale.WithTx(tx).SetScalePolicy(ctx, policy); err != nil {
			return err
		}
		return store.Audit(ctx, tx, actor, "autoscale.policy.set", map[string]any{"policy": string(policy)})
	}); err != nil {
		return nil, err
	}
	s.kickAll()
	return s.AutoscaleStatus(ctx)
}

// ReplayAutoscale 只读加载指定天数的历史负载，离线回放各策略与快速回收参数组合并输出对比指标。
func (s *Service) ReplayAutoscale(ctx context.Context, params ReplayAutoscaleParams) (*autoscale.ReplayReport, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	days := params.Days
	if days == 0 {
		days = DefaultReplayDays
	}
	if days < MinReplayDays || days > MaxReplayDays {
		return nil, invalid(fmt.Errorf("回放天数必须在 %d 到 %d 之间", MinReplayDays, MaxReplayDays))
	}

	policies, err := normalizeReplayPolicies(params.Policies)
	if err != nil {
		return nil, err
	}
	idles, err := normalizeReplayIdleSeconds(params.FastIdleSeconds)
	if err != nil {
		return nil, err
	}
	if len(policies)*len(idles) > MaxReplayScenarios {
		return nil, invalid(fmt.Errorf("回放场景组合数 (%d) 超过上限 %d", len(policies)*len(idles), MaxReplayScenarios))
	}

	scenarios := make([]autoscale.ReplayScenario, 0, len(policies)*len(idles))
	for _, p := range policies {
		for _, idle := range idles {
			scenarios = append(scenarios, autoscale.ReplayScenario{
				Policy:          p,
				FastIdleSeconds: idle,
			})
		}
	}

	until := time.Now().UTC()
	since := until.Add(-time.Duration(days) * 24 * time.Hour)
	workload, err := autoscale.LoadReplayWorkload(ctx, s.db, since, until)
	if err != nil {
		return nil, err
	}
	report := autoscale.SimulateReplay(workload.ToInput(scenarios, defaultReplayGlobalMaxInst))
	return &report, nil
}

func normalizeReplayPolicies(raw []string) ([]autoscale.ScalePolicy, error) {
	if len(raw) == 0 {
		return []autoscale.ScalePolicy{
			autoscale.ScalePolicyFrugal,
			autoscale.ScalePolicyBalanced,
			autoscale.ScalePolicyFast,
		}, nil
	}
	seen := make(map[autoscale.ScalePolicy]bool, len(raw))
	out := make([]autoscale.ScalePolicy, 0, len(raw))
	for _, item := range raw {
		p, err := autoscale.ParseScalePolicy(item)
		if err != nil {
			return nil, invalid(err)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

func normalizeReplayIdleSeconds(raw []int) ([]int, error) {
	if len(raw) == 0 {
		return []int{30, 60, 180}, nil
	}
	seen := make(map[int]bool, len(raw))
	out := make([]int, 0, len(raw))
	for _, sec := range raw {
		if sec < 0 {
			return nil, invalid(fmt.Errorf("快速空闲回收秒数不能为负数：%d", sec))
		}
		if !seen[sec] {
			seen[sec] = true
			out = append(out, sec)
		}
	}
	return out, nil
}

func (s *Service) resolveProvider(ctx context.Context, id int64, name string) (*autoscale.CloudProvider, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if id <= 0 && name == "" {
		return nil, invalid(errors.New("需要提供云账号 ID 或名称"))
	}
	var (
		prov *autoscale.CloudProvider
		err  error
	)
	if id > 0 {
		prov, err = s.autoscale.GetProvider(ctx, id)
	} else {
		prov, err = s.autoscale.GetProviderByName(ctx, name)
	}
	if errors.Is(err, autoscale.ErrNotFound) {
		if id > 0 {
			return nil, notFound("云账号 #%d 不存在", id)
		}
		return nil, notFound("云账号 %s 不存在", name)
	}
	return prov, err
}

// ListCloudProviders 列出全部云账号的脱敏视图。
func (s *Service) ListCloudProviders(ctx context.Context) ([]CloudProviderDetail, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	providers, err := s.autoscale.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CloudProviderDetail, 0, len(providers))
	for _, p := range providers {
		out = append(out, toCloudProviderDetail(p))
	}
	return out, nil
}

// GetCloudProvider 按 ID 或名称返回单个云账号的脱敏视图。
func (s *Service) GetCloudProvider(ctx context.Context, id int64, name string) (*CloudProviderDetail, error) {
	prov, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	detail := toCloudProviderDetail(*prov)
	return &detail, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func connectionValidationError(report *cloud.ConnectionReport, msg string) error {
	cerr := connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("连通性探测未通过，已拒绝写入：%s", msg))
	if report != nil {
		if detail, err := connect.NewErrorDetail(protoConnectionReport(report)); err == nil {
			cerr.AddDetail(detail)
		}
	}
	return cerr
}

func (s *Service) probeCandidateProvider(ctx context.Context, drv cloud.Driver, cfgJSON, creds []byte) (*cloud.ConnectionReport, error) {
	client, openErr := drv.Open(cfgJSON, creds)
	if openErr != nil {
		report := &cloud.ConnectionReport{
			OK: false,
			Checks: []cloud.ConnectionCheck{{
				Name:    "open",
				Status:  cloud.CheckStatusFailed,
				Message: openErr.Error(),
			}},
			ErrorMessage: openErr.Error(),
		}
		return report, connectionValidationError(report, openErr.Error())
	}
	testCtx, cancel := context.WithTimeout(ctx, ProviderTestTimeout)
	defer cancel()
	report, diagErr := cloud.DiagnoseConnection(testCtx, client)
	if report == nil {
		msg := cmp.Or(errString(diagErr), "连通性检查失败")
		report = &cloud.ConnectionReport{
			OK:           false,
			ErrorMessage: msg,
			Checks: []cloud.ConnectionCheck{{
				Name:    "connection",
				Status:  cloud.CheckStatusFailed,
				Message: msg,
			}},
		}
	}
	if !report.OK {
		msg := cmp.Or(report.ErrorMessage, errString(diagErr), "连通性检查失败")
		report.ErrorMessage = msg
		return report, connectionValidationError(report, msg)
	}
	return report, nil
}

func (s *Service) buildCreateProviderConfig(name string, params CreateCloudProviderParams) (authMode string, cfg gcp.ProviderConfig, creds []byte, err error) {
	authMode = strings.TrimSpace(params.AuthMode)
	if authMode == "" {
		authMode = gcp.AuthModeServiceAccountKey
	}
	creds = []byte(strings.TrimSpace(string(params.Credentials)))
	cfg = gcp.ProviderConfig{
		ProjectID:           strings.TrimSpace(params.ProjectID),
		Network:             strings.TrimSpace(params.Network),
		Subnetwork:          strings.TrimSpace(params.Subnetwork),
		ClusterTag:          strings.TrimSpace(params.ClusterTag),
		ServiceAccountEmail: strings.TrimSpace(params.VMServiceAccountEmail),
		AuthMode:            authMode,
	}

	switch authMode {
	case gcp.AuthModeWIFOIDC:
		if len(creds) > 0 {
			return "", cfg, nil, invalid(errors.New("WIF 无密钥模式不接受服务账号私钥 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return "", cfg, nil, err
		}
		cfg.WIFAudience = strings.TrimSpace(params.WIFAudience)
		cfg.ImpersonateServiceAccount = strings.TrimSpace(params.ImpersonateServiceAccount)
		cfg.WIFSubject = strings.TrimSpace(params.WIFSubject)
		if cfg.WIFSubject == "" {
			cfg.WIFSubject = DefaultGCPOIDCSubjectPrefix + name
		}
	case gcp.AuthModeServiceAccountKey:
		if strings.TrimSpace(params.WIFAudience) != "" ||
			strings.TrimSpace(params.ImpersonateServiceAccount) != "" ||
			strings.TrimSpace(params.WIFSubject) != "" {
			return "", cfg, nil, invalid(errors.New("service_account_key 模式不支持 WIF 字段，如需使用无密钥认证请设置 auth_mode=wif_oidc"))
		}
		if len(creds) == 0 {
			return "", cfg, nil, invalid(errors.New("新建云账号时必须提供凭据 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return "", cfg, nil, err
		}
	default:
		return "", cfg, nil, invalid(fmt.Errorf("不支持的认证模式 %q，仅支持 %q 或 %q", authMode, gcp.AuthModeServiceAccountKey, gcp.AuthModeWIFOIDC))
	}
	return authMode, cfg, creds, nil
}

// CreateCloudProvider 校验配置与认证模式，可选先探后写，落库并唤醒控制器。
func (s *Service) CreateCloudProvider(ctx context.Context, params CreateCloudProviderParams, actor string) (*CloudProviderWriteResult, error) {
	if err := s.requireAutoscale(); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return nil, invalid(errors.New("请填写云账号名称"))
	}
	kind := strings.TrimSpace(params.Kind)
	if kind == "" {
		kind = string(cloud.KindGCP)
	}
	drv, err := s.cloudDriver(kind)
	if err != nil {
		return nil, err
	}
	enabled := true
	if params.Enabled != nil {
		enabled = *params.Enabled
	}
	maxInst := DefaultProviderMaxInstances
	if params.MaxInstances != nil {
		maxInst = *params.MaxInstances
	}
	if maxInst < 0 {
		return nil, invalid(errors.New("max_instances 必须是不少于 0 的整数"))
	}

	authMode, cfg, creds, err := s.buildCreateProviderConfig(name, params)
	if err != nil {
		return nil, err
	}

	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	hint, err := drv.ValidateProviderConfig(cfgJSON, creds)
	if err != nil {
		return nil, invalid(err)
	}

	var report *cloud.ConnectionReport
	if params.ValidateConnection {
		if _, err := s.autoscale.GetProviderByName(ctx, name); err == nil {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		} else if !errors.Is(err, autoscale.ErrNotFound) {
			return nil, err
		}
		report, err = s.probeCandidateProvider(ctx, drv, cfgJSON, creds)
		if err != nil {
			return nil, err
		}
	}

	var prov *autoscale.CloudProvider
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		created, qerr := as.CreateProvider(ctx, autoscale.ProviderInput{
			Name:            name,
			Kind:            kind,
			Enabled:         enabled,
			MaxInstances:    maxInst,
			Config:          cfgJSON,
			Credentials:     creds,
			CredentialsHint: hint,
		})
		if qerr != nil {
			return qerr
		}
		if report != nil {
			if herr := as.UpdateProviderHealth(ctx, created.ID, time.Now().UTC(), ""); herr != nil {
				return herr
			}
			refreshed, gerr := as.GetProvider(ctx, created.ID)
			if gerr != nil {
				return gerr
			}
			created = refreshed
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.create", map[string]any{
			"id": created.ID, "name": created.Name, "kind": created.Kind, "auth_mode": authMode,
			"enabled": created.Enabled, "max_instances": created.MaxInstances,
			"validated": params.ValidateConnection, "rotated_credentials": false,
		}); aerr != nil {
			return aerr
		}
		prov = created
		return nil
	})
	if err != nil {
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*prov)
	return &CloudProviderWriteResult{Provider: &detail, Report: report}, nil
}

func applyProviderConfigPatch(cfg *gcp.ProviderConfig, params UpdateCloudProviderParams) string {
	targetAuthMode := cfg.EffectiveAuthMode()
	if params.AuthMode != nil {
		m := strings.TrimSpace(*params.AuthMode)
		if m == "" {
			m = gcp.AuthModeServiceAccountKey
		}
		targetAuthMode = m
	}
	if params.ProjectID != nil {
		cfg.ProjectID = strings.TrimSpace(*params.ProjectID)
	}
	if params.Network != nil {
		cfg.Network = strings.TrimSpace(*params.Network)
	}
	if params.Subnetwork != nil {
		cfg.Subnetwork = strings.TrimSpace(*params.Subnetwork)
	}
	if params.ClusterTag != nil {
		cfg.ClusterTag = strings.TrimSpace(*params.ClusterTag)
	}
	if params.VMServiceAccountEmail != nil {
		cfg.ServiceAccountEmail = strings.TrimSpace(*params.VMServiceAccountEmail)
	}
	if params.WIFAudience != nil {
		cfg.WIFAudience = strings.TrimSpace(*params.WIFAudience)
	}
	if params.ImpersonateServiceAccount != nil {
		cfg.ImpersonateServiceAccount = strings.TrimSpace(*params.ImpersonateServiceAccount)
	}
	if params.WIFSubject != nil {
		cfg.WIFSubject = strings.TrimSpace(*params.WIFSubject)
	}
	cfg.AuthMode = targetAuthMode
	return targetAuthMode
}

func hasNonEmptyWIFPatch(params UpdateCloudProviderParams) bool {
	return (params.WIFAudience != nil && strings.TrimSpace(*params.WIFAudience) != "") ||
		(params.ImpersonateServiceAccount != nil && strings.TrimSpace(*params.ImpersonateServiceAccount) != "") ||
		(params.WIFSubject != nil && strings.TrimSpace(*params.WIFSubject) != "")
}

func (s *Service) resolveProviderUpdateAuth(
	ctx context.Context,
	existing *autoscale.CloudProvider,
	name, prevAuthMode, targetAuthMode string,
	cfg *gcp.ProviderConfig,
	params UpdateCloudProviderParams,
	newCreds []byte,
) (credsForValidation []byte, clearCredentials bool, err error) {
	switch targetAuthMode {
	case gcp.AuthModeWIFOIDC:
		if len(newCreds) > 0 {
			return nil, false, invalid(errors.New("WIF 无密钥模式不接受服务账号私钥 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return nil, false, err
		}
		if cfg.WIFSubject == "" {
			cfg.WIFSubject = DefaultGCPOIDCSubjectPrefix + name
		}
		clearCredentials = prevAuthMode != gcp.AuthModeWIFOIDC || existing.HasCredentials
		return nil, clearCredentials, nil
	case gcp.AuthModeServiceAccountKey:
		if hasNonEmptyWIFPatch(params) {
			return nil, false, invalid(errors.New("service_account_key 模式不支持 WIF 字段，如需切换无密钥认证请同时设置 auth_mode=wif_oidc"))
		}
		cfg.WIFAudience = ""
		cfg.ImpersonateServiceAccount = ""
		cfg.WIFSubject = ""
		if len(newCreds) > 0 {
			if err := s.requireMasterKey(); err != nil {
				return nil, false, err
			}
			return newCreds, false, nil
		}
		if prevAuthMode == gcp.AuthModeWIFOIDC || !existing.HasCredentials {
			return nil, false, invalid(errors.New("切换到服务账号密钥模式时必须提供新的凭据 JSON"))
		}
		creds, err := s.autoscale.DecryptProviderCredentials(ctx, existing.ID)
		return creds, false, err
	default:
		return nil, false, invalid(fmt.Errorf("不支持的认证模式 %q，仅支持 %q 或 %q", targetAuthMode, gcp.AuthModeServiceAccountKey, gcp.AuthModeWIFOIDC))
	}
}

func providerIdentityChanged(prevKind, newKind string, prevCfg, newCfg gcp.ProviderConfig) bool {
	return prevKind != newKind ||
		prevCfg.ProjectID != newCfg.ProjectID ||
		gcp.SanitizeLabel(cmp.Or(prevCfg.ClusterTag, "kiln")) != gcp.SanitizeLabel(cmp.Or(newCfg.ClusterTag, "kiln")) ||
		prevCfg.EffectiveAuthMode() != newCfg.EffectiveAuthMode() ||
		prevCfg.WIFAudience != newCfg.WIFAudience ||
		prevCfg.ImpersonateServiceAccount != newCfg.ImpersonateServiceAccount ||
		prevCfg.WIFSubject != newCfg.WIFSubject
}

func providerActiveUpdateError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 台活跃弹性实例，存在活跃实例时禁止修改项目、集群标签或认证模式，请先停用并等待或手动终止后再修改", name, count))
}

func providerActiveCacheDisksUpdateError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 块未释放缓存数据盘，存在未释放缓存盘时禁止修改项目、集群标签或认证模式，请先执行 kiln cloud disk list 查看并通过 kiln cloud disk delete <盘名> 清理后再修改", name, count))
}

func providerActiveDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 台活跃弹性实例，请先停用并等待或手动终止后再删除", name, count))
}

func providerActiveCacheDisksDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 块未释放缓存数据盘，请先执行 kiln cloud disk list 查看并通过 kiln cloud disk delete <盘名>（挂载中的盘需先终止实例）清理后再删除", name, count))
}

func providerUnbilledDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("云账号 %s 仍有 %d 条未结算的弹性实例记录，请等待月度账本结算后再删除", name, count))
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

func (s *Service) checkProviderUpdateGuardAndProbe(
	ctx context.Context,
	existing *autoscale.CloudProvider,
	drv cloud.Driver,
	newName string,
	cfgJSON, credsForValidation []byte,
	identityChanged, validateConn bool,
) (*cloud.ConnectionReport, error) {
	if !validateConn {
		return nil, nil
	}
	if identityChanged {
		if err := s.autoscale.CheckNoActiveProviderResources(ctx, existing.ID); err != nil {
			if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
				return nil, providerActiveUpdateError(existing.Name, aerr.Count)
			}
			if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
				return nil, providerActiveCacheDisksUpdateError(existing.Name, derr.Count)
			}
			return nil, err
		}
	}
	if newName != existing.Name {
		if dup, err := s.autoscale.GetProviderByName(ctx, newName); err == nil && dup.ID != existing.ID {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: newName})
		} else if err != nil && !errors.Is(err, autoscale.ErrNotFound) {
			return nil, err
		}
	}
	return s.probeCandidateProvider(ctx, drv, cfgJSON, credsForValidation)
}

// UpdateCloudProvider 更新云账号；未提供凭据时保留原有加密凭据或 WIF 字段，可选先探后写失败保旧。
func (s *Service) UpdateCloudProvider(ctx context.Context, id int64, targetName string, params UpdateCloudProviderParams, actor string) (*CloudProviderWriteResult, error) {
	existing, err := s.resolveProvider(ctx, id, targetName)
	if err != nil {
		return nil, err
	}

	name := existing.Name
	if params.Name != nil {
		name = strings.TrimSpace(*params.Name)
	}
	if name == "" {
		return nil, invalid(errors.New("请填写云账号名称"))
	}
	kind := existing.Kind
	if params.Kind != nil {
		kind = strings.TrimSpace(*params.Kind)
	}
	if kind == "" {
		kind = string(cloud.KindGCP)
	}
	drv, err := s.cloudDriver(kind)
	if err != nil {
		return nil, err
	}
	enabled := existing.Enabled
	if params.Enabled != nil {
		enabled = *params.Enabled
	}
	maxInst := existing.MaxInstances
	if params.MaxInstances != nil {
		maxInst = *params.MaxInstances
	}
	if maxInst < 0 {
		return nil, invalid(errors.New("max_instances 必须是不少于 0 的整数"))
	}

	var prevCfg gcp.ProviderConfig
	if len(existing.Config) > 0 {
		_ = json.Unmarshal(existing.Config, &prevCfg)
	}
	cfg := prevCfg
	prevAuthMode := cfg.EffectiveAuthMode()
	targetAuthMode := applyProviderConfigPatch(&cfg, params)

	newCreds := []byte(strings.TrimSpace(string(params.Credentials)))
	credsForValidation, clearCredentials, err := s.resolveProviderUpdateAuth(ctx, existing, name, prevAuthMode, targetAuthMode, &cfg, params, newCreds)
	if err != nil {
		return nil, err
	}
	identityChanged := providerIdentityChanged(existing.Kind, kind, prevCfg, cfg)

	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	hint, err := drv.ValidateProviderConfig(cfgJSON, credsForValidation)
	if err != nil {
		return nil, invalid(err)
	}

	report, err := s.checkProviderUpdateGuardAndProbe(ctx, existing, drv, name, cfgJSON, credsForValidation, identityChanged, params.ValidateConnection)
	if err != nil {
		return nil, err
	}

	in := autoscale.ProviderInput{
		Name:             name,
		Kind:             kind,
		Enabled:          enabled,
		MaxInstances:     maxInst,
		Config:           cfgJSON,
		ClearCredentials: clearCredentials,
	}
	if len(newCreds) > 0 {
		in.Credentials = newCreds
		in.CredentialsHint = hint
	} else if targetAuthMode == gcp.AuthModeWIFOIDC {
		in.CredentialsHint = hint
	}

	var prov *autoscale.CloudProvider
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		updated, qerr := as.UpdateProviderGuarded(ctx, existing.ID, in, identityChanged)
		if qerr != nil {
			return qerr
		}
		if report != nil {
			if herr := as.UpdateProviderHealth(ctx, updated.ID, time.Now().UTC(), ""); herr != nil {
				return herr
			}
			refreshed, gerr := as.GetProvider(ctx, updated.ID)
			if gerr != nil {
				return gerr
			}
			updated = refreshed
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.update", map[string]any{
			"id": updated.ID, "name": updated.Name, "kind": updated.Kind, "auth_mode": targetAuthMode,
			"enabled": updated.Enabled, "max_instances": updated.MaxInstances,
			"validated": params.ValidateConnection, "rotated_credentials": len(newCreds) > 0,
		}); aerr != nil {
			return aerr
		}
		prov = updated
		return nil
	})
	if err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, providerActiveUpdateError(existing.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, providerActiveCacheDisksUpdateError(existing.Name, derr.Count)
		}
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*prov)
	return &CloudProviderWriteResult{Provider: &detail, Report: report}, nil
}

// RotateCloudProviderCredentials 单独轮换云账号凭据并更新脱敏提示。
func (s *Service) RotateCloudProviderCredentials(ctx context.Context, id int64, name string, creds []byte, actor string) (*CloudProviderDetail, error) {
	existing, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	var existingCfg gcp.ProviderConfig
	if len(existing.Config) > 0 {
		_ = json.Unmarshal(existing.Config, &existingCfg)
	}
	if existingCfg.EffectiveAuthMode() == gcp.AuthModeWIFOIDC {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("该云账号使用 WIF 无密钥认证，无需轮换私钥；如需轮换 OIDC 签名密钥请运行 kiln cloud oidc rotate"))
	}
	trimmed := []byte(strings.TrimSpace(string(creds)))
	if len(trimmed) == 0 {
		return nil, invalid(errors.New("轮换凭据时必须提供新的凭据 JSON"))
	}
	if err := s.requireMasterKey(); err != nil {
		return nil, err
	}
	drv, err := s.cloudDriver(existing.Kind)
	if err != nil {
		return nil, err
	}
	hint, err := drv.ValidateProviderConfig(existing.Config, trimmed)
	if err != nil {
		return nil, invalid(err)
	}
	var refreshed *autoscale.CloudProvider
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.UpdateProviderCredentials(ctx, existing.ID, trimmed, hint); qerr != nil {
			return qerr
		}
		got, gerr := as.GetProvider(ctx, existing.ID)
		if gerr != nil {
			return gerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.rotate_credentials", map[string]any{
			"id": got.ID, "name": got.Name, "credentials_hint": got.CredentialsHint,
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*refreshed)
	return &detail, nil
}

// SetCloudProviderEnabled 启停单个云账号并唤醒控制器。
func (s *Service) SetCloudProviderEnabled(ctx context.Context, id int64, name string, enabled bool, actor string) (*CloudProviderDetail, error) {
	existing, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	var refreshed *autoscale.CloudProvider
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		as := s.autoscale.WithTx(tx)
		if qerr := as.SetProviderEnabled(ctx, existing.ID, enabled); qerr != nil {
			return qerr
		}
		got, gerr := as.GetProvider(ctx, existing.ID)
		if gerr != nil {
			return gerr
		}
		if aerr := store.Audit(ctx, tx, actor, "autoscaling.provider.toggle", map[string]any{
			"id": got.ID, "name": got.Name, "enabled": enabled,
		}); aerr != nil {
			return aerr
		}
		refreshed = got
		return nil
	}); err != nil {
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*refreshed)
	return &detail, nil
}

// TestCloudProvider 执行只读分项连通性诊断，记录健康状态并返回结构化报告。
func (s *Service) TestCloudProvider(ctx context.Context, id int64, name string, actor string) (*CloudProviderTestResult, error) {
	prov, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	drv, err := s.cloudDriver(prov.Kind)
	if err != nil {
		return nil, err
	}
	creds, err := s.autoscale.DecryptProviderCredentials(ctx, prov.ID)
	if err != nil {
		return nil, err
	}

	client, openErr := drv.Open(prov.Config, creds)
	if openErr != nil {
		now := time.Now().UTC()
		_ = s.autoscale.UpdateProviderHealth(ctx, prov.ID, now, openErr.Error())
		s.auditBestEffort(ctx, actor, "autoscaling.provider.test", map[string]any{
			"id": prov.ID, "name": prov.Name, "ok": false,
		})
		detail := s.providerDetailOrFallback(ctx, prov)
		return &CloudProviderTestResult{
			Provider: &detail,
			Report: &cloud.ConnectionReport{
				OK: false,
				Checks: []cloud.ConnectionCheck{{
					Name:    "open",
					Status:  cloud.CheckStatusFailed,
					Message: openErr.Error(),
				}},
				ErrorMessage: openErr.Error(),
			},
		}, nil
	}

	testCtx, cancel := context.WithTimeout(ctx, ProviderTestTimeout)
	defer cancel()
	report, diagErr := cloud.DiagnoseConnection(testCtx, client)
	if report == nil {
		msg := "连通性检查失败"
		if diagErr != nil {
			msg = diagErr.Error()
		}
		report = &cloud.ConnectionReport{
			OK:           false,
			ErrorMessage: msg,
			Checks: []cloud.ConnectionCheck{{
				Name:    "connection",
				Status:  cloud.CheckStatusFailed,
				Message: msg,
			}},
		}
	}
	if err := s.applyCacheDiskDiagnosticCheck(ctx, prov, report); err != nil {
		return nil, err
	}
	lastErr := ""
	if !report.OK {
		switch {
		case report.ErrorMessage != "":
			lastErr = report.ErrorMessage
		case diagErr != nil:
			lastErr = diagErr.Error()
		default:
			lastErr = "连通性检查失败"
		}
		report.ErrorMessage = lastErr
	}
	if err := s.autoscale.UpdateProviderHealth(ctx, prov.ID, time.Now().UTC(), lastErr); err != nil {
		s.log.Warn("记录云账号连通性检查结果失败", "provider_id", prov.ID, "err", err)
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.test", map[string]any{
		"id": prov.ID, "name": prov.Name, "ok": report.OK,
		"auth_mode": report.AuthMode, "identity": report.Identity,
		"verified": report.Verified, "unverified": report.Unverified,
	})
	detail := s.providerDetailOrFallback(ctx, prov)
	return &CloudProviderTestResult{Provider: &detail, Report: report}, nil
}

func (s *Service) applyCacheDiskDiagnosticCheck(ctx context.Context, prov *autoscale.CloudProvider, report *cloud.ConnectionReport) error {
	templates, err := s.autoscale.ListTemplatesByProvider(ctx, prov.ID)
	if err != nil {
		return err
	}
	hasCacheDiskTemplate := false
	for _, tpl := range templates {
		if tpl.CacheDiskEnabled {
			hasCacheDiskTemplate = true
			break
		}
	}
	if !hasCacheDiskTemplate {
		return nil
	}
	var provCfg gcp.ProviderConfig
	if len(prov.Config) > 0 {
		_ = json.Unmarshal(prov.Config, &provCfg)
	}
	project := cmp.Or(strings.TrimSpace(provCfg.ProjectID), "<PROJECT_ID>")
	for i := range report.Checks {
		chk := &report.Checks[i]
		if chk.Name != "compute.disks.list" {
			continue
		}
		if chk.Status != cloud.CheckStatusUnverified && chk.Status != cloud.CheckStatusFailed {
			continue
		}
		detail := strings.TrimSpace(chk.Message)
		msg := fmt.Sprintf("该云账号下已存在启用缓存数据盘的模板，但 compute.disks.list 探测未通过。请为控制面服务账号补充最小只读磁盘列举权限（如：gcloud iam roles update <自定义角色> --project=%s --add-permissions=compute.disks.list）", project)
		if detail != "" {
			msg = fmt.Sprintf("该云账号下已存在启用缓存数据盘的模板，但 compute.disks.list 探测未通过（%s）。请为控制面服务账号补充最小只读磁盘列举权限（如：gcloud iam roles update <自定义角色> --project=%s --add-permissions=compute.disks.list）", detail, project)
		}
		chk.Status = cloud.CheckStatusFailed
		chk.Message = msg
		report.Unverified = slices.DeleteFunc(slices.Clone(report.Unverified), func(c string) bool {
			return c == "compute.disks.list"
		})
		report.OK = false
		if report.ErrorMessage == "" {
			report.ErrorMessage = msg
		}
	}
	return nil
}

func (s *Service) providerDetailOrFallback(ctx context.Context, fallback *autoscale.CloudProvider) CloudProviderDetail {
	if refreshed, err := s.autoscale.GetProvider(ctx, fallback.ID); err == nil {
		return toCloudProviderDetail(*refreshed)
	}
	return toCloudProviderDetail(*fallback)
}

func (s *Service) checkNoRemoteProviderResources(ctx context.Context, target *autoscale.CloudProvider) (skippedReason string, err error) {
	drv, err := s.cloudDriver(target.Kind)
	if err != nil {
		s.log.Warn("删除云账号前未找到云驱动，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return "driver_unavailable", nil
	}
	creds, err := s.autoscale.DecryptProviderCredentials(ctx, target.ID)
	if err != nil {
		s.log.Warn("删除云账号前解密凭据失败，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return "decrypt_credentials_failed", nil
	}
	client, err := drv.Open(target.Config, creds)
	if err != nil {
		s.log.Warn("删除云账号前打开云驱动失败，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return "open_provider_failed", nil
	}
	clusterTag := "kiln"
	if len(target.Config) > 0 {
		var cfg struct {
			ClusterTag string `json:"cluster_tag"`
		}
		if json.Unmarshal(target.Config, &cfg) == nil && strings.TrimSpace(cfg.ClusterTag) != "" {
			clusterTag = strings.TrimSpace(cfg.ClusterTag)
		}
	}
	listCtx, cancel := context.WithTimeout(ctx, ProviderTestTimeout)
	defer cancel()
	remotes, err := client.ListInstances(listCtx, cloud.ListFilter{ClusterTag: clusterTag})
	if err != nil {
		if cloud.IsKind(err, cloud.ErrAuth) {
			s.log.Warn("删除云账号前查询远端实例鉴权失败，跳过远端孤儿检查并记录审计", "provider", target.Name, "err", err)
			return "list_instances_auth_error", nil
		}
		return "", connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("删除云账号 %s 前查询远端实例失败，请稍后重试：%w", target.Name, err))
	}
	if len(remotes) > 0 {
		return "", connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("云账号 %s 在云端仍有 %d 台本集群托管实例（如 %s），请先清理后再删除", target.Name, len(remotes), remotes[0].Name))
	}
	if diskProv, ok := client.(cloud.CacheDiskProvider); ok {
		remoteDisks, err := diskProv.ListDisks(listCtx, cloud.ListFilter{ClusterTag: clusterTag})
		if err != nil {
			if cloud.IsKind(err, cloud.ErrAuth) {
				s.log.Warn("删除云账号前查询远端缓存数据盘鉴权失败，跳过远端盘检查并记录审计", "provider", target.Name, "err", err)
				return "list_disks_auth_error", nil
			}
			return "", connect.NewError(connect.CodeUnavailable,
				fmt.Errorf("删除云账号 %s 前查询远端缓存数据盘失败，请稍后重试：%w", target.Name, err))
		}
		if len(remoteDisks) > 0 {
			return "", connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("云账号 %s 在云端仍有 %d 块本集群缓存数据盘（如 %s），请先清理后再删除", target.Name, len(remoteDisks), remoteDisks[0].Name))
		}
	}
	return "", nil
}

// DeleteCloudProvider 在校验远端无本集群孤儿且事务内无活跃实例、未释放缓存盘与未结算记录后删除云账号并唤醒控制器。
func (s *Service) DeleteCloudProvider(ctx context.Context, id int64, name string, actor string) (*CloudProviderDetail, error) {
	target, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	skippedReason, err := s.checkNoRemoteProviderResources(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if qerr := s.autoscale.WithTx(tx).DeleteProviderGuarded(ctx, target.ID); qerr != nil {
			return qerr
		}
		auditDetail := map[string]any{"id": target.ID, "name": target.Name}
		if skippedReason != "" {
			auditDetail["remote_check_skipped"] = skippedReason
		}
		return store.Audit(ctx, tx, actor, "autoscaling.provider.delete", auditDetail)
	}); err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, providerActiveDeleteError(target.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, providerActiveCacheDisksDeleteError(target.Name, derr.Count)
		}
		if uerr, ok := errors.AsType[*autoscale.UnbilledInstancesError](err); ok {
			return nil, providerUnbilledDeleteError(target.Name, uerr.Count)
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("云账号 #%d 不存在", target.ID)
		}
		return nil, err
	}
	s.kickAll()
	detail := toCloudProviderDetail(*target)
	return &detail, nil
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

func validateTemplateFields(in autoscale.TemplateInput) error {
	if strings.TrimSpace(in.Name) == "" {
		return invalid(errors.New("请填写模板名称"))
	}
	if !ValidScaleMode(in.ScaleMode) {
		return invalid(errors.New("扩容模式必须是 off、missing_only 或 auto"))
	}
	if len(in.Platforms) == 0 {
		return invalid(errors.New("请至少填写一个目标平台"))
	}
	if len(in.Executors) == 0 {
		return invalid(errors.New("请至少填写一个执行器"))
	}
	for _, p := range in.Platforms {
		if !workflow.ValidPlatform(p) {
			return invalid(fmt.Errorf("目标平台 %q 不是已知平台（例如 linux/amd64、linux/arm64、windows/amd64）", p))
		}
	}
	if len(in.Platforms) > 1 {
		if !slices.Contains(in.Executors, string(workflow.ExecutorOCI)) {
			return invalid(errors.New("未启用 oci 执行器时模板只能声明单个目标平台"))
		}
		for _, extra := range in.Platforms[1:] {
			if !strings.HasPrefix(extra, "linux/") {
				return invalid(fmt.Errorf("多平台模板的附加平台 %q 必须为 linux/*（供 oci 执行器使用）", extra))
			}
		}
	}
	if math.IsNaN(in.CPU) || math.IsInf(in.CPU, 0) || in.CPU <= 0 {
		return invalid(errors.New("CPU 核数必须大于 0"))
	}
	if in.MemoryBytes <= 0 {
		return invalid(errors.New("内存规格必须大于 0"))
	}
	if err := validateTemplatePricingFields(in); err != nil {
		return err
	}
	if in.MaxJobs < 1 {
		return invalid(errors.New("max_jobs 必须是不少于 1 的整数"))
	}
	if in.NominalCapacity && in.MaxJobs != 1 {
		return invalid(errors.New("仅独占模板（max_jobs = 1）支持按标称套餐匹配容量"))
	}
	if in.MaxInstances < 0 {
		return invalid(errors.New("max_instances 必须是不少于 0 的整数"))
	}
	if in.QueueGraceSeconds < 0 {
		return invalid(errors.New("queue_grace_seconds 必须是不少于 0 的整数"))
	}
	if in.IdleTimeoutSeconds < MinIdleTimeoutSec {
		return invalid(fmt.Errorf("idle_timeout_seconds 必须是不少于 %d 的整数", MinIdleTimeoutSec))
	}
	if in.FirstIdleTimeoutSeconds < MinIdleTimeoutSec {
		return invalid(fmt.Errorf("first_idle_timeout_seconds 必须是不少于 %d 的整数", MinIdleTimeoutSec))
	}
	if in.FastIdleTimeoutSeconds != 0 {
		if in.FastIdleTimeoutSeconds < MinFastIdleTimeoutSec {
			return invalid(fmt.Errorf("fast_idle_timeout_seconds 必须为 0 或不少于 %d 的整数", MinFastIdleTimeoutSec))
		}
		if in.FastIdleTimeoutSeconds > in.IdleTimeoutSeconds {
			return invalid(fmt.Errorf("fast_idle_timeout_seconds（%d）不能大于 idle_timeout_seconds（%d）", in.FastIdleTimeoutSeconds, in.IdleTimeoutSeconds))
		}
	}
	if in.MaxLifetimeSeconds < MinMaxLifetimeSec {
		return invalid(fmt.Errorf("max_lifetime_seconds 必须是不少于 %d 的整数", MinMaxLifetimeSec))
	}
	return validateTemplateCacheDiskFields(in.CacheDiskEnabled, in.CacheDiskSizeGB)
}

func validateTemplatePricingFields(in autoscale.TemplateInput) error {
	for _, p := range []struct {
		name string
		val  float64
	}{
		{"hourly_cost_usd", in.HourlyCostUSD},
		{"os_license_per_vcpu_hourly_usd", in.OSLicensePerVCPUHourlyUSD},
		{"disk_gb_monthly_usd", in.DiskGBMonthlyUSD},
		{"ephemeral_ip_hourly_usd", in.EphemeralIPHourlyUSD},
	} {
		if math.IsNaN(p.val) || math.IsInf(p.val, 0) || p.val < 0 {
			return invalid(fmt.Errorf("%s 不能为负数", p.name))
		}
	}
	if in.MinBillingSeconds < 0 {
		return invalid(errors.New("min_billing_seconds 必须是不少于 0 的整数"))
	}
	return nil
}

func validateTemplateCacheDiskFields(enabled bool, sizeGB int) error {
	if sizeGB < 0 {
		return invalid(errors.New("cache_disk_size_gb 不能为负数"))
	}
	if enabled {
		if sizeGB < MinTemplateCacheDiskSizeGB || sizeGB > MaxTemplateCacheDiskSizeGB {
			return invalid(fmt.Errorf("启用缓存数据盘时 cache_disk_size_gb 必须在 %d 到 %d GB 之间", MinTemplateCacheDiskSizeGB, MaxTemplateCacheDiskSizeGB))
		}
		return nil
	}
	if sizeGB != 0 && (sizeGB < MinTemplateCacheDiskSizeGB || sizeGB > MaxTemplateCacheDiskSizeGB) {
		return invalid(fmt.Errorf("cache_disk_size_gb 必须为 0 或在 %d 到 %d GB 之间", MinTemplateCacheDiskSizeGB, MaxTemplateCacheDiskSizeGB))
	}
	return nil
}

func validateAndNormalizeTemplateConfig(kind string, drv cloud.Driver, tplCfg gcp.TemplateConfig) ([]byte, error) {
	cfgJSON, err := json.Marshal(tplCfg)
	if err != nil {
		return nil, err
	}
	if kind == string(cloud.KindGCP) {
		parsed, perr := gcp.ParseTemplateConfig(cfgJSON)
		if perr != nil {
			return nil, invalid(perr)
		}
		cfgJSON, err = json.Marshal(parsed)
		if err != nil {
			return nil, err
		}
	}
	if err := drv.ValidateTemplateConfig(cfgJSON); err != nil {
		return nil, invalid(err)
	}
	return cfgJSON, nil
}

func defaultFastIdleTimeoutSec(platforms []string, idleTimeoutSec int) int {
	def := DefaultTemplateFastIdleSec
	for _, p := range platforms {
		if strings.HasPrefix(p, "windows/") {
			def = DefaultTemplateWindowsFastIdleSec
			break
		}
	}
	if idleTimeoutSec > 0 && def > idleTimeoutSec {
		return idleTimeoutSec
	}
	return def
}

func normalizeNetworkTier(raw string) (string, error) {
	tier := strings.ToUpper(strings.TrimSpace(raw))
	if tier == "" {
		return gcp.NetworkTierStandard, nil
	}
	if !ValidNetworkTier(tier) {
		return "", invalid(fmt.Errorf("network_tier 必须是 %s 或 %s", gcp.NetworkTierStandard, gcp.NetworkTierPremium))
	}
	return tier, nil
}

func cleanStringList(items []string) []string {
	out := make([]string, 0, len(items))
	for _, raw := range items {
		v := strings.TrimSpace(raw)
		if v == "" || slices.Contains(out, v) {
			continue
		}
		out = append(out, v)
	}
	return out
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

func applyTemplateInputPatch(in *autoscale.TemplateInput, p UpdateCloudTemplateParams) {
	if p.Name != nil {
		in.Name = strings.TrimSpace(*p.Name)
	}
	if p.Pool != nil {
		in.Pool = cmp.Or(strings.TrimSpace(*p.Pool), store.DefaultPool)
	}
	if p.ScaleMode != nil {
		in.ScaleMode = *p.ScaleMode
	}
	if p.SetPlatforms {
		in.Platforms = cleanStringList(p.Platforms)
	}
	if p.SetExecutors {
		in.Executors = cleanStringList(p.Executors)
	}
	if p.CPU != nil {
		in.CPU = *p.CPU
	}
	if p.MemoryBytes != nil {
		in.MemoryBytes = *p.MemoryBytes
	}
	if p.MaxJobs != nil {
		in.MaxJobs = *p.MaxJobs
	}
	if p.NominalCapacity != nil {
		in.NominalCapacity = *p.NominalCapacity
	}
	if p.Spot != nil {
		in.Spot = *p.Spot
	}
	if p.HourlyCostUSD != nil {
		in.HourlyCostUSD = *p.HourlyCostUSD
	}
	if p.OSLicensePerVCPUHourlyUSD != nil {
		in.OSLicensePerVCPUHourlyUSD = *p.OSLicensePerVCPUHourlyUSD
	}
	if p.DiskGBMonthlyUSD != nil {
		in.DiskGBMonthlyUSD = *p.DiskGBMonthlyUSD
	}
	if p.EphemeralIPHourlyUSD != nil {
		in.EphemeralIPHourlyUSD = *p.EphemeralIPHourlyUSD
	}
	if p.MinBillingSeconds != nil {
		in.MinBillingSeconds = *p.MinBillingSeconds
	}
	if p.Priority != nil {
		in.Priority = *p.Priority
	}
	if p.MaxInstances != nil {
		in.MaxInstances = *p.MaxInstances
	}
	if p.QueueGraceSeconds != nil {
		in.QueueGraceSeconds = *p.QueueGraceSeconds
	}
	if p.IdleTimeoutSeconds != nil {
		in.IdleTimeoutSeconds = *p.IdleTimeoutSeconds
	}
	if p.FirstIdleTimeoutSeconds != nil {
		in.FirstIdleTimeoutSeconds = *p.FirstIdleTimeoutSeconds
	}
	if p.FastIdleTimeoutSeconds != nil {
		in.FastIdleTimeoutSeconds = *p.FastIdleTimeoutSeconds
	}
	if p.MaxLifetimeSeconds != nil {
		in.MaxLifetimeSeconds = *p.MaxLifetimeSeconds
	}
	if p.CacheDiskEnabled != nil {
		in.CacheDiskEnabled = *p.CacheDiskEnabled
	}
	if p.CacheDiskSizeGB != nil {
		in.CacheDiskSizeGB = *p.CacheDiskSizeGB
	} else if in.CacheDiskEnabled && in.CacheDiskSizeGB == 0 {
		in.CacheDiskSizeGB = DefaultTemplateCacheDiskSizeGB
	}
}

func applyTemplateConfigPatch(cfg *gcp.TemplateConfig, p UpdateCloudTemplateParams) error {
	if p.MachineType != nil {
		cfg.MachineType = strings.TrimSpace(*p.MachineType)
	}
	if p.Image != nil {
		cfg.Image = strings.TrimSpace(*p.Image)
	}
	if p.DiskSizeGB != nil {
		if *p.DiskSizeGB == 0 {
			cfg.DiskSizeGB = DefaultTemplateDiskSizeGB
		} else {
			cfg.DiskSizeGB = *p.DiskSizeGB
		}
	}
	if p.DiskType != nil {
		cfg.DiskType = cmp.Or(strings.TrimSpace(*p.DiskType), DefaultTemplateDiskType)
	}
	if p.CacheDiskType != nil {
		cfg.CacheDiskType = *p.CacheDiskType
	}
	if p.SetZones {
		cfg.Zones = cleanStringList(p.Zones)
	}
	if p.ExternalIP != nil {
		cfg.ExternalIP = new(*p.ExternalIP)
	}
	if p.NetworkTier != nil {
		tier, err := normalizeNetworkTier(*p.NetworkTier)
		if err != nil {
			return err
		}
		cfg.NetworkTier = tier
	}
	if p.RunnerDownloadURL != nil {
		cfg.RunnerDownloadURL = strings.TrimSpace(*p.RunnerDownloadURL)
	}
	if p.StartupExtra != nil {
		cfg.StartupExtra = *p.StartupExtra
	}
	if p.SetNetworkTags {
		cfg.NetworkTags = cleanStringList(p.NetworkTags)
	}
	return nil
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

// ListCloudCacheDisks 查询缓存数据盘列表，支持按模板名称筛选与是否包含终态记录。
func (s *Service) ListCloudCacheDisks(ctx context.Context, includeTerminal bool, template string, limit int) ([]CloudCacheDiskDetail, error) {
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
	for _, p := range providers {
		provByID[p.ID] = p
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
	var disks []autoscale.CloudCacheDisk
	if filterTemplateID > 0 {
		disks, err = s.autoscale.ListCacheDisksByTemplate(ctx, filterTemplateID, includeTerminal, limit)
	} else {
		disks, err = s.autoscale.ListCacheDisks(ctx, includeTerminal, limit)
	}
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
		if qerr := as.MarkCacheDiskDeleting(ctx, disk.ID, manualCacheDiskDeleteReason); qerr != nil {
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
