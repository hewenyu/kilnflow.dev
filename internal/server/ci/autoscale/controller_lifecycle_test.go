package autoscale

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/retention"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func assertRunnerRevokedAndArchived(t *testing.T, db *store.DB, runnerID int64) {
	t.Helper()
	var rState string
	var rDrain bool
	var archivedAt *time.Time
	if err := db.QueryRow(t.Context(), `SELECT r.state, r.drain, c.archived_at
		FROM runners r JOIN ci_runners c ON c.runner_id=r.id WHERE r.id=$1`, runnerID).
		Scan(&rState, &rDrain, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if rState != store.RunnerRevoked || !rDrain || archivedAt == nil {
		t.Fatalf("临时 Runner 应被吊销并归档：state=%s drain=%v archived=%v", rState, rDrain, archivedAt)
	}
}

func assertRetentionPurgesEphemeral(t *testing.T, h *controllerHarness, instID, runnerID, attID int64, runnerName string) {
	t.Helper()
	ctx := t.Context()
	h.exec(`UPDATE cloud_instances SET terminated_at = now() - interval '13 hours' WHERE id=$1`, instID)
	h.exec(`UPDATE ci_runners SET archived_at = now() - interval '13 hours' WHERE runner_id=$1`, runnerID)
	collector := retention.New(retention.Config{Retention: 12 * time.Hour}, retention.Deps{
		DB:      h.db,
		CAS:     h.cas,
		Logs:    h.logs,
		Log:     slog.New(slog.DiscardHandler),
		Purgers: []retention.Purger{h.store},
	})
	res, err := collector.Collect(ctx)
	if err != nil {
		t.Fatalf("retention.Collect 失败：%v", err)
	}
	if res.Domains["cloud_instances"] != 1 || res.Domains["ephemeral_runners"] != 1 {
		t.Fatalf("retention 应清理 1 条云实例与 1 条临时 Runner，实际 %+v", res.Domains)
	}
	if _, err := h.store.GetInstance(ctx, instID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("过期云实例应已清理，实际 err=%v", err)
	}
	var attRunnerID *int64
	var attRunnerName *string
	if err := h.db.QueryRow(ctx, `SELECT runner_id, runner_name FROM attempts WHERE id=$1`, attID).
		Scan(&attRunnerID, &attRunnerName); err != nil {
		t.Fatal(err)
	}
	if attRunnerID != nil || attRunnerName == nil || *attRunnerName != runnerName {
		t.Fatalf("历史 attempt 应保留回填后的 runner_name=%q，实际 id=%v name=%v", runnerName, attRunnerID, attRunnerName)
	}
	if afterUsage, err := h.store.ListMonthlyUsage(ctx, ""); err != nil || len(afterUsage) != 1 || afterUsage[0].Launches != 1 {
		t.Fatalf("retention 清理后月度用量表必须长期保留：%+v err=%v", afterUsage, err)
	}
}

func assertHardGapSpec(t *testing.T, spec cloud.CreateSpec) {
	t.Helper()
	if spec.EnrollToken == "" || spec.ServerURL == "" || !spec.Spot {
		t.Fatalf("CreateSpec 基本字段异常：%+v", spec)
	}
	if spec.IdleTimeoutSeconds != 600 || spec.FirstIdleTimeoutSeconds != 300 || spec.MaxLifetimeSeconds != 21600 {
		t.Fatalf("CreateSpec 超时参数异常：%+v", spec)
	}
}

func assertHardGapEnrollResp(t *testing.T, resp *runnerv1.EnrollResponse) {
	t.Helper()
	if !resp.Ephemeral || !resp.Spot {
		t.Fatalf("EnrollResponse 标记异常：%+v", resp)
	}
	if resp.IdleTimeoutSeconds != 600 || resp.FirstIdleTimeoutSeconds != 300 || resp.MaxLifetimeSeconds != 21600 {
		t.Fatalf("EnrollResponse 超时参数异常：%+v", resp)
	}
}

