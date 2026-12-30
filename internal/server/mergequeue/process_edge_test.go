package mergequeue

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// TestQueueOrder：两个 PR 排队，后一个显示排在第几个；前一个合并后，后一个落后，被更新后合并。
func TestQueueOrder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head1 := h.branch("one")
	head2 := h.branch("two")
	h.openPR(1, "one", head1)
	h.openPR(2, "two", head2)
	h.verified(1, head1, store.RunActive)
	h.verified(2, head2, store.RunSucceeded)

	h.process()
	h.wantStatus(1, "等待验证")
	h.wantStatus(2, "排在第 2 个")

	h.setRuns(1, head1, store.RunSucceeded)
	h.process()
	h.wantState(1, StateMerged, "")
	p := h.pull(2)
	if p.Updates != 1 {
		t.Fatalf("第二个 PR 落后，应被更新：%+v", p)
	}
	h.process()
	h.verified(2, p.HeadSHA, store.RunSucceeded)
	h.process()
	h.wantState(2, StateMerged, "")
}

// TestMergedOutside：PR 在队列之外被合并时记为 merged（不评论）；排在后面的 PR 关闭时直接出队。
func TestMergedOutside(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head1 := h.branch("one")
	head2 := h.branch("two")
	h.openPR(1, "one", head1)
	h.openPR(2, "two", head2)
	if _, err := h.fake.MergePull(h.repo, 1, "merge"); err != nil {
		t.Fatal(err)
	}
	h.fake.UpdatePull(h.repo, 2, func(p *fakegithub.Pull) { p.State = "closed" })
	// 改了目标分支后在队列之外合并（执行者还没处理 edited 事件）：不是合入默认分支，不打 tag（T4，独立审查发现）
	head3 := h.branch("three")
	h.openPR(3, "three", head3)
	h.fake.UpdatePull(h.repo, 3, func(p *fakegithub.Pull) {
		p.BaseRef, p.State, p.Merged, p.MergeCommitSHA, p.MergedBy = "release", "closed", true, head3, testAccount
	})

	h.process()
	h.wantState(1, StateMerged, "队列之外")
	h.wantState(2, StateRemoved, "PR 已关闭")
	h.wantState(3, StateMerged, "队列之外")
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM auto_tags WHERE repo_id=$1 AND pr_number=3`, repoID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("合入其他分支的 PR 不应记自动打 tag：%d（%v）", n, err)
	}
	// 在队列之外合并的不在这里记（由 webhook 按合并那一刻的 label 记录）：这里读到的 label 可能已经被整理过，
	// 抢先写入会让 webhook 的正确记录被忽略
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM auto_tags WHERE repo_id=$1 AND pr_number=1`, repoID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("在队列之外合并的不应由队列记自动打 tag：%d（%v）", n, err)
	}
	if p := h.pull(1); len(p.Comments) != 0 {
		t.Fatalf("不应评论：%v", p.Comments)
	}
	// 在队列之外合并时平台自己关闭关联的 issue，Kiln 不处理
	if st := h.issuesState(1); st != "" {
		t.Fatalf("在队列之外合并不应关闭关联的 issue：issues_state=%q", st)
	}
}

// TestConfig：从默认分支读取合并方式；配置有错误时等待并显示原因。
func TestConfig(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.commit(map[string]string{".kiln/merge.yml": "method: fast\n"}, "错误的配置")
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)

	h.process()
	h.wantStatus(7, "配置错误")

	h.commit(map[string]string{".kiln/merge.yml": "method: merge\n"}, "修好配置")
	h.process()
	// 修好配置让 main 前进了：先更新，再合并
	p := h.pull(7)
	h.process()
	h.verified(7, p.HeadSHA, store.RunSucceeded)
	h.process()
	h.wantState(7, StateMerged, "")
	if p := h.pull(7); p.MergeMethod != "merge" {
		t.Fatalf("合并方式 %s，想要 merge", p.MergeMethod)
	}
}

