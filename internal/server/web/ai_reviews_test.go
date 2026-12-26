package web

import (
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

func TestAIReviewRepoFilter(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	reviews := ai.New(ai.Config{}, ai.Deps{DB: e.db})
	e.d.admin = admin.New(admin.Config{}, admin.Deps{DB: e.db, AI: reviews})
	for _, c := range []*client{e.bob, e.alice} {
		w := e.get(c, aiReviewsPath+"?repo=tester%2Fdemo")
		if w.Code != http.StatusOK {
			t.Fatalf("%s 打开审计列表：%d", c.login, w.Code)
		}
		p := pageData[aiReviewsPage](t, w.Body.String())
		if p.Repo != "tester/demo" || !slices.Contains(p.Repos, p.Repo) {
			t.Errorf("%s 的仓库筛选器没有当前仓库：%+v", c.login, p)
		}
	}
}

type reviewPageDriver struct{ ai.Driver }

func (reviewPageDriver) Name() string { return "codex-cloud" }

func TestAIReviewRerunAvailability(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	reviews := ai.New(ai.Config{}, ai.Deps{DB: e.db})
	reviews.RegisterDriver(reviewPageDriver{})
	e.d.admin = admin.New(admin.Config{}, admin.Deps{DB: e.db, AI: reviews})
	add := func(instructions, configError string) int64 {
		t.Helper()
		var id int64
		err := e.db.QueryRow(e.ctx, `INSERT INTO ai_review_runs
			(repo_id, repo_name, pr_number, group_key, head_sha, instructions, config_error, state)
			VALUES ($1, 'tester/demo', 17, $2, 'abc', $3, $4, 'failed') RETURNING id`,
			testRepoID, reviews.GroupKeyForPR(17), instructions, configError).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	check := func(c *client, id int64, want bool) {
		t.Helper()
		w := e.get(c, aiReviewsPath+"/"+strconv.FormatInt(id, 10))
		wantStatus(t, "审计详情", w, http.StatusOK)
		page := pageData[aiReviewDetailPage](t, w.Body.String())
		if page.CanRerun != want {
			t.Errorf("%s 对审计 %d 的重跑入口为 %v，期望 %v", c.login, id, page.CanRerun, want)
		}
	}
	first := add("规则", "")
	check(e.alice, first, true)
	check(e.bob, first, false)
	check(e.alice, add("规则", "配置错误"), false)
	check(e.alice, first, false)
	check(e.alice, add("", ""), false)
}

func TestAIReviewDeliveryState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  ai.Run
		want string
	}{
		{"未生成报告", ai.Run{PRNumber: 1, AttemptCount: 1, ReviewState: ai.ReviewPending}, ""},
		{"手动审计", ai.Run{AttemptCount: 1, Verdict: "no_issues", ReviewState: ai.ReviewPending}, ""},
		{"合并队列沿用结果", ai.Run{PRNumber: 1, Verdict: "no_issues", ReviewState: ai.ReviewPending}, ""},
		{"正在等待投递", ai.Run{PRNumber: 1, AttemptCount: 1, Verdict: "no_issues", ReviewState: ai.ReviewPending}, ai.ReviewPending},
		{"沿用已发布结果", ai.Run{PRNumber: 1, Verdict: "no_issues", ReviewState: ai.ReviewPublished}, ai.ReviewPublished},
	} {
		if got := toAIReviewView(&tc.run).ReviewState; got != tc.want {
			t.Errorf("%s 的 Review 状态为 %q，期望 %q", tc.name, got, tc.want)
		}
	}
}
