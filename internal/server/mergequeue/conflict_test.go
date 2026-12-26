package mergequeue

import (
	"slices"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// conflictPR 制造与 main 冲突的 PR n（feature 与 main 改同一行），验证通过、排在队列中，返回 PR 的 head。
func (h *harness) conflictPR(n int, branch string) string {
	h.t.Helper()
	h.git("checkout", "-q", "-b", branch, "main")
	head := h.commit(map[string]string{"README.md": branch + "\n"}, branch)
	h.git("checkout", "-q", "main")
	h.commit(map[string]string{"README.md": "main 的改动 " + branch + "\n"}, "别的 PR 合并："+branch)
	h.openPR(n, branch, head)
	h.verified(n, head, store.RunSucceeded)
	return head
}

// TestConflictMergeabilityUnknown：平台回答冲突、PR 的 mergeability 却还没有计算完成时不算冲突：不出队，保留更新
// 意图稍后重新请求（计入次数）；一直没有确认时按更新超时出队。
func TestConflictMergeabilityUnknown(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.conflictPR(7, "feature")
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Mergeability = fakegithub.MergeabilityUnknown })
	for i := 1; i <= maxUpdateTries; i++ {
		if err := h.svc.Process(h.ctx, repoID); err == nil {
			t.Fatalf("第 %d 次：等待计算可合并状态时应稍后重试", i)
		}
		e := h.entry(7)
		if e.State != StateQueued || e.ActionTries != i || e.ActionAt != nil || !strings.Contains(e.Status, "可合并状态是 unknown") {
			t.Fatalf("第 %d 次：%+v", i, e)
		}
	}
	h.process()
	e := h.wantState(7, StateRemoved, "更新 PR 分支 3 次都没有完成")
	if e.Removal != "" {
		t.Fatalf("可合并状态一直不确定：removal=%q", e.Removal)
	}
}

// TestConflictMergeabilityResolves：可合并状态确认之后（第二次请求时 GitHub 已经算完）按冲突出队并请提交者处理。
func TestConflictMergeabilityResolves(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.conflictPR(7, "feature")
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Mergeability = fakegithub.MergeabilityUnknown })
	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("等待计算可合并状态时应稍后重试")
	}
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Mergeability = nil })
	h.process()
	e := h.wantState(7, StateRemoved, "请提交者")
	if e.Removal != RemovalConflictAuthor {
		t.Fatalf("确认冲突后：%+v", e)
	}
	if p := h.pull(7); len(p.Comments) != 1 || slices.Contains(p.Labels, Label) {
		t.Fatalf("PR = %+v", p)
	}
}
