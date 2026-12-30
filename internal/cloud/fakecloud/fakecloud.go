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
	defaultGCPDiskType = "pd-balanced"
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
	DeleteDisk     int
	ListDisks      int
}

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
	_ cloud.Driver          = (*Driver)(nil)
	_ cloud.CacheDiskDriver = (*Driver)(nil)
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

var (
	_ cloud.Provider             = (*Provider)(nil)
	_ cloud.CacheDiskProvider    = (*Provider)(nil)
	_ cloud.ConnectionDiagnostic = (*Provider)(nil)
	_ cloud.CacheDiskProvider    = (*scopedProvider)(nil)
)

// Provider 是线程安全的内存 cloud.Provider 替身。
type Provider struct {
	mu                 sync.Mutex
	kind               cloud.Kind
	clusterTag         string
	now                func() time.Time
	stockoutZones      map[string]bool
	busyDisks          map[string]bool
	failCreate         error
	failDelete         error
	failList           error
	failDeleteDisk     error
	failListDisks      error
	failTestConnection error
	connectionReport   *cloud.ConnectionReport
	createDelay        time.Duration

	instances    map[string]cloud.RemoteInstance
	disks        map[string]cloud.RemoteDisk
	byRequest    map[string]cloud.CreateResult
	created      []CreatedRecord
	deleted      []cloud.DeleteSpec
	deletedDisks []cloud.DeleteDiskSpec
	callCounts   CallCounts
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
		busyDisks:     map[string]bool{},
		instances:     map[string]cloud.RemoteInstance{},
		disks:         map[string]cloud.RemoteDisk{},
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

// SetBusyDisks 配置会额外返回 ErrDiskInUse 的缓存盘名称列表（模拟云端解绑短暂延迟）。
func (p *Provider) SetBusyDisks(names ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := make(map[string]bool, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			m[n] = true
		}
	}
	p.busyDisks = m
}

// SetFailDeleteDisk 注入 DeleteDisk 返回的错误（传 nil 清除）。
func (p *Provider) SetFailDeleteDisk(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failDeleteDisk = err
}

