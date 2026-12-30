package admin

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

func TestRPC_AutoscaleProviderLifecycle(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	st, err := cl.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
	e.must(err)
	if !st.Msg.Configured || st.Msg.GlobalEnabled || !slices.Equal(st.Msg.SupportedKinds, []string{"gcp"}) {
		t.Fatalf("初始状态异常：%v", st.Msg)
	}

	ch := e.hub.JobsChanged()
	setResp, err := cl.SetAutoscaleGlobal(ctx, req(&apiv1.SetAutoscaleGlobalRequest{Enabled: true}))
	e.must(err)
	if !setResp.Msg.GlobalEnabled {
		t.Fatal("全局开关应已开启")
	}
	select {
	case <-ch:
	default:
		t.Fatal("SetAutoscaleGlobal 未唤醒 hub")
	}

	const creds1 = `{"type":"service_account","client_email":"ctl@proj.iam.gserviceaccount.com","private_key":"SECRET-KEY-ONE"}`
	e.fakeCloud.SetCredentialsHint("ctl@proj.iam.gserviceaccount.com (key:11111111)")

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:                  "gcp-prod",
		Kind:                  "gcp",
		Enabled:               new(true),
		MaxInstances:          new(int32(8)),
		ProjectId:             "my-proj",
		Network:               "global/networks/ci",
		Subnetwork:            "regions/us-central1/subnetworks/ci",
		ClusterTag:            "prod-ci",
		VmServiceAccountEmail: "vm-runner@my-proj.iam.gserviceaccount.com",
		CredentialsJson:       []byte(creds1),
	}))
	e.must(err)
	prov := created.Msg.Provider
	if prov.Name != "gcp-prod" || prov.MaxInstances != 8 || prov.VmServiceAccountEmail != "vm-runner@my-proj.iam.gserviceaccount.com" ||
		!prov.HasCredentials || prov.CredentialsHint != "ctl@proj.iam.gserviceaccount.com (key:11111111)" {
		t.Fatalf("CreateCloudProvider = %v", prov)
	}
	if strings.Contains(created.Msg.String(), "SECRET-KEY-ONE") {
		t.Fatal("CreateCloudProvider 响应泄露了凭据")
	}

	_, err = cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:            "gcp-prod",
		Kind:            "gcp",
		ProjectId:       "my-proj",
		CredentialsJson: []byte(creds1),
	}))
	wantCode(t, "重复云账号名", err, connect.CodeAlreadyExists)

	updated, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		TargetName:   "gcp-prod",
		MaxInstances: new(int32(12)),
		ClusterTag:   new("prod-ci-2"),
	}))
	e.must(err)
	if updated.Msg.Provider.MaxInstances != 12 || updated.Msg.Provider.ClusterTag != "prod-ci-2" ||
		updated.Msg.Provider.ProjectId != "my-proj" || updated.Msg.Provider.VmServiceAccountEmail != "vm-runner@my-proj.iam.gserviceaccount.com" {
		t.Fatalf("部分更新后字段丢失：%v", updated.Msg.Provider)
	}
	rawCreds, err := e.autoscale.DecryptProviderCredentials(ctx, prov.Id)
	e.must(err)
	if string(rawCreds) != creds1 {
		t.Fatalf("更新非敏感字段应保留原凭据，实际 %q", string(rawCreds))
	}

	gotProv, err := cl.GetCloudProvider(ctx, req(&apiv1.GetCloudProviderRequest{Name: "gcp-prod"}))
	e.must(err)
	if gotProv.Msg.Provider.Id != prov.Id || strings.Contains(gotProv.Msg.String(), "SECRET-KEY-ONE") {
		t.Fatalf("GetCloudProvider 异常：%v", gotProv.Msg)
	}

	listProv, err := cl.ListCloudProviders(ctx, req(&apiv1.ListCloudProvidersRequest{}))
	e.must(err)
	if len(listProv.Msg.Providers) != 1 || strings.Contains(listProv.Msg.String(), "SECRET-KEY") {
		t.Fatalf("ListCloudProviders 异常：%v", listProv.Msg)
	}
}

