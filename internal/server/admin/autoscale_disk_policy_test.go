package admin

import (
	"math"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

func TestRPC_AutoscaleCacheDiskGuards(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:            "gcp-disk-guard",
		Kind:            "gcp",
		ProjectId:       "proj-a",
		ClusterTag:      "tag-a",
		CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	prov := created.Msg.Provider

	tplResp, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId:       prov.Id,
		Name:             "tpl-disk-guard",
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

	// 创建实例与缓存盘并使实例终态结算，仅保留一块 idle 缓存盘
	inst, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tpl.Id, Name: "kiln-vm-seed", Pool: "default", RequestID: "req-seed", Spot: true, TriggerReason: "missing",
	})
	e.must(err)
	disk, err := e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.Id, TemplateID: tpl.Id, InstanceID: inst.ID, Name: "kiln-cache-guard-1", SizeGB: 80, DiskType: "pd-balanced",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", "projects/proj-a/zones/us-central1-a/disks/kiln-cache-guard-1"))
	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, inst.ID, "idle", time.Now())
	e.must(err)
	_, err = e.autoscale.RecordMonthlyUsage(ctx, autoscale.UsageReportInput{
		InstanceID: inst.ID, Month: time.Now().UTC().Format("2006-01"),
		ProviderKind: "gcp", ProviderName: prov.Name, TemplateName: tpl.Name, RuntimeSeconds: 60,
	})
	e.must(err)

	// idle 盘应阻塞删除模板、删除云账号和修改云账号归属字段，并引导使用 kiln cloud disk 命令
	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: tpl.Id}))
	wantCode(t, "活跃缓存盘阻止删模板", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "kiln cloud disk list") || !strings.Contains(err.Error(), "kiln cloud disk delete") {
		t.Fatalf("删模板报错缺少引导提示：%v", err)
	}

	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov.Id}))
	wantCode(t, "活跃缓存盘阻止删云账号", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "kiln cloud disk list") || !strings.Contains(err.Error(), "kiln cloud disk delete") {
		t.Fatalf("删云账号报错缺少引导提示：%v", err)
	}

	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:        prov.Id,
		ProjectId: new("proj-b"),
	}))
	wantCode(t, "活跃缓存盘阻止改 project_id", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "kiln cloud disk list") {
		t.Fatalf("更新云账号报错缺少引导提示：%v", err)
	}

	beforeCalls := e.fakeCloud.Provider().Counts().TestConnection
	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:                 prov.Id,
		ClusterTag:         new("tag-b"),
		ValidateConnection: true,
	}))
	wantCode(t, "活跃缓存盘阻止 --validate 改 cluster_tag", err, connect.CodeFailedPrecondition)
	if e.fakeCloud.Provider().Counts().TestConnection != beforeCalls {
		t.Fatal("存在未释放缓存盘时应在探测远端前快速拒绝")
	}

	// 允许调整非归属字段
	updOK, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:           prov.Id,
		MaxInstances: new(int32(9)),
	}))
	e.must(err)
	if updOK.Msg.Provider.MaxInstances != 9 {
		t.Fatalf("调整 max_instances 异常：%v", updOK.Msg.Provider)
	}

	// 标记 deleting 仍是非终态，继续拦截；标记 deleted 后放行
	e.must(e.autoscale.MarkCacheDiskDeleting(ctx, disk.ID, "清理中"))
	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: tpl.Id}))
	wantCode(t, "deleting 缓存盘仍阻止删模板", err, connect.CodeFailedPrecondition)

	e.must(e.autoscale.MarkCacheDiskDeleted(ctx, disk.ID, "已删", time.Now()))
	updAfter, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:        prov.Id,
		ProjectId: new("proj-b"),
	}))
	e.must(err)
	if updAfter.Msg.Provider.ProjectId != "proj-b" {
		t.Fatalf("缓存盘销毁后应允许更新 project_id：%v", updAfter.Msg.Provider)
	}
	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: tpl.Id}))
	e.must(err)
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov.Id}))
	e.must(err)
}

