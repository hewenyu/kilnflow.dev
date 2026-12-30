package admin

import (
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

func TestRPC_AutoscaleTemplateInstanceAndUsage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:            "gcp-prod",
		Kind:            "gcp",
		ProjectId:       "my-proj",
		CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	prov := created.Msg.Provider

	tplResp, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderName:      "gcp-prod",
		Name:              "linux-spot-4c",
		Pool:              "default",
		ScaleMode:         "missing_only",
		Platforms:         []string{"linux/amd64"},
		Executors:         []string{"host", "oci"},
		Cpu:               4,
		MemoryBytes:       8 << 30,
		MaxJobs:           new(int32(2)),
		Spot:              new(true),
		HourlyCostUsd:     0.05,
		Priority:          new(int32(50)),
		MaxInstances:      new(int32(3)),
		MachineType:       "e2-standard-4",
		Image:             "projects/my-proj/global/images/family/linux",
		Zones:             []string{"us-central1-a", "us-central1-b"},
		ExternalIp:        new(false),
		RunnerDownloadUrl: "https://dl.example.com/kiln-runner",
		StartupExtra:      "echo hi",
		NetworkTags:       []string{"ci-runner"},
	}))
	e.must(err)
	tpl := tplResp.Msg.Template
	if tpl.Name != "linux-spot-4c" || tpl.ProviderName != "gcp-prod" || tpl.ExternalIp || !slices.Equal(tpl.NetworkTags, []string{"ci-runner"}) {
		t.Fatalf("CreateCloudTemplate = %v", tpl)
	}

	_, err = cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId:  prov.Id,
		Name:        "linux-spot-4c",
		Platforms:   []string{"linux/amd64"},
		Executors:   []string{"host"},
		Cpu:         2,
		MemoryBytes: 4 << 30,
		MachineType: "e2-medium",
		Image:       "img",
		Zones:       []string{"us-central1-a"},
	}))
	wantCode(t, "重复模板名", err, connect.CodeAlreadyExists)

	updTpl, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:   "linux-spot-4c",
		MaxInstances: new(int32(5)),
		Spot:         new(false),
		DiskSizeGb:   new(int64(0)),
	}))
	e.must(err)
	if updTpl.Msg.Template.MaxInstances != 5 || updTpl.Msg.Template.Spot || updTpl.Msg.Template.StartupExtra != "echo hi" ||
		updTpl.Msg.Template.DiskSizeGb != DefaultTemplateDiskSizeGB {
		t.Fatalf("部分更新模板异常：%v", updTpl.Msg.Template)
	}

	modeResp, err := cl.SetCloudTemplateScaleMode(ctx, req(&apiv1.SetCloudTemplateScaleModeRequest{
		Name:      "linux-spot-4c",
		ScaleMode: "auto",
	}))
	e.must(err)
	if modeResp.Msg.Template.ScaleMode != "auto" {
		t.Fatalf("SetCloudTemplateScaleMode = %v", modeResp.Msg.Template)
	}

	inst, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tpl.Id, Name: "kiln-vm-1", Pool: "default", RequestID: "req-1", Spot: true, HourlyCostUSD: 0.05, TriggerReason: "missing",
	})
	e.must(err)
	e.must(e.autoscale.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "ref-1"))

	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Name: "linux-spot-4c"}))
	wantCode(t, "活跃实例阻止删除模板", err, connect.CodeFailedPrecondition)

	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Name: "gcp-prod"}))
	wantCode(t, "活跃实例阻止删除云账号", err, connect.CodeFailedPrecondition)

	activeList, err := cl.ListCloudInstances(ctx, req(&apiv1.ListCloudInstancesRequest{ActiveOnly: true}))
	e.must(err)
	if len(activeList.Msg.Instances) != 1 || activeList.Msg.Instances[0].Name != "kiln-vm-1" {
		t.Fatalf("ListCloudInstances = %v", activeList.Msg.Instances)
	}

	termResp, err := cl.TerminateCloudInstance(ctx, req(&apiv1.TerminateCloudInstanceRequest{Name: "kiln-vm-1"}))
	e.must(err)
	if termResp.Msg.Instance.State != "draining" || termResp.Msg.Instance.TerminationReason != "manual" {
		t.Fatalf("TerminateCloudInstance = %v", termResp.Msg.Instance)
	}

	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, inst.ID, "manual", time.Now())
	e.must(err)
	_, err = cl.TerminateCloudInstance(ctx, req(&apiv1.TerminateCloudInstanceRequest{Id: inst.ID}))
	wantCode(t, "终止终态实例", err, connect.CodeFailedPrecondition)

	curMonth := time.Now().UTC().Format("2006-01")
	_, err = e.autoscale.RecordMonthlyUsage(ctx, autoscale.UsageReportInput{
		InstanceID: inst.ID, Month: curMonth, ProviderKind: "gcp", ProviderName: "gcp-prod", TemplateName: "linux-spot-4c",
		JobsExecuted: 2, RuntimeSeconds: 1800, EstimatedCostUSD: 0.025,
	})
	e.must(err)

	usageResp, err := cl.GetCloudUsage(ctx, req(&apiv1.GetCloudUsageRequest{Month: curMonth}))
	e.must(err)
	if len(usageResp.Msg.MonthlyUsage) != 1 || usageResp.Msg.CurrentMonth.Launches != 1 || usageResp.Msg.CurrentMonth.RuntimeSeconds != 1800 {
		t.Fatalf("GetCloudUsage = %v", usageResp.Msg)
	}

	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Name: "linux-spot-4c"}))
	e.must(err)
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Name: "gcp-prod"}))
	e.must(err)
	if e.count(`SELECT count(*) FROM cloud_providers`) != 0 || e.count(`SELECT count(*) FROM cloud_templates`) != 0 {
		t.Fatal("删除后应无残留云账号与模板")
	}
}

func TestRPC_AutoscaleTemplatePlatformValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-plat", Kind: "gcp", ProjectId: "my-proj", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	provID := created.Msg.Provider.Id

	baseReq := func(name string, platforms, executors []string) *apiv1.CreateCloudTemplateRequest {
		return &apiv1.CreateCloudTemplateRequest{
			ProviderId:  provID,
			Name:        name,
			Platforms:   platforms,
			Executors:   executors,
			Cpu:         4,
			MemoryBytes: 8 << 30,
			MachineType: "e2-standard-4",
			Image:       "img",
			Zones:       []string{"us-central1-a"},
		}
	}

	_, err = cl.CreateCloudTemplate(ctx, req(baseReq("bad-unknown", []string{"freebsd/amd64"}, []string{"host"})))
	wantCode(t, "未知平台拒绝", err, connect.CodeInvalidArgument)

	_, err = cl.CreateCloudTemplate(ctx, req(baseReq("bad-host-multi", []string{"linux/amd64", "linux/arm64"}, []string{"host"})))
	wantCode(t, "纯 host 多平台拒绝", err, connect.CodeInvalidArgument)

	_, err = cl.CreateCloudTemplate(ctx, req(baseReq("bad-oci-nonlinux", []string{"linux/amd64", "windows/amd64"}, []string{"host", "oci"})))
	wantCode(t, "多平台附加非 linux 平台拒绝", err, connect.CodeInvalidArgument)

	okResp, err := cl.CreateCloudTemplate(ctx, req(baseReq("ok-oci-multi", []string{"linux/amd64", "linux/arm64"}, []string{"host", "oci"})))
	e.must(err)
	if !slices.Equal(okResp.Msg.Template.Platforms, []string{"linux/amd64", "linux/arm64"}) {
		t.Fatalf("合法多平台模板创建异常：%v", okResp.Msg.Template)
	}
}

