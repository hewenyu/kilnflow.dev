package mergequeue

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// TestMergeWhenVerified：PR 入队 → 等 Kiln 处理 PR 事件 → 等验证 → 验证通过且不落后时合并。
func TestMergeWhenVerified(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.openPR(7, "feature", head)

	h.process()
	h.wantStatus(7, "等待 Kiln 按 main 规划")

	h.verified(7, head, store.RunActive, store.RunSucceeded)
	h.process()
	h.wantStatus(7, "等待验证：1/2")

	h.setRuns(7, head, store.RunSucceeded)
	h.process()
	e := h.wantState(7, StateMerged, "")
	p := h.pull(7)
	if !p.Merged || p.MergeMethod != "squash" || e.MergeSHA != p.MergeCommitSHA || h.git("rev-parse", "main") != e.MergeSHA {
		t.Fatalf("PR = %+v，记录 = %+v", p, e)
	}
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action IN ('mergequeue.enqueue','mergequeue.merged')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("审计日志 %d 条（%v），想要入队和合并各一条", n, err)
	}
	// 与合并结果同一事务记下要自动打 tag 的 commit（PLAN #29.4）：发送者是入队的人，不是合并的 App
	h.wantAutoTag(7, e.MergeSHA, testAccount, mqevents.AutoTagFromQueue, Label)
	// 再处理一次：队列为空，什么也不做
	mark := len(h.fake.Requests())
	h.process()
	if reqs := h.fake.Requests()[mark:]; len(reqs) != 0 {
		t.Fatalf("队列为空时不应请求 GitHub：%v", reqs)
	}
}

// TestMergeResponseLostKeepsLabels（PLAN #29.4）：合并已经生效但响应丢失，之后有人整理了已合并 PR 的
// label；下一次处理看到已合并时，自动打 tag 用请求合并那一刻的 label（release:minor 仍在），版本号不变。
func TestMergeResponseLostKeepsLabels(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Labels = []string{Label, "release:minor"} })
	h.verified(7, head, store.RunSucceeded)
	h.fake.SetFault("PUT /repos/"+h.repo.Owner+"/"+h.repo.Name+"/pulls/7/merge", fakegithub.Fault{Lost: true})
	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("合并的响应丢失时应返回错误")
	}
	if !h.pull(7).Merged {
		t.Fatal("注入的故障应让合并照常生效")
	}
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Labels = []string{Label} }) // 合并后被人整理掉
	h.process()
	e := h.wantState(7, StateMerged, "")
	h.wantAutoTag(7, e.MergeSHA, testAccount, mqevents.AutoTagFromQueue, Label, "release:minor")
}

// TestMergedByBotWithoutSuffixRecoveredByQueue（PLAN #29.4）：合并请求的结果未知（响应丢失、记录结果之前
// Server 重启），下一次处理看到 PR 已合并，平台记录的合并者是没有 [bot] 后缀的机器人（类型 Bot）：仍然按队列自己合并
// 处理，按请求合并时冻结的 label 记自动打 tag。只看 login 后缀会把它当成期间用户自己合并，队列和 webhook 两边都不写。
func TestMergedByBotWithoutSuffixRecoveredByQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	// 队列请求合并：冻结那一刻的 label（release:skip）；之后 PR 上的 label 被整理过
	h.exec(`UPDATE merge_queue SET action=$2, merge_labels=$3 WHERE repo_id=$1 AND pr_number=7 AND state='queued'`,
		repoID, actionMerging, []string{"release:skip"})
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) {
		p.MergedBy, p.MergedByBot = "legacy-bot", true
		p.Labels = []string{Label}
	})
	sha, err := h.fake.MergePull(h.repo, 7, "squash")
	if err != nil {
		t.Fatal(err)
	}
	h.process()
	e := h.entry(7)
	if e.State != StateMerged || e.Reason != "" {
		t.Errorf("PR #7：state=%s reason=%q，想要按队列自己合并记为 merged、没有出队原因", e.State, e.Reason)
	}
	h.wantAutoTag(7, sha, testAccount, mqevents.AutoTagFromQueue, "release:skip")
}

