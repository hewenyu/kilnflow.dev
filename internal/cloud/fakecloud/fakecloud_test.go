package fakecloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func TestDriverAndRegistry(t *testing.T) {
	t.Parallel()

	drv := NewDriver(cloud.KindGCP)
	reg := cloud.NewRegistry(drv)

	got, ok := reg.Get(cloud.KindGCP)
	if !ok || got.Kind() != cloud.KindGCP {
		t.Fatalf("Registry 未命中 gcp 驱动")
	}

	hint, err := got.ValidateProviderConfig([]byte(`{"cluster_tag":"prod"}`), []byte(`{"k":"v"}`))
	if err != nil || hint == "" {
		t.Fatalf("ValidateProviderConfig = (%q, %v)", hint, err)
	}
	if err := got.ValidateTemplateConfig([]byte(`{"zones":["z-a"]}`)); err != nil {
		t.Fatalf("ValidateTemplateConfig 失败：%v", err)
	}
	if _, err := got.ValidateProviderConfig([]byte(`{invalid`), nil); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("无效 JSON 应返回 ErrInvalidConfig，实际 %v", err)
	}

	p, err := got.Open([]byte(`{"cluster_tag":"prod"}`), []byte(`{}`))
	if err != nil {
		t.Fatalf("Open 失败：%v", err)
	}
	p2, err := got.Open([]byte(`{"cluster_tag":"staging"}`), []byte(`{}`))
	if err != nil {
		t.Fatalf("Open(staging) 失败：%v", err)
	}
	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-prod"}); err != nil {
		t.Fatalf("p.CreateInstance 失败：%v", err)
	}
	if _, err := p2.CreateInstance(t.Context(), cloud.CreateSpec{Name: "vm-staging"}); err != nil {
		t.Fatalf("p2.CreateInstance 失败：%v", err)
	}
	prodList, err := p.ListInstances(t.Context(), cloud.ListFilter{})
	if err != nil || len(prodList) != 1 || prodList[0].Name != "vm-prod" {
		t.Fatalf("prod 视图应隔离 cluster_tag，实际 %+v err=%v", prodList, err)
	}
	stagingList, err := p2.ListInstances(t.Context(), cloud.ListFilter{})
	if err != nil || len(stagingList) != 1 || stagingList[0].Name != "vm-staging" {
		t.Fatalf("staging 视图应隔离 cluster_tag，实际 %+v err=%v", stagingList, err)
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "vm-prod"}); err != nil {
		t.Fatalf("清理 vm-prod 失败：%v", err)
	}
	if err := p2.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "vm-staging"}); err != nil {
		t.Fatalf("清理 vm-staging 失败：%v", err)
	}
	defaultList, err := drv.Provider().ListInstances(t.Context(), cloud.ListFilter{})
	if err != nil || len(defaultList) != 0 {
		t.Fatalf("默认 Provider 应保持空列表且未被污染，实际 %+v err=%v", defaultList, err)
	}
	if err := p.TestConnection(t.Context()); err != nil {
		t.Fatalf("TestConnection 失败：%v", err)
	}
	rep, err := cloud.DiagnoseConnection(t.Context(), p)
	if err != nil || !rep.OK || len(rep.Verified) == 0 || len(rep.Unverified) == 0 {
		t.Fatalf("DiagnoseConnection 异常：rep=%+v err=%v", rep, err)
	}
	if c := drv.Provider().Counts(); c.TestConnection != 2 {
		t.Fatalf("TestConnection 调用次数 = %d，期望 2", c.TestConnection)
	}

	drv.Provider().SetFailTestConnection(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "凭据吊销"})
	rep, err = cloud.DiagnoseConnection(t.Context(), p)
	if !cloud.IsKind(err, cloud.ErrAuth) || rep.OK || !strings.Contains(rep.ErrorMessage, "凭据吊销") {
		t.Fatalf("失败注入 DiagnoseConnection 异常：rep=%+v err=%v", rep, err)
	}
	drv.Provider().SetFailTestConnection(nil)
}

