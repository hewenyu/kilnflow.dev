package scheduler

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func ociJob(sp workflow.Spec) Requirements {
	sp.Executor, sp.Platform = workflow.ExecutorOCI, "linux/arm64"
	return RequirementsOf(&cistore.Job{Executor: sp.Executor, Platform: sp.Platform, Spec: sp})
}

func TestNativeRunnerMismatch(t *testing.T) {
	t.Parallel()
	base := &NativeRunner{Name: "n", Pool: "default", Platforms: []string{"linux/arm64"}, Executors: []string{"oci"}}
	tests := []struct {
		name string
		req  Requirements
		want string
	}{
		{"pool 不匹配", ociJob(workflow.Spec{Pool: "gpu"}), "只允许在 pool gpu 上执行"},
		{"不支持的 executor", RequirementsOf(&cistore.Job{Executor: workflow.ExecutorHost, Platform: "linux/arm64"}), "不能用 host 执行"},
		{"没有的平台", RequirementsOf(&cistore.Job{Executor: workflow.ExecutorOCI, Platform: "linux/riscv64"}), "不能用 oci 执行 linux/riscv64"},
		{"缺少 buildkit", ociJob(workflow.Spec{BuildkitImage: "bk"}), "buildkit"},
		{"缺少 msvc", RequirementsOf(&cistore.Job{Executor: workflow.ExecutorOCI, Platform: "linux/arm64", Spec: workflow.Spec{MSVC: &workflow.MSVC{Arch: "x64"}}}), "msvc"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := base.Mismatch(tc.req); !strings.Contains(got, tc.want) {
				t.Fatalf("Mismatch = %q，期望包含 %q", got, tc.want)
			}
		})
	}
	if base.Mismatch(RequirementsOf(&cistore.Job{
		Executor: workflow.ExecutorOCI, Platform: "linux/arm64", Effects: true,
		Spec: workflow.Spec{Services: []workflow.ServiceSpec{{Name: "pg"}}},
	})) != "" {
		t.Fatal("常驻 Native Runner 应具备 services、effects")
	}
	if (&NativeRunner{Name: "eph", Pool: "default", Ephemeral: true, Spot: false, Platforms: []string{"linux/arm64"}, Executors: []string{"oci"}}).Mismatch(
		RequirementsOf(&cistore.Job{Executor: workflow.ExecutorOCI, Platform: "linux/arm64", Effects: true})) != "" {
		t.Fatal("非 Spot 临时 Runner 应允许执行 effects 任务")
	}
	spotRunner := &NativeRunner{Name: "spot-1", Pool: "default", Ephemeral: true, Spot: true, Platforms: []string{"linux/arm64"}, Executors: []string{"oci"}}
	if why := spotRunner.Mismatch(RequirementsOf(&cistore.Job{Executor: workflow.ExecutorOCI, Platform: "linux/arm64", Effects: true})); !strings.Contains(why, "Spot") || !strings.Contains(why, "effects") {
		t.Fatalf("Spot Runner 应拒绝 effects 任务，实际 = %q", why)
	}
	if why := spotRunner.Mismatch(RequirementsOf(&cistore.Job{
		Executor: workflow.ExecutorOCI, Platform: "linux/arm64",
		Spec: workflow.Spec{Services: []workflow.ServiceSpec{{Name: "pg"}}},
	})); why != "" {
		t.Fatalf("Spot Runner 应允许非 effects 的 services 任务，实际 = %q", why)
	}
}

// TestOutranksNativeRules 验证单机单任务择优规则：常驻 > 按需弹性 > Spot；常驻按容量大优先，弹性按容量小优先。
func TestOutranksNativeRules(t *testing.T) {
	t.Parallel()
	req := ociJob(workflow.Spec{CPU: 1, MemoryBytes: gib})
	mkNative := func(id int64, cpu float64, memGiB int64, eph, spot bool) *NativeRunner {
		return &NativeRunner{
			ID: id, Name: fmt.Sprintf("n%d", id), Pool: "default", Online: true, Ephemeral: eph, Spot: spot,
			Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
			Cap: &store.RunnerCapacity{Machine: store.Resources{CPU: cpu, Memory: memGiB * gib}, MaxJobs: 1},
		}
	}

	tests := []struct {
		name      string
		a, b      *NativeRunner
		wantAOver bool
	}{
		{"常驻优先于按需弹性", mkNative(1, 2, 4, false, false), mkNative(2, 16, 32, true, false), true},
		{"按需弹性优先于 Spot", mkNative(1, 16, 32, true, false), mkNative(2, 4, 8, true, true), true},
		{"常驻按 CPU 容量大优先", mkNative(1, 8, 16, false, false), mkNative(2, 4, 32, false, false), true},
		{"常驻同 CPU 按内存大优先", mkNative(1, 8, 32, false, false), mkNative(2, 8, 16, false, false), true},
		{"按需弹性按 CPU 容量小优先以留大机", mkNative(1, 4, 8, true, false), mkNative(2, 8, 16, true, false), true},
		{"Spot 按内存容量小优先以留大机", mkNative(1, 4, 8, true, true), mkNative(2, 4, 16, true, true), true},
		{"同级同容量并列不互让", mkNative(1, 4, 8, true, true), mkNative(2, 4, 8, true, true), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := OutranksNative(tc.a, tc.b, req); got != tc.wantAOver {
				t.Fatalf("OutranksNative(a, b) = %v，期望 %v", got, tc.wantAOver)
			}
			if tc.wantAOver && OutranksNative(tc.b, tc.a, req) {
				t.Fatal("违反反对称性：OutranksNative(b, a) 应为 false")
			}
		})
	}
}