// SetFailListDisks 注入 ListDisks 返回的错误（传 nil 清除）。
func (p *Provider) SetFailListDisks(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failListDisks = err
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

// SeedDisk 预置一块远端缓存数据盘。未显式提供 Labels 时默认标记为当前集群的 Kiln 缓存盘。
func (p *Provider) SeedDisk(disk cloud.RemoteDisk) {
	p.mu.Lock()
	defer p.mu.Unlock()

	cp := disk
	if cp.Zone == "" {
		cp.Zone = defaultZone
	}
	if cp.Status == "" {
		cp.Status = "READY"
	}
	if cp.ProviderRef == "" {
		cp.ProviderRef = fmt.Sprintf("fake://%s/zones/%s/disks/%s", p.kind, cp.Zone, cp.Name)
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = p.now()
	}
	if cp.Labels == nil {
		cp.Labels = map[string]string{
			"managed-by":     "kiln",
			"kiln-cluster":   p.clusterTag,
			"kiln-disk-role": "cache",
		}
	} else {
		cp.Labels = maps.Clone(cp.Labels)
	}
	cp.Users = slices.Clone(cp.Users)
	p.disks[cp.Name] = cp
}

// SeedDisks 批量预置远端缓存数据盘。
func (p *Provider) SeedDisks(disks ...cloud.RemoteDisk) {
	for _, d := range disks {
		p.SeedDisk(d)
	}
}

// RemoveDisk 从内存中直接移除指定名称的盘，用于模拟云盘在云控制台被手工删除的场景。
func (p *Provider) RemoveDisk(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.disks, name)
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
			Unverified:   []string{"compute.projects.get", "compute.instances.list", "compute.disks.list", "compute.instances.live_create"},
			ErrorMessage: p.failTestConnection.Error(),
		}, p.failTestConnection
	}
	checks := []cloud.ConnectionCheck{
		{Name: "auth", Status: cloud.CheckStatusVerified, Message: "模拟认证通过"},
		{Name: "compute.projects.get", Status: cloud.CheckStatusVerified, Message: "模拟项目可访问"},
		{Name: "compute.instances.list", Status: cloud.CheckStatusVerified, Message: fmt.Sprintf("已列举 %d 台托管实例", len(p.instances))},
	}
	verified := []string{"auth", "compute.projects.get", "compute.instances.list"}
	unverified := []string{"compute.instances.create", "compute.instances.delete", "compute.instances.live_create"}
	if p.failListDisks != nil {
		checks = append(checks, cloud.ConnectionCheck{
			Name:    "compute.disks.list",
			Status:  cloud.CheckStatusUnverified,
			Message: p.failListDisks.Error(),
		})
		unverified = append([]string{"compute.disks.list"}, unverified...)
	} else {
		checks = append(checks, cloud.ConnectionCheck{
			Name:    "compute.disks.list",
			Status:  cloud.CheckStatusVerified,
			Message: fmt.Sprintf("已列举 %d 块缓存盘", len(p.disks)),
		})
		verified = append(verified, "compute.disks.list")
	}
	checks = append(checks, cloud.ConnectionCheck{
		Name:    "iam.permissions",
		Status:  cloud.CheckStatusUnverified,
		Message: "模拟环境未静态校验写权限",
	})
	return &cloud.ConnectionReport{
		OK:         true,
		AuthMode:   "service_account_key",
		Identity:   defaultCredentials,
		Checks:     checks,
		Verified:   verified,
		Unverified: unverified,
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

	clusterTag := cmp.Or(strings.TrimSpace(spec.ClusterTag), p.clusterTag, defaultClusterTag)
	labels := map[string]string{
		"managed-by":    "kiln",
		"kiln-cluster":  clusterTag,
		"kiln-provider": strconv.FormatInt(spec.ProviderID, 10),
		"kiln-template": strconv.FormatInt(spec.TemplateID, 10),
	}

	chosenZone, diskRef, attachDisk, err := p.prepareCreatePlacement(spec)
	if err != nil {
		return cloud.CreateResult{}, err
	}

	ref := fmt.Sprintf("fake://%s/zones/%s/instances/%s", p.kind, chosenZone, spec.Name)
	if spec.CacheDisk != nil {
		if attachDisk != nil {
			attachDisk.Users = append(attachDisk.Users, ref)
			p.disks[attachDisk.Name] = *attachDisk
		} else {
			diskName := strings.TrimSpace(spec.CacheDisk.Name)
			diskLabels := maps.Clone(labels)
			diskLabels["kiln-disk-role"] = "cache"
			diskRef = fmt.Sprintf("fake://%s/zones/%s/disks/%s", p.kind, chosenZone, diskName)
			p.disks[diskName] = cloud.RemoteDisk{
				Name:        diskName,
				Zone:        chosenZone,
				ProviderRef: diskRef,
				Status:      "READY",
				Labels:      diskLabels,
				Users:       []string{ref},
				CreatedAt:   p.now(),
			}
		}
	}

	res := cloud.CreateResult{
		Zone:            chosenZone,
		ProviderRef:     ref,
		DiskProviderRef: diskRef,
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

func (p *Provider) prepareCreatePlacement(spec cloud.CreateSpec) (chosenZone, diskRef string, reuseDisk *cloud.RemoteDisk, err error) {
	if spec.CacheDisk != nil && strings.TrimSpace(spec.CacheDisk.ProviderRef) != "" {
		disk, ok := p.findDiskLocked(spec.CacheDisk.Name, spec.CacheDisk.ProviderRef)
		if !ok {
			return "", "", nil, &cloud.CloudError{
				Kind:    cloud.ErrNotFound,
				Message: fmt.Sprintf("待复用的缓存数据盘不存在（ref=%s）", spec.CacheDisk.ProviderRef),
			}
		}
		if wantZone := strings.TrimSpace(spec.CacheDisk.Zone); wantZone != "" && disk.Zone != wantZone {
			return "", "", nil, &cloud.CloudError{
				Kind:    cloud.ErrNotFound,
				Message: fmt.Sprintf("可用区 %s 不存在缓存数据盘 %s（实际位于 %s）", wantZone, disk.Name, disk.Zone),
			}
		}
		if len(disk.Users) > 0 || p.busyDisks[disk.Name] {
			return "", "", nil, &cloud.CloudError{
				Kind:    cloud.ErrDiskInUse,
				Message: fmt.Sprintf("缓存数据盘 %s 仍被占用中", disk.Name),
			}
		}
		if p.stockoutZones[disk.Zone] {
			return "", "", nil, &cloud.CloudError{
				Kind:    cloud.ErrStockout,
				Message: fmt.Sprintf("缓存盘所在可用区（%s）已缺货", disk.Zone),
			}
		}
		return disk.Zone, disk.ProviderRef, &disk, nil
	}

	if spec.CacheDisk != nil {
		diskName := strings.TrimSpace(spec.CacheDisk.Name)
		if diskName == "" {
			return "", "", nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "新建缓存数据盘缺少有效的 name"}
		}
		if spec.CacheDisk.SizeGB <= 0 {
			return "", "", nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "新建缓存数据盘的 size_gb 必须大于 0"}
		}
		if _, exists := p.disks[diskName]; exists {
			return "", "", nil, &cloud.CloudError{Kind: cloud.ErrInvalidConfig, Message: "缓存数据盘名称已存在：" + diskName}
		}
	}

	zones := resolveFakeCandidateZones(spec)
	for _, z := range zones {
		if !p.stockoutZones[z] {
			return z, "", nil, nil
		}
	}
	return "", "", nil, &cloud.CloudError{
		Kind:    cloud.ErrStockout,
		Message: fmt.Sprintf("所有候选可用区（%s）均已缺货", strings.Join(zones, ",")),
	}
}