func TestStockoutFallbackAndFailureInjection(t *testing.T) {
	t.Parallel()

	p := NewProvider(cloud.KindGCP)
	p.SetStockoutZones("z-a")

	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "runner-1",
		ProviderID:     1,
		TemplateID:     2,
		RequestID:      "req-1",
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-b"]}`),
	})
	if err != nil {
		t.Fatalf("回退到 z-b 应成功，实际 %v", err)
	}
	if res.Zone != "z-b" {
		t.Fatalf("Zone = %q，期望 z-b", res.Zone)
	}

	// 同 RequestID 幂等返回相同结果
	dup, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "runner-1",
		RequestID:      "req-1",
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-b"]}`),
	})
	if err != nil || dup.ProviderRef != res.ProviderRef {
		t.Fatalf("幂等创建 = (%+v, %v)，期望 %q", dup, err, res.ProviderRef)
	}
	if len(p.Created()) != 1 {
		t.Fatalf("幂等创建不应重复记录，实际 %d", len(p.Created()))
	}

	// 全部可用区缺货
	p.SetStockoutZones("z-a", "z-b")
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "runner-2",
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-b"]}`),
	})
	if !cloud.IsKind(err, cloud.ErrStockout) {
		t.Fatalf("期望 ErrStockout，实际 %v", err)
	}

	// 注入自定义错误
	wantErr := &cloud.CloudError{Kind: cloud.ErrQuota, Message: "配额不足"}
	p.SetFailCreate(wantErr)
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{Name: "runner-3"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("期望注入错误 %v，实际 %v", wantErr, err)
	}
}

func TestCreateDelayRespectsContext(t *testing.T) {
	t.Parallel()

	p := NewProvider(cloud.KindGCP)
	p.SetCreateDelay(2 * time.Second)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	_, err := p.CreateInstance(ctx, cloud.CreateSpec{Name: "slow-vm"})
	if !errors.Is(err, context.DeadlineExceeded) || !cloud.IsKind(err, cloud.ErrTransient) {
		t.Fatalf("期望超时取消的 ErrTransient，实际 %v", err)
	}
}

func TestOrphansListDeleteAndSafetyGuard(t *testing.T) {
	t.Parallel()

	p := NewProvider(cloud.KindGCP)
	p.SeedInstances(
		cloud.RemoteInstance{Name: "orphan-1", Zone: "z-a"},
		cloud.RemoteInstance{
			Name:   "non-kiln-db",
			Zone:   "z-a",
			Labels: map[string]string{"managed-by": "terraform", "kiln-cluster": "kiln"},
		},
	)

	list, err := p.ListInstances(t.Context(), cloud.ListFilter{})
	if err != nil {
		t.Fatalf("ListInstances 失败：%v", err)
	}
	if len(list) != 1 || list[0].Name != "orphan-1" {
		t.Fatalf("ListInstances 应只返回当前集群的 Kiln 实例，实际 %+v", list)
	}

	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "non-kiln-db"}); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("删除非 Kiln 实例应被拒绝，实际 %v", err)
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "orphan-1"}); err != nil {
		t.Fatalf("删除孤儿实例失败：%v", err)
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "missing-vm"}); err != nil {
		t.Fatalf("删除不存在的实例应幂等返回 nil，实际 %v", err)
	}

	if len(p.Deleted()) != 3 {
		t.Fatalf("Deleted 记录数 = %d，期望 3", len(p.Deleted()))
	}
	if got := p.Instances(); len(got) != 1 || got[0].Name != "non-kiln-db" {
		t.Fatalf("剩余实例应只保留 non-kiln-db，实际 %+v", got)
	}
}

func TestConcurrentAccess(t *testing.T) {
	t.Parallel()

	p := NewProvider(cloud.KindGCP)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			name := fmt.Sprintf("vm-%d", i)
			if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{Name: name}); err != nil {
				t.Errorf("并发创建 %s 失败：%v", name, err)
				return
			}
			if _, err := p.ListInstances(t.Context(), cloud.ListFilter{}); err != nil {
				t.Errorf("并发列举失败：%v", err)
			}
			if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: name}); err != nil {
				t.Errorf("并发删除 %s 失败：%v", name, err)
			}
		})
	}
	wg.Wait()

	c := p.Counts()
	if c.Create != 16 || c.List != 16 || c.Delete != 16 {
		t.Fatalf("并发调用计数 = %+v，期望均为 16", c)
	}
	if len(p.Instances()) != 0 {
		t.Fatalf("全部删除后不应残留实例：%v", p.Instances())
	}
}

