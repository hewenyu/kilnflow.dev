package autoscale

import (
	"slices"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestPlanScalePolicyAndSmartReuse(t *testing.T) {
	t.Parallel()
	now := testNow()

	if rem := (RunningJobEstimate{RunnerID: 1, Elapsed: 150 * time.Second, EstimatedTotal: 120 * time.Second}).Remaining(); rem != 0 {
		t.Fatalf("Elapsed > EstimatedTotal 时 Remaining() 应为 0，实际 %s", rem)
	}
	if rem := (RunningJobEstimate{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 0}).Remaining(); rem != 0 {
		t.Fatalf("EstimatedTotal <= 0 时 Remaining() 应为 0，实际 %s", rem)
	}

	busyLinuxPerm := func(id int64) RunnerSnapshot {
		r := linuxPerm(id, 4, 8, 1)
		r.Running = 1
		r.Used["oci"] = store.Resources{CPU: 4, Memory: 8 * testGiB}
		return r
	}
	busyWinPerm := func(id int64) RunnerSnapshot {
		return RunnerSnapshot{
			ID:        id,
			Name:      "perm-win",
			Pool:      store.DefaultPool,
			Online:    true,
			Platforms: []string{"windows/amd64"},
			Executors: []string{"host", workflow.CapMSVC},
			Cap: &store.RunnerCapacity{
				Machine: store.Resources{CPU: 4, Memory: 16 * testGiB},
				MaxJobs: 1,
			},
			Used:    map[string]store.Resources{"host": {CPU: 4, Memory: 16 * testGiB}},
			Running: 1,
		}
	}

	autoTpl := linuxTemplate(10, 1, "linux-auto", 4, 8, 1, false, 0.20)
	autoTpl.EstimatedBoot = 60 * time.Second
	fastBootTpl := autoTpl
	fastBootTpl.EstimatedBoot = 30 * time.Second

	runPlanCases(t, []planCase{
		{
			name: "balanced 命中复用窗口抑制（剩余时间 <= boot + slack）",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 30 * time.Second, EstimatedTotal: 120 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 101, RepoID: 1, RunID: 1,
					QueuedAt:          now.Add(-2 * time.Minute),
					EstimatedDuration: 180 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 101, "已有兼容机器预计 1m30s 内空闲，并行加开 linux-auto 仅缩短整批完工 30s")
			},
		},
		{
			name: "balanced 剩余时间过长且非短任务时照常并行扩容",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 20 * time.Second, EstimatedTotal: 320 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 102, RepoID: 1, RunID: 1,
					QueuedAt:          now.Add(-2 * time.Minute),
					EstimatedDuration: 240 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, autoTpl.ID, 1, TriggerOverflow, []int64{102})
			},
		},
		{
			name: "在途任务缺历史样本时按默认兜底时长纳入时间轴复用评估",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 0},
				},
				PendingJobs: []PendingJob{{
					ID: 103, RepoID: 1, RunID: 1,
					QueuedAt: now.Add(-3 * time.Minute),
					Req:      testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 103, "已有兼容机器预计 1m50s 内空闲")
				if out.SerialReuseCount != 1 {
					t.Fatalf("期望 SerialReuseCount=1，实际 %d", out.SerialReuseCount)
				}
			},
		},
		{
			name: "短任务并行省时不足策略阈值时优先复用",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{fastBootTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 120 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 104, RepoID: 1, RunID: 1,
					QueuedAt:          now.Add(-2 * time.Minute),
					EstimatedDuration: 45 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 104, "已有兼容机器预计 1m50s 内空闲，并行加开 linux-auto 仅缩短整批完工 45s")
			},
		},
		{
			name: "同条件下非短任务不触发规则二并照常扩容",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{fastBootTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 120 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 105, RepoID: 1, RunID: 1,
					QueuedAt:          now.Add(-2 * time.Minute),
					EstimatedDuration: 90 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, fastBootTpl.ID, 1, TriggerOverflow, []int64{105})
			},
		},
		{
			name: "多机器取兼容最小剩余且单机多在途任务取最大剩余",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1), busyLinuxPerm(2), busyWinPerm(3)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 40 * time.Second},
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 400 * time.Second},
					{RunnerID: 2, Elapsed: 20 * time.Second, EstimatedTotal: 100 * time.Second},
					{RunnerID: 3, Elapsed: 5 * time.Second, EstimatedTotal: 10 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 106, RepoID: 1, RunID: 1,
					QueuedAt: now.Add(-2 * time.Minute),
					Req:      testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 106, "已有兼容机器预计 1m20s 内空闲")
			},
		},
		{
			name: "不兼容平台忙机器不抑制当前任务扩容",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1), busyWinPerm(2)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 500 * time.Second},
					{RunnerID: 2, Elapsed: 5 * time.Second, EstimatedTotal: 10 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 107, RepoID: 1, RunID: 1,
					QueuedAt:          now.Add(-3 * time.Minute),
					EstimatedDuration: 300 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, autoTpl.ID, 1, TriggerOverflow, []int64{107})
			},
		},
		{
			name: "Spot 忙机器不能接 effects 任务，不抑制按需扩容",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners: []RunnerSnapshot{
					busyLinuxPerm(1),
					func() RunnerSnapshot {
						r := busyLinuxPerm(2)
						r.Ephemeral = true
						r.Spot = true
						return r
					}(),
				},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 10 * time.Second, EstimatedTotal: 500 * time.Second},
					{RunnerID: 2, Elapsed: 10 * time.Second, EstimatedTotal: 20 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 108, RepoID: 1, RunID: 1,
					QueuedAt:          now.Add(-3 * time.Minute),
					EstimatedDuration: 300 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8, withCap(scheduler.CapEffects)),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, autoTpl.ID, 1, TriggerOverflow, []int64{108})
			},
		},
		{
			name: "frugal 策略下 gapMissing 无兼容机时零等待立即扩容，已有即将空闲的兼容临时机时避免盲目双开",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{winTemplate(20, 1, "win-4c", false, 0.35)},
				Runners: []RunnerSnapshot{
					busyLinuxPerm(1),
					func() RunnerSnapshot {
						r := busyWinPerm(2)
						r.Name = "eph-win"
						r.Ephemeral = true
						return r
					}(),
				},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 55 * time.Second, EstimatedTotal: 60 * time.Second},
					{RunnerID: 2, Elapsed: 55 * time.Second, EstimatedTotal: 60 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 109, RepoID: 1, RunID: 1,
					QueuedAt:          now,
					EstimatedDuration: 30 * time.Second,
					Req:               testReq("windows/amd64", workflow.ExecutorHost, 4, 8, withCap(workflow.CapMSVC)),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 109, "已有兼容机器预计 5s 内空闲，并行加开 win-4c 无法缩短整批完工时间")
			},
		},
		{
			name: "fast 策略零宽限且省时达标时立刻并行扩容，无法省时仍不盲目加机",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyFast,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, Elapsed: 20 * time.Second, EstimatedTotal: 120 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 110, RepoID: 1, RunID: 1,
					QueuedAt:          now,
					EstimatedDuration: 60 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, autoTpl.ID, 1, TriggerOverflow, []int64{110})
				if out.Actions[0].DecisionKind != DecisionParallel || out.Actions[0].SavedSeconds <= 0 {
					t.Fatalf("期望并行加速决策与正省时，实际 %+v", out.Actions[0])
				}
			},
		},
		{
			name: "frugal 策略将溢出宽限期缩放为 2 倍",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{autoTpl},
				Runners:            []RunnerSnapshot{busyLinuxPerm(1)},
				PendingJobs: []PendingJob{{
					ID: 111, RepoID: 1, RunID: 1,
					QueuedAt: now.Add(-90 * time.Second),
					Req:      testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 111, "排队时间未满宽限期（还需 30s）")
			},
		},
	})
}

