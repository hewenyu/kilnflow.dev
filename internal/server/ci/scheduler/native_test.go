package scheduler

import (
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestFleetRunnerMismatch(t *testing.T) {
	newRunner := func() *NativeRunner {
		return &NativeRunner{Name: "mac", Pool: "default", Platforms: []string{"darwin/arm64", "linux/arm64"}, Executors: []string{"host", "oci"}}
	}
	job := func(exec workflow.ExecutorKind, platform string, sp workflow.Spec) *cistore.Job {
		return &cistore.Job{Executor: exec, Platform: platform, Spec: sp}
	}
	tests := []struct {
		name  string
		setup func(f *NativeRunner)
		j     *cistore.Job
		ok    bool
	}{
		{"host 原生平台", nil, job(workflow.ExecutorHost, "darwin/arm64", workflow.Spec{}), true},
		{"host 非原生平台", nil, job(workflow.ExecutorHost, "linux/arm64", workflow.Spec{}), false},
		{"没有的平台", nil, job(workflow.ExecutorOCI, "linux/amd64", workflow.Spec{}), false},
		{"没有的 executor", func(f *NativeRunner) { f.Executors = []string{"host"} }, job(workflow.ExecutorOCI, "linux/arm64", workflow.Spec{}), false},
		{"oci 只执行 linux", nil, job(workflow.ExecutorOCI, "darwin/arm64", workflow.Spec{}), false},
		{"oci linux", nil, job(workflow.ExecutorOCI, "linux/arm64", workflow.Spec{}), true},
		{"pool 不匹配", nil, job(workflow.ExecutorHost, "darwin/arm64", workflow.Spec{Pool: "gpu"}), false},
		{"buildkit 需要 Runner 开启", nil, job(workflow.ExecutorOCI, "linux/arm64", workflow.Spec{BuildkitImage: "bk"}), false},
		{"buildkit 已开启", func(f *NativeRunner) { f.Executors = append(f.Executors, workflow.CapBuildkit) }, job(workflow.ExecutorOCI, "linux/arm64", workflow.Spec{BuildkitImage: "bk"}), true},
		{"signing 需要 Runner 支持", nil, job(workflow.ExecutorHost, "darwin/arm64", workflow.Spec{Signing: &workflow.Signing{}}), false},
		{"signing 已支持", func(f *NativeRunner) { f.Executors = append(f.Executors, workflow.CapSigning) }, job(workflow.ExecutorHost, "darwin/arm64", workflow.Spec{Signing: &workflow.Signing{}}), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunner()
			if tc.setup != nil {
				tc.setup(f)
			}
			if why := f.Mismatch(RequirementsOf(tc.j)); (why == "") != tc.ok {
				t.Fatalf("mismatch = %q，期望可执行 = %v", why, tc.ok)
			}
		})
	}
}

// 有效容量：机器规格 - 预留，再与 executor 的固定上限取较小值；所有 executor 合计也不超过总量。
// 已知容量时严格按账本判断（空闲也不例外）；旧版 Runner 按上报的空闲资源，没有上报时不判断。
func TestFleetRunnerFits(t *testing.T) {
	gib := int64(1 << 30)
	reqOf := func(exec workflow.ExecutorKind, cpu float64, mem int64) Requirements {
		return RequirementsOf(&cistore.Job{Executor: exec, Spec: workflow.Spec{CPU: cpu, MemoryBytes: mem}})
	}
	arm := &NativeRunner{Cap: &store.RunnerCapacity{
		Machine: store.Resources{CPU: 4, Memory: 24 * gib}, Reserved: store.Resources{CPU: 0, Memory: 2 * gib},
		Limits: map[string]store.Resources{"host": {CPU: 2, Memory: 6 * gib}}, MaxJobs: 4,
	}}
	if got := arm.Cap.ExecutorCapacity("host"); got != (store.Resources{CPU: 2, Memory: 6 * gib}) {
		t.Errorf("host 容量 = %v", got)
	}
	if got := arm.Cap.ExecutorCapacity("oci"); got != (store.Resources{CPU: 4, Memory: 22 * gib}) {
		t.Errorf("oci 容量 = %v", got)
	}
	if arm.Fits(reqOf("host", 2, 8*gib)) {
		t.Error("host job 不能超过 cgroup 的 MemoryMax")
	}
	if !arm.Fits(reqOf("oci", 2, 8*gib)) {
		t.Error("oci job 不受 host 的上限约束")
	}
	arm.Add(reqOf("oci", 3, 8*gib))
	if arm.Fits(reqOf("host", 2, gib)) {
		t.Error("所有 executor 合计不能超过机器规格 - 预留（剩 1 CPU）")
	}
	if !arm.Fits(reqOf("host", 1, gib)) {
		t.Error("剩余 1 CPU 时应能放下 1 CPU 的 job")
	}
	small := &NativeRunner{Cap: &store.RunnerCapacity{Machine: store.Resources{CPU: 2, Memory: 2062835712}}}
	if small.Fits(reqOf("oci", 2, 4*gib)) {
		t.Error("2C2G 的机器不能领取 4GiB 的 job（即使空闲）")
	}
	if !small.Fits(reqOf("oci", 1, gib)) {
		t.Error("2C2G 的机器应能领取 1C1G 的 job")
	}
	legacy := &NativeRunner{LegacyFree: &store.Resources{CPU: 2, Memory: 2 * gib}}
	if legacy.Fits(reqOf("oci", 2, 4*gib)) || !legacy.Fits(reqOf("oci", 2, 2*gib)) {
		t.Error("旧版 Runner 按上报的空闲资源严格判断")
	}
	if !(&NativeRunner{}).Fits(reqOf("oci", 64, 512*gib)) {
		t.Error("没有上报资源的旧版 Runner 不按资源判断")
	}
}