func TestRPC_AutoscaleProviderRotateTestAndAuth(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	const creds1 = `{"type":"service_account","client_email":"ctl@proj.iam.gserviceaccount.com","private_key":"SECRET-KEY-ONE"}`
	const creds2 = `{"type":"service_account","client_email":"ctl2@proj.iam.gserviceaccount.com","private_key":"SECRET-KEY-TWO"}`
	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-prod", Kind: "gcp", ProjectId: "my-proj", CredentialsJson: []byte(creds1),
	}))
	e.must(err)
	prov := created.Msg.Provider

	e.fakeCloud.SetCredentialsHint("ctl2@proj.iam.gserviceaccount.com (key:22222222)")
	rotated, err := cl.RotateCloudProviderCredentials(ctx, req(&apiv1.RotateCloudProviderCredentialsRequest{
		Name:            "gcp-prod",
		CredentialsJson: []byte(creds2),
	}))
	e.must(err)
	if rotated.Msg.Provider.CredentialsHint != "ctl2@proj.iam.gserviceaccount.com (key:22222222)" {
		t.Fatalf("轮换后提示未更新：%v", rotated.Msg.Provider)
	}
	rawCreds, err := e.autoscale.DecryptProviderCredentials(ctx, prov.Id)
	e.must(err)
	if string(rawCreds) != creds2 {
		t.Fatalf("轮换后加密凭据未更新：%q", string(rawCreds))
	}

	testRes, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Name: "gcp-prod"}))
	e.must(err)
	if !testRes.Msg.Report.Ok || len(testRes.Msg.Report.Verified) == 0 || len(testRes.Msg.Report.Unverified) == 0 ||
		testRes.Msg.Provider.LastCheckedAt == 0 || testRes.Msg.Provider.LastError != "" {
		t.Fatalf("TestCloudProvider 成功报告异常：%v", testRes.Msg)
	}

	e.fakeCloud.Provider().SetFailTestConnection(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "凭据已吊销"})
	failRes, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: prov.Id}))
	e.must(err)
	if failRes.Msg.Report.Ok || !strings.Contains(failRes.Msg.Report.ErrorMessage, "凭据已吊销") ||
		!strings.Contains(failRes.Msg.Provider.LastError, "凭据已吊销") {
		t.Fatalf("TestCloudProvider 失败报告异常：%v", failRes.Msg)
	}
	e.fakeCloud.Provider().SetFailTestConnection(nil)

	toggled, err := cl.SetCloudProviderEnabled(ctx, req(&apiv1.SetCloudProviderEnabledRequest{Name: "gcp-prod", Enabled: false}))
	e.must(err)
	if toggled.Msg.Provider.Enabled {
		t.Fatal("停用云账号失败")
	}

	unauthClient := e.rpcClient("wrong-token")
	_, err = unauthClient.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
	wantCode(t, "未认证调用弹性接口", err, connect.CodeUnauthenticated)
}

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

