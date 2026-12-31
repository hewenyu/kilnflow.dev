package autoscale

import (
	"context"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const queryTemplateBootMediansSQL = `SELECT t.template_id,
		percentile_cont(0.5) WITHIN GROUP (ORDER BY recent.boot_sec)
	FROM unnest($1::bigint[]) AS t(template_id)
	CROSS JOIN LATERAL (
		SELECT greatest(extract(epoch FROM (ci.booted_at - ci.created_at)), 0) AS boot_sec
		FROM cloud_instances ci
		WHERE ci.template_id = t.template_id AND ci.booted_at IS NOT NULL
		ORDER BY ci.booted_at DESC, ci.id DESC
		LIMIT $2
	) recent
	GROUP BY t.template_id`

func queryTemplateBootMedians(ctx context.Context, q store.Querier, tplIDs []int64) (map[int64]time.Duration, error) {
	medians := make(map[int64]time.Duration, len(tplIDs))
	if len(tplIDs) == 0 {
		return medians, nil
	}
	uniqueIDs := make([]int64, 0, len(tplIDs))
	seen := make(map[int64]struct{}, len(tplIDs))
	for _, id := range tplIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	rows, err := q.Query(ctx, queryTemplateBootMediansSQL, uniqueIDs, historySampleLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			tplID int64
			sec   float64
		)
		if err := rows.Scan(&tplID, &sec); err != nil {
			return nil, err
		}
		if sec > 0 {
			medians[tplID] = time.Duration(sec * float64(time.Second))
		}
	}
	return medians, rows.Err()
}