func TestFleetRunnerNominalTierMatching(t *testing.T) {
	t.Parallel()
	const gib = int64(1 << 30)
	real78 := 78 * gib / 10
	reqOf := func(exec workflow.ExecutorKind, cpu float64, mem int64, strict bool) Requirements {
		return RequirementsOf(&cistore.Job{
			Platform: "linux/amd64",
			Executor: exec,
			Spec:     workflow.Spec{CPU: cpu, MemoryBytes: mem, ResourcesStrict: strict},
		})
	}
	ephemeral4C8G := &NativeRunner{
		ID: 1, Name: "ep-4c8g", Pool: "default", Online: true, Ephemeral: true,
		Platforms: []string{"linux/amd64"}, Executors: []string{"host", "oci"},
		Cap: &store.RunnerCapacity{
			Machine: store.Resources{CPU: 4, Memory: real78},
			Limits:  map[string]store.Resources{"oci": {CPU: 4, Memory: real78}},
			MaxJobs: 1,
			Nominal: &store.Resources{CPU: 4, Memory: 8 * gib},
		},
		Used: map[string]store.Resources{},
	}

	if !ephemeral4C8G.AcceptsNow(reqOf(workflow.ExecutorOCI, 4, 8*gib, false)) {
		t.Fatal("4C8G 独占弹性机实测 7.8 GiB 应接受非严格 4C/8GiB 请求")
	}
	if ephemeral4C8G.AcceptsNow(reqOf(workflow.ExecutorOCI, 4, 9*gib, false)) {
		t.Fatal("4C8G 独占弹性机不应接受超标称 4C/9GiB 请求")
	}
	if ephemeral4C8G.AcceptsNow(reqOf(workflow.ExecutorOCI, 4, 8*gib, true)) {
		t.Fatal("4C8G 独占弹性机实测 7.8 GiB 不应接受 strict 4C/8GiB 请求")
	}

	snap := &Snapshot{Natives: map[int64]*NativeRunner{1: ephemeral4C8G}}
	strictReason := snap.WaitReason(reqOf(workflow.ExecutorOCI, 4, 8*gib, true))
	if !containsAll(strictReason, "实际可用", "标称套餐", "严格模式") {
		t.Fatalf("strict 等待原因应同时展示实际可用与标称套餐，实际：%s", strictReason)
	}
	oversizeReason := snap.WaitReason(reqOf(workflow.ExecutorOCI, 4, 9*gib, false))
	if !containsAll(oversizeReason, "标称套餐", "实际可用") {
		t.Fatalf("非严格超档等待原因应同时展示标称套餐与实际可用，实际：%s", oversizeReason)
	}

	ephemeral4C8G.Add(reqOf(workflow.ExecutorOCI, 4, 8*gib, false))
	if ephemeral4C8G.Fits(reqOf(workflow.ExecutorOCI, 1, gib, false)) {
		t.Fatal("独占机运行中（Running > 0）不得再接第二个任务")
	}

	permanent := &NativeRunner{
		ID: 2, Name: "perm-4c8g", Pool: "default", Online: true, Ephemeral: false,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		Cap: &store.RunnerCapacity{
			Machine: store.Resources{CPU: 4, Memory: real78},
			MaxJobs: 1,
			Nominal: &store.Resources{CPU: 4, Memory: 8 * gib},
		},
	}
	if permanent.AcceptsNow(reqOf(workflow.ExecutorOCI, 4, 8*gib, false)) {
		t.Fatal("常驻机即使带 Nominal 也不得按标称放行")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !containsStr(s, sub) {
			return false
		}
	}
	return true
}

func containsStr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
