// Package fakecloud 提供进程内内存云驱动与 Provider 替身，供弹性伸缩控制器等功能测试使用。
package fakecloud

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/httpretry"
)

const (
	defaultZone        = "fake-zone-a"
	defaultClusterTag  = "kiln"
	defaultCredentials = "fake-sa@example.iam.gserviceaccount.com (key:fakekey0)"
)

// CreatedRecord 记录一次成功创建实例的入参与结果。
type CreatedRecord struct {
	Spec   cloud.CreateSpec
	Result cloud.CreateResult
}

// CallCounts 记录 Provider 各方法的累计调用次数。
type CallCounts struct {
	TestConnection int
	Create         int
	Delete         int
	List           int
}

// Driver 是内存中的 cloud.Driver 替身，Open 返回关联的共享 Provider，便于测试检查与故障注入。
type Driver struct {
	mu                   sync.Mutex
	kind                 cloud.Kind
	provider             *Provider
	credentialsHint      string
	failValidateProvider error
	failValidateTemplate error
	failOpen             error
}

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

// Provider 是线程安全的内存 cloud.Provider 替身。
type Provider struct {
	mu                 sync.Mutex
	kind               cloud.Kind
	clusterTag         string
	now                func() time.Time
	stockoutZones      map[string]bool
	failCreate         error
	failDelete         error
	failList           error
	failTestConnection error
	connectionReport   *cloud.ConnectionReport
	createDelay        time.Duration

	instances  map[string]cloud.RemoteInstance
	byRequest  map[string]cloud.CreateResult
	created    []CreatedRecord
	deleted    []cloud.DeleteSpec
	callCounts CallCounts
}

// NewProvider 创建一个内存 Provider；kind 为空时默认 cloud.KindGCP。
func NewProvider(kind cloud.Kind) *Provider {
	if kind == "" {
		kind = cloud.KindGCP
	}
	return &Provider{
		kind:          kind,
		clusterTag:    defaultClusterTag,
		now:           time.Now,
		stockoutZones: map[string]bool{},
		instances:     map[string]cloud.RemoteInstance{},
		byRequest:     map[string]cloud.CreateResult{},
	}
}

// Kind 返回驱动类型。
func (p *Provider) Kind() cloud.Kind { return p.kind }

// SetNow 覆盖创建时间戳所使用的时钟函数。
func (p *Provider) SetNow(fn func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fn == nil {
		p.now = time.Now
		return
	}
	p.now = fn
}

// SetClusterTag 设置默认集群标签。
func (p *Provider) SetClusterTag(tag string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clusterTag = cmp.Or(strings.TrimSpace(tag), defaultClusterTag)
}

// SetStockoutZones 配置会返回缺货错误的可用区列表（覆盖之前配置）。
func (p *Provider) SetStockoutZones(zones ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := make(map[string]bool, len(zones))
	for _, z := range zones {
		if z = strings.TrimSpace(z); z != "" {
			m[z] = true
		}
	}
	p.stockoutZones = m
}

// SetFailCreate 注入 CreateInstance 返回的错误（传 nil 清除）。
func (p *Provider) SetFailCreate(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failCreate = err
}

// SetFailDelete 注入 DeleteInstance 返回的错误（传 nil 清除）。
func (p *Provider) SetFailDelete(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failDelete = err
}

// SetFailList 注入 ListInstances 返回的错误（传 nil 清除）。
func (p *Provider) SetFailList(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failList = err
}

// SetFailTestConnection 注入 TestConnection 返回的错误（传 nil 清除）。
func (p *Provider) SetFailTestConnection(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failTestConnection = err
}

// SetConnectionReport 注入自定义结构化诊断报告（传 nil 恢复默认行为）。
func (p *Provider) SetConnectionReport(report *cloud.ConnectionReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connectionReport = cloneConnectionReport(report)
}

// SetCreateDelay 设置 CreateInstance 模拟延迟（遵循 context 取消）。
func (p *Provider) SetCreateDelay(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.createDelay = d
}

