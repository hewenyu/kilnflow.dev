package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type ListFilter struct {
	RepoID   int64
	State    string
	BeforeID int64
	Limit    int
	// OmitDetails 让定时刷新的列表跳过规则正文、仓库白名单、报告和摘要。
	OmitDetails bool
}

func (s *Service) readRepoFile(ctx context.Context, repo *store.Repo, sha, filePath string) ([]byte, bool, error) {
	if s.gh == nil || s.git == nil {
		return nil, false, errors.New("未配置 GitHub App 或 gitread")
	}
	inst := s.gh.Inst(repo.InstallationID)
	tree, err := s.git.Tree(ctx, inst, repo, sha)
	if err != nil {
		return nil, false, err
	}
	blobSHA := gitread.FindBlob(tree, filePath)
	if blobSHA == "" {
		return nil, false, nil
	}
	data, err := s.git.Blob(ctx, inst, repo, blobSHA)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *Service) GetRun(ctx context.Context, id int64) (*Run, error) {
	return scanRun(s.db.QueryRow(ctx, `SELECT `+runSelectCols+` FROM ai_review_runs WHERE id=$1`, id))
}

const latestPRRun = ` FROM ai_review_runs WHERE repo_id=$1 AND pr_number=$2 AND pr_number>0 ORDER BY id DESC LIMIT 1`

const attemptSelectCols = `id, run_id, number, epoch, idempotency_key, environment_id,
	session_id, session_url, task_brief, phase, bind_deadline, bound_at, execution_deadline,
	outcome_reason, verdict, report, raw_output, started_at, finished_at`

func scanAttempt(row pgx.Row) (*Attempt, error) {
	var a Attempt
	if err := row.Scan(&a.ID, &a.RunID, &a.Number, &a.Epoch, &a.IdempotencyKey, &a.EnvironmentID,
		&a.SessionID, &a.SessionURL, &a.TaskBrief, &a.Phase, &a.BindDeadline, &a.BoundAt, &a.ExecutionDeadline,
		&a.OutcomeReason, &a.Verdict, &a.ReportJSON, &a.RawOutput, &a.StartedAt, &a.FinishedAt); err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Service) ListAttempts(ctx context.Context, runID int64) ([]*Attempt, error) {
	rows, err := s.db.Query(ctx, `SELECT `+attemptSelectCols+` FROM ai_review_attempts WHERE run_id=$1 ORDER BY id DESC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Service) ListRuns(ctx context.Context, f ListFilter) ([]*Run, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		clauses []string
		args    []any
	)
	if f.RepoID > 0 {
		args = append(args, f.RepoID)
		clauses = append(clauses, fmt.Sprintf("repo_id=$%d", len(args)))
	}
	if f.BeforeID > 0 {
		args = append(args, f.BeforeID)
		clauses = append(clauses, fmt.Sprintf("id<$%d", len(args)))
	}
	switch f.State {
	case "", "all":
	case "active":
		clauses = append(clauses, "state IN ('debouncing','waiting_ci','ready','running')")
	default:
		args = append(args, f.State)
		clauses = append(clauses, fmt.Sprintf("state=$%d", len(args)))
	}
	args = append(args, limit)
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}
	cols := runSelectCols
	if f.OmitDetails {
		cols = runMetadataCols + `, ''::text, '{}'::text[], NULL::jsonb, ''::text`
	}
	rows, err := s.db.Query(ctx, fmt.Sprintf(`SELECT %s FROM ai_review_runs %s ORDER BY id DESC LIMIT $%d`, cols, where, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) TerminalRunsOnSHA(ctx context.Context, repoID int64, sha string) ([]int64, error) {
	return store.QueryIDs(ctx, s.db, `SELECT id FROM ai_review_runs
		WHERE repo_id=$1 AND head_sha=$2 AND state IN ('succeeded','failed','cancelled')
		ORDER BY id`, repoID, sha)
}

func (s *Service) GroupKeyForPR(pr int) string {
	return fmt.Sprintf("review:pr:%d", pr)
}

func (s *Service) CheckRunName() string { return CheckName }

func (s *Service) RegisterOutbox(handle func(kind string, h func(context.Context, []byte) error)) {
	handle(KindCheckRun, s.HandleCheckRunOutbox)
	handle(KindPRReview, s.HandlePRReviewOutbox)
}
