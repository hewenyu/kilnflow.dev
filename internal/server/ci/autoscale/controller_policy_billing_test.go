package autoscale

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestController_DelayedBackfillUsesTerminatedAtAndZeroForCreateFailed(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-bill", true, 5)
	tplTerm := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-term-bill",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		HourlyCostUSD:  0.36,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	tplFail := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-fail-bill",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		HourlyCostUSD:  0.36,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	t0 := h.Now()
	termAt := t0.Add(10 * time.Minute)
	failAt := t0.Add(2 * time.Minute)
	h.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, state, spot, hourly_cost_usd, created_at, booted_at, terminated_at, billed_reported)
		VALUES ($1,$2,'inst-delayed-term','terminated',true,0.36,$3,$3,$4,false)`, prov.ID, tplTerm.ID, t0, termAt)
	h.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, state, spot, hourly_cost_usd, termination_reason, created_at, terminated_at, billed_reported)
		VALUES ($1,$2,'inst-delayed-fail','failed',true,0.36,'create_failed',$3,$4,false)`, prov.ID, tplFail.ID, t0, failAt)

	// 时钟远晚于 terminated_at（5 小时后补账）：必须按 terminated_at - created_at 计费，且未上线 failed 实例时长费用为 0。
	h.Advance(5 * time.Hour)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 2 {
		t.Fatalf("应产出 2 条月度用量记录：%+v err=%v", usage, err)
	}
	byTpl := map[string]MonthlyUsage{}
	for _, u := range usage {
		byTpl[u.TemplateName] = u
	}
	if u := byTpl[tplTerm.Name]; u.RuntimeSeconds != 600 || u.EstimatedCostUSD < 0.059 || u.EstimatedCostUSD > 0.061 {
		t.Fatalf("延迟补账应按 terminated_at 计算 600s / $0.06，实际 %+v", u)
	}
	if u := byTpl[tplFail.Name]; u.Failures != 1 || u.RuntimeSeconds != 0 || u.EstimatedCostUSD != 0 {
		t.Fatalf("未上线 create_failed 实例时长与费用必须为 0，实际 %+v", u)
	}
}

func assertMonthlyUsageCost(t *testing.T, u MonthlyUsage, wantLaunches int, wantRuntime, wantExec int64, wantComp, wantLic, wantDisk, wantIP, wantTotal float64) {
	t.Helper()
	if u.Launches != wantLaunches || u.RuntimeSeconds != wantRuntime || u.ExecSeconds != wantExec {
		t.Fatalf("月度用量计数不符：got=(launches=%d runtime=%d exec=%d) want=(%d %d %d)",
			u.Launches, u.RuntimeSeconds, u.ExecSeconds, wantLaunches, wantRuntime, wantExec)
	}
	if absDiff(u.ComputeCostUSD, wantComp) > 1e-9 ||
		absDiff(u.LicenseCostUSD, wantLic) > 1e-9 ||
		absDiff(u.DiskCostUSD, wantDisk) > 1e-9 ||
		absDiff(u.IPCostUSD, wantIP) > 1e-9 ||
		absDiff(u.EstimatedCostUSD, wantTotal) > 1e-9 {
		t.Fatalf("月度拆项费用不符：got=(comp=%v lic=%v disk=%v ip=%v total=%v) want=(%v %v %v %v %v)",
			u.ComputeCostUSD, u.LicenseCostUSD, u.DiskCostUSD, u.IPCostUSD, u.EstimatedCostUSD,
			wantComp, wantLic, wantDisk, wantIP, wantTotal)
	}
}

