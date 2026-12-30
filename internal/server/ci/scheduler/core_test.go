package scheduler

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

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
	if req := RequirementsOf(&cistore.Job{
		Executor: workflow.ExecutorHost, Platform: "darwin/arm64",
		Spec: workflow.Spec{Signing: &workflow.Signing{ProvisioningProfiles: []string{"vars-profile"}}},
	}); !req.Exclusive {
		t.Fatal("声明了 signing 的 host job（即使未引用 secrets）也应独占 Runner")
	}
}

// TestEphemeralBetterRanking 验证分层择优与临时机装箱规则：常驻 > 非 Spot 临时 > Spot 临时（同级按 Running 多、剩余小）。
func TestEphemeralBetterRanking(t *testing.T) {
	t.Parallel()
	req := ociJob(workflow.Spec{CPU: 1, MemoryBytes: gib})
	mkNative := func(id int64, cpu float64, memGiB int64, eph, spot bool, running int, usedCPU float64, usedMemGiB int64) *NativeRunner {
		used := map[string]store.Resources{}
		if usedCPU > 0 || usedMemGiB > 0 {
			used["oci"] = store.Resources{CPU: usedCPU, Memory: usedMemGiB * gib}
		}
		return &NativeRunner{
			ID: id, Name: fmt.Sprintf("n%d", id), Pool: "default", Online: true, Ephemeral: eph, Spot: spot,
			Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
			Cap:     &store.RunnerCapacity{Machine: store.Resources{CPU: cpu, Memory: memGiB * gib}, MaxJobs: 8},
			Used:    used,
			Running: running,
		}
	}
	snap := func(ns ...*NativeRunner) *Snapshot {
		s := &Snapshot{Natives: map[int64]*NativeRunner{}}
		for _, n := range ns {
			s.Natives[n.ID] = n
		}
		return s
	}
	label := func(r *NativeRunner, ok bool) string {
		if !ok {
			return ""
		}
		return r.Label()
	}

	tests := []struct {
		name string
		snap *Snapshot
		self int64
		want string
	}{
		{
			"常驻优先于临时（即使临时机更空闲）",
			snap(mkNative(1, 2, 4, false, false, 0, 0, 0), mkNative(2, 16, 32, true, false, 0, 0, 0)),
			2, "Runner n1",
		},
		{
			"常驻不让给临时",
			snap(mkNative(1, 2, 4, false, false, 0, 0, 0), mkNative(2, 16, 32, true, false, 0, 0, 0)),
			1, "",
		},
		{
			"非 Spot 临时优先于 Spot 临时",
			snap(mkNative(1, 4, 8, true, true, 2, 2, 4), mkNative(2, 4, 8, true, false, 0, 0, 0)),
			1, "Runner n2",
		},
		{
			"临时机装箱：忙碌临时机优先于空闲临时机",
			snap(mkNative(1, 8, 16, true, true, 0, 0, 0), mkNative(2, 8, 16, true, true, 1, 2, 4)),
			1, "Runner n2",
		},
		{
			"临时机装箱：Running 相同且非零时剩余 CPU 更小者优先",
			snap(mkNative(1, 8, 16, true, true, 1, 2, 4), mkNative(2, 8, 16, true, true, 1, 4, 4)),
			1, "Runner n2",
		},
		{
			"临时机装箱：Running 和剩余 CPU 均相同时剩余内存更小者优先",
			snap(mkNative(1, 8, 16, true, true, 1, 4, 4), mkNative(2, 8, 16, true, true, 1, 4, 8)),
			1, "Runner n2",
		},
		{
			"两台空闲临时机互不让位（避免乒乓）",
			snap(mkNative(1, 4, 8, true, true, 0, 0, 0), mkNative(2, 8, 16, true, true, 0, 0, 0)),
			2, "",
		},
		{
			"空闲临时机并列时按较低 ID 稳定选中",
			snap(mkNative(5, 8, 16, true, false, 0, 0, 0), mkNative(3, 4, 8, true, false, 0, 0, 0), mkNative(9, 8, 16, true, true, 0, 0, 0)),
			9, "Runner n3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := label(tc.snap.Better(tc.snap.Natives[tc.self], req)); got != tc.want {
				t.Fatalf("Better = %q，期望 %q", got, tc.want)
			}
		})
	}
}

