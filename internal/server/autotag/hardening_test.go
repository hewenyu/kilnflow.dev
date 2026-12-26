package autotag

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/forge"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestPlanTaggedStopsAtMaxTriesAndRetryResets(t *testing.T) {
	t.Parallel()
	h := newHarness(t, tagConfig)
	sha := h.commit(nil, "PR 1")
	h.record(sha, 1)
	h.planner.fail = maxPlanTries + 2

	for i := 1; i < maxPlanTries; i++ {
		_ = h.process()
		r := h.wantState(sha, StateTagged, "v0.1.0")
		if r.Tries != i {
			t.Fatalf("第 %d 次失败后 tries = %d", i, r.Tries)
		}
	}
	_ = h.process()
	r := h.wantState(sha, StateFailed, "v0.1.0")
	if r.Tries != maxPlanTries || r.ReasonNote.Code != "" {
		t.Fatalf("达到上限后记录状态异常: %+v", r)
	}
	var audits int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action='autotag.failed' AND detail->>'sha'=$1`, sha).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("autotag.failed 审计条数 = %d, err = %v", audits, err)
	}

	if err := h.svc.Retry(h.ctx, repoID, sha, "admin"); err != nil {
		t.Fatalf("Retry 失败: %v", err)
	}
	retried := h.wantState(sha, StatePending, "")
	if retried.Tries != 0 {
		t.Fatalf("Retry 后 tries = %d，预期 0", retried.Tries)
	}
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