func assertMonthlyUsageIdempotent(t *testing.T, h *controllerHarness, instID int64, prov *CloudProvider, tpl *CloudTemplate) {
	t.Helper()
	ctx := t.Context()
	repAgain, err := h.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:   instID,
		ProviderKind: prov.Kind,
		ProviderName: prov.Name,
		TemplateName: tpl.Name,
	})
	if err != nil || repAgain {
		t.Fatalf("重复结算应返回 reported=false：rep=%v err=%v", repAgain, err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 {
		t.Fatalf("月度用量记录异常：usage=%+v err=%v", usage, err)
	}
	u := usage[0]
	if u.Launches != 1 || u.JobsExecuted != 1 || u.Failures != 0 || u.Preemptions != 0 {
		t.Fatalf("月度用量计数不符：%+v", u)
	}
	if u.RuntimeSeconds < 500 || u.EstimatedCostUSD <= 0 {
		t.Fatalf("月度用量时长或费用异常：%+v", u)
	}
}

func TestController_HardGapLifecycleAndRetentionPurge(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-main", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-8c16g-spot",
		ScaleMode:               ScaleModeMissingOnly,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     8,
		MemoryBytes:             16 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.36,
		MaxInstances:            3,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      21600,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 常驻机只有 4C8G，无法满足 8C16G 任务（构成硬缺口，零宽限立即扩容）。
	h.addPermanentRunner("perm-4c", "linux/amd64", 4, 8, 2)
	jobID := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 8, 16, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 扩容失败：%v", err)
	}
	created := h.fake.Created()
	if len(created) != 1 {
		t.Fatalf("应创建 1 台 8C16G 实例，实际 %d 台", len(created))
	}
	spec := created[0].Spec
	assertHardGapSpec(t, spec)

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceBooting || inst.TriggerReason != TriggerMissing || inst.Zone != "us-central1-a" {
		t.Fatalf("实例创建后状态异常：inst=%+v err=%v", inst, err)
	}

	sr := h.enrollSimulatedRunner(spec, 8, 16, 1)
	assertHardGapEnrollResp(t, sr.enroll)
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceOnline || inst.RunnerID == nil || *inst.RunnerID != sr.id {
		t.Fatalf("Enroll 后实例应转为 online：inst=%+v err=%v", inst, err)
	}

	jobs := sr.acquire()
	if len(jobs) != 1 || jobs[0].JobId != jobID {
		t.Fatalf("临时 Runner 应领取 8C16G job %d，实际 %+v", jobID, jobs)
	}
	attID := jobs[0].Ref.AttemptId
	sr.completeSuccess(jobs[0].Ref)
	sr.retire("idle")

	h.Advance(10 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 回收失败：%v", err)
	}
	if got := h.fake.Instances(); len(got) != 0 {
		t.Fatalf("远端云实例应已销毁，残留 %+v", got)
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || !inst.BilledReported || inst.JobsExecuted != 1 || inst.TerminationReason != "idle" {
		t.Fatalf("回收后实例状态异常：inst=%+v err=%v", inst, err)
	}
	assertRunnerRevokedAndArchived(t, h.db, sr.id)
	assertMonthlyUsageIdempotent(t, h, inst.ID, prov, tpl)
	assertRetentionPurgesEphemeral(t, h, inst.ID, sr.id, attID, sr.name)
}

func TestController_DrainingWaitsForRunningJobAndRetriesDelete(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-retry", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-retry",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	// 仍在执行非抢占 job 时进入 draining，控制器不应提前删除 VM。
	sr.retire("max_lifetime")
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("仍有运行中 job 时不应销毁 draining 实例，当前远端实例数=%d", len(h.fake.Instances()))
	}

	// job 完成后遇到一次云端删除失败：实例保持 deleting 并记录错误，下一轮重试成功并结算。
	sr.completeSuccess(jobs[0].Ref)
	h.fake.SetFailDelete(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "临时网络故障"})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceDeleting || inst.LastError == "" {
		t.Fatalf("删除失败后应保留 deleting 并记录 last_error：%+v err=%v", inst, err)
	}

	h.fake.SetFailDelete(nil)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || !inst.BilledReported {
		t.Fatalf("重试删除后应完成终态结算：%+v err=%v", inst, err)
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("远端实例应已删除，残留 %+v", h.fake.Instances())
	}

	// 从未在云端创建的 creating 实例超时后应直接终态结算，不调用 DeleteInstance。
	delBefore := h.fake.Counts().Delete
	stuck, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-never-created", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '15 minutes' WHERE id=$1`, stuck.ID)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.Counts().Delete != delBefore {
		t.Fatalf("无 zone/provider_ref 的 creating 实例不应调用 DeleteInstance：before=%d after=%d", delBefore, h.fake.Counts().Delete)
	}
	gotStuck, err := h.store.GetInstance(ctx, stuck.ID)
	if err != nil || gotStuck.State != InstanceTerminated || gotStuck.TerminationReason != "boot_timeout" || !gotStuck.BilledReported {
		t.Fatalf("超时 creating 实例状态异常：%+v err=%v", gotStuck, err)
	}
}

