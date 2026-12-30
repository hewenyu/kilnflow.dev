package autoscale

import (
	"maps"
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

func TestPlanQuotasCooldownAndEffects(t *testing.T) {
	t.Parallel()
	now := testNow()

	runPlanCases(t, []planCase{
		{
			name: "仓库并发上限阻止超额扩容",
			in: PlanInput{
				GlobalEnabled:      true,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 10)},
				Templates:          []TemplateSnapshot{linuxTemplate(10, 1, "linux-2c", 2, 4, 1, true, 0.05)},
				RepoRunning:        map[int64]int{100: 1},
				RepoMaxConcurrency: map[int64]int{100: 2},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 2, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 3, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{1})
				for _, id := range []int64{2, 3} {
					if !strings.Contains(out.JobReasons[id], "仓库并发上限") {
						t.Errorf("job %d 原因 = %q", id, out.JobReasons[id])
					}
				}
			},
		},
		{
			name: "矩阵 max-parallel 限制装箱与扩容数量",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 10)},
				Templates: []TemplateSnapshot{
					linuxTemplate(10, 1, "med-4c", 4, 8, 2, true, 0.10),
					linuxTemplate(11, 1, "big-8c", 8, 16, 4, true, 0.20),
				},
				MatrixRunning:     map[MatrixKey]int{{RunID: 7, Group: "test"}: 0},
				MatrixMaxParallel: map[MatrixKey]int{{RunID: 7, Group: "test"}: 2},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 7, MatrixGroup: "test", QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 2, RepoID: 100, RunID: 7, MatrixGroup: "test", QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 3, RepoID: 100, RunID: 7, MatrixGroup: "test", QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 4, RepoID: 100, RunID: 7, MatrixGroup: "test", QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{1, 2})
				for _, id := range []int64{3, 4} {
					if !strings.Contains(out.JobReasons[id], "矩阵并发上限") {
						t.Errorf("job %d 原因 = %q", id, out.JobReasons[id])
					}
				}
			},
		},
		{
			name: "effects:true 被 Spot 模板拒绝但允许非 Spot 模板执行",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: []TemplateSnapshot{
					linuxTemplate(10, 1, "spot-4c", 4, 8, 1, true, 0.04),
					linuxTemplate(11, 1, "ondemand-4c", 4, 8, 1, false, 0.16),
				},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4, withCap(scheduler.CapEffects))},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 11, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "仅有 Spot 模板时 effects:true 给出明确 Spot 拒绝原因",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates:     []TemplateSnapshot{linuxTemplate(10, 1, "spot-4c", 4, 8, 1, true, 0.04)},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4, withCap(scheduler.CapEffects))},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 1, "Spot")
			},
		},
		{
			name: "模板冷却期阻止扩容",
			in: PlanInput{
				GlobalEnabled: true,
				Now:           now,
				Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
				Templates: func() []TemplateSnapshot {
					cool := now.Add(2 * time.Minute)
					tpl := linuxTemplate(10, 1, "cool-tpl", 4, 8, 1, true, 0.10)
					tpl.CooldownUntil = &cool
					return []TemplateSnapshot{tpl}
				}(),
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 1, "冷却期")
			},
		},
		{
			name: "云账号上限保护高优先级任务",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 3,
				Now:                now,
				Providers: []ProviderSnapshot{
					{ID: 1, Name: "gcp-1", Kind: "gcp", Enabled: true, MaxInstances: 2, ActiveInstances: 1},
				},
				Templates: []TemplateSnapshot{
					winTemplate(10, 1, "win", true, 0.15),
					linuxTemplate(11, 1, "linux", 2, 4, 1, true, 0.05),
				},
				PendingJobs: []PendingJob{
					{ID: 2, RepoID: 100, RunID: 2, Priority: 1, QueuedAt: now.Add(-time.Minute), Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
					{ID: 1, RepoID: 100, RunID: 1, Priority: 3, QueuedAt: now, Req: testReq("windows/amd64", workflow.ExecutorHost, 4, 8)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, 10, 1, TriggerMissing, []int64{1})
				if got := out.JobReasons[2]; !strings.Contains(got, "云账号") || !strings.Contains(got, "上限") {
					t.Fatalf("job 2 原因 = %q", got)
				}
			},
		},
		{
			name: "全局实例上限生效",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 1,
				Now:                now,
				Providers:          []ProviderSnapshot{{ID: 1, Name: "gcp-1", Kind: "gcp", Enabled: true, MaxInstances: 5, ActiveInstances: 1}},
				Templates:          []TemplateSnapshot{linuxTemplate(10, 1, "linux", 2, 4, 1, true, 0.05)},
				PendingJobs: []PendingJob{
					{ID: 1, RepoID: 100, RunID: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertNoActionWithReason(t, out, 1, "全局实例上限")
			},
		},
	})
}

func TestPlanIsPureAndDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	now := testNow()
	runnerUsed := map[string]store.Resources{"oci": {CPU: 1, Memory: testGiB}}
	repoRunning := map[int64]int{100: 0}
	matrixRunning := map[MatrixKey]int{{RunID: 1, Group: "g"}: 0}
	jobs := []PendingJob{
		{ID: 2, RepoID: 100, RunID: 1, MatrixGroup: "g", Priority: 1, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
		{ID: 1, RepoID: 100, RunID: 1, MatrixGroup: "g", Priority: 5, QueuedAt: now, Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)},
	}
	in := PlanInput{
		GlobalEnabled: true,
		Now:           now,
		Providers:     []ProviderSnapshot{gcpProvider(1, true, 5)},
		Templates:     []TemplateSnapshot{linuxTemplate(10, 1, "linux-4c", 4, 8, 2, true, 0.10)},
		Runners: []RunnerSnapshot{
			{
				ID: 1, Name: "r1", Pool: store.DefaultPool, Online: true,
				Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
				Cap:  &store.RunnerCapacity{Machine: store.Resources{CPU: 4, Memory: 8 * testGiB}, MaxJobs: 2},
				Used: runnerUsed, Running: 1,
			},
		},
		PendingJobs:        jobs,
		RepoRunning:        repoRunning,
		RepoMaxConcurrency: map[int64]int{100: 5},
		MatrixRunning:      matrixRunning,
		MatrixMaxParallel:  map[MatrixKey]int{{RunID: 1, Group: "g"}: 5},
	}

	out1 := Plan(in)
	out2 := Plan(in)
	if !slices.EqualFunc(out1.Actions, out2.Actions, func(a, b ScaleAction) bool {
		return a.ProviderID == b.ProviderID && a.TemplateID == b.TemplateID && a.Count == b.Count &&
			a.TriggerReason == b.TriggerReason && slices.Equal(a.JobIDs, b.JobIDs)
	}) || !maps.Equal(out1.JobReasons, out2.JobReasons) {
		t.Fatalf("相同输入产出不同结果：%#v vs %#v", out1, out2)
	}
	if jobs[0].ID != 2 || jobs[1].ID != 1 {
		t.Fatalf("Plan 修改了调用方的 PendingJobs 切片顺序：%v", jobs)
	}
	if runnerUsed["oci"].CPU != 1 || repoRunning[100] != 0 || matrixRunning[MatrixKey{RunID: 1, Group: "g"}] != 0 {
		t.Fatalf("Plan 修改了调用方的输入 map：used=%v repo=%v matrix=%v", runnerUsed, repoRunning, matrixRunning)
	}
}

func TestPlannerMatchesSchedulerOutranksNative(t *testing.T) {
	t.Parallel()
	req := testReq("linux/amd64", workflow.ExecutorOCI, 2, 4)
	mkRunner := func(id int64, eph, spot bool, running int, cpu, usedCPU float64) *scheduler.NativeRunner {
		return &scheduler.NativeRunner{
			ID: id, Name: "r", Pool: store.DefaultPool, Online: true,
			Ephemeral: eph, Spot: spot, Running: running,
			Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
			Cap:  &store.RunnerCapacity{Machine: store.Resources{CPU: cpu, Memory: 16 * testGiB}, MaxJobs: 4},
			Used: map[string]store.Resources{"oci": {CPU: usedCPU, Memory: 2 * testGiB}},
		}
	}

	cases := []struct {
		name      string
		a, b      *scheduler.NativeRunner
		wantAOver bool
	}{
		{
			name:      "常驻优于临时",
			a:         mkRunner(20, false, false, 0, 4, 0),
			b:         mkRunner(1, true, false, 2, 8, 2),
			wantAOver: true,
		},
		{
			name:      "常驻按空闲容量更多优先",
			a:         mkRunner(20, false, false, 0, 8, 2),
			b:         mkRunner(1, false, false, 0, 8, 4),
			wantAOver: true,
		},
		{
			name:      "临时非 Spot 优于 Spot",
			a:         mkRunner(20, true, false, 0, 4, 0),
			b:         mkRunner(1, true, true, 2, 4, 2),
			wantAOver: true,
		},
		{
			name:      "临时同级 Running 更多者优先装箱",
			a:         mkRunner(20, true, true, 2, 8, 4),
			b:         mkRunner(1, true, true, 1, 8, 2),
			wantAOver: true,
		},
		{
			name:      "临时同为非零 Running 按剩余更小优先装箱",
			a:         mkRunner(20, true, true, 1, 8, 6),
			b:         mkRunner(1, true, true, 1, 8, 2),
			wantAOver: true,
		},
		{
			name:      "临时均空闲时按较低 ID 破平",
			a:         mkRunner(1, true, true, 0, 8, 0),
			b:         mkRunner(2, true, true, 0, 8, 0),
			wantAOver: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schedAB := scheduler.OutranksNative(tc.a, tc.b, req)
			schedBA := scheduler.OutranksNative(tc.b, tc.a, req)
			if schedAB && schedBA {
				t.Fatalf("OutranksNative 违反非对称性")
			}
			gotAB := virtualBetter(&virtualNode{runner: tc.a}, &virtualNode{runner: tc.b}, req)
			gotBA := virtualBetter(&virtualNode{runner: tc.b}, &virtualNode{runner: tc.a}, req)
			if gotAB != tc.wantAOver || gotBA == tc.wantAOver {
				t.Fatalf("virtualBetter(%s): gotAB=%v gotBA=%v wantAOver=%v", tc.name, gotAB, gotBA, tc.wantAOver)
			}
			if schedAB && !gotAB {
				t.Fatalf("scheduler.OutranksNative(a,b)=true 但 virtualBetter=false")
			}
			if schedBA && !gotBA {
				t.Fatalf("scheduler.OutranksNative(b,a)=true 但 virtualBetter(b,a)=false")
			}
		})
	}
}