// TestRequired：必需的验证来自默认分支的 .kiln/merge.yml。PR head 的 workflow 由 PR 决定，PR 删掉必需的
// job 后其余验证都通过也不合并；必需的验证都在并且成功时合并。
func TestRequired(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.commit(map[string]string{".kiln/merge.yml": "required: [ci/test, lint]\n"}, "要求 ci/test 和 lint")
	run := func(n int, head, wf, name string, jobs map[string]store.JobState) {
		h.t.Helper()
		var id int64
		if err := h.db.QueryRow(h.ctx, `INSERT INTO runs (repo_id, workflow, workflow_name, event, ref, sha, source, dedupe_key, pr_number, state, github_ctx)
			VALUES ($1,$2,$3,'pull_request',$4,$5,'webhook',gen_random_uuid()::text,$6,'succeeded','{"base_ref":"main"}') RETURNING id`,
			repoID, wf, name, workflow.PullRef(n), head, n).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for job, st := range jobs {
			h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
				VALUES ('normal', $1, $2, $2, $2, '{}', 'linux/arm64', 'oci', $3)`, id, job, string(st))
		}
	}

	// PR #7 删掉了 ci.yml 中的 test job：其他 job 和 lint 都通过也不合并
	head := h.branch("drop-test")
	h.openPR(7, "drop-test", head)
	h.planned(7, head, "main")
	run(7, head, "ci.yml", "ci", map[string]store.JobState{"check": store.JobSucceeded})
	run(7, head, "lint.yml", "Lint", map[string]store.JobState{"lint": store.JobSucceeded})
	h.process()
	h.wantState(7, StateRemoved, "缺少必需的验证：ci/test")
	if p := h.pull(7); p.Merged || len(p.Comments) != 1 || !strings.Contains(p.Comments[0], "ci/test") {
		t.Fatalf("应出队并评论原因：%+v", p)
	}

	// PR #8：必需的验证都在并且成功
	head = h.branch("ok")
	h.openPR(8, "ok", head)
	h.planned(8, head, "main")
	run(8, head, "ci.yml", "ci", map[string]store.JobState{"check": store.JobSucceeded, "test": store.JobSucceeded})
	run(8, head, "lint.yml", "Lint", map[string]store.JobState{"lint": store.JobSucceeded})
	h.process()
	h.wantState(8, StateMerged, "")
}

// afterQuery 在 armed 之后、第一个包含 match 的 SELECT 结束时（Query 的结果读完、关闭时）调用 fn。
type afterQuery struct {
	match string
	fn    func()
	armed atomic.Bool
	done  atomic.Bool
}

type sqlKey struct{}

func (a *afterQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, sqlKey{}, d.SQL)
}

func (a *afterQuery) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(sqlKey{}).(string)
	if a.armed.Load() && strings.HasPrefix(strings.TrimSpace(sql), "SELECT") && strings.Contains(sql, a.match) &&
		a.done.CompareAndSwap(false, true) {
		a.fn()
	}
}

// TestRerunDuringLoad：读取 run 之后、读取 job 之前用户重跑了必需的 workflow（重跑在一个事务中把 run 改回 active、
// current_rerun+1 并创建新的 pending job）。以前分两次读，旧一轮已结束的 run 配上新一轮的 pending job，PR 被当成
// 验证没有成功而出队；现在 run 和 job 来自同一个快照。
func TestRerunDuringLoad(t *testing.T) {
	t.Parallel()
	url := pgtest.URL(t)
	other, err := pgxpool.New(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	var runID int64
	tracer := &afterQuery{match: "FROM runs", fn: func() {
		ctx := context.WithoutCancel(t.Context())
		tx, err := other.Begin(ctx)
		if err != nil {
			panic(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, q := range []string{
			`UPDATE runs SET current_rerun=1, state='active' WHERE id=$1`,
			`INSERT INTO run_reruns (run_id, rerun, state) VALUES ($1, 1, 'active')`,
			`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state)
				VALUES ('normal', $1, 1, 'test', 'test', 'test', '{}', 'linux/arm64', 'oci', 'pending')`,
		} {
			if _, err := tx.Exec(ctx, q, runID); err != nil {
				panic(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			panic(err)
		}
	}}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := newHarnessDB(t, store.New(pool))
	h.commit(map[string]string{".kiln/merge.yml": "required: [ci/test]\n"}, "要求 ci/test")
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.planned(7, head, "main")
	if err := h.db.QueryRow(h.ctx, `INSERT INTO runs (repo_id, workflow, workflow_name, event, ref, sha, source, dedupe_key, pr_number, state, github_ctx)
		VALUES ($1,'ci.yml','ci','pull_request',$2,$3,'webhook',gen_random_uuid()::text,7,'succeeded','{"base_ref":"main"}') RETURNING id`,
		repoID, workflow.PullRef(7), head).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
		VALUES ('normal', $1, 'test', 'test', 'test', '{}', 'linux/arm64', 'oci', 'succeeded')`, runID)
	tracer.armed.Store(true)
	h.process()
	if !tracer.done.Load() {
		t.Fatal("没有在读取 run 之后插入重跑")
	}
	if e := h.entry(7); e.State == StateRemoved {
		t.Fatalf("重跑与读取交错时 PR 被移出队列：%s", e.Reason)
	}
	if p := h.pull(7); len(p.Comments) != 0 {
		t.Fatalf("不应评论：%q", p.Comments)
	}
	// 这一次按重跑之前的快照处理（验证已经成功）；之后的处理看到正在重跑的 run，等待它结束
	if e := h.entry(7); e.State == StateQueued {
		h.process()
		h.wantStatus(7, "等待验证")
	}
}

