package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// TestConcurrentNativeAcquire：4 台 Native Runner 同时竞争一个长队列（多页候选），多轮：
// 每个 job 至多一个 attempt、每台 Runner 不超过 max_jobs，没有死锁重试（I1、I2）。
func TestConcurrentNativeAcquire(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	natives := []*NativeTrigger{h.addNative(), h.addNative(), h.addNative(), h.addNative()}
	run := h.addRun(h.addRepo(0))
	first := h.addJob(run)
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, priority, input_digest, queued_at, created_at)
		SELECT kind, run_id, job_key || '-' || g, job_name, display_name, spec, platform, executor_kind, state, priority, input_digest, queued_at + make_interval(secs => g),
		created_at - make_interval(secs => (g * 37) % 11)
		FROM jobs, generate_series(1, $2) g WHERE id=$1`, first, 4*CandidateLimit)
	const rounds = 8
	for round := range rounds {
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, len(natives))
		for _, n := range natives {
			tr := *n
			tr.RequestID = fmt.Sprintf("req-%d-%d", round, n.Runner.ID)
			wg.Go(func() {
				<-start
				if _, err := Reserve(h.ctx, h.r, &tr, nil, noPrepare); err != nil {
					errs <- err
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("第 %d 轮：%v", round, err)
		}
		for _, n := range natives {
			if got := h.queryInt(`SELECT count(*) FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id WHERE j.state='running' AND a.runner_id=$1`, n.Runner.ID); got > int64(n.MaxJobs) {
				t.Fatalf("第 %d 轮：Runner %s 同时执行 %d 个，超过 max_jobs %d", round, n.Runner.Name, got, n.MaxJobs)
			}
		}
		h.exec(`UPDATE jobs SET state='succeeded', finished_at=now(), lease_expires_at=NULL WHERE run_id=$1 AND state='running'`, run)
	}
	if n := h.queryInt(`SELECT count(*) FROM (SELECT job_id FROM attempts GROUP BY job_id HAVING count(*) > 1) x`); n != 0 {
		t.Fatalf("%d 个 job 有多个 attempt", n)
	}
	if n := h.queryInt(`SELECT count(*) FROM attempts WHERE runner_id IS NOT NULL`); n == 0 {
		t.Fatal("Native Runner 在竞争中一个也没有领到")
	}
	if r := h.db.Retries(); r != 0 {
		t.Fatalf("事务因死锁重试了 %d 次", r)
	}
}

// TestClaimHoldsQuota：领取后 job 是 running，仓库 max_concurrency、矩阵 max-parallel 已被占用，另一台 Runner 领不到同仓库、
// 同矩阵的 job；action key 相同的 job 跟随已领取的 job（I3）。
func TestClaimHoldsQuota(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r1, r2 := h.addNative(), h.addNative()

	repo := h.addRepo(1)
	run := h.addRun(repo)
	first := h.addJob(run, func(j *jobRow) { j.actionKey = "key-1"; j.spec.Cache = true; j.priority = 9 })
	second := h.addJob(h.addRun(repo))
	if got := claimedIDs(h.acquireNative(r1, 1)); !slices.Equal(got, []int64{first}) {
		t.Fatalf("应领取 job %d：%v", first, got)
	}
	if got := h.acquireNative(r2, 4); len(got.Claims) != 0 {
		t.Fatalf("仓库并发已被占用，另一台 Runner 不应领到：%v", claimedIDs(got))
	}
	if s := h.job(second); !strings.Contains(s.SkipReason, "仓库并发上限 1") {
		t.Fatalf("跳过原因 = %q", s.SkipReason)
	}

	follower := h.addJob(run, func(j *jobRow) { j.actionKey = "key-1"; j.spec.Cache = true; j.state = store.JobWaiting })
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error { return h.eng.AdvanceRun(h.ctx, tx, run) }); err != nil {
		t.Fatal(err)
	}
	if s := h.job(follower); s.State != store.JobWaiting || s.Follows == nil || *s.Follows != first {
		t.Fatalf("同 key 的 job 应跟随已领取的 job %d：%+v", first, s)
	}

	mrun := h.addRun(h.addRepo(8))
	matrix := func(v string) func(*jobRow) {
		return func(j *jobRow) { j.name, j.matrix, j.spec.MaxParallel = "m", map[string]any{"v": v}, 1 }
	}
	a := h.addJob(mrun, matrix("a"), func(j *jobRow) { j.priority = 9 })
	b := h.addJob(mrun, matrix("b"))
	if got := claimedIDs(h.acquireNative(r1, 1)); !slices.Equal(got, []int64{a}) {
		t.Fatalf("应领取 job %d：%v", a, got)
	}
	if got := h.acquireNative(r2, 4); len(got.Claims) != 0 {
		t.Fatalf("矩阵 max-parallel 已被占用，另一台 Runner 不应领到：%v", claimedIDs(got))
	}
	if s := h.job(b); !strings.Contains(s.SkipReason, "矩阵 max-parallel = 1") {
		t.Fatalf("跳过原因 = %q", s.SkipReason)
	}
}

// TestRunnerWithoutCIRowNotCandidate：没有 ci_runners 行的 Runner 不会出现在 CI 调度的快照中，也不出现在等待原因中。
func TestRunnerWithoutCIRowNotCandidate(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	var other int64
	if err := h.db.QueryRow(h.ctx, `INSERT INTO runners (name, public_key, kind, last_seen_at) VALUES ('orphan-1', '\x00', 'ci', now()) RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	native := h.addNative()
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
		natives, err := loadNatives(h.ctx, tx, nil)
		if err != nil {
			return err
		}
		if _, ok := natives[other]; ok || len(natives) != 1 || natives[native.Runner.ID] == nil {
			t.Errorf("快照 = %v，只应有 CI Runner %d", natives, native.Runner.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	big := h.pendingJob(func(j *jobRow) { j.spec.CPU = 64 })
	h.acquireNative(native, 1)
	if s := h.job(big); s.State != store.JobPending || strings.Contains(s.SkipReason, "orphan-1") {
		t.Fatalf("等待原因不应提到缺少 ci_runners 行的 Runner：%+v", s)
	}
}

// TestPrefilterSupersetOfCore：候选 SQL 的预过滤不会排除核心会接受的 job（I7）：对多种 Native Runner、各种平台、
// executor、pool、能力的组合逐一比较。
func TestPrefilterSupersetOfCore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	run := h.addRun(h.addRepo(8))
	type combo struct {
		id  int64
		req Requirements
	}
	var jobs []combo
	for _, plat := range []string{"linux/arm64", "linux/amd64", "darwin/arm64", "windows/amd64"} {
		for _, exec := range []workflow.ExecutorKind{workflow.ExecutorHost, workflow.ExecutorOCI} {
			for _, p := range []string{"", "default", "gpu"} {
				for mask := range 32 {
					id := h.addJob(run, func(j *jobRow) {
						j.spec.Platform, j.spec.Executor, j.spec.Pool = plat, exec, p
						if mask&1 != 0 {
							j.spec.BuildkitImage = "moby/buildkit"
						}
						if mask&2 != 0 {
							j.spec.Signing = &workflow.Signing{}
						}
						if mask&4 != 0 {
							j.spec.Services = []workflow.ServiceSpec{{Name: "pg", Image: "postgres"}}
						}
						j.effects = mask&8 != 0
						if mask&16 != 0 {
							j.spec.MSVC = &workflow.MSVC{Arch: "x64"}
						}
					})
					j, err := cistore.GetJob(h.ctx, h.db, id, false)
					if err != nil {
						t.Fatal(err)
					}
					jobs = append(jobs, combo{id, RequirementsOf(j)})
				}
			}
		}
	}
	resources := map[string]*accepts{
		"mac":       (&NativeRunner{Name: "mac", Pool: "default", Platforms: []string{"darwin/arm64", "linux/arm64"}, Executors: []string{"host", "oci", workflow.CapSigning}}).accepts(),
		"win-vs":    (&NativeRunner{Name: "win-vs", Pool: "default", Platforms: []string{"windows/amd64"}, Executors: []string{"host", workflow.CapMSVC}}).accepts(),
		"win-raw":   (&NativeRunner{Name: "win-raw", Pool: "default", Platforms: []string{"windows/amd64"}, Executors: []string{"host"}}).accepts(),
		"linux":     (&NativeRunner{Name: "linux", Pool: "default", Platforms: []string{"linux/amd64"}, Executors: []string{"oci", workflow.CapBuildkit}}).accepts(),
		"eph-spot":  (&NativeRunner{Name: "eph-spot", Pool: "default", Ephemeral: true, Spot: true, Platforms: []string{"linux/amd64"}, Executors: []string{"oci", workflow.CapBuildkit}}).accepts(),
		"eph-plain": (&NativeRunner{Name: "eph-plain", Pool: "default", Ephemeral: true, Spot: false, Platforms: []string{"linux/amd64"}, Executors: []string{"oci"}}).accepts(),
	}
	for name, acc := range resources {
		var sqlIDs []int64
		if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
			args := acc.filterArgs()
			list, err := cistore.QueryJobs(h.ctx, tx, fmt.Sprintf("%s AND run_id=$%d", candidateFilter, len(args)+1), append(args, run)...)
			for _, j := range list {
				sqlIDs = append(sqlIDs, j.ID)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		accepted := 0
		for _, c := range jobs {
			if acc.mismatch(c.req) != "" {
				continue
			}
			accepted++
			if !slices.Contains(sqlIDs, c.id) {
				t.Errorf("%s：核心接受 job %d（%+v），预过滤却排除了它", name, c.id, c.req)
			}
		}
		if accepted == 0 || len(sqlIDs) == len(jobs) {
			t.Errorf("%s：核心接受 %d 个、预过滤留下 %d 个（共 %d 个），组合没有起到检验作用", name, accepted, len(sqlIDs), len(jobs))
		}
	}
}

// TestReenrollKeepsNativeLedger：同名重新注册清空了数据库中记录的容量（runnerapi 的 EnrollHook），而 Runner 的长轮询这次
// 上报了容量：账本必须按上报的容量统计已经在执行的 job，8 CPU 的机器在执行 7 CPU 的 job 时不能再领 2 CPU 的 job。
func TestReenrollKeepsNativeLedger(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	native := h.addNative()
	run := h.addRun(h.addRepo(8))
	busy := h.addJob(run, func(j *jobRow) { j.spec.CPU = 7 })
	if got := claimedIDs(h.acquireNative(native, 1)); !slices.Equal(got, []int64{busy}) {
		t.Fatalf("应领到 7 CPU 的 job %d：%v", busy, got)
	}
	h.exec(`UPDATE ci_runners SET capacity=NULL WHERE runner_id=$1`, native.Runner.ID)
	small := h.addJob(run, func(j *jobRow) { j.spec.CPU = 2 })
	if got := claimedIDs(h.acquireNative(native, 1)); len(got) != 0 {
		t.Fatalf("8 CPU 的机器已执行 7 CPU，不应再领到 2 CPU 的 job：%v", got)
	}
	if s := h.job(small); s.State != store.JobPending {
		t.Fatalf("2 CPU 的 job 应保持 pending：%+v", s)
	}
	fits := h.addJob(run, func(j *jobRow) { j.spec.CPU = 1 })
	if got := claimedIDs(h.acquireNative(native, 1)); !slices.Equal(got, []int64{fits}) {
		t.Fatalf("剩余 1 CPU 应领到 1 CPU 的 job %d：%v", fits, got)
	}
}

type failOncePrepare struct{ calls atomic.Int32 }

func (f *failOncePrepare) prepare(context.Context, store.Querier, *cistore.Job, int64, int64) (struct{}, error) {
	if f.calls.Add(1) == 1 {
		return struct{}{}, &pgconn.PgError{Code: "40001", Message: "测试注入的序列化失败"}
	}
	return struct{}{}, nil
}

// TestNativeRetryRebuildsLedger：领取事务因可重试的错误回滚后，重试从数据库重新建立账本，回滚前选中计入的槽位不会留下。
func TestNativeRetryRebuildsLedger(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	native := h.addNative(oneSlot)
	id := h.pendingJob()
	retries := h.db.Retries()
	fp := &failOncePrepare{}
	res, err := Reserve(h.ctx, h.r, native, nil, fp.prepare)
	if err != nil {
		t.Fatalf("Native 领取：%v", err)
	}
	if h.db.Retries() == retries || fp.calls.Load() != 2 {
		t.Fatalf("应重试一次事务：retries %d→%d，prepare 调用 %d 次", retries, h.db.Retries(), fp.calls.Load())
	}
	if !slices.Equal(claimedIDs(res), []int64{id}) {
		t.Fatalf("重试后应领取 job %d：%+v", id, res)
	}
	if s := h.job(id); s.State != store.JobRunning || s.Attempts != 1 || s.Runner == nil || *s.Runner != native.Runner.ID {
		t.Fatalf("重试后 job = %+v", s)
	}
}

// TestReservePrepareFailureCounted：job 本身有问题（*PrepareError）时只把这个 job 置为失败、不回滚整次领取（I10），
// 结果中的 Failed 计入它：Runner 据此立即重新考察队列，而不是等到长轮询到期。
func TestReservePrepareFailureCounted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	bad := h.pendingJob()
	good := h.pendingJob()
	prepare := func(_ context.Context, _ store.Querier, j *cistore.Job, _, _ int64) (struct{}, error) {
		if j.ID == bad {
			return struct{}{}, &PrepareError{Err: errors.New("上游缺少声明的输出")}
		}
		return struct{}{}, nil
	}
	tr := h.addNative()
	res, err := Reserve(h.ctx, h.r, tr, nil, prepare)
	if err != nil {
		t.Fatalf("Native 领取：%v", err)
	}
	if res.Failed != 1 || !slices.Equal(claimedIDs(res), []int64{good}) {
		t.Fatalf("结果 = %+v（Failed=%d），期望失败的只有 %d、领取 %d", res, res.Failed, bad, good)
	}
	if s := h.job(bad); s.State != store.JobFailed || !strings.Contains(s.Reason, "上游缺少声明的输出") || s.Attempts != 0 {
		t.Fatalf("无法准备的 job = %+v", s)
	}
	if s := h.job(good); s.State != store.JobRunning {
		t.Fatalf("其余候选应照常领取：%+v", s)
	}
}

