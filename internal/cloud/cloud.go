// Package cloud 定义多云弹性 Runner 的通用 Provider 与 Driver 抽象。
package cloud

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Kind 标识云厂商驱动类型。
type Kind string

// KindGCP 表示 Google Cloud Platform（Compute Engine）驱动。
const KindGCP Kind = "gcp"

// DefaultClusterTag 是未显式配置 cluster_tag 时使用的默认集群标识标签。
const DefaultClusterTag = "kiln"

// DefaultCacheDiskDeviceName 是挂载持久化缓存数据盘时使用的默认设备名。
const DefaultCacheDiskDeviceName = "kiln-cache"

const (
	// AuthModeServiceAccountKey 表示使用传统服务账号 JSON 私钥认证。
	AuthModeServiceAccountKey = "service_account_key"
	// AuthModeWIFOIDC 表示使用自托管 OIDC + 工作负载身份联合无密钥认证。
	AuthModeWIFOIDC = "wif_oidc"

	// NetworkTierStandard 表示标准公网网络层级（默认）。
	NetworkTierStandard = "STANDARD"
	// NetworkTierPremium 表示高级公网网络层级。
	NetworkTierPremium = "PREMIUM"
)

// ProviderConfig 描述管理面持久化的云账号通用连接配置。
type ProviderConfig struct {
	ProjectID                 string `json:"project_id"`
	Network                   string `json:"network,omitempty"`
	Subnetwork                string `json:"subnetwork,omitempty"`
	ClusterTag                string `json:"cluster_tag,omitempty"`
	ServiceAccountEmail       string `json:"service_account_email,omitempty"`
	AuthMode                  string `json:"auth_mode,omitempty"`
	WIFAudience               string `json:"wif_audience,omitempty"`
	ImpersonateServiceAccount string `json:"impersonate_service_account,omitempty"`
	WIFSubject                string `json:"wif_subject,omitempty"`
}

// EffectiveAuthMode 返回规范化后的认证模式（未配置时回退为 service_account_key）。
func (c ProviderConfig) EffectiveAuthMode() string {
	if c.AuthMode == "" {
		return AuthModeServiceAccountKey
	}
	return c.AuthMode
}

// TemplateConfig 描述管理面持久化的实例模板通用云端配置。
type TemplateConfig struct {
	MachineType       string   `json:"machine_type"`
	Image             string   `json:"image"`
	DiskSizeGB        int64    `json:"disk_size_gb,omitempty"`
	DiskType          string   `json:"disk_type,omitempty"`
	CacheDiskType     string   `json:"cache_disk_type,omitempty"`
	Zones             []string `json:"zones"`
	ExternalIP        *bool    `json:"external_ip,omitempty"`
	NetworkTier       string   `json:"network_tier,omitempty"`
	RunnerDownloadURL string   `json:"runner_download_url,omitempty"`
	StartupExtra      string   `json:"startup_extra,omitempty"`
	NetworkTags       []string `json:"network_tags,omitempty"`
}

// HasExternalIP 返回实例是否分配公网临时 IP（未设置时默认为 true）。
func (c TemplateConfig) HasExternalIP() bool {
	return c.ExternalIP == nil || *c.ExternalIP
}

// EffectiveNetworkTier 返回规范化后的公网网络层级（未设置时默认为 STANDARD）。
func (c TemplateConfig) EffectiveNetworkTier() string {
	tier := strings.ToUpper(strings.TrimSpace(c.NetworkTier))
	if tier == "" {
		return NetworkTierStandard
	}
	return tier
}

// ErrorKind 对云 API 错误做稳定分类，供上层决定重试、冷却或降级策略。
type ErrorKind string

const (
	ErrAuth          ErrorKind = "auth"
	ErrStockout      ErrorKind = "stockout"
	ErrQuota         ErrorKind = "quota"
	ErrNotFound      ErrorKind = "not_found"
	ErrDiskInUse     ErrorKind = "disk_in_use"
	ErrInvalidConfig ErrorKind = "invalid_config"
	ErrTransient     ErrorKind = "transient"
)