// TestBusy：另一次处理持有仓库的锁时返回 ErrBusy。
func TestBusy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	conn, err := h.db.Acquire(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(h.ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, lockKey(repoID)); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Process(h.ctx, repoID); !errors.Is(err, ErrBusy) {
		t.Fatalf("Process() = %v，想要 ErrBusy", err)
	}
}

// TestAddRemove：Dashboard / CLI 入队时加 label、记录 head；移除时去掉 label，由执行者出队（不评论）。
func TestAddRemove(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.fake.SetPull(h.repo, fakegithub.Pull{Number: 7, HeadRef: "feature", HeadSHA: head})
	repo, err := store.GetRepo(h.ctx, h.db, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if added, err := h.svc.Add(h.ctx, repo, 7, "admin"); err != nil || !added {
		t.Fatalf("Add = %v, %v", added, err)
	}
	if added, err := h.svc.Add(h.ctx, repo, 7, "admin"); err != nil || added {
		t.Fatalf("重复 Add = %v, %v，想要已经在队列中", added, err)
	}
	if e := h.entry(7); e.HeadSHA != head || e.EnqueuedBy != "admin" {
		t.Fatalf("记录 = %+v", e)
	}
	if p := h.pull(7); len(p.Labels) != 1 || p.Labels[0] != Label {
		t.Fatalf("应加上 label：%v", p.Labels)
	}
	if err := h.svc.Remove(h.ctx, repo, 7, "admin"); err != nil {
		t.Fatal(err)
	}
	h.process()
	h.wantState(7, StateRemoved, "去掉了")
	if p := h.pull(7); len(p.Labels) != 0 || len(p.Comments) != 0 {
		t.Fatalf("PR = %+v", p)
	}
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.State = "closed" })
	if _, err := h.svc.Add(h.ctx, repo, 7, "admin"); err == nil {
		t.Fatal("关闭的 PR 不能入队")
	}
}