func TestController_CostBreakdownExecSecondsAndCacheDiskBilling(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cost-ctrl", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:                prov.ID,
		Name:                      "win-cost-4c",
		ScaleMode:                 ScaleModeAuto,
		Platforms:                 []string{"windows/amd64"},
		Executors:                 []string{"host"},
		CPU:                       4,
		MemoryBytes:               16 * testGiB,
		MaxJobs:                   1,
		Spot:                      true,
		HourlyCostUSD:             0.18,
		OSLicensePerVCPUHourlyUSD: 0.046,
		DiskGBMonthlyUSD:          0.10,
		EphemeralIPHourlyUSD:      0.005,
		MinBillingSeconds:         60,
		MaxInstances:              2,
		IdleTimeoutSeconds:        600,
		FirstIdleTimeoutSeconds:   300,
		FastIdleTimeoutSeconds:    60,
		CacheDiskEnabled:          true,
		CacheDiskSizeGB:           100,
		ProviderConfig:            json.RawMessage(`{"zones":["us-central1-a"],"disk_size_gb":80,"disk_type":"pd-balanced"}`),
	})

	h.addPendingJob("windows/amd64", workflow.ExecutorHost, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	if inst.CPU != 4 || inst.BootDiskSizeGB != 80 || inst.HourlyCostUSD != 0.18 ||
		inst.OSLicensePerVCPUHourlyUSD != 0.046 || inst.DiskGBMonthlyUSD != 0.10 ||
		inst.EphemeralIPHourlyUSD != 0.005 || inst.MinBillingSeconds != 60 || inst.CacheDiskID == nil {
		t.Fatalf("控制器建机写入的实例单价快照或缓存盘绑定不符：%+v", inst)
	}
	disk, err := h.store.GetCacheDisk(ctx, *inst.CacheDiskID)
	if err != nil || disk.DiskGBMonthlyUSD != 0.10 {
		t.Fatalf("控制器创建缓存盘单价快照不符：%+v err=%v", disk, err)
	}

	t0 := h.Now()
	h.exec(`UPDATE cloud_instances SET created_at=$2 WHERE id=$1`, inst.ID, t0)
	h.exec(`UPDATE cloud_cache_disks SET created_at=$2 WHERE id=$1`, disk.ID, t0)

	sr := h.enrollSimulatedRunner(spec, 4, 16, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr.completeSuccess(jobs[0].Ref)

	job2ID := h.addPendingJob("windows/amd64", workflow.ExecutorHost, 4, 8, false)
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, job2ID)
	h.exec(`UPDATE attempts SET started_at=$2, finished_at=$3 WHERE runner_id=$1`, sr.id, t0.Add(60*time.Second), t0.Add(180*time.Second))
	h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-exec-2', 'succeeded', $3, $4)`, job2ID, sr.id, t0.Add(200*time.Second), t0.Add(380*time.Second))

	h.Advance(600 * time.Second)
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, sr.id, h.Now())
	mustReconcile(t, h)
	mustReconcile(t, h)

	month := h.Now().UTC().Format("2006-01")
	usage, err := h.store.ListMonthlyUsage(ctx, month)
	if err != nil || len(usage) != 1 {
		t.Fatalf("实例回收后应写入 1 条月度用量：usage=%+v err=%v", usage, err)
	}
	wantComp := 0.18 * 600.0 / 3600.0
	wantLic := 4.0 * 0.046 * 600.0 / 3600.0
	wantBootDisk := 80.0 * 0.10 * 600.0 / (30.0 * 86400.0)
	wantIP := 0.005 * 600.0 / 3600.0
	wantInstTotal := wantComp + wantLic + wantBootDisk + wantIP
	assertMonthlyUsageCost(t, usage[0], 1, 600, 300, wantComp, wantLic, wantBootDisk, wantIP, wantInstTotal)

	h.Advance(3000 * time.Second)
	if err := h.store.MarkCacheDiskDeleting(ctx, disk.ID, "test-reclaim-bill"); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	gotDisk, err := h.store.GetCacheDisk(ctx, disk.ID)
	if err != nil || gotDisk.State != CacheDiskDeleted || !gotDisk.BilledReported {
		t.Fatalf("缓存盘销毁后应进入 deleted 且 billed_reported=true：%+v err=%v", gotDisk, err)
	}
	wantCacheDiskCost := 100.0 * 0.10 * 3600.0 / (30.0 * 86400.0)
	usage, err = h.store.ListMonthlyUsage(ctx, month)
	if err != nil || len(usage) != 1 {
		t.Fatalf("缓存盘入账后应合并在同一月度行：usage=%+v err=%v", usage, err)
	}
	assertMonthlyUsageCost(t, usage[0], 1, 600, 300, wantComp, wantLic, wantBootDisk+wantCacheDiskCost, wantIP, wantInstTotal+wantCacheDiskCost)

	var backfillDiskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, disk_gb_monthly_usd, state, created_at, deleted_at, billed_reported
	) VALUES ($1,$2,'kiln-cache-backfill','us-central1-a','ref-bf',50,'pd-balanced',0.10,'deleted',$3,$4,false) RETURNING id`,
		prov.ID, tpl.ID, t0, t0.Add(7200*time.Second)).Scan(&backfillDiskID); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)
	gotBF, err := h.store.GetCacheDisk(ctx, backfillDiskID)
	if err != nil || !gotBF.BilledReported {
		t.Fatalf("reclaimInstances 应补结算未入账终态缓存盘：%+v err=%v", gotBF, err)
	}
	wantBFCost := 50.0 * 0.10 * 7200.0 / (30.0 * 86400.0)
	usage, err = h.store.ListMonthlyUsage(ctx, month)
	if err != nil || len(usage) != 1 {
		t.Fatalf("补结算缓存盘费后月度用量行数不符：%+v err=%v", usage, err)
	}
	assertMonthlyUsageCost(t, usage[0], 1, 600, 300, wantComp, wantLic, wantBootDisk+wantCacheDiskCost+wantBFCost, wantIP, wantInstTotal+wantCacheDiskCost+wantBFCost)
}

func absDiff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

func TestSortZonesByHealth(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Hour)
	expired := now.Add(-25 * time.Hour)

	zones := []string{"z-a", "z-b", "z-c", "z-d"}
	health := []ZoneHealth{
		// z-a: 1 stockout (score 2) + 1 preempt (score 3) = 5
		{Zone: "z-a", StockoutCount: 1, PreemptCount: 1, LastStockoutAt: &recent, LastPreemptAt: &recent},
		// z-b: 2 stockouts (score 4)
		{Zone: "z-b", StockoutCount: 2, LastStockoutAt: &recent},
		// z-c: 全部超过 24h 衰减窗口 -> score 0（与 z-d 同为 0，保持原序 z-c 在 z-d 前）
		{Zone: "z-c", StockoutCount: 10, PreemptCount: 5, LastStockoutAt: &expired, LastPreemptAt: &expired},
	}

	got := sortZonesByHealth(zones, health, now)
	want := []string{"z-c", "z-d", "z-b", "z-a"}
	if !slices.Equal(got, want) {
		t.Fatalf("sortZonesByHealth = %v，期望 %v", got, want)
	}
	if !slices.Equal(zones, []string{"z-a", "z-b", "z-c", "z-d"}) {
		t.Fatalf("sortZonesByHealth 不应修改输入切片：%v", zones)
	}
}

func TestController_SharedCacheDiskPoolRepoAffinityAndPoolCapEviction(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-pool-ctrl", true, 3)
	mkTpl := func(name string, cpu float64, cost float64, maxInst int) *CloudTemplate {
		t.Helper()
		return h.addTemplate(TemplateInput{
			ProviderID: prov.ID, Name: name, ScaleMode: ScaleModeAuto,
			Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
			CPU: cpu, MemoryBytes: int64(cpu) * 2 * testGiB, MaxJobs: 1,
			Spot: true, HourlyCostUSD: cost, MaxInstances: maxInst,
			CacheDiskEnabled: true, CacheDiskSizeGB: 80,
			ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
		})
	}
	tpl2C := mkTpl("linux-2c", 2, 0.05, 2)
	tpl8C := mkTpl("linux-8c", 8, 0.20, 2)

	// 1. 2C 模板为 repo 9001 建机并执行完任务终止 -> 释放回 idle 且回填 last_repo_id = 9001。
	job1 := h.addPendingJobForRepo(9001, "linux/amd64", workflow.ExecutorOCI, 2, 4)
	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 || created[0].Spec.TemplateID != tpl2C.ID {
		t.Fatalf("应由 2C 模板建机：%+v", created)
	}
	disk1, err := h.store.GetCacheDiskByName(ctx, created[0].Spec.CacheDisk.Name)
	if err != nil || disk1.ArchKey != "linux/amd64" {
		t.Fatalf("新建盘应写入 arch_key=linux/amd64：%+v err=%v", disk1, err)
	}
	r1 := h.enrollSimulatedRunner(created[0].Spec, 2, 4, 1)
	acq1 := r1.acquire()
	if len(acq1) != 1 || acq1[0].JobId != job1 {
		t.Fatalf("2C Runner 应领到 job %d，实际 %+v", job1, acq1)
	}
	r1.completeSuccess(acq1[0].Ref)
	r1.retire("idle")
	mustReconcile(t, h)

	disk1After, err := h.store.GetCacheDisk(ctx, disk1.ID)
	if err != nil || disk1After.State != CacheDiskIdle || disk1After.LastRepoID == nil || *disk1After.LastRepoID != 9001 {
		t.Fatalf("2C 终止释放盘后应回 idle 且回填 last_repo_id=9001：%+v err=%v", disk1After, err)
	}

	// 再预置一块更新的 repo 9002 空闲盘，验证 8C 为 repo 9001 扩容时仍优先命中 2C 留下的 repo 9001 亲和盘。
	h.Advance(time.Minute)
	disk9002 := h.seedIdleCacheDisk(prov.ID, tpl8C.ID, "kiln-cache-9002-new", "us-central1-a", 80, "pd-balanced", h.Now())
	h.exec(`UPDATE cloud_cache_disks SET last_repo_id=9002 WHERE id=$1`, disk9002.ID)

	job2 := h.addPendingJobForRepo(9001, "linux/amd64", workflow.ExecutorOCI, 8, 16)
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 || created[1].Spec.TemplateID != tpl8C.ID {
		t.Fatalf("应由 8C 模板建机：len=%d %+v", len(created), created)
	}
	assertReuseCacheDiskSpec(t, created[1].Spec, disk1After)

	// 2. 池上限淘汰：tpl2C(max=2) + tpl8C(max=2) 之和为 4，受 prov.MaxInstances=3 封顶；
	// 当前已有 1 块 attached (disk1) + 1 块 idle (disk9002)，再塞 2 块更老的 idle -> 总数 4 超 3，只淘汰最老 1 块 idle。
	old1 := h.seedIdleCacheDisk(prov.ID, tpl2C.ID, "kiln-cache-pool-old1", "us-central1-a", 80, "pd-balanced", h.Now().Add(-3*time.Hour))
	old2 := h.seedIdleCacheDisk(prov.ID, tpl8C.ID, "kiln-cache-pool-old2", "us-central1-a", 80, "pd-balanced", h.Now().Add(-2*time.Hour))
	mustReconcile(t, h)
	if got, _ := h.store.GetCacheDisk(ctx, old1.ID); got.State != CacheDiskDeleted {
		t.Fatalf("超出共享池上限的最老盘应被淘汰：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, old2.ID); got.State != CacheDiskIdle {
		t.Fatalf("在共享池上限 3 以内的盘应保留：%+v", got)
	}

	// 3. 停用创建者 tpl2C 的缓存盘后，只要同池 tpl8C 仍启用缓存盘，disk1 释放回 idle 仍兼容保留。
	if _, err := h.store.UpdateTemplateGuarded(ctx, tpl2C.ID, TemplateInput{
		ProviderID: prov.ID, Name: tpl2C.Name, ScaleMode: tpl2C.ScaleMode,
		Platforms: tpl2C.Platforms, Executors: tpl2C.Executors, CPU: tpl2C.CPU, MemoryBytes: tpl2C.MemoryBytes,
		MaxJobs: 1, Spot: true, HourlyCostUSD: tpl2C.HourlyCostUSD, MaxInstances: 2,
		CacheDiskEnabled: false, CacheDiskSizeGB: 0,
		ProviderConfig: tpl2C.ProviderConfig,
	}, false); err != nil {
		t.Fatal(err)
	}
	// 现在只有 tpl8C 启用缓存盘（max=2），释放 attached 实例后总数 3 裁剪至 2，disk1（最新）应保持 idle 而非因 tpl2C 停用被销毁。
	inst8C, err := h.store.GetInstanceByName(ctx, created[1].Spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	r2 := h.enrollSimulatedRunner(created[1].Spec, 8, 16, 1)
	acq2 := r2.acquire()
	if len(acq2) != 1 || acq2[0].JobId != job2 {
		t.Fatalf("8C Runner 应领到 job %d，实际 %+v", job2, acq2)
	}
	r2.completeSuccess(acq2[0].Ref)
	r2.retire("idle")
	h.Advance(time.Minute)
	mustReconcile(t, h)
	gotInst8C, _ := h.store.GetInstance(ctx, inst8C.ID)
	if gotInst8C.State != InstanceTerminated {
		t.Fatalf("8C 实例应已终止：%+v", gotInst8C)
	}
	if got, _ := h.store.GetCacheDisk(ctx, disk1.ID); got.State != CacheDiskIdle {
		t.Fatalf("同池 tpl8C 仍启用缓存盘时，disk1 释放应保持 idle：%+v", got)
	}
}

func TestController_ZoneHealthSortingAndPreemptRecording(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-zone-health", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-zh", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		Spot: true, HourlyCostUSD: 0.10, MaxInstances: 5,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a","us-central1-b","us-central1-c"]}`),
	})

	// 1. us-central1-a 缺货 -> 首轮自动回退至 us-central1-b 成功，同时记录 z-a stockout 与 z-b success。
	h.fake.SetStockoutZones("us-central1-a")
	_ = h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	created := h.fake.Created()
	if len(created) != 1 || created[0].Result.Zone != "us-central1-b" {
		t.Fatalf("首轮应回退到 us-central1-b 建机：%+v", created)
	}
	health, err := h.store.ListZoneHealth(ctx, prov.ID, tpl.ID)
	if err != nil {
		t.Fatal(err)
	}
	byZone := map[string]ZoneHealth{}
	for _, zh := range health {
		byZone[zh.Zone] = zh
	}
	if byZone["us-central1-a"].StockoutCount != 1 || byZone["us-central1-b"].SuccessCount != 1 {
		t.Fatalf("首轮后健康度统计不符：%+v", byZone)
	}

	// 2. 模拟该 us-central1-b 实例被 Spot 抢占终止 -> 记录 z-b preempt_count = 1（故障分 3 > z-a 缺货分 2 > z-c 0）。
	inst1, err := h.store.GetInstanceByName(ctx, created[0].Spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DrainInstanceAndRunner(ctx, inst1.ID, reasonPreempted); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	health, err = h.store.ListZoneHealth(ctx, prov.ID, tpl.ID)
	if err != nil {
		t.Fatal(err)
	}
	byZone = map[string]ZoneHealth{}
	for _, zh := range health {
		byZone[zh.Zone] = zh
	}
	if byZone["us-central1-b"].PreemptCount != 1 {
		t.Fatalf("抢占终止后应记录 us-central1-b preempt_count=1：%+v", byZone)
	}

	// 3. 解除缺货并再来一个任务：按健康分排序 CandidateZones 应为 [us-central1-c (0), us-central1-a (2), us-central1-b (3)]。
	h.fake.SetStockoutZones()
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 {
		t.Fatalf("期望第 2 次建机，实际 %d", len(created))
	}
	wantOrder := []string{"us-central1-c", "us-central1-a", "us-central1-b"}
	if !slices.Equal(created[1].Spec.CandidateZones, wantOrder) {
		t.Fatalf("第 2 次建机 CandidateZones = %v，期望 %v", created[1].Spec.CandidateZones, wantOrder)
	}
	if created[1].Result.Zone != "us-central1-c" {
		t.Fatalf("第 2 次建机应落在最健康可用区 us-central1-c，实际 %s", created[1].Result.Zone)
	}
}