// Error 让 ErrorKind 可直接配合 errors.Is 使用。
func (k ErrorKind) Error() string {
	return string(k)
}

// CloudError 携带错误分类、说明和底层错误。
type CloudError struct {
	Kind    ErrorKind
	Message string
	Err     error
}

// Error 返回可读的错误描述。
func (e *CloudError) Error() string {
	switch {
	case e.Message != "" && e.Err != nil:
		return fmt.Sprintf("%s：%s：%v", e.Kind, e.Message, e.Err)
	case e.Message != "":
		return fmt.Sprintf("%s：%s", e.Kind, e.Message)
	case e.Err != nil:
		return fmt.Sprintf("%s：%v", e.Kind, e.Err)
	default:
		return string(e.Kind)
	}
}

// Unwrap 暴露底层错误，保留 errors.Is / errors.AsType 语义。
func (e *CloudError) Unwrap() error {
	return e.Err
}

// Is 支持按 ErrorKind 或同类别的 *CloudError 匹配。
func (e *CloudError) Is(target error) bool {
	if k, ok := target.(ErrorKind); ok {
		return e.Kind == k
	}
	if other, ok := target.(*CloudError); ok {
		return other.Kind != "" && e.Kind == other.Kind
	}
	return false
}

// IsKind 判断错误是否属于指定分类（优先以最外层 *CloudError 为准）。
func IsKind(err error, kind ErrorKind) bool {
	if ce, ok := errors.AsType[*CloudError](err); ok {
		return ce.Kind == kind
	}
	return errors.Is(err, kind)
}

// CacheDiskAttachment 描述实例挂载的持久化缓存数据盘。
// ProviderRef 非空表示复用已有盘（Reuse）；为空表示随实例一步原子新建（CreateNew）。
type CacheDiskAttachment struct {
	Name        string
	Zone        string
	ProviderRef string
	DeviceName  string
	SizeGB      int64
	DiskType    string
}

// CreateSpec 描述创建一台云上临时 Runner 实例所需的全部参数。
type CreateSpec struct {
	Name                    string
	ClusterTag              string
	ProviderID              int64
	TemplateID              int64
	Platform                string
	Spot                    bool
	RequestID               string
	TemplateConfig          json.RawMessage
	CandidateZones          []string
	CacheDisk               *CacheDiskAttachment
	ServerURL               string
	EnrollToken             string
	RunnerName              string
	IdleTimeoutSeconds      int
	FirstIdleTimeoutSeconds int
	MaxLifetimeSeconds      int
}

// CreateResult 是创建实例成功后的远端标识。
type CreateResult struct {
	Zone            string
	ProviderRef     string
	DiskProviderRef string
}

// DeleteSpec 指定要删除的远端实例及其集群归属校验标签。
type DeleteSpec struct {
	Name        string
	Zone        string
	ProviderRef string
	ClusterTag  string
}

// DeleteDiskSpec 指定要删除的远端缓存数据盘及其集群归属校验标签。
type DeleteDiskSpec struct {
	Name        string
	Zone        string
	ProviderRef string
	ClusterTag  string
}

// ListFilter 过滤列举的远端托管实例或缓存数据盘。
type ListFilter struct {
	ClusterTag string
}

// RemoteInstance 表示云端当前存在的一台 Kiln 托管实例。
type RemoteInstance struct {
	Name        string
	Zone        string
	ProviderRef string
	Status      string
	Labels      map[string]string
	CreatedAt   time.Time
}

// RemoteDisk 表示云端当前存在的一块 Kiln 托管缓存数据盘。
type RemoteDisk struct {
	Name        string
	Zone        string
	ProviderRef string
	Status      string
	Labels      map[string]string
	Users       []string
	CreatedAt   time.Time
}

// CacheDiskProvider 是支持持久化缓存数据盘删除与列举的可选 Provider 扩展接口。
type CacheDiskProvider interface {
	DeleteDisk(ctx context.Context, spec DeleteDiskSpec) error
	ListDisks(ctx context.Context, filter ListFilter) ([]RemoteDisk, error)
}