// TestReserveBatchSkipReasons：一次考察的多个候选各自记下自己的跳过原因（批量更新按行写入不同的原因），配额快照同时挡住
// 同一仓库的多个候选——不是只挡第一个（A1）。
func TestReserveBatchSkipReasons(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	native := h.addNative()
	repo := h.addRepo(1)
	run := h.addRun(repo)
	first := h.addJob(run, func(j *jobRow) { j.priority = 9 })
	second := h.addJob(run)
	third := h.addJob(run)
	matrix := func(v string) func(*jobRow) {
		return func(j *jobRow) { j.name, j.matrix, j.spec.MaxParallel = "m", map[string]any{"v": v}, 1 }
	}
	mrun := h.addRun(h.addRepo(0))
	a := h.addJob(mrun, matrix("a"), func(j *jobRow) { j.priority = 9 })
	b := h.addJob(mrun, matrix("b"))

	got := claimedIDs(h.acquireNative(native, 4))
	slices.Sort(got)
	want := []int64{first, a}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("领取 = %v，想要 %v", got, want)
	}
	for _, id := range []int64{second, third} {
		if s := h.job(id); !strings.Contains(s.SkipReason, "仓库并发上限 1") {
			t.Errorf("job %d 的跳过原因 = %q", id, s.SkipReason)
		}
	}
	if s := h.job(b); !strings.Contains(s.SkipReason, "矩阵 max-parallel = 1") {
		t.Errorf("矩阵 job 的跳过原因 = %q", s.SkipReason)
	}
}