func TestCacheDiskLifecycleAndCandidateZones(t *testing.T) {
	t.Parallel()

	p := NewProvider(cloud.KindGCP)
	fixedNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return fixedNow })

	p.SetStockoutZones("z-b")
	_, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-stockout",
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-b"]}`),
		CandidateZones: []string{"z-b"},
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:   "kiln-cache-tpl-00000001",
			SizeGB: 100,
		},
	})
	if !cloud.IsKind(err, cloud.ErrStockout) {
		t.Fatalf("期望 ErrStockout，实际 %v", err)
	}
	if len(p.Disks()) != 0 {
		t.Fatalf("CreateNew 缺货失败绝不能残留孤儿盘：%v", p.Disks())
	}

	res1, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-1",
		ProviderID:     3,
		TemplateID:     9,
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-b","z-c"]}`),
		CandidateZones: []string{"z-b", "z-c"},
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:   "kiln-cache-tpl-00000001",
			SizeGB: 100,
		},
	})
	if err != nil {
		t.Fatalf("CreateNew 失败：%v", err)
	}
	if res1.Zone != "z-c" || res1.DiskProviderRef != "fake://gcp/zones/z-c/disks/kiln-cache-tpl-00000001" {
		t.Fatalf("CreateNew 结果异常：%+v", res1)
	}

	disks, err := p.ListDisks(t.Context(), cloud.ListFilter{})
	if err != nil || len(disks) != 1 {
		t.Fatalf("ListDisks = (%+v, %v)，期望 1 块盘", disks, err)
	}
	if disks[0].Zone != "z-c" || len(disks[0].Users) != 1 || disks[0].Users[0] != res1.ProviderRef || !disks[0].CreatedAt.Equal(fixedNow) {
		t.Fatalf("新建盘属性异常：%+v", disks[0])
	}
	if disks[0].Labels["kiln-disk-role"] != "cache" || disks[0].Labels["kiln-template"] != "9" {
		t.Fatalf("新建盘标签缺失：%+v", disks[0].Labels)
	}

	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name: "vm-conflict",
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:        disks[0].Name,
			Zone:        disks[0].Zone,
			ProviderRef: disks[0].ProviderRef,
		},
	})
	if !cloud.IsKind(err, cloud.ErrDiskInUse) {
		t.Fatalf("挂载占用中的盘应返回 ErrDiskInUse，实际 %v", err)
	}
	if err := p.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: disks[0].Name, Zone: disks[0].Zone}); !cloud.IsKind(err, cloud.ErrDiskInUse) {
		t.Fatalf("删除占用中的盘应返回 ErrDiskInUse，实际 %v", err)
	}

	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "vm-1"}); err != nil {
		t.Fatalf("DeleteInstance 失败：%v", err)
	}
	disks, err = p.ListDisks(t.Context(), cloud.ListFilter{})
	if err != nil || len(disks) != 1 || len(disks[0].Users) != 0 {
		t.Fatalf("删除实例后盘应解绑保留：%+v err=%v", disks, err)
	}

	p.SetBusyDisks(disks[0].Name)
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name: "vm-lag",
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:        disks[0].Name,
			Zone:        disks[0].Zone,
			ProviderRef: disks[0].ProviderRef,
		},
	})
	if !cloud.IsKind(err, cloud.ErrDiskInUse) {
		t.Fatalf("busyDisks 注入应触发 ErrDiskInUse，实际 %v", err)
	}
	p.SetBusyDisks()

	p.SetStockoutZones("z-c")
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-reuse-stockout",
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-c"]}`),
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:        disks[0].Name,
			Zone:        disks[0].Zone,
			ProviderRef: disks[0].ProviderRef,
		},
	})
	if !cloud.IsKind(err, cloud.ErrStockout) {
		t.Fatalf("盘所在区缺货应返回 ErrStockout，实际 %v", err)
	}
	p.SetStockoutZones()

	res2, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-2",
		TemplateConfig: json.RawMessage(`{"zones":["z-a","z-c"]}`),
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:        disks[0].Name,
			Zone:        disks[0].Zone,
			ProviderRef: disks[0].ProviderRef,
		},
	})
	if err != nil {
		t.Fatalf("Reuse 应成功，实际 %v", err)
	}
	if res2.Zone != "z-c" || res2.DiskProviderRef != disks[0].ProviderRef {
		t.Fatalf("Reuse 结果异常：%+v", res2)
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "vm-2"}); err != nil {
		t.Fatalf("清理 vm-2 失败：%v", err)
	}

	p.RemoveDisk(disks[0].Name)
	_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name: "vm-missing-disk",
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:        disks[0].Name,
			Zone:        disks[0].Zone,
			ProviderRef: disks[0].ProviderRef,
		},
	})
	if !cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("复用失踪盘应返回 ErrNotFound，实际 %v", err)
	}
}