// SeedInstance 预置一台远端实例（常用于构造孤儿实例场景）。未显式提供 Labels 时默认标记为当前集群的 Kiln 实例。
func (p *Provider) SeedInstance(inst cloud.RemoteInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()

	cp := inst
	if cp.Zone == "" {
		cp.Zone = defaultZone
	}
	if cp.Status == "" {
		cp.Status = "RUNNING"
	}
	if cp.ProviderRef == "" {
		cp.ProviderRef = fmt.Sprintf("fake://%s/zones/%s/instances/%s", p.kind, cp.Zone, cp.Name)
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = p.now()
	}
	if cp.Labels == nil {
		cp.Labels = map[string]string{
			"managed-by":   "kiln",
			"kiln-cluster": p.clusterTag,
		}
	} else {
		cp.Labels = maps.Clone(cp.Labels)
	}
	p.instances[cp.Name] = cp
}

// SeedInstances 批量预置远端实例。
func (p *Provider) SeedInstances(insts ...cloud.RemoteInstance) {
	for _, inst := range insts {
		p.SeedInstance(inst)
	}
}

// TestConnection 模拟云连接检测。
func (p *Provider) TestConnection(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.callCounts.TestConnection++
	return p.failTestConnection
}

// DiagnoseConnection 返回结构化的只读诊断结果，供管理面与测试使用。
func (p *Provider) DiagnoseConnection(ctx context.Context) (*cloud.ConnectionReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.callCounts.TestConnection++
	if p.connectionReport != nil {
		rep := cloneConnectionReport(p.connectionReport)
		if !rep.OK {
			if p.failTestConnection != nil {
				return rep, p.failTestConnection
			}
			msg := cmp.Or(rep.ErrorMessage, "连接诊断失败")
			return rep, &cloud.CloudError{Kind: cloud.ErrAuth, Message: msg}
		}
		return rep, nil
	}
	if p.failTestConnection != nil {
		return &cloud.ConnectionReport{
			OK:       false,
			AuthMode: "service_account_key",
			Identity: defaultCredentials,
			Checks: []cloud.ConnectionCheck{{
				Name:    "auth",
				Status:  cloud.CheckStatusFailed,
				Message: p.failTestConnection.Error(),
			}},
			Unverified:   []string{"compute.projects.get", "compute.instances.list", "compute.instances.live_create"},
			ErrorMessage: p.failTestConnection.Error(),
		}, p.failTestConnection
	}
	return &cloud.ConnectionReport{
		OK:       true,
		AuthMode: "service_account_key",
		Identity: defaultCredentials,
		Checks: []cloud.ConnectionCheck{
			{Name: "auth", Status: cloud.CheckStatusVerified, Message: "模拟认证通过"},
			{Name: "compute.projects.get", Status: cloud.CheckStatusVerified, Message: "模拟项目可访问"},
			{Name: "compute.instances.list", Status: cloud.CheckStatusVerified, Message: fmt.Sprintf("已列举 %d 台托管实例", len(p.instances))},
			{Name: "iam.permissions", Status: cloud.CheckStatusUnverified, Message: "模拟环境未静态校验写权限"},
		},
		Verified:   []string{"auth", "compute.projects.get", "compute.instances.list"},
		Unverified: []string{"compute.instances.create", "compute.instances.delete", "compute.instances.live_create"},
	}, nil
}

func cloneConnectionReport(in *cloud.ConnectionReport) *cloud.ConnectionReport {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Checks = slices.Clone(in.Checks)
	cp.Verified = slices.Clone(in.Verified)
	cp.Unverified = slices.Clone(in.Unverified)
	return &cp
}