func TestRPC_AutoscaleCacheDiskListDeleteAndInstanceFields(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-disks", Kind: "gcp", ProjectId: "proj-d", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	prov := created.Msg.Provider

	mkTpl := func(name string) *apiv1.CloudTemplate {
		t.Helper()
		resp, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
			ProviderId:       prov.Id,
			Name:             name,
			Platforms:        []string{"linux/amd64"},
			Executors:        []string{"host"},
			Cpu:              4,
			MemoryBytes:      8 << 30,
			MachineType:      "e2-standard-4",
			Image:            "img",
			Zones:            []string{"us-central1-a"},
			CacheDiskEnabled: true,
			CacheDiskSizeGb:  new(int32(60)),
		}))
		e.must(err)
		return resp.Msg.Template
	}
	tplA := mkTpl("tpl-a")
	tplB := mkTpl("tpl-b")

	// 1. creating 盘绑定 inst-creating
	instCreating, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tplA.Id, Name: "inst-creating", Pool: "default", RequestID: "r-c", Spot: true,
	})
	e.must(err)
	_, err = e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.Id, TemplateID: tplA.Id, InstanceID: instCreating.ID, Name: "kiln-cache-creating", SizeGB: 60, DiskType: "pd-balanced",
	})
	e.must(err)

	// 2. attached 盘绑定 inst-attached
	instAttached, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tplA.Id, Name: "inst-attached", Pool: "default", RequestID: "r-a", Spot: true,
	})
	e.must(err)
	diskAttached, err := e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.Id, TemplateID: tplA.Id, InstanceID: instAttached.ID, Name: "kiln-cache-attached", SizeGB: 60, DiskType: "pd-balanced",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(ctx, diskAttached.ID, "us-central1-a", "ref-attached"))
	e.must(e.autoscale.MarkInstanceBooting(ctx, instAttached.ID, "us-central1-a", "vm-ref-attached"))

	// 3. idle 盘归属 tpl-a
	instIdle, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tplA.Id, Name: "inst-idle", Pool: "default", RequestID: "r-i", Spot: true,
	})
	e.must(err)
	diskIdle, err := e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.Id, TemplateID: tplA.Id, InstanceID: instIdle.ID, Name: "kiln-cache-idle", SizeGB: 60, DiskType: "pd-balanced",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(ctx, diskIdle.ID, "us-central1-a", "ref-idle"))
	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, instIdle.ID, "idle", time.Now())
	e.must(err)

	// 4. deleted 盘归属 tpl-b
	instDel, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tplB.Id, Name: "inst-del", Pool: "default", RequestID: "r-d", Spot: true,
	})
	e.must(err)
	diskDel, err := e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.Id, TemplateID: tplB.Id, InstanceID: instDel.ID, Name: "kiln-cache-deleted", SizeGB: 60, DiskType: "pd-balanced",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(ctx, diskDel.ID, "us-central1-a", "ref-del"))
	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, instDel.ID, "idle", time.Now())
	e.must(err)
	e.must(e.autoscale.MarkCacheDiskDeleted(ctx, diskDel.ID, "过期清理", time.Now()))

	// CloudInstance 携带 cache_disk_id 与 cache_disk_name
	instResp, err := cl.ListCloudInstances(ctx, req(&apiv1.ListCloudInstancesRequest{ActiveOnly: true}))
	e.must(err)
	byInstName := map[string]*apiv1.CloudInstance{}
	for _, i := range instResp.Msg.Instances {
		byInstName[i.Name] = i
	}
	if got := byInstName["inst-attached"]; got == nil || got.CacheDiskId != diskAttached.ID || got.CacheDiskName != "kiln-cache-attached" {
		t.Fatalf("CloudInstance 未补全缓存盘字段：%v", got)
	}

	// ListCloudCacheDisks：默认不含终态，补齐 Provider/Template/AttachedInstanceName
	activeDisks, err := cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{}))
	e.must(err)
	if len(activeDisks.Msg.Disks) != 3 {
		t.Fatalf("默认应返回 3 块非终态盘，实际 %d：%v", len(activeDisks.Msg.Disks), activeDisks.Msg.Disks)
	}
	byDiskName := map[string]*apiv1.CloudCacheDisk{}
	for _, d := range activeDisks.Msg.Disks {
		byDiskName[d.Name] = d
	}
	att := byDiskName["kiln-cache-attached"]
	if att == nil || att.ProviderName != "gcp-disks" || att.ProviderKind != "gcp" || att.TemplateName != "tpl-a" ||
		att.AttachedInstanceId != instAttached.ID || att.AttachedInstanceName != "inst-attached" || att.Zone != "us-central1-a" || att.ProviderRef != "ref-attached" {
		t.Fatalf("attached 盘字段补全异常：%v", att)
	}
	if cr := byDiskName["kiln-cache-creating"]; cr == nil || cr.AttachedInstanceName != "inst-creating" {
		t.Fatalf("creating 盘绑定实例名异常：%v", cr)
	}

	// include_terminal=true 与按 template 筛选
	allDisks, err := cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{IncludeTerminal: true}))
	e.must(err)
	if len(allDisks.Msg.Disks) != 4 {
		t.Fatalf("include_terminal=true 应返回 4 块盘，实际 %d", len(allDisks.Msg.Disks))
	}
	tplBActive, err := cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{Template: "tpl-b"}))
	e.must(err)
	if len(tplBActive.Msg.Disks) != 0 {
		t.Fatalf("tpl-b 不应有非终态盘：%v", tplBActive.Msg.Disks)
	}
	tplBAll, err := cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{Template: "tpl-b", IncludeTerminal: true}))
	e.must(err)
	if len(tplBAll.Msg.Disks) != 1 || tplBAll.Msg.Disks[0].Name != "kiln-cache-deleted" || tplBAll.Msg.Disks[0].DeletedAt == 0 {
		t.Fatalf("tpl-b 含终态盘筛选异常：%v", tplBAll.Msg.Disks)
	}
	_, err = cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{Template: "no-such-tpl"}))
	wantCode(t, "按不存在模板筛选", err, connect.CodeNotFound)

	// DeleteCloudCacheDisk 拒绝校验
	_, err = cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "   "}))
	wantCode(t, "空盘名", err, connect.CodeInvalidArgument)
	_, err = cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "kiln-cache-missing"}))
	wantCode(t, "不存在的盘", err, connect.CodeNotFound)

	_, err = cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "kiln-cache-creating"}))
	wantCode(t, "creating 盘禁止删除", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "kiln cloud instance terminate inst-creating") {
		t.Fatalf("creating 盘拒绝提示缺少实例终止命令：%v", err)
	}

	_, err = cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "kiln-cache-attached"}))
	wantCode(t, "attached 盘禁止删除", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "kiln cloud instance terminate inst-attached") {
		t.Fatalf("attached 盘拒绝提示缺少实例终止命令：%v", err)
	}

	_, err = cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "kiln-cache-deleted"}))
	wantCode(t, "deleted 终态盘拒绝删除", err, connect.CodeFailedPrecondition)

	// DeleteCloudCacheDisk 正常删除 idle 盘 + 唤醒 hub + 写审计日志 + 幂等 deleting
	ch := e.hub.JobsChanged()
	delResp, err := cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "kiln-cache-idle"}))
	e.must(err)
	assertManualDeletedDisk(t, e, delResp.Msg.Disk)
	select {
	case <-ch:
	default:
		t.Fatal("DeleteCloudCacheDisk 未唤醒 hub.All()")
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action='cloud.cache_disk.delete' AND detail->>'name'='kiln-cache-idle'`); n != 1 {
		t.Fatalf("缺少 cloud.cache_disk.delete 审计记录，count=%d", n)
	}

	// 对已处于 deleting 的盘再次调用幂等成功
	ch2 := e.hub.JobsChanged()
	delAgain, err := cl.DeleteCloudCacheDisk(ctx, req(&apiv1.DeleteCloudCacheDiskRequest{Name: "kiln-cache-idle"}))
	e.must(err)
	if delAgain.Msg.Disk.State != string(autoscale.CacheDiskDeleting) {
		t.Fatalf("幂等删除 deleting 盘异常：%v", delAgain.Msg.Disk)
	}
	select {
	case <-ch2:
	default:
		t.Fatal("幂等删除 deleting 盘未唤醒 hub.All()")
	}
}

func TestRPC_AutoscaleCostModelAndUsageBreakdown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	provResp, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:            "gcp-cost",
		Kind:            "gcp",
		ProjectId:       "proj-cost",
		CredentialsJson: []byte(`{"client_email":"sa@proj.iam.gserviceaccount.com","private_key":"k"}`),
	}))
	e.must(err)

	base := func(name string) *apiv1.CreateCloudTemplateRequest {
		return &apiv1.CreateCloudTemplateRequest{
			ProviderId:        provResp.Msg.Provider.Id,
			Name:              name,
			Platforms:         []string{"windows/amd64"},
			Executors:         []string{"host"},
			Cpu:               4,
			MemoryBytes:       16 << 30,
			HourlyCostUsd:     0.12,
			MachineType:       "n2d-standard-4",
			Image:             "projects/windows-cloud/global/images/family/windows-2022",
			Zones:             []string{"us-central1-a"},
			RunnerDownloadUrl: "https://example.com/kiln-runner.exe",
		}
	}

	// 默认 min_billing_seconds = 60，其余拆项单价默认为 0
	defResp, err := cl.CreateCloudTemplate(ctx, req(base("tpl-cost-def")))
	e.must(err)
	if defResp.Msg.Template.MinBillingSeconds != DefaultTemplateMinBillingSec ||
		defResp.Msg.Template.OsLicensePerVcpuHourlyUsd != 0 ||
		defResp.Msg.Template.DiskGbMonthlyUsd != 0 ||
		defResp.Msg.Template.EphemeralIpHourlyUsd != 0 {
		t.Fatalf("默认成本字段异常：%v", defResp.Msg.Template)
	}

	// 显式指定拆项单价与 min_billing_seconds = 0
	customReq := base("tpl-cost-custom")
	customReq.OsLicensePerVcpuHourlyUsd = 0.046
	customReq.DiskGbMonthlyUsd = 0.1
	customReq.EphemeralIpHourlyUsd = 0.005
	customReq.MinBillingSeconds = new(int32(0))
	customResp, err := cl.CreateCloudTemplate(ctx, req(customReq))
	e.must(err)
	got := customResp.Msg.Template
	if got.OsLicensePerVcpuHourlyUsd != 0.046 || got.DiskGbMonthlyUsd != 0.1 || got.EphemeralIpHourlyUsd != 0.005 || got.MinBillingSeconds != 0 {
		t.Fatalf("自定义成本字段异常：%v", got)
	}

	// Update 仅改部分字段，保留未传字段
	updResp, err := cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		TargetName:        "tpl-cost-custom",
		DiskGbMonthlyUsd:  new(0.17),
		MinBillingSeconds: new(int32(120)),
	}))
	e.must(err)
	if updResp.Msg.Template.OsLicensePerVcpuHourlyUsd != 0.046 ||
		updResp.Msg.Template.DiskGbMonthlyUsd != 0.17 ||
		updResp.Msg.Template.EphemeralIpHourlyUsd != 0.005 ||
		updResp.Msg.Template.MinBillingSeconds != 120 {
		t.Fatalf("更新后成本字段异常：%v", updResp.Msg.Template)
	}

	// 非法价格（负数 / NaN / Inf）与负 min_billing_seconds 一律拒绝
	for _, tc := range []struct {
		name string
		mod  func(*apiv1.CreateCloudTemplateRequest)
	}{
		{"负授权价", func(r *apiv1.CreateCloudTemplateRequest) { r.OsLicensePerVcpuHourlyUsd = -0.01 }},
		{"NaN授权价", func(r *apiv1.CreateCloudTemplateRequest) { r.OsLicensePerVcpuHourlyUsd = math.NaN() }},
		{"Inf磁盘价", func(r *apiv1.CreateCloudTemplateRequest) { r.DiskGbMonthlyUsd = math.Inf(1) }},
		{"负IP价", func(r *apiv1.CreateCloudTemplateRequest) { r.EphemeralIpHourlyUsd = -0.001 }},
		{"负最低计费秒", func(r *apiv1.CreateCloudTemplateRequest) { r.MinBillingSeconds = new(int32(-1)) }},
	} {
		r := base("bad-" + tc.name)
		tc.mod(r)
		_, err = cl.CreateCloudTemplate(ctx, req(r))
		wantCode(t, tc.name, err, connect.CodeInvalidArgument)
	}

	// 月度用量拆项透传与当月汇总聚合
	curMonth := time.Now().UTC().Format("2006-01")
	e.exec(`INSERT INTO cloud_usage_monthly
		(month, provider_kind, provider_name, template_name, spot, launches, failures, preemptions, jobs_executed,
		 runtime_seconds, exec_seconds, compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd)
		VALUES
		($1, 'gcp', 'gcp-cost', 'tpl-cost-custom', true, 3, 0, 1, 5, 1000, 750, 0.20, 0.10, 0.05, 0.02, 0.37),
		($1, 'gcp', 'gcp-cost', 'tpl-cost-def', false, 2, 1, 0, 2, 500, 250, 0.30, 0.00, 0.03, 0.01, 0.34)`, curMonth)

	usageResp, err := cl.GetCloudUsage(ctx, req(&apiv1.GetCloudUsageRequest{Month: curMonth}))
	e.must(err)
	if len(usageResp.Msg.MonthlyUsage) != 2 {
		t.Fatalf("应返回 2 条月度明细，实际 %d", len(usageResp.Msg.MonthlyUsage))
	}
	cm := usageResp.Msg.CurrentMonth
	if cm.RuntimeSeconds != 1500 || cm.ExecSeconds != 1000 ||
		math.Abs(cm.ComputeCostUsd-0.50) > 1e-9 ||
		math.Abs(cm.LicenseCostUsd-0.10) > 1e-9 ||
		math.Abs(cm.DiskCostUsd-0.08) > 1e-9 ||
		math.Abs(cm.IpCostUsd-0.03) > 1e-9 ||
		math.Abs(cm.EstimatedCostUsd-0.71) > 1e-9 {
		t.Fatalf("当月拆项汇总不符：%v", cm)
	}
	ov, err := e.svc.AutoscaleOverview(ctx)
	e.must(err)
	if ov.CurrentMonth.ExecSeconds != 1000 || math.Abs(ov.CurrentMonth.LicenseCostUSD-0.10) > 1e-9 {
		t.Fatalf("AutoscaleOverview 当月汇总不符：%+v", ov.CurrentMonth)
	}
}

func TestRPC_AutoscaleNilStore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := e.ctx

	// 未启用 autoscale 存储时安全返回空状态
	noAutoscaleSvc := New(Config{}, Deps{DB: e.db})
	stNil, err := noAutoscaleSvc.AutoscaleStatus(ctx)
	e.must(err)
	if stNil.Configured {
		t.Fatal("autoscale=nil 时 Configured 应为 false")
	}
	ovNil, err := noAutoscaleSvc.AutoscaleOverview(ctx)
	e.must(err)
	if ovNil.Configured {
		t.Fatal("autoscale=nil 时 Overview.Configured 应为 false")
	}
}

func assertManualDeletedDisk(t *testing.T, e *testEnv, disk *apiv1.CloudCacheDisk) {
	t.Helper()
	if disk.State != string(autoscale.CacheDiskDeleting) || disk.LastError != "" ||
		disk.DeletionReason != autoscale.DiskDeletionManual || disk.ErrorKind != CacheDiskErrorRetired {
		t.Fatalf("DeleteCloudCacheDisk 返回异常：%v", disk)
	}
	got, err := e.autoscale.GetCacheDisk(e.ctx, disk.Id)
	e.must(err)
	if got.DeletionReason != autoscale.DiskDeletionManual || got.LastError != "" {
		t.Fatalf("手动删除应写入 deletion_reason=%q 且不污染 last_error：%+v", autoscale.DiskDeletionManual, got)
	}
}

func TestRPC_AutoscaleDiskBudgetsAndErrorClassification(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	creds := []byte(`{"client_email":"sa@proj.iam.gserviceaccount.com","private_key":"k"}`)
	provA, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-a", Kind: "gcp", ProjectId: "proj-a", MaxInstances: new(int32(4)),
		MaxIdleCacheDisks: new(int32(2)), CredentialsJson: creds,
	}))
	e.must(err)
	if provA.Msg.Provider.MaxIdleCacheDisks == nil || *provA.Msg.Provider.MaxIdleCacheDisks != 2 {
		t.Fatalf("CreateCloudProvider max_idle_cache_disks 异常：%v", provA.Msg.Provider)
	}

	provB, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-b", Kind: "gcp", ProjectId: "proj-b", MaxInstances: new(int32(3)),
		MaxIdleCacheDisks: new(int32(0)), CredentialsJson: creds,
	}))
	e.must(err)
	if provB.Msg.Provider.MaxIdleCacheDisks == nil || *provB.Msg.Provider.MaxIdleCacheDisks != 0 {
		t.Fatalf("0 预算云账号创建异常：%v", provB.Msg.Provider)
	}

	_, err = cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-neg", Kind: "gcp", ProjectId: "proj-neg", MaxIdleCacheDisks: new(int32(-1)), CredentialsJson: creds,
	}))
	wantCode(t, "负账号空闲盘预算应拒绝", err, connect.CodeInvalidArgument)

	// Update: 冲突参数拒绝、修改为 5、清除回 nil
	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		TargetName: "gcp-a", MaxIdleCacheDisks: new(int32(3)), ClearMaxIdleCacheDisks: true,
	}))
	wantCode(t, "同时设置和清除 max_idle_cache_disks 应拒绝", err, connect.CodeInvalidArgument)

	updA, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		TargetName: "gcp-a", MaxIdleCacheDisks: new(int32(5)),
	}))
	e.must(err)
	if updA.Msg.Provider.MaxIdleCacheDisks == nil || *updA.Msg.Provider.MaxIdleCacheDisks != 5 {
		t.Fatalf("更新 max_idle_cache_disks=5 异常：%v", updA.Msg.Provider)
	}
	clearedA, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		TargetName: "gcp-a", ClearMaxIdleCacheDisks: true,
	}))
	e.must(err)
	if clearedA.Msg.Provider.MaxIdleCacheDisks != nil {
		t.Fatalf("清除 max_idle_cache_disks 后应为 nil：%v", clearedA.Msg.Provider)
	}

	// 全局空闲盘预算 RPC：设 4 -> 设 0 -> 拒 -1 -> 清空
	ch := e.hub.JobsChanged()
	set4, err := cl.SetAutoscaleGlobalDiskBudget(ctx, req(&apiv1.SetAutoscaleGlobalDiskBudgetRequest{MaxIdleCacheDisks: new(int32(4))}))
	e.must(err)
	if set4.Msg.GlobalMaxIdleCacheDisks == nil || *set4.Msg.GlobalMaxIdleCacheDisks != 4 {
		t.Fatalf("SetAutoscaleGlobalDiskBudget(4) = %v", set4.Msg)
	}
	select {
	case <-ch:
	default:
		t.Fatal("SetAutoscaleGlobalDiskBudget 未唤醒 hub")
	}
	set0, err := cl.SetAutoscaleGlobalDiskBudget(ctx, req(&apiv1.SetAutoscaleGlobalDiskBudgetRequest{MaxIdleCacheDisks: new(int32(0))}))
	e.must(err)
	if set0.Msg.GlobalMaxIdleCacheDisks == nil || *set0.Msg.GlobalMaxIdleCacheDisks != 0 {
		t.Fatalf("SetAutoscaleGlobalDiskBudget(0) = %v", set0.Msg)
	}
	_, err = cl.SetAutoscaleGlobalDiskBudget(ctx, req(&apiv1.SetAutoscaleGlobalDiskBudgetRequest{MaxIdleCacheDisks: new(int32(-1))}))
	wantCode(t, "负全局预算应拒绝", err, connect.CodeInvalidArgument)

	tplA, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId: provA.Msg.Provider.Id, Name: "tpl-amd64", Platforms: []string{"linux/amd64"}, Executors: []string{"host"},
		Cpu: 4, MemoryBytes: 8 << 30, MachineType: "e2-standard-4", Image: "img", Zones: []string{"us-central1-a"},
		CacheDiskEnabled: true, CacheDiskSizeGb: new(int32(60)),
	}))
	e.must(err)
	tplB, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId: provB.Msg.Provider.Id, Name: "tpl-arm64", Platforms: []string{"linux/arm64"}, Executors: []string{"host"},
		Cpu: 4, MemoryBytes: 8 << 30, MachineType: "t2a-standard-4", Image: "img", Zones: []string{"us-central1-a"},
		CacheDiskEnabled: true, CacheDiskSizeGb: new(int32(60)),
	}))
	e.must(err)

	// 构造不同故障分类的缓存盘与带换区轨迹的实例
	e.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, zone, state, spot, zone_fallback_note)
		VALUES ($1, $2, 'inst-fallback', 'us-central1-b', 'online', true, 'us-central1-a(stockout) -> us-central1-b')`,
		provA.Msg.Provider.Id, tplA.Msg.Template.Id)
	e.exec(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, state, deleted_at, deletion_reason, last_error)
		VALUES
		($1, $2, 'disk-healthy', 'us-central1-a', 'ref-1', 60, 'pd-balanced', 'linux/amd64', 'idle', NULL, '', ''),
		($1, $2, 'disk-retired', 'us-central1-a', 'ref-2', 60, 'pd-balanced', 'linux/amd64', 'deleted', now(), 'account_idle_budget', ''),
		($1, $2, 'disk-create-failed', 'us-central1-a', '', 60, 'pd-balanced', 'linux/amd64', 'failed', now(), 'create_failed', 'ZONE_RESOURCE_POOL_EXHAUSTED'),
		($1, $2, 'disk-fault', 'us-central1-a', 'ref-3', 60, 'pd-balanced', 'linux/amd64', 'deleting', NULL, 'toxic_boot_failures', '连续 2 次启动未上线'),
		($1, $2, 'disk-legacy-stockout', 'us-central1-a', 'ref-4', 60, 'pd-balanced', 'linux/amd64', 'idle', NULL, '', '创建实例失败：stockout'),
		($3, $4, 'disk-prov-b', 'us-central1-a', 'ref-5', 60, 'pd-balanced', 'linux/arm64', 'idle', NULL, '', '')`,
		provA.Msg.Provider.Id, tplA.Msg.Template.Id, provB.Msg.Provider.Id, tplB.Msg.Template.Id)

	// 状态与云账号空闲盘计数
	st, err := cl.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
	e.must(err)
	if st.Msg.GlobalMaxIdleCacheDisks == nil || *st.Msg.GlobalMaxIdleCacheDisks != 0 || st.Msg.IdleCacheDisks != 3 {
		t.Fatalf("GetAutoscaleStatus 预算与闲置盘计数异常：%v", st.Msg)
	}
	provsResp, err := cl.ListCloudProviders(ctx, req(&apiv1.ListCloudProvidersRequest{}))
	e.must(err)
	idleByName := map[string]int32{}
	for _, p := range provsResp.Msg.Providers {
		idleByName[p.Name] = p.IdleCacheDisks
	}
	if idleByName["gcp-a"] != 2 || idleByName["gcp-b"] != 1 {
		t.Fatalf("云账号闲置盘计数异常：%v", idleByName)
	}

	// 按 provider 筛选与故障分类校验
	provADisks, err := cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{IncludeTerminal: true, Provider: "gcp-a"}))
	e.must(err)
	if len(provADisks.Msg.Disks) != 5 {
		t.Fatalf("gcp-a 应有 5 块盘，实际 %d", len(provADisks.Msg.Disks))
	}
	byName := map[string]*apiv1.CloudCacheDisk{}
	for _, d := range provADisks.Msg.Disks {
		byName[d.Name] = d
	}
	wantKinds := map[string]string{
		"disk-healthy":         "",
		"disk-retired":         CacheDiskErrorRetired,
		"disk-create-failed":   CacheDiskErrorCreateFailed,
		"disk-fault":           CacheDiskErrorDiskFault,
		"disk-legacy-stockout": CacheDiskErrorCreateFailed,
	}
	for name, want := range wantKinds {
		d := byName[name]
		if d == nil || d.ErrorKind != want || d.ArchKey != "linux/amd64" {
			t.Fatalf("盘 %s 分类异常：got=%v want error_kind=%q", name, d, want)
		}
	}
	_, err = cl.ListCloudCacheDisks(ctx, req(&apiv1.ListCloudCacheDisksRequest{Provider: "missing-prov"}))
	wantCode(t, "不存在的云账号筛选", err, connect.CodeNotFound)

	insts, err := cl.ListCloudInstances(ctx, req(&apiv1.ListCloudInstancesRequest{ActiveOnly: true}))
	e.must(err)
	if len(insts.Msg.Instances) != 1 || insts.Msg.Instances[0].ZoneFallbackNote != "us-central1-a(stockout) -> us-central1-b" {
		t.Fatalf("CloudInstance.zone_fallback_note 未透传：%v", insts.Msg.Instances)
	}

	// 清除全局预算
	cleared, err := cl.SetAutoscaleGlobalDiskBudget(ctx, req(&apiv1.SetAutoscaleGlobalDiskBudgetRequest{}))
	e.must(err)
	if cleared.Msg.GlobalMaxIdleCacheDisks != nil {
		t.Fatalf("清除全局预算后应为 nil：%v", cleared.Msg)
	}
}
