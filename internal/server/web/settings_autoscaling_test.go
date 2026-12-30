package web

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

func testAutoscalingPage(now time.Time) *autoscalingPage {
	checked := now.Add(-5 * time.Minute)
	booted := now.Add(-2 * time.Minute)
	return &autoscalingPage{
		Section:        sectionAutoscaling,
		Configured:     true,
		GlobalEnabled:  true,
		SupportedKinds: []string{"gcp"},
		Providers: []cloudProviderView{
			{
				ID: 1, Name: "gcp-main", Kind: "gcp", Enabled: true, MaxInstances: 6,
				ProjectID: "my-proj", Network: "global/networks/default", ClusterTag: "kiln",
				CredentialsHint: "kiln@my-proj.iam.gserviceaccount.com (key:abc12345)", HasCredentials: true,
				LastCheckedAt: &checked,
			},
		},
		Templates: []cloudTemplateView{
			{
				ID: 10, ProviderID: 1, ProviderName: "gcp-main", ProviderKind: "gcp",
				Name: "linux-spot-4c", Pool: "default", ScaleMode: "auto",
				Platforms: []string{"linux/amd64"}, Executors: []string{"host", "oci"},
				CPU: 4, MemoryGiB: 8, MaxJobs: 2, Spot: true, HourlyCostUSD: 0.04, Priority: 100, MaxInstances: 3,
				QueueGraceSeconds: 60, IdleTimeoutSeconds: 600, FirstIdleTimeoutSeconds: 300, MaxLifetimeSeconds: 21600,
				MachineType: "e2-standard-4", Image: "projects/demo/global/images/family/linux",
				DiskSizeGB: 50, DiskType: "pd-balanced",
				CacheDiskEnabled: true, CacheDiskSizeGB: 60, CacheDiskType: "hyperdisk-balanced",
				Zones:      []string{"us-central1-a", "us-central1-b"},
				ExternalIP: true,
			},
		},
		Instances: []cloudInstanceView{
			{
				ID: 100, Name: "kiln-spot-1", ProviderName: "gcp-main", ProviderKind: "gcp",
				TemplateName: "linux-spot-4c", Zone: "us-central1-a", CacheDiskName: "kiln-cache-t10-a1",
				State: "online", Spot: true,
				TriggerReason: "missing", JobsExecuted: 2, CreatedAt: now.Add(-10 * time.Minute), BootedAt: &booted,
			},
		},
		CacheDisks: []cloudCacheDiskView{
			{
				ID: 500, Name: "kiln-cache-t10-a1", ProviderName: "gcp-main", ProviderKind: "gcp",
				TemplateName: "linux-spot-4c", Zone: "us-central1-a", SizeGB: 60, DiskType: "hyperdisk-balanced",
				State: "attached", AttachedInstanceName: "kiln-spot-1", BootFailures: 0,
				LastUsedAt: now.Add(-2 * time.Minute), CreatedAt: now.Add(-24 * time.Hour),
			},
		},
		MonthlyUsage: []cloudUsageView{
			{
				Month: now.UTC().Format("2006-01"), ProviderKind: "gcp", ProviderName: "gcp-main",
				TemplateName: "linux-spot-4c", Spot: true, Launches: 5, Failures: 1, Preemptions: 1,
				JobsExecuted: 12, RuntimeSeconds: 3600, EstimatedCostUSD: 0.04,
			},
		},
		CurrentMonth: cloudMonthSummary{
			Month: now.UTC().Format("2006-01"), ActiveInstances: 1, BootingInstances: 0,
			Launches: 5, Preemptions: 1, RuntimeSeconds: 3600, EstimatedCostUSD: 0.04,
		},
		Form: newForm(),
	}
}

func assertHubWoken(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Errorf("%s：未唤醒 hub.All()", what)
	}
}

func TestAutoscalingAuthAndCSRF(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	wantStatus(t, "成员打开弹性伸缩设置页", e.get(e.bob, autoscalingURL), http.StatusForbidden)

	endpoints := []struct {
		path string
		form url.Values
	}{
		{autoscalingURL + "/global", url.Values{"enabled": {"true"}}},
		{autoscalingURL + "/policy", url.Values{"policy": {"frugal"}}},
		{autoscalingURL + "/providers", url.Values{"name": {"p1"}}},
		{autoscalingURL + "/providers/1/toggle", url.Values{"enabled": {"false"}}},
		{autoscalingURL + "/providers/1/test", nil},
		{autoscalingURL + "/providers/1/delete", nil},
		{autoscalingURL + "/templates", url.Values{"name": {"t1"}}},
		{autoscalingURL + "/templates/1/mode", url.Values{"scale_mode": {"off"}}},
		{autoscalingURL + "/templates/1/delete", nil},
		{autoscalingURL + "/instances/1/terminate", nil},
		{autoscalingURL + "/disks/delete", url.Values{"name": {"disk-1"}}},
	}
	for _, ep := range endpoints {
		wantStatus(t, "成员 POST "+ep.path, e.post(e.bob, ep.path, ep.form), http.StatusForbidden)
		bad := url.Values{"csrf": {"wrong-csrf"}}
		for k, vs := range ep.form {
			bad[k] = slices.Clone(vs)
		}
		wantStatus(t, "错误 CSRF POST "+ep.path, e.post(e.alice, ep.path, bad), http.StatusForbidden)
	}
}