func (p *Provider) findDiskLocked(name, providerRef string) (cloud.RemoteDisk, bool) {
	if ref := strings.TrimSpace(providerRef); ref != "" {
		for _, d := range p.disks {
			if d.ProviderRef == ref {
				if n := strings.TrimSpace(name); n != "" && d.Name != n {
					return cloud.RemoteDisk{}, false
				}
				return d, true
			}
		}
		return cloud.RemoteDisk{}, false
	}
	if n := strings.TrimSpace(name); n != "" {
		if d, ok := p.disks[n]; ok {
			return d, true
		}
	}
	return cloud.RemoteDisk{}, false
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
	for k, disk := range p.disks {
		if slices.Contains(disk.Users, inst.ProviderRef) {
			disk.Users = slices.DeleteFunc(slices.Clone(disk.Users), func(u string) bool {
				return u == inst.ProviderRef
			})
			p.disks[k] = disk
		}
	}
	return nil
}

// DeleteDisk 按名称或 ProviderRef 删除内存中的缓存数据盘，并校验 3 个安全标签及 users 为空。
func (p *Provider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.callCounts.DeleteDisk++
	p.deletedDisks = append(p.deletedDisks, spec)
	if p.failDeleteDisk != nil {
		return p.failDeleteDisk
	}

	disk, ok := p.findDiskLocked(spec.Name, spec.ProviderRef)
	if !ok {
		return &cloud.CloudError{
			Kind:    cloud.ErrNotFound,
			Message: "待删除缓存数据盘不存在：" + cmp.Or(spec.Name, spec.ProviderRef),
		}
	}
	if wantZone := strings.TrimSpace(spec.Zone); wantZone != "" && disk.Zone != wantZone {
		return &cloud.CloudError{
			Kind:    cloud.ErrNotFound,
			Message: fmt.Sprintf("可用区 %s 不存在缓存数据盘 %s", wantZone, disk.Name),
		}
	}
	wantCluster := cmp.Or(strings.TrimSpace(spec.ClusterTag), p.clusterTag, defaultClusterTag)
	if disk.Labels["managed-by"] != "kiln" ||
		disk.Labels["kiln-cluster"] != wantCluster ||
		disk.Labels["kiln-disk-role"] != "cache" {
		return &cloud.CloudError{
			Kind:    cloud.ErrInvalidConfig,
			Message: "拒绝删除不满足安全标签校验的磁盘 " + disk.Name,
		}
	}
	if len(disk.Users) > 0 || p.busyDisks[disk.Name] {
		return &cloud.CloudError{
			Kind:    cloud.ErrDiskInUse,
			Message: "拒绝删除仍在使用中的缓存数据盘 " + disk.Name,
		}
	}
	delete(p.disks, disk.Name)
	return nil
}

// ListDisks 列举内存中归属 Kiln、匹配集群标签且角色为 cache 的数据盘。
func (p *Provider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.callCounts.ListDisks++
	if p.failListDisks != nil {
		return nil, p.failListDisks
	}
	wantCluster := cmp.Or(strings.TrimSpace(filter.ClusterTag), p.clusterTag, defaultClusterTag)
	out := make([]cloud.RemoteDisk, 0, len(p.disks))
	for _, disk := range p.disks {
		if disk.Labels["managed-by"] != "kiln" ||
			disk.Labels["kiln-cluster"] != wantCluster ||
			disk.Labels["kiln-disk-role"] != "cache" {
			continue
		}
		cp := disk
		cp.Labels = maps.Clone(disk.Labels)
		cp.Users = slices.Clone(disk.Users)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b cloud.RemoteDisk) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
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

// DeletedDisks 返回收到的所有删除缓存盘请求副本。
func (p *Provider) DeletedDisks() []cloud.DeleteDiskSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.deletedDisks)
}

// Disks 返回内存中当前存活的全部磁盘（含非 Kiln 磁盘，按可用区与名称排序）。
func (p *Provider) Disks() []cloud.RemoteDisk {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]cloud.RemoteDisk, 0, len(p.disks))
	for _, d := range p.disks {
		cp := d
		cp.Labels = maps.Clone(d.Labels)
		cp.Users = slices.Clone(d.Users)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b cloud.RemoteDisk) int {
		if c := strings.Compare(a.Zone, b.Zone); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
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

func resolveFakeCandidateZones(spec cloud.CreateSpec) []string {
	if spec.CacheDisk != nil {
		if z := strings.TrimSpace(spec.CacheDisk.Zone); z != "" {
			return []string{z}
		}
	}
	if len(spec.CandidateZones) > 0 {
		var zones []string
		for _, z := range spec.CandidateZones {
			if z = strings.TrimSpace(z); z != "" && !slices.Contains(zones, z) {
				zones = append(zones, z)
			}
		}
		if len(zones) > 0 {
			return zones
		}
	}
	return extractTemplateZones(spec.TemplateConfig)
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