// TestOutranksStrictWeakOrder 穷举校验 OutranksNative 满足严格弱序（非自反、反对称、传递性与等价传递性）。
func TestOutranksStrictWeakOrder(t *testing.T) {
	t.Parallel()
	req := ociJob(workflow.Spec{CPU: 1, MemoryBytes: gib})
	mkNative := func(id int64, cpu float64, memGiB int64, eph, spot bool) *NativeRunner {
		return &NativeRunner{
			ID: id, Name: fmt.Sprintf("n%d", id), Pool: "default", Online: true, Ephemeral: eph, Spot: spot,
			Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
			Cap: &store.RunnerCapacity{Machine: store.Resources{CPU: cpu, Memory: memGiB * gib}, MaxJobs: 1},
		}
	}

	items := []*NativeRunner{
		mkNative(1, 8, 16, false, false),
		mkNative(2, 8, 32, false, false),
		mkNative(3, 4, 16, false, false),
		mkNative(4, 4, 16, false, false),
		mkNative(5, 8, 16, true, false),
		mkNative(6, 4, 8, true, false),
		mkNative(7, 4, 16, true, false),
		mkNative(8, 2, 4, true, false),
		mkNative(9, 8, 16, true, true),
		mkNative(10, 4, 8, true, true),
		mkNative(11, 4, 16, true, true),
		mkNative(12, 2, 4, true, true),
	}
	equiv := func(a, b *NativeRunner) bool {
		return !OutranksNative(a, b, req) && !OutranksNative(b, a, req)
	}
	for i, a := range items {
		if OutranksNative(a, a, req) {
			t.Fatalf("违反非自反性：%s", a.Label())
		}
		for j, b := range items {
			ab := OutranksNative(a, b, req)
			ba := OutranksNative(b, a, req)
			if ab && ba {
				t.Fatalf("违反反对称性：%s vs %s", a.Label(), b.Label())
			}
			for k, c := range items {
				if ab && OutranksNative(b, c, req) && !OutranksNative(a, c, req) {
					t.Fatalf("违反传递性：[%d]%s > [%d]%s > [%d]%s", i, a.Label(), j, b.Label(), k, c.Label())
				}
				if equiv(a, b) && equiv(b, c) && !equiv(a, c) {
					t.Fatalf("违反等价传递性：[%d]%s ~ [%d]%s ~ [%d]%s", i, a.Label(), j, b.Label(), k, c.Label())
				}
			}
		}
	}
}

type fakeQuotas struct {
	repoOf  map[int64]int64
	running map[int64]int
	max     map[int64]int
}

func (q *fakeQuotas) Counts(j *cistore.Job) (QuotaCounts, error) {
	r := q.repoOf[j.ID]
	return QuotaCounts{RepoID: r, RepoRunning: q.running[r], RepoMax: q.max[r]}, nil
}

func cloneSnapshot(s *Snapshot) *Snapshot {
	out := &Snapshot{Natives: map[int64]*NativeRunner{}}
	for id, n := range s.Natives {
		c := *n
		out.Natives[id] = &c
	}
	return out
}

func randomSnapshot(rng *rand.Rand) *Snapshot {
	s := &Snapshot{Natives: map[int64]*NativeRunner{}}
	execs := [][]string{{"oci"}, {"host", "oci"}, {"oci", workflow.CapBuildkit}}
	for i := range 1 + rng.IntN(5) {
		eph := rng.IntN(2) == 0
		n := &NativeRunner{
			ID: int64(i + 1), Name: fmt.Sprintf("n%d", i+1), Pool: "default", Online: rng.IntN(5) > 0,
			Ephemeral: eph, Spot: eph && rng.IntN(2) == 0,
			Platforms: []string{"linux/arm64"}, Executors: execs[rng.IntN(len(execs))],
			Cap: &store.RunnerCapacity{Machine: store.Resources{CPU: float64(2 * (1 + rng.IntN(2))), Memory: 8 * gib}, MaxJobs: 1 + rng.IntN(4)},
		}
		if rng.IntN(3) == 0 {
			n.Running = 1
		}
		s.Natives[n.ID] = n
	}
	return s
}

