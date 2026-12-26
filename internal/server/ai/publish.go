package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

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
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.PRNumber <= 0 || len(run.ReportJSON) == 0 || run.ReviewURL != "" || run.ReviewState == ReviewPublished || run.ReviewState == ReviewUnknown {
		return nil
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
	if err != nil {
		return fmt.Errorf("读取 PR #%d review 列表：%w", run.PRNumber, err)
	}
	for _, rv := range existing {
		if !isBotAccount(rv.User) || !strings.Contains(rv.Body, marker) {
			continue
		}
		url := fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo.FullName(), run.PRNumber, rv.ID)
		_, err = s.db.Exec(ctx, `UPDATE ai_review_runs SET review_state='published', review_url=$2, updated_at=$3 WHERE id=$1`, run.ID, url, s.now())
		return err
	}
	tag, err := s.db.Exec(ctx, `UPDATE ai_review_runs SET review_state='publishing', updated_at=$2 WHERE id=$1 AND review_state='pending'`, run.ID, s.now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if run.ReviewState == ReviewPublishing {
			_, uerr := s.db.Exec(ctx, `UPDATE ai_review_runs SET review_state='unknown', updated_at=$2 WHERE id=$1 AND review_state='publishing'`, run.ID, s.now())
			if uerr != nil {
				return uerr
			}
			s.log.Warn("PR review 停留在 publishing 且未在 GitHub 找到幂等标记，按 C19 标记为 unknown", "run", run.ID, "repo", repo.FullName(), "pr", run.PRNumber)
		}
		return nil
	}

	body, comments := renderReviewBody(run, rep)
	ghComments := s.filterCommentableComments(ctx, inst, repo.FullName(), run.PRNumber, comments)
	req := &gh.PullReview{
		Body:     body,
		CommitID: run.HeadSHA,
		Event:    gh.ReviewEventComment,
		Comments: ghComments,
	}
	created, err := inst.CreatePullReview(ctx, repo.FullName(), run.PRNumber, req)
	if err != nil && gh.IsUnprocessable(err) && len(req.Comments) > 0 {
		req.Comments = nil
		created, err = inst.CreatePullReview(ctx, repo.FullName(), run.PRNumber, req)
	}
	if err != nil && gh.IsUnprocessable(err) && req.CommitID != "" {
		req.CommitID = ""
		created, err = inst.CreatePullReview(ctx, repo.FullName(), run.PRNumber, req)
	}
	if err != nil {
		_, _ = s.db.Exec(ctx, `UPDATE ai_review_runs SET review_state='unknown', updated_at=$2 WHERE id=$1`, run.ID, s.now())
		s.log.Warn("发布 PR review 失败，按 C19 标记为 unknown 不再自动重试", "run", run.ID, "repo", repo.FullName(), "pr", run.PRNumber, "err", err)
		return nil
	}
	url := fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo.FullName(), run.PRNumber, created.ID)
	_, err = s.db.Exec(ctx, `UPDATE ai_review_runs SET review_state='published', review_url=$2, updated_at=$3 WHERE id=$1`, run.ID, url, s.now())
	return err
}

func (s *Service) ReconcileReview(ctx context.Context, runID int64, republish bool) (*Run, error) {
	if s.gh == nil {
		return nil, errors.New("未配置 GitHub App")
	}
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.ReviewState == ReviewPublished {
		return run, nil
	}
	if run.PRNumber <= 0 || len(run.ReportJSON) == 0 || (run.ReviewState != ReviewUnknown && run.ReviewState != ReviewPublishing) {
		return nil, ErrInvalidStat
	}
	repo, err := store.GetRepo(ctx, s.db, run.RepoID)
	if err != nil {
		return nil, err
	}
	inst := s.gh.Inst(repo.InstallationID)
	marker := reviewMarker(run.ID)
	existing, err := inst.ListPullReviews(ctx, repo.FullName(), run.PRNumber)
	if err != nil {
		return nil, fmt.Errorf("读取 PR #%d review 列表：%w", run.PRNumber, err)
	}
	for _, rv := range existing {
		if !isBotAccount(rv.User) || !strings.Contains(rv.Body, marker) {
			continue
		}
		url := fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo.FullName(), run.PRNumber, rv.ID)
		return scanRun(s.db.QueryRow(ctx, `UPDATE ai_review_runs SET review_state='published', review_url=$2, updated_at=$3 WHERE id=$1 RETURNING `+runSelectCols, run.ID, url, s.now()))
	}
	if !republish {
		return run, nil
	}
	var updated *Run
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		r, terr := scanRun(tx.QueryRow(ctx, `UPDATE ai_review_runs SET review_state='pending', updated_at=$2 WHERE id=$1 AND review_state IN ('unknown','publishing') RETURNING `+runSelectCols, run.ID, s.now()))
		if errors.Is(terr, ErrNotFound) {
			return nil
		}
		if terr != nil {
			return terr
		}
		updated = r
		return s.enqueuePRReview(ctx, tx, run.ID)
	})
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return s.GetRun(ctx, runID)
	}
	if s.hub != nil {
		s.hub.KickOutbox()
	}
	return updated, nil
}

func isBotAccount(u *gh.Account) bool {
	return u != nil && (u.Type == "Bot" || strings.HasSuffix(u.Login, "[bot]"))
}

func (s *Service) filterCommentableComments(ctx context.Context, inst *gh.Inst, repo string, pr int, comments []inlineComment) []gh.ReviewComment {
	if len(comments) == 0 {
		return nil
	}
	files, err := inst.ListPullFilePatches(ctx, repo, pr)
	if err != nil {
		s.log.Warn("读取 PR diff patch 失败，降级为不附带行内评论", "repo", repo, "pr", pr, "err", err)
		return nil
	}
	allowed := make(map[string]map[int]bool, len(files))
	for _, f := range files {
		if f.Patch != "" {
			allowed[f.Filename] = gh.CommentableLines(f.Patch)
		}
	}
	out := make([]gh.ReviewComment, 0, len(comments))
	for _, c := range comments {
		if lines := allowed[c.Path]; lines[c.Line] {
			out = append(out, gh.ReviewComment{
				Path: c.Path,
				Line: c.Line,
				Side: "RIGHT",
				Body: c.Body,
			})
		}
	}
	return out
}