// TestSpotRejectsEffectsAndNonSpotEphemeralAccepts：Spot 临时 Runner 在预过滤和核心判断中均拒绝 effects:true 任务
// （以数据库中的 spot 标记为准），非 Spot 临时 Runner 可正常领取。
func TestSpotRejectsEffectsAndNonSpotEphemeralAccepts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	spot := h.addNative(func(o *nativeOpts) { o.ephemeral, o.spot = true, true })
	plain := h.addNative(func(o *nativeOpts) { o.ephemeral, o.spot = true, false })
	effJob := h.pendingJob(func(j *jobRow) { j.effects = true })
	normalJob := h.pendingJob()

	staleTrigger := *spot
	staleTrigger.Runner.Spot = false
	if got := claimedIDs(h.acquireNative(&staleTrigger, 4)); !slices.Equal(got, []int64{normalJob}) {
		t.Fatalf("Spot Runner 应仅领取普通任务 %d，实际 %v", normalJob, got)
	}
	if s := h.job(effJob); s.State != store.JobPending {
		t.Fatalf("effects 任务应保持 pending：%+v", s)
	}
	if got := claimedIDs(h.acquireNative(plain, 4)); !slices.Equal(got, []int64{effJob}) {
		t.Fatalf("非 Spot 临时 Runner 应领取 effects 任务 %d，实际 %v", effJob, got)
	}
}

