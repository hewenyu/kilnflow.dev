package runnerapi

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// 有待执行的缓存清理请求时 Acquire 只下发请求、不领取新任务；Runner 回报结果后请求完成，不再下发。
// 上报的缓存清单保存在 ci_runners.cache_report，没有上报时保留上一次的。
func TestService_Acquire_cachePurges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	h.pendingJob()
	var pid int64
	if err := h.db.QueryRow(t.Context(), `INSERT INTO runner_cache_purges (runner_id, repo_id, kinds, domain, actor)
		VALUES ($1, 7, '{toolcache}', 'oci-root', 'admin') RETURNING id`, r.id).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	resp, err := r.acquire(1)
	if err != nil {
		t.Fatal(err)
	}
	ps := resp.Directives.GetCachePurges()
	if len(resp.Jobs) != 0 || len(ps) != 1 || ps[0].Id != pid || ps[0].RepoId != 7 || ps[0].Domain != "oci-root" || len(ps[0].Kinds) != 1 {
		t.Fatalf("应只下发清理请求：jobs %d，purges %v", len(resp.Jobs), ps)
	}
	r.state.PurgeResults = []*runnerv1.CachePurgeResult{{Id: pid, Removed: 2, RemovedBytes: 1 << 20}}
	r.state.CacheReport = &runnerv1.CacheReport{GeneratedAt: 100, Entries: []*runnerv1.CacheEntry{{Kind: "toolcache", Name: "gomod", SizeBytes: 5}}}
	resp, err = r.acquire(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Directives.GetCachePurges()) != 0 || len(resp.Jobs) != 1 {
		t.Fatalf("回报结果后不再下发，并恢复领取：%v", resp)
	}
	var state string
	var result []byte
	if err := h.db.QueryRow(t.Context(), `SELECT state, result FROM runner_cache_purges WHERE id=$1`, pid).Scan(&state, &result); err != nil {
		t.Fatal(err)
	}
	if state != "done" || !strings.Contains(string(result), `"removedBytes": "1048576"`) {
		t.Fatalf("清理请求 = %s，%s", state, result)
	}
	r.state.PurgeResults, r.state.CacheReport = nil, nil
	r.mustAcquire(0, 0)
	var report []byte
	if err := h.db.QueryRow(t.Context(), `SELECT cache_report FROM ci_runners WHERE runner_id=$1`, r.id).Scan(&report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(report), `"gomod"`) {
		t.Fatalf("应保留上一次的缓存清单：%s", report)
	}
}