// TestRateLimitedMergeThenManual（PLAN #29.4）：队列的合并被限流（平台明确没有执行），之后用户加上
// release:skip 自己合并：不能当成队列合并的、按请求合并时的 label 记自动打 tag；由 webhook 按合并那一刻的 label 记录。
func TestRateLimitedMergeThenManual(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)
	h.failMerges.Store(1)
	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("合并被限流时应返回错误（稍后重试）")
	}
	if e := h.entry(7); e.Action != "none" || e.MergeLabels != nil {
		t.Fatalf("平台明确没有执行时应清掉合并意图：action=%q labels=%v", e.Action, e.MergeLabels)
	}
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) {
		p.Labels = append(p.Labels, "release:skip")
		p.MergedBy = "bob"
	})
	if _, err := h.fake.MergePull(h.repo, 7, "squash"); err != nil {
		t.Fatal(err)
	}
	h.process()
	h.wantState(7, StateMerged, "队列之外")
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM auto_tags WHERE repo_id=$1 AND pr_number=7`, repoID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("用户自己合并的不应由队列记自动打 tag：%d（%v）", n, err)
	}

	// 合并的结果不明（502，合并意图保留），之后平台记录的合并者是人：同样按在队列之外合并处理
	head2 := h.branch("second")
	h.openPR(8, "second", head2)
	h.verified(8, head2, store.RunSucceeded)
	h.fake.SetFault("PUT /repos/"+h.repo.Owner+"/"+h.repo.Name+"/pulls/8/merge", fakegithub.Fault{Status: http.StatusBadGateway})
	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("合并的结果不明时应返回错误（稍后重试）")
	}
	if e := h.entry(8); e.Action != actionMerging {
		t.Fatalf("结果不明时应保留合并意图：action=%q", e.Action)
	}
	h.fake.UpdatePull(h.repo, 8, func(p *fakegithub.Pull) { p.MergedBy = "bob" })
	if _, err := h.fake.MergePull(h.repo, 8, "squash"); err != nil {
		t.Fatal(err)
	}
	h.process()
	h.wantState(8, StateMerged, "队列之外")
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM auto_tags WHERE repo_id=$1 AND pr_number=8`, repoID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("用户自己合并的不应由队列记自动打 tag：%d（%v）", n, err)
	}
}

// TestPushBeforeMerge：读完快照（旧 head 验证通过）后、请求合并之前用户推送了新 commit：合并请求带着验证过的 head，
// 平台拒绝合并新 head，队列按"推送了新的 commit"出队，没有验证过的 commit 不会被合入。
func TestPushBeforeMerge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)
	var pushed string
	h.beforeMerge = func() {
		h.git("checkout", "-q", "feature")
		pushed = h.commit(map[string]string{"unverified.txt": "x\n"}, "没有验证过的 commit")
		h.git("checkout", "-q", "main")
		h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.HeadSHA = pushed })
	}
	mainBefore := h.git("rev-parse", "main")

	h.process()
	if pushed == "" {
		t.Fatal("应请求合并")
	}
	h.wantState(7, StateRemoved, "推送了新的 commit")
	if p := h.pull(7); p.Merged || h.git("rev-parse", "main") != mainBefore {
		t.Fatalf("没有验证过的 commit 不应被合并：%+v", p)
	}
}