// TestOutranksStrictWeakOrder 穷举校验 OutranksNative 满足严格弱序（非自反、反对称、传递性与等价传递性）。
func TestOutranksStrictWeakOrder(t *testing.T) {
	t.Parallel()
	req := ociJob(workflow.Spec{CPU: 1, MemoryBytes: gib})
	mkNative := func(id int64, cpu float64, memGiB int64, eph, spot bool, running int, usedCPU float64, usedMemGiB int64) *NativeRunner {
		return &NativeRunner{
			ID: id, Name: fmt.Sprintf("n%d", id), Pool: "default", Online: true, Ephemeral: eph, Spot: spot,
			Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
			Cap:     &store.RunnerCapacity{Machine: store.Resources{CPU: cpu, Memory: memGiB * gib}, MaxJobs: 8},
			Used:    map[string]store.Resources{"oci": {CPU: usedCPU, Memory: usedMemGiB * gib}},
			Running: running,
		}
	}

	items := []*NativeRunner{
		mkNative(1, 8, 16, false, false, 0, 0, 0),
		mkNative(2, 8, 32, false, false, 0, 0, 0),
		mkNative(3, 4, 16, false, false, 0, 0, 0),
		mkNative(4, 4, 16, false, false, 1, 0, 0),
		mkNative(5, 8, 16, true, false, 2, 4, 8),
		mkNative(6, 8, 16, true, false, 2, 2, 8),
		mkNative(7, 8, 16, true, false, 1, 4, 10),
		mkNative(8, 8, 16, true, false, 1, 4, 6),
		mkNative(9, 8, 16, true, false, 0, 0, 0),
		mkNative(10, 4, 8, true, false, 0, 0, 0),
		mkNative(11, 8, 16, true, true, 2, 4, 8),
		mkNative(12, 8, 16, true, true, 1, 2, 4),
		mkNative(13, 8, 16, true, true, 0, 0, 0),
		mkNative(14, 4, 8, true, true, 0, 0, 0),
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

func TestBetterRanking(t *testing.T) {
	t.Parallel()
	req := ociJob(workflow.Spec{CPU: 1, MemoryBytes: gib})
	native := func(id int64, cpu float64) *NativeRunner {
		return &NativeRunner{
			ID: id, Name: fmt.Sprintf("n%d", id), Pool: "default", Online: true, Platforms: []string{"linux/arm64"}, Executors: []string{"oci"},
			Cap: &store.RunnerCapacity{Machine: store.Resources{CPU: cpu, Memory: 64 * gib}}, Used: map[string]store.Resources{},
		}
	}
	snap := func(ns ...*NativeRunner) *Snapshot {
		s := &Snapshot{Natives: map[int64]*NativeRunner{}}
		for _, n := range ns {
			s.Natives[n.ID] = n
		}
		return s
	}
	label := func(r *NativeRunner, ok bool) string {
		if !ok {
			return ""
		}
		return r.Label()
	}
	tests := []struct {
		name string
		snap *Snapshot
		self int64
		want string
	}{
		{"空闲更多者优先", snap(native(1, 2), native(2, 8)), 1, "Runner n2"},
		{"与 self 并列不让", snap(native(1, 8), native(2, 8)), 2, ""},
		{"Native 并列时 ID 小者", snap(native(5, 2), native(9, 8), native(7, 8)), 5, "Runner n7"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := label(tc.snap.Better(tc.snap.Natives[tc.self], req)); got != tc.want {
				t.Fatalf("Better = %q，期望 %q", got, tc.want)
			}
		})
	}
	s := snap(native(1, 2), native(2, 8))
	s.Natives[2].Online = false
	if b, ok := s.Better(s.Natives[1], req); ok {
		t.Fatalf("离线的 Runner 不应让：%s", b.Label())
	}
	s.Natives[2].Online = true
	s.Natives[2].Drain = true
	if b, ok := s.Better(s.Natives[1], req); ok {
		t.Fatalf("暂停的 Runner 不应让：%s", b.Label())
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
		c.Used = maps.Clone(n.Used)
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
			Platforms: []string{"linux/arm64"}, Executors: execs[rng.IntN(len(execs))], Used: map[string]store.Resources{},
			Cap: &store.RunnerCapacity{Machine: store.Resources{CPU: float64(2 * (1 + rng.IntN(2))), Memory: 8 * gib}, MaxJobs: 1 + rng.IntN(4)},
		}
		if rng.IntN(3) == 0 {
			n.Running, n.Used["oci"] = 1, store.Resources{CPU: 1, Memory: gib}
		}
		if rng.IntN(8) == 0 {
			n.Exclusive, n.Running = 1, n.Running+1
		}
		s.Natives[n.ID] = n
	}
	return s
}

