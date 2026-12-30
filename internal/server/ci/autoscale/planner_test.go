package autoscale

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

const testGiB = int64(1 << 30)

func testNow() time.Time {
	return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
}

func testReq(platform string, exec workflow.ExecutorKind, cpu float64, memGiB int64, opts ...func(*scheduler.Requirements)) scheduler.Requirements {
	r := scheduler.Requirements{
		Platform:  platform,
		Executor:  exec,
		Resources: store.Resources{CPU: cpu, Memory: memGiB * testGiB},
	}
	for _, fn := range opts {
		fn(&r)
	}
	return r
}

func withCap(c string) func(*scheduler.Requirements) {
	return func(r *scheduler.Requirements) { r.Caps = append(r.Caps, c) }
}

func withPool(p string) func(*scheduler.Requirements) {
	return func(r *scheduler.Requirements) { r.Pool = p }
}

func withExclusive() func(*scheduler.Requirements) {
	return func(r *scheduler.Requirements) { r.Exclusive = true }
}

func linuxPerm(id int64, cpu float64, memGiB int64, maxJobs int) RunnerSnapshot {
	return RunnerSnapshot{
		ID:        id,
		Name:      "perm-linux",
		Pool:      store.DefaultPool,
		Online:    true,
		Platforms: []string{"linux/amd64"},
		Executors: []string{"oci", "host"},
		Cap: &store.RunnerCapacity{
			Machine: store.Resources{CPU: cpu, Memory: memGiB * testGiB},
			MaxJobs: maxJobs,
		},
		Used: map[string]store.Resources{},
	}
}

func gcpProvider(id int64, enabled bool, maxInst int) ProviderSnapshot {
	return ProviderSnapshot{
		ID:           id,
		Name:         "gcp-main",
		Kind:         "gcp",
		Enabled:      enabled,
		MaxInstances: maxInst,
	}
}

func linuxTemplate(id, provID int64, name string, cpu float64, memGiB int64, maxJobs int, spot bool, cost float64) TemplateSnapshot {
	return TemplateSnapshot{
		ID:            id,
		ProviderID:    provID,
		Name:          name,
		Pool:          store.DefaultPool,
		ScaleMode:     ScaleModeAuto,
		Platforms:     []string{"linux/amd64"},
		Executors:     []string{"oci", "host"},
		CPU:           cpu,
		MemoryBytes:   memGiB * testGiB,
		MaxJobs:       maxJobs,
		Spot:          spot,
		HourlyCostUSD: cost,
		Priority:      100,
		MaxInstances:  4,
		QueueGrace:    60 * time.Second,
	}
}

func winTemplate(id, provID int64, name string, spot bool, cost float64) TemplateSnapshot {
	return TemplateSnapshot{
		ID:            id,
		ProviderID:    provID,
		Name:          name,
		Pool:          store.DefaultPool,
		ScaleMode:     ScaleModeMissingOnly,
		Platforms:     []string{"windows/amd64"},
		Executors:     []string{"host", workflow.CapMSVC},
		CPU:           4,
		MemoryBytes:   16 * testGiB,
		MaxJobs:       1,
		Spot:          spot,
		HourlyCostUSD: cost,
		Priority:      100,
		MaxInstances:  4,
		QueueGrace:    60 * time.Second,
	}
}

type planCase struct {
	name  string
	in    PlanInput
	check func(t *testing.T, out PlanOutput)
}

func runPlanCases(t *testing.T, cases []planCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t, Plan(tc.in))
		})
	}
}

func assertSingleAction(t *testing.T, out PlanOutput, tplID int64, count int, trigger string, jobIDs []int64) {
	t.Helper()
	if len(out.Actions) != 1 {
		t.Fatalf("期望 1 条扩容动作，实际 %+v（原因 %+v）", out.Actions, out.JobReasons)
	}
	a := out.Actions[0]
	if a.TemplateID != tplID || a.Count != count || a.TriggerReason != trigger || !slices.Equal(a.JobIDs, jobIDs) {
		t.Fatalf("动作不符：got=%+v，want tpl=%d count=%d trigger=%s jobs=%v", a, tplID, count, trigger, jobIDs)
	}
}