func TestRPC_AutoscaleActiveProviderGuardDeleteProtectionAndCreatingTerminate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name:            "gcp-guard",
		Kind:            "gcp",
		ProjectId:       "proj-a",
		ClusterTag:      "tag-a",
		CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	prov := created.Msg.Provider

	tplResp, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId:  prov.Id,
		Name:        "tpl-guard",
		Platforms:   []string{"linux/amd64"},
		Executors:   []string{"host", "oci"},
		Cpu:         4,
		MemoryBytes: 8 << 30,
		MachineType: "e2-standard-4",
		Image:       "img",
		Zones:       []string{"us-central1-a"},
	}))
	e.must(err)
	tpl := tplResp.Msg.Template

	// 创建处于 creating 状态的实例。
	inst, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.Id, TemplateID: tpl.Id, Name: "kiln-creating-1", Pool: "default", RequestID: "r-guard", Spot: true, TriggerReason: "missing",
	})
	e.must(err)

	// F-06：活跃实例期间禁止修改 project_id、cluster_tag、auth_mode，但允许调整 max_instances / enabled。
	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:        prov.Id,
		ProjectId: new("proj-b"),
	}))
	wantCode(t, "活跃实例阻止改 project_id", err, connect.CodeFailedPrecondition)

	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:         prov.Id,
		ClusterTag: new("tag-b"),
	}))
	wantCode(t, "活跃实例阻止改 cluster_tag", err, connect.CodeFailedPrecondition)

	_, err = cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:                        prov.Id,
		AuthMode:                  new("wif_oidc"),
		WifAudience:               new("//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/k"),
		ImpersonateServiceAccount: new("sa@proj-a.iam.gserviceaccount.com"),
	}))
	wantCode(t, "活跃实例阻止改 auth_mode", err, connect.CodeFailedPrecondition)

	updSafe, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:           prov.Id,
		MaxInstances: new(int32(3)),
		Enabled:      new(false),
	}))
	e.must(err)
	if updSafe.Msg.Provider.MaxInstances != 3 || updSafe.Msg.Provider.Enabled {
		t.Fatalf("活跃实例期间应允许调整限流/开关，实际 %v", updSafe.Msg.Provider)
	}

	// F-28：允许手动终止 creating 实例，并作废未使用注册令牌。
	termResp, err := cl.TerminateCloudInstance(ctx, req(&apiv1.TerminateCloudInstanceRequest{Id: inst.ID}))
	e.must(err)
	if termResp.Msg.Instance.State != "draining" || termResp.Msg.Instance.TerminationReason != "manual" {
		t.Fatalf("creating 实例手动终止异常：%v", termResp.Msg.Instance)
	}
	if unused := e.count(`SELECT count(*) FROM enrollment_tokens WHERE cloud_instance_id=$1 AND used_at IS NULL`, inst.ID); unused != 0 {
		t.Fatalf("手动终止 creating 实例应作废绑定令牌，剩余 %d", unused)
	}

	// F-26：进入终态但未结算（billed_reported=false）时阻止删除模板与云账号。
	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, inst.ID, "manual", time.Now())
	e.must(err)

	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: tpl.Id}))
	wantCode(t, "未结算记录阻止删模板", err, connect.CodeFailedPrecondition)
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov.Id}))
	wantCode(t, "未结算记录阻止删云账号", err, connect.CodeFailedPrecondition)

	// 活跃实例已终止后允许修改 project_id / cluster_tag。
	updID, err := cl.UpdateCloudProvider(ctx, req(&apiv1.UpdateCloudProviderRequest{
		Id:         prov.Id,
		ProjectId:  new("proj-b"),
		ClusterTag: new("tag-b"),
	}))
	e.must(err)
	if updID.Msg.Provider.ProjectId != "proj-b" || updID.Msg.Provider.ClusterTag != "tag-b" {
		t.Fatalf("无活跃实例后更新身份字段失败：%v", updID.Msg.Provider)
	}

	// 结算后可删模板；但远端仍有本集群托管孤儿 VM 时阻止删云账号。
	_, err = e.autoscale.RecordMonthlyUsage(ctx, autoscale.UsageReportInput{
		InstanceID: inst.ID, Month: time.Now().UTC().Format("2006-01"),
		ProviderKind: "gcp", ProviderName: "gcp-guard", TemplateName: "tpl-guard", RuntimeSeconds: 60,
	})
	e.must(err)
	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: tpl.Id}))
	e.must(err)

	e.fakeCloud.Provider().SeedInstance(cloud.RemoteInstance{
		Name:   "kiln-orphan-remote",
		Zone:   "us-central1-a",
		Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "tag-b"},
	})
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov.Id}))
	wantCode(t, "远端孤儿 VM 阻止删云账号", err, connect.CodeFailedPrecondition)

	// 若云端凭据已吊销导致 ListInstances 返回 ErrAuth，不应锁死删除云账号，且必须在审计日志记录 remote_check_skipped。
	e.fakeCloud.Provider().SetFailList(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "revoked"})
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov.Id}))
	e.must(err)
	e.fakeCloud.Provider().SetFailList(nil)

	delAudits := e.audits("autoscaling.provider.delete")
	if len(delAudits) != 1 || delAudits[0].Detail["remote_check_skipped"] != "list_instances_auth_error" {
		t.Fatalf("跳过远端检查删除云账号必须记录 remote_check_skipped，实际 %+v", delAudits)
	}
}

