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
