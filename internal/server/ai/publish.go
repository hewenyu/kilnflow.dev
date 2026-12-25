package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type prReviewPayload struct {
	RunID int64 `json:"run_id"`
}

func (s *Service) enqueuePRReview(ctx context.Context, q store.Execer, runID int64) error {
	return s.outbox.Enqueue(ctx, q, fmt.Sprintf("ai-pr-review:%d", runID), KindPRReview, prReviewPayload{RunID: runID})
}

func (s *Service) HandlePRReviewOutbox(ctx context.Context, payload []byte) error {
	if s.gh == nil {
		return nil
	}
	var p prReviewPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("解析 ai.pr_review payload：%w", err)
	}
	run, err := s.GetRun(ctx, p.RunID)
	if errors.Is(err, ErrNotFound) || run.PRNumber <= 0 || len(run.ReportJSON) == 0 || run.ReviewURL != "" {
		return nil
	}
	if err != nil {
		return err
	}
	repo, err := store.GetRepo(ctx, s.db, run.RepoID)
	if err != nil {
		return err
	}
	rep, err := aireport.Parse(run.ReportJSON)
	if err != nil {
		return fmt.Errorf("解析审计报告：%w", err)
	}
	inst := s.gh.Inst(repo.InstallationID)
	marker := reviewMarker(run.ID)
	existing, err := inst.ListPullReviews(ctx, repo.FullName(), run.PRNumber)
	if err == nil {
		for _, rv := range existing {
			if strings.Contains(rv.Body, marker) {
				url := fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo.FullName(), run.PRNumber, rv.ID)
				_, err = s.db.Exec(ctx, `UPDATE ai_review_runs SET review_url=$2, updated_at=$3 WHERE id=$1`, run.ID, url, s.now())
				return err
			}
		}
	}
	body, comments := renderReviewBody(run, rep)
	ghComments := make([]gh.ReviewComment, 0, len(comments))
	for _, c := range comments {
		ghComments = append(ghComments, gh.ReviewComment{
			Path: c.Path,
			Line: c.Line,
			Side: "RIGHT",
			Body: c.Body,
		})
	}
	req := &gh.PullReview{
		Body:     body,
		CommitID: run.HeadSHA,
		Event:    "COMMENT",
		Comments: ghComments,
	}
	created, err := inst.CreatePullReview(ctx, repo.FullName(), run.PRNumber, req)
	if err != nil && len(req.Comments) > 0 {
		req.Comments = nil
		created, err = inst.CreatePullReview(ctx, repo.FullName(), run.PRNumber, req)
	}
	if err != nil {
		return err
	}
	url := fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo.FullName(), run.PRNumber, created.ID)
	_, err = s.db.Exec(ctx, `UPDATE ai_review_runs SET review_url=$2, updated_at=$3 WHERE id=$1`, run.ID, url, s.now())
	return err
}