func TestRPC_AutoscaleTemplateCacheDiskConfig(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-cd", Kind: "gcp", ProjectId: "proj-cd", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	provID := created.Msg.Provider.Id

	base := func(name string) *apiv1.CreateCloudTemplateRequest {
		return &apiv1.CreateCloudTemplateRequest{
			ProviderId:  provID,
			Name:        name,
			Platforms:   []string{"linux/amd64"},
			Executors:   []string{"host", "oci"},
			Cpu:         4,
			MemoryBytes: 8 << 30,
			MachineType: "c4a-standard-4",
			Image:       "projects/proj-cd/global/images/family/linux",
			DiskType:    "hyperdisk-balanced",
			Zones:       []string{"us-central1-a"},
		}
	}

	defReq := base("tpl-default-size")
	defReq.CacheDiskEnabled = true
	defResp, err := cl.CreateCloudTemplate(ctx, req(defReq))
	e.must(err)
	if !defResp.Msg.Template.CacheDiskEnabled || defResp.Msg.Template.CacheDiskSizeGb != DefaultTemplateCacheDiskSizeGB || defResp.Msg.Template.CacheDiskType != "" {
		t.Fatalf("开启缓存盘未指定容量时应默认 60GB：%v", defResp.Msg.Template)
	}

	customReq := base("tpl-custom")
	customReq.CacheDiskEnabled = true
	customReq.CacheDiskSizeGb = new(int32(120))
	customReq.CacheDiskType = " hyperdisk-balanced "
	customResp, err := cl.CreateCloudTemplate(ctx, req(customReq))
	e.must(err)
	if !customResp.Msg.Template.CacheDiskEnabled || customResp.Msg.Template.CacheDiskSizeGb != 120 || customResp.Msg.Template.CacheDiskType != "hyperdisk-balanced" {
		t.Fatalf("自定义缓存盘配置异常：%v", customResp.Msg.Template)
	}

	minReq := base("tpl-min")
	minReq.CacheDiskEnabled = true
	minReq.CacheDiskSizeGb = new(int32(MinTemplateCacheDiskSizeGB))
	_, err = cl.CreateCloudTemplate(ctx, req(minReq))
	e.must(err)

	maxReq := base("tpl-max")
	maxReq.CacheDiskEnabled = true
	maxReq.CacheDiskSizeGb = new(int32(MaxTemplateCacheDiskSizeGB))
	_, err = cl.CreateCloudTemplate(ctx, req(maxReq))
	e.must(err)

	for _, tc := range []struct {
		name    string
		enabled bool
		size    *int32
		dtype   string
	}{
		{"启用时显式 0", true, new(int32(0)), ""},
		{"启用时小于 10", true, new(int32(9)), ""},
		{"启用时大于 65536", true, new(int32(65537)), ""},
		{"禁用时非法非零", false, new(int32(5)), ""},
		{"负数容量", false, new(int32(-1)), ""},
		{"纯空白盘型", true, new(int32(60)), "   "},
		{"含空格盘型", true, new(int32(60)), "pd balanced"},
	} {
		r := base("bad-" + tc.name)
		r.CacheDiskEnabled = tc.enabled
		r.CacheDiskSizeGb = tc.size
		r.CacheDiskType = tc.dtype
		_, err = cl.CreateCloudTemplate(ctx, req(r))
		wantCode(t, tc.name, err, connect.CodeInvalidArgument)
	}

	// 未传缓存盘字段更新模板时应保留原有缓存盘配置
	keepResp, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:   "tpl-custom",
		MaxInstances: new(int32(4)),
	}))
	e.must(err)
	if !keepResp.Msg.Template.CacheDiskEnabled || keepResp.Msg.Template.CacheDiskSizeGb != 120 || keepResp.Msg.Template.CacheDiskType != "hyperdisk-balanced" {
		t.Fatalf("更新无关字段不应修改缓存盘配置：%v", keepResp.Msg.Template)
	}

	// 显式传空字符串清空 cache_disk_type
	clearResp, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:    "tpl-custom",
		CacheDiskType: new(""),
	}))
	e.must(err)
	if !clearResp.Msg.Template.CacheDiskEnabled || clearResp.Msg.Template.CacheDiskSizeGb != 120 || clearResp.Msg.Template.CacheDiskType != "" {
		t.Fatalf("显式清空 cache_disk_type 失败：%v", clearResp.Msg.Template)
	}

	// 纯空白 cache_disk_type 应被 gcp.ParseTemplateConfig 拒绝
	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:    "tpl-custom",
		CacheDiskType: new("   "),
	}))
	wantCode(t, "更新纯空白 cache_disk_type", err, connect.CodeInvalidArgument)

	// 初始未启用缓存盘的模板在更新开启时未传容量自动补齐 60GB
	offResp, err := cl.CreateCloudTemplate(ctx, req(base("tpl-off")))
	e.must(err)
	if offResp.Msg.Template.CacheDiskEnabled || offResp.Msg.Template.CacheDiskSizeGb != 0 {
		t.Fatalf("默认应关闭缓存盘：%v", offResp.Msg.Template)
	}
	onResp, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:       "tpl-off",
		CacheDiskEnabled: new(true),
	}))
	e.must(err)
	if !onResp.Msg.Template.CacheDiskEnabled || onResp.Msg.Template.CacheDiskSizeGb != DefaultTemplateCacheDiskSizeGB {
		t.Fatalf("更新开启缓存盘未传容量应默认 60GB：%v", onResp.Msg.Template)
	}

	// 关闭后保留原容量，再次开启沿用原容量
	offAgain, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:       "tpl-custom",
		CacheDiskEnabled: new(false),
	}))
	e.must(err)
	if offAgain.Msg.Template.CacheDiskEnabled || offAgain.Msg.Template.CacheDiskSizeGb != 120 {
		t.Fatalf("关闭缓存盘异常：%v", offAgain.Msg.Template)
	}
	reEnabled, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:       "tpl-custom",
		CacheDiskEnabled: new(true),
	}))
	e.must(err)
	if !reEnabled.Msg.Template.CacheDiskEnabled || reEnabled.Msg.Template.CacheDiskSizeGb != 120 {
		t.Fatalf("重新开启缓存盘应保留原容量：%v", reEnabled.Msg.Template)
	}
}