// TestUpdateThenMerge：落后于默认分支时更新 PR 分支，接受队列产生的新 head，新 head 验证通过后合并。
// 用户自己推送的 commit 不会被当成队列的更新。
func TestUpdateThenMerge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.commit(map[string]string{"main.txt": "moved\n"}, "main 前进")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)

	h.process()
	p := h.pull(7)
	e := h.entry(7)
	if p.Updates != 1 || p.HeadSHA == head || e.Action != actionUpdating || e.ActionHead != head {
		t.Fatalf("应更新 PR 分支：PR = %+v，记录 = %+v", p, e)
	}
	newHead := p.HeadSHA

	// synchronize 之后再处理：接受新 head，等 Kiln 规划它
	h.process()
	e = h.entry(7)
	if e.HeadSHA != newHead || e.Action != actionNone || e.ActionHead != head {
		t.Fatalf("应接受队列产生的新 head：%+v", e)
	}
	h.wantStatus(7, "等待 Kiln 按 main 规划")

	h.verified(7, newHead, store.RunSucceeded)
	h.process()
	h.wantState(7, StateMerged, "")
	if p := h.pull(7); !p.Merged || p.Updates != 1 {
		t.Fatalf("PR = %+v", p)
	}
}

// TestNotPlannedForDefaultBranch：head 没有按默认分支规划过时一直等待，不把"没有 run"当成验证通过：
// 只记录了基线（接入前打开的 PR）、按别的目标分支规划过（改了目标分支，还没有重新规划）。
func TestNotPlannedForDefaultBranch(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"", "release"} {
		t.Run("base="+base, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			head := h.branch("feature")
			h.openPR(7, "feature", head)
			h.planned(7, head, base)
			// 按旧目标分支规划的 run 失败了；针对 main 的 run 还没有
			h.exec(`INSERT INTO runs (repo_id, workflow, workflow_name, event, ref, sha, source, dedupe_key, pr_number, state, github_ctx)
				VALUES ($1,'ci.yml','CI','pull_request',$2,$3,'webhook',gen_random_uuid()::text,7,'failed','{"base_ref":"release"}')`,
				repoID, workflow.PullRef(7), head)

			h.process()
			h.process()
			h.wantStatus(7, "等待 Kiln 按 main 规划")
			if p := h.pull(7); p.Merged || len(p.Comments) != 0 {
				t.Fatalf("没有按 main 规划过时不应合并或出队：%+v", p)
			}

			// 按 main 重新规划、验证通过后才合并
			h.verified(7, head, store.RunSucceeded)
			h.process()
			h.wantState(7, StateMerged, "")
		})
	}
}

