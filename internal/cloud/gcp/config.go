package gcp

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/endpoint"
)

const (
	defaultNetwork            = "global/networks/default"
	defaultDiskSizeGB         = 50
	defaultDiskType           = "pd-balanced"
	defaultAPIURL             = "https://compute.googleapis.com"
	defaultResourceManagerURL = "https://cloudresourcemanager.googleapis.com"
	maxGCPLabelLen            = 63

	// AuthModeServiceAccountKey 表示使用传统服务账号 JSON 私钥认证（默认兼容模式）。
	AuthModeServiceAccountKey = cloud.AuthModeServiceAccountKey
	// AuthModeWIFOIDC 表示使用自托管 OIDC + GCP Workload Identity Federation 无密钥认证。
	AuthModeWIFOIDC = cloud.AuthModeWIFOIDC

	// NetworkTierStandard 表示 GCP Standard 网络层级（默认）。
	NetworkTierStandard = cloud.NetworkTierStandard
	// NetworkTierPremium 表示 GCP Premium 网络层级。
	NetworkTierPremium = cloud.NetworkTierPremium
)

// ProviderConfig 描述 GCP Compute Engine 项目级连接配置。
type ProviderConfig struct {
	ProjectID                 string `json:"project_id"`
	Network                   string `json:"network,omitempty"`
	Subnetwork                string `json:"subnetwork,omitempty"`
	ClusterTag                string `json:"cluster_tag,omitempty"`
	ServiceAccountEmail       string `json:"service_account_email,omitempty"`
	APIURL                    string `json:"api_url,omitempty"`
	TokenURL                  string `json:"token_url,omitempty"`
	AuthMode                  string `json:"auth_mode,omitempty"`
	WIFAudience               string `json:"wif_audience,omitempty"`
	ImpersonateServiceAccount string `json:"impersonate_service_account,omitempty"`
	WIFSubject                string `json:"wif_subject,omitempty"`
	STSURL                    string `json:"sts_url,omitempty"`
	IAMCredentialsURL         string `json:"iam_credentials_url,omitempty"`
}

// EffectiveAuthMode 返回规范化后的认证模式（未配置时回退为 service_account_key）。
func (c ProviderConfig) EffectiveAuthMode() string {
	if c.AuthMode == "" {
		return AuthModeServiceAccountKey
	}
	return c.AuthMode
}