func TestRPC_DeleteCloudProviderRemoteDiskAndErrorClassification(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	createProv := func(name, tag string) int64 {
		t.Helper()
		resp, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
			Name: name, Kind: "gcp", ProjectId: "proj-f14", ClusterTag: tag,
			CredentialsJson: []byte(`{"type":"service_account"}`),
		}))
		e.must(err)
		return resp.Msg.Provider.Id
	}

	// 1. 远端存在本集群缓存数据盘时拦截删除（CodeFailedPrecondition）。
	prov1 := createProv("gcp-f14-disk", "tag-f14")
	e.fakeCloud.Provider().SeedDisk(cloud.RemoteDisk{
		Name:   "kiln-cache-orphan-1",
		Zone:   "us-central1-a",
		Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "tag-f14", "kiln-disk-role": "cache"},
	})
	_, err := cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov1}))
	wantCode(t, "远端孤儿缓存盘阻止删云账号", err, connect.CodeFailedPrecondition)

	// 2. ListInstances 遇 ErrTransient 时 fail-closed（CodeUnavailable），账号保留。
	e.fakeCloud.Provider().SetFailList(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "503 unavailable"})
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov1}))
	wantCode(t, "ListInstances 瞬态错误 fail-closed", err, connect.CodeUnavailable)
	e.fakeCloud.Provider().SetFailList(nil)

	// 3. ListDisks 遇 ErrTransient 时 fail-closed（CodeUnavailable），账号保留。
	e.fakeCloud.Provider().SetFailListDisks(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "timeout"})
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov1}))
	wantCode(t, "ListDisks 瞬态错误 fail-closed", err, connect.CodeUnavailable)

	// 4. ListDisks 遇 ErrAuth（旧自定义 IAM 无 compute.disks.list）保留放行并强制写入审计 remote_check_skipped。
	e.fakeCloud.Provider().SetFailListDisks(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "missing compute.disks.list"})
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov1}))
	e.must(err)
	e.fakeCloud.Provider().SetFailListDisks(nil)

	audits := e.audits("autoscaling.provider.delete")
	if len(audits) != 1 || audits[0].Detail["remote_check_skipped"] != "list_disks_auth_error" {
		t.Fatalf("ListDisks ErrAuth 放行后必须记录 remote_check_skipped=list_disks_auth_error，实际 %+v", audits)
	}
}

