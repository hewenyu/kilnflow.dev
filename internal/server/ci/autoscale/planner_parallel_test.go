package autoscale

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestPlanDirectParallelLaunchesAndInFlightMatching(t *testing.T) {
	t.Parallel()
	now := testNow()

	t2c := linuxTemplate(1, 1, "linux-2c4g", 2, 4, true, 0.06)
	t2c.MaxInstances = 2
	t2c.QueueGrace = 0
	t2c.EstimatedBoot = 60 * time.Second
	t2c.MinBillingSeconds = 60

	t4c := linuxTemplate(2, 1, "linux-4c8g", 4, 8, true, 0.12)
	t4c.MaxInstances = 2
	t4c.QueueGrace = 0
	t4c.EstimatedBoot = 60 * time.Second
	t4c.MinBillingSeconds = 60

	t8c := linuxTemplate(3, 1, "linux-8c16g", 8, 16, true, 0.24)
	t8c.MaxInstances = 2
	t8c.QueueGrace = 0
	t8c.EstimatedBoot = 60 * time.Second
	t8c.MinBillingSeconds = 60

	tiers := []TemplateSnapshot{t2c, t4c, t8c}

	runPlanCases(t, []planCase{
		{
			name: "无策略门控与串行复用抑制：4C8G 与 2C4G 短任务同时直接各开 1 台并行执行",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 30 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 {
					t.Fatalf("期望 4C8G 与 2C4G 各自直给并行开机，实际 %+v（原因 %+v）", out.Actions, out.JobReasons)
				}
				if out.Actions[0].TemplateID != t4c.ID || !slices.Equal(out.Actions[0].JobIDs, []int64{1}) {
					t.Fatalf("动作 0 应为 4C8G -> job 1，实际 %+v", out.Actions[0])
				}
				if out.Actions[1].TemplateID != t2c.ID || !slices.Equal(out.Actions[1].JobIDs, []int64{2}) {
					t.Fatalf("动作 1 应为 2C4G -> job 2，实际 %+v", out.Actions[1])
				}
			},
		},
		{
			name: "常驻机忙碌且宽限为 0 时直接开机并行，即使待排任务仅 30s 也不等待串行复用",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{t4c},
				Runners: func() []RunnerSnapshot {
					r := linuxPerm(1, 4, 8, 1)
					r.Running = 1
					return []RunnerSnapshot{r}
				}(),
				PendingJobs: []PendingJob{{
					ID: 10, RepoID: 1, RunID: 1, Priority: 1, QueuedAt: now,
					EstimatedDuration: 30 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t4c.ID, 1, TriggerOverflow, []int64{10})
			},
		},
		{
			name: "在线空闲机只接 1 个任务，第 2 个任务直接开新机并行",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{{ID: 1, Name: "gcp", Kind: "gcp", Enabled: true, MaxInstances: 4, ActiveInstances: 1}},
				Templates:          tiers,
				Runners: []RunnerSnapshot{{
					ID: 10, Name: "eph-4c", Pool: store.DefaultPool, Online: true, Ephemeral: true, Spot: true,
					TemplateID: t4c.ID, Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
					Cap: templateCapacity(4, 8*testGiB),
				}},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)},
					{ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t2c.ID, 1, TriggerMissing, []int64{2})
			},
		},
		{
			name: "在途机 1 对 1 匹配：1 台在途 4C8G 吸收 1 个任务，剩余 1 个任务直接开 2C4G",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          tiers,
				InFlightInstances: []InstanceSnapshot{{
					ID: 500, ProviderID: 1, TemplateID: t4c.ID,
					State: InstanceBooting, CreatedAt: now.Add(-45 * time.Second),
				}},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8)},
					{ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t2c.ID, 1, TriggerMissing, []int64{2})
			},
		},
		{
			name: "已被 Spot 抢占的任务存在可用按需模板时跳过 Spot 在途机，直接开按需模板",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates: []TemplateSnapshot{
					t4c,
					func() TemplateSnapshot {
						od := linuxTemplate(20, 1, "linux-4c8g-od", 4, 8, false, 0.24)
						od.QueueGrace = 0
						return od
					}(),
				},
				InFlightInstances: []InstanceSnapshot{{
					ID: 501, ProviderID: 1, TemplateID: t4c.ID,
					State: InstanceBooting, CreatedAt: now.Add(-10 * time.Second),
				}},
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 1, RunID: 10, Priority: 1, PreemptedCount: 1, QueuedAt: now,
					Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 20, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "全成本选型计入冷盘存盘增量与 24h Spot 抢占重试成本：高抢占冷盘 Spot 输给热盘按需模板",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates: func() []TemplateSnapshot {
					spotCold := linuxTemplate(10, 1, "spot-cold", 4, 8, true, 0.10)
					spotCold.QueueGrace = 0
					spotCold.CacheDiskEnabled = true
					spotCold.CacheDiskSizeGB = 200
					spotCold.DiskGBMonthlyUSD = 0.20
					spotCold.SpotPreemptRate = 0.50

					odWarm := linuxTemplate(11, 1, "od-warm", 4, 8, false, 0.16)
					odWarm.QueueGrace = 0
					odWarm.CacheDiskEnabled = true
					odWarm.CacheDiskSizeGB = 100
					odWarm.DiskGBMonthlyUSD = 0.20
					odWarm.CacheDiskType = "pd-balanced"
					odWarm.Zones = []string{"us-central1-a"}
					return []TemplateSnapshot{spotCold, odWarm}
				}(),
				WarmCacheDisks: []WarmCacheDiskSnapshot{{
					ProviderID: 1, ArchKey: "linux/amd64", DiskType: "pd-balanced",
					SizeGB: 100, Zone: "us-central1-a", LastRepoID: 1,
				}},
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
					EstimatedDuration: 300 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 11, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "配额受限时 HasDownstream 前置任务优先于无下游的大规格任务（gapMissing 后、MRV 前）",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1, HasDownstream: false,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
					{
						ID: 2, RepoID: 10, RunID: 1, Priority: 1, HasDownstream: true,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t2c.ID, 1, TriggerMissing, []int64{2})
				if out.UncoveredJobs != 1 || !strings.Contains(out.JobReasons[1], "上限") {
					t.Fatalf("job 1 应因上限受限并计入 UncoveredJobs=1，实际 uncovered=%d reason=%q", out.UncoveredJobs, out.JobReasons[1])
				}
			},
		},
		{
			name: "配额受限时 gapMissing 仍高于 HasDownstream 的溢出任务",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
				Templates:          []TemplateSnapshot{t4c, winTemplate(30, 1, "win-4c", true, 0.15)},
				Runners: func() []RunnerSnapshot {
					r := linuxPerm(1, 4, 8, 1)
					r.Running = 1
					return []RunnerSnapshot{r}
				}(),
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 10, RunID: 1, Priority: 1, HasDownstream: true,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						ID: 2, RepoID: 10, RunID: 1, Priority: 1, HasDownstream: false,
						CreatedAt: now.Add(-1 * time.Minute), QueuedAt: now.Add(-1 * time.Minute),
						Req: testReq("windows/amd64", workflow.ExecutorHost, 4, 8, withCap(workflow.CapMSVC)),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 30, 1, TriggerMissing, []int64{2})
			},
		},
	})
}