func assertNoActionWithReason(t *testing.T, out PlanOutput, jobID int64, substr string) {
	t.Helper()
	if len(out.Actions) != 0 {
		t.Fatalf("期望无动作，实际 %+v", out.Actions)
	}
	if got := out.JobReasons[jobID]; !strings.Contains(got, substr) {
		t.Fatalf("job %d 原因 = %q，期望包含 %q", jobID, got, substr)
	}
}

func TestPlanGapAndOverflow(t *testing.T) {
	t.Parallel()
	now := testNow()

	busyPerm := func() []RunnerSnapshot {
		r := linuxPerm(1, 4, 8, 1)
		r.Running = 1
		r.Used["oci"] = store.Resources{CPU: 4, Memory: 8 * testGiB}
		return []RunnerSnapshot{r}
	}

	runPlanCases(t, []planCase{
		{
			name: "全局关闭时零动作并记录原因",
			in: PlanInput{
				GlobalEnabled: false,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates:     []TemplateSnapshot{winTemplate(10, 1, "win-4c", true, 0.10)},
				PendingJobs:   []PendingJob{{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("windows/amd64", workflow.ExecutorHost, 4, 8)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 1, "全局弹性扩容已关闭")
			},
		},
		{
			name: "8C16G 单机规格硬缺口（常驻机 4C8G 空闲也立即零宽限扩容）",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: func() []TemplateSnapshot {
					tpl := linuxTemplate(10, 1, "linux-8c", 8, 16, 1, true, 0.20)
					tpl.ScaleMode = ScaleModeMissingOnly
					return []TemplateSnapshot{tpl}
				}(),
				Runners:     []RunnerSnapshot{linuxPerm(1, 4, 8, 2)},
				PendingJobs: []PendingJob{{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "零常驻 Windows/MSVC 硬缺口零宽限立即扩容",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates:     []TemplateSnapshot{winTemplate(11, 1, "win-msvc", true, 0.15)},
				Runners:       []RunnerSnapshot{linuxPerm(1, 8, 16, 4)},
				PendingJobs:   []PendingJob{{ID: 2, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("windows/amd64", workflow.ExecutorHost, 4, 8, withCap(workflow.CapMSVC))}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 11, 1, TriggerMissing, []int64{2})
			},
		},
		{
			name: "常驻机离线或排空时视为硬缺口而非溢出",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: func() []TemplateSnapshot {
					tpl := linuxTemplate(10, 1, "linux-4c", 4, 8, 1, true, 0.10)
					tpl.ScaleMode = ScaleModeMissingOnly
					return []TemplateSnapshot{tpl}
				}(),
				Runners: func() []RunnerSnapshot {
					r1 := linuxPerm(1, 8, 16, 4)
					r1.Online = false
					r2 := linuxPerm(2, 8, 16, 4)
					r2.Drain = true
					return []RunnerSnapshot{r1, r2}
				}(),
				PendingJobs: []PendingJob{{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "常规溢出未满宽限期不扩容，满宽限期后触发 overflow",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates:     []TemplateSnapshot{linuxTemplate(10, 1, "linux-4c", 4, 8, 1, true, 0.10)},
				Runners:       busyPerm(),
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now.Add(-30 * time.Second), Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 2, RepoID: 100, RunID: 2, QueuedAt: now.Add(-60 * time.Second), Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerOverflow, []int64{2})
				if got := out.JobReasons[1]; !strings.Contains(got, "宽限期") {
					t.Fatalf("job 1 原因 = %q", got)
				}
			},
		},
		{
			name: "missing_only 拒绝常规溢出但接受硬缺口",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: func() []TemplateSnapshot {
					tpl := linuxTemplate(10, 1, "linux-8c", 8, 16, 2, true, 0.20)
					tpl.ScaleMode = ScaleModeMissingOnly
					return []TemplateSnapshot{tpl}
				}(),
				Runners: busyPerm(),
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now.Add(-10 * time.Minute), Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 2, RepoID: 100, RunID: 2, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 8, 16)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{2})
				if got := out.JobReasons[1]; !strings.Contains(got, "missing_only") {
					t.Fatalf("job 1 原因 = %q", got)
				}
			},
		},
		{
			name: "单云账号停用时跳过并记录停用原因",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, false, 5)},
				Templates:     []TemplateSnapshot{winTemplate(10, 1, "win-4c", true, 0.15)},
				PendingJobs:   []PendingJob{{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("windows/amd64", workflow.ExecutorHost, 4, 8)}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 1, "已停用")
			},
		},
		{
			name: "模板 ScaleModeOff 与 pool 匹配检查",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: func() []TemplateSnapshot {
					tOff := linuxTemplate(10, 1, "off-tpl", 4, 8, 1, true, 0.10)
					tOff.ScaleMode = ScaleModeOff
					tPool := linuxTemplate(11, 1, "gpu-tpl", 4, 8, 1, true, 0.10)
					tPool.Pool = "gpu"
					return []TemplateSnapshot{tOff, tPool}
				}(),
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4, withPool("default"))},
					{ID: 2, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4, withPool("gpu"))},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 11, 1, TriggerMissing, []int64{2})
				if got := out.JobReasons[1]; !strings.Contains(got, "off") {
					t.Fatalf("job 1 原因 = %q", got)
				}
			},
		},
	})
}