// TestPermanentAndEphemeralBinPackingReserve：常驻 Runner 优先于临时 Runner；两台临时 Runner 之间忙碌者优先于空闲者（装箱）。
func TestPermanentAndEphemeralBinPackingReserve(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	perm := h.addNative(func(o *nativeOpts) {
		o.cap = &store.RunnerCapacity{Machine: store.Resources{CPU: 2, Memory: 4 * gib}, MaxJobs: 2}
	})
	ephBusy := h.addNative(func(o *nativeOpts) {
		o.ephemeral, o.spot = true, true
		o.cap = &store.RunnerCapacity{Machine: store.Resources{CPU: 8, Memory: 16 * gib}, MaxJobs: 4}
	})
	ephIdle := h.addNative(func(o *nativeOpts) {
		o.ephemeral, o.spot = true, true
		o.cap = &store.RunnerCapacity{Machine: store.Resources{CPU: 8, Memory: 16 * gib}, MaxJobs: 4}
	})

	j1 := h.pendingJob(fresh)
	if res := h.acquireNative(ephIdle, 1); len(res.Claims) != 0 || res.RetryAt.IsZero() {
		t.Fatalf("临时机应让位给常驻机：%+v", res)
	}
	if got := claimedIDs(h.acquireNative(perm, 1)); !slices.Equal(got, []int64{j1}) {
		t.Fatalf("常驻机应领取 job %d：%v", j1, got)
	}
	h.pendingJob(func(j *jobRow) { j.spec.CPU = 1 })
	h.acquireNative(perm, 1)

	seed := h.pendingJob()
	if got := claimedIDs(h.acquireNative(ephBusy, 1)); !slices.Equal(got, []int64{seed}) {
		t.Fatalf("ephBusy 应领取 seed %d：%v", seed, got)
	}
	j2 := h.pendingJob(fresh)
	if res := h.acquireNative(ephIdle, 1); len(res.Claims) != 0 || res.RetryAt.IsZero() {
		t.Fatalf("空闲临时机应让位给忙碌临时机：%+v", res)
	}
	if s := h.job(j2); !strings.Contains(s.SkipReason, "等待更合适的 Runner "+ephBusy.Runner.Name) {
		t.Fatalf("跳过原因 = %q", s.SkipReason)
	}
	if got := claimedIDs(h.acquireNative(ephBusy, 1)); !slices.Equal(got, []int64{j2}) {
		t.Fatalf("忙碌临时机应领取 job %d：%v", j2, got)
	}
}

