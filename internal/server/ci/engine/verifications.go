package engine

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// PRVerifications 返回 PR pr 的 head 针对 baseRef 的 CI 验证（pull_request run，PLAN #30.3 的 Verifications）；withJobs 时
// 带上各 run 当前这次运行的 job。run 和 job 在同一条语句中读取。实现 store.VerificationSource。
func PRVerifications(ctx context.Context, q store.Querier, repoID int64, pr int, head, baseRef string, withJobs bool) ([]store.Verification, error) {
	rows, err := q.Query(ctx, `SELECT r.id, r.workflow_name, r.workflow, r.state,
			COALESCE(array_agg(j.job_name ORDER BY j.id) FILTER (WHERE j.id IS NOT NULL), '{}'),
			COALESCE(array_agg(j.state::text ORDER BY j.id) FILTER (WHERE j.id IS NOT NULL), '{}')
		FROM runs r LEFT JOIN jobs j ON $6 AND j.run_id=r.id AND j.rerun=r.current_rerun
		WHERE r.repo_id=$1 AND r.event=$2 AND r.pr_number=$3 AND r.sha=$4 AND r.github_ctx->>'base_ref'=$5
		GROUP BY r.id ORDER BY r.id`,
		repoID, workflow.EventPullRequest, pr, head, baseRef, withJobs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Verification, error) {
		var v store.Verification
		var names, states []string
		var file string
		if err := row.Scan(&v.ID, &v.Name, &file, &v.State, &names, &states); err != nil {
			return v, err
		}
		v.Source = workflow.BaseName(file)
		for i, n := range names {
			v.Jobs = append(v.Jobs, store.VerificationJob{Name: n, State: states[i]})
		}
		return v, nil
	})
}