// TestNotify：只在仓库（或 PR）有排队中的项时写入通知。
func TestNotify(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	count := func() int {
		var n int
		if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND state='pending'`, mqevents.KindMergeQueue).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := h.svc.Notify(h.ctx, repoID, 0); err != nil || count() != 0 {
		t.Fatalf("队列为空时不应通知：%v，%d", err, count())
	}
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.exec(`DELETE FROM outbox`)
	if err := h.svc.Notify(h.ctx, repoID, 8); err != nil || count() != 0 {
		t.Fatalf("不在队列中的 PR 不应通知：%v，%d", err, count())
	}
	if err := h.svc.Notify(h.ctx, repoID, 7); err != nil || count() != 1 {
		t.Fatalf("队列中的 PR 应通知：%v，%d", err, count())
	}
}

// TestRecentByFinishedAt：最近结束的项按结束时间排序，最早入队、最后结束的项排在最前（不会被截断掉）。
func TestRecentByFinishedAt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, finished_at) VALUES ($1, 1, 'merged', now())`, repoID)
	for pr := 2; pr <= 4; pr++ {
		h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, finished_at) VALUES ($1, $2, 'removed', now() - interval '1 day')`, repoID, pr)
	}
	h.exec(`INSERT INTO merge_queue (repo_id, pr_number) VALUES ($1, 5)`, repoID)
	es, err := Recent(h.ctx, h.db, []int64{repoID}, 3)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]int, 0, len(es))
	for _, e := range es {
		got = append(got, e.PR)
	}
	if want := []int{1, 4, 3}; !slices.Equal(got, want) {
		t.Fatalf("Recent = %v，想要 %v", got, want)
	}
}

// TestInactiveRepo：仓库停用（从 installation 中移除、App 被卸载）后，处理时把排队中的项全部出队，不再请求平台；
// 兜底检查之后不再通知这个仓库。
func TestInactiveRepo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.openPR(7, "feature", h.branch("feature"))
	h.openPR(8, "other", h.branch("other"))
	h.exec(`UPDATE repos SET active=false WHERE id=$1`, repoID)
	h.fake.RemoveRepo(h.repo)

	mark := len(h.fake.Requests())
	h.process()
	if reqs := h.fake.Requests()[mark:]; len(reqs) != 0 {
		t.Fatalf("停用的仓库不应请求平台：%v", reqs)
	}
	for _, n := range []int{7, 8} {
		h.wantState(n, StateRemoved, "仓库已停用")
	}
	var audits int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action='mergequeue.removed'`).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("审计日志 %d 条（%v），想要 2 条", audits, err)
	}
	h.exec(`DELETE FROM outbox`)
	if err := h.svc.sweep(h.ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM outbox WHERE kind=$1`, mqevents.KindMergeQueue).Scan(&n); err != nil || n != 0 {
		t.Fatalf("兜底检查不应再通知停用的仓库：%d（%v）", n, err)
	}
}

// TestSingleConnectionPool：连接池上限为 1 时（DATABASE_URL 的 pool_max_conns=1）也能处理：持有仓库锁的连接
// 用于这次处理的全部查询和事务，不再从连接池借第二个连接。
func TestSingleConnectionPool(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cfg := h.db.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(h.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h.svc.db = store.New(pool)

	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	if err := h.svc.Process(ctx, repoID); err != nil {
		t.Fatalf("Process：%v", err)
	}
	h.wantState(7, StateMerged, "")

	// 停用的仓库同样
	h.openPR(8, "other", h.branch("other"))
	h.exec(`UPDATE repos SET active=false WHERE id=$1`, repoID)
	if err := h.svc.Process(ctx, repoID); err != nil {
		t.Fatalf("Process：%v", err)
	}
	h.wantState(8, StateRemoved, "仓库已停用")
}

// TestRemoveWithPeerBranchFailurePreservesOutboxBackoff（F07）：同一轮处理中，一个 PR 因新 commit 出队并记录自动入队候选，
// 另一条目标分支发生暂时失败时，Process 不重入队 outbox（保留既有退避和 updated_at）；下一轮重试后自动入队新 head 并合并。
func TestRemoveWithPeerBranchFailurePreservesOutboxBackoff(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.commit(map[string]string{".kiln/merge.yml": "branches: [main, dev]\nauto: true\nrequired: [ci, lint]\n"}, "开启多分支和 auto")
	h.targetBranch("dev")

	// PR #7 指向 main：入队后用户推送新 head，验证已通过
	h1 := h.branch("feature-main")
	h.openPR(7, "feature-main", h1)
	h.git("checkout", "-q", "feature-main")
	h2 := h.commit(map[string]string{"more.txt": "2\n"}, "新的 commit")
	h.git("checkout", "-q", "main")
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.HeadSHA = h2 })
	h.autoRuns(7, h2, store.RunSucceeded, store.RunSucceeded)

	// PR #8 指向 dev：合并时返回 502（本轮失败）
	d8 := h.branchFrom("feature-dev", "dev")
	h.openPRBase(8, "feature-dev", d8, "dev")
	h.autoRunsBase(8, d8, "dev", store.RunSucceeded, store.RunSucceeded)
	h.fake.SetFault("PUT /repos/alice/demo/pulls/8/merge", fakegithub.Fault{Status: http.StatusBadGateway})

	// 预先将 mergequeue outbox 置为退避状态
	future := time.Now().Add(20 * time.Minute)
	h.exec(`UPDATE outbox SET state='pending', attempts=3, last_error='prev', next_attempt_at=$1, updated_at=now()-interval '5 minutes' WHERE kind=$2`,
		future, mqevents.KindMergeQueue)
	var beforeUpdated time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT updated_at FROM outbox WHERE kind=$1`, mqevents.KindMergeQueue).Scan(&beforeUpdated); err != nil {
		t.Fatal(err)
	}

	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("dev 分支合并 502 时 Process 应返回错误")
	}

	// outbox 退避未被自入队破坏
	var attempts int
	var lastErr string
	var nextAt, afterUpdated time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT attempts, coalesce(last_error,''), next_attempt_at, updated_at FROM outbox WHERE kind=$1`,
		mqevents.KindMergeQueue).Scan(&attempts, &lastErr, &nextAt, &afterUpdated); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || lastErr != "prev" || nextAt.Before(future.Add(-2*time.Second)) || !afterUpdated.Equal(beforeUpdated) {
		t.Fatalf("失败路径不应碰 outbox 退避：attempts=%d last_error=%q next=%s updated=%s (before %s)",
			attempts, lastErr, nextAt, afterUpdated, beforeUpdated)
	}
	// 候选已持久化，下一轮重试自动入队新 head 并合并
	if got := h.candidates(); !slices.Equal(got, []int{7}) {
		t.Fatalf("PR #7 候选应保留：%v", got)
	}
	h.process()
	e := h.wantState(7, StateMerged, "")
	if e.HeadSHA != h2 || e.EnqueuedBy != AutoActor {
		t.Fatalf("下一轮重试后新 head 应自动入队并合并：%+v", e)
	}
}

// TestReleaseSenderAttribution（F43）：验证 webhook（github:<login>）、Dashboard/CLI 裸登录名、未绑定 admin、
// auto、空串和 Bot 入队时对人类作者与 Bot 作者 PR 的 auto_tags.merged_by / sender_is_bot 归因。
func TestReleaseSenderAttribution(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		enqueuedBy string
		author     string
		wantSender string
		wantBot    bool
	}{
		{"webhook 人类入队（人类 PR）", "github:alice", "bob", "alice", false},
		{"webhook 人类入队（Bot PR）", "github:alice", "renovate[bot]", "alice", false},
		{"Dashboard/CLI 裸登录名（人类 PR）", "alice", "bob", "alice", false},
		{"Dashboard/CLI 裸登录名（Bot PR）", "alice", "renovate[bot]", "alice", false},
		{"未绑定 admin（人类 PR）", "admin", "bob", "admin", false},
		{"未绑定 admin（Bot PR）", "admin", "renovate[bot]", "admin", false},
		{"自动入队（人类 PR）", AutoActor, "bob", "bob", false},
		{"自动入队（Bot PR）", AutoActor, "renovate[bot]", "renovate[bot]", true},
		{"空操作者（人类 PR）", "", "bob", "bob", false},
		{"空操作者（Bot PR）", "", "renovate[bot]", "renovate[bot]", true},
		{"App bot 入队（人类 PR）", "github:kiln-test[bot]", "bob", "bob", false},
		{"App bot 入队（Bot PR）", "github:kiln-test[bot]", "renovate[bot]", "renovate[bot]", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			head := h.branch("feature")
			h.fake.SetPull(h.repo, fakegithub.Pull{
				Number: 7, Title: "PR", HeadRef: "feature", HeadSHA: head, Author: tc.author, Labels: []string{Label},
			})
			if _, err := h.svc.Enqueue(h.ctx, repoID, 7, head, "main", tc.enqueuedBy); err != nil {
				t.Fatal(err)
			}
			h.verified(7, head, store.RunSucceeded)
			h.process()
			e := h.wantState(7, StateMerged, "")

			var mergedBy string
			var senderIsBot bool
			if err := h.db.QueryRow(h.ctx, `SELECT merged_by, sender_is_bot FROM auto_tags WHERE repo_id=$1 AND sha=$2`,
				repoID, e.MergeSHA).Scan(&mergedBy, &senderIsBot); err != nil {
				t.Fatal(err)
			}
			if mergedBy != tc.wantSender || senderIsBot != tc.wantBot {
				t.Fatalf("merged_by=%q sender_is_bot=%v，期望 %q %v", mergedBy, senderIsBot, tc.wantSender, tc.wantBot)
			}
		})
	}
}

// TestNoteParamsIgnoresLegacyJSONBKeys（F50）：删除历史死字段 From/WorkItem 后，含旧 JSONB 键的历史行仍可无错扫描。
func TestNoteParamsIgnoresLegacyJSONBKeys(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, head_sha, enqueued_by, reason_code, reason_params, finished_at)
		VALUES ($1, 77, 'removed', 'deadbeef', 'auto', $2, '{"branch":"main","from":"dev","work_item":42}'::jsonb, now())`,
		repoID, ReasonBranchNotAllowed)
	e, err := Latest(h.ctx, h.db, repoID, 77)
	if err != nil {
		t.Fatalf("扫描含旧 JSONB 键的记录失败：%v", err)
	}
	if e == nil || e.ReasonNote.Params.Branch != "main" {
		t.Fatalf("扫描结果 = %+v，期望 Branch=main", e)
	}
}