// 不同平台的两台 Runner 同时领取同一个仓库的 job 时，仓库并发上限和矩阵 max-parallel 都不能被突破。
// 先用一个事务占住仓库配额的锁，让两次领取都在检查配额前等待，再一起放行。
func TestService_Acquire_concurrentQuota(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		repo  func(*repoOpts)
		job   func(platform string) func(*jobRow)
		limit string
	}{
		{
			name:  "仓库并发上限",
			repo:  func(o *repoOpts) { o.maxConcurrency = 1 },
			job:   func(p string) func(*jobRow) { return onPlatform(workflow.ExecutorOCI, p) },
			limit: "仓库并发上限 1",
		},
		{
			name: "矩阵 max-parallel",
			repo: func(*repoOpts) {},
			job: func(p string) func(*jobRow) {
				return func(j *jobRow) {
					j.spec.Executor, j.spec.Platform = workflow.ExecutorOCI, p
					j.name, j.matrix, j.spec.MaxParallel = "build", map[string]any{"arch": p}, 1
				}
			},
			limit: "矩阵 max-parallel = 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			arm := h.enrollRunner(withPlatforms([]string{"oci"}, "linux/arm64"))
			amd := h.enrollRunner(withPlatforms([]string{"oci"}, "linux/amd64"))
			repo := h.addRepo(tc.repo)
			run := h.addRun(repo)
			h.addJob(run, tc.job("linux/arm64"))
			h.addJob(run, tc.job("linux/amd64"))

			locked, release := make(chan struct{}), make(chan struct{})
			holder := make(chan error, 1)
			go func() {
				holder <- h.db.Tx(t.Context(), func(tx pgx.Tx) error {
					if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, scheduler.RepoQuotaLockKey(repo)); err != nil {
						return err
					}
					close(locked)
					<-release
					return nil
				})
			}()
			<-locked
			// 测试失败退出时也要放行，否则占着连接的事务一直不结束
			var once sync.Once
			unlock := func() { once.Do(func() { close(release) }) }
			defer unlock()
			got := make(chan int, 2)
			for _, r := range []*testRunner{arm, amd} {
				go func() {
					resp, err := r.acquire(1)
					if err != nil {
						t.Errorf("Acquire：%v", err)
						got <- 0
						return
					}
					got <- len(resp.Jobs)
				}()
			}
			// 两次领取都在等配额的锁
			deadline := time.Now().Add(10 * time.Second)
			for {
				var waiting int
				if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event='advisory'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("两次领取没有都等待仓库配额的锁（等待中 %d 个）", waiting)
				}
				time.Sleep(10 * time.Millisecond)
			}
			unlock()
			if err := <-holder; err != nil {
				t.Fatal(err)
			}
			if n := <-got + <-got; n != 1 {
				t.Fatalf("两台 Runner 共领到 %d 个 job，期望只有 1 个（%s）", n, tc.limit)
			}
			var running int
			if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM jobs WHERE run_id=$1 AND state='running'`, run).Scan(&running); err != nil {
				t.Fatal(err)
			}
			if running != 1 {
				t.Fatalf("running 的 job 有 %d 个，期望 1 个", running)
			}
		})
	}
}

// 长轮询中的 Runner 被暂停接单或吊销后，再到达的 job 不会分配给它：
// 暂停时立即返回带 drain 指令的空响应，吊销时返回 RUNNER_REVOKED。期间升级请求变了时立即返回最新的升级指令（PLAN #27.13）。
func TestService_Acquire_stateChangedDuringLongPoll(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		version string // Runner 上报的版本（空为默认）
		setup   func(h *harness, r *testRunner)
		update  string
		check   func(t *testing.T, resp *connect.Response[runnerv1.AcquireResponse], err error)
	}{
		{
			name: "暂停接单", update: `UPDATE runners SET drain=true WHERE id=$1`,
			check: func(t *testing.T, resp *connect.Response[runnerv1.AcquireResponse], err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("Acquire：%v", err)
				}
				if len(resp.Msg.Jobs) != 0 || !resp.Msg.Directives.GetDrain() {
					t.Fatalf("暂停后不应领取且应下发 drain 指令：%d 个 job，directives %+v", len(resp.Msg.Jobs), resp.Msg.Directives)
				}
			},
		},
		{
			name: "吊销", update: `UPDATE runners SET state='revoked' WHERE id=$1`,
			check: func(t *testing.T, _ *connect.Response[runnerv1.AcquireResponse], err error) {
				t.Helper()
				if !rpcerr.IsRunnerRevoked(err) {
					t.Fatalf("吊销后应返回 RUNNER_REVOKED：%v", err)
				}
			},
		},
		{
			// 长轮询开始时有升级指令（0.2.0），期间管理员取消了请求：立即返回、不带旧指令
			name: "取消升级请求", version: "v0.1.0",
			setup: func(h *harness, r *testRunner) {
				h.exec(`INSERT INTO runner_upgrade_requests (runner_id, version, actor) VALUES ($1, '0.2.0', 'admin')`, r.id)
				resp, err := h.client.Acquire(waitCtx(h.t, 30*time.Second), withAuth(r.token, &runnerv1.AcquireRequest{State: r.state, MaxJobs: 0}))
				if err != nil || resp.Msg.Directives.GetUpgrade().GetVersion() != "0.2.0" || resp.Msg.Directives.GetUpgrade().GetGeneration() < 1000 {
					h.t.Fatalf("取消之前应下发升级指令（generation 是请求的 ID）：%v %+v", err, resp)
				}
			},
			update: `UPDATE runner_upgrade_requests SET state='cancelled' WHERE runner_id=$1`,
			check: func(t *testing.T, resp *connect.Response[runnerv1.AcquireResponse], err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("Acquire：%v", err)
				}
				if len(resp.Msg.Jobs) != 0 || resp.Msg.Directives.GetUpgrade() != nil {
					t.Fatalf("取消后应立即返回、不带旧的升级指令：%d 个 job，directives %+v", len(resp.Msg.Jobs), resp.Msg.Directives)
				}
			},
		},
		{
			// 长轮询期间管理员请求升级、点了检查更新：立即返回新的指令和检查序号
			name: "请求升级和检查", version: "v0.1.0",
			update: `WITH x AS (INSERT INTO runner_upgrade_requests (runner_id, version, actor) VALUES ($1, '0.2.0', 'admin'))
				UPDATE runners SET upgrade_check=upgrade_check+1 WHERE id=$1`,
			check: func(t *testing.T, resp *connect.Response[runnerv1.AcquireResponse], err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("Acquire：%v", err)
				}
				d := resp.Msg.Directives
				if len(resp.Msg.Jobs) != 0 || d.GetUpgrade().GetVersion() != "0.2.0" || d.GetUpgradeCheck() != 1 {
					t.Fatalf("应立即返回新的升级指令和检查序号：%d 个 job，directives %+v", len(resp.Msg.Jobs), d)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, func(o *harnessOpts) { o.longPoll = time.Minute })
			r := h.enrollRunner()
			if tc.version != "" {
				r.state.Version = tc.version
			}
			if tc.setup != nil {
				tc.setup(h, r)
			}
			// 只有受仓库并发上限限制的 job：第一轮查询领不到（记下跳过原因），进入等待
			full := h.addRun(h.addRepo(func(o *repoOpts) { o.maxConcurrency = 1 }))
			h.addJob(full, func(j *jobRow) { j.state = store.JobRunning })
			blocked := h.addJob(full)
			type result struct {
				resp *connect.Response[runnerv1.AcquireResponse]
				err  error
			}
			done := make(chan result, 1)
			go func() {
				resp, err := h.client.Acquire(waitCtx(t, 30*time.Second), withAuth(r.token, &runnerv1.AcquireRequest{State: r.state, MaxJobs: 1, RequestId: "poll"}))
				done <- result{resp, err}
			}()
			// 等第一轮查询结束（记下了跳过原因）
			deadline := time.Now().Add(10 * time.Second)
			for {
				var n int
				if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM jobs WHERE id=$1 AND last_skip_reason IS NOT NULL`, blocked).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("Acquire 没有完成第一轮查询")
				}
				time.Sleep(10 * time.Millisecond)
			}
			h.exec(tc.update, r.id)
			id := h.pendingJob()
			h.hub.All()
			res := <-done
			tc.check(t, res.resp, res.err)
			if s := h.job(id); s.State != store.JobPending {
				t.Fatalf("job 不应被领取：%s", s.State)
			}
		})
	}
}