func TestPlanSortPendingJobsByCreatedAtBeforeQueuedAt(t *testing.T) {
	t.Parallel()
	now := testNow()
	// 后继 job（ID=20）属于更早提交的 run（CreatedAt 更早），即使 QueuedAt 更晚，也必须先于较晚提交的 run（ID=10）抢占唯一并发额度。
	out := Plan(PlanInput{
		GlobalEnabled:      true,
		GlobalMaxInstances: 1,
		Now:                now,
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 1)},
		Templates:          []TemplateSnapshot{linuxTemplate(10, 1, "linux-1", 4, 8, 1, true, 0.10)},
		PendingJobs: []PendingJob{
			{
				ID: 10, RepoID: 100, RunID: 2, Priority: 0,
				CreatedAt: now.Add(-2 * time.Minute),
				QueuedAt:  now.Add(-2 * time.Minute),
				Req:       testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
			},
			{
				ID: 20, RepoID: 100, RunID: 1, Priority: 0,
				CreatedAt: now.Add(-10 * time.Minute),
				QueuedAt:  now.Add(-1 * time.Minute),
				Req:       testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
			},
		},
	})
	if len(out.Actions) != 1 || !slices.Equal(out.Actions[0].JobIDs, []int64{20}) {
		t.Fatalf("CreatedAt 更早的后继 job 应优先触发扩容：actions=%+v reasons=%+v", out.Actions, out.JobReasons)
	}
}

func TestPlanEffectiveHourlyCostIncludesLicenseIPAndBootDisk(t *testing.T) {
	t.Parallel()
	now := testNow()

	// 仅填 HourlyCostUSD 时等效小时成本与 HourlyCostUSD 完全一致。
	base := linuxTemplate(1, 1, "base", 4, 8, 1, true, 0.20)
	if got := base.EffectiveHourlyCostUSD(); got != 0.20 {
		t.Fatalf("仅填 HourlyCostUSD 时 EffectiveHourlyCostUSD = %v，期望 0.20", got)
	}

	// 模板 A 裸算力更便宜（0.10），但叠加上 Windows 按核授权（4 * 0.046 = 0.184）+ 临时 IP（0.005）+ 系统盘（100 * 0.10 / 720 ≈ 0.01389）后高于模板 B（0.20）。
	tplA := linuxTemplate(10, 1, "tpl-hidden-extras", 4, 8, 1, true, 0.10)
	tplA.OSLicensePerVCPUHourlyUSD = 0.046
	tplA.EphemeralIPHourlyUSD = 0.005
	tplA.DiskGBMonthlyUSD = 0.10
	tplA.BootDiskSizeGB = 100

	tplB := linuxTemplate(20, 1, "tpl-all-in", 4, 8, 1, true, 0.20)

	out := Plan(PlanInput{
		GlobalEnabled:      true,
		GlobalMaxInstances: 4,
		Now:                now,
		Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
		Templates:          []TemplateSnapshot{tplA, tplB},
		PendingJobs: []PendingJob{{
			ID: 1, RepoID: 100, RunID: 1,
			CreatedAt: now.Add(-2 * time.Minute),
			QueuedAt:  now.Add(-2 * time.Minute),
			Req:       testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
		}},
	})
	if len(out.Actions) != 1 || out.Actions[0].TemplateID != tplB.ID {
		t.Fatalf("计入 OS 授权/IP/系统盘等效单价后应优先选 tplB(%d)，实际 actions=%+v", tplB.ID, out.Actions)
	}
}

