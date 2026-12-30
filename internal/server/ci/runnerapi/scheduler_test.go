package runnerapi

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// 领取即 running（PLAN #14.1）：同一个事务中置为 running、epoch+1、签发租约、创建 attempt，并写入 Check Run 同步记录。
func TestService_Acquire_claim(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	id := h.pendingJob(func(j *jobRow) {
		j.spec.Secrets = []string{"TOKEN"}
		j.spec.Env = map[string]string{"A": "1"}
	})
	before := time.Now()
	resp, err := r.h.client.Acquire(t.Context(), withAuth(r.token, &runnerv1.AcquireRequest{State: r.state, MaxJobs: 1, RequestId: "req-claim"}))
	if err != nil {
		t.Fatalf("Acquire：%v", err)
	}
	if len(resp.Msg.Jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d 个", len(resp.Msg.Jobs))
	}
	spec := resp.Msg.Jobs[0]
	s := h.job(id)
	if s.State != store.JobRunning || s.Epoch != 1 || s.AttemptCount != 1 || s.Attempt == nil {
		t.Fatalf("领取后 job 应为 running、epoch 1、第 1 次尝试：%+v", s)
	}
	if s.Lease == nil || s.Lease.Before(before.Add(testLeaseTTL-5*time.Second)) || s.Lease.After(time.Now().Add(testLeaseTTL+5*time.Second)) {
		t.Fatalf("租约应约为 %v 后到期：%v", testLeaseTTL, s.Lease)
	}
	if s.Reason != "在 Runner "+r.name+" 上执行" {
		t.Fatalf("原因：%q", s.Reason)
	}
	if spec.Ref.AttemptId != *s.Attempt || spec.Ref.Epoch != 1 || spec.JobId != id {
		t.Fatalf("JobSpec 的 Ref %+v 应与 attempt %d、epoch 1 一致", spec.Ref, *s.Attempt)
	}
	if spec.LeaseTtlSeconds != int32(testLeaseTTL/time.Second) || spec.TimeoutSeconds != 600 || spec.Executor.Kind != "oci" ||
		len(spec.Steps) != 1 || spec.Env["A"] != "1" || len(spec.SecretNames) != 1 || !spec.NeedsCredentials {
		t.Fatalf("JobSpec 内容不对：%+v", spec)
	}
	var runner int64
	var requestID string
	if err := h.db.QueryRow(t.Context(), `SELECT runner_id, acquire_request_id FROM attempts WHERE id=$1 AND job_id=$2 AND epoch=1`, *s.Attempt, id).
		Scan(&runner, &requestID); err != nil {
		t.Fatalf("应创建 attempt：%v", err)
	}
	if runner != r.id || requestID != "req-claim" {
		t.Fatalf("attempt 的 Runner %d、request_id %q", runner, requestID)
	}
	var outbox, started int
	if err := h.db.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM outbox WHERE dedupe_key=$1),
		(SELECT count(*) FROM run_reruns rr JOIN jobs j ON j.run_id=rr.run_id WHERE j.id=$2 AND rr.started_at IS NOT NULL)`,
		fmt.Sprintf("checkrun:job:%d", id), id).Scan(&outbox, &started); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 || started != 1 {
		t.Fatalf("应写入 Check Run 同步记录（%d）并记录 rerun 开始时间（%d）", outbox, started)
	}
}

func TestAcquireSourceInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		useDefault bool
		inputs     []string
		wantSource bool
	}{
		{"省略", true, nil, true},
		{"空列表", false, []string{}, false},
		{"指定目录", false, []string{"src/"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			r := h.enrollRunner()
			h.pendingJob(func(j *jobRow) {
				j.spec.InputsDefault, j.spec.Inputs = tc.useDefault, tc.inputs
			})
			src := r.mustAcquire(1, 1)[0].Source
			m := workflow.NewInputMatcher(src.Inputs)
			if m.Match("src/main.go") != tc.wantSource || m.Match("README.md") != tc.useDefault || m.Match(".kiln/workflows/ci.yml") {
				t.Errorf("领取后检出范围错误，收到 inputs=%#v", src.Inputs)
			}
		})
	}
}

// 幂等领取（PLAN #6.1）：同一个 request_id 重试（例如响应丢失）时返回已经分配的那批 job，不再领取新的。
func TestService_Acquire_idempotentRequestID(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	id := h.pendingJob()
	acquire := func() []*runnerv1.JobSpec {
		t.Helper()
		resp, err := h.client.Acquire(t.Context(), withAuth(r.token, &runnerv1.AcquireRequest{State: r.state, MaxJobs: 2, RequestId: "req-same"}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.Jobs
	}
	first := acquire()
	if len(first) != 1 || first[0].JobId != id {
		t.Fatalf("第一次应领取 job %d：%+v", id, first)
	}
	h.pendingJob()
	again := acquire()
	if len(again) != 1 || again[0].Ref.AttemptId != first[0].Ref.AttemptId || again[0].Ref.Epoch != 1 {
		t.Fatalf("同一个 request_id 应返回同一个 attempt：%+v", again)
	}
	if s := h.job(id); s.Epoch != 1 || s.AttemptCount != 1 {
		t.Fatalf("重试不应再次领取：%+v", s)
	}
	// 这批 job 结束后再用同一个 request_id：不再返回它们，按新的请求领取
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, id)
	if next := acquire(); len(next) != 1 || next[0].JobId == id {
		t.Fatalf("已结束的 job 不应再返回：%+v", next)
	}
}

// 多个 pending job：按优先级领取，最多 max_jobs 个；max_jobs 为 0 时立即返回。
func TestService_Acquire_maxJobsAndPriority(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	low := h.addJob(run, func(j *jobRow) { j.priority = 1 })
	high := h.addJob(run, func(j *jobRow) { j.priority = 3 })
	mid := h.addJob(run, func(j *jobRow) { j.priority = 2 })

	r.mustAcquire(0, 0)
	jobs := r.mustAcquire(2, 2)
	if jobs[0].JobId != high || jobs[1].JobId != mid {
		t.Fatalf("应按优先级领取 %d、%d，实际 %d、%d", high, mid, jobs[0].JobId, jobs[1].JobId)
	}
	if s := h.job(low); s.State != store.JobPending {
		t.Fatalf("超过 max_jobs 的 job 应保持 pending：%s", s.State)
	}
}

// 长轮询：没有 job 时等到超时返回空；等待期间有 job 进入队列（notify.Hub 唤醒）时立即领取。
func TestService_Acquire_longPoll(t *testing.T) {
	t.Parallel()
	t.Run("超时返回空", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t) // 长轮询 50ms
		r := h.enrollRunner()
		start := time.Now()
		r.mustAcquire(1, 0)
		if d := time.Since(start); d < 50*time.Millisecond {
			t.Fatalf("没有 job 时应等到长轮询超时，实际只等了 %v", d)
		}
	})
	t.Run("被唤醒后领取", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(o *harnessOpts) { o.longPoll = time.Minute })
		r := h.enrollRunner()
		run := h.addRun(h.addRepo())
		type result struct {
			resp *connect.Response[runnerv1.AcquireResponse]
			err  error
		}
		done := make(chan result, 1)
		go func() {
			resp, err := h.client.Acquire(waitCtx(t, 30*time.Second), withAuth(r.token, &runnerv1.AcquireRequest{State: r.state, MaxJobs: 1, RequestId: "poll"}))
			done <- result{resp, err}
		}()
		// 先入队再唤醒：无论 Acquire 此时在查询还是在等待，都能领到这个 job
		id := h.addJob(run)
		h.hub.All()
		res := <-done
		if res.err != nil {
			t.Fatalf("Acquire：%v", res.err)
		}
		if len(res.resp.Msg.Jobs) != 1 || res.resp.Msg.Jobs[0].JobId != id {
			t.Fatalf("唤醒后应领到 job %d：%+v", id, res.resp.Msg.Jobs)
		}
	})
}

// 按 pool、平台、executor、buildkit 过滤：不匹配的 job 不领取。
func TestService_Acquire_filters(t *testing.T) {
	t.Parallel()
	oci, host := []string{"oci"}, []string{"host", "oci"}
	tests := []struct {
		name   string
		runner []func(*runnerOpts)
		job    []func(*jobRow)
		claim  bool
	}{
		{"oci linux", nil, nil, true},
		{"平台不支持", nil, []func(*jobRow){onPlatform(workflow.ExecutorOCI, "linux/amd64")}, false},
		{"executor 不支持", []func(*runnerOpts){withPlatforms([]string{"host"}, "linux/arm64")}, nil, false},
		{
			"oci 只执行 linux",
			[]func(*runnerOpts){withPlatforms(host, "darwin/arm64", "linux/arm64")},
			[]func(*jobRow){onPlatform(workflow.ExecutorOCI, "darwin/arm64")},
			false,
		},
		{
			"host 原生平台",
			[]func(*runnerOpts){withPlatforms(host, "darwin/arm64", "linux/arm64")},
			[]func(*jobRow){onPlatform(workflow.ExecutorHost, "darwin/arm64")},
			true,
		},
		{
			"host 非原生平台",
			[]func(*runnerOpts){withPlatforms(host, "darwin/arm64", "linux/arm64")},
			[]func(*jobRow){onPlatform(workflow.ExecutorHost, "linux/arm64")},
			false,
		},
		{"job 指定其他 pool", nil, []func(*jobRow){func(j *jobRow) { j.spec.Pool = "gpu" }}, false},
		{"job 指定本 pool", []func(*runnerOpts){withPool("gpu")}, []func(*jobRow){func(j *jobRow) { j.spec.Pool = "gpu" }}, true},
		{"没有指定 pool 的 job 任何 pool 都能领", []func(*runnerOpts){withPool("gpu")}, nil, true},
		{
			"buildkit 需要 Runner 开启",
			[]func(*runnerOpts){withPlatforms(oci, "linux/arm64")},
			[]func(*jobRow){func(j *jobRow) { j.spec.BuildkitImage = "moby/buildkit" }},
			false,
		},
		{
			"buildkit 已开启",
			[]func(*runnerOpts){withPlatforms([]string{"oci", workflow.CapBuildkit}, "linux/arm64")},
			[]func(*jobRow){func(j *jobRow) { j.spec.BuildkitImage = "moby/buildkit" }},
			true,
		},
		{
			"signing 需要 Runner 支持",
			[]func(*runnerOpts){withPlatforms([]string{"host"}, "darwin/arm64")},
			[]func(*jobRow){onPlatform(workflow.ExecutorHost, "darwin/arm64"), withSigning},
			false,
		},
		{
			"signing 已支持",
			[]func(*runnerOpts){withPlatforms([]string{"host", workflow.CapSigning}, "darwin/arm64")},
			[]func(*jobRow){onPlatform(workflow.ExecutorHost, "darwin/arm64"), withSigning},
			true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			r := h.enrollRunner(tc.runner...)
			id := h.pendingJob(tc.job...)
			want := 0
			if tc.claim {
				want = 1
			}
			r.mustAcquire(1, want)
			if got := h.job(id).State; (got == store.JobRunning) != tc.claim {
				t.Fatalf("job 状态 %s，期望被领取 = %v", got, tc.claim)
			}
		})
	}
}

// 资源（旧版 Runner，没有上报容量）：按上报的空闲资源严格过滤（记录跳过原因），空闲时也一样；
// 上报的 CPU 不是有限值时当作没有上报，不按资源过滤。
func TestService_Acquire_resources(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		running int32
		free    *runnerv1.Resources
		claim   bool
	}{
		{"忙且资源不足", 1, &runnerv1.Resources{Cpu: 1, MemoryBytes: 8 << 30}, false},
		{"忙但资源足够", 1, &runnerv1.Resources{Cpu: 8, MemoryBytes: 8 << 30}, true},
		{"忙且内存不足", 1, &runnerv1.Resources{Cpu: 8, MemoryBytes: 1 << 30}, false},
		{"空闲时也按资源过滤", 0, &runnerv1.Resources{Cpu: 1, MemoryBytes: 1 << 30}, false},
		{"空闲且资源足够", 0, &runnerv1.Resources{Cpu: 4, MemoryBytes: 4 << 30}, true},
		{"CPU 为 NaN 时不按资源过滤", 1, &runnerv1.Resources{Cpu: math.NaN(), MemoryBytes: 1 << 30}, true},
		{"CPU 为无穷大时不按资源过滤", 1, &runnerv1.Resources{Cpu: math.Inf(1), MemoryBytes: 1 << 30}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			r := h.enrollRunner()
			r.state.RunningJobs, r.state.Free = tc.running, tc.free
			id := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 4, 4<<30 })
			want := 0
			if tc.claim {
				want = 1
			}
			r.mustAcquire(1, want)
			if !tc.claim {
				h.wantSkip(id, "需要 4 CPU / 4.0 GiB")
			}
			// touchRunner 记录上报的资源：非有限的 CPU 不写入（不能编码为 JSON）
			var caps map[string]any
			var raw []byte
			if err := h.db.QueryRow(t.Context(), `SELECT capabilities FROM ci_runners WHERE runner_id=$1`, r.id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &caps); err != nil {
				t.Fatal(err)
			}
			_, hasCPU := caps["free_cpu"]
			finite := !math.IsNaN(tc.free.Cpu) && !math.IsInf(tc.free.Cpu, 0)
			if hasCPU != finite || caps["free_memory"] == nil {
				t.Fatalf("capabilities = %v，期望包含 free_cpu = %v、包含 free_memory", caps, finite)
			}
		})
	}
}

// 仓库并发上限：同一仓库 running 的 job 数（包括本次已选中的）达到上限后不再领取。
func TestService_Acquire_repoConcurrency(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	repo := h.addRepo(func(o *repoOpts) { o.maxConcurrency = 1 })
	run := h.addRun(repo)
	first := h.addJob(run, func(j *jobRow) { j.priority = 2 })
	second := h.addJob(run)
	other := h.pendingJob() // 另一个仓库，不受影响

	jobs := r.mustAcquire(3, 2)
	if jobs[0].JobId != first || jobs[1].JobId != other {
		t.Fatalf("应领取 %d 和其他仓库的 %d，实际 %d、%d", first, other, jobs[0].JobId, jobs[1].JobId)
	}
	h.wantSkip(second, "仓库并发上限 1")

	// 下一次领取时第一个仍在运行：仍然跳过
	r.mustAcquire(1, 0)
	h.wantSkip(second, "仓库并发上限 1")
}

// 矩阵的 max-parallel：同一个 job 名的变体同时运行的数量受限。
func TestService_Acquire_maxParallel(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	variant := func(os string) func(*jobRow) {
		return func(j *jobRow) {
			j.name, j.matrix, j.spec.MaxParallel = "build", map[string]any{"os": os}, 1
		}
	}
	a := h.addJob(run, variant("a"))
	b := h.addJob(run, variant("b"))
	jobs := r.mustAcquire(2, 1)
	if jobs[0].JobId != a {
		t.Fatalf("应领取 %d，实际 %d", a, jobs[0].JobId)
	}
	h.wantSkip(b, "矩阵 max-parallel = 1")
}

// 引用了 secret 的 host job 独占 Runner（PLAN #8.5）：Runner 有其他 job 时不领取；领取后不再领其他 job。
func TestService_Acquire_exclusiveHostJob(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner(withPlatforms([]string{"host"}, "darwin/arm64"))
	run := h.addRun(h.addRepo())
	hostJob := func(secret bool, priority int) func(*jobRow) {
		return func(j *jobRow) {
			j.spec.Executor, j.spec.Platform, j.priority = workflow.ExecutorHost, "darwin/arm64", priority
			if secret {
				j.spec.Secrets = []string{"TOKEN"}
			}
		}
	}
	exclusive := h.addJob(run, hostJob(true, 3))
	plain := h.addJob(run, hostJob(false, 1))

	// Runner 上报正在执行其他 job：独占 job 跳过，普通 job 可以领
	r.state.RunningJobs = 1
	jobs := r.mustAcquire(2, 1)
	if jobs[0].JobId != plain {
		t.Fatalf("Runner 忙时应只领取普通 job %d，实际 %d", plain, jobs[0].JobId)
	}
	h.wantSkip(exclusive, "需要独占 Runner")

	// 普通 job 还在这台 Runner 上运行：仍然跳过
	r.state.RunningJobs = 0
	r.mustAcquire(2, 0)
	h.wantSkip(exclusive, "需要独占 Runner")

	// 空闲后单独领取独占 job；之后在它结束前不再领取任何 job
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, plain)
	h.addJob(run, hostJob(false, 2))
	jobs = r.mustAcquire(3, 1)
	if jobs[0].JobId != exclusive {
		t.Fatalf("空闲时应单独领取独占 job %d，实际 %d", exclusive, jobs[0].JobId)
	}
	r.mustAcquire(3, 0)
}

// 暂停接单（drain）的 Runner 领不到 job，响应中带 drain 指令；吊销的 Runner 收到 RUNNER_REVOKED。
func TestService_Acquire_drainAndRevoked(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	id := h.pendingJob()

	h.exec(`UPDATE runners SET drain=true WHERE id=$1`, r.id)
	resp, err := r.acquire(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Jobs) != 0 || !resp.Directives.GetDrain() {
		t.Fatalf("drain 时不应领取且应下发 drain 指令：%d 个 job，directives %+v", len(resp.Jobs), resp.Directives)
	}

	h.exec(`UPDATE runners SET drain=false, state='revoked' WHERE id=$1`, r.id)
	if _, err := r.acquire(1); !rpcerr.IsRunnerRevoked(err) {
		t.Fatalf("吊销后应返回 RUNNER_REVOKED：%v", err)
	}
	if s := h.job(id); s.State != store.JobPending {
		t.Fatalf("job 不应被领取：%s", s.State)
	}

	h.exec(`UPDATE runners SET state='active' WHERE id=$1`, r.id)
	r.mustAcquire(1, 1) // 恢复后可以领取
}

// 记录在线：每次 Acquire 更新 last_seen_at、上报的平台、版本和正在执行的 job 数。
func TestService_Acquire_touchRunner(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	h.exec(`UPDATE runners SET last_seen_at=now()-interval '1 hour' WHERE id=$1`, r.id)
	r.state.Version, r.state.RunningJobs = "v2", 3
	r.state.HostFingerprint = map[string]string{"os": "linux"}
	r.mustAcquire(0, 0)
	var version string
	var running int
	var seen time.Time
	if err := h.db.QueryRow(t.Context(), `SELECT r.version, c.running_jobs, r.last_seen_at FROM runners r JOIN ci_runners c ON c.runner_id=r.id WHERE r.id=$1`, r.id).Scan(&version, &running, &seen); err != nil {
		t.Fatal(err)
	}
	if version != "v2" || running != 3 || time.Since(seen) > time.Minute {
		t.Fatalf("Runner 记录没有更新：version=%s running=%d last_seen=%v", version, running, seen)
	}
}

// withSigning 给 job 加上 signing（PLAN #8.10）。
func withSigning(j *jobRow) {
	j.spec.Signing = &workflow.Signing{
		Certificates:         []workflow.SigningCertificate{{P12: "${{ secrets.P12 }}", Password: "${{ secrets.P12_PASSWORD }}"}},
		ProvisioningProfiles: []string{"${{ secrets.PROFILE }}"},
		Notary:               &workflow.Notary{Profile: "n", KeyID: "K1", Key: "${{ secrets.ASC_KEY }}", Issuer: "i"},
	}
}

// 下发给 Runner 的 JobSpec 中带上 signing，secret 仍是占位符。
func TestService_Acquire_signingSpec(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner(withPlatforms([]string{"host", workflow.CapSigning}, "darwin/arm64"))
	h.pendingJob(onPlatform(workflow.ExecutorHost, "darwin/arm64"), withSigning)
	specs := r.mustAcquire(1, 1)
	got := specs[0].GetSigning()
	want := &runnerv1.Signing{
		Certificates:         []*runnerv1.SigningCertificate{{P12: "${{ secrets.P12 }}", Password: "${{ secrets.P12_PASSWORD }}"}},
		ProvisioningProfiles: []string{"${{ secrets.PROFILE }}"},
		Notary:               &runnerv1.Notary{Profile: "n", KeyId: "K1", Key: "${{ secrets.ASC_KEY }}", Issuer: "i"},
	}
	if !proto.Equal(got, want) {
		t.Fatalf("signing = %v，期望 %v", got, want)
	}
}

// capacity 返回上报的容量（机器规格，不预留，max_jobs 4）。
func capacity(cpu float64, mem int64) *runnerv1.Capacity {
	return &runnerv1.Capacity{Machine: &runnerv1.Resources{Cpu: cpu, MemoryBytes: mem}, Reserved: &runnerv1.Resources{}, MaxJobs: 4}
}

// 上报了容量的 Runner，每次分配都检查 job 声明的资源，空闲时也不超过容量；没有机器满足时保持等待，
// 原因中写明需要多少、各兼容 Runner 的容量和空闲。
func TestService_Acquire_capacityStrict(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	r.state.Capacity = capacity(2, 2062835712)
	big := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 2, 4<<30 })
	r.mustAcquire(2, 0)
	h.wantSkip(big, "没有 Runner 的容量满足 job 声明的 resources（需要 2 CPU / 4.0 GiB）："+r.name+" 容量 2 CPU / 1.9 GiB、空闲 2 CPU / 1.9 GiB")
	small := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	if jobs := r.mustAcquire(2, 1); jobs[0].JobId != small {
		t.Fatalf("应领取 1C1G 的 job %d，实际 %d", small, jobs[0].JobId)
	}
	// 账本：已经在执行 1C1G，再来一个 1C1G 放不下内存（剩约 0.9 GiB），等待资源释放
	another := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	r.state.RunningJobs = 1
	r.mustAcquire(2, 0)
	h.wantSkip(another, "等待资源释放（需要 1 CPU / 1.0 GiB）")

	var raw []byte
	if err := h.db.QueryRow(t.Context(), `SELECT capacity FROM ci_runners WHERE runner_id=$1`, r.id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var c store.RunnerCapacity
	if err := json.Unmarshal(raw, &c); err != nil || c.Machine.CPU != 2 || c.Machine.Memory != 2062835712 || c.MaxJobs != 4 {
		t.Fatalf("ci_runners.capacity = %s（%v）", raw, err)
	}
}

// 同一批领取的声明资源之和不超过容量（扣到 0 后不会被当作"没有上报"）。
func TestService_Acquire_capacityBatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	r.state.Capacity = capacity(4, 8<<30)
	run := h.addRun(h.addRepo())
	for range 3 {
		h.addJob(run, func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 2, 4<<30 })
	}
	r.mustAcquire(4, 2)
	r.state.RunningJobs = 2
	r.mustAcquire(4, 0)
}

// 择优（空闲容量最多者优先）：小机器先来领取时，把 job 让给在线、能放下它且剩余更多的大机器；
// 等待超过 scheduler.SchedDelay 后小机器也可以领取。大机器放不下的 job 不让。
func TestService_Acquire_prefersMostFree(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	small := h.enrollRunner()
	small.state.Capacity = capacity(2, 2<<30)
	large := h.enrollRunner()
	large.state.Capacity = capacity(4, 8<<30)
	large.mustAcquire(0, 0) // 上报容量、在线

	id := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	small.mustAcquire(1, 0)
	h.wantSkip(id, "等待更合适的 Runner "+large.name+" 领取")
	if jobs := large.mustAcquire(1, 1); jobs[0].JobId != id {
		t.Fatalf("大机器应领取 job %d", id)
	}

	// 等待超过 scheduler.SchedDelay：小机器直接领取
	late := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	h.exec(`UPDATE jobs SET queued_at = now() - interval '1 minute' WHERE id=$1`, late)
	if jobs := small.mustAcquire(1, 1); jobs[0].JobId != late {
		t.Fatalf("等待超过 %v 后小机器应领取 job %d", scheduler.SchedDelay, late)
	}

	// 大机器离线：不再让给它
	h.exec(`UPDATE runners SET last_seen_at = now() - interval '10 minutes' WHERE id=$1`, large.id)
	again := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	small.state.RunningJobs = 0
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, late)
	if jobs := small.mustAcquire(1, 1); jobs[0].JobId != again {
		t.Fatalf("大机器离线时小机器应领取 job %d", again)
	}
}