// cloneJob 复制 job id 为 n 个新 job（同一个 run，排在它之后），用于构造很长的队列。
func (h *harness) cloneJob(id int64, n int) {
	h.t.Helper()
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, matrix, spec, platform, executor_kind, state, priority, queued_at)
		SELECT kind, run_id, job_key || '-' || g, job_name, display_name, matrix, spec, platform, executor_kind, state, priority, queued_at
		FROM jobs, generate_series(1, $2) g WHERE id=$1`, id, n)
}

// 同一个 request_id 的两个长轮询重叠（例如 Runner 网络错误后重试，旧的长轮询还没结束）时，
// 两个响应返回同一批 attempt，不会分配两批。
func TestService_Acquire_concurrentSameRequest(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *harnessOpts) { o.longPoll = time.Minute })
	r := h.enrollRunner()
	r.state.Capacity = capacity(8, 8<<30)
	r.state.Capacity.MaxJobs = 1
	run := h.addRun(h.addRepo())
	type result struct {
		jobs []*runnerv1.JobSpec
		err  error
	}
	done := make(chan result, 2)
	for range 2 {
		go func() {
			resp, err := h.client.Acquire(waitCtx(t, 30*time.Second), withAuth(r.token,
				&runnerv1.AcquireRequest{State: r.state, MaxJobs: 1, RequestId: "same-in-flight-request"}))
			if err != nil {
				done <- result{err: err}
				return
			}
			done <- result{jobs: resp.Msg.Jobs}
		}()
	}
	time.Sleep(200 * time.Millisecond) // 两个请求都进入长轮询
	h.addJob(run)
	h.addJob(run)
	h.hub.All()
	var attempts []int64
	for range 2 {
		res := <-done
		if res.err != nil {
			t.Fatalf("Acquire：%v", res.err)
		}
		if len(res.jobs) != 1 {
			t.Fatalf("应领到 1 个 job，实际 %d 个", len(res.jobs))
		}
		attempts = append(attempts, res.jobs[0].Ref.AttemptId)
	}
	if attempts[0] != attempts[1] {
		t.Fatalf("同一个 request_id 返回了不同的 attempt：%v", attempts)
	}
	var n int
	if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM attempts WHERE runner_id=$1`, r.id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("应只创建 1 个 attempt，实际 %d（%v）", n, err)
	}
}