func TestAutoscalingGlobalSwitch(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	w := e.get(e.alice, autoscalingURL)
	wantStatus(t, "初始打开页面", w, http.StatusOK)
	pg := parsePage(t, w.Body.String())
	if pg.Page != "settings_autoscaling" || pg.Nav != "settings" || pg.Title.id != msgSetTitleAutoscaling {
		t.Fatalf("页面外壳不对：%+v", pg)
	}
	p := pageData[autoscalingPage](t, w.Body.String())
	expect(t, "初始状态", p, p.Section == sectionAutoscaling, p.Configured, !p.GlobalEnabled,
		slices.Equal(p.SupportedKinds, []string{"gcp"}), len(p.Providers) == 0, len(p.Templates) == 0, len(p.Instances) == 0)

	ch := e.hub.JobsChanged()
	flash := wantRedirect(t, "开启全局开关", e.post(e.alice, autoscalingURL+"/global", url.Values{"enabled": {"true"}}), autoscalingURL)
	assertHubWoken(t, "开启全局开关", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingGlobalEnabled {
		t.Errorf("开启提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if !p.GlobalEnabled {
		t.Fatal("全局开关应已开启")
	}

	flash = wantRedirect(t, "关闭全局开关", e.post(e.alice, autoscalingURL+"/global", url.Values{"enabled": {"false"}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingGlobalDisabled {
		t.Errorf("关闭提示 = %+v", got)
	}
	if enabled, err := e.autoscale.GlobalEnabled(e.ctx); err != nil || enabled {
		t.Errorf("关闭后全局开关 = %v %v", enabled, err)
	}

	flash = wantRedirect(t, "非法开关值", e.post(e.alice, autoscalingURL+"/global", url.Values{"enabled": {"maybe"}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingErrInvalidBool {
		t.Errorf("非法值提示 = %+v", got)
	}
	if audits := e.audits("autoscaling.global"); len(audits) != 2 || audits[0].Actor != "alice" {
		t.Errorf("全局开关审计 = %+v", audits)
	}
}

func TestAutoscalingPolicySwitch(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.Policy != "balanced" {
		t.Fatalf("初始页面策略 = %q，期望 balanced", p.Policy)
	}

	ch := e.hub.JobsChanged()
	flash := wantRedirect(t, "切换策略为 frugal", e.post(e.alice, autoscalingURL+"/policy", url.Values{"policy": {"frugal"}}), autoscalingURL)
	assertHubWoken(t, "切换策略", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingPolicyUpdated || got.params[argPolicy] != "frugal" {
		t.Errorf("切换策略提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.Policy != "frugal" {
		t.Fatalf("切换后页面策略 = %q，期望 frugal", p.Policy)
	}

	flash = wantRedirect(t, "非法策略", e.post(e.alice, autoscalingURL+"/policy", url.Values{"policy": {"invalid"}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingActionFailed {
		t.Errorf("非法策略提示 = %+v", got)
	}
	if stored, err := e.autoscale.ScalePolicy(e.ctx); err != nil || stored != autoscale.ScalePolicyFrugal {
		t.Errorf("非法策略不应覆盖已保存值：%v %v", stored, err)
	}
	if audits := e.audits("autoscale.policy.set"); len(audits) != 1 || audits[0].Actor != "alice" {
		t.Errorf("策略切换审计 = %+v", audits)
	}
}

func TestAutoscalingProviderCRUD(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	const secretCreds = `{"type":"service_account","client_email":"sa@proj.iam.gserviceaccount.com","private_key":"TOP-SECRET-KEY-1"}`
	const rotatedCreds = `{"type":"service_account","client_email":"sa2@proj.iam.gserviceaccount.com","private_key":"TOP-SECRET-KEY-2"}`

	e.d.cfg.MasterKeyConfigured = false
	w := e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"name": {"gcp-prod"}, "kind": {"gcp"}, "project_id": {"my-proj"}, "credentials_json": {secretCreds},
	})
	wantStatus(t, "未配置主密钥", w, http.StatusUnprocessableEntity)
	if strings.Contains(w.Body.String(), "TOP-SECRET-KEY-1") {
		t.Fatal("422 响应不应回显云账号凭据")
	}
	p := pageData[autoscalingPage](t, w.Body.String())
	if p.Configured || p.Form == nil || p.Form.Errors[formGeneral].IsZero() {
		t.Errorf("未配置主密钥应给出表单错误：%+v", p.Form)
	}
	e.d.cfg.MasterKeyConfigured = true

	w = e.post(e.alice, autoscalingURL+"/providers", url.Values{"kind": {"gcp"}})
	wantStatus(t, "缺少必填项", w, http.StatusUnprocessableEntity)
	p = pageData[autoscalingPage](t, w.Body.String())
	if p.Form.Values["form_kind"] != "provider" || p.Form.Errors["name"].IsZero() || p.Form.Errors["credentials_json"].IsZero() {
		t.Errorf("应标出 form_kind=provider 及 name 和 credentials_json 错误：%+v", p.Form)
	}

	e.fakeCloud.SetCredentialsHint("sa@proj.iam.gserviceaccount.com (key:first001)")
	ch := e.hub.JobsChanged()
	flash := wantRedirect(t, "创建云账号", e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"name": {"gcp-prod"}, "kind": {"gcp"}, "enabled": {"true"}, "max_instances": {"8"},
		"project_id": {"my-proj"}, "network": {"global/networks/ci"}, "subnetwork": {"regions/us-central1/subnetworks/ci"},
		"cluster_tag": {"prod-ci"}, "credentials_json": {secretCreds},
	}), autoscalingURL)
	assertHubWoken(t, "创建云账号", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderCreated || got.params[argName] != "gcp-prod" {
		t.Errorf("创建提示 = %+v", got)
	}

	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if len(p.Providers) != 1 {
		t.Fatalf("云账号数 = %d", len(p.Providers))
	}
	prov := p.Providers[0]
	expect(t, "创建后的云账号", prov, prov.Name == "gcp-prod", prov.Kind == "gcp", prov.Enabled, prov.MaxInstances == 8,
		prov.ProjectID == "my-proj", prov.Network == "global/networks/ci", prov.Subnetwork == "regions/us-central1/subnetworks/ci",
		prov.ClusterTag == "prod-ci", prov.HasCredentials, prov.CredentialsHint == "sa@proj.iam.gserviceaccount.com (key:first001)")

	w = e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"name": {"gcp-prod"}, "kind": {"gcp"}, "project_id": {"my-proj"}, "credentials_json": {secretCreds},
	})
	wantStatus(t, "重复云账号名", w, http.StatusUnprocessableEntity)
	if pf := pageData[autoscalingPage](t, w.Body.String()).Form; pf == nil || pf.Errors["name"].id != msgAutoscalingErrProviderDup {
		t.Errorf("重复名称应在 name 字段报错 msgAutoscalingErrProviderDup：%+v", pf)
	}

	provID := strconv.FormatInt(prov.ID, 10)
	flash = wantRedirect(t, "更新云账号（保留凭据）", e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"id": {provID}, "name": {"gcp-prod"}, "kind": {"gcp"}, "enabled": {"false", "true"}, "max_instances": {"10"},
		"project_id": {"my-proj-2"}, "cluster_tag": {"prod-ci-2"},
	}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderUpdated {
		t.Errorf("更新提示 = %+v", got)
	}
	rawCreds, err := e.autoscale.DecryptProviderCredentials(e.ctx, prov.ID)
	if err != nil || string(rawCreds) != secretCreds {
		t.Fatalf("未传凭据时应保留原凭据：%q %v", string(rawCreds), err)
	}

	e.fakeCloud.SetCredentialsHint("sa2@proj.iam.gserviceaccount.com (key:rot00002)")
	flash = wantRedirect(t, "轮换云账号凭据", e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"id": {provID}, "name": {"gcp-prod"}, "kind": {"gcp"}, "enabled": {"true"}, "max_instances": {"10"},
		"project_id": {"my-proj-2"}, "cluster_tag": {"prod-ci-2"}, "credentials_json": {rotatedCreds},
	}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderUpdated {
		t.Errorf("轮换提示 = %+v", got)
	}
	rawCreds, err = e.autoscale.DecryptProviderCredentials(e.ctx, prov.ID)
	if err != nil || string(rawCreds) != rotatedCreds {
		t.Fatalf("轮换后应为新凭据：%q %v", string(rawCreds), err)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.Providers[0].CredentialsHint != "sa2@proj.iam.gserviceaccount.com (key:rot00002)" {
		t.Errorf("凭据提示未更新：%q", p.Providers[0].CredentialsHint)
	}
	for _, action := range []string{"autoscaling.provider.create", "autoscaling.provider.update"} {
		if a := e.audits(action); len(a) == 0 {
			t.Errorf("缺少审计记录 %s", action)
		}
	}
}

func TestAutoscalingProviderToggleTestDelete(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	prov, err := e.autoscale.CreateProvider(e.ctx, autoscale.ProviderInput{
		Name: "gcp-prod", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: []byte(`{"project_id":"my-proj","cluster_tag":"kiln"}`), Credentials: []byte(`{}`), CredentialsHint: "hint",
	})
	e.must(err)
	provID := strconv.FormatInt(prov.ID, 10)

	ch := e.hub.JobsChanged()
	flash := wantRedirect(t, "停用云账号", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/toggle", url.Values{"enabled": {"false"}}), autoscalingURL)
	assertHubWoken(t, "停用云账号", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderDisabled {
		t.Errorf("停用提示 = %+v", got)
	}
	flash = wantRedirect(t, "启用云账号", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/toggle", url.Values{"enabled": {"true"}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderEnabled {
		t.Errorf("启用提示 = %+v", got)
	}

	flash = wantRedirect(t, "连通性检查通过", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/test", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderTested {
		t.Errorf("测试通过提示 = %+v", got)
	}
	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.Providers[0].LastCheckedAt == nil || p.Providers[0].LastError != "" {
		t.Errorf("测试通过后健康状态不对：%+v", p.Providers[0])
	}

	e.fakeCloud.Provider().SetFailTestConnection(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "凭据已被吊销"})
	flash = wantRedirect(t, "连通性检查失败", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/test", nil), autoscalingURL)
	got := parseFlash(flash)
	reason, _ := got.params[argReason].(string)
	if got.id != msgAutoscalingProviderTestFailed || !strings.Contains(reason, "凭据已被吊销") {
		t.Errorf("测试失败提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if !strings.Contains(p.Providers[0].LastError, "凭据已被吊销") {
		t.Errorf("失败后应保存 LastError：%q", p.Providers[0].LastError)
	}

	ch = e.hub.JobsChanged()
	flash = wantRedirect(t, "删除云账号", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/delete", nil), autoscalingURL)
	assertHubWoken(t, "删除云账号", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderDeleted {
		t.Errorf("删除提示 = %+v", got)
	}
	if e.count(`SELECT count(*) FROM cloud_providers`) != 0 {
		t.Fatal("云账号应已删除")
	}

	for _, action := range []string{"autoscaling.provider.toggle", "autoscaling.provider.test", "autoscaling.provider.delete"} {
		if a := e.audits(action); len(a) == 0 {
			t.Errorf("缺少审计记录 %s", action)
		}
	}
}

func TestAutoscalingTemplatesInstancesAndUsage(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	prov, err := e.autoscale.CreateProvider(e.ctx, autoscale.ProviderInput{
		Name: "gcp-a", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: []byte(`{"project_id":"demo-proj","cluster_tag":"kiln"}`), Credentials: []byte(`{}`), CredentialsHint: "hint",
	})
	e.must(err)
	provID := strconv.FormatInt(prov.ID, 10)

	// 校验失败 -> 422（含数值与非负校验均应返回消息 ID 而非硬编码中文）
	w := e.post(e.alice, autoscalingURL+"/templates", url.Values{
		"provider_id": {provID}, "name": {"bad-tpl"}, "cpu": {"0"}, "memory_gib": {"-1"}, "scale_mode": {"bogus"},
		"max_jobs": {"0"}, "hourly_cost_usd": {"-0.5"},
	})
	wantStatus(t, "无效模板参数", w, http.StatusUnprocessableEntity)
	pf := pageData[autoscalingPage](t, w.Body.String()).Form
	if pf.Values["form_kind"] != "template" {
		t.Errorf("form_kind = %q，期望 template", pf.Values["form_kind"])
	}
	for field, want := range map[string]msgID{
		"cpu":             msgAutoscalingErrCPUPositive,
		"memory_gib":      msgAutoscalingErrMemoryPositive,
		"scale_mode":      msgAutoscalingErrScaleMode,
		"platforms":       msgAutoscalingErrPlatformsReq,
		"executors":       msgAutoscalingErrExecutorsReq,
		"max_jobs":        msgAutoscalingErrIntMin,
		"hourly_cost_usd": msgAutoscalingErrNonNeg,
	} {
		if pf.Errors[field].id != want {
			t.Errorf("字段 %s 错误 = %+v，期望 %s", field, pf.Errors[field], want)
		}
	}

	// 创建模板
	ch := e.hub.JobsChanged()
	flash := wantRedirect(t, "创建模板", e.post(e.alice, autoscalingURL+"/templates", url.Values{
		"provider_id": {provID}, "name": {"win-spot-8c"}, "pool": {"default"}, "scale_mode": {"missing_only"},
		"platforms": {"windows/amd64"}, "executors": {"host"}, "cpu": {"8"}, "memory_gib": {"16"}, "max_jobs": {"2"},
		"spot": {"true"}, "hourly_cost_usd": {"0.12"}, "priority": {"50"}, "max_instances": {"3"},
		"queue_grace_seconds": {"45"}, "idle_timeout_seconds": {"600"}, "first_idle_timeout_seconds": {"300"},
		"max_lifetime_seconds": {"14400"}, "machine_type": {"n2-standard-8"},
		"image": {"projects/demo-proj/global/images/win-golden"}, "disk_size_gb": {"100"}, "disk_type": {"pd-ssd"},
		"zones": {"asia-east1-a, asia-east1-b"}, "external_ip": {"false"},
		"runner_download_url": {"https://dl.example.com/kiln-runner.exe"},
	}), autoscalingURL)
	assertHubWoken(t, "创建模板", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateCreated || got.params[argName] != "win-spot-8c" {
		t.Errorf("创建模板提示 = %+v", got)
	}

	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if len(p.Templates) != 1 {
		t.Fatalf("模板数 = %d", len(p.Templates))
	}
	tpl := p.Templates[0]
	expect(t, "创建后的模板", tpl, tpl.Name == "win-spot-8c", tpl.ProviderName == "gcp-a", tpl.ScaleMode == "missing_only",
		slices.Equal(tpl.Platforms, []string{"windows/amd64"}), slices.Equal(tpl.Executors, []string{"host"}),
		tpl.CPU == 8, tpl.MemoryGiB == 16, tpl.MaxJobs == 2, tpl.Spot, tpl.HourlyCostUSD == 0.12, tpl.Priority == 50,
		tpl.MaxInstances == 3, tpl.QueueGraceSeconds == 45, tpl.IdleTimeoutSeconds == 600, tpl.FirstIdleTimeoutSeconds == 300,
		tpl.MaxLifetimeSeconds == 14400, tpl.MachineType == "n2-standard-8", tpl.DiskSizeGB == 100, tpl.DiskType == "pd-ssd",
		slices.Equal(tpl.Zones, []string{"asia-east1-a", "asia-east1-b"}), !tpl.ExternalIP,
		tpl.RunnerDownloadURL == "https://dl.example.com/kiln-runner.exe")

	// 快速切换扩容模式
	tplID := strconv.FormatInt(tpl.ID, 10)
	ch = e.hub.JobsChanged()
	flash = wantRedirect(t, "切换扩容模式", e.post(e.alice, autoscalingURL+"/templates/"+tplID+"/mode", url.Values{"scale_mode": {"auto"}}), autoscalingURL)
	assertHubWoken(t, "切换扩容模式", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateMode || got.params[argMode] != "auto" {
		t.Errorf("切换模式提示 = %+v", got)
	}

	// 更新模板
	flash = wantRedirect(t, "更新模板", e.post(e.alice, autoscalingURL+"/templates", url.Values{
		"id": {tplID}, "provider_id": {provID}, "name": {"win-spot-8c"}, "pool": {"win"}, "scale_mode": {"auto"},
		"platforms": {"windows/amd64"}, "executors": {"host"}, "cpu": {"8"}, "memory_gib": {"32"}, "max_jobs": {"1"},
		"spot": {"false"}, "hourly_cost_usd": {"0.35"}, "priority": {"80"}, "max_instances": {"2"},
		"machine_type": {"n2-standard-8"}, "image": {"projects/demo-proj/global/images/win-golden-v2"},
		"zones": {"asia-east1-a"}, "external_ip": {"true"},
	}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateUpdated {
		t.Errorf("更新模板提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	expect(t, "更新后的模板", p.Templates[0], p.Templates[0].Pool == "win", p.Templates[0].MemoryGiB == 32, !p.Templates[0].Spot, p.Templates[0].ExternalIP)

	// 构造活跃实例（1 台 booting + 1 台 online 绑定临时 Runner）与月度用量
	bootInst, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-boot-1", Pool: "win", RequestID: "req-boot", Spot: true, HourlyCostUSD: 0.12, TriggerReason: "missing",
	})
	e.must(err)
	e.must(e.autoscale.MarkInstanceBooting(e.ctx, bootInst.ID, "asia-east1-a", "ref-boot"))

	onlineInst, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-run-1", Pool: "win", RequestID: "req-run", Spot: true, HourlyCostUSD: 0.12, TriggerReason: "overflow",
	})
	e.must(err)
	runnerID := e.addRunner("kiln-run-1", runnerOpts{pool: "win"})
	e.exec(`UPDATE ci_runners SET ephemeral=true, spot=true, cloud_instance_id=$2 WHERE runner_id=$1`, runnerID, onlineInst.ID)
	e.exec(`UPDATE cloud_instances SET state='online', runner_id=$2, booted_at=coalesce(booted_at, now()) WHERE id=$1`, onlineInst.ID, runnerID)

	doneInst, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-done-1", Pool: "win", RequestID: "req-done", Spot: true, HourlyCostUSD: 0.12, TriggerReason: "missing",
	})
	e.must(err)
	_, err = e.autoscale.FinalizeTerminatedInstance(e.ctx, doneInst.ID, "idle", time.Now())
	e.must(err)
	curMonth := time.Now().UTC().Format("2006-01")
	_, err = e.autoscale.RecordMonthlyUsage(e.ctx, autoscale.UsageReportInput{
		InstanceID: doneInst.ID, Month: curMonth, ProviderKind: "gcp", ProviderName: "gcp-a", TemplateName: "win-spot-8c",
		Preempted: true, JobsExecuted: 3, RuntimeSeconds: 1800, EstimatedCostUSD: 0.06,
	})
	e.must(err)
	e.exec(`INSERT INTO cloud_usage_monthly (month, provider_kind, provider_name, template_name, spot, launches, runtime_seconds, estimated_cost_usd)
		VALUES ('2025-01', 'gcp', 'gcp-a', 'win-spot-8c', true, 4, 7200, 0.24)`)

	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	expect(t, "实例与当月汇总", p, len(p.Instances) == 2, len(p.MonthlyUsage) == 2,
		p.CurrentMonth.Month == curMonth, p.CurrentMonth.ActiveInstances == 2, p.CurrentMonth.BootingInstances == 1,
		p.CurrentMonth.Launches == 1, p.CurrentMonth.Preemptions == 1, p.CurrentMonth.RuntimeSeconds == 1800)

	// 手动终止在线实例 -> instance 置 draining(manual)，关联 Runner 置 drain=true，唤醒 hub
	onlineID := strconv.FormatInt(onlineInst.ID, 10)
	ch = e.hub.JobsChanged()
	flash = wantRedirect(t, "手动终止实例", e.post(e.alice, autoscalingURL+"/instances/"+onlineID+"/terminate", nil), autoscalingURL)
	assertHubWoken(t, "手动终止实例", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingInstanceDraining || got.params[argName] != "kiln-run-1" {
		t.Errorf("终止提示 = %+v", got)
	}
	gotInst, err := e.autoscale.GetInstance(e.ctx, onlineInst.ID)
	e.must(err)
	var runnerDrain bool
	e.must(e.db.QueryRow(e.ctx, `SELECT drain FROM runners WHERE id=$1`, runnerID).Scan(&runnerDrain))
	if gotInst.State != autoscale.InstanceDraining || gotInst.TerminationReason != "manual" || !runnerDrain {
		t.Errorf("手动终止后状态不对：inst=%+v runnerDrain=%v", gotInst, runnerDrain)
	}

	// 终止已结束实例 -> 返回可读错误 flash
	doneID := strconv.FormatInt(doneInst.ID, 10)
	flash = wantRedirect(t, "终止终态实例", e.post(e.alice, autoscalingURL+"/instances/"+doneID+"/terminate", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingActionFailed {
		t.Errorf("终态实例终止应提示失败：%+v", got)
	}

	// 存在活跃实例时拒绝删除模板与云账号
	flash = wantRedirect(t, "有活跃实例时删除模板应拒绝", e.post(e.alice, autoscalingURL+"/templates/"+tplID+"/delete", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingActionFailed {
		t.Errorf("有活跃实例删除模板应提示失败：%+v", got)
	}
	if e.count(`SELECT count(*) FROM cloud_templates WHERE id=$1`, tpl.ID) != 1 {
		t.Fatal("有活跃实例时模板不应被删除")
	}

	flash = wantRedirect(t, "有活跃实例时删除云账号应拒绝", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/delete", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingActionFailed {
		t.Errorf("有活跃实例删除云账号应提示失败：%+v", got)
	}
	if e.count(`SELECT count(*) FROM cloud_providers WHERE id=$1`, prov.ID) != 1 {
		t.Fatal("有活跃实例时云账号不应被删除")
	}

	// 所有活跃实例进入终态并完成账本结算后，允许正常删除模板与云账号
	_, err = e.autoscale.FinalizeTerminatedInstance(e.ctx, bootInst.ID, "manual", time.Now())
	e.must(err)
	_, err = e.autoscale.FinalizeTerminatedInstance(e.ctx, onlineInst.ID, "manual", time.Now())
	e.must(err)
	for _, id := range []int64{bootInst.ID, onlineInst.ID} {
		_, err = e.autoscale.RecordMonthlyUsage(e.ctx, autoscale.UsageReportInput{
			InstanceID: id, Month: curMonth, ProviderKind: "gcp", ProviderName: "gcp-a", TemplateName: "win-spot-8c", RuntimeSeconds: 60,
		})
		e.must(err)
	}

	flash = wantRedirect(t, "删除模板", e.post(e.alice, autoscalingURL+"/templates/"+tplID+"/delete", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateDeleted {
		t.Errorf("删除模板提示 = %+v", got)
	}
	if e.count(`SELECT count(*) FROM cloud_templates`) != 0 {
		t.Fatal("模板应已删除")
	}
	flash = wantRedirect(t, "无活跃实例时删除云账号", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/delete", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderDeleted {
		t.Errorf("删除云账号提示 = %+v", got)
	}
	if e.count(`SELECT count(*) FROM cloud_providers`) != 0 {
		t.Fatal("云账号应已删除")
	}

	for _, action := range []string{
		"autoscaling.template.create", "autoscaling.template.update",
		"autoscaling.template.mode", "autoscaling.template.delete", "autoscaling.instance.terminate",
	} {
		if a := e.audits(action); len(a) == 0 {
			t.Errorf("缺少审计记录 %s", action)
		}
	}
}

func TestRunnersPageElasticAndArchived(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	now := time.Now()
	e.addRunner("perm-1", runnerOpts{lastSeen: &now})
	spotID := e.addRunner("spot-live", runnerOpts{lastSeen: &now})
	e.exec(`UPDATE ci_runners SET ephemeral=true, spot=true WHERE runner_id=$1`, spotID)
	archID := e.addRunner("spot-archived", runnerOpts{state: "revoked", lastSeen: &now})
	e.exec(`UPDATE ci_runners SET ephemeral=true, spot=true, archived_at=now() WHERE runner_id=$1`, archID)

	prov, err := e.autoscale.CreateProvider(e.ctx, autoscale.ProviderInput{
		Name: "gcp-r", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: []byte(`{"project_id":"demo"}`), Credentials: []byte(`{}`), CredentialsHint: "hint",
	})
	e.must(err)
	tpl, err := e.autoscale.CreateTemplate(e.ctx, autoscale.TemplateInput{
		ProviderID: prov.ID, Name: "linux-spot", Pool: "default", ScaleMode: autoscale.ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"host"}, CPU: 4, MemoryBytes: 8 * bytesPerGiB,
		Spot: true, ProviderConfig: []byte(`{"machine_type":"e2-standard-4","image":"img","zones":["us-central1-a"]}`),
	})
	e.must(err)
	creating, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-creating-1", Pool: "default", RequestID: "r1", Spot: true,
	})
	e.must(err)
	booting, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-booting-1", Pool: "default", RequestID: "r2", Spot: false,
	})
	e.must(err)
	e.must(e.autoscale.MarkInstanceBooting(e.ctx, booting.ID, "us-central1-a", "ref-2"))
	online, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-online-1", Pool: "default", RequestID: "r3", Spot: true,
	})
	e.must(err)
	e.exec(`UPDATE cloud_instances SET state='online', runner_id=$2, booted_at=coalesce(booted_at, now()) WHERE id=$1`, online.ID, spotID)

	w := e.get(e.bob, "/runners")
	wantStatus(t, "打开 Runners 页", w, http.StatusOK)
	p := pageData[runnersData](t, w.Body.String())
	if len(p.Runners) != 2 {
		t.Fatalf("应只显示 2 台未归档 Runner，实际 %d：%+v", len(p.Runners), p.Runners)
	}
	byName := map[string]runnerData{}
	for _, r := range p.Runners {
		byName[r.Name] = r
	}
	if byName["perm-1"].Ephemeral || byName["perm-1"].Spot {
		t.Errorf("常驻 Runner 不应标记为临时或 Spot：%+v", byName["perm-1"])
	}
	if !byName["spot-live"].Ephemeral || !byName["spot-live"].Spot {
		t.Errorf("临时 Spot Runner 应标记 Ephemeral=true, Spot=true：%+v", byName["spot-live"])
	}
	if len(p.BootingElastic) != 2 {
		t.Fatalf("启动中的弹性实例应有 2 台（creating + booting），实际 %+v", p.BootingElastic)
	}
	if p.BootingElastic[0].ID != creating.ID || p.BootingElastic[0].State != "creating" || !p.BootingElastic[0].Spot ||
		p.BootingElastic[0].TemplateName != "linux-spot" || p.BootingElastic[0].ProviderKind != "gcp" {
		t.Errorf("BootingElastic[0] = %+v", p.BootingElastic[0])
	}
	if p.BootingElastic[1].ID != booting.ID || p.BootingElastic[1].State != "booting" || p.BootingElastic[1].Spot ||
		p.BootingElastic[1].Zone != "us-central1-a" {
		t.Errorf("BootingElastic[1] = %+v", p.BootingElastic[1])
	}

	// 验证驱动校验错误也能正确呈现 422 表单错误
	e.fakeCloud.SetFailValidateTemplate(errors.New("镜像不存在"))
	w = e.post(e.alice, autoscalingURL+"/templates", url.Values{
		"provider_id": {strconv.FormatInt(prov.ID, 10)}, "name": {"t-err"}, "platforms": {"linux/amd64"}, "executors": {"host"},
		"cpu": {"2"}, "memory_gib": {"4"}, "machine_type": {"e2-medium"}, "image": {"bad"}, "zones": {"us-central1-a"},
	})
	wantStatus(t, "驱动模板校验失败", w, http.StatusUnprocessableEntity)
	if pf := pageData[autoscalingPage](t, w.Body.String()).Form; pf == nil || !strings.Contains(pf.Errors[formGeneral].raw, "镜像不存在") {
		t.Errorf("驱动错误未显示在表单中：%+v", pf)
	}
}

func TestAutoscalingCacheDiskTemplateAndManagement(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	prov, err := e.autoscale.CreateProvider(e.ctx, autoscale.ProviderInput{
		Name: "gcp-cache", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: []byte(`{"project_id":"cache-proj","cluster_tag":"kiln"}`), Credentials: []byte(`{}`), CredentialsHint: "hint",
	})
	e.must(err)
	provID := strconv.FormatInt(prov.ID, 10)

	baseTemplateForm := func(extra url.Values) url.Values {
		vals := url.Values{
			"provider_id": {provID}, "name": {"linux-cache-4c"}, "pool": {"default"}, "scale_mode": {"auto"},
			"platforms": {"linux/amd64"}, "executors": {"host", "oci"}, "cpu": {"4"}, "memory_gib": {"16"},
			"max_jobs": {"2"}, "spot": {"true"}, "hourly_cost_usd": {"0.05"}, "priority": {"100"},
			"max_instances": {"3"}, "machine_type": {"c3d-standard-4"},
			"image":        {"projects/cache-proj/global/images/family/kiln-linux"},
			"disk_size_gb": {"50"}, "disk_type": {"pd-balanced"}, "zones": {"us-central1-a"},
			"external_ip": {"true"},
		}
		maps.Copy(vals, extra)
		return vals
	}

	for _, badSize := range []string{"5", "70000", "abc"} {
		w := e.post(e.alice, autoscalingURL+"/templates", baseTemplateForm(url.Values{
			"cache_disk_enabled": {"true"},
			"cache_disk_size_gb": {badSize},
		}))
		wantStatus(t, "非法缓存盘容量 "+badSize, w, http.StatusUnprocessableEntity)
		pf := pageData[autoscalingPage](t, w.Body.String()).Form
		if pf == nil || pf.Errors["cache_disk_size_gb"].id != msgAutoscalingErrCacheDiskSize {
			t.Errorf("cache_disk_size_gb=%s 应返回 msgAutoscalingErrCacheDiskSize：%+v", badSize, pf)
		}
	}

	flash := wantRedirect(t, "创建启用默认容量缓存盘的模板", e.post(e.alice, autoscalingURL+"/templates", baseTemplateForm(url.Values{
		"cache_disk_enabled": {"true"},
		"cache_disk_size_gb": {""},
		"cache_disk_type":    {"hyperdisk-balanced"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateCreated {
		t.Fatalf("创建模板提示 = %+v", got)
	}

	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if len(p.Templates) != 1 {
		t.Fatalf("模板数 = %d", len(p.Templates))
	}
	tpl := p.Templates[0]
	expect(t, "创建后的缓存盘模板", tpl, tpl.CacheDiskEnabled, tpl.CacheDiskSizeGB == 60, tpl.CacheDiskType == "hyperdisk-balanced")
	tplID := strconv.FormatInt(tpl.ID, 10)

	flash = wantRedirect(t, "编辑模板修改容量并清空缓存盘类型", e.post(e.alice, autoscalingURL+"/templates", baseTemplateForm(url.Values{
		"id":                 {tplID},
		"cache_disk_enabled": {"true"},
		"cache_disk_size_gb": {"120"},
		"cache_disk_type":    {""},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateUpdated {
		t.Fatalf("更新模板提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	expect(t, "清空 cache_disk_type 后", p.Templates[0], p.Templates[0].CacheDiskEnabled, p.Templates[0].CacheDiskSizeGB == 120, p.Templates[0].CacheDiskType == "")

	flash = wantRedirect(t, "编辑模板勾选关闭缓存盘", e.post(e.alice, autoscalingURL+"/templates", baseTemplateForm(url.Values{
		"id":                 {tplID},
		"cache_disk_enabled": {"false"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateUpdated {
		t.Fatalf("关闭缓存盘提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.Templates[0].CacheDiskEnabled {
		t.Fatalf("勾选关闭后 CacheDiskEnabled 应为 false：%+v", p.Templates[0])
	}

	flash = wantRedirect(t, "重新开启缓存盘并指定盘类型", e.post(e.alice, autoscalingURL+"/templates", baseTemplateForm(url.Values{
		"id":                 {tplID},
		"cache_disk_enabled": {"true"},
		"cache_disk_size_gb": {"80"},
		"cache_disk_type":    {"pd-ssd"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateUpdated {
		t.Fatalf("重新开启提示 = %+v", got)
	}

	instAtt, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-att-1", Pool: "default", RequestID: "req-att", Spot: true,
	})
	e.must(err)
	e.must(e.autoscale.MarkInstanceBooting(e.ctx, instAtt.ID, "us-central1-a", "ref-att"))

	diskAtt, err := e.autoscale.CreateCacheDiskForInstance(e.ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: instAtt.ID,
		Name: "kiln-cache-att-1", Zone: "us-central1-a", SizeGB: 80, DiskType: "pd-ssd",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(e.ctx, diskAtt.ID, "us-central1-a", "zones/us-central1-a/disks/kiln-cache-att-1"))

	instOld, _, _, err := e.autoscale.CreateInstanceIntent(e.ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "kiln-old-1", Pool: "default", RequestID: "req-old", Spot: true,
	})
	e.must(err)
	diskIdle, err := e.autoscale.CreateCacheDiskForInstance(e.ctx, autoscale.CreateCacheDiskInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: instOld.ID,
		Name: "kiln-cache-idle-1", Zone: "us-central1-a", SizeGB: 80, DiskType: "pd-ssd",
	})
	e.must(err)
	e.must(e.autoscale.ConfirmCacheDiskAttached(e.ctx, diskIdle.ID, "us-central1-a", "zones/us-central1-a/disks/kiln-cache-idle-1"))
	e.must(e.autoscale.ReleaseCacheDiskToIdle(e.ctx, diskIdle.ID, nil, "最近一次建机失败回退"))
	e.exec(`UPDATE cloud_cache_disks SET boot_failures=1 WHERE id=$1`, diskIdle.ID)
	_, err = e.autoscale.FinalizeTerminatedInstance(e.ctx, instOld.ID, "manual", time.Now())
	e.must(err)
	curMonth := time.Now().UTC().Format("2006-01")
	_, err = e.autoscale.RecordMonthlyUsage(e.ctx, autoscale.UsageReportInput{
		InstanceID: instOld.ID, Month: curMonth, ProviderKind: "gcp", ProviderName: "gcp-cache", TemplateName: "linux-cache-4c", RuntimeSeconds: 30,
	})
	e.must(err)

	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if len(p.Instances) != 1 || p.Instances[0].CacheDiskName != "kiln-cache-att-1" {
		t.Fatalf("活跃实例应携带关联缓存盘名称：%+v", p.Instances)
	}
	if len(p.CacheDisks) != 2 {
		t.Fatalf("缓存盘列表数 = %d，期望 2：%+v", len(p.CacheDisks), p.CacheDisks)
	}
	disksByName := map[string]cloudCacheDiskView{}
	for _, d := range p.CacheDisks {
		disksByName[d.Name] = d
	}
	expect(t, "attached 缓存盘序列化", disksByName["kiln-cache-att-1"],
		disksByName["kiln-cache-att-1"].State == "attached",
		disksByName["kiln-cache-att-1"].AttachedInstanceName == "kiln-att-1",
		disksByName["kiln-cache-att-1"].SizeGB == 80,
		disksByName["kiln-cache-att-1"].DiskType == "pd-ssd",
		disksByName["kiln-cache-att-1"].TemplateName == "linux-cache-4c")
	expect(t, "idle 缓存盘序列化", disksByName["kiln-cache-idle-1"],
		disksByName["kiln-cache-idle-1"].State == "idle",
		disksByName["kiln-cache-idle-1"].AttachedInstanceName == "",
		disksByName["kiln-cache-idle-1"].BootFailures == 1,
		disksByName["kiln-cache-idle-1"].LastError == "最近一次建机失败回退")

	flash = wantRedirect(t, "空盘名删除", e.post(e.alice, autoscalingURL+"/disks/delete", url.Values{"name": {""}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingErrCacheDiskName {
		t.Errorf("空盘名应提示 msgAutoscalingErrCacheDiskName：%+v", got)
	}

	flash = wantRedirect(t, "删除 attached 盘应拒绝", e.post(e.alice, autoscalingURL+"/disks/delete", url.Values{"name": {"kiln-cache-att-1"}}), autoscalingURL)
	got := parseFlash(flash)
	reason, _ := got.params[argReason].(string)
	if got.id != msgAutoscalingActionFailed || !strings.Contains(reason, "kiln-att-1") {
		t.Errorf("attached 盘删除应拒绝并提示关联实例：%+v", got)
	}
	gotAtt, err := e.autoscale.GetCacheDisk(e.ctx, diskAtt.ID)
	e.must(err)
	if gotAtt.State != autoscale.CacheDiskAttached {
		t.Fatalf("拒绝后 attached 盘状态不应变化：%s", gotAtt.State)
	}

	ch := e.hub.JobsChanged()
	flash = wantRedirect(t, "删除 idle 盘成功", e.post(e.alice, autoscalingURL+"/disks/delete", url.Values{"name": {"kiln-cache-idle-1"}}), autoscalingURL)
	assertHubWoken(t, "删除 idle 盘", ch)
	if got := parseFlash(flash); got.id != msgAutoscalingCacheDiskDeleting || got.params[argName] != "kiln-cache-idle-1" {
		t.Errorf("删除 idle 盘提示 = %+v", got)
	}
	gotIdle, err := e.autoscale.GetCacheDisk(e.ctx, diskIdle.ID)
	e.must(err)
	if gotIdle.State != autoscale.CacheDiskDeleting {
		t.Fatalf("删除后 idle 盘应转为 deleting，实际 %s", gotIdle.State)
	}
	if audits := e.audits("cloud.cache_disk.delete"); len(audits) != 1 || audits[0].Actor != "alice" {
		t.Errorf("缓存盘删除审计 = %+v", audits)
	}

	// 终止并结算活跃实例后，仅剩余未释放缓存盘时仍应拒绝删除模板与云账号并透传清晰错误
	_, err = e.autoscale.FinalizeTerminatedInstance(e.ctx, instAtt.ID, "manual", time.Now())
	e.must(err)
	_, err = e.autoscale.RecordMonthlyUsage(e.ctx, autoscale.UsageReportInput{
		InstanceID: instAtt.ID, Month: curMonth, ProviderKind: "gcp", ProviderName: "gcp-cache", TemplateName: "linux-cache-4c", RuntimeSeconds: 60,
	})
	e.must(err)

	flash = wantRedirect(t, "存在未释放缓存盘时删除模板应拒绝", e.post(e.alice, autoscalingURL+"/templates/"+tplID+"/delete", nil), autoscalingURL)
	got = parseFlash(flash)
	reason, _ = got.params[argReason].(string)
	if got.id != msgAutoscalingActionFailed || !strings.Contains(reason, "缓存数据盘") {
		t.Errorf("活跃缓存盘阻塞删除模板应透传清晰错误：%+v", got)
	}

	flash = wantRedirect(t, "存在未释放缓存盘时删除云账号应拒绝", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/delete", nil), autoscalingURL)
	got = parseFlash(flash)
	reason, _ = got.params[argReason].(string)
	if got.id != msgAutoscalingActionFailed || !strings.Contains(reason, "缓存数据盘") {
		t.Errorf("活跃缓存盘阻塞删除云账号应透传清晰错误：%+v", got)
	}

	e.must(e.autoscale.MarkCacheDiskDeleted(e.ctx, diskAtt.ID, "cleanup", time.Now()))
	e.must(e.autoscale.MarkCacheDiskDeleted(e.ctx, diskIdle.ID, "cleanup", time.Now()))

	flash = wantRedirect(t, "缓存盘全部清理后删除模板", e.post(e.alice, autoscalingURL+"/templates/"+tplID+"/delete", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateDeleted {
		t.Errorf("清理后删除模板失败：%+v", got)
	}
	flash = wantRedirect(t, "缓存盘全部清理后删除云账号", e.post(e.alice, autoscalingURL+"/providers/"+provID+"/delete", nil), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingProviderDeleted {
		t.Errorf("清理后删除云账号失败：%+v", got)
	}
}

func TestAutoscalingFastIdleAndNetworkTierForm(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	prov, err := e.autoscale.CreateProvider(e.ctx, autoscale.ProviderInput{
		Name: "gcp-net", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: []byte(`{"project_id":"net-proj","cluster_tag":"kiln"}`), Credentials: []byte(`{}`), CredentialsHint: "hint",
	})
	e.must(err)
	provID := strconv.FormatInt(prov.ID, 10)

	baseForm := func(name, platform string, extra url.Values) url.Values {
		vals := url.Values{
			"provider_id": {provID}, "name": {name}, "pool": {"default"}, "scale_mode": {"auto"},
			"platforms": {platform}, "executors": {"host"}, "cpu": {"4"}, "memory_gib": {"8"},
			"max_jobs": {"1"}, "spot": {"true"}, "hourly_cost_usd": {"0.05"}, "priority": {"100"},
			"max_instances": {"2"}, "idle_timeout_seconds": {"600"}, "first_idle_timeout_seconds": {"300"},
			"max_lifetime_seconds": {"21600"}, "machine_type": {"e2-standard-4"},
			"image": {"projects/net-proj/global/images/base"}, "disk_size_gb": {"50"}, "disk_type": {"pd-balanced"},
			"zones": {"us-central1-a"}, "external_ip": {"true"},
		}
		maps.Copy(vals, extra)
		return vals
	}

	// 非法 fast_idle_timeout_seconds 与 network_tier 返回 422
	for _, bad := range []string{"-1", "10", "601", "abc"} {
		w := e.post(e.alice, autoscalingURL+"/templates", baseForm("bad-fi", "linux/amd64", url.Values{
			"fast_idle_timeout_seconds": {bad},
		}))
		wantStatus(t, "非法快速空闲 "+bad, w, http.StatusUnprocessableEntity)
		pf := pageData[autoscalingPage](t, w.Body.String()).Form
		if pf == nil || pf.Errors["fast_idle_timeout_seconds"].id != msgAutoscalingErrFastIdle {
			t.Errorf("fast_idle_timeout_seconds=%s 期望 msgAutoscalingErrFastIdle：%+v", bad, pf)
		}
	}
	w := e.post(e.alice, autoscalingURL+"/templates", baseForm("bad-tier", "linux/amd64", url.Values{
		"network_tier": {"ULTRA"},
	}))
	wantStatus(t, "非法网络层级", w, http.StatusUnprocessableEntity)
	if pf := pageData[autoscalingPage](t, w.Body.String()).Form; pf == nil || pf.Errors["network_tier"].id != msgAutoscalingErrNetworkTier {
		t.Errorf("非法 network_tier 期望 msgAutoscalingErrNetworkTier：%+v", pf)
	}

	// 留空 fast_idle_timeout_seconds 与 network_tier：Windows 默认 30s + STANDARD
	flash := wantRedirect(t, "创建 Windows 默认模板", e.post(e.alice, autoscalingURL+"/templates", baseForm("win-default", "windows/amd64", nil)), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateCreated {
		t.Fatalf("创建模板提示 = %+v", got)
	}
	// 显式指定 fast_idle=0 与 network_tier=premium
	flash = wantRedirect(t, "创建 Linux 自定义模板", e.post(e.alice, autoscalingURL+"/templates", baseForm("linux-prem", "linux/amd64", url.Values{
		"fast_idle_timeout_seconds": {"0"},
		"network_tier":              {"premium"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateCreated {
		t.Fatalf("创建模板提示 = %+v", got)
	}

	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	byName := map[string]cloudTemplateView{}
	for _, tpl := range p.Templates {
		byName[tpl.Name] = tpl
	}
	expect(t, "Windows 默认值", byName["win-default"], byName["win-default"].FastIdleTimeoutSeconds == admin.DefaultTemplateWindowsFastIdleSec, byName["win-default"].NetworkTier == "STANDARD")
	expect(t, "Linux 自定义值", byName["linux-prem"], byName["linux-prem"].FastIdleTimeoutSeconds == 0, byName["linux-prem"].NetworkTier == "PREMIUM")

	// 更新模板：设置 fast_idle=120 与 STANDARD
	linuxID := strconv.FormatInt(byName["linux-prem"].ID, 10)
	flash = wantRedirect(t, "更新模板快回与网络层级", e.post(e.alice, autoscalingURL+"/templates", baseForm("linux-prem", "linux/amd64", url.Values{
		"id":                        {linuxID},
		"fast_idle_timeout_seconds": {"120"},
		"network_tier":              {"STANDARD"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateUpdated {
		t.Fatalf("更新模板提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	for _, tpl := range p.Templates {
		if tpl.Name == "linux-prem" {
			expect(t, "更新后字段", tpl, tpl.FastIdleTimeoutSeconds == 120, tpl.NetworkTier == "STANDARD")
		}
	}

	// 更新时将 idle_timeout_seconds 降到低于已有 fast_idle_timeout_seconds（未传快回）必须失败
	w = e.post(e.alice, autoscalingURL+"/templates", baseForm("linux-prem", "linux/amd64", url.Values{
		"id":                   {linuxID},
		"idle_timeout_seconds": {"90"},
	}))
	wantStatus(t, "调低 idle 低于已有 fast_idle", w, http.StatusUnprocessableEntity)
}

func TestAutoscalingTemplateCostModelAndUsageBreakdown(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	wantRedirect(t, "创建云账号", e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"name":             {"gcp-cost-web"},
		"kind":             {"gcp"},
		"project_id":       {"proj-cost-web"},
		"credentials_json": {`{"client_email":"sa@proj.iam.gserviceaccount.com","private_key":"k"}`},
	}), autoscalingURL)
	p0 := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	provID := strconv.FormatInt(p0.Providers[0].ID, 10)

	form := func(name string, extra url.Values) url.Values {
		v := url.Values{
			"provider_id":         {provID},
			"name":                {name},
			"pool":                {"default"},
			"scale_mode":          {"auto"},
			"platforms":           {"windows/amd64"},
			"executors":           {"host"},
			"cpu":                 {"4"},
			"memory_gib":          {"16"},
			"max_jobs":            {"1"},
			"hourly_cost_usd":     {"0.12"},
			"machine_type":        {"n2d-standard-4"},
			"image":               {"projects/windows-cloud/global/images/family/windows-2022"},
			"zones":               {"us-central1-a"},
			"runner_download_url": {"https://example.com/kiln-runner.exe"},
		}
		maps.Copy(v, extra)
		return v
	}

	// 负价格与负最低计费秒数拒绝
	w := e.post(e.alice, autoscalingURL+"/templates", form("bad-cost", url.Values{
		"os_license_per_vcpu_hourly_usd": {"-0.01"},
		"min_billing_seconds":            {"-5"},
	}))
	wantStatus(t, "非法成本参数", w, http.StatusUnprocessableEntity)
	pf := pageData[autoscalingPage](t, w.Body.String()).Form
	if pf == nil || pf.Errors["os_license_per_vcpu_hourly_usd"].id != msgAutoscalingErrNonNeg || pf.Errors["min_billing_seconds"].id != msgAutoscalingErrIntMin {
		t.Fatalf("成本表单校验错误不符：%+v", pf)
	}

	// 创建带拆项单价模板
	flash := wantRedirect(t, "创建成本模板", e.post(e.alice, autoscalingURL+"/templates", form("win-cost", url.Values{
		"os_license_per_vcpu_hourly_usd": {"0.046"},
		"disk_gb_monthly_usd":            {"0.1"},
		"ephemeral_ip_hourly_usd":        {"0.005"},
		"min_billing_seconds":            {"120"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateCreated {
		t.Fatalf("创建成本模板提示 = %+v", got)
	}

	curMonth := time.Now().UTC().Format("2006-01")
	e.exec(`INSERT INTO cloud_usage_monthly
		(month, provider_kind, provider_name, template_name, spot, launches, failures, preemptions, jobs_executed,
		 runtime_seconds, exec_seconds, compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd)
		VALUES ($1, 'gcp', 'gcp-cost-web', 'win-cost', true, 2, 0, 0, 3, 1000, 800, 0.25, 0.12, 0.04, 0.01, 0.42)`, curMonth)

	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if !expect(t, "模板列表", p.Templates, len(p.Templates) == 1) {
		return
	}
	tpl := p.Templates[0]
	expect(t, "模板拆项单价", tpl,
		tpl.OSLicensePerVCPUHourlyUSD == 0.046,
		tpl.DiskGBMonthlyUSD == 0.1,
		tpl.EphemeralIPHourlyUSD == 0.005,
		tpl.MinBillingSeconds == 120)
	expect(t, "当月拆项汇总", p.CurrentMonth,
		p.CurrentMonth.RuntimeSeconds == 1000,
		p.CurrentMonth.ExecSeconds == 800,
		p.CurrentMonth.ComputeCostUSD == 0.25,
		p.CurrentMonth.LicenseCostUSD == 0.12,
		p.CurrentMonth.DiskCostUSD == 0.04,
		p.CurrentMonth.IPCostUSD == 0.01)
	if expect(t, "月度用量明细", p.MonthlyUsage, len(p.MonthlyUsage) == 1) {
		u := p.MonthlyUsage[0]
		expect(t, "月度明细拆项", u, u.ExecSeconds == 800, u.ComputeCostUSD == 0.25, u.LicenseCostUSD == 0.12, u.DiskCostUSD == 0.04, u.IPCostUSD == 0.01)
	}
}

func TestSettingsAutoscalingNominalCapacity(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)

	wantRedirect(t, "创建云账号", e.post(e.alice, autoscalingURL+"/providers", url.Values{
		"name":             {"gcp-nom-web"},
		"kind":             {"gcp"},
		"project_id":       {"proj-nom-web"},
		"credentials_json": {`{"client_email":"sa@proj.iam.gserviceaccount.com","private_key":"k"}`},
	}), autoscalingURL)
	p0 := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	provID := strconv.FormatInt(p0.Providers[0].ID, 10)
	baseForm := func(name string, extra url.Values) url.Values {
		v := url.Values{
			"provider_id":         {provID},
			"name":                {name},
			"pool":                {"default"},
			"scale_mode":          {"auto"},
			"platforms":           {"linux/amd64"},
			"executors":           {"oci,host"},
			"cpu":                 {"4"},
			"memory_gib":          {"8"},
			"max_jobs":            {"1"},
			"nominal_capacity":    {"true"},
			"hourly_cost_usd":     {"0.08"},
			"machine_type":        {"e2-custom-4-8192"},
			"image":               {"projects/kiln/global/images/family/kiln-linux"},
			"zones":               {"us-central1-a"},
			"runner_download_url": {"https://example.com/kiln-runner"},
		}
		maps.Copy(v, extra)
		return v
	}

	// max_jobs=2 时拒绝开启 nominal_capacity
	w := e.post(e.alice, autoscalingURL+"/templates", baseForm("bad-nom-multi", url.Values{"max_jobs": {"2"}}))
	wantStatus(t, "多任务模板开启标称匹配应被拒绝", w, http.StatusUnprocessableEntity)
	pf := pageData[autoscalingPage](t, w.Body.String()).Form
	if pf == nil || pf.Errors["nominal_capacity"].id != msgAutoscalingErrNominalExclusive {
		t.Fatalf("期望 nominal_capacity 字段报错 msgAutoscalingErrNominalExclusive：%+v", pf)
	}

	// 独占模板正常创建并回读标称规格与规划可调度内存
	flash := wantRedirect(t, "创建标称套餐模板", e.post(e.alice, autoscalingURL+"/templates", baseForm("linux-4c8g-nom", nil)), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateCreated {
		t.Fatalf("创建提示 = %+v", got)
	}
	p := pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if len(p.Templates) != 1 {
		t.Fatalf("模板数量 = %d，期望 1", len(p.Templates))
	}
	tpl := p.Templates[0]
	if !tpl.NominalCapacity || tpl.CPU != 4 || tpl.MemoryGiB != 8 || tpl.SchedulableMemoryGiB != 7.5 {
		t.Fatalf("模板标称与规划可调度内存回读不符：%+v", tpl)
	}

	// 编辑关闭 nominal_capacity 后回读
	flash = wantRedirect(t, "关闭标称套餐", e.post(e.alice, autoscalingURL+"/templates", baseForm("linux-4c8g-nom", url.Values{
		"id":               {strconv.FormatInt(tpl.ID, 10)},
		"nominal_capacity": {"false"},
	})), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingTemplateUpdated {
		t.Fatalf("更新提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.Templates[0].NominalCapacity || p.Templates[0].SchedulableMemoryGiB != 8 {
		t.Fatalf("关闭标称后回读不符：%+v", p.Templates[0])
	}
}
