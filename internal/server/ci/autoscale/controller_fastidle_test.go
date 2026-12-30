package autoscale

import (
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestController_OnlinePreemptedWithoutRetireReclaimsImmediately(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-preempt", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-preempt-2j",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        2,
		Spot:           true,
		HourlyCostUSD:  0.20,
		MaxInstances:   2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 2, 4, false)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 2, 4, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 2)

	req := connect.NewRequest(&runnerv1.AcquireRequest{State: sr.state, MaxJobs: 2, RequestId: "acq-two"})
	req.Header().Set("Authorization", "Bearer "+sr.token)
	resp, err := h.client.Acquire(ctx, req)
	if err != nil || len(resp.Msg.Jobs) != 2 {
		t.Fatalf("应领到 2 个并发 job：len=%d err=%v", len(resp.Msg.Jobs), err)
	}

	hasRemote := func(name string) bool {
		for _, inst := range h.fake.Instances() {
			if inst.Name == name {
				return true
			}
		}
		return false
	}

	// 第 1 个 job 上报 infra.preempted，第 2 个仍在刷盘：Runner 置 drain 且不提前销毁。
	sr.completePreempted(resp.Msg.Jobs[0].Ref)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasRemote(spec.Name) {
		t.Fatalf("仍有第 2 个运行中 job 时不应销毁 online 实例 %s", spec.Name)
	}

	// 第 2 个 job 也完成上报 infra.preempted，但 VM 断电未能调用 Retire：控制器应立即回收（无需等 15 分钟）。
	sr.completePreempted(resp.Msg.Jobs[1].Ref)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if hasRemote(spec.Name) {
		t.Fatalf("所有任务结束后 online+preempted 实例 %s 应立即销毁", spec.Name)
	}
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceTerminated || inst.TerminationReason != "preempted" || inst.JobsExecuted != 2 {
		t.Fatalf("抢占回收终态异常：%+v err=%v", inst, err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 || usage[0].Preemptions != 1 || usage[0].JobsExecuted != 2 {
		t.Fatalf("抢占统计异常：%+v err=%v", usage, err)
	}
}

func TestStore_MarkInstanceDeletingProtectsExistingReason(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-reason-guard", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "ref"); err != nil {
		t.Fatal(err)
	}
	if err := s.DrainInstanceAndRunner(ctx, inst.ID, "max_lifetime"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceDeleting(ctx, inst.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInstance(ctx, inst.ID)
	if err != nil || got.TerminationReason != "max_lifetime" {
		t.Fatalf("MarkInstanceDeleting 不应以 idle 覆盖已有 max_lifetime：%+v err=%v", got, err)
	}
	if err := s.MarkInstanceDeleting(ctx, inst.ID, "preempted"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceDeleting(ctx, inst.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetInstance(ctx, inst.ID)
	if err != nil || got.TerminationReason != "preempted" {
		t.Fatalf("MarkInstanceDeleting 应保护 preempted 不被后续原因覆盖：%+v err=%v", got, err)
	}
}

func TestController_FirstIdleOfflineFallbackReclaim(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-first-idle", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-short-first-idle",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            4,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 60,
		FastIdleTimeoutSeconds:  0,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	seedOnline := func(name string, jobsExecuted int, silentAgo string) *CloudInstance {
		inst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, Name: name, Spot: true, TriggerReason: TriggerMissing,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.fake.SeedInstance(cloud.RemoteInstance{Name: name, Zone: "us-central1-a"})
		if err := h.store.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/"+name); err != nil {
			t.Fatal(err)
		}
		var runnerID int64
		if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, kind, public_key, state, last_seen_at)
			VALUES ($1, 'ci', '\x01', 'active', now() - $2::interval) RETURNING id`, name, silentAgo).Scan(&runnerID); err != nil {
			t.Fatal(err)
		}
		h.exec(`INSERT INTO ci_runners (runner_id, ephemeral, spot, cloud_instance_id) VALUES ($1, true, true, $2)`, runnerID, inst.ID)
		h.exec(`UPDATE cloud_instances SET state='online', runner_id=$2, jobs_executed=$3, booted_at=now() - $4::interval WHERE id=$1`,
			inst.ID, runnerID, jobsExecuted, silentAgo)
		return inst
	}

	// first_idle=60s -> 兜底上限 max(60s+2m, 5m) = 5m：未接单且失联 6m 应回收（不必干等 15m）；
	// 已执行过 job 且失联 6m 走 idle_timeout 兜底（15m），不应提前回收。
	firstIdleStale := seedOnline("vm-first-idle-stale", 0, "6 minutes")
	afterJobAlive := seedOnline("vm-after-job-alive", 1, "6 minutes")

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotFirst, err := h.store.GetInstance(ctx, firstIdleStale.ID)
	if err != nil || gotFirst.State != InstanceTerminated {
		t.Fatalf("未接单失联 6m 应按 first_idle_timeout_seconds 兜底回收，实际 %+v err=%v", gotFirst, err)
	}
	gotAfter, err := h.store.GetInstance(ctx, afterJobAlive.ID)
	if err != nil || gotAfter.State != InstanceOnline {
		t.Fatalf("已执行过 job 且仅失联 6m 不应被提前回收，实际 %+v err=%v", gotAfter, err)
	}
}

func TestController_FastIdleEmptyQueueDrainsThenDeletesAndReleasesCacheDisk(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-a", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-disk",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.20,
		MaxInstances:            3,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		MaxLifetimeSeconds:      21600,
		CacheDiskEnabled:        true,
		CacheDiskSizeGB:         60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.CacheDiskID == nil {
		t.Fatalf("实例应已上线并绑定缓存盘：%+v err=%v", inst, err)
	}
	diskID := *inst.CacheDiskID

	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr.completeSuccess(jobs[0].Ref)

	// 固定时间戳，精准验证阈值边界：59s 不回收，60s 触发 draining。
	baseTime := h.Now()
	h.exec(`UPDATE cloud_instances SET created_at=$2, booted_at=$2 WHERE id=$1`, inst.ID, baseTime)
	h.exec(`UPDATE attempts SET finished_at=$2 WHERE runner_id=$1`, sr.id, baseTime)

	h.Advance(59 * time.Second)
	mustReconcile(t, h)
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceOnline {
		t.Fatalf("未满 60s 不应触发快速回收：%+v err=%v", inst, err)
	}

	h.Advance(1 * time.Second)
	woke := h.hub.JobsChanged()
	mustReconcile(t, h)
	select {
	case <-woke:
	default:
		t.Fatal("快速空闲回收进入 draining 时应调用 hub.All 唤醒长轮询")
	}

	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceDraining || inst.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("满 60s 应进入 draining/queue_empty_idle：%+v err=%v", inst, err)
	}
	var drain bool
	if err := h.db.QueryRow(ctx, `SELECT drain FROM runners WHERE id=$1`, sr.id).Scan(&drain); err != nil || !drain {
		t.Fatalf("排空时应置 runners.drain=true：drain=%v err=%v", drain, err)
	}
	acqResp := sr.acquireResp()
	if len(acqResp.Jobs) != 0 || !acqResp.Directives.GetTerminate() || !acqResp.Directives.GetDrain() {
		t.Fatalf("长轮询应立即收到 Terminate=true 与 Drain=true：%+v", acqResp)
	}
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("首轮进入 draining 不应立即删除云端 VM，实际 %d", len(h.fake.Instances()))
	}

	mustReconcile(t, h)
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("下轮应销毁排空完成的 VM，残留 %+v", h.fake.Instances())
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || inst.TerminationReason != reasonQueueEmptyIdle || !inst.BilledReported {
		t.Fatalf("销毁后应保留 queue_empty_idle 原因并完成结算：%+v err=%v", inst, err)
	}
	disk, err := h.store.GetCacheDisk(ctx, diskID)
	if err != nil || disk.State != CacheDiskIdle || disk.AttachedInstanceID != nil {
		t.Fatalf("销毁后缓存盘应释放回 idle：%+v err=%v", disk, err)
	}
}

func TestController_FastIdleRespectsPendingAndWaitingDAGDemand(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-dag", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-dag",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            3,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	seedJob := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 || jobs[0].JobId != seedJob {
		t.Fatalf("应领到初始 job=%d，实际 %+v", seedJob, jobs)
	}
	sr.completeSuccess(jobs[0].Ref)

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 关闭全局扩容，避免后续添加异平台/匹配任务干扰本测试对回收决策的观察。
	if err := h.store.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	h.Advance(2 * time.Minute)

	// (b) 存在匹配的 pending 任务：不触发快速回收。
	pendingID := h.addJobWithState(store.RunActive, store.JobPending, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("存在匹配 pending 任务时不应快速回收：%+v", got)
	}
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, pendingID)

	// (c) 存在同平台活跃 run 的 waiting 下游任务：不触发快速回收。
	waitingID := h.addJobWithState(store.RunActive, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("存在同平台活跃 run 的 waiting 下游任务时不应快速回收：%+v", got)
	}
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, waitingID)

	// (d) 仅存在异平台、非 active run、或 Spot 不可接（effects=true）/规格超限任务：照常快速回收。
	h.addJobWithState(store.RunActive, store.JobWaiting, "windows/amd64", workflow.ExecutorHost, 4, 8, false)
	h.addJobWithState(store.RunCancelled, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addJobWithState(store.RunSucceeded, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addJobWithState(store.RunActive, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, true)
	h.addJobWithState(store.RunActive, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 8, 16, false)

	mustReconcile(t, h)
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceDraining || got.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("仅存在异平台/非 active run/不兼容任务时应触发快速回收：%+v err=%v", got, err)
	}
}

func TestController_FastIdleResetsTimerOnAttemptFinishedAt(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-reset", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-reset",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            2,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 将 created_at 与 booted_at 回拨到 10 分钟前，然后完成任务刷新 attempts.finished_at。
	h.exec(`UPDATE cloud_instances SET created_at=$2, booted_at=$2 WHERE id=$1`, inst.ID, h.Now().Add(-10*time.Minute))
	sr.completeSuccess(jobs[0].Ref)

	h.Advance(30 * time.Second)
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("任务刚完成 30s 不应按 10m 前的 booted_at 误回收：%+v", got)
	}

	h.Advance(35 * time.Second)
	mustReconcile(t, h)
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceDraining || got.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("距 attempts.finished_at 满 65s 后应触发快速回收：%+v err=%v", got, err)
	}
}

func TestController_FastIdleDrainingWithConcurrentRunningJobWaitsBeforeDelete(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-race", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-race",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            2,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟并发窗口：Runner 刚领到任务（running=1）的同时控制器将其置为 draining(queue_empty_idle)。
	if err := h.store.DrainInstanceAndRunner(ctx, inst.ID, reasonQueueEmptyIdle); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("draining 且仍有运行中任务时绝不可强杀 VM，当前远端实例数=%d", len(h.fake.Instances()))
	}
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceDraining {
		t.Fatalf("运行中任务未结束时实例应保持 draining：%+v", got)
	}

	sr.completeSuccess(jobs[0].Ref)
	mustReconcile(t, h)
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("任务结束后应立即销毁 draining VM，残留 %+v", h.fake.Instances())
	}
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceTerminated || got.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("销毁后终态与原因异常：%+v err=%v", got, err)
	}
}

func TestController_FastIdleDisabledWhenZeroKeepsOfflineFallback(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-off", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-off",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            2,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  0,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr.completeSuccess(jobs[0].Ref)

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 队列已空、空闲已超 5 分钟，但心跳新鲜且 fast_idle_timeout_seconds=0 -> 不触发快速回收。
	h.Advance(5 * time.Minute)
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, sr.id, h.Now())
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("fast_idle_timeout_seconds=0 时在线空闲实例不应被快速回收：%+v", got)
	}

	// 心跳失联超过 15m 离线兜底后仍正常回收。
	h.Advance(16 * time.Minute)
	mustReconcile(t, h)
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceTerminated || got.TerminationReason != reasonIdle {
		t.Fatalf("超过 15m 离线兜底时应按 idle 回收：%+v err=%v", got, err)
	}
}