// TemplateCacheConfig 描述从模板配置中解析出的缓存数据盘类型与去重后的候选可用区。
type TemplateCacheConfig struct {
	DiskType string
	Zones    []string
}

// CacheDiskDriver 是支持解析模板缓存数据盘配置的可选 Driver 扩展接口。
type CacheDiskDriver interface {
	ParseTemplateCacheConfig(cfgJSON []byte) TemplateCacheConfig
}

// ParseTemplateCacheConfig 优先委托 Driver 解析模板缓存盘配置；未实现扩展接口时按通用 JSON 解析且不套用厂商默认值。
func ParseTemplateCacheConfig(d Driver, cfgJSON []byte) TemplateCacheConfig {
	if cdd, ok := d.(CacheDiskDriver); ok {
		return cdd.ParseTemplateCacheConfig(cfgJSON)
	}
	return parseGenericTemplateCacheConfig(cfgJSON)
}

func parseGenericTemplateCacheConfig(cfgJSON []byte) TemplateCacheConfig {
	var cfg struct {
		DiskType      string   `json:"disk_type"`
		CacheDiskType string   `json:"cache_disk_type"`
		Zones         []string `json:"zones"`
	}
	if len(cfgJSON) > 0 {
		_ = json.Unmarshal(cfgJSON, &cfg)
	}
	zones := make([]string, 0, len(cfg.Zones))
	for _, z := range cfg.Zones {
		if z = strings.TrimSpace(z); z != "" && !slices.Contains(zones, z) {
			zones = append(zones, z)
		}
	}
	return TemplateCacheConfig{
		DiskType: cmp.Or(strings.TrimSpace(cfg.CacheDiskType), strings.TrimSpace(cfg.DiskType)),
		Zones:    zones,
	}
}

// Driver 负责某类云厂商的配置校验与 Provider 构造。
type Driver interface {
	Kind() Kind
	ValidateProviderConfig(cfgJSON []byte, credsJSON []byte) (hint string, err error)
	ValidateTemplateConfig(cfgJSON []byte) error
	Open(cfgJSON []byte, credsJSON []byte) (Provider, error)
}

// TemplateConfigNormalizer 是支持校验并归一化模板配置 JSON 的可选 Driver 扩展接口。
type TemplateConfigNormalizer interface {
	NormalizeTemplateConfig(cfgJSON []byte) ([]byte, error)
}

// NormalizeTemplateConfig 优先委托 Driver 归一化并校验模板配置；未实现扩展接口时仅调用 ValidateTemplateConfig。
func NormalizeTemplateConfig(d Driver, cfgJSON []byte) ([]byte, error) {
	if n, ok := d.(TemplateConfigNormalizer); ok {
		return n.NormalizeTemplateConfig(cfgJSON)
	}
	if err := d.ValidateTemplateConfig(cfgJSON); err != nil {
		return nil, err
	}
	return cfgJSON, nil
}

// ClusterTagNormalizer 是支持按云厂商标签规则规范化 cluster_tag 的可选 Driver 扩展接口。
type ClusterTagNormalizer interface {
	NormalizeClusterTag(tag string) string
}

// NormalizeClusterTag 优先委托 Driver 规范化集群标签；未实现扩展接口时仅去空白并回退默认值。
func NormalizeClusterTag(d Driver, tag string) string {
	tag = cmp.Or(strings.TrimSpace(tag), DefaultClusterTag)
	if n, ok := d.(ClusterTagNormalizer); ok {
		return n.NormalizeClusterTag(tag)
	}
	return tag
}

// CacheDiskDiagnosticDriver 是支持在存在缓存盘模板时补强连通性诊断报告的可选 Driver 扩展接口。
type CacheDiskDiagnosticDriver interface {
	EnforceCacheDiskDiagnostic(cfgJSON []byte, report *ConnectionReport)
}

