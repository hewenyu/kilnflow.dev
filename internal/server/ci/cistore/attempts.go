package cistore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// AttemptExecutorSQL 是 attempt 的执行者名称的 SQL 表达式（attempts a LEFT JOIN runners r ON r.id=a.runner_id）：
// 取 Runner 的名称，Runner 删除后回退到 attempts.runner_name。
const AttemptExecutorSQL = `coalesce(r.name, a.runner_name, '')`

// Attempt 是 attempts 表中的一次执行尝试记录。
type Attempt struct {
	ID              int64
	JobID           int64
	Epoch           int64
	RunnerID        *int64
	Runner          string
	Outcome         store.Outcome
	ErrorClass      string
	ExitCode        *int
	Message         string
	StartedAt       time.Time
	FinishedAt      *time.Time
	PrepareMS       *int64
	StepMS          *int64
	UploadMS        *int64
	PeakMemoryBytes *int64
	OOMKilled       bool
	CacheHits       map[string]bool
}

const attemptSelectCols = `a.id, a.job_id, a.epoch, a.runner_id, ` + AttemptExecutorSQL + `,
	coalesce(a.outcome,''), coalesce(a.error_class,''), a.exit_code, coalesce(a.message,''),
	a.started_at, a.finished_at, a.prepare_ms, a.step_ms, a.upload_ms, a.peak_memory_bytes, a.oom_killed, a.cache_hits`

func scanAttempt(row pgx.Row) (*Attempt, error) {
	var (
		a         Attempt
		cacheHits []byte
	)
	if err := row.Scan(
		&a.ID, &a.JobID, &a.Epoch, &a.RunnerID, &a.Runner,
		&a.Outcome, &a.ErrorClass, &a.ExitCode, &a.Message,
		&a.StartedAt, &a.FinishedAt, &a.PrepareMS, &a.StepMS, &a.UploadMS, &a.PeakMemoryBytes, &a.OOMKilled, &cacheHits,
	); err != nil {
		return nil, err
	}
	if len(cacheHits) > 0 {
		if err := json.Unmarshal(cacheHits, &a.CacheHits); err != nil {
			return nil, fmt.Errorf("attempt %d 的 cache_hits 无法解析：%w", a.ID, err)
		}
	}
	return &a, nil
}

// GetAttempt 按 ID 读取一次 attempt 及其执行画像。不存在时返回的错误包装了 pgx.ErrNoRows。
func GetAttempt(ctx context.Context, q store.Querier, id int64) (*Attempt, error) {
	a, err := scanAttempt(q.QueryRow(ctx, `SELECT `+attemptSelectCols+`
		FROM attempts a LEFT JOIN runners r ON r.id=a.runner_id WHERE a.id=$1`, id))
	if err != nil {
		return nil, fmt.Errorf("读取 attempt %d：%w", id, err)
	}
	return a, nil
}

// AttemptsByJob 返回 job 的全部 attempt，按开始时间与 ID 升序排列。
func AttemptsByJob(ctx context.Context, q store.Querier, jobID int64) ([]*Attempt, error) {
	rows, err := q.Query(ctx, `SELECT `+attemptSelectCols+`
		FROM attempts a LEFT JOIN runners r ON r.id=a.runner_id WHERE a.job_id=$1 ORDER BY a.started_at, a.id`, jobID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Attempt, error) { return scanAttempt(row) })
}
