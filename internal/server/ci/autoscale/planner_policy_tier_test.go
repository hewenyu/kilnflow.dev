package autoscale

import (
	"slices"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestPlanNominalTierMatchingAndStrictEscalation(t *testing.T) {
	t.Parallel()
	now := testNow()
	real78 := 78 * testGiB / 10

	tier := func(id int64, name string, cpu float64, memGiB int64, cost float64) TemplateSnapshot {
		tpl := linuxTemplate(id, 1, name, cpu, memGiB, true, cost)
		tpl.QueueGrace = 0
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

	t2c := linuxTemplate(1, 1, "amd-2c4g", 2, 4, true, 0.06)
	t2c.MaxInstances = 1
	t4c := linuxTemplate(2, 1, "amd-4c8g", 4, 8, true, 0.12)
	t4c.MaxInstances = 1
	t8c := linuxTemplate(3, 1, "amd-8c16g", 8, 16, true, 0.24)
	t8c.MaxInstances = 1
	tiers := []TemplateSnapshot{t2c, t4c, t8c}

	runPlanCases(t, []planCase{
		{
			name: "同优先级仅余 1 个名额：MRV 先覆盖可用模板更少的 8C 任务",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t8c.ID, 1, TriggerMissing, []int64{2})
				if out.UncoveredJobs != 1 {
					t.Fatalf("名额满时未获分配的 2C 应计入 UncoveredJobs=1，实际 %d", out.UncoveredJobs)
				}
			},
		},
		{
			name: "更高优先级 2C 绝对优先于低优先级 8C",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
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
					t.Fatalf("8C 无法在剩余配额下启动，应计入 UncoveredJobs=1，实际 %d", out.UncoveredJobs)
				}
			},
		},
		{
			name: "防饥饿护栏：等待超过饥饿阈值的同优先级 2C 优先于新到 8C",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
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
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 2)},
				Templates: func() []TemplateSnapshot {
					arm4c := linuxTemplate(4, 1, "arm-4c8g", 4, 8, true, 0.10)
					arm4c.Platforms = []string{"linux/arm64"}
					arm4c.MaxInstances = 1
					return append(slices.Clone(tiers), arm4c)
				}(),
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
					{
						ID: 3, RepoID: 10, RunID: 1, Priority: 1,
						CreatedAt: now.Add(-30 * time.Second), QueuedAt: now.Add(-30 * time.Second),
						Req: testReq("linux/arm64", workflow.ExecutorOCI, 4, 8),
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
				if out.UncoveredJobs != 1 {
					t.Fatalf("配额用尽后剩余 2C 应计入 UncoveredJobs=1，实际 %d", out.UncoveredJobs)
				}
			},
		},
	})
}