// 单机单任务槽位按 Server 账本强制为 1：即使 Runner 上报 max_jobs=2 且请求 MaxJobs=4，有在途任务时也不再领取。
func TestService_Acquire_serverSlots(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	r.state.Capacity = capacity(8, 8<<30)
	r.state.Capacity.MaxJobs = 1
	run := h.addRun(h.addRepo())
	h.addJob(run)
	h.addJob(run)
	r.mustAcquire(4, 1)
	// Runner 上报自己空闲（例如领取的响应丢了），Server 的账本中仍有 1 个在执行
	r.state.RunningJobs = 0
	r.mustAcquire(4, 0)

	// 即使旧版 Runner 上报 max_jobs=2，Server 侧仍强制单机单任务
	r.state.Capacity.MaxJobs = 2
	h.addJob(run)
	r.mustAcquire(4, 0)
}

// 候选窗口（一页）全被这台 Runner 放不下的 job 占满时，继续考察后面的页，领到能执行的 job。
func TestService_Acquire_candidateWindowResources(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	r.state.Capacity = capacity(2, 2<<30)
	run := h.addRun(h.addRepo())
	big := h.addJob(run, func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 8, 8<<30 })
	h.cloneJob(big, 2*scheduler.CandidateLimit+5)
	small := h.addJob(run, func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	jobs := r.mustAcquire(1, 1)
	if jobs[0].JobId != small {
		t.Fatalf("应领取能执行的 job %d，实际 %d", small, jobs[0].JobId)
	}
	h.wantSkip(big, "没有 Runner 的容量满足 job 声明的 resources")
	// 任务结束后正常顺序不变：能执行的 job 排在前面时直接领取
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, small)
	first := h.addJob(h.addRun(h.addRepo()), func(j *jobRow) { j.priority = 5; j.spec.CPU, j.spec.MemoryBytes = 1, 1<<30 })
	if jobs := r.mustAcquire(1, 1); jobs[0].JobId != first {
		t.Fatalf("应领取优先级最高的 job %d，实际 %d", first, jobs[0].JobId)
	}
}

// 候选窗口全被并发上限已满的仓库的 job 占满时，其他仓库的 job 照常领取；上限释放后再领取这个仓库的。
func TestService_Acquire_candidateWindowRepoQuota(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r1 := h.enrollRunner()
	r2 := h.enrollRunner()
	busy := h.addRun(h.addRepo(func(o *repoOpts) { o.maxConcurrency = 1 }))
	running := h.addJob(busy, func(j *jobRow) { j.priority = 2 })
	r1.mustAcquire(1, 1)
	queued := h.addJob(busy)
	h.cloneJob(queued, scheduler.CandidateLimit+5)
	other := h.pendingJob()
	if jobs := r2.mustAcquire(1, 1); jobs[0].JobId != other {
		t.Fatalf("应领取其他仓库的 job %d，实际 %d", other, jobs[0].JobId)
	}
	h.wantSkip(queued, "仓库并发上限 1")
	// 上限释放（运行中的结束）：按顺序领取这个仓库的下一个
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, running)
	if jobs := r1.mustAcquire(1, 1); jobs[0].JobId != queued {
		t.Fatalf("上限释放后应领取 %d，实际 %d", queued, jobs[0].JobId)
	}
}

