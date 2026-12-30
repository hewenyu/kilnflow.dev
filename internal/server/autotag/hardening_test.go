package autotag

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/forge"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestPlanTaggedStopsAtMaxTriesAndRetryResets(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)
	h.planner.fail = maxPlanTries

	for i := 1; i < maxPlanTries; i++ {
		_ = h.process()
		r := h.wantState(sha, StateTagged, "v0.1.0")
		if r.Tries != i {
			t.Fatalf("第 %d 次失败后 tries = %d", i, r.Tries)
		}
	}
	_ = h.process()
	r := h.wantState(sha, StateFailed, "v0.1.0")
	if r.Tries != maxPlanTries || r.ReasonNote.Code != ReasonPlanFailed {
		t.Fatalf("达到上限后记录状态异常: %+v", r)
	}
	var audits int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action='autotag.failed' AND detail->>'sha'=$1`, sha).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("autotag.failed 审计条数 = %d, err = %v", audits, err)
	}

	h.commit(map[string]string{".kiln/merge.yml": "tag:\n  prefix: release-\n"}, "修改后续版本的前缀")
	if err := h.svc.Retry(h.ctx, repoID, sha, "admin"); err != nil {
		t.Fatalf("Retry 失败: %v", err)
	}
	retried := h.wantState(sha, StateTagged, "v0.1.0")
	if retried.Tries != 0 {
		t.Fatalf("Retry 后 tries = %d，预期 0", retried.Tries)
	}
	h.mustProcess()
	h.wantState(sha, StatePlanned, "v0.1.0")
	if tags := h.tagsAt(sha); len(tags) != 1 || tags[0] != "v0.1.0" {
		t.Errorf("重试规划时不应再打一个 tag：%v", tags)
	}
}

func TestPlanSuccessAfterConcurrentFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)
	h.planner.fail = maxPlanTries
	for range maxPlanTries - 1 {
		if err := h.process(); err == nil {
			t.Fatal("应报告规划失败")
		}
	}
	// 规划在仓库锁外执行。两次处理都读到了 tagged，一次耗尽重试次数后，另一次才返回成功。
	pending := h.wantState(sha, StateTagged, "v0.1.0")
	planErr := h.process()
	if planErr == nil {
		t.Fatal("最后一次失败应有返回值")
	}
	h.wantState(sha, StateFailed, "v0.1.0")
	repo, err := store.GetRepo(h.ctx, h.db, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.plan(h.ctx, repo, pending); err != nil {
		t.Fatal(err)
	}
	h.wantState(sha, StatePlanned, "v0.1.0")
	if err := h.svc.recordPlanFailure(h.ctx, pending, planErr); err != nil {
		t.Fatal(err)
	}
	h.wantState(sha, StatePlanned, "v0.1.0")
}

func TestRetryLegacyPlanFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.git("tag", "v0.1.0", sha)
	h.record(sha, 1)
	if _, err := h.db.Exec(h.ctx, `UPDATE auto_tags SET state='failed', tag='v0.1.0', tries=$2, reason_code='' WHERE sha=$1`, sha, maxPlanTries); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Retry(h.ctx, repoID, sha, "admin"); err != nil {
		t.Fatal(err)
	}
	h.wantState(sha, StateTagged, "v0.1.0")
}

func TestPlanRetriesStartAfterTagCreation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)
	h.fake.SetFault(refsRoute, fakegithub.Fault{Status: http.StatusServiceUnavailable, Times: maxPlanTries - 1})
	for range maxPlanTries - 1 {
		if err := h.process(); err == nil {
			t.Fatal("创建 tag 暂时失败时应返回错误")
		}
	}
	h.wantState(sha, StateTagging, "v0.1.0")
	h.planner.fail = 1
	if err := h.process(); err == nil {
		t.Fatal("首次规划失败时应返回错误")
	}
	if r := h.wantState(sha, StateTagged, "v0.1.0"); r.Tries != 1 {
		t.Fatalf("建 tag 的失败次数不应计入规划，tries=%d", r.Tries)
	}
	h.mustProcess()
	h.wantState(sha, StatePlanned, "v0.1.0")
}

type countingTagsForge struct {
	forge.Repo
	calls atomic.Int32
}

func (c *countingTagsForge) Tags(ctx context.Context, prefix string, match func(string) bool) ([]forge.Tag, error) {
	c.calls.Add(1)
	return c.Repo.Tags(ctx, prefix, match)
}

func TestKnownTagsCachesPerPass(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	conn, err := h.db.Acquire(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	repo, err := store.GetRepo(h.ctx, conn, repoID)
	if err != nil {
		t.Fatal(err)
	}
	cf := &countingTagsForge{Repo: h.svc.forge(repo)}
	p := &pass{s: h.svc, repo: repo, f: cf, conn: conn, occupied: map[string]string{}}
	if _, err := p.knownTags(h.ctx, "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.knownTags(h.ctx, "v"); err != nil {
		t.Fatal(err)
	}
	if got := cf.calls.Load(); got != 1 {
		t.Fatalf("同一轮 knownTags 调用平台 Tags = %d 次，预期 1 次", got)
	}
}

func TestTagCreationStopsAtMaxTagTriesAndUnblocksNextCommit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha1 := h.commit(nil, "PR 1")
	sha2 := h.commit(nil, "PR 2")
	h.record(sha1, 1)
	h.record(sha2, 2)

	h.fake.SetFault(refsRoute, fakegithub.Fault{Status: http.StatusBadGateway, Times: maxTagTries})
	for i := 1; i < maxTagTries; i++ {
		if err := h.process(); err == nil {
			t.Fatalf("第 %d 次建 tag 502 应返回错误", i)
		}
		if r := h.wantState(sha1, StateTagging, "v0.1.0"); r.Tries != i {
			t.Fatalf("第 %d 次失败后 tries=%d", i, r.Tries)
		}
		// 尚未超限时后一条保持 pending，不越序（T3）
		h.wantState(sha2, StatePending, "")
	}

	// 第 maxTagTries 次失败：sha1 转 failed(tag_failed) 并解除队头阻塞，sha2 照常打 tag 并规划
	h.mustProcess()
	r1 := h.wantState(sha1, StateFailed, "v0.1.0")
	if r1.Tries != maxTagTries || r1.ReasonNote.Code != ReasonTagFailed {
		t.Fatalf("超限后 sha1 = %+v，期望 failed(tag_failed), tries=%d", r1, maxTagTries)
	}
	var audits int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action='autotag.failed' AND detail->>'sha'=$1`, sha1).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("autotag.failed 审计条数 = %d, err = %v", audits, err)
	}
	h.wantState(sha2, StatePlanned, "v0.1.0")
}

