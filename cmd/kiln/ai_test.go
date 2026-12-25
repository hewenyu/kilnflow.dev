package main

import (
	"strings"
	"testing"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func TestAICommands(t *testing.T) {
	cfg, f, _ := loggedIn(t)
	now := time.Unix(1700000000, 0).Unix()

	f.reply("ListAIReviews", &apiv1.ListAIReviewsResponse{
		Runs: []*apiv1.AIReviewRun{
			{
				Id:        11,
				Repo:      "alice/demo",
				PrNumber:  42,
				HeadSha:   "abcdef1234567890",
				Provider:  "codex-cloud",
				State:     "running",
				Verdict:   "",
				CreatedAt: now,
			},
		},
	})
	got := runApp(t, cfg, "", "ai", "reviews", "--repo", "alice/demo", "--state", "running", "-n", "10")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "ListAIReviews", &apiv1.ListAIReviewsRequest{Repo: "alice/demo", State: "running", Limit: 10})
	for _, want := range []string{"11", "alice/demo", "#42@abcdef123456", "codex-cloud", "running"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("输出 %q 中没有 %q", got.stdout, want)
		}
	}

	f.reply("GetAIReview", &apiv1.GetAIReviewResponse{
		Run: &apiv1.AIReviewRun{
			Id:          11,
			Repo:        "alice/demo",
			Provider:    "codex-cloud",
			Model:       "o4-mini",
			State:       "succeeded",
			Verdict:     "pass",
			RulesCommit: "111111222222333344",
			ReviewUrl:   "https://github.com/alice/demo/pull/42#pullrequestreview-1",
		},
		Attempts: []*apiv1.AIReviewAttempt{
			{Number: 1, Epoch: 2, Phase: "submitted", SessionId: "sess-1"},
		},
	})
	got = runApp(t, cfg, "", "ai", "show", "#11")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "GetAIReview", &apiv1.GetAIReviewRequest{Id: 11})
	for _, want := range []string{"ID: 11", "codex-cloud（o4-mini）", "规则提交: 111111222222", "sess-1"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("输出 %q 中没有 %q", got.stdout, want)
		}
	}

	f.reply("TriggerAIReview", &apiv1.TriggerAIReviewResponse{
		Run: &apiv1.AIReviewRun{Id: 12, State: "ready"},
	})
	got = runApp(t, cfg, "", "ai", "review", "alice/demo", "--pr", "42")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "TriggerAIReview", &apiv1.TriggerAIReviewRequest{Repo: "alice/demo", PrNumber: 42})

	f.reply("RerunAIReview", &apiv1.RerunAIReviewResponse{
		Run: &apiv1.AIReviewRun{Id: 13, State: "ready"},
	})
	got = runApp(t, cfg, "", "ai", "rerun", "#12")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "RerunAIReview", &apiv1.RerunAIReviewRequest{Id: 12})

	f.reply("CancelAIReview", &apiv1.CancelAIReviewResponse{
		Run: &apiv1.AIReviewRun{Id: 13, State: "cancelled"},
	})
	got = runApp(t, cfg, "", "ai", "cancel", "#13", "--reason", "手动中止")
	if got.code != exitOK {
		t.Fatalf("退出码 = %d，stderr = %q", got.code, got.stderr)
	}
	wantRequest(t, f, "CancelAIReview", &apiv1.CancelAIReviewRequest{Id: 13, Reason: "手动中止"})
}

func TestAIUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"没有子命令", []string{"ai"}, "kiln ai"},
		{"未知子命令", []string{"ai", "dev"}, "kiln ai"},
		{"show 缺少 ID", []string{"ai", "show"}, "kiln ai"},
		{"show 无效 ID", []string{"ai", "show", "0"}, "需要数字 ID"},
		{"review 缺少仓库", []string{"ai", "review"}, "kiln ai"},
		{"review 缺少目标", []string{"ai", "review", "alice/demo"}, "需要指定 --pr N 或 --ref REF"},
		{"rerun 无效 ID", []string{"ai", "rerun", "abc"}, "需要数字 ID"},
		{"cancel 缺少 ID", []string{"ai", "cancel"}, "kiln ai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, f, _ := loggedIn(t)
			got := runApp(t, cfg, "", tc.args...)
			if got.code != exitUsage || !strings.Contains(got.stderr, tc.wantErr) {
				t.Errorf("退出码 = %d，stderr = %q；期望包含 %q", got.code, got.stderr, tc.wantErr)
			}
			wantNoCalls(t, f)
		})
	}
}
