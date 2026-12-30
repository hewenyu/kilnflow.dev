package autoscale

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestPlanSerialVsParallelIncrementalCostAndCriticalPath(t *testing.T) {
	t.Parallel()
	now := testNow()

	t2c := linuxTemplate(1, 1, "linux-2c4g", 2, 4, 1, true, 0.06)
	t2c.NominalCapacity = true
	t2c.MaxInstances = 1
	t2c.EstimatedBoot = 60 * time.Second
	t2c.MinBillingSeconds = 60

	t4c := linuxTemplate(2, 1, "linux-4c8g", 4, 8, 1, true, 0.12)
	t4c.NominalCapacity = true
	t4c.MaxInstances = 1
	t4c.EstimatedBoot = 60 * time.Second
	t4c.MinBillingSeconds = 60

	t8c := linuxTemplate(3, 1, "linux-8c16g", 8, 16, 1, true, 0.24)
	t8c.NominalCapacity = true
	t8c.MaxInstances = 1
	t8c.EstimatedBoot = 60 * time.Second
	t8c.MinBillingSeconds = 60

	tiers := []TemplateSnapshot{t2c, t4c, t8c}

	runPlanCases(t, []planCase{
		{
			name: "单台 4C8G 可串行消化整批且加开 2C4G 几乎不缩短整批完工：不开 2C4G",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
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
				assertSingleAction(t, out, t4c.ID, 1, TriggerMissing, []int64{1})
				if out.SerialReuseCount != 1 || out.ParallelLaunchCount != 0 {
					t.Fatalf("期望 2C4G 串行复用 4C8G，实际 serial=%d parallel=%d reasons=%+v",
						out.SerialReuseCount, out.ParallelLaunchCount, out.JobReasons)
				}
				if !strings.Contains(out.JobReasons[2], "优先复用") {
					t.Fatalf("job 2 原因应说明优先复用，实际 %q", out.JobReasons[2])
				}
			},
		},
		{
			name: "关键路径长且加开 2C4G 明显缩短整批完工且划算：允许同架构多档并行",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 240 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 240 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 {
					t.Fatalf("期望同时启动 4C8G 与 2C4G 并行，实际 %+v（原因 %+v）", out.Actions, out.JobReasons)
				}
				if out.Actions[0].TemplateID != t4c.ID || out.Actions[0].DecisionKind != DecisionCoverage {
					t.Fatalf("动作 0 应为 4C8G coverage，实际 %+v", out.Actions[0])
				}
				if out.Actions[1].TemplateID != t2c.ID || out.Actions[1].DecisionKind != DecisionParallel || out.Actions[1].SavedSeconds < 180 {
					t.Fatalf("动作 1 应为 2C4G parallel 且显著省时，实际 %+v", out.Actions[1])
				}
				if out.ParallelLaunchCount != 1 || out.TotalSavedSeconds < 180 {
					t.Fatalf("PlanOutput 并行统计异常：%+v", out)
				}
			},
		},
		{
			name: "同 run 存在 8C16G 更长关键路径时，2C4G 串行在 4C8G 上不拉长关键路径则不加开第三台",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates:          tiers,
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 360 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 8, 16),
					},
					{
						ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						ID: 3, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 120 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 {
					t.Fatalf("仅应开 8C16G 与 4C8G，不应为不缩短关键路径的 2C4G 开第三台：%+v", out.Actions)
				}
				if out.Actions[0].TemplateID != t8c.ID || out.Actions[1].TemplateID != t4c.ID {
					t.Fatalf("期望启动 8C16G 与 4C8G，实际 %+v", out.Actions)
				}
				if !strings.Contains(out.JobReasons[3], "无法缩短整批完工时间") {
					t.Fatalf("job 3 应因无法缩短整批完工时间而复用，实际 %q", out.JobReasons[3])
				}
			},
		},
		{
			name: "冷盘存盘增量成本与 Spot 高抢占重试成本抬高增量成本并抑制不划算的并行加机",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates: func() []TemplateSnapshot {
					cold2c := t2c
					cold2c.CacheDiskEnabled = true
					cold2c.CacheDiskSizeGB = 100
					cold2c.DiskGBMonthlyUSD = 0.20
					cold2c.SpotPreemptRate = 0.35
					return []TemplateSnapshot{cold2c, t4c}
				}(),
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 240 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t4c.ID, 1, TriggerMissing, []int64{1})
				if !strings.Contains(out.JobReasons[2], "优先复用") {
					t.Fatalf("冷盘+Spot 高抢占成本应抑制 frugal 并行加开，实际原因 %q", out.JobReasons[2])
				}
			},
		},
		{
			name: "有可用热盘时免冷盘额外成本与冷启动惩罚，允许同条件并行加速",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyFrugal,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates: func() []TemplateSnapshot {
					warm2c := t2c
					warm2c.CacheDiskEnabled = true
					warm2c.CacheDiskSizeGB = 100
					warm2c.DiskGBMonthlyUSD = 0.20
					warm2c.CacheDiskType = "pd-balanced"
					warm2c.Zones = []string{"us-central1-a"}
					return []TemplateSnapshot{warm2c, t4c}
				}(),
				WarmCacheDisks: []WarmCacheDiskSnapshot{{
					ProviderID: 1, ArchKey: "linux/amd64", DiskType: "pd-balanced",
					SizeGB: 100, Zone: "us-central1-a", LastRepoID: 1,
				}},
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 240 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 180 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 || out.Actions[1].TemplateID != t2c.ID || out.Actions[1].DecisionKind != DecisionParallel {
					t.Fatalf("有可用热盘时应允许并行开启 2C4G，实际 %+v（原因 %+v）", out.Actions, out.JobReasons)
				}
			},
		},
		{
			name: "在途实例按 CreatedAt 扣减已启动时间参与串行与并行评估",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates:          tiers,
				InFlightInstances: []InstanceSnapshot{{
					ID: 500, ProviderID: 1, TemplateID: t4c.ID,
					State: InstanceBooting, CreatedAt: now.Add(-45 * time.Second),
				}},
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 120 * time.Second,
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
				if len(out.Actions) != 0 {
					t.Fatalf("在途 4C8G 剩余 15s 启动并可消化短 2C 任务，不应再开新机：%+v", out.Actions)
				}
				if out.SerialReuseCount != 1 {
					t.Fatalf("期望 SerialReuseCount=1，实际 %d", out.SerialReuseCount)
				}
			},
		},
	})
}