func TestController_SpotPreemptedJobFallbackToOnDemand(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-spot-fb", true, 5)
	spotTpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-spot", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		Spot: true, HourlyCostUSD: 0.05, MaxInstances: 3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	onDemandTpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-ondemand", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		Spot: false, HourlyCostUSD: 0.25, MaxInstances: 1,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 写入一条已有 infra.preempted 历史 attempt 的 pending job。
	job1 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	var rid int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key) VALUES ('r-preempt-hist', '\x01') RETURNING id`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, error_class, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-preempt-1', 'infra_error', 'infra.preempted', now() - interval '2 minute', now() - interval '1 minute')`,
		job1, rid)

	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 || created[0].Spec.TemplateID != onDemandTpl.ID || created[0].Spec.Spot {
		t.Fatalf("被抢占任务存在可用按需模板时应强制回退按需模板 %d，实际 %+v", onDemandTpl.ID, created)
	}

	// 再来第二个同样有 infra.preempted 历史的 job：按需模板已达 MaxInstances=1 -> 允许回退 Spot 不饿死。
	job2 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, error_class, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-preempt-2', 'infra_error', 'infra.preempted', now() - interval '2 minute', now() - interval '1 minute')`,
		job2, rid)

	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 || created[1].Spec.TemplateID != spotTpl.ID || !created[1].Spec.Spot {
		t.Fatalf("按需模板满载时应允许回退 Spot 模板 %d 不饿死，实际 %+v", spotTpl.ID, created)
	}
}