// TestService_Acquire_upgradeRegistry（PLAN #27.13）：每次 Acquire 都下发 registry 设置（没有设置时为空，Runner 用官方
// registry）；暂停接单的 Runner 也照常收到升级指令。
func TestService_Acquire_upgradeRegistry(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	acquire := func() *runnerv1.RunnerDirectives {
		t.Helper()
		resp, err := h.client.Acquire(t.Context(), withAuth(r.token, &runnerv1.AcquireRequest{State: r.state, MaxJobs: 1}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.Directives
	}
	if d := acquire(); d.GetUpgradeRegistry() != "" || d.GetUpgrade() != nil {
		t.Fatalf("没有设置时 registry 应为空：%+v", d)
	}
	h.exec(`INSERT INTO kv (key, value) VALUES ('runner_upgrade.registry', 'https://npm.example/')`)
	h.exec(`UPDATE runners SET drain=true WHERE id=$1`, r.id)
	h.exec(`INSERT INTO runner_upgrade_requests (runner_id, version, actor) VALUES ($1, '0.2.0', 'admin')`, r.id)
	if d := acquire(); d.GetUpgradeRegistry() != "https://npm.example/" || d.GetUpgrade().GetVersion() != "0.2.0" || !d.GetDrain() {
		t.Fatalf("应下发设置的 registry，暂停接单时也下发升级指令：%+v", d)
	}
}

// 独占弹性机（max_jobs=1）绑定开启 nominal_capacity 的模板时，touchRunner 与 NativeTrigger.applyTo 均合并模板标称规格，
// 保留 Runner 实测 Machine/Limits，使实测 7.8 GiB 的 4C8G 机器能接非严格 4C/8GiB 任务，同时拒绝严格 8GiB 与超档 9GiB 任务。
func TestService_Acquire_nominalTierMatching(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	const gib = int64(1 << 30)
	real78 := 78 * gib / 10

	var provID, tplNomID, tplExactID, instNomID, instExactID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, enabled) VALUES ('gcp-nom', 'gcp', true) RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, max_jobs, nominal_capacity)
		VALUES ($1, 'linux-4c8g-nom', 4, $2, 1, true) RETURNING id`, provID, 8*gib).Scan(&tplNomID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, max_jobs, nominal_capacity)
		VALUES ($1, 'linux-4c8g-exact', 4, $2, 1, false) RETURNING id`, provID, 8*gib).Scan(&tplExactID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-nom-1', 'online') RETURNING id`, provID, tplNomID).Scan(&instNomID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-exact-1', 'online') RETURNING id`, provID, tplExactID).Scan(&instExactID); err != nil {
		t.Fatal(err)
	}

	nomRunner := h.enrollRunner()
	h.exec(`UPDATE ci_runners SET ephemeral=true, cloud_instance_id=$2 WHERE runner_id=$1`, nomRunner.id, instNomID)
	nomRunner.state.Capacity = &runnerv1.Capacity{
		Machine:        &runnerv1.Resources{Cpu: 4, MemoryBytes: real78},
		Reserved:       &runnerv1.Resources{},
		ExecutorLimits: map[string]*runnerv1.Resources{"oci": {Cpu: 4, MemoryBytes: real78}},
		MaxJobs:        1,
	}

	strictJob := h.pendingJob(func(j *jobRow) {
		j.spec.CPU, j.spec.MemoryBytes, j.spec.ResourcesStrict = 4, 8*gib, true
	})
	oversizeJob := h.pendingJob(func(j *jobRow) {
		j.spec.CPU, j.spec.MemoryBytes = 4, 9*gib
	})
	nomRunner.mustAcquire(1, 0)
	h.wantSkip(strictJob, "严格模式未按标称匹配")
	h.wantSkip(oversizeJob, "标称套餐 4 CPU / 8.0 GiB")

	var raw []byte
	if err := h.db.QueryRow(ctx, `SELECT capacity FROM ci_runners WHERE runner_id=$1`, nomRunner.id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var saved store.RunnerCapacity
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Machine.Memory != real78 {
		t.Fatalf("落库实测 Machine.Memory 被篡改：%d，期望 %d", saved.Machine.Memory, real78)
	}
	if saved.Nominal == nil || saved.Nominal.CPU != 4 || saved.Nominal.Memory != 8*gib {
		t.Fatalf("落库 ci_runners.capacity.nominal = %+v，期望 4C / 8GiB", saved.Nominal)
	}

	tierJob := h.pendingJob(func(j *jobRow) {
		j.spec.CPU, j.spec.MemoryBytes = 4, 8*gib
	})
	claimed := nomRunner.mustAcquire(1, 1)
	if claimed[0].JobId != tierJob {
		t.Fatalf("实测 7.8 GiB 的标称 4C8G 独占弹性机应立即领取非严格 4C/8GiB 任务 %d，实际 %d", tierJob, claimed[0].JobId)
	}

	// 即使旧模板 nominal_capacity=false 或 Runner 上报 max_jobs > 1，所有弹性机均默认绑定标称套餐并能接非严格 4C/8GiB 任务。
	exactRunner := h.enrollRunner()
	h.exec(`UPDATE ci_runners SET ephemeral=true, cloud_instance_id=$2 WHERE runner_id=$1`, exactRunner.id, instExactID)
	exactRunner.state.Capacity = &runnerv1.Capacity{
		Machine:        &runnerv1.Resources{Cpu: 4, MemoryBytes: real78},
		Reserved:       &runnerv1.Resources{},
		ExecutorLimits: map[string]*runnerv1.Resources{"oci": {Cpu: 4, MemoryBytes: real78}},
		MaxJobs:        2,
	}
	tierJob2 := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 4, 8*gib })
	if got := exactRunner.mustAcquire(1, 1); got[0].JobId != tierJob2 {
		t.Fatalf("默认标称匹配下弹性机应领取 %d，实际 %d", tierJob2, got[0].JobId)
	}
	if err := h.db.QueryRow(ctx, `SELECT capacity FROM ci_runners WHERE runner_id=$1`, exactRunner.id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var savedExact store.RunnerCapacity
	if err := json.Unmarshal(raw, &savedExact); err != nil {
		t.Fatal(err)
	}
	if savedExact.Nominal == nil || savedExact.Nominal.CPU != 4 || savedExact.Nominal.Memory != 8*gib {
		t.Fatalf("弹性机应默认写入 Nominal 4C/8GiB：%+v", savedExact.Nominal)
	}

	// 常驻机永不绑定 Nominal，7.8 GiB 实测内存无法接 8GiB 任务。
	permRunner := h.enrollRunner()
	permRunner.state.Capacity = nomRunner.state.Capacity
	tierJob3 := h.pendingJob(func(j *jobRow) { j.spec.CPU, j.spec.MemoryBytes = 4, 8*gib })
	permRunner.mustAcquire(1, 0)
	h.wantSkip(tierJob3, permRunner.name+" 容量 4 CPU / 7.8 GiB")
	if err := h.db.QueryRow(ctx, `SELECT capacity FROM ci_runners WHERE runner_id=$1`, permRunner.id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var savedPerm store.RunnerCapacity
	if err := json.Unmarshal(raw, &savedPerm); err != nil {
		t.Fatal(err)
	}
	if savedPerm.Nominal != nil {
		t.Fatalf("常驻机不应写入 Nominal：%+v", savedPerm.Nominal)
	}

	// 错配小机（2C/4GiB）绑定 4C/8GiB 标称模板：未通过 NominalValid 护栏，不落库 Nominal 且不得按 4C/8GiB 接单。
	var instSmallID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-nom-small', 'online') RETURNING id`, provID, tplNomID).Scan(&instSmallID); err != nil {
		t.Fatal(err)
	}
	smallRunner := h.enrollRunner()
	h.exec(`UPDATE ci_runners SET ephemeral=true, cloud_instance_id=$2 WHERE runner_id=$1`, smallRunner.id, instSmallID)
	smallRunner.state.Capacity = &runnerv1.Capacity{
		Machine:        &runnerv1.Resources{Cpu: 2, MemoryBytes: 4 * gib},
		Reserved:       &runnerv1.Resources{},
		ExecutorLimits: map[string]*runnerv1.Resources{"oci": {Cpu: 2, MemoryBytes: 4 * gib}},
		MaxJobs:        1,
	}
	smallRunner.mustAcquire(1, 0)
	if err := h.db.QueryRow(ctx, `SELECT capacity FROM ci_runners WHERE runner_id=$1`, smallRunner.id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var savedSmall store.RunnerCapacity
	if err := json.Unmarshal(raw, &savedSmall); err != nil {
		t.Fatal(err)
	}
	if savedSmall.Nominal != nil {
		t.Fatalf("错配小机未过 NominalValid 护栏不应落库 Nominal：%+v", savedSmall.Nominal)
	}
}