func TestPlanNominalTierMatchingAndStrictEscalation(t *testing.T) {
	t.Parallel()
	now := testNow()
	real78 := 78 * testGiB / 10

	tier := func(id int64, name string, cpu float64, memGiB int64, cost float64) TemplateSnapshot {
		tpl := linuxTemplate(id, 1, name, cpu, memGiB, 1, true, cost)
		tpl.NominalCapacity = true
		return tpl
	}
	t2c4g := tier(21, "linux-2c4g", 2, 4, 0.05)
	t4c8g := tier(22, "linux-4c8g", 4, 8, 0.10)
	t8c16g := tier(23, "linux-8c16g", 8, 16, 0.20)
	tiers := []TemplateSnapshot{t2c4g, t4c8g, t8c16g}

	strictReq := func(cpu float64, memGiB int64, strict bool) scheduler.Requirements {
		r := testReq("linux/amd64", workflow.ExecutorOCI, cpu, memGiB)
		r.StrictResources = strict
		return r
	}

	runPlanCases(t, []planCase{
		{
			name: "2C4G 套餐边界命中 2C4G",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers:   []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:   tiers,
				PendingJobs: []PendingJob{{ID: 1, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(2, 4, false)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t2c4g.ID, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "4C8G 套餐请求命中 4C8G 而非升档 8C16G",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers:   []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:   tiers,
				PendingJobs: []PendingJob{{ID: 2, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 8, false)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t4c8g.ID, 1, TriggerMissing, []int64{2})
			},
		},
		{
			name: "超出 4C8G 档位（4C9G 或 6C8G）自动升档 8C16G",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers: []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates: tiers,
				PendingJobs: []PendingJob{
					{ID: 3, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 9, false)},
					{ID: 4, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(6, 8, false)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t8c16g.ID, 2, TriggerMissing, []int64{4, 3})
			},
		},
		{
			name: "8C16G 套餐边界命中 8C16G",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers:   []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:   tiers,
				PendingJobs: []PendingJob{{ID: 5, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(8, 16, false)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t8c16g.ID, 1, TriggerMissing, []int64{5})
			},
		},
		{
			name: "严格 4C8G（strict: true）跳过标称一致升档 8C16G 避免空转",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers:   []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:   tiers,
				PendingJobs: []PendingJob{{ID: 6, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 8, true)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t8c16g.ID, 1, TriggerMissing, []int64{6})
			},
		},
		{
			name: "在途 4C8G 覆盖非严格 4C8G 任务不重复扩容",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers:         []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:         tiers,
				InFlightInstances: []InstanceSnapshot{{ID: 901, ProviderID: 1, TemplateID: t4c8g.ID, State: InstanceBooting}},
				PendingJobs:       []PendingJob{{ID: 7, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 8, false)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 0 {
					t.Fatalf("在途 4C8G 应覆盖非严格 4C8G 任务，不应重复扩容：%+v", out.Actions)
				}
			},
		},
		{
			name: "在途 4C8G 不覆盖严格 4C8G 任务，应另开 8C16G",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers:         []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:         tiers,
				InFlightInstances: []InstanceSnapshot{{ID: 902, ProviderID: 1, TemplateID: t4c8g.ID, State: InstanceBooting}},
				PendingJobs:       []PendingJob{{ID: 8, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 8, true)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t8c16g.ID, 1, TriggerMissing, []int64{8})
			},
		},
		{
			name: "在线实测 7.8 GiB 标称 4C8G 覆盖非严格 4C8G 不重复扩容",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers: []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates: tiers,
				Runners: []RunnerSnapshot{{
					ID: 50, Name: "ep-4c8g-online", Pool: store.DefaultPool, Online: true, Ephemeral: true, Spot: true,
					Platforms: []string{"linux/amd64"}, Executors: []string{"host", "oci"},
					Cap: &store.RunnerCapacity{
						Machine: store.Resources{CPU: 4, Memory: real78},
						Limits:  map[string]store.Resources{"oci": {CPU: 4, Memory: real78}},
						MaxJobs: 1,
						Nominal: &store.Resources{CPU: 4, Memory: 8 * testGiB},
					},
				}},
				PendingJobs: []PendingJob{{ID: 9, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 8, false)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 0 {
					t.Fatalf("在线 7.8GiB 标称 4C8G 应覆盖非严格 4C8G 任务，实际：%v", out.Actions)
				}
			},
		},
		{
			name: "常驻机实测 7.8 GiB 无法覆盖 4C8G（硬缺口立即扩弹性 4C8G）",
			in: PlanInput{
				GlobalEnabled: true, GlobalMaxInstances: 4, Now: now,
				Providers: []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates: tiers,
				Runners: []RunnerSnapshot{{
					ID: 51, Name: "perm-78", Pool: store.DefaultPool, Online: true, Ephemeral: false,
					Platforms: []string{"linux/amd64"}, Executors: []string{"host", "oci"},
					Cap: &store.RunnerCapacity{
						Machine: store.Resources{CPU: 4, Memory: real78},
						MaxJobs: 1,
						Nominal: &store.Resources{CPU: 4, Memory: 8 * testGiB},
					},
				}},
				PendingJobs: []PendingJob{{ID: 10, RepoID: 1, RunID: 1, QueuedAt: now, Req: strictReq(4, 8, false)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t4c8g.ID, 1, TriggerMissing, []int64{10})
			},
		},
	})
}