func TestController_FirstIdleAndPreemptionAccounting(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-spot", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-4c-spot",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.18,
		MaxInstances:            4,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      21600,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 场景 1：白跑退役（first_idle，未执行任何 job）。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec1 := h.fake.Created()[0].Spec
	sr1 := h.enrollSimulatedRunner(spec1, 4, 8, 1)
	sr1.retire("first_idle")
	h.Advance(5 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst1, err := h.store.GetInstanceByName(ctx, spec1.Name)
	if err != nil || inst1.State != InstanceTerminated || inst1.TerminationReason != "first_idle" || inst1.JobsExecuted != 0 {
		t.Fatalf("白跑实例终态异常：%+v err=%v", inst1, err)
	}

	// 场景 2：Spot 抢占（Complete 上报 infra.preempted 后即使 Retire 传 idle 也保留 preempted 并计入抢占次数）。
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec2 := h.fake.Created()[1].Spec
	sr2 := h.enrollSimulatedRunner(spec2, 4, 8, 1)
	jobs := sr2.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr2.completePreempted(jobs[0].Ref)
	sr2.retire("idle")
	h.Advance(2 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst2, err := h.store.GetInstanceByName(ctx, spec2.Name)
	if err != nil || inst2.State != InstanceTerminated || inst2.TerminationReason != "preempted" || inst2.JobsExecuted != 1 {
		t.Fatalf("抢占实例终态异常：%+v err=%v", inst2, err)
	}

	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 {
		t.Fatalf("月度用量记录异常：%+v err=%v", usage, err)
	}
	if usage[0].TemplateName != tpl.Name || usage[0].Launches != 2 || usage[0].Preemptions != 1 || usage[0].JobsExecuted != 1 {
		t.Fatalf("白跑+抢占月度统计不符：%+v", usage[0])
	}
}

func TestController_SwitchesOffStillReclaimExistingVMs(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-toggle", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:         prov.ID,
		Name:               "linux-toggle",
		ScaleMode:          ScaleModeAuto,
		Platforms:          []string{"linux/amd64"},
		Executors:          []string{"oci"},
		CPU:                4,
		MemoryBytes:        8 * testGiB,
		MaxJobs:            1,
		Spot:               true,
		HourlyCostUSD:      0.20,
		MaxInstances:       5,
		IdleTimeoutSeconds: 600,
		MaxLifetimeSeconds: 1800,
		ProviderConfig:     json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 准备 4 台需要回收的实例：draining、boot_timeout、max_lifetime、offline>15m。
	seedVM := func(name string, state InstanceState) *CloudInstance {
		inst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, Name: name, Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.fake.SeedInstance(cloud.RemoteInstance{Name: name, Zone: "us-central1-a"})
		if err := h.store.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/"+name); err != nil {
			t.Fatal(err)
		}
		switch state {
		case InstanceDraining:
			if err := h.store.DrainInstanceAndRunner(ctx, inst.ID, "idle"); err != nil {
				t.Fatal(err)
			}
		case InstanceOnline:
			var runnerID int64
			if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, kind, public_key, state, last_seen_at)
				VALUES ($1, 'ci', '\x01', 'active', now()) RETURNING id`, name).Scan(&runnerID); err != nil {
				t.Fatal(err)
			}
			h.exec(`INSERT INTO ci_runners (runner_id, ephemeral, spot, cloud_instance_id) VALUES ($1, true, true, $2)`, runnerID, inst.ID)
			h.exec(`UPDATE cloud_instances SET state='online', runner_id=$2, booted_at=coalesce(booted_at, now()) WHERE id=$1`, inst.ID, runnerID)
		}
		return inst
	}

	drainingInst := seedVM("vm-draining", InstanceDraining)
	bootTimeoutInst := seedVM("vm-boot-timeout", InstanceBooting)
	maxLifeInst := seedVM("vm-max-life", InstanceOnline)
	offlineInst := seedVM("vm-offline", InstanceOnline)

	// 让 bootTimeoutInst 超时 15m、maxLifeInst 超出 max_lifetime(30m)、offlineInst 失联 20m。
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '15 minutes' WHERE id=$1`, bootTimeoutInst.ID)
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '40 minutes', booted_at = now() - interval '40 minutes' WHERE id=$1`, maxLifeInst.ID)
	h.exec(`UPDATE runners SET last_seen_at = now() - interval '20 minutes' WHERE name='vm-offline'`)

	// 全局开关关闭 + 存在排队任务：绝不扩容，但 4 台实例全部回收销毁。
	if err := h.store.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Created()) != 0 {
		t.Fatalf("全局开关关闭时不应创建新实例，实际 %d", len(h.fake.Created()))
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("全局开关关闭时仍应销毁全部过期/draining 实例，残留 %+v", h.fake.Instances())
	}
	for id, wantReason := range map[int64]string{
		drainingInst.ID:    "idle",
		bootTimeoutInst.ID: "boot_timeout",
		maxLifeInst.ID:     "max_lifetime",
		offlineInst.ID:     "idle",
	} {
		got, err := h.store.GetInstance(ctx, id)
		if err != nil || got.State != InstanceTerminated || got.TerminationReason != wantReason {
			t.Fatalf("实例 %d 终态异常：got=%+v wantReason=%q err=%v", id, got, wantReason, err)
		}
	}

	// 全局开关开启但 Provider 停用：仍不扩容，且能继续销毁该 Provider 下的既有 draining 实例。
	disabledProvInst := seedVM("vm-disabled-prov", InstanceDraining)
	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetProviderEnabled(ctx, prov.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Created()) != 0 {
		t.Fatalf("Provider 停用时不应创建新实例，实际 %d", len(h.fake.Created()))
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("Provider 停用时仍应销毁既有 draining 实例，残留 %+v", h.fake.Instances())
	}
	got, err := h.store.GetInstance(ctx, disabledProvInst.ID)
	if err != nil || got.State != InstanceTerminated {
		t.Fatalf("停用 Provider 的实例应已销毁：%+v err=%v", got, err)
	}
}

func TestController_AdvisoryLockAndRunLoop(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t, func(cfg *ControllerConfig) {
		cfg.Interval = time.Hour
	})
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-lock", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-lock",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	// 另一连接持有同名 advisory lock 时，ReconcileOnce 应直接跳过且不报错。
	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	unlock, locked, err := store.TryAdvisoryLock(ctx, conn, autoscaleLockKey)
	if err != nil || !locked {
		t.Fatalf("测试获取 advisory lock 失败：locked=%v err=%v", locked, err)
	}
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("锁被占用时 ReconcileOnce 不应报错：%v", err)
	}
	if len(h.fake.Created()) != 0 {
		t.Fatal("锁被占用时不应执行扩容")
	}
	if err := unlock(ctx); err != nil {
		t.Fatal(err)
	}

	// 启动事件驱动 Run 循环，由 hub.All() 唤醒并完成扩容，ctx 取消后干净退出。
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ctrl.Run(runCtx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for len(h.fake.Created()) == 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Run 循环未在 5 秒内完成扩容")
		}
		h.hub.All()
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 Run 未退出")
	}
}

func TestController_MaxLifetimeDrainsRunningJobBeforeDelete(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-maxlife", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:         prov.ID,
		Name:               "linux-maxlife",
		ScaleMode:          ScaleModeAuto,
		Platforms:          []string{"linux/amd64"},
		Executors:          []string{"oci"},
		CPU:                4,
		MemoryBytes:        8 * testGiB,
		MaxJobs:            1,
		MaxInstances:       2,
		MaxLifetimeSeconds: 1800,
		ProviderConfig:     json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	// 运行中达到 max_lifetime：应先转 draining 并通知 Runner 排空，绝不能直接销毁运行中 VM。
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '40 minutes', booted_at = now() - interval '40 minutes' WHERE name=$1`, spec.Name)
	woke := h.hub.JobsChanged()
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-woke:
	default:
		t.Fatal("max_lifetime 触发排空时应调用 hub.All 唤醒 Acquire")
	}
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("存在运行中任务时不应强杀 VM，当前远端实例数=%d", len(h.fake.Instances()))
	}
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceDraining || inst.TerminationReason != "max_lifetime" {
		t.Fatalf("应先转为 draining/max_lifetime，实际 %+v err=%v", inst, err)
	}
	var drain bool
	if err := h.db.QueryRow(ctx, `SELECT drain FROM runners WHERE id=$1`, sr.id).Scan(&drain); err != nil || !drain {
		t.Fatalf("排空时应同步置 runners.drain=true：drain=%v err=%v", drain, err)
	}

	// 下发 Terminate 指令后 Runner 完成任务并上报 Retire("idle")：不应覆盖原有 max_lifetime 原因。
	sr.completeSuccess(jobs[0].Ref)
	sr.retire("idle")
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("任务结束后应销毁排空完成的 VM，残留 %+v", h.fake.Instances())
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || inst.TerminationReason != "max_lifetime" || !inst.BilledReported {
		t.Fatalf("排空销毁后应保留 max_lifetime 原因并完成结算：%+v err=%v", inst, err)
	}
}