func randomJobs(rng *rand.Rand, now time.Time, q *fakeQuotas) []*cistore.Job {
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
		queued := now.Add(-time.Duration(rng.IntN(20)) * time.Second)
		id := int64(i + 1)
		out = append(out, &cistore.Job{
			ID: id, RunID: 1, JobName: fmt.Sprintf("j%d", i), Executor: exec, Platform: "linux/arm64",
			Effects: rng.IntN(5) == 0, Spec: sp, QueuedAt: &queued,
		})
		q.repoOf[id] = int64(1 + rng.IntN(2))
	}
	return out
}

func selectAll(s *Snapshot, selfID int64, jobs []*cistore.Job, now time.Time, maxJobs int, q *fakeQuotas) (*Selector, *NativeRunner) {
	r := s.Natives[selfID]
	sel := NewSelector(s, r, now, maxJobs, 0, q)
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

// TestSelectorRandomSnapshots：固定种子的随机快照。对每台 Native Runner 作为触发方运行选择器，检查：选中的 job 不超过容量、槽位，
// 独占的 job 单独占用一台空闲的 Runner，Spot Runner 不领 effects job，仓库并发不超过上限；相同输入的选择结果和跳过原因相同。
func TestSelectorRandomSnapshots(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(137, 32))
	now := time.Unix(1_700_000_000, 0)
	for iter := range 300 {
		q := &fakeQuotas{repoOf: map[int64]int64{}, running: map[int64]int{1: rng.IntN(2)}, max: map[int64]int{1: 1 + rng.IntN(3), 2: 0}}
		base := randomSnapshot(rng)
		jobs := randomJobs(rng, now, q)
		maxJobs := 1 + rng.IntN(4)
		for _, id := range slices.Sorted(maps.Keys(base.Natives)) {
			before := base.Natives[id]
			sel, r := selectAll(cloneSnapshot(base), id, jobs, now, maxJobs, q)
			again, _ := selectAll(cloneSnapshot(base), id, jobs, now, maxJobs, q)
			ctx := fmt.Sprintf("第 %d 轮、触发方 %s", iter, r.Label())
			if !slices.Equal(ids(sel.Chosen), ids(again.Chosen)) || !maps.Equal(sel.Skip, again.Skip) {
				t.Fatalf("%s：相同输入的结果不同：%v / %v\n%v\n%v", ctx, ids(sel.Chosen), ids(again.Chosen), sel.Skip, again.Skip)
			}
			checkSelection(t, ctx, before, sel.Chosen, maxJobs, q)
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

func checkSelection(t *testing.T, ctx string, n *NativeRunner, chosen []*cistore.Job, maxJobs int, q *fakeQuotas) {
	t.Helper()
	if len(chosen) > maxJobs {
		t.Fatalf("%s：选中 %d 个，超过请求的 %d 个", ctx, len(chosen), maxJobs)
	}
	perRepo := map[int64]int{}
	for _, j := range chosen {
		perRepo[q.repoOf[j.ID]]++
	}
	for repo, count := range perRepo {
		if m := q.max[repo]; m > 0 && q.running[repo]+count > m {
			t.Fatalf("%s：仓库 %d 已运行 %d、选中 %d，超过上限 %d", ctx, repo, q.running[repo], count, m)
		}
	}
	if n.Exclusive > 0 && len(chosen) > 0 {
		t.Fatalf("%s：Runner 正在执行独占 job，仍选中 %v", ctx, ids(chosen))
	}
	if n.Cap.MaxJobs > 0 && len(chosen) > 0 && n.Running+len(chosen) > n.Cap.MaxJobs {
		t.Fatalf("%s：Runner 已有 %d、选中 %d，超过 max_jobs %d", ctx, n.Running, len(chosen), n.Cap.MaxJobs)
	}
	used := maps.Clone(n.Used)
	var total store.Resources
	for _, u := range used {
		total = total.Add(u)
	}
	for _, j := range chosen {
		if n.Spot && j.Effects {
			t.Fatalf("%s：Spot Runner 不应选中 effects job %d", ctx, j.ID)
		}
		req := RequirementsOf(j)
		if req.Exclusive && (len(chosen) > 1 || n.Running > 0) {
			t.Fatalf("%s：独占的 job %d 没有单独占用空闲的 Runner（选中 %v，已有 %d）", ctx, j.ID, ids(chosen), n.Running)
		}
		used[string(req.Executor)] = used[string(req.Executor)].Add(req.Resources)
		total = total.Add(req.Resources)
		if !n.Cap.ExecutorCapacity(string(req.Executor)).Covers(used[string(req.Executor)]) || !n.Cap.Allocatable().Covers(total) {
			t.Fatalf("%s：选中 %v 后超过容量（%s 用 %s，合计 %s）", ctx, ids(chosen), req.Executor, used[string(req.Executor)], total)
		}
	}
}