func TestPlanBatchCoveragePriorityAndAntiStarvation(t *testing.T) {
	t.Parallel()
	now := testNow()

	t2c := linuxTemplate(1, 1, "amd-2c4g", 2, 4, 1, true, 0.06)
	t2c.NominalCapacity = true
	t2c.MaxInstances = 1
	t4c := linuxTemplate(2, 1, "amd-4c8g", 4, 8, 1, true, 0.12)
	t4c.NominalCapacity = true
	t4c.MaxInstances = 1
	t8c := linuxTemplate(3, 1, "amd-8c16g", 8, 16, 1, true, 0.24)
	t8c.NominalCapacity = true
	t8c.MaxInstances = 1
	tiers := []TemplateSnapshot{t2c, t4c, t8c}

	runPlanCases(t, []planCase{
		{
			name: "同优先级仅余 1 个名额：先到 2C 与后到 8C 同排时优先开 8C，2C 后续串行复用",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						EstimatedDuration: 60 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t8c.ID, 1, TriggerMissing, []int64{2})
				if out.SerialReuseCount != 1 || out.UncoveredJobs != 0 {
					t.Fatalf("期望 2C 排入串行复用且无未覆盖任务，实际 serial=%d uncovered=%d reasons=%+v",
						out.SerialReuseCount, out.UncoveredJobs, out.JobReasons)
				}
			},
		},
		{
			name: "更高优先级 2C 绝对优先于低优先级 8C",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 5,
						CreatedAt: now, QueuedAt: now,
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 10, RunID: 2, Priority: 1,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t2c.ID, 1, TriggerMissing, []int64{1})
				if out.UncoveredJobs != 1 {
					t.Fatalf("8C 无法在 2C 上复用且名额已满，应计入 UncoveredJobs=1，实际 %d", out.UncoveredJobs)
				}
			},
		},
		{
			name: "防饥饿护栏：等待超过饥饿阈值的同优先级 2C 优先于新到 8C",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-12 * time.Minute), QueuedAt: now.Add(-12 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 10, RunID: 2, Priority: 1,
						CreatedAt: now.Add(-10 * time.Second), QueuedAt: now.Add(-10 * time.Second),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t2c.ID, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "ARM64 与 AMD64 各自按档计数并共享账号上限（MRV 先覆盖两架构稀缺需求）",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 2)},
				Templates: func() []TemplateSnapshot {
					arm4c := linuxTemplate(4, 1, "arm-4c8g", 4, 8, 1, true, 0.10)
					arm4c.Platforms = []string{"linux/arm64"}
					arm4c.NominalCapacity = true
					arm4c.MaxInstances = 1
					return append(slices.Clone(tiers), arm4c)
				}(),
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
					{
						ID: 3, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-30 * time.Second), QueuedAt: now.Add(-30 * time.Second),
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/arm64", workflow.ExecutorOCI, 4, 8),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 {
					t.Fatalf("账号上限 2 应分别开 amd-8c16g 与 arm-4c8g，实际 %+v", out.Actions)
				}
				if out.Actions[0].TemplateID != t8c.ID || out.Actions[1].TemplateID != 4 {
					t.Fatalf("期望先开 amd-8c16g(3) 再开 arm-4c8g(4)，实际 %+v", out.Actions)
				}
				if out.SerialReuseCount != 1 || out.UncoveredJobs != 0 {
					t.Fatalf("amd 2C 应串行复用 amd-8c16g 且零未覆盖，实际 serial=%d uncovered=%d",
						out.SerialReuseCount, out.UncoveredJobs)
				}
			},
		},
	})
}
