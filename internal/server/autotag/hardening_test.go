package autotag

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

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