// CreateInstance 在内存中创建实例，支持多可用区缺货回退、请求幂等与人工延迟。
func (p *Provider) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	p.mu.Lock()
	p.callCounts.Create++
	delay := p.createDelay
	p.mu.Unlock()

	if err := httpretry.Sleep(ctx, delay); err != nil {
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "创建实例被取消", Err: err}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.failCreate != nil {
		return cloud.CreateResult{}, p.failCreate
	}
	if strings.TrimSpace(spec.Name) == "" {
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "实例名称不能为空"}
	}
	if spec.RequestID != "" {
		if prev, ok := p.byRequest[spec.RequestID]; ok {
			return prev, nil
		}
	}

	zones := extractTemplateZones(spec.TemplateConfig)
	chosenZone := ""
	for _, z := range zones {
		if !p.stockoutZones[z] {
			chosenZone = z
			break
		}
	}
	if chosenZone == "" {
		return cloud.CreateResult{}, &cloud.CloudError{
			Kind:    cloud.ErrStockout,
			Message: fmt.Sprintf("所有候选可用区（%s）均已缺货", strings.Join(zones, ",")),
		}
	}

	clusterTag := cmp.Or(strings.TrimSpace(spec.ClusterTag), p.clusterTag, defaultClusterTag)
	labels := map[string]string{
		"managed-by":    "kiln",
		"kiln-cluster":  clusterTag,
		"kiln-provider": strconv.FormatInt(spec.ProviderID, 10),
		"kiln-template": strconv.FormatInt(spec.TemplateID, 10),
	}
	ref := fmt.Sprintf("fake://%s/zones/%s/instances/%s", p.kind, chosenZone, spec.Name)
	res := cloud.CreateResult{
		Zone:        chosenZone,
		ProviderRef: ref,
	}
	p.instances[spec.Name] = cloud.RemoteInstance{
		Name:        spec.Name,
		Zone:        chosenZone,
		ProviderRef: ref,
		Status:      "RUNNING",
		Labels:      maps.Clone(labels),
		CreatedAt:   p.now(),
	}
	if spec.RequestID != "" {
		p.byRequest[spec.RequestID] = res
	}
	p.created = append(p.created, CreatedRecord{Spec: spec, Result: res})
	return res, nil
}

// DeleteInstance 按名称或 ProviderRef 删除内存中的实例，并校验 managed-by 与集群标签。
func (p *Provider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.callCounts.Delete++
	p.deleted = append(p.deleted, spec)
	if p.failDelete != nil {
		return p.failDelete
	}

	name := spec.Name
	if name == "" && spec.ProviderRef != "" {
		for k, inst := range p.instances {
			if inst.ProviderRef == spec.ProviderRef {
				name = k
				break
			}
		}
	}
	inst, ok := p.instances[name]
	if !ok {
		return nil
	}
	wantCluster := cmp.Or(strings.TrimSpace(spec.ClusterTag), p.clusterTag, defaultClusterTag)
	if inst.Labels["managed-by"] != "kiln" || inst.Labels["kiln-cluster"] != wantCluster {
		return &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "拒绝删除非当前集群托管的实例 " + name,
		}
	}
	delete(p.instances, name)
	return nil
}

// ListInstances 列举内存中归属 Kiln 且匹配集群标签的实例。
func (p *Provider) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.callCounts.List++
	if p.failList != nil {
		return nil, p.failList
	}
	wantCluster := cmp.Or(strings.TrimSpace(filter.ClusterTag), p.clusterTag, defaultClusterTag)
	out := make([]cloud.RemoteInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		if inst.Labels["managed-by"] != "kiln" || inst.Labels["kiln-cluster"] != wantCluster {
			continue
		}
		cp := inst
		cp.Labels = maps.Clone(inst.Labels)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b cloud.RemoteInstance) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// Created 返回已成功创建的记录副本。
func (p *Provider) Created() []CreatedRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.created)
}

// Deleted 返回收到的所有删除请求副本。
func (p *Provider) Deleted() []cloud.DeleteSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.deleted)
}

// Instances 返回内存中当前存活的全部实例（含非 Kiln 实例，按可用区与名称排序）。
func (p *Provider) Instances() []cloud.RemoteInstance {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]cloud.RemoteInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		cp := inst
		cp.Labels = maps.Clone(inst.Labels)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b cloud.RemoteInstance) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// Counts 返回各接口累计调用次数快照。
func (p *Provider) Counts() CallCounts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.callCounts
}

func extractTemplateZones(raw json.RawMessage) []string {
	if len(raw) > 0 {
		var tpl struct {
			Zones []string `json:"zones"`
		}
		if err := json.Unmarshal(raw, &tpl); err == nil {
			var zones []string
			for _, z := range tpl.Zones {
				if z = strings.TrimSpace(z); z != "" {
					zones = append(zones, z)
				}
			}
			if len(zones) > 0 {
				return zones
			}
		}
	}
	return []string{defaultZone}
}