// EnforceCacheDiskDiagnostic 优先委托 Driver 对启用缓存盘模板的云账号诊断报告做补强检查。
func EnforceCacheDiskDiagnostic(d Driver, cfgJSON []byte, report *ConnectionReport) {
	if d == nil || report == nil {
		return
	}
	if cdd, ok := d.(CacheDiskDiagnosticDriver); ok {
		cdd.EnforceCacheDiskDiagnostic(cfgJSON, report)
	}
}

// ConnectionCheckStatus 表示单项只读连通性检查的状态。
type ConnectionCheckStatus string

const (
	CheckStatusVerified   ConnectionCheckStatus = "verified"
	CheckStatusUnverified ConnectionCheckStatus = "unverified"
	CheckStatusFailed     ConnectionCheckStatus = "failed"
)

// ConnectionCheck 描述测试连接中的一项只读检查结果。
type ConnectionCheck struct {
	Name    string                `json:"name"`
	Status  ConnectionCheckStatus `json:"status"`
	Message string                `json:"message,omitempty"`
}

// ConnectionReport 描述结构化的云账号只读连通性诊断结果。
type ConnectionReport struct {
	OK           bool              `json:"ok"`
	AuthMode     string            `json:"auth_mode,omitempty"`
	Identity     string            `json:"identity,omitempty"`
	Checks       []ConnectionCheck `json:"checks,omitempty"`
	Verified     []string          `json:"verified,omitempty"`
	Unverified   []string          `json:"unverified,omitempty"`
	ErrorMessage string            `json:"error_message,omitempty"`
}

// ConnectionDiagnostic 是支持结构化只读分项诊断的可选 Provider 扩展接口。
type ConnectionDiagnostic interface {
	DiagnoseConnection(ctx context.Context) (*ConnectionReport, error)
}

// DiagnoseConnection 优先执行 Provider 的结构化诊断；未实现扩展接口时回退到 TestConnection。
func DiagnoseConnection(ctx context.Context, p Provider) (*ConnectionReport, error) {
	if diag, ok := p.(ConnectionDiagnostic); ok {
		return diag.DiagnoseConnection(ctx)
	}
	err := p.TestConnection(ctx)
	if err != nil {
		return &ConnectionReport{
			OK: false,
			Checks: []ConnectionCheck{{
				Name:    "connection",
				Status:  CheckStatusFailed,
				Message: err.Error(),
			}},
			ErrorMessage: err.Error(),
		}, err
	}
	return &ConnectionReport{
		OK: true,
		Checks: []ConnectionCheck{{
			Name:    "connection",
			Status:  CheckStatusVerified,
			Message: "连通性检查通过",
		}},
		Verified: []string{"connection"},
	}, nil
}

// Provider 面向单个已配置云账号的实例生命周期操作。
type Provider interface {
	Kind() Kind
	TestConnection(ctx context.Context) error
	CreateInstance(ctx context.Context, spec CreateSpec) (CreateResult, error)
	DeleteInstance(ctx context.Context, spec DeleteSpec) error
	ListInstances(ctx context.Context, filter ListFilter) ([]RemoteInstance, error)
}

// Registry 持有显式注册的云驱动集合，构造后只读，可并发访问。
type Registry struct {
	drivers map[Kind]Driver
}

// NewRegistry 用显式传入的驱动构造注册表。
func NewRegistry(drivers ...Driver) *Registry {
	m := make(map[Kind]Driver, len(drivers))
	for _, d := range drivers {
		if d == nil {
			continue
		}
		m[d.Kind()] = d
	}
	return &Registry{drivers: m}
}

// Get 按驱动类型查找已注册的 Driver。
func (r *Registry) Get(kind Kind) (Driver, bool) {
	if r == nil {
		return nil, false
	}
	d, ok := r.drivers[kind]
	return d, ok
}

// Kinds 按字典序返回所有已注册的驱动类型。
func (r *Registry) Kinds() []Kind {
	if r == nil || len(r.drivers) == 0 {
		return nil
	}
	out := make([]Kind, 0, len(r.drivers))
	for k := range r.drivers {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