func TestRateLimitDoesNotIncrementTagTries(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)

	h.fake.SetRateLimit(h.fake.InstallationID, &fakegithub.RateLimit{Status: http.StatusTooManyRequests, Until: time.Now().Add(time.Hour)})
	if err := h.process(); err == nil {
		t.Fatal("限流时应返回错误")
	}
	if r := h.wantState(sha, StatePending, ""); r.Tries != 0 {
		t.Fatalf("限流不应递增 tries，实际 tries=%d", r.Tries)
	}
}

func TestRetryTagFailedRecognizesExistingTagWithoutDuplicate(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)

	// 第一次创建响应丢失（tag 实际已在 GitHub 建出），随后按名查询连续 502 耗尽 maxTagTries
	h.fake.SetFault(refsRoute, fakegithub.Fault{Lost: true})
	if err := h.process(); err == nil {
		t.Fatal("响应丢失应返回错误")
	}
	h.wantState(sha, StateTagging, "v0.1.0")

	const tagQueryRoute = "GET /repos/alice/demo/git/ref/tags/v0.1.0"
	h.fake.SetFault(tagQueryRoute, fakegithub.Fault{Status: http.StatusBadGateway, Times: maxTagTries - 1})
	for range maxTagTries - 2 {
		if err := h.process(); err == nil {
			t.Fatal("查 tag 502 应返回错误")
		}
	}
	h.mustProcess()
	r := h.wantState(sha, StateFailed, "v0.1.0")
	if r.ReasonNote.Code != ReasonTagFailed {
		t.Fatalf("应转 failed(tag_failed)：%+v", r)
	}

	// 人工 Retry 回到 pending：decide 按 knownTags 认出既有 v0.1.0，不重复建 tag，直接续做规划
	if err := h.svc.Retry(h.ctx, repoID, sha, "admin"); err != nil {
		t.Fatalf("Retry：%v", err)
	}
	h.wantState(sha, StatePending, "")
	createBefore := 0
	for _, req := range h.fake.Requests() {
		if req == refsRoute {
			createBefore++
		}
	}
	h.mustProcess()
	h.wantState(sha, StatePlanned, "v0.1.0")
	createAfter := 0
	for _, req := range h.fake.Requests() {
		if req == refsRoute {
			createAfter++
		}
	}
	if createAfter != createBefore {
		t.Fatalf("已有 tag 时不应重复建 tag：创建请求从 %d 增至 %d", createBefore, createAfter)
	}
}

func TestAutoTagSweepUsesWakeWithoutResettingBackoff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)

	future := time.Now().Add(30 * time.Minute)
	if _, err := h.db.Exec(h.ctx, `UPDATE outbox SET state='pending', attempts=5, last_error='502', next_attempt_at=$1 WHERE kind='autotag.repo'`, future); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.sweep(h.ctx); err != nil {
		t.Fatal(err)
	}
	var attempts int
	var lastErr string
	var nextAt time.Time
	if err := h.db.QueryRow(h.ctx, `SELECT attempts, coalesce(last_error,''), next_attempt_at FROM outbox WHERE kind='autotag.repo'`).Scan(&attempts, &lastErr, &nextAt); err != nil {
		t.Fatal(err)
	}
	if attempts != 5 || lastErr != "502" || nextAt.Before(future.Add(-2*time.Second)) {
		t.Fatalf("sweep 不应重置退避：attempts=%d last_error=%q next_attempt_at=%s", attempts, lastErr, nextAt)
	}
}
