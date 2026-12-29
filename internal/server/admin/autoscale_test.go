package admin

import (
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

	// 若云端凭据已吊销导致 ListInstances 报错，不应锁死删除云账号。
	e.fakeCloud.Provider().SetFailList(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "revoked"})
	_, err = cl.DeleteCloudProvider(ctx, req(&apiv1.DeleteCloudProviderRequest{Id: prov.Id}))
	e.must(err)
	e.fakeCloud.Provider().SetFailList(nil)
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
