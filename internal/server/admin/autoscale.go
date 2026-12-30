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

	DefaultProviderMaxInstances    = 5
	DefaultTemplateMaxJobs         = 1
	DefaultTemplatePriority        = 100
	DefaultTemplateMaxInstances    = 2
	DefaultTemplateQueueGraceSec   = 60
	DefaultTemplateIdleTimeoutSec  = 600
	DefaultTemplateFirstIdleSec    = 300
	DefaultTemplateMaxLifetimeSec  = 21600
	DefaultTemplateDiskSizeGB      = 50
	DefaultTemplateDiskType        = "pd-balanced"
	DefaultTemplateCacheDiskSizeGB = 60

	MinIdleTimeoutSec          = 60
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

// AutoscaleStatus 描述弹性算力的全局开关状态与当月摘要。
type AutoscaleStatus struct {
	Configured     bool
	GlobalEnabled  bool
	SupportedKinds []string
	CurrentMonth   CloudMonthSummary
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
	ID                      int64
	ProviderID              int64
	ProviderName            string
	ProviderKind            string
	Name                    string
	Pool                    string
	ScaleMode               autoscale.ScaleMode
	Platforms               []string
	Executors               []string
	CPU                     float64
	MemoryBytes             int64
	MaxJobs                 int
	Spot                    bool
	HourlyCostUSD           float64
	Priority                int
	MaxInstances            int
	QueueGraceSeconds       int
	IdleTimeoutSeconds      int
	FirstIdleTimeoutSeconds int
	MaxLifetimeSeconds      int
	MachineType             string
	Image                   string
	DiskSizeGB              int64
	DiskType                string
	CacheDiskEnabled        bool
	CacheDiskSizeGB         int
	CacheDiskType           string
	Zones                   []string
	ExternalIP              bool
	RunnerDownloadURL       string
	StartupExtra            string
	NetworkTags             []string
	CooldownUntil           *time.Time
	LastError               string
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// CreateCloudTemplateParams 是创建弹性模板的输入参数。
type CreateCloudTemplateParams struct {
	ProviderID              int64
	ProviderName            string
	Name                    string
	Pool                    string
	ScaleMode               autoscale.ScaleMode
	Platforms               []string
	Executors               []string
	CPU                     float64
	MemoryBytes             int64
	MaxJobs                 *int
	Spot                    *bool
	HourlyCostUSD           float64
	Priority                *int
	MaxInstances            *int
	QueueGraceSeconds       *int
	IdleTimeoutSeconds      *int
	FirstIdleTimeoutSeconds *int
	MaxLifetimeSeconds      *int
	MachineType             string
	Image                   string
	DiskSizeGB              *int64
	DiskType                string
	CacheDiskEnabled        bool
	CacheDiskSizeGB         *int
	CacheDiskType           string
	Zones                   []string
	ExternalIP              *bool
	RunnerDownloadURL       string
	StartupExtra            string
	NetworkTags             []string
}

// UpdateCloudTemplateParams 是更新弹性模板的输入参数（nil 字段保持原值）。
type UpdateCloudTemplateParams struct {
	ProviderID              *int64
	ProviderName            *string
	Name                    *string
	Pool                    *string
	ScaleMode               *autoscale.ScaleMode
	Platforms               []string
	SetPlatforms            bool
	Executors               []string
	SetExecutors            bool
	CPU                     *float64
	MemoryBytes             *int64
	MaxJobs                 *int
	Spot                    *bool
	HourlyCostUSD           *float64
	Priority                *int
	MaxInstances            *int
	QueueGraceSeconds       *int
	IdleTimeoutSeconds      *int
	FirstIdleTimeoutSeconds *int
	MaxLifetimeSeconds      *int
	MachineType             *string
	Image                   *string
	DiskSizeGB              *int64
	DiskType                *string
	CacheDiskEnabled        *bool
	CacheDiskSizeGB         *int
	CacheDiskType           *string
	Zones                   []string
	SetZones                bool
	ExternalIP              *bool
	RunnerDownloadURL       *string
	StartupExtra            *string
	NetworkTags             []string
	SetNetworkTags          bool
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
		ID:                      tpl.ID,
		ProviderID:              tpl.ProviderID,
		ProviderName:            prov.Name,
		ProviderKind:            prov.Kind,
		Name:                    tpl.Name,
		Pool:                    tpl.Pool,
		ScaleMode:               tpl.ScaleMode,
		Platforms:               platforms,
		Executors:               executors,
		CPU:                     tpl.CPU,
		MemoryBytes:             tpl.MemoryBytes,
		MaxJobs:                 tpl.MaxJobs,
		Spot:                    tpl.Spot,
		HourlyCostUSD:           tpl.HourlyCostUSD,
		Priority:                tpl.Priority,
		MaxInstances:            tpl.MaxInstances,
		QueueGraceSeconds:       tpl.QueueGraceSeconds,
		IdleTimeoutSeconds:      tpl.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds: tpl.FirstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      tpl.MaxLifetimeSeconds,
		MachineType:             cfg.MachineType,
		Image:                   cfg.Image,
		DiskSizeGB:              cfg.DiskSizeGB,
		DiskType:                cfg.DiskType,
		CacheDiskEnabled:        tpl.CacheDiskEnabled,
		CacheDiskSizeGB:         tpl.CacheDiskSizeGB,
		CacheDiskType:           cfg.CacheDiskType,
		Zones:                   zones,
		ExternalIP:              cfg.HasExternalIP(),
		RunnerDownloadURL:       cfg.RunnerDownloadURL,
		StartupExtra:            cfg.StartupExtra,
		NetworkTags:             tags,
		CooldownUntil:           tpl.CooldownUntil,
		LastError:               tpl.LastError,
		CreatedAt:               tpl.CreatedAt,
		UpdatedAt:               tpl.UpdatedAt,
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
	out.SupportedKinds = s.supportedCloudKinds()
	out.CurrentMonth = CloudMonthSummary{Month: month}
	if s.autoscale == nil {
		return out, nil
	}
	var err error
	if out.GlobalEnabled, err = s.autoscale.GlobalEnabled(ctx); err != nil {
		return nil, err
	}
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

// AutoscaleStatus 返回全局弹性开关、配置就绪状态、支持的云驱动类型和当月汇总。
func (s *Service) AutoscaleStatus(ctx context.Context) (*AutoscaleStatus, error) {
	month := time.Now().UTC().Format("2006-01")
	st := &AutoscaleStatus{
		Configured:     s.masterKeyConfigured() && s.autoscale != nil,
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
	if err := s.autoscale.SetGlobalEnabled(ctx, enabled); err != nil {
		return false, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.global", map[string]any{"enabled": enabled})
	s.kickAll()
	return enabled, nil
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

	authMode := strings.TrimSpace(params.AuthMode)
	if authMode == "" {
		authMode = gcp.AuthModeServiceAccountKey
	}
	creds := []byte(strings.TrimSpace(string(params.Credentials)))
	cfg := gcp.ProviderConfig{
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
			return nil, invalid(errors.New("WIF 无密钥模式不接受服务账号私钥 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return nil, err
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
			return nil, invalid(errors.New("service_account_key 模式不支持 WIF 字段，如需使用无密钥认证请设置 auth_mode=wif_oidc"))
		}
		if len(creds) == 0 {
			return nil, invalid(errors.New("新建云账号时必须提供凭据 JSON"))
		}
		if err := s.requireMasterKey(); err != nil {
			return nil, err
		}
	default:
		return nil, invalid(fmt.Errorf("不支持的认证模式 %q，仅支持 %q 或 %q", authMode, gcp.AuthModeServiceAccountKey, gcp.AuthModeWIFOIDC))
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

	prov, err := s.autoscale.CreateProvider(ctx, autoscale.ProviderInput{
		Name:            name,
		Kind:            kind,
		Enabled:         enabled,
		MaxInstances:    maxInst,
		Config:          cfgJSON,
		Credentials:     creds,
		CredentialsHint: hint,
	})
	if err != nil {
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "云账号", Name: name})
		}
		return nil, err
	}
	if report != nil {
		if herr := s.autoscale.UpdateProviderHealth(ctx, prov.ID, time.Now().UTC(), ""); herr != nil {
			s.log.Warn("记录新建云账号连通性检查结果失败", "provider_id", prov.ID, "err", herr)
		} else if refreshed, gerr := s.autoscale.GetProvider(ctx, prov.ID); gerr == nil {
			prov = refreshed
		}
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.create", map[string]any{
		"id": prov.ID, "name": prov.Name, "kind": prov.Kind, "auth_mode": authMode,
		"enabled": prov.Enabled, "max_instances": prov.MaxInstances,
		"validated": params.ValidateConnection, "rotated_credentials": false,
	})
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

func (s *Service) activeProviderInstanceCount(ctx context.Context, providerID int64) (int, error) {
	var active int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
		WHERE provider_id=$1 AND state IN ('creating','booting','online','draining','deleting')`, providerID).Scan(&active)
	return active, err
}

func (s *Service) activeProviderCacheDiskCount(ctx context.Context, providerID int64) (int, error) {
	var active int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM cloud_cache_disks
		WHERE provider_id=$1 AND state IN ('creating','attached','idle','deleting')`, providerID).Scan(&active)
	return active, err
}

func (s *Service) unbilledProviderInstanceCount(ctx context.Context, providerID int64) (int, error) {
	var unbilled int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
		WHERE provider_id=$1 AND state IN ('terminated','failed') AND billed_reported=false`, providerID).Scan(&unbilled)
	return unbilled, err
}

func (s *Service) activeTemplateInstanceCount(ctx context.Context, templateID int64) (int, error) {
	var active int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
		WHERE template_id=$1 AND state IN ('creating','booting','online','draining','deleting')`, templateID).Scan(&active)
	return active, err
}

func (s *Service) activeTemplateCacheDiskCount(ctx context.Context, templateID int64) (int, error) {
	var active int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM cloud_cache_disks
		WHERE template_id=$1 AND state IN ('creating','attached','idle','deleting')`, templateID).Scan(&active)
	return active, err
}

func (s *Service) unbilledTemplateInstanceCount(ctx context.Context, templateID int64) (int, error) {
	var unbilled int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
		WHERE template_id=$1 AND state IN ('terminated','failed') AND billed_reported=false`, templateID).Scan(&unbilled)
	return unbilled, err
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

func templateActiveDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 台活跃弹性实例，请先将模板切换为 off 并等待或手动终止后再删除", name, count))
}

