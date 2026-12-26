package ai

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Service) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	var (
		runs     int64
		attempts int64
		grants   int64
		subs     int64
		clients  int64
	)
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE ai_review_attempts a
			SET task_brief = '', raw_output = ''
			FROM ai_review_runs r
			WHERE a.run_id = r.id AND r.finished_at < $1 AND r.purged_at IS NULL`, cutoff)
		if err != nil {
			return err
		}
		attempts = tag.RowsAffected()

		tag, err = tx.Exec(ctx, `UPDATE ai_review_runs
			SET instructions = '', purged_at = $2, updated_at = $2
			WHERE finished_at < $1 AND purged_at IS NULL`, cutoff, s.now())
		if err != nil {
			return err
		}
		runs = tag.RowsAffected()

		tag, err = tx.Exec(ctx, `DELETE FROM ai_cloud_oauth_grants
			WHERE (revoked_at IS NOT NULL AND revoked_at < $1)
			   OR (coalesce(refresh_expires_at, access_expires_at, code_expires_at) < $1)`, cutoff)
		if err != nil {
			return err
		}
		grants = tag.RowsAffected()

		tag, err = tx.Exec(ctx, `DELETE FROM ai_cloud_subscriptions
			WHERE state <> 'active' AND updated_at < $1`, cutoff)
		if err != nil {
			return err
		}
		subs = tag.RowsAffected()

		tag, err = tx.Exec(ctx, `DELETE FROM ai_cloud_oauth_clients c
			WHERE c.created_at < $1
			  AND NOT EXISTS (SELECT 1 FROM ai_cloud_oauth_grants g WHERE g.client_id = c.client_id)`, cutoff)
		if err != nil {
			return err
		}
		clients = tag.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]int64{
		"ai_review_runs":         runs,
		"ai_review_attempts":     attempts,
		"ai_cloud_oauth_grants":  grants,
		"ai_cloud_subscriptions": subs,
		"ai_cloud_oauth_clients": clients,
	}, nil
}