func TestController_FailedAndTerminatedInvalidateEnrollToken(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-token", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-token",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 场景 1：CreateInstance 返回瞬时错误 -> 实例置 failed 且绑定注册令牌立即作废，防止僵尸 VM 事后注册。
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "请求超时"})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	recent, err := h.store.ListRecentInstances(ctx, 10)
	if err != nil || len(recent) != 1 || recent[0].State != InstanceFailed {
		t.Fatalf("应记录 1 条 failed 实例：%+v err=%v", recent, err)
	}
	var unusedCount int
	if err := h.db.QueryRow(ctx, `SELECT count(*) FROM enrollment_tokens WHERE cloud_instance_id=$1 AND used_at IS NULL`, recent[0].ID).Scan(&unusedCount); err != nil || unusedCount != 0 {
		t.Fatalf("failed 实例的绑定令牌应已作废，未用数=%d err=%v", unusedCount, err)
	}

	// 场景 2：boot_timeout 经 FinalizeTerminatedInstance 终止时同步作废绑定令牌，事后 Enroll 被拒绝。
	h.fake.SetFailCreate(nil)
	stuck, rawTok, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-timeout-tok", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '15 minutes' WHERE id=$1`, stuck.ID)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Enroll(ctx, connect.NewRequest(&runnerv1.EnrollRequest{
		Token: rawTok, Name: "vm-timeout-tok", PublicKey: pub,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("已终止实例的令牌应无法再 Enroll，实际 err=%v", err)
	}
}

func TestController_EnrollTokenTTLMatchesBootTimeout(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t, func(c *ControllerConfig) {
		c.BootTimeout = 20 * time.Minute
	})
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-ttl", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "win-slow-boot",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"windows/amd64"},
		Executors:      []string{"host"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		MaxInstances:   2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("windows/amd64", workflow.ExecutorHost, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}

	var exp time.Time
	if err := h.db.QueryRow(ctx, `SELECT expires_at FROM enrollment_tokens ORDER BY id DESC LIMIT 1`).Scan(&exp); err != nil {
		t.Fatal(err)
	}
	remain := time.Until(exp)
	if remain < 22*time.Minute {
		t.Fatalf("注册令牌有效期应 >= BootTimeout(20m)+3m，实际剩余 %s", remain)
	}
}
