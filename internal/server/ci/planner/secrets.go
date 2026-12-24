package planner

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// RepairOpenSecrets 重新收集尚未结束的旧 Spec 的必需 secret。旧名单和变量文本撞名时，最终字符串分不出引用。
func (p *Planner) RepairOpenSecrets(ctx context.Context) error {
	if p.gh == nil {
		return nil
	}
	rows, err := p.db.Query(ctx, `SELECT id, spec FROM jobs WHERE state IN ('waiting', 'pending', 'running')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var spec workflow.Spec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return fmt.Errorf("job %d spec：%w", id, err)
		}
		if workflow.SecretsNeedRepair(spec) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cache := map[int64]*plannedRun{}
	for _, id := range ids {
		if err := p.repairJobSecrets(ctx, id, cache); err != nil {
			return err
		}
	}
	return nil
}

// RepairJobSecrets 按这个 job 的 workflow 重新收集必需 secret。已经标记为生效引用的 Spec 不动。
func (p *Planner) RepairJobSecrets(ctx context.Context, jobID int64) error {
	return p.repairJobSecrets(ctx, jobID, map[int64]*plannedRun{})
}

func (p *Planner) repairJobSecrets(ctx context.Context, jobID int64, cache map[int64]*plannedRun) error {
	if p.gh == nil {
		return errNoGitHubApp
	}
	job, err := cistore.GetJob(ctx, p.db, jobID, false)
	if err != nil {
		return err
	}
	if !workflow.SecretsNeedRepair(job.Spec) {
		return nil
	}
	pr, ok := cache[job.RunID]
	if !ok {
		run, err := cistore.GetRun(ctx, p.db, job.RunID, false)
		if err != nil {
			return err
		}
		pr, err = p.replan(ctx, run)
		if err != nil {
			return err
		}
		cache[job.RunID] = pr
	}
	if pr.ConfigError != "" {
		return fmt.Errorf("重新规划 run %d：%s", job.RunID, pr.ConfigError)
	}
	var fresh []string
	found := false
	for _, planned := range pr.Jobs {
		if planned.Key == job.JobKey && planned.Spec != nil {
			fresh = planned.Spec.Secrets
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("重新规划后没有 job %s", job.JobKey)
	}
	kept := workflow.ReferencedSecrets(workflow.Spec{
		Secrets: fresh, Env: job.Spec.Env, Steps: job.Spec.Steps, Signing: job.Spec.Signing, Release: job.Spec.Release,
	})
	job.Spec.Secrets = kept
	job.Spec.SecretRefs = workflow.SecretRefsEffective
	_, err = p.db.Exec(ctx, `UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	return err
}
