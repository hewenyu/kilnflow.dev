package fakecloud

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
)

// Driver 是内存中的 cloud.Driver 替身，Open 返回关联的共享 Provider，便于测试检查与故障注入。
type Driver struct {
	DefaultDiskType string

	mu                   sync.Mutex
	kind                 cloud.Kind
	provider             *Provider
	credentialsHint      string
	failValidateProvider error
	failValidateTemplate error
	failOpen             error
}

var (
	_ cloud.Driver                    = (*Driver)(nil)
	_ cloud.CacheDiskDriver           = (*Driver)(nil)
	_ cloud.TemplateConfigNormalizer  = (*Driver)(nil)
	_ cloud.ClusterTagNormalizer      = (*Driver)(nil)
	_ cloud.CacheDiskDiagnosticDriver = (*Driver)(nil)
	_ cloud.CacheDiskProvider         = (*scopedProvider)(nil)
)

// NewDriver 创建指定类型的内存云驱动；kind 为空时默认 cloud.KindGCP。
func NewDriver(kind cloud.Kind) *Driver {
	if kind == "" {
		kind = cloud.KindGCP
	}
	return &Driver{
		kind:            kind,
		provider:        NewProvider(kind),
		credentialsHint: defaultCredentials,
	}
}

// Provider 返回该驱动 Open 时共享的底层内存 Provider。
func (d *Driver) Provider() *Provider {
	return d.provider
}

// Kind 返回驱动类型。
func (d *Driver) Kind() cloud.Kind {
	return d.kind
}

// ParseTemplateCacheConfig 解析模板缓存盘配置；未指定盘型时回退到 DefaultDiskType（GCP 默认 pd-balanced）。
func (d *Driver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	cfg := cloud.ParseTemplateCacheConfig(nil, cfgJSON)
	if cfg.DiskType == "" {
		cfg.DiskType = strings.TrimSpace(d.DefaultDiskType)
		if cfg.DiskType == "" && d.kind == cloud.KindGCP {
			cfg.DiskType = defaultGCPDiskType
		}
	}
	return cfg
}

// NormalizeTemplateConfig 校验并归一化模板配置；GCP 类型委托 gcp 驱动规则。
func (d *Driver) NormalizeTemplateConfig(cfgJSON []byte) ([]byte, error) {
	if err := d.ValidateTemplateConfig(cfgJSON); err != nil {
		return nil, err
	}
	if d.kind == cloud.KindGCP {
		return cloud.NormalizeTemplateConfig(gcp.Driver(), cfgJSON)
	}
	return cfgJSON, nil
}

// NormalizeClusterTag 规范化集群标签；GCP 类型委托 gcp 驱动规则。
func (d *Driver) NormalizeClusterTag(tag string) string {
	if d.kind == cloud.KindGCP {
		return cloud.NormalizeClusterTag(gcp.Driver(), tag)
	}
	return cmp.Or(strings.TrimSpace(tag), cloud.DefaultClusterTag)
}

// EnforceCacheDiskDiagnostic 补强启用缓存盘模板时的连通性诊断结论；GCP 类型委托 gcp 驱动规则。
func (d *Driver) EnforceCacheDiskDiagnostic(cfgJSON []byte, report *cloud.ConnectionReport) {
	if d.kind == cloud.KindGCP {
		cloud.EnforceCacheDiskDiagnostic(gcp.Driver(), cfgJSON, report)
	}
}

// SetCredentialsHint 自定义 ValidateProviderConfig 返回的凭据提示文本。
func (d *Driver) SetCredentialsHint(hint string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.credentialsHint = hint
}

// SetFailValidateProvider 注入 Provider 配置校验错误。
func (d *Driver) SetFailValidateProvider(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failValidateProvider = err
}

// SetFailValidateTemplate 注入模板配置校验错误。
func (d *Driver) SetFailValidateTemplate(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failValidateTemplate = err
}

// SetFailOpen 注入 Open 失败错误。
func (d *Driver) SetFailOpen(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failOpen = err
}

// ValidateProviderConfig 校验 Provider JSON 合法性并返回脱敏凭据提示。
func (d *Driver) ValidateProviderConfig(cfgJSON, credsJSON []byte) (string, error) {
	d.mu.Lock()
	failErr := d.failValidateProvider
	hint := d.credentialsHint
	d.mu.Unlock()

	if failErr != nil {
		return "", failErr
	}
	if len(cfgJSON) > 0 && !json.Valid(cfgJSON) {
		return "", &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "fakecloud Provider 配置不是有效 JSON"}
	}
	if len(credsJSON) > 0 && !json.Valid(credsJSON) {
		return "", &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "fakecloud 凭据不是有效 JSON"}
	}
	return hint, nil
}

// ValidateTemplateConfig 校验模板 JSON 合法性。
func (d *Driver) ValidateTemplateConfig(cfgJSON []byte) error {
	d.mu.Lock()
	failErr := d.failValidateTemplate
	d.mu.Unlock()

	if failErr != nil {
		return failErr
	}
	if len(cfgJSON) > 0 && !json.Valid(cfgJSON) {
		return &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "fakecloud 模板配置不是有效 JSON"}
	}
	return nil
}

// Open 返回关联的内存 Provider；cfgJSON 包含 cluster_tag 时返回带独立标签的轻量视图，不修改共享状态。
func (d *Driver) Open(cfgJSON, credsJSON []byte) (cloud.Provider, error) {
	d.mu.Lock()
	failErr := d.failOpen
	d.mu.Unlock()

	if failErr != nil {
		return nil, failErr
	}
	if _, err := d.ValidateProviderConfig(cfgJSON, credsJSON); err != nil {
		return nil, err
	}
	if len(cfgJSON) > 0 {
		var cfg struct {
			ClusterTag string `json:"cluster_tag"`
		}
		if err := json.Unmarshal(cfgJSON, &cfg); err == nil && strings.TrimSpace(cfg.ClusterTag) != "" {
			return &scopedProvider{base: d.provider, clusterTag: strings.TrimSpace(cfg.ClusterTag)}, nil
		}
	}
	return d.provider, nil
}

type scopedProvider struct {
	base       *Provider
	clusterTag string
}

func (s *scopedProvider) Kind() cloud.Kind { return s.base.Kind() }

func (s *scopedProvider) TestConnection(ctx context.Context) error {
	return s.base.TestConnection(ctx)
}

func (s *scopedProvider) DiagnoseConnection(ctx context.Context) (*cloud.ConnectionReport, error) {
	return s.base.DiagnoseConnection(ctx)
}

func (s *scopedProvider) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	if strings.TrimSpace(spec.ClusterTag) == "" {
		spec.ClusterTag = s.clusterTag
	}
	return s.base.CreateInstance(ctx, spec)
}

func (s *scopedProvider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	if strings.TrimSpace(spec.ClusterTag) == "" {
		spec.ClusterTag = s.clusterTag
	}
	return s.base.DeleteInstance(ctx, spec)
}

func (s *scopedProvider) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	if strings.TrimSpace(filter.ClusterTag) == "" {
		filter.ClusterTag = s.clusterTag
	}
	return s.base.ListInstances(ctx, filter)
}

func (s *scopedProvider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	if strings.TrimSpace(spec.ClusterTag) == "" {
		spec.ClusterTag = s.clusterTag
	}
	return s.base.DeleteDisk(ctx, spec)
}

func (s *scopedProvider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	if strings.TrimSpace(filter.ClusterTag) == "" {
		filter.ClusterTag = s.clusterTag
	}
	return s.base.ListDisks(ctx, filter)
}
