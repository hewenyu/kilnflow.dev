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

	// 进入终态但尚未异步结算（billed_reported=false）时，不阻塞修改身份字段或删模板；删模板事务内先结算再删除。
	_, err = e.autoscale.FinalizeTerminatedInstance(ctx, inst.ID, "manual", time.Now())
	e.must(err)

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

	// 未结算终态实例直接放行删模板并自动入账月度用量；但远端仍有本集群托管孤儿 VM 时阻止删云账号。
	_, err = cl.DeleteCloudTemplate(ctx, req(&apiv1.DeleteCloudTemplateRequest{Id: tpl.Id}))
	e.must(err)
	if n := e.count(`SELECT coalesce(sum(launches), 0) FROM cloud_usage_monthly WHERE provider_name='gcp-guard' AND template_name='tpl-guard'`); n != 1 {
		t.Fatalf("删模板事务应先结算未入账终态实例，期望 launches=1，实际 %d", n)
	}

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

func TestUpdateCloudProviderPreservesMaxIdleCacheDisks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := e.ctx

	budget := 4
	prov, err := e.autoscale.CreateProvider(ctx, autoscale.ProviderInput{
		Name: "gcp-keep-budget", Kind: "gcp", Enabled: true, MaxInstances: 3,
		MaxIdleCacheDisks: &budget,
		Config:            []byte(`{"project_id":"proj-keep"}`),
		Credentials:       []byte(`{"type":"service_account"}`),
		CredentialsHint:   "sa@keep",
	})
	e.must(err)

	newMax := 6
	_, err = e.svc.UpdateCloudProvider(ctx, prov.ID, "", UpdateCloudProviderParams{
		MaxInstances: &newMax,
	}, testActor)
	e.must(err)

	got, err := e.autoscale.GetProvider(ctx, prov.ID)
	e.must(err)
	if got.MaxInstances != 6 || got.MaxIdleCacheDisks == nil || *got.MaxIdleCacheDisks != 4 {
		t.Fatalf("UpdateCloudProvider 不得擦除已设置的 max_idle_cache_disks：%+v", got)
	}
}
