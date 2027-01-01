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
				CPU: 4, MemoryGiB: 8, Spot: true, HourlyCostUSD: 0.04, Priority: 100, MaxInstances: 3,
				QueueGraceSeconds: 0, IdleTimeoutSeconds: 600, FirstIdleTimeoutSeconds: 300, MaxLifetimeSeconds: 21600,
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
		{autoscalingURL + "/disk-budget", url.Values{"max_idle_cache_disks": {"4"}}},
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

	// 全局空闲缓存盘预算设置、0、清空与非法值校验
	chBudget := e.hub.JobsChanged()
	flash = wantRedirect(t, "设置全局空闲盘上限", e.post(e.alice, autoscalingURL+"/disk-budget", url.Values{"max_idle_cache_disks": {"5"}}), autoscalingURL)
	assertHubWoken(t, "设置全局空闲盘上限", chBudget)
	if got := parseFlash(flash); got.id != msgAutoscalingDiskBudgetUpdated || got.params[argCount] != int64(5) {
		t.Errorf("设置全局空闲盘上限提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.GlobalMaxIdleCacheDisks == nil || *p.GlobalMaxIdleCacheDisks != 5 {
		t.Fatalf("页面未返回 GlobalMaxIdleCacheDisks=5：%+v", p.GlobalMaxIdleCacheDisks)
	}

	flash = wantRedirect(t, "设置全局空闲盘上限为 0", e.post(e.alice, autoscalingURL+"/disk-budget", url.Values{"max_idle_cache_disks": {"0"}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingDiskBudgetUpdated || got.params[argCount] != int64(0) {
		t.Errorf("设置 0 提示 = %+v", got)
	}

	flash = wantRedirect(t, "清除全局空闲盘上限", e.post(e.alice, autoscalingURL+"/disk-budget", url.Values{"max_idle_cache_disks": {""}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingDiskBudgetCleared {
		t.Errorf("清除提示 = %+v", got)
	}
	p = pageData[autoscalingPage](t, e.get(e.alice, autoscalingURL).Body.String())
	if p.GlobalMaxIdleCacheDisks != nil {
		t.Fatalf("清除后 GlobalMaxIdleCacheDisks 应为 nil：%+v", p.GlobalMaxIdleCacheDisks)
	}

	flash = wantRedirect(t, "非法负预算", e.post(e.alice, autoscalingURL+"/disk-budget", url.Values{"max_idle_cache_disks": {"-2"}}), autoscalingURL)
	if got := parseFlash(flash); got.id != msgAutoscalingErrDiskBudget {
		t.Errorf("非法预算提示 = %+v", got)
	}
	if audits := e.audits("autoscaling.disk_budget"); len(audits) != 3 {
		t.Errorf("全局盘预算审计条数 = %d，期望 3", len(audits))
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
		"max_idle_cache_disks": {"0"},
		"project_id":           {"my-proj"}, "network": {"global/networks/ci"}, "subnetwork": {"regions/us-central1/subnetworks/ci"},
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
		prov.MaxIdleCacheDisks != nil && *prov.MaxIdleCacheDisks == 0,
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