func TestService_AutoscaleWritesAuditSameTxAndRollback(t *testing.T) {
	t.Parallel()
	t.Run("正常写操作落库并同事务写入审计", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		ctx := e.ctx

		if _, err := e.svc.SetAutoscaleGlobalEnabled(ctx, true, testActor); err != nil {
			t.Fatal(err)
		}
		e.wantAudit("autoscaling.global", testActor, map[string]any{"enabled": true})

		created, err := e.svc.CreateCloudProvider(ctx, CreateCloudProviderParams{
			Name: "gcp-audit-ok", Kind: "gcp", ProjectID: "proj-a",
			Credentials: []byte(`{"type":"service_account"}`),
		}, testActor)
		e.must(err)
		e.wantAudit("autoscaling.provider.create", testActor, map[string]any{"name": "gcp-audit-ok"})

		if _, err := e.svc.SetCloudProviderEnabled(ctx, created.Provider.ID, "", false, testActor); err != nil {
			t.Fatal(err)
		}
		e.wantAudit("autoscaling.provider.toggle", testActor, map[string]any{"name": "gcp-audit-ok", "enabled": false})

		if _, err := e.svc.DeleteCloudProvider(ctx, created.Provider.ID, "", testActor); err != nil {
			t.Fatal(err)
		}
		e.wantAudit("autoscaling.provider.delete", testActor, map[string]any{"name": "gcp-audit-ok"})
	})

	t.Run("审计写入失败时同步回滚业务写操作", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		ctx := e.ctx

		// 准备账号、模板、实例与空闲盘供后续回滚验证。
		provRes, err := e.svc.CreateCloudProvider(ctx, CreateCloudProviderParams{
			Name: "gcp-tx-rb", Kind: "gcp", ProjectID: "proj-rb",
			Credentials: []byte(`{"type":"service_account"}`),
		}, testActor)
		e.must(err)
		tplRes, err := e.svc.CreateCloudTemplate(ctx, CreateCloudTemplateParams{
			ProviderID: provRes.Provider.ID, Name: "tpl-tx-rb",
			Platforms: []string{"linux/amd64"}, Executors: []string{"host"},
			CPU: 4, MemoryBytes: 8 << 30, MachineType: "e2-standard-4", Image: "img",
			Zones: []string{"us-central1-a"}, CacheDiskEnabled: true,
		}, testActor)
		e.must(err)
		inst, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
			ProviderID: provRes.Provider.ID, TemplateID: tplRes.ID, Name: "inst-tx-rb", Pool: "default", Spot: true,
		})
		e.must(err)
		e.exec(`INSERT INTO cloud_cache_disks (
			provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
		) VALUES ($1,$2,'disk-tx-rb','us-central1-a','ref-rb',60,'pd-balanced','idle')`, provRes.Provider.ID, tplRes.ID)

		// 注入审计表写入失败触发器，验证多类写操作全部回滚。
		e.failOn("audit_log", "INSERT", "NEW.action LIKE 'autoscaling.%' OR NEW.action = 'cloud.cache_disk.delete'")

		if _, err := e.svc.SetAutoscaleGlobalEnabled(ctx, true, testActor); err == nil {
			t.Fatal("审计失败时 SetAutoscaleGlobalEnabled 应失败")
		}
		if on, err := e.autoscale.GlobalEnabled(ctx); err != nil || on {
			t.Fatalf("审计失败后全局开关应回滚为 false：on=%v err=%v", on, err)
		}

		if _, err := e.svc.CreateCloudProvider(ctx, CreateCloudProviderParams{
			Name: "gcp-should-rollback", Kind: "gcp", ProjectID: "proj-x",
			Credentials: []byte(`{"type":"service_account"}`),
		}, testActor); err == nil {
			t.Fatal("审计失败时 CreateCloudProvider 应失败")
		}
		if n := e.count(`SELECT count(*) FROM cloud_providers WHERE name='gcp-should-rollback'`); n != 0 {
			t.Fatalf("审计失败后不应残留云账号记录，实际 %d", n)
		}

		if _, err := e.svc.SetCloudProviderEnabled(ctx, provRes.Provider.ID, "", false, testActor); err == nil {
			t.Fatal("审计失败时 SetCloudProviderEnabled 应失败")
		}
		if got, err := e.autoscale.GetProvider(ctx, provRes.Provider.ID); err != nil || !got.Enabled {
			t.Fatalf("审计失败后云账号 enabled 应回滚为 true：%+v err=%v", got, err)
		}

		if _, err := e.svc.TerminateCloudInstance(ctx, inst.ID, "", testActor); err == nil {
			t.Fatal("审计失败时 TerminateCloudInstance 应失败")
		}
		if got, err := e.autoscale.GetInstance(ctx, inst.ID); err != nil || got.State != autoscale.InstanceCreating {
			t.Fatalf("审计失败后实例状态应回滚为 creating：%+v err=%v", got, err)
		}

		if _, err := e.svc.DeleteCloudCacheDisk(ctx, "disk-tx-rb", testActor); err == nil {
			t.Fatal("审计失败时 DeleteCloudCacheDisk 应失败")
		}
		if got, err := e.autoscale.GetCacheDiskByName(ctx, "disk-tx-rb"); err != nil || got.State != autoscale.CacheDiskIdle {
			t.Fatalf("审计失败后缓存盘状态应回滚为 idle：%+v err=%v", got, err)
		}
	})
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
	if delResp.Msg.Disk.State != string(autoscale.CacheDiskDeleting) || delResp.Msg.Disk.LastError != manualCacheDiskDeleteReason {
		t.Fatalf("DeleteCloudCacheDisk 返回异常：%v", delResp.Msg.Disk)
	}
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