func TestPlanBinPackingAndCostSelection(t *testing.T) {
	t.Parallel()
	now := testNow()

	runPlanCases(t, []planCase{
		{
			name: "4 个 2C4G 任务装箱进 1 台 8C16G 实例，第 5 个任务选小规格模板",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 10)},
				Templates: []TemplateSnapshot{
					linuxTemplate(10, 1, "small-2c", 2, 4, 1, true, 0.06),
					linuxTemplate(11, 1, "large-8c", 8, 16, 4, true, 0.20),
				},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 2, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 3, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 4, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 5, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 {
					t.Fatalf("期望 2 条扩容动作，实际 %+v", out.Actions)
				}
				if out.Actions[0].TemplateID != 11 || out.Actions[0].Count != 1 || !slices.Equal(out.Actions[0].JobIDs, []int64{1, 2, 3, 4}) {
					t.Fatalf("第一条动作 = %+v", out.Actions[0])
				}
				if out.Actions[1].TemplateID != 10 || out.Actions[1].Count != 1 || !slices.Equal(out.Actions[1].JobIDs, []int64{5}) {
					t.Fatalf("第二条动作 = %+v", out.Actions[1])
				}
			},
		},
		{
			name: "在途 booting 实例吸收待执行任务避免重复拉起",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates:     []TemplateSnapshot{linuxTemplate(10, 1, "linux-4c", 4, 8, 2, true, 0.10)},
				InFlightInstances: []InstanceSnapshot{
					{ID: 900, ProviderID: 1, TemplateID: 10, State: InstanceBooting},
				},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 2, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 0 {
					t.Fatalf("在途 4C 实例已足够容纳 2x 2C 任务，不应再扩容：%+v", out.Actions)
				}
			},
		},
		{
			name: "单个小任务选择便宜小规格模板，不误选昂贵大规格模板",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: []TemplateSnapshot{
					linuxTemplate(11, 1, "huge-16c", 16, 32, 8, true, 0.50),
					linuxTemplate(10, 1, "small-2c", 2, 4, 1, true, 0.05),
				},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "零成本模板按剩余 CPU、剩余内存、Priority 与 ID 确定性排序",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: func() []TemplateSnapshot {
					t1 := linuxTemplate(20, 1, "free-4c-16g", 4, 16, 1, true, 0)
					t2 := linuxTemplate(21, 1, "free-4c-8g-p200", 4, 8, 1, true, 0)
					t2.Priority = 200
					t3 := linuxTemplate(22, 1, "free-4c-8g-p50", 4, 8, 1, true, 0)
					t3.Priority = 50
					t4 := linuxTemplate(23, 1, "free-8c-16g", 8, 16, 1, true, 0)
					return []TemplateSnapshot{t1, t2, t3, t4}
				}(),
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 22, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "独占任务（host+secret）单独占用一台实例，不与其他任务合箱",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates:     []TemplateSnapshot{linuxTemplate(10, 1, "linux-8c", 8, 16, 4, true, 0.20)},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorHost, 2, 4, withExclusive())},
					{ID: 2, RepoID: 100, RunID: 2, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 2, TriggerMissing, []int64{1, 2})
			},
		},
	})
}