func TestRPC_AutoscaleTemplateProviderChangeGuard(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	provA, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-mig-a", Kind: "gcp", ProjectId: "proj-a", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	provB, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-mig-b", Kind: "gcp", ProjectId: "proj-b", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)

	tplResp, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId:       provA.Msg.Provider.Id,
		Name:             "tpl-mig",
		Platforms:        []string{"linux/amd64"},
		Executors:        []string{"host"},
		Cpu:              4,
		MemoryBytes:      8 << 30,
		MachineType:      "e2-standard-4",
		Image:            "img",
		Zones:            []string{"us-central1-a"},
		CacheDiskEnabled: true,
		CacheDiskSizeGb:  new(int32(80)),
	}))
	e.must(err)
	tpl := tplResp.Msg.Template

	// 1. 存在活跃实例时禁止切换 provider_id，但允许更新非归属字段
	inst, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: provA.Msg.Provider.Id, TemplateID: tpl.Id, Name: "kiln-mig-vm", Pool: "default", RequestID: "req-mig", Spot: true,
	})
	e.must(err)
	disk, err := e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: provA.Msg.Provider.Id, TemplateID: tpl.Id, InstanceID: inst.ID, Name: "kiln-cache-mig-1", SizeGB: 80, DiskType: "pd-balanced",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", "projects/proj-a/zones/us-central1-a/disks/kiln-cache-mig-1"))

	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		Id:         tpl.Id,
		ProviderId: new(provB.Msg.Provider.Id),
	}))
	wantCode(t, "活跃实例阻止模板切换云账号", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "活跃弹性实例") {
		t.Fatalf("报错缺少活跃实例提示：%v", err)
	}

	updNoMove, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		Id:           tpl.Id,
		MaxInstances: new(int32(4)),
	}))
	e.must(err)
	if updNoMove.Msg.Template.MaxInstances != 4 || updNoMove.Msg.Template.ProviderId != provA.Msg.Provider.Id {
		t.Fatalf("不改 provider_id 时应允许更新模板：%v", updNoMove.Msg.Template)
	}

	// 2. 实例终态后仅剩 idle 缓存盘，仍禁止切换 provider_id（含按 provider_name 切换），但允许更新其他字段
	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, inst.ID, "idle", time.Now())
	e.must(err)

	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:   "tpl-mig",
		ProviderName: new("gcp-mig-b"),
	}))
	wantCode(t, "idle 缓存盘阻止模板切换云账号", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "kiln cloud disk list --template tpl-mig") || !strings.Contains(err.Error(), "kiln cloud disk delete") {
		t.Fatalf("报错缺少缓存盘清理引导提示：%v", err)
	}

	updSize, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:      "tpl-mig",
		CacheDiskSizeGb: new(int32(100)),
	}))
	e.must(err)
	if updSize.Msg.Template.CacheDiskSizeGb != 100 || updSize.Msg.Template.ProviderId != provA.Msg.Provider.Id {
		t.Fatalf("存在 idle 盘但不改 provider_id 应允许更新模板：%v", updSize.Msg.Template)
	}

	// 3. deleting 状态仍为非终态，继续拦截；进入 deleted 终态后放行切换云账号
	e.must(e.autoscale.MarkCacheDiskDeleting(ctx, disk.ID, "清理中"))
	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		Id:         tpl.Id,
		ProviderId: new(provB.Msg.Provider.Id),
	}))
	wantCode(t, "deleting 缓存盘仍阻止模板切换云账号", err, connect.CodeFailedPrecondition)

	e.must(e.autoscale.MarkCacheDiskDeleted(ctx, disk.ID, "已删除", time.Now()))
	moved, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:   "tpl-mig",
		ProviderName: new("gcp-mig-b"),
	}))
	e.must(err)
	if moved.Msg.Template.ProviderId != provB.Msg.Provider.Id || moved.Msg.Template.ProviderName != "gcp-mig-b" {
		t.Fatalf("清理缓存盘后应允许模板切换云账号：%v", moved.Msg.Template)
	}
}