// ParseProviderConfig 解析并补全 GCP Provider 配置的默认值。
func ParseProviderConfig(cfgJSON []byte) (ProviderConfig, error) {
	if len(cfgJSON) == 0 {
		return ProviderConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "缺少 GCP Provider 配置"}
	}
	var cfg ProviderConfig
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return ProviderConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "解析 GCP Provider 配置失败", Err: err}
	}
	cfg.ProjectID = strings.TrimSpace(cfg.ProjectID)
	if cfg.ProjectID == "" {
		return ProviderConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP Provider 配置缺少 project_id"}
	}
	if strings.ContainsAny(cfg.ProjectID, "/ \t\r\n") {
		return ProviderConfig{}, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("GCP project_id 无效：%q", cfg.ProjectID),
		}
	}
	cfg.Network = strings.TrimSpace(cfg.Network)
	if cfg.Network == "" {
		cfg.Network = defaultNetwork
	}
	cfg.Subnetwork = strings.TrimSpace(cfg.Subnetwork)
	cfg.ClusterTag = strings.TrimSpace(cfg.ClusterTag)
	if cfg.ClusterTag == "" {
		cfg.ClusterTag = cloud.DefaultClusterTag
	}
	if SanitizeLabel(cfg.ClusterTag) == "" {
		return ProviderConfig{}, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("GCP cluster_tag 清理后为空：%q", cfg.ClusterTag),
		}
	}
	cfg.ServiceAccountEmail = strings.TrimSpace(cfg.ServiceAccountEmail)
	cfg.APIURL = strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	cfg.TokenURL = strings.TrimSpace(cfg.TokenURL)
	cfg.AuthMode = strings.TrimSpace(cfg.AuthMode)
	cfg.WIFAudience = strings.TrimSpace(cfg.WIFAudience)
	cfg.ImpersonateServiceAccount = strings.TrimSpace(cfg.ImpersonateServiceAccount)
	cfg.WIFSubject = strings.TrimSpace(cfg.WIFSubject)
	cfg.STSURL = strings.TrimSpace(cfg.STSURL)
	cfg.IAMCredentialsURL = strings.TrimRight(strings.TrimSpace(cfg.IAMCredentialsURL), "/")

	for _, pair := range []struct{ field, val string }{
		{"api_url", cfg.APIURL},
		{"token_url", cfg.TokenURL},
		{"sts_url", cfg.STSURL},
		{"iam_credentials_url", cfg.IAMCredentialsURL},
	} {
		if pair.val != "" {
			if err := validateEndpointURL(pair.field, pair.val); err != nil {
				return ProviderConfig{}, err
			}
		}
	}

	switch cfg.EffectiveAuthMode() {
	case AuthModeServiceAccountKey:
	case AuthModeWIFOIDC:
		if err := validateWIFConfig(cfg); err != nil {
			return ProviderConfig{}, err
		}
	default:
		return ProviderConfig{}, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("不支持的 GCP auth_mode %q，仅支持 %q 或 %q", cfg.AuthMode, AuthModeServiceAccountKey, AuthModeWIFOIDC),
		}
	}
	return cfg, nil
}

func validateWIFConfig(cfg ProviderConfig) error {
	if cfg.WIFAudience == "" || strings.ContainsAny(cfg.WIFAudience, " \t\r\n") {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP WIF 配置缺少有效的 wif_audience"}
	}
	user, domain, ok := strings.Cut(cfg.ImpersonateServiceAccount, "@")
	if !ok || user == "" || domain == "" || strings.ContainsAny(cfg.ImpersonateServiceAccount, "/ \t\r\n") {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP WIF 配置缺少有效的 impersonate_service_account"}
	}
	if cfg.ServiceAccountEmail != "" && strings.EqualFold(cfg.ServiceAccountEmail, cfg.ImpersonateServiceAccount) {
		return &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "GCP 临时 VM service_account_email 严禁与控制面 impersonate_service_account 相同",
		}
	}
	if cfg.WIFSubject == "" || strings.ContainsAny(cfg.WIFSubject, " \t\r\n") {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP WIF 配置缺少有效的 wif_subject"}
	}
	return nil
}

func validateEndpointURL(field, raw string) error {
	if err := endpoint.Check(raw, "GCP Provider 配置 "+field); err != nil {
		return &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: err.Error(),
		}
	}
	return nil
}

// TemplateConfig 描述单个 GCP 实例模板的机型、镜像、磁盘与多可用区配置。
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

// EffectiveCacheDiskType 返回缓存数据盘类型（留空时回退为模板 DiskType，再回退默认盘型）。
func (c TemplateConfig) EffectiveCacheDiskType() string {
	return cmp.Or(strings.TrimSpace(c.CacheDiskType), strings.TrimSpace(c.DiskType), defaultDiskType)
}

