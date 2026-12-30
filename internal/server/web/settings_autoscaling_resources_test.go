package web

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
)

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