func TestPlanVerifierRegressions(t *testing.T) {
	t.Parallel()
	now := testNow()

	t2c := linuxTemplate(1, 1, "linux-2c4g", 2, 4, 1, true, 0.06)
	t2c.NominalCapacity = true
	t2c.MaxInstances = 1
	t2c.EstimatedBoot = 60 * time.Second
	t2c.MinBillingSeconds = 60

	t4c := linuxTemplate(2, 1, "linux-4c8g", 4, 8, 1, true, 0.12)
	t4c.NominalCapacity = true
	t4c.MaxInstances = 1
	t4c.EstimatedBoot = 60 * time.Second
	t4c.MinBillingSeconds = 60

	idleEph4c := func(id int64) RunnerSnapshot {
		return RunnerSnapshot{
			ID:         id,
			Name:       "eph-4c",
			Pool:       store.DefaultPool,
			Online:     true,
			Ephemeral:  true,
			Spot:       true,
			TemplateID: t4c.ID,
			CreatedAt:  now.Add(-2 * time.Minute),
			Platforms:  []string{"linux/amd64"},
			Executors:  []string{"oci", "host"},
			Cap:        templateCapacity(4, 8*testGiB, 1, true),
			Used:       map[string]store.Resources{},
		}
	}

	runPlanCases(t, []planCase{
		{
			name: "在线空闲机在 onlineFleet 装入 4C8G 后进入时间轴，同批 2C4G 短任务复用不盲开新机",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{{ID: 1, Name: "gcp", Kind: "gcp", Enabled: true, MaxInstances: 3, ActiveInstances: 1}},
				Templates: []TemplateSnapshot{
					t2c,
					func() TemplateSnapshot {
						cp := t4c
						cp.ActiveInstances = 1
						return cp
					}(),
				},
				Runners: []RunnerSnapshot{idleEph4c(10)},
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 120 * time.Second,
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
				if len(out.Actions) != 0 {
					t.Fatalf("在线空闲 4C8G 已接 120s 任务且可串行消化 30s 2C 任务，不应再开 2C4G：%+v", out.Actions)
				}
				if out.SerialReuseCount != 1 || !slices.Equal(out.SerialReuseJobIDs, []int64{2}) || out.UncoveredJobs != 0 {
					t.Fatalf("应记录 job 2 串行复用且零未覆盖：serial=%d ids=%v uncovered=%d",
						out.SerialReuseCount, out.SerialReuseJobIDs, out.UncoveredJobs)
				}
			},
		},
		{
			name: "在线空闲机装入任务且账号名额已满时，同批小任务归为串行复用而不误报 UncoveredJobs",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{{ID: 1, Name: "gcp", Kind: "gcp", Enabled: true, MaxInstances: 1, ActiveInstances: 1}},
				Templates: []TemplateSnapshot{
					t2c,
					func() TemplateSnapshot {
						cp := t4c
						cp.ActiveInstances = 1
						return cp
					}(),
				},
				Runners: []RunnerSnapshot{idleEph4c(11)},
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
						EstimatedDuration: 120 * time.Second,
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
				if len(out.Actions) != 0 || out.UncoveredJobs != 0 || out.SerialReuseCount != 1 {
					t.Fatalf("满额时小任务可复用在线 4C8G，不应误报未覆盖：actions=%+v uncovered=%d serial=%d",
						out.Actions, out.UncoveredJobs, out.SerialReuseCount)
				}
			},
		},
		{
			name: "r.Running>0 但 RunningJobs 缺失条目时按默认兜底时长纳入时间轴，短任务优先复用",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates:          []TemplateSnapshot{t4c},
				Runners: func() []RunnerSnapshot {
					r := linuxPerm(1, 4, 8, 1)
					r.Running = 1
					r.Used["oci"] = store.Resources{CPU: 4, Memory: 8 * testGiB}
					return []RunnerSnapshot{r}
				}(),
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 1, RunID: 10, Priority: 1,
					QueuedAt:          now.Add(-2 * time.Minute),
					EstimatedDuration: 30 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 0 || out.SerialReuseCount != 1 {
					t.Fatalf("缺 RunningJobs 条目时应按默认兜底 120s 纳入时间轴并复用 30s 短任务：actions=%+v serial=%d reasons=%+v",
						out.Actions, out.SerialReuseCount, out.JobReasons)
				}
			},
		},
		{
			name: "高抢占率既有 Spot 机对称计入抢占重试耗时，促使并行开低抢占按需机缩短关键路径",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{{ID: 1, Name: "gcp", Kind: "gcp", Enabled: true, MaxInstances: 3, ActiveInstances: 1}},
				Templates: func() []TemplateSnapshot {
					spot4c := t4c
					spot4c.ActiveInstances = 1
					spot4c.SpotPreemptRate = 0.5
					onDemand2c := t2c
					onDemand2c.Spot = false
					onDemand2c.HourlyCostUSD = 0.12
					return []TemplateSnapshot{onDemand2c, spot4c}
				}(),
				Runners: func() []RunnerSnapshot {
					r := idleEph4c(12)
					r.Running = 1
					r.Used["oci"] = store.Resources{CPU: 4, Memory: 8 * testGiB}
					return []RunnerSnapshot{r}
				}(),
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 12, RunID: 10, Elapsed: 30 * time.Second, EstimatedTotal: 120 * time.Second},
				},
				PendingJobs: []PendingJob{{
					ID: 2, RepoID: 1, RunID: 10, Priority: 1, QueuedAt: now,
					EstimatedDuration: 120 * time.Second,
					Req:               testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				// 无 Spot 重试折算时：串行 90+120=210s vs 并行 max(90, 60+120)=180s，仅省 30s < 60s 不开；
				// 对称计入 0.5 抢占率后：串行重试开销 +(60+60)=120s -> 330s vs 并行 180s，净省 150s >= 60s，应并行开启按需 2C！
				assertSingleAction(t, out, t2c.ID, 1, TriggerMissing, []int64{2})
				if out.Actions[0].DecisionKind != DecisionParallel || out.Actions[0].SavedSeconds < 120 {
					t.Fatalf("高抢占率 Spot 串行应计入对称重试耗时并触发按需并行：%+v", out.Actions[0])
				}
			},
		},
		{
			name: "stageGraceWait 溢出任务在 compat 上推进时间轴占位且不误计 SerialReuseCount",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Policy:             ScalePolicyBalanced,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 3)},
				Templates:          []TemplateSnapshot{t4c},
				Runners: func() []RunnerSnapshot {
					r := linuxPerm(1, 4, 8, 1)
					r.Running = 1
					r.Used["oci"] = store.Resources{CPU: 4, Memory: 8 * testGiB}
					return []RunnerSnapshot{r}
				}(),
				RunningJobs: []RunningJobEstimate{
					{RunnerID: 1, RunID: 1, Elapsed: 30 * time.Second, EstimatedTotal: 120 * time.Second},
				},
				PendingJobs: []PendingJob{
					{
						// 更高优先级但未满 60s 宽限期：不计 SerialReuseCount，但在 compat 上占位 +120s（90s -> 210s）
						ID: 1, RepoID: 1, RunID: 2, Priority: 5,
						QueuedAt:          now.Add(-10 * time.Second),
						EstimatedDuration: 120 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
					{
						// 已满宽限期：若 job 1 未占位则 90s->210s vs 180s 仅省 30s 被误抑制；占位后 210s->330s vs 210s 省 120s 正确扩容
						ID: 2, RepoID: 1, RunID: 3, Priority: 1,
						QueuedAt:          now.Add(-90 * time.Second),
						EstimatedDuration: 120 * time.Second,
						Req:               testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, t4c.ID, 1, TriggerOverflow, []int64{2})
				if out.SerialReuseCount != 0 {
					t.Fatalf("宽限等待不应计入 SerialReuseCount，实际 %d", out.SerialReuseCount)
				}
				if !strings.Contains(out.JobReasons[1], "宽限期") {
					t.Fatalf("job 1 应保留宽限期原因，实际 %q", out.JobReasons[1])
				}
			},
		},
	})
}