// ParseTemplateConfig 解析并校验 GCP 模板配置。
func ParseTemplateConfig(cfgJSON []byte) (TemplateConfig, error) {
	if len(cfgJSON) == 0 {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "缺少 GCP 模板配置"}
	}
	var cfg TemplateConfig
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "解析 GCP 模板配置失败", Err: err}
	}
	cfg.MachineType = strings.TrimSpace(cfg.MachineType)
	if cfg.MachineType == "" || strings.ContainsAny(cfg.MachineType, " \t\r\n") {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 模板配置缺少有效的 machine_type"}
	}
	cfg.Image = strings.TrimSpace(cfg.Image)
	if cfg.Image == "" || strings.ContainsAny(cfg.Image, " \t\r\n") {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 模板配置缺少有效的 image"}
	}
	if cfg.DiskSizeGB < 0 {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 模板配置 disk_size_gb 不能为负数"}
	}
	if cfg.DiskSizeGB == 0 {
		cfg.DiskSizeGB = defaultDiskSizeGB
	}
	cfg.DiskType = strings.TrimSpace(cfg.DiskType)
	if cfg.DiskType == "" {
		cfg.DiskType = defaultDiskType
	}
	if strings.ContainsAny(cfg.DiskType, " \t\r\n") {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: fmt.Sprintf("GCP 模板配置 disk_type 无效：%q", cfg.DiskType)}
	}
	rawCacheDiskType := cfg.CacheDiskType
	cfg.CacheDiskType = strings.TrimSpace(cfg.CacheDiskType)
	if rawCacheDiskType != "" && cfg.CacheDiskType == "" {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 模板配置 cache_disk_type 不能仅包含空白字符"}
	}
	if strings.ContainsAny(cfg.CacheDiskType, " \t\r\n") {
		return TemplateConfig{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: fmt.Sprintf("GCP 模板配置 cache_disk_type 无效：%q", cfg.CacheDiskType)}
	}
	zones, err := normalizeZones(cfg.Zones)
	if err != nil {
		return TemplateConfig{}, err
	}
	cfg.Zones = zones
	if cfg.ExternalIP == nil {
		cfg.ExternalIP = new(true)
	}
	cfg.NetworkTier = strings.ToUpper(strings.TrimSpace(cfg.NetworkTier))
	if cfg.NetworkTier == "" {
		cfg.NetworkTier = NetworkTierStandard
	}
	switch cfg.NetworkTier {
	case NetworkTierStandard, NetworkTierPremium:
	default:
		return TemplateConfig{}, &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: fmt.Sprintf("不支持的 GCP 模板 network_tier %q，仅支持 %q 或 %q", cfg.NetworkTier, NetworkTierStandard, NetworkTierPremium),
		}
	}
	cfg.RunnerDownloadURL = strings.TrimSpace(cfg.RunnerDownloadURL)
	if cfg.RunnerDownloadURL != "" {
		u, err := url.Parse(cfg.RunnerDownloadURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return TemplateConfig{}, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("GCP 模板配置 runner_download_url 无效：%q", cfg.RunnerDownloadURL),
			}
		}
	}
	var tags []string
	for _, raw := range cfg.NetworkTags {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	cfg.NetworkTags = tags
	return cfg, nil
}

func normalizeZones(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "GCP 模板配置至少需要一个可用区（zones）"}
	}
	out := make([]string, 0, len(raw))
	for _, z := range raw {
		z = strings.TrimSpace(z)
		if z == "" || strings.ContainsAny(z, "/ \t\r\n") {
			return nil, &cloud.CloudError{
				Kind:    cloud.ErrInvalidConfig,
				Message: fmt.Sprintf("GCP 模板配置包含无效可用区 %q", z),
			}
		}
		if !slices.Contains(out, z) {
			out = append(out, z)
		}
	}
	return out, nil
}

// SanitizeLabel 按 GCP 标签值规则规范化字符串：仅保留小写字母、数字、连字符和下划线，最长 63 字节。
func SanitizeLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(min(len(s), maxGCPLabelLen))
	for i := range len(s) {
		ch := s[i]
		isLower := ch >= 'a' && ch <= 'z'
		isDigit := ch >= '0' && ch <= '9'
		if isLower || isDigit || ch == '-' || ch == '_' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('-')
		}
	}
	cleaned := strings.Trim(b.String(), "-")
	if len(cleaned) > maxGCPLabelLen {
		cleaned = strings.TrimRight(cleaned[:maxGCPLabelLen], "-")
	}
	return cleaned
}
