package admin

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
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
