package ai

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func (s *Service) PRVerifications(ctx context.Context, q store.Querier, repoID int64, pr int, head, baseRef string, _ bool) ([]store.Verification, error) {
	if pr <= 0 {
		return nil, nil
	}
	var id int64
	var state string
	err := q.QueryRow(ctx,
		`SELECT id, state FROM ai_review_runs WHERE repo_id=$1 AND pr_number=$2 AND head_sha=$3 AND base_ref=$4 AND pr_number > 0 ORDER BY id DESC LIMIT 1`,
		repoID, pr, head, baseRef).Scan(&id, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []store.Verification{{
		ID:      id,
		Name:    DisplayName,
		Source:  SourceAIReview,
		Builtin: true,
		State:   mapVerificationState(state),
	}}, nil
}

func mapVerificationState(state string) string {
	switch state {
	case StateDebouncing, StateWaitingCI, StateReady:
		return string(store.RunQueued)
	case StateRunning:
		return string(store.RunActive)
	case StateSucceeded:
		return string(store.RunSucceeded)
	case StateFailed:
		return string(store.RunFailed)
	case StateCancelled:
		return string(store.RunCancelled)
	case StateSkipped:
		return string(store.RunSkipped)
	default:
		return string(store.RunFailed)
	}
}