// TestArchivedEphemeralRunnerIgnored：已归档的临时 Runner（archived_at IS NOT NULL）无法领取且不进入调度快照。
func TestArchivedEphemeralRunnerIgnored(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	archived := h.addNative(func(o *nativeOpts) { o.ephemeral = true })
	active := h.addNative(func(o *nativeOpts) { o.ephemeral = true })
	h.exec(`UPDATE ci_runners SET archived_at=now() WHERE runner_id=$1`, archived.Runner.ID)

	if _, err := Reserve(h.ctx, h.r, archived, nil, noPrepare); !errors.Is(err, ErrRevoked) {
		t.Fatalf("已归档临时 Runner 领取应返回 ErrRevoked，实际 %v", err)
	}
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
		natives, err := loadNatives(h.ctx, tx, nil)
		if err != nil {
			return err
		}
		if _, ok := natives[archived.Runner.ID]; ok {
			t.Errorf("已归档临时 Runner %d 不应出现在快照中", archived.Runner.ID)
		}
		if natives[active.Runner.ID] == nil {
			t.Errorf("活跃临时 Runner %d 应在快照中", active.Runner.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	big := h.pendingJob(func(j *jobRow) { j.spec.CPU = 64 })
	h.acquireNative(active, 1)
	if s := h.job(big); strings.Contains(s.SkipReason, archived.Runner.Name) {
		t.Fatalf("等待原因不应提及已归档临时 Runner：%q", s.SkipReason)
	}
}

// TestExclusiveSigningWithoutSecrets：仅声明 signing（无 secrets）的 host job 在真实 PG 账本中也必须计入 Exclusive，
// 阻止在同一 Native Runner 上并发调度第二个 job。
func TestExclusiveSigningWithoutSecrets(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	native := h.addNative(func(o *nativeOpts) {
		o.platforms = []string{"darwin/arm64"}
		o.executors = []string{"host", workflow.CapSigning}
		o.cap = &store.RunnerCapacity{Machine: store.Resources{CPU: 8, Memory: 16 * gib}, MaxJobs: 4}
	})
	signingJob := h.pendingJob(func(j *jobRow) {
		j.spec.Platform = "darwin/arm64"
		j.spec.Executor = workflow.ExecutorHost
		j.spec.Container = ""
		j.spec.Signing = &workflow.Signing{ProvisioningProfiles: []string{"profiles/app.mobileprovision"}}
	})
	secondJob := h.pendingJob(func(j *jobRow) {
		j.spec.Platform = "darwin/arm64"
		j.spec.Executor = workflow.ExecutorHost
		j.spec.Container = ""
	})

	if got := claimedIDs(h.acquireNative(native, 2)); !slices.Equal(got, []int64{signingJob}) {
		t.Fatalf("首次领取应仅领取独占 signing job %d，实际 %v", signingJob, got)
	}
	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
		natives, err := loadNatives(h.ctx, tx, nil)
		if err != nil {
			return err
		}
		got := natives[native.Runner.ID]
		if got == nil || got.Exclusive != 1 || got.Running != 1 {
			t.Fatalf("loadNatives 账本 = %+v，期望 Running=1 Exclusive=1", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if res := h.acquireNative(native, 2); len(res.Claims) != 0 {
		t.Fatalf("独占 signing job 运行期间不应再并发调度第二个 job %d：%+v", secondJob, claimedIDs(res))
	}
}