func templateActiveCacheDisksDeleteError(name string, count int) error {
	return connect.NewError(connect.CodeFailedPrecondition,
		fmt.Errorf("模板 %s 仍有 %d 块未释放缓存数据盘，请先执行 kiln cloud disk list --template %s 查看并通过 kiln cloud disk delete <盘名> 清理后再删除", name, count, name))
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
		active, err := s.activeProviderInstanceCount(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		if active > 0 {
			return nil, providerActiveUpdateError(existing.Name, active)
		}
		disks, err := s.activeProviderCacheDiskCount(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		if disks > 0 {
			return nil, providerActiveCacheDisksUpdateError(existing.Name, disks)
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

	prov, err := s.autoscale.UpdateProviderGuarded(ctx, existing.ID, in, identityChanged)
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
	if report != nil {
		if herr := s.autoscale.UpdateProviderHealth(ctx, prov.ID, time.Now().UTC(), ""); herr != nil {
			s.log.Warn("记录更新云账号连通性检查结果失败", "provider_id", prov.ID, "err", herr)
		} else if refreshed, gerr := s.autoscale.GetProvider(ctx, prov.ID); gerr == nil {
			prov = refreshed
		}
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.update", map[string]any{
		"id": prov.ID, "name": prov.Name, "kind": prov.Kind, "auth_mode": targetAuthMode,
		"enabled": prov.Enabled, "max_instances": prov.MaxInstances,
		"validated": params.ValidateConnection, "rotated_credentials": len(newCreds) > 0,
	})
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
	if err := s.autoscale.UpdateProviderCredentials(ctx, existing.ID, trimmed, hint); err != nil {
		return nil, err
	}
	refreshed, err := s.autoscale.GetProvider(ctx, existing.ID)
	if err != nil {
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.rotate_credentials", map[string]any{
		"id": refreshed.ID, "name": refreshed.Name, "credentials_hint": refreshed.CredentialsHint,
	})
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
	if err := s.autoscale.SetProviderEnabled(ctx, existing.ID, enabled); err != nil {
		return nil, err
	}
	refreshed, err := s.autoscale.GetProvider(ctx, existing.ID)
	if err != nil {
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.toggle", map[string]any{
		"id": refreshed.ID, "name": refreshed.Name, "enabled": enabled,
	})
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

func (s *Service) checkNoRemoteProviderInstances(ctx context.Context, target *autoscale.CloudProvider) error {
	drv, err := s.cloudDriver(target.Kind)
	if err != nil {
		return nil
	}
	creds, err := s.autoscale.DecryptProviderCredentials(ctx, target.ID)
	if err != nil {
		s.log.Warn("删除云账号前解密凭据失败，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return nil
	}
	client, err := drv.Open(target.Config, creds)
	if err != nil {
		s.log.Warn("删除云账号前打开云驱动失败，跳过远端孤儿检查", "provider", target.Name, "err", err)
		return nil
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
		s.log.Warn("删除云账号前查询远端实例失败，跳过远端孤儿拦截", "provider", target.Name, "err", err)
		return nil
	}
	if len(remotes) > 0 {
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("云账号 %s 在云端仍有 %d 台本集群托管实例（如 %s），请先清理后再删除", target.Name, len(remotes), remotes[0].Name))
	}
	return nil
}

// DeleteCloudProvider 在校验远端无本集群孤儿且事务内无活跃实例、未释放缓存盘与未结算记录后删除云账号并唤醒控制器。
func (s *Service) DeleteCloudProvider(ctx context.Context, id int64, name string, actor string) (*CloudProviderDetail, error) {
	target, err := s.resolveProvider(ctx, id, name)
	if err != nil {
		return nil, err
	}
	if err := s.checkNoRemoteProviderInstances(ctx, target); err != nil {
		return nil, err
	}
	if unbilled, err := s.unbilledProviderInstanceCount(ctx, target.ID); err != nil {
		return nil, err
	} else if unbilled > 0 {
		if active, aerr := s.activeProviderInstanceCount(ctx, target.ID); aerr != nil {
			return nil, aerr
		} else if active > 0 {
			return nil, providerActiveDeleteError(target.Name, active)
		}
		if disks, derr := s.activeProviderCacheDiskCount(ctx, target.ID); derr != nil {
			return nil, derr
		} else if disks > 0 {
			return nil, providerActiveCacheDisksDeleteError(target.Name, disks)
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("云账号 %s 仍有 %d 条未结算的弹性实例记录，请等待月度账本结算后再删除", target.Name, unbilled))
	}
	if err := s.autoscale.DeleteProviderGuarded(ctx, target.ID); err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, providerActiveDeleteError(target.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, providerActiveCacheDisksDeleteError(target.Name, derr.Count)
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("云账号 #%d 不存在", target.ID)
		}
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.provider.delete", map[string]any{"id": target.ID, "name": target.Name})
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
	if math.IsNaN(in.HourlyCostUSD) || math.IsInf(in.HourlyCostUSD, 0) || in.HourlyCostUSD < 0 {
		return invalid(errors.New("hourly_cost_usd 不能为负数"))
	}
	if in.MaxJobs < 1 {
		return invalid(errors.New("max_jobs 必须是不少于 1 的整数"))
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
	if in.MaxLifetimeSeconds < MinMaxLifetimeSec {
		return invalid(fmt.Errorf("max_lifetime_seconds 必须是不少于 %d 的整数", MinMaxLifetimeSec))
	}
	return validateTemplateCacheDiskFields(in.CacheDiskEnabled, in.CacheDiskSizeGB)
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

	in := autoscale.TemplateInput{
		ProviderID:              prov.ID,
		Name:                    strings.TrimSpace(params.Name),
		Pool:                    pool,
		ScaleMode:               mode,
		Platforms:               cleanStringList(params.Platforms),
		Executors:               cleanStringList(params.Executors),
		CPU:                     params.CPU,
		MemoryBytes:             params.MemoryBytes,
		MaxJobs:                 maxJobs,
		Spot:                    spot,
		HourlyCostUSD:           params.HourlyCostUSD,
		Priority:                priority,
		MaxInstances:            maxInst,
		QueueGraceSeconds:       queueGrace,
		IdleTimeoutSeconds:      idleSec,
		FirstIdleTimeoutSeconds: firstIdleSec,
		MaxLifetimeSeconds:      maxLifeSec,
		CacheDiskEnabled:        params.CacheDiskEnabled,
		CacheDiskSizeGB:         cacheDiskSizeGB,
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
		RunnerDownloadURL: strings.TrimSpace(params.RunnerDownloadURL),
		StartupExtra:      params.StartupExtra,
		NetworkTags:       cleanStringList(params.NetworkTags),
	}
	cfgJSON, err := validateAndNormalizeTemplateConfig(prov.Kind, drv, tplCfg)
	if err != nil {
		return nil, err
	}
	in.ProviderConfig = cfgJSON

	tpl, err := s.autoscale.CreateTemplate(ctx, in)
	if err != nil {
		if isPGUniqueViolation(err) {
			return nil, connect.NewError(connect.CodeAlreadyExists, &CloudDuplicateNameError{Resource: "模板", Name: in.Name})
		}
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.template.create", map[string]any{
		"id": tpl.ID, "name": tpl.Name, "provider_id": tpl.ProviderID, "scale_mode": string(tpl.ScaleMode),
		"cache_disk_enabled": tpl.CacheDiskEnabled, "cache_disk_size_gb": tpl.CacheDiskSizeGB,
	})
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
		ProviderID:              prov.ID,
		Name:                    existing.Name,
		Pool:                    existing.Pool,
		ScaleMode:               existing.ScaleMode,
		Platforms:               slices.Clone(existing.Platforms),
		Executors:               slices.Clone(existing.Executors),
		CPU:                     existing.CPU,
		MemoryBytes:             existing.MemoryBytes,
		MaxJobs:                 existing.MaxJobs,
		Spot:                    existing.Spot,
		HourlyCostUSD:           existing.HourlyCostUSD,
		Priority:                existing.Priority,
		MaxInstances:            existing.MaxInstances,
		QueueGraceSeconds:       existing.QueueGraceSeconds,
		IdleTimeoutSeconds:      existing.IdleTimeoutSeconds,
		FirstIdleTimeoutSeconds: existing.FirstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      existing.MaxLifetimeSeconds,
		CacheDiskEnabled:        existing.CacheDiskEnabled,
		CacheDiskSizeGB:         existing.CacheDiskSizeGB,
	}
	applyTemplateInputPatch(&in, params)
	if err := validateTemplateFields(in); err != nil {
		return nil, err
	}

	var tplCfg gcp.TemplateConfig
	if len(existing.ProviderConfig) > 0 {
		_ = json.Unmarshal(existing.ProviderConfig, &tplCfg)
	}
	applyTemplateConfigPatch(&tplCfg, params)
	cfgJSON, err := validateAndNormalizeTemplateConfig(prov.Kind, drv, tplCfg)
	if err != nil {
		return nil, err
	}
	in.ProviderConfig = cfgJSON

	providerChanged := prov.ID != existing.ProviderID
	tpl, err := s.autoscale.UpdateTemplateGuarded(ctx, existing.ID, in, providerChanged)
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
	s.auditBestEffort(ctx, actor, "autoscaling.template.update", map[string]any{
		"id": tpl.ID, "name": tpl.Name, "provider_id": tpl.ProviderID, "scale_mode": string(tpl.ScaleMode),
		"cache_disk_enabled": tpl.CacheDiskEnabled, "cache_disk_size_gb": tpl.CacheDiskSizeGB,
	})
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
	if p.Spot != nil {
		in.Spot = *p.Spot
	}
	if p.HourlyCostUSD != nil {
		in.HourlyCostUSD = *p.HourlyCostUSD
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

func applyTemplateConfigPatch(cfg *gcp.TemplateConfig, p UpdateCloudTemplateParams) {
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
	if p.RunnerDownloadURL != nil {
		cfg.RunnerDownloadURL = strings.TrimSpace(*p.RunnerDownloadURL)
	}
	if p.StartupExtra != nil {
		cfg.StartupExtra = *p.StartupExtra
	}
	if p.SetNetworkTags {
		cfg.NetworkTags = cleanStringList(p.NetworkTags)
	}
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
	if err := s.autoscale.SetTemplateScaleMode(ctx, existing.ID, mode); err != nil {
		return nil, err
	}
	refreshed, err := s.autoscale.GetTemplate(ctx, existing.ID)
	if err != nil {
		return nil, err
	}
	prov, _ := s.autoscale.GetProvider(ctx, refreshed.ProviderID)
	var provVal autoscale.CloudProvider
	if prov != nil {
		provVal = *prov
	}
	s.auditBestEffort(ctx, actor, "autoscaling.template.mode", map[string]any{
		"id": refreshed.ID, "name": refreshed.Name, "scale_mode": string(mode),
	})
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
	if unbilled, err := s.unbilledTemplateInstanceCount(ctx, target.ID); err != nil {
		return nil, err
	} else if unbilled > 0 {
		if active, aerr := s.activeTemplateInstanceCount(ctx, target.ID); aerr != nil {
			return nil, aerr
		} else if active > 0 {
			return nil, templateActiveDeleteError(target.Name, active)
		}
		if disks, derr := s.activeTemplateCacheDiskCount(ctx, target.ID); derr != nil {
			return nil, derr
		} else if disks > 0 {
			return nil, templateActiveCacheDisksDeleteError(target.Name, disks)
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("模板 %s 仍有 %d 条未结算的弹性实例记录，请等待月度账本结算后再删除", target.Name, unbilled))
	}
	if err := s.autoscale.DeleteTemplateGuarded(ctx, target.ID); err != nil {
		if aerr, ok := errors.AsType[*autoscale.ActiveInstancesError](err); ok {
			return nil, templateActiveDeleteError(target.Name, aerr.Count)
		}
		if derr, ok := errors.AsType[*autoscale.ActiveCacheDisksError](err); ok {
			return nil, templateActiveCacheDisksDeleteError(target.Name, derr.Count)
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("模板 #%d 不存在", target.ID)
		}
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.template.delete", map[string]any{"id": target.ID, "name": target.Name})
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
	if err := s.autoscale.DrainInstanceAndRunner(ctx, inst.ID, "manual"); err != nil {
		if errors.Is(err, autoscale.ErrInvalidTransition) {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("弹性实例 %s 当前状态为 %s，无法终止", inst.Name, inst.State))
		}
		if errors.Is(err, autoscale.ErrNotFound) {
			return nil, notFound("弹性实例 #%d 不存在", inst.ID)
		}
		return nil, err
	}
	refreshed, err := s.autoscale.GetInstance(ctx, inst.ID)
	if err != nil {
		refreshed = inst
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
	s.auditBestEffort(ctx, actor, "autoscaling.instance.terminate", map[string]any{"id": refreshed.ID, "name": refreshed.Name})
	s.kickAll()
	detail := toCloudInstanceDetail(*refreshed, provVal, tplVal)
	return &detail, nil
}

func (s *Service) listCacheDisksByTemplate(ctx context.Context, templateID int64, includeTerminal bool, limit int) ([]autoscale.CloudCacheDisk, error) {
	const cols = `id, provider_id, template_id, name, zone, provider_ref, size_gb, disk_type,
		state, attached_instance_id, boot_failures, cooldown_until, last_used_at, created_at, deleted_at, last_error`
	q := `SELECT ` + cols + ` FROM cloud_cache_disks WHERE template_id=$1 ORDER BY last_used_at DESC, id DESC LIMIT $2`
	if !includeTerminal {
		q = `SELECT ` + cols + ` FROM cloud_cache_disks
			WHERE template_id=$1 AND state IN ('creating','attached','idle','deleting')
			ORDER BY last_used_at DESC, id DESC LIMIT $2`
	}
	rows, err := s.db.Query(ctx, q, templateID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []autoscale.CloudCacheDisk
	for rows.Next() {
		var d autoscale.CloudCacheDisk
		if err := rows.Scan(&d.ID, &d.ProviderID, &d.TemplateID, &d.Name, &d.Zone, &d.ProviderRef, &d.SizeGB, &d.DiskType,
			&d.State, &d.AttachedInstanceID, &d.BootFailures, &d.CooldownUntil, &d.LastUsedAt, &d.CreatedAt, &d.DeletedAt, &d.LastError); err != nil {
			return nil, err
		}
		list = append(list, d)
	}
	return list, rows.Err()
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
		disks, err = s.listCacheDisksByTemplate(ctx, filterTemplateID, includeTerminal, limit)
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
	if err := s.autoscale.MarkCacheDiskDeleting(ctx, disk.ID, manualCacheDiskDeleteReason); err != nil {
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
	refreshed, err := s.autoscale.GetCacheDisk(ctx, disk.ID)
	if err != nil {
		refreshed = disk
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
	s.auditBestEffort(ctx, actor, "cloud.cache_disk.delete", map[string]any{
		"id": refreshed.ID, "name": refreshed.Name,
		"provider_id": refreshed.ProviderID, "template_id": refreshed.TemplateID,
		"zone": refreshed.Zone, "previous_state": string(disk.State),
	})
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

// RotateCloudOIDCKey 轮换 Server OIDC 签名密钥（保留旧公钥于 retiring 重叠窗口）并写审计日志。
func (s *Service) RotateCloudOIDCKey(ctx context.Context, actor string) (*CloudOIDCInfo, error) {
	if err := s.requireOIDC(); err != nil {
		return nil, err
	}
	if err := s.requireMasterKey(); err != nil {
		return nil, err
	}
	meta, err := s.oidc.RotateKey(ctx)
	if err != nil {
		return nil, err
	}
	info, err := s.buildCloudOIDCInfo(ctx, false)
	if err != nil {
		return nil, err
	}
	s.auditBestEffort(ctx, actor, "autoscaling.oidc.rotate", map[string]any{
		"active_kid": meta.Kid, "alg": meta.Alg,
	})
	return info, nil
}