func TestCacheDiskSafetyGuardsAndScopedProvider(t *testing.T) {
	t.Parallel()

	drv := NewDriver(cloud.KindGCP)
	prodProv, err := drv.Open([]byte(`{"cluster_tag":"prod"}`), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	stagingProv, err := drv.Open([]byte(`{"cluster_tag":"staging"}`), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}

	prodDisks, ok := prodProv.(cloud.CacheDiskProvider)
	if !ok {
		t.Fatalf("scopedProvider 必须实现 cloud.CacheDiskProvider")
	}
	stagingDisks, ok := stagingProv.(cloud.CacheDiskProvider)
	if !ok {
		t.Fatalf("scopedProvider(staging) 必须实现 cloud.CacheDiskProvider")
	}

	drv.Provider().SeedDisks(
		cloud.RemoteDisk{
			Name: "prod-cache",
			Zone: "z-a",
			Labels: map[string]string{
				"managed-by":     "kiln",
				"kiln-cluster":   "prod",
				"kiln-disk-role": "cache",
			},
		},
		cloud.RemoteDisk{
			Name: "staging-cache",
			Zone: "z-a",
			Labels: map[string]string{
				"managed-by":     "kiln",
				"kiln-cluster":   "staging",
				"kiln-disk-role": "cache",
			},
		},
		cloud.RemoteDisk{
			Name: "boot-disk-no-role",
			Zone: "z-a",
			Labels: map[string]string{
				"managed-by":   "kiln",
				"kiln-cluster": "prod",
			},
		},
	)

	listProd, err := prodDisks.ListDisks(t.Context(), cloud.ListFilter{})
	if err != nil || len(listProd) != 1 || listProd[0].Name != "prod-cache" {
		t.Fatalf("prod ListDisks 异常：%+v err=%v", listProd, err)
	}
	listStaging, err := stagingDisks.ListDisks(t.Context(), cloud.ListFilter{})
	if err != nil || len(listStaging) != 1 || listStaging[0].Name != "staging-cache" {
		t.Fatalf("staging ListDisks 异常：%+v err=%v", listStaging, err)
	}

	if err := prodDisks.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "boot-disk-no-role", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("无 cache 角色标签的盘应拒绝删除，实际 %v", err)
	}
	if err := prodDisks.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "staging-cache", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("跨集群盘应拒绝删除，实际 %v", err)
	}
	if err := prodDisks.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "not-exist", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("删除不存在的盘应返回 ErrNotFound，实际 %v", err)
	}
	if err := prodDisks.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "prod-cache", Zone: "z-a"}); err != nil {
		t.Fatalf("合法删除 prod-cache 失败：%v", err)
	}

	drv.Provider().SetFailListDisks(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "无盘列举权限"})
	rep, err := cloud.DiagnoseConnection(t.Context(), prodProv)
	if err != nil || !rep.OK {
		t.Fatalf("ListDisks 失败注入不应导致 DiagnoseConnection 变红：rep=%+v err=%v", rep, err)
	}
	drv.Provider().SetFailListDisks(nil)
}

func TestDriverParseTemplateCacheConfig(t *testing.T) {
	t.Parallel()

	gcpDrv := NewDriver(cloud.KindGCP)
	if got := cloud.ParseTemplateCacheConfig(gcpDrv, []byte(`{"zones":[" us-central1-a ","us-central1-a"]}`)); got.DiskType != "pd-balanced" || !slices.Equal(got.Zones, []string{"us-central1-a"}) {
		t.Fatalf("GCP fakecloud 应默认 pd-balanced：%+v", got)
	}

	awsDrv := NewDriver(cloud.Kind("aws"))
	awsDrv.DefaultDiskType = "gp3"
	if got := cloud.ParseTemplateCacheConfig(awsDrv, []byte(`{"zones":["us-east-1a","us-east-1b"]}`)); got.DiskType != "gp3" || !slices.Equal(got.Zones, []string{"us-east-1a", "us-east-1b"}) {
		t.Fatalf("自定义 AWS DefaultDiskType 应生效：%+v", got)
	}
	if got := cloud.ParseTemplateCacheConfig(awsDrv, []byte(`{"disk_type":"io2","cache_disk_type":"io2-block","zones":["us-east-1a"]}`)); got.DiskType != "io2-block" {
		t.Fatalf("显式 cache_disk_type 应覆盖 DefaultDiskType：%+v", got)
	}

	otherDrv := NewDriver(cloud.Kind("other"))
	if got := cloud.ParseTemplateCacheConfig(otherDrv, []byte(`{"zones":["z1"]}`)); got.DiskType != "" || !slices.Equal(got.Zones, []string{"z1"}) {
		t.Fatalf("未设置 DefaultDiskType 的非 GCP 驱动不应回退 pd-balanced：%+v", got)
	}
}