// TestRemovalResumesAfterCommentFailure：自动出队时去掉 label 后评论被限流（没有发出），重试按记下的原因继续评论并出队，
// 不会当成手动去掉了 label。
func TestRemovalResumesAfterCommentFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunFailed)
	h.failComments.Store(1)

	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("评论失败应返回错误（稍后重试）")
	}
	e := h.entry(7)
	if p := h.pull(7); e.State != StateQueued || e.Action != actionRemoving || !strings.Contains(e.Reason, "验证没有通过") || slices.Contains(p.Labels, Label) {
		t.Fatalf("应记下出队原因并已去掉 label：记录 = %+v，PR = %+v", e, p)
	}

	h.process()
	h.wantState(7, StateRemoved, "验证没有通过")
	p := h.pull(7)
	if len(p.Comments) != 1 || !strings.Contains(p.Comments[0], "验证没有通过") {
		t.Fatalf("重试应补上评论：%q", p.Comments)
	}
	var n int
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM audit_log WHERE action='mergequeue.removed' AND detail->>'reason' LIKE '%验证没有通过%'`).
		Scan(&n); err != nil || n != 1 {
		t.Fatalf("审计日志 %d 条（%v），想要一条带真实原因的出队记录", n, err)
	}
}

// TestRemovals：自动出队（评论原因、去掉 label）和手动出队（不评论）。
func TestRemovals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// change 在入队并处理一次之后修改 PR 或验证结果
		change    func(h *harness, head string)
		reason    string
		comment   bool
		keepLabel bool
	}{
		{
			name:   "验证失败",
			change: func(h *harness, head string) { h.setRuns(7, head, store.RunFailed) },
			reason: "验证没有通过", comment: true,
		},
		{
			name: "推送了新 commit",
			change: func(h *harness, head string) {
				h.git("checkout", "-q", "feature")
				sha := h.commit(map[string]string{"more.txt": "x\n"}, "more")
				h.git("checkout", "-q", "main")
				h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.HeadSHA = sha })
			},
			reason: "推送了新的 commit", comment: true,
		},
		{
			name:   "转为 draft",
			change: func(h *harness, _ string) { h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Draft = true }) },
			reason: "draft", comment: true,
		},
		{
			name: "改了目标分支",
			change: func(h *harness, _ string) {
				h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.BaseRef = "release" })
			},
			reason: "目标分支是 release", comment: true,
		},
		{
			name:   "去掉了 label",
			change: func(h *harness, _ string) { h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.Labels = nil }) },
			reason: "去掉了", keepLabel: false,
		},
		{
			name: "关闭",
			change: func(h *harness, _ string) {
				h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.State = "closed" })
			},
			reason: "PR 已关闭",
		},
		{
			name: "合并被拒绝",
			change: func(h *harness, head string) {
				h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) {
					p.MergeErr = &fakegithub.APIErr{Status: http.StatusMethodNotAllowed, Message: "Required status check is expected"}
				})
				h.setRuns(7, head, store.RunSucceeded)
			},
			reason: "Required status check is expected", comment: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			head := h.branch("feature")
			h.openPR(7, "feature", head)
			h.verified(7, head, store.RunActive)
			h.process()
			h.wantStatus(7, "等待验证")

			tt.change(h, head)
			h.process()
			h.wantState(7, StateRemoved, tt.reason)
			p := h.pull(7)
			if got := len(p.Comments) > 0; got != tt.comment {
				t.Fatalf("评论 = %q，想要评论：%v", p.Comments, tt.comment)
			}
			if tt.comment && !strings.Contains(p.Comments[0], tt.reason) {
				t.Fatalf("评论 %q 应包含原因 %q", p.Comments[0], tt.reason)
			}
			if p.Merged {
				t.Fatal("出队的 PR 不应被合并")
			}
			for _, l := range p.Labels {
				if l == Label {
					t.Fatalf("出队后应去掉 %s：%v", Label, p.Labels)
				}
			}
		})
	}
}

// TestUpdateConflict：PR 与目标分支冲突时出队并请提交者解决。
func TestUpdateConflict(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.git("checkout", "-q", "-b", "feature", "main")
	head := h.commit(map[string]string{"README.md": "feature\n"}, "feature")
	h.git("checkout", "-q", "main")
	h.commit(map[string]string{"README.md": "main\n"}, "main 改了同一行")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)

	h.process()
	e := h.wantState(7, StateRemoved, "请提交者")
	if p := h.pull(7); len(p.Comments) != 1 || p.Updates != 0 || !strings.Contains(p.Comments[0], "冲突") ||
		!strings.Contains(p.Comments[0], "重新加上 `"+Label+"`") {
		t.Fatalf("PR = %+v", p)
	}
	if e.Removal != RemovalConflictAuthor {
		t.Fatalf("冲突出队记录：removal=%q", e.Removal)
	}
}

// TestUpdateTimeout：请求更新后新 head 一直没到时重新请求，maxUpdateTries 次后出队。
func TestUpdateTimeout(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.commit(map[string]string{"main.txt": "moved\n"}, "main 前进")
	h.openPR(7, "feature", head)
	// 平台接受了请求（202）但没有完成更新
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) {
		p.UpdateErr = &fakegithub.APIErr{Status: http.StatusAccepted, Message: "Updating"}
	})
	h.verified(7, head, store.RunSucceeded)

	h.process()
	if e := h.entry(7); e.Action != actionUpdating || e.ActionTries != 1 {
		t.Fatalf("记录 = %+v", e)
	}
	h.process()
	h.wantStatus(7, "正在更新")
	for i := 2; i <= maxUpdateTries; i++ {
		h.now = h.now.Add(updateTimeout + time.Second)
		h.process()
		if e := h.entry(7); e.ActionTries != i {
			t.Fatalf("第 %d 次请求：%+v", i, e)
		}
	}
	h.now = h.now.Add(updateTimeout + time.Second)
	h.process()
	h.wantState(7, StateRemoved, "都没有完成")
}

// TestTransientUpdateError：更新请求暂时失败时保留更新意图、不计次数，返回错误（稍后重试），不出队；恢复后立即重新请求。
func TestTransientUpdateError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.commit(map[string]string{"main.txt": "moved\n"}, "main 前进")
	h.openPR(7, "feature", head)
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) {
		p.UpdateErr = &fakegithub.APIErr{Status: http.StatusBadGateway, Message: "boom"}
	})
	h.verified(7, head, store.RunSucceeded)

	for range maxUpdateTries + 1 {
		if err := h.svc.Process(h.ctx, repoID); err == nil {
			t.Fatal("暂时失败应返回错误")
		}
	}
	e := h.entry(7)
	if e.State != StateQueued || e.Action != actionUpdating || e.ActionHead != head || e.ActionAt != nil || e.ActionTries != 0 {
		t.Fatalf("记录 = %+v", e)
	}
	h.wantStatus(7, "暂时失败")
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) { p.UpdateErr = nil })
	h.process()
	if p := h.pull(7); p.Updates != 1 {
		t.Fatalf("恢复后应更新分支：%+v", p)
	}
	if e := h.entry(7); e.Action != actionUpdating || e.ActionTries != 1 || e.ActionAt == nil {
		t.Fatalf("记录 = %+v", e)
	}
}

// TestUpdateResponseLost：平台完成了更新但响应丢失（暂时错误）时，下一次处理按队列更新接受新 head，不当成用户推送出队。
func TestUpdateResponseLost(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.commit(map[string]string{"main.txt": "moved\n"}, "main 前进")
	h.openPR(7, "feature", head)
	h.verified(7, head, store.RunSucceeded)
	h.loseUpdateResponses.Store(1)

	if err := h.svc.Process(h.ctx, repoID); err == nil {
		t.Fatal("响应丢失应返回错误")
	}
	p := h.pull(7)
	if p.Updates != 1 || p.HeadSHA == head {
		t.Fatalf("平台应已完成更新：%+v", p)
	}
	h.process()
	e := h.entry(7)
	if e.State != StateQueued || e.HeadSHA != p.HeadSHA || e.ActionHead != head || e.Action != actionNone {
		t.Fatalf("应接受队列更新产生的新 head：%+v", e)
	}
	if p := h.pull(7); p.Updates != 1 || len(p.Comments) != 0 {
		t.Fatalf("不应重复更新或评论：%+v", p)
	}
	h.wantStatus(7, "等待 Kiln")
}

// TestUpdateForbidden：更新 PR 分支没有权限（非限流的 403）时出队，不重复请求。
func TestUpdateForbidden(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := h.branch("feature")
	h.commit(map[string]string{"main.txt": "moved\n"}, "main 前进")
	h.openPR(7, "feature", head)
	h.fake.UpdatePull(h.repo, 7, func(p *fakegithub.Pull) {
		p.UpdateErr = &fakegithub.APIErr{Status: http.StatusForbidden, Message: "Resource not accessible by integration"}
	})
	h.verified(7, head, store.RunSucceeded)

	h.process()
	e := h.wantState(7, StateRemoved, "Resource not accessible by integration")
	if p := h.pull(7); len(p.Comments) != 1 || slices.Contains(p.Labels, Label) {
		t.Fatalf("PR = %+v", p)
	}
	if e.Removal != "" {
		t.Fatalf("没有权限时：removal=%q", e.Removal)
	}
}