func TestPlanPreemptedJobFallsBackToOnDemandAndNeverStarves(t *testing.T) {
	t.Parallel()
	now := testNow()

	spotCheap := linuxTemplate(10, 1, "spot-4c", 4, 8, 2, true, 0.05)
	onDemand := linuxTemplate(20, 1, "ondemand-4c", 4, 8, 2, false, 0.25)

	runPlanCases(t, []planCase{
		{
			name: "PreemptedCount>=1 且存在可用按需模板时跳过更便宜的 Spot 回退按需",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{spotCheap, onDemand},
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 100, RunID: 1, PreemptedCount: 1,
					CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
					Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, onDemand.ID, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "PreemptedCount==0 仍选更便宜的 Spot",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{spotCheap, onDemand},
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 100, RunID: 1, PreemptedCount: 0,
					CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
					Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, spotCheap.ID, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "无按需模板时 PreemptedCount>=1 仍允许 Spot 兜底不饿死",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{spotCheap},
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 100, RunID: 1, PreemptedCount: 2,
					CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
					Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, spotCheap.ID, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "按需模板处于冷却期或达上限时仍允许 Spot 兜底不饿死",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates: func() []TemplateSnapshot {
					cool := now.Add(5 * time.Minute)
					odCool := onDemand
					odCool.CooldownUntil = &cool
					odFull := linuxTemplate(21, 1, "ondemand-full", 4, 8, 1, false, 0.25)
					odFull.MaxInstances = 1
					odFull.ActiveInstances = 1
					return []TemplateSnapshot{spotCheap, odCool, odFull}
				}(),
				PendingJobs: []PendingJob{{
					ID: 1, RepoID: 100, RunID: 1, PreemptedCount: 1,
					CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
					Req: testReq("linux/amd64", workflow.ExecutorOCI, 4, 8),
				}},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, spotCheap.ID, 1, TriggerMissing, []int64{1})
			},
		},
		{
			name: "Spot 混装不硬塞 PreemptedCount>=1 且存在可用按需模板的任务",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{spotCheap, onDemand},
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 100, RunID: 1, Priority: 2, PreemptedCount: 0,
						CreatedAt: now.Add(-3 * time.Minute), QueuedAt: now.Add(-3 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 100, RunID: 2, Priority: 1, PreemptedCount: 1,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				if len(out.Actions) != 2 {
					t.Fatalf("期望 2 条独立扩容动作（normal 走 Spot，preempted 走按需），实际 %+v", out.Actions)
				}
				if out.Actions[0].TemplateID != spotCheap.ID || !slices.Equal(out.Actions[0].JobIDs, []int64{1}) {
					t.Fatalf("动作 0 应仅装普通 job 1 到 Spot：%+v", out.Actions[0])
				}
				if out.Actions[1].TemplateID != onDemand.ID || !slices.Equal(out.Actions[1].JobIDs, []int64{2}) {
					t.Fatalf("动作 1 应把被抢占 job 2 路由到按需模板：%+v", out.Actions[1])
				}
			},
		},
		{
			name: "无可用按需模板时 Spot 混装仍可合并 PreemptedCount>=1 任务",
			in: PlanInput{
				GlobalEnabled:      true,
				GlobalMaxInstances: 4,
				Now:                now,
				Providers:          []ProviderSnapshot{gcpProvider(1, true, 4)},
				Templates:          []TemplateSnapshot{spotCheap},
				PendingJobs: []PendingJob{
					{
						ID: 1, RepoID: 100, RunID: 1, Priority: 2, PreemptedCount: 0,
						CreatedAt: now.Add(-3 * time.Minute), QueuedAt: now.Add(-3 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
					{
						ID: 2, RepoID: 100, RunID: 2, Priority: 1, PreemptedCount: 1,
						CreatedAt: now.Add(-2 * time.Minute), QueuedAt: now.Add(-2 * time.Minute),
						Req: testReq("linux/amd64", workflow.ExecutorOCI, 2, 4),
					},
				},
			},
			check: func(t *testing.T, out PlanOutput) {
				t.Helper()
				assertSingleAction(t, out, spotCheap.ID, 1, TriggerMissing, []int64{1, 2})
			},
		},
	})
}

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