func TestRPC_AutoscaleTemplateFastIdleAndNetworkTier(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-fast-idle", Kind: "gcp", ProjectId: "proj-fi", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	provID := created.Msg.Provider.Id

	base := func(name string, platforms []string) *apiv1.CreateCloudTemplateRequest {
		return &apiv1.CreateCloudTemplateRequest{
			ProviderId:  provID,
			Name:        name,
			Platforms:   platforms,
			Executors:   []string{"host"},
			Cpu:         4,
			MemoryBytes: 8 << 30,
			MachineType: "c3d-standard-4",
			Image:       "projects/proj-fi/global/images/family/base",
			Zones:       []string{"us-central1-a"},
		}
	}

	// Linux 默认 60s + STANDARD
	linuxResp, err := cl.CreateCloudTemplate(ctx, req(base("tpl-linux-def", []string{"linux/amd64"})))
	e.must(err)
	if linuxResp.Msg.Template.FastIdleTimeoutSeconds != DefaultTemplateFastIdleSec || linuxResp.Msg.Template.NetworkTier != "STANDARD" {
		t.Fatalf("Linux 模板默认值异常：%v", linuxResp.Msg.Template)
	}

	// Windows 默认 30s + STANDARD
	winResp, err := cl.CreateCloudTemplate(ctx, req(base("tpl-win-def", []string{"windows/amd64"})))
	e.must(err)
	if winResp.Msg.Template.FastIdleTimeoutSeconds != DefaultTemplateWindowsFastIdleSec || winResp.Msg.Template.NetworkTier != "STANDARD" {
		t.Fatalf("Windows 模板默认值异常：%v", winResp.Msg.Template)
	}

	// 显式关闭（0）+ 小写 premium 规范为 PREMIUM
	offReq := base("tpl-off-prem", []string{"linux/amd64"})
	offReq.FastIdleTimeoutSeconds = new(int32(0))
	offReq.NetworkTier = " premium "
	offResp, err := cl.CreateCloudTemplate(ctx, req(offReq))
	e.must(err)
	if offResp.Msg.Template.FastIdleTimeoutSeconds != 0 || offResp.Msg.Template.NetworkTier != "PREMIUM" {
		t.Fatalf("显式关闭快回与 PREMIUM 配置异常：%v", offResp.Msg.Template)
	}

	// 边界值：15s 与等于 idle_timeout_seconds（120s）
	minReq := base("tpl-min-fi", []string{"linux/amd64"})
	minReq.FastIdleTimeoutSeconds = new(int32(MinFastIdleTimeoutSec))
	minResp, err := cl.CreateCloudTemplate(ctx, req(minReq))
	e.must(err)
	if minResp.Msg.Template.FastIdleTimeoutSeconds != MinFastIdleTimeoutSec {
		t.Fatalf("最小快速空闲阈值创建异常：%v", minResp.Msg.Template)
	}

	eqReq := base("tpl-eq-fi", []string{"linux/amd64"})
	eqReq.IdleTimeoutSeconds = new(int32(120))
	eqReq.FastIdleTimeoutSeconds = new(int32(120))
	eqResp, err := cl.CreateCloudTemplate(ctx, req(eqReq))
	e.must(err)
	if eqResp.Msg.Template.FastIdleTimeoutSeconds != 120 || eqResp.Msg.Template.IdleTimeoutSeconds != 120 {
		t.Fatalf("等于 idle_timeout_seconds 边界创建异常：%v", eqResp.Msg.Template)
	}

	// 非法 fast_idle_timeout_seconds 与 network_tier
	for _, tc := range []struct {
		name     string
		idle     *int32
		fastIdle *int32
		tier     string
	}{
		{"负数快回", nil, new(int32(-1)), ""},
		{"低于下限14s", nil, new(int32(MinFastIdleTimeoutSec - 1)), ""},
		{"高于默认空闲601s", nil, new(int32(DefaultTemplateIdleTimeoutSec + 1)), ""},
		{"高于自定义空闲91s", new(int32(90)), new(int32(91)), ""},
		{"非法网络层级", nil, nil, "ULTRA"},
	} {
		r := base("bad-"+tc.name, []string{"linux/amd64"})
		r.IdleTimeoutSeconds = tc.idle
		r.FastIdleTimeoutSeconds = tc.fastIdle
		r.NetworkTier = tc.tier
		_, err = cl.CreateCloudTemplate(ctx, req(r))
		wantCode(t, tc.name, err, connect.CodeInvalidArgument)
	}

	// 更新 idle_timeout_seconds 低于已有 fast_idle_timeout_seconds 时必须拒绝
	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:         "tpl-eq-fi",
		IdleTimeoutSeconds: new(int32(90)),
	}))
	wantCode(t, "调低 idle_timeout_seconds 低于已有 fast_idle", err, connect.CodeInvalidArgument)

	// 同时调低 fast_idle_timeout_seconds 与 idle_timeout_seconds 允许通过，且未传 network_tier 保持原值
	updBoth, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:             "tpl-eq-fi",
		IdleTimeoutSeconds:     new(int32(90)),
		FastIdleTimeoutSeconds: new(int32(45)),
	}))
	e.must(err)
	if updBoth.Msg.Template.IdleTimeoutSeconds != 90 || updBoth.Msg.Template.FastIdleTimeoutSeconds != 45 || updBoth.Msg.Template.NetworkTier != "STANDARD" {
		t.Fatalf("同步调低空闲阈值异常：%v", updBoth.Msg.Template)
	}

	// 更新 network_tier：非法值拒绝、传空字符串归为 STANDARD、未传保留原值
	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:  "tpl-off-prem",
		NetworkTier: new("FAST"),
	}))
	wantCode(t, "更新非法 network_tier", err, connect.CodeInvalidArgument)

	keepPrem, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:         "tpl-off-prem",
		IdleTimeoutSeconds: new(int32(60)),
	}))
	e.must(err)
	if keepPrem.Msg.Template.FastIdleTimeoutSeconds != 0 || keepPrem.Msg.Template.NetworkTier != "PREMIUM" {
		t.Fatalf("快回关闭时调低 idle 且未传 network_tier 应保留 PREMIUM：%v", keepPrem.Msg.Template)
	}

	resetStd, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:  "tpl-off-prem",
		NetworkTier: new(""),
	}))
	e.must(err)
	if resetStd.Msg.Template.NetworkTier != "STANDARD" {
		t.Fatalf("空 network_tier 更新应规范为 STANDARD：%v", resetStd.Msg.Template)
	}

	got, err := cl.GetCloudTemplate(ctx, req(&apiv1.GetCloudTemplateRequest{Name: "tpl-eq-fi"}))
	e.must(err)
	if got.Msg.Template.FastIdleTimeoutSeconds != 45 || got.Msg.Template.NetworkTier != "STANDARD" {
		t.Fatalf("GetCloudTemplate 字段异常：%v", got.Msg.Template)
	}
}