func randomJobs(rng *rand.Rand, q *fakeQuotas) []*cistore.Job {
	var out []*cistore.Job
	for i := range 12 {
		sp := workflow.Spec{CPU: float64(rng.IntN(3)), MemoryBytes: int64(rng.IntN(3)) * gib}
		exec := workflow.ExecutorOCI
		if rng.IntN(4) == 0 {
			exec = workflow.ExecutorHost
			if rng.IntN(2) == 0 {
				sp.Secrets = []string{"TOKEN"}
			}
		}
		if rng.IntN(6) == 0 {
			sp.BuildkitImage = "bk"
		}
		id := int64(i + 1)
		out = append(out, &cistore.Job{
			ID: id, RunID: 1, JobName: fmt.Sprintf("j%d", i), Executor: exec, Platform: "linux/arm64",
			Effects: rng.IntN(5) == 0, Spec: sp,
		})
		q.repoOf[id] = int64(1 + rng.IntN(2))
	}
	return out
}

func selectAll(s *Snapshot, selfID int64, jobs []*cistore.Job, q *fakeQuotas) (*Selector, *NativeRunner) {
	r := s.Natives[selfID]
	sel := NewSelector(s, r, 0, q)
	if sel.Blocked() {
		return sel, r
	}
	for _, j := range jobs {
		if sel.Full() {
			break
		}
		if stop, _ := sel.Consider(j); stop {
			break
		}
	}
	return sel, r
}

// TestSelectorRandomSnapshots：固定种子的随机快照。对每台 Native Runner 作为触发方运行选择器，检查：
// 单次至多选中 1 个任务、忙碌机器不领新任务、满足容量和能力约束、Spot 不领 effects、仓库并发不超限且结果确定。
func TestSelectorRandomSnapshots(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(137, 32))
	for iter := range 300 {
		q := &fakeQuotas{repoOf: map[int64]int64{}, running: map[int64]int{1: rng.IntN(2)}, max: map[int64]int{1: 1 + rng.IntN(3), 2: 0}}
		base := randomSnapshot(rng)
		jobs := randomJobs(rng, q)
		for _, id := range slices.Sorted(maps.Keys(base.Natives)) {
			before := base.Natives[id]
			sel, r := selectAll(cloneSnapshot(base), id, jobs, q)
			again, _ := selectAll(cloneSnapshot(base), id, jobs, q)
			ctx := fmt.Sprintf("第 %d 轮、触发方 %s", iter, r.Label())
			if !slices.Equal(ids(sel.Chosen), ids(again.Chosen)) || !maps.Equal(sel.Skip, again.Skip) {
				t.Fatalf("%s：相同输入的结果不同：%v / %v\n%v\n%v", ctx, ids(sel.Chosen), ids(again.Chosen), sel.Skip, again.Skip)
			}
			checkSelection(t, ctx, before, sel.Chosen, q)
		}
	}
}

func ids(jobs []*cistore.Job) []int64 {
	out := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.ID)
	}
	return out
}

func checkSelection(t *testing.T, ctx string, n *NativeRunner, chosen []*cistore.Job, q *fakeQuotas) {
	t.Helper()
	if len(chosen) > 1 {
		t.Fatalf("%s：单机单任务上限为 1，实际选中 %d 个", ctx, len(chosen))
	}
	if n.Running > 0 && len(chosen) > 0 {
		t.Fatalf("%s：Runner 正在执行任务（Running=%d），不应再选中 %v", ctx, n.Running, ids(chosen))
	}
	for _, j := range chosen {
		if m := q.max[q.repoOf[j.ID]]; m > 0 && q.running[q.repoOf[j.ID]]+1 > m {
			t.Fatalf("%s：仓库 %d 已运行 %d、选中 1，超过上限 %d", ctx, q.repoOf[j.ID], q.running[q.repoOf[j.ID]], m)
		}
		if n.Spot && j.Effects {
			t.Fatalf("%s：Spot Runner 不应选中 effects job %d", ctx, j.ID)
		}
		req := RequirementsOf(j)
		if !n.Fits(req) {
			t.Fatalf("%s：选中 job %d 超出容量", ctx, j.ID)
		}
	}
}
