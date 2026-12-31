package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type quotaCountingTx struct {
	pgx.Tx
	runRepoQueries int
}

func (c *quotaCountingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "FROM runs") || strings.Contains(sql, "FROM repos") {
		c.runRepoQueries++
	}
	return c.Tx.Query(ctx, sql, args...)
}

func TestReplayedBatchesJobReads(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	runner := h.addNative(func(o *nativeOpts) {
		o.cap = &store.RunnerCapacity{Machine: store.Resources{CPU: 16, Memory: 64 * gib}, MaxJobs: 6}
	})
	repo := h.addRepo(10)
	run := h.addRun(repo)
	wantJobs := make([]int64, 5)
	for i := range wantJobs {
		wantJobs[i] = h.addJob(run)
	}

	tr := *runner
	tr.MaxJobs = 5
	tr.RequestID = "req-batch-replay"
	first, err := Reserve(h.ctx, h.r, &tr, nil, noPrepare)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Claims) != 1 {
		t.Fatalf("单机单任务下首次应仅领取 1 个 job，实际 %d", len(first.Claims))
	}
	expected := slices.Clone(first.Claims)
	for _, jid := range wantJobs {
		if jid == first.Claims[0].Job.ID {
			continue
		}
		var aid int64
		if err := h.db.QueryRow(h.ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id)
			VALUES ($1, 1, $2, $3) RETURNING id`, jid, runner.Runner.ID, tr.RequestID).Scan(&aid); err != nil {
			t.Fatal(err)
		}
		h.exec(`UPDATE jobs SET state='running', epoch=1, current_attempt_id=$2 WHERE id=$1`, jid, aid)
		expected = append(expected, Claim[struct{}]{Job: &cistore.Job{ID: jid}, AttemptID: aid, Epoch: 1})
	}

	// Replayed 应仅发 2 次查询（attempts JOIN jobs + 批量 QueryJobs），不再逐个 GetJob。
	before := h.db.Stat().AcquireCount()
	replayed, err := Replayed(h.ctx, h.db, runner.Runner.ID, tr.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if acquires := h.db.Stat().AcquireCount() - before; acquires > 2 {
		t.Fatalf("5 个重放 job 触发了 %d 次连接借用，应为 <= 2", acquires)
	}
	if len(replayed) != len(expected) {
		t.Fatalf("Replayed 返回 %d 条，期望 %d", len(replayed), len(expected))
	}
	for i, c := range replayed {
		if c.AttemptID != expected[i].AttemptID || c.Epoch != expected[i].Epoch || c.Job.ID != expected[i].Job.ID {
			t.Errorf("第 %d 项重放结果不匹配：got=%+v want=%+v", i, c, expected[i])
		}
	}

	// 没有匹配记录时只查 1 次即返回空。
	before = h.db.Stat().AcquireCount()
	empty, err := Replayed(h.ctx, h.db, runner.Runner.ID, "req-unknown")
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 || h.db.Stat().AcquireCount()-before != 1 {
		t.Fatalf("空重放应返回空且仅查询 1 次：len=%d", len(empty))
	}
}

func TestLockAndLoadQuotasPreservesLimitsAndLocks(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	repoA := h.addRepo(1) // 仓库并发上限 1
	repoB := h.addRepo(0) // 无仓库并发上限，靠矩阵 max_parallel=1 触发配额锁
	repoC := h.addRepo(0) // 既无仓库并发上限也无 max_parallel：不需要配额锁

	runA := h.addRun(repoA)
	runB := h.addRun(repoB)
	runC := h.addRun(repoC)

	// repoA 已有 1 个 running job + 1 个 pending job
	h.addJob(runA, func(j *jobRow) { j.state = store.JobRunning })
	candA := h.addJob(runA)

	// repoB 矩阵 test 已有 1 个 running job + 1 个 pending sibling（max_parallel=1）
	h.addJob(runB, func(j *jobRow) {
		j.name = "matrix"
		j.state = store.JobRunning
		j.spec.MaxParallel = 1
	})
	candB := h.addJob(runB, func(j *jobRow) {
		j.name = "matrix"
		j.spec.MaxParallel = 1
	})
	candC := h.addJob(runC)

	cands, err := cistore.QueryJobs(h.ctx, h.db, `id = ANY($1) ORDER BY id`, []int64{candA, candB, candC})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.db.Tx(h.ctx, func(tx pgx.Tx) error {
		ct := &quotaCountingTx{Tx: tx}
		q, err := lockAndLoadQuotas(h.ctx, ct, cands)
		if err != nil {
			return err
		}
		if ct.runRepoQueries != 1 {
			t.Errorf("lockAndLoadQuotas 查询 runs/repos 共 %d 次，期望合并为 1 次", ct.runRepoQueries)
		}
		if c, err := q.Counts(cands[0]); err != nil || c.RepoID != repoA || c.RepoMax != 1 || c.RepoRunning != 1 {
			t.Errorf("repoA 配额计数 = %+v, err=%v", c, err)
		}
		if c, err := q.Counts(cands[1]); err != nil || c.RepoID != repoB || c.RepoMax != 0 || c.RepoRunning != 1 || c.Siblings != 1 {
			t.Errorf("repoB 矩阵配额计数 = %+v, err=%v", c, err)
		}
		if c, err := q.Counts(cands[2]); err != nil || c.RepoID != repoC || c.RepoMax != 0 || c.RepoRunning != 0 || c.Siblings != 0 {
			t.Errorf("repoC 配额计数 = %+v, err=%v", c, err)
		}

		// 验证本次事务确实仅对 repoA 和 repoB 持有事务级配额 advisory lock。
		var locks int
		if err := tx.QueryRow(h.ctx, `SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory' AND granted`).Scan(&locks); err != nil {
			return err
		}
		if locks != 2 {
			t.Errorf("事务级配额锁数量 = %d，期望 2（仅 repoA 与 repoB）", locks)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 端到端 Reserve 校验：repoA 与 repoB 被配额挡住，仅 repoC 应被领取。
	runner := h.addNative()
	res := h.acquireNative(runner, 4)
	if got := claimedIDs(res); !slices.Equal(got, []int64{candC}) {
		t.Fatalf("配额限制下领取的 job = %v，期望仅 [%d]", got, candC)
	}
}
