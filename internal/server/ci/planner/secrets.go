package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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
	var errs []error
	for _, id := range ids {
		if err := p.repairJobSecrets(ctx, id, cache); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
	run, err := cistore.GetRun(ctx, p.db, job.RunID, false)
	if err != nil {
		return err
	}
	changed, err := p.varsChangedSince(ctx, run, job)
	if err != nil {
		return err
	}
	if changed {
		return fmt.Errorf("job %d 规划后变量有过变更，不写回 secret 名单", job.ID)
	}
	pr, ok := cache[job.RunID]
	if !ok {
		pr, err = p.replan(ctx, run)
		if err != nil {
			return err
		}
		cache[job.RunID] = pr
	}
	if pr.ConfigError != "" {
		return fmt.Errorf("重新规划 run %d：%s", job.RunID, pr.ConfigError)
	}
	var fresh *workflow.Spec
	for _, planned := range pr.Jobs {
		if planned.Key == job.JobKey && planned.Spec != nil {
			fresh = planned.Spec
			break
		}
	}
	if fresh == nil {
		return fmt.Errorf("重新规划后没有 job %s", job.JobKey)
	}
	if !sameSecretDef(job.Spec, *fresh) {
		return fmt.Errorf("重新规划后 job %s 的定义与已保存的不一致，不写回 secret 名单", job.JobKey)
	}
	kept := workflow.ReferencedSecrets(workflow.Spec{
		Secrets: fresh.Secrets, Env: job.Spec.Env, Steps: job.Spec.Steps, Signing: job.Spec.Signing, Release: job.Spec.Release,
	})
	job.Spec.Secrets = kept
	job.Spec.SecretRefs = workflow.SecretRefsEffective
	_, err = p.db.Exec(ctx, `UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	return err
}

func (p *Planner) varsChangedSince(ctx context.Context, run *cistore.Run, job *cistore.Job) (bool, error) {
	repo, err := store.GetRepo(ctx, p.db, run.RepoID)
	if err != nil {
		return false, err
	}
	rows, err := p.db.Query(ctx, `SELECT change FROM config_versions WHERE owner_id=$1 AND changed_at > $2`, repo.OwnerID, job.CreatedAt)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var change struct {
			Op    string `json:"op"`
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal(raw, &change); err != nil {
			return false, err
		}
		if change.Op != "variable.set" && change.Op != "variable.delete" {
			continue
		}
		if varScopeAffects(repo, job.Spec.Environment, change.Scope) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func varScopeAffects(repo *store.Repo, environment, scope string) bool {
	if strings.EqualFold(scope, repo.Owner) || strings.EqualFold(scope, repo.FullName()) {
		return true
	}
	if environment == "" {
		return false
	}
	return strings.EqualFold(scope, repo.Owner+"/"+environment) || strings.EqualFold(scope, repo.FullName()+"/"+environment)
}

func sameSecretDef(saved, fresh workflow.Spec) bool {
	return sameJSON(saved.Env, fresh.Env) && sameJSON(saved.Steps, fresh.Steps) && sameJSON(saved.Signing, fresh.Signing) && sameJSON(saved.Release, fresh.Release)
}

func sameJSON(a, b any) bool {
	return bytes.Equal(store.MustJSON(a), store.MustJSON(b))
}