func TestRPC_AutoscaleTestProviderCacheDiskDiagnostic(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	created, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-diag", Kind: "gcp", ProjectId: "proj-diag", CredentialsJson: []byte(`{"type":"service_account"}`),
	}))
	e.must(err)
	provID := created.Msg.Provider.Id

	tplResp, err := cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId:  provID,
		Name:        "tpl-diag",
		Platforms:   []string{"linux/amd64"},
		Executors:   []string{"host"},
		Cpu:         4,
		MemoryBytes: 8 << 30,
		MachineType: "e2-standard-4",
		Image:       "img",
		Zones:       []string{"us-central1-a"},
	}))
	e.must(err)

	// 无模板开启缓存盘时，compute.disks.list 无权保持 unverified 且不误报红
	e.fakeCloud.Provider().SetFailListDisks(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "403 forbidden"})
	noCacheRes, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: provID}))
	e.must(err)
	if !noCacheRes.Msg.Report.Ok || noCacheRes.Msg.Provider.LastError != "" {
		t.Fatalf("未启用缓存盘模板时不应误报红：%v", noCacheRes.Msg)
	}
	var foundUnverified bool
	for _, c := range noCacheRes.Msg.Report.Checks {
		if c.Name == "compute.disks.list" && c.Status == string(cloud.CheckStatusUnverified) {
			foundUnverified = true
		}
	}
	if !foundUnverified {
		t.Fatalf("未启用缓存盘时 compute.disks.list 应保持 unverified：%v", noCacheRes.Msg.Report.Checks)
	}

	// 开启缓存盘模板后，compute.disks.list 必须升级为 failed 并给出最小权限补充提示
	_, err = cl.UpdateCloudTemplate(ctx, req(&apiv1.UpdateCloudTemplateRequest{
		Id:               tplResp.Msg.Template.Id,
		CacheDiskEnabled: new(true),
	}))
	e.must(err)

	withCacheRes, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: provID}))
	e.must(err)
	if withCacheRes.Msg.Report.Ok || !strings.Contains(withCacheRes.Msg.Report.ErrorMessage, "compute.disks.list") ||
		!strings.Contains(withCacheRes.Msg.Report.ErrorMessage, "gcloud iam roles update") ||
		!strings.Contains(withCacheRes.Msg.Report.ErrorMessage, "proj-diag") {
		t.Fatalf("启用缓存盘模板后应报红并给出补权限提示：%v", withCacheRes.Msg.Report)
	}
	if slices.Contains(withCacheRes.Msg.Report.Unverified, "compute.disks.list") {
		t.Fatalf("升级为 failed 后不应留在 unverified：%v", withCacheRes.Msg.Report.Unverified)
	}
	var foundFailed bool
	for _, c := range withCacheRes.Msg.Report.Checks {
		if c.Name == "compute.disks.list" && c.Status == string(cloud.CheckStatusFailed) && strings.Contains(c.Message, "compute.disks.list") {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatalf("compute.disks.list 检查项应为 failed：%v", withCacheRes.Msg.Report.Checks)
	}

	// 补齐权限后恢复通过
	e.fakeCloud.Provider().SetFailListDisks(nil)
	okRes, err := cl.TestCloudProvider(ctx, req(&apiv1.TestCloudProviderRequest{Id: provID}))
	e.must(err)
	if !okRes.Msg.Report.Ok || okRes.Msg.Provider.LastError != "" {
		t.Fatalf("补齐权限后应通过：%v", okRes.Msg)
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

func TestRPC_AutoscalePolicyAndReplay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	// 未启用 autoscale 存储时也安全返回默认 balanced
	noAutoscaleSvc := New(Config{}, Deps{DB: e.db})
	stNil, err := noAutoscaleSvc.AutoscaleStatus(ctx)
	e.must(err)
	if stNil.Policy != string(autoscale.ScalePolicyBalanced) {
		t.Fatalf("autoscale=nil 时 AutoscaleStatus.Policy = %q，期望 balanced", stNil.Policy)
	}
	ovNil, err := noAutoscaleSvc.AutoscaleOverview(ctx)
	e.must(err)
	if ovNil.Policy != string(autoscale.ScalePolicyBalanced) {
		t.Fatalf("autoscale=nil 时 AutoscaleOverview.Policy = %q，期望 balanced", ovNil.Policy)
	}

	// 初始状态默认 balanced
	st, err := cl.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
	e.must(err)
	if st.Msg.Policy != "balanced" {
		t.Fatalf("初始策略 = %q，期望 balanced", st.Msg.Policy)
	}

	// 非法策略拒绝
	_, err = cl.SetAutoscalePolicy(ctx, req(&apiv1.SetAutoscalePolicyRequest{Policy: "turbo"}))
	wantCode(t, "非法策略", err, connect.CodeInvalidArgument)

	// 合法策略切换：落库 + 审计 + 唤醒 hub + 返回最新状态
	ch := e.hub.JobsChanged()
	setResp, err := cl.SetAutoscalePolicy(ctx, req(&apiv1.SetAutoscalePolicyRequest{Policy: "FRUGAL"}))
	e.must(err)
	if setResp.Msg.Status == nil || setResp.Msg.Status.Policy != "frugal" {
		t.Fatalf("SetAutoscalePolicy 响应异常：%v", setResp.Msg)
	}
	select {
	case <-ch:
	default:
		t.Fatal("SetAutoscalePolicy 未唤醒 hub")
	}
	storedPolicy, err := e.autoscale.ScalePolicy(ctx)
	e.must(err)
	if storedPolicy != autoscale.ScalePolicyFrugal {
		t.Fatalf("持久化策略 = %q，期望 frugal", storedPolicy)
	}
	var auditCount int
	if err := e.db.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action='autoscale.policy.set' AND detail->>'policy'='frugal'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("autoscale.policy.set 审计条数 = %d，期望 1", auditCount)
	}
	st2, err := cl.GetAutoscaleStatus(ctx, req(&apiv1.GetAutoscaleStatusRequest{}))
	e.must(err)
	if st2.Msg.Policy != "frugal" {
		t.Fatalf("切换后 GetAutoscaleStatus.Policy = %q，期望 frugal", st2.Msg.Policy)
	}
	ov, err := e.svc.AutoscaleOverview(ctx)
	e.must(err)
	if ov.Policy != "frugal" {
		t.Fatalf("切换后 AutoscaleOverview.Policy = %q，期望 frugal", ov.Policy)
	}

	// ReplayAutoscale 参数校验
	_, err = cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{Days: -1}))
	wantCode(t, "负回放天数", err, connect.CodeInvalidArgument)
	_, err = cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{Days: 91}))
	wantCode(t, "超限回放天数", err, connect.CodeInvalidArgument)
	_, err = cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{Policies: []string{"invalid"}}))
	wantCode(t, "非法回放策略", err, connect.CodeInvalidArgument)
	_, err = cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{FastIdleSeconds: []int32{-5}}))
	wantCode(t, "负空闲回收秒数", err, connect.CodeInvalidArgument)
	tooManyIdles := make([]int32, 0, 13)
	for i := range int32(13) {
		tooManyIdles = append(tooManyIdles, i*10)
	}
	_, err = cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{
		Policies:        []string{"frugal", "balanced", "fast"},
		FastIdleSeconds: tooManyIdles,
	}))
	wantCode(t, "笛卡尔积超限", err, connect.CodeInvalidArgument)

	// 写入云账号、模板与历史已完成常规 job 后验证回放
	const creds = `{"type":"service_account","client_email":"replay@proj.iam.gserviceaccount.com","private_key":"k"}`
	e.fakeCloud.SetCredentialsHint("replay@proj.iam.gserviceaccount.com (key:r1)")
	provResp, err := cl.CreateCloudProvider(ctx, req(&apiv1.CreateCloudProviderRequest{
		Name: "gcp-replay", Kind: "gcp", Enabled: new(true), MaxInstances: new(int32(4)),
		ProjectId: "replay-proj", CredentialsJson: []byte(creds),
	}))
	e.must(err)
	_, err = cl.CreateCloudTemplate(ctx, req(&apiv1.CreateCloudTemplateRequest{
		ProviderId: provResp.Msg.Provider.Id, Name: "linux-replay-4c",
		Platforms: []string{"linux/amd64"}, Executors: []string{"host"},
		Cpu: 4, MemoryBytes: 8 << 30, HourlyCostUsd: 0.12,
		ScaleMode: "auto", MaxInstances: new(int32(4)),
		MachineType: "e2-standard-4", Image: "projects/p/global/images/linux", Zones: []string{"us-central1-a"},
	}))
	e.must(err)

	var repoID, runID, jobID, runnerID int64
	if err := e.db.QueryRow(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, default_branch, active)
		VALUES (901, 1, 1, 'acme', 'replay', 'https://example.invalid/acme/replay.git', 'main', true) RETURNING id`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state) VALUES ('replay-hist-runner', '\x01', 'active') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := e.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, state, source, dedupe_key, created_at)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'abc123', 'succeeded', 'webhook', 'admin-replay-r1', $2) RETURNING id`,
		repoID, now.Add(-2*time.Hour)).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(ctx, `INSERT INTO jobs
		(run_id, rerun, job_key, job_name, display_name, kind, platform, executor_kind, spec, state, created_at, queued_at)
		VALUES ($1, 0, 'build', 'build', 'build', 'normal', 'linux/amd64', 'host',
		        '{"cpu":2,"memory_bytes":2147483648,"steps":[{"run":"go test"}]}'::jsonb, 'succeeded', $2, $2)
		RETURNING id`, runID, now.Add(-2*time.Hour)).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
		VALUES ($1, 1, $2, 'admin-replay-a1', 'succeeded', $3, $4)`, jobID, runnerID, now.Add(-2*time.Hour), now.Add(-2*time.Hour+2*time.Minute))

	// 默认参数：14 天窗口、3 策略 x 3 空闲档 = 9 场景
	defRep, err := cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{}))
	e.must(err)
	assertReplayDefaultResults(t, defRep.Msg)

	// 去重与自定义参数
	customRep, err := cl.ReplayAutoscale(ctx, req(&apiv1.ReplayAutoscaleRequest{
		Days:            7,
		Policies:        []string{"frugal", "FRUGAL", "fast"},
		FastIdleSeconds: []int32{60, 60, 0},
	}))
	e.must(err)
	if len(customRep.Msg.Results) != 4 {
		t.Fatalf("去重后应为 2x2=4 场景，实际 %d", len(customRep.Msg.Results))
	}
	if customRep.Msg.Results[0].Policy != "frugal" || customRep.Msg.Results[0].FastIdleSeconds != 60 ||
		customRep.Msg.Results[3].Policy != "fast" || customRep.Msg.Results[3].FastIdleSeconds != 0 {
		t.Fatalf("自定义场景排序或去重异常：%v", customRep.Msg.Results)
	}
}

func assertReplayDefaultResults(t *testing.T, msg *apiv1.ReplayAutoscaleResponse) {
	t.Helper()
	if msg.JobsCount != 1 || msg.RunsCount != 1 || len(msg.Results) != 9 {
		t.Fatalf("默认回放结果异常：jobs=%d runs=%d results=%d", msg.JobsCount, msg.RunsCount, len(msg.Results))
	}
	windowDays := (msg.WindowEnd - msg.WindowStart) / 86400
	if windowDays != DefaultReplayDays {
		t.Fatalf("默认回放窗口天数 = %d，期望 %d", windowDays, DefaultReplayDays)
	}
	for _, r := range msg.Results {
		if r.JobsTotal != 1 || r.Launches < 1 || r.EstimatedCostUsd <= 0 || r.UncoveredJobs != 0 || r.BatchCompletionP50Sec <= 0 || r.DecisionSummary == "" {
			t.Fatalf("回放场景指标异常：%v", r)
		}
	}
}
