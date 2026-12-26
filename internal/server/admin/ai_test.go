package admin

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/internal/server/ai"
)

func TestAIReviewRepoLookup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.svc.ai = ai.New(ai.Config{}, ai.Deps{DB: e.db})
	for _, name := range []string{"tester/missing", "invalid"} {
		if _, err := e.svc.ListAIReviews(t.Context(), name, ai.ListFilter{Limit: 1}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("查询不存在的仓库 %q：%v", name, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.svc.ListAIReviews(ctx, testRepo, ai.ListFilter{Limit: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("审计列表丢失查询错误：%v", err)
	}
	if _, err := e.svc.TriggerAIReview(ctx, testRepo, 1, "", "alice"); !errors.Is(err, context.Canceled) {
		t.Errorf("手动触发丢失查询错误：%v", err)
	}
}

func TestAIReviewTriggerRequiresOneTarget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.svc.ai = ai.New(ai.Config{}, ai.Deps{DB: e.db})
	for _, tc := range []struct {
		pr  int
		ref string
	}{
		{0, ""},
		{0, "  "},
		{-1, "main"},
		{1, "main"},
	} {
		_, err := e.svc.TriggerAIReview(t.Context(), testRepo, tc.pr, tc.ref, "alice")
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("PR=%d ref=%q 应在访问 GitHub 前拒绝：%v", tc.pr, tc.ref, err)
		}
	}
}

func TestAIReviewRPCDeliveryState(t *testing.T) {
	t.Parallel()
	r := &ai.Run{AttemptCount: 1, Verdict: "no_issues", ReviewState: ai.ReviewPending}
	if got := toProtoAIReview(r).ReviewState; got != "" {
		t.Errorf("手动审计没有 PR，投递状态为 %q", got)
	}
	r.PRNumber = 42
	if got := toProtoAIReview(r).ReviewState; got != ai.ReviewPending {
		t.Errorf("丢失 PR 投递状态：%q", got)
	}
}
