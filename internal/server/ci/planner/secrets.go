package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// RepairOpenSecrets 重新收集尚未结束的旧 Spec 的必需 secret。旧名单和变量文本撞名时，最终字符串分不出引用。
func (p *Planner) RepairOpenSecrets(ctx context.Context) error {
	if p.gh == nil {
		return nil
	}
	rows, err := p.db.Query(ctx, `SELECT id, spec FROM jobs WHERE state IN ('waiting', 'pending') ORDER BY id`)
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
	ids = p.orderRepairIDs(ids)
	cache := map[int64]*plannedRun{}
	var errs []error
	fullNext := p.hasSlowRepair(ids)
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		p.setSecretRepairCursor(id)
		gaveFull := fullNext
		jctx, cancel := splitRepairBudget(ctx, len(ids)-i, fullNext)
		fullNext = false
		err := p.repairJobSecrets(jctx, id, cache)
		cancel()
		if err != nil {
			errs = append(errs, err)
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(jctx.Err(), context.DeadlineExceeded) {
				if gaveFull {
					p.clearSlowRepair(id)
				} else {
					p.markSlowRepair(id)
				}
			}
			if p.engine != nil {
				if derr := p.engine.DetachFollowersOfUnrepaired(ctx, id); derr != nil {
					errs = append(errs, derr)
				}
			}
			continue
		}
		p.clearSlowRepair(id)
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
	if !workflow.SecretsNeedRepair(job.Spec) || (job.State == store.JobRunning && job.Kind != workflow.JobKindPublish) {
		return nil
	}
	run, err := cistore.GetRun(ctx, p.db, job.RunID, false)
	if err != nil {
		return err
	}
	pr, ok := cache[job.RunID]
	if !ok {
		pr, err = p.replan(ctx, run)
		if err != nil {
			return err
		}
		cache[job.RunID] = pr
	}
	var fresh *workflow.PlannedJob
	for _, planned := range pr.Jobs {
		if planned.Key == job.JobKey && planned.Spec != nil {
			fresh = planned
			break
		}
	}
	if fresh == nil {
		fresh, err = p.expandSavedJob(ctx, run, pr, job)
		if err != nil {
			return err
		}
	}
	if fresh == nil {
		if pr.ConfigError != "" {
			return fmt.Errorf("重新规划 run %d：%s", job.RunID, pr.ConfigError)
		}
		return fmt.Errorf("重新规划后没有 job %s", job.JobKey)
	}
	if pr.ConfigError != "" {
		ok, err := p.repairJobConfigOK(ctx, run, pr, fresh)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("重新规划 run %d：%s", job.RunID, pr.ConfigError)
		}
	}
	used, all := varsUsedByJob(pr, job, run)
	if err := p.refuseChangedVars(ctx, p.db, run, pr, job, used, all); err != nil {
		return err
	}
	if !sameSecretDef(job.Spec, *fresh.Spec) {
		return fmt.Errorf("重新规划后 job %s 的定义与已保存的不一致，不写回 secret 名单", job.JobKey)
	}
	kept := workflow.ReferencedSecrets(workflow.Spec{
		Secrets: fresh.Spec.Secrets, Env: job.Spec.Env, Steps: job.Spec.Steps, Signing: job.Spec.Signing, Release: job.Spec.Release,
	})
	job.Spec.Secrets = kept
	job.Spec.SecretRefs = workflow.SecretRefsEffective
	return p.writeRepairedSecrets(ctx, run, pr, job, used, all)
}

func (p *Planner) repairJobConfigOK(ctx context.Context, run *cistore.Run, pr *plannedRun, fresh *workflow.PlannedJob) (bool, error) {
	if pr.Plan == nil || pr.Plan.Workflow == nil {
		return false, nil
	}
	repo, err := store.GetRepo(ctx, p.db, run.RepoID)
	if err != nil {
		return false, err
	}
	in := &expandInput{Repo: repo, Workflow: pr.Plan.Workflow, GitHub: run.GitHubCtx}
	envs := &envLookup{db: p.db, repoID: repo.ID, cache: map[string]*store.Environment{}}
	var d planDiags
	return p.checkJobEnvironment(ctx, in, envs, fresh, &d)
}

func (p *Planner) writeRepairedSecrets(ctx context.Context, run *cistore.Run, pr *plannedRun, job *cistore.Job, used map[string]struct{}, all bool) error {
	return p.db.Tx(ctx, func(tx pgx.Tx) error {
		if p.engine != nil {
			if err := p.engine.LockActionKeyRefresh(ctx, tx, run.ID); err != nil {
				return err
			}
		} else if err := cistore.LockRuns(ctx, tx, []int64{run.ID}); err != nil {
			return err
		}
		jobs, err := cistore.RerunJobs(ctx, tx, run.ID, run.CurrentRerun, true)
		if err != nil {
			return err
		}
		var locked *cistore.Job
		for _, j := range jobs {
			if j.ID == job.ID {
				locked = j
				break
			}
		}
		if locked == nil {
			return fmt.Errorf("run %d 中没有 job %d", run.ID, job.ID)
		}
		if !workflow.SecretsNeedRepair(locked.Spec) || (locked.State == store.JobRunning && locked.Kind != workflow.JobKindPublish) {
			return nil
		}
		if err := p.refuseChangedVars(ctx, tx, run, pr, locked, used, all); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec)); err != nil {
			return err
		}
		if p.engine == nil {
			return nil
		}
		return p.engine.RefreshOpenActionKeys(ctx, tx, run.ID)
	})
}

func (p *Planner) refuseChangedVars(ctx context.Context, q store.Querier, run *cistore.Run, pr *plannedRun, job *cistore.Job, used map[string]struct{}, all bool) error {
	changed, err := p.varsChangedSince(ctx, q, run, pr, job, used, all)
	if err != nil {
		return err
	}
	if changed {
		return fmt.Errorf("job %d 规划后变量有过变更，不写回 secret 名单", job.ID)
	}
	return nil
}

func (p *Planner) varsChangedSince(ctx context.Context, q store.Querier, run *cistore.Run, pr *plannedRun, job *cistore.Job, used map[string]struct{}, all bool) (bool, error) {
	if !all && len(used) == 0 {
		return false, nil
	}
	repo, err := store.GetRepo(ctx, q, run.RepoID)
	if err != nil {
		return false, err
	}
	since, err := varsReadBound(ctx, q, job)
	if err != nil {
		return false, err
	}
	rows, err := q.Query(ctx, `SELECT change, changed_at FROM config_versions WHERE owner_id=$1 AND changed_at >= $2`, repo.OwnerID, since)
	if err != nil {
		return false, err
	}
	missingReadAt := since.IsZero()
	var changes []configChange
	for rows.Next() {
		var raw []byte
		var changedAt time.Time
		if err := rows.Scan(&raw, &changedAt); err != nil {
			rows.Close()
			return false, err
		}
		var change configChange
		if err := json.Unmarshal(raw, &change); err != nil {
			rows.Close()
			return false, err
		}
		change.changedAt = changedAt
		changes = append(changes, change)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	for _, change := range changes {
		if missingReadAt && environmentChangeBeforeJob(change, job.CreatedAt) {
			continue
		}
		affects, err := p.configChangeAffectsJob(ctx, q, repo, pr, run, job, used, all, change)
		if err != nil {
			return false, err
		}
		if affects {
			return true, nil
		}
	}
	return false, nil
}

func varsReadBound(ctx context.Context, q store.Querier, job *cistore.Job) (time.Time, error) {
	var readAt *time.Time
	if err := q.QueryRow(ctx, `SELECT vars_read_at FROM jobs WHERE id=$1`, job.ID).Scan(&readAt); err != nil {
		return time.Time{}, err
	}
	if readAt != nil {
		return *readAt, nil
	}
	return time.Time{}, nil
}

type configChange struct {
	Op        string `json:"op"`
	Scope     string `json:"scope"`
	ScopeKind string `json:"scope_kind"`
	ScopeID   int64  `json:"scope_id"`
	Name      string `json:"name"`
	changedAt time.Time
}

func environmentChangeBeforeJob(change configChange, created time.Time) bool {
	if change.Op != "environment.upsert" && change.Op != "environment.delete" {
		return false
	}
	return change.changedAt.Before(created)
}

func (p *Planner) configChangeAffectsJob(ctx context.Context, q store.Querier, repo *store.Repo, pr *plannedRun, run *cistore.Run, job *cistore.Job, used map[string]struct{}, all bool, change configChange) (bool, error) {
	switch change.Op {
	case "variable.set", "variable.delete":
		affects, err := p.varChangeAffects(ctx, q, repo, pr, run, job, used, all, change)
		if err != nil || !affects {
			return false, err
		}
		if all || change.Name == "" {
			return true, nil
		}
		_, ok := used[change.Name]
		return ok, nil
	case "environment.upsert":
		return environmentUpsertAffects(repo, job.Spec.Environment, change.Scope, change.Name), nil
	case "environment.delete":
		return environmentDeleteAffects(repo, job.Spec.Environment, change.Scope), nil
	default:
		return false, nil
	}
}

func (p *Planner) varChangeAffects(ctx context.Context, q store.Querier, repo *store.Repo, pr *plannedRun, run *cistore.Run, job *cistore.Job, used map[string]struct{}, all bool, change configChange) (bool, error) {
	if change.ScopeKind != "" && change.ScopeID != 0 {
		return typedVarScopeAffects(ctx, q, repo, job.Spec.Environment, change)
	}
	if !varScopeAffects(repo, job.Spec.Environment, change.Scope) {
		return false, nil
	}
	if !strings.EqualFold(change.Scope, repo.FullName()) {
		return true, nil
	}
	collide, err := accountEnvNamedRepo(ctx, q, repo)
	if err != nil || !collide {
		return !collide && err == nil, err
	}
	if all || change.Name == "" {
		return true, nil
	}
	if _, ok := used[change.Name]; !ok {
		return false, nil
	}
	return varChoosesSecrets(pr, run, job, change.Name), nil
}

func typedVarScopeAffects(ctx context.Context, q store.Querier, repo *store.Repo, environment string, change configChange) (bool, error) {
	switch store.ScopeKind(change.ScopeKind) {
	case store.ScopeOwner:
		return change.ScopeID == repo.OwnerID, nil
	case store.ScopeRepo:
		return change.ScopeID == repo.ID, nil
	case store.ScopeEnvironment:
		if environment == "" {
			return false, nil
		}
		env, err := store.LookupEnvironment(ctx, q, repo.ID, environment)
		if err != nil || env == nil {
			return false, err
		}
		return env.ID == change.ScopeID, nil
	default:
		return varScopeAffects(repo, environment, change.Scope), nil
	}
}

func accountEnvNamedRepo(ctx context.Context, q store.Querier, repo *store.Repo) (bool, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM environments WHERE owner_id=$1 AND repo_id IS NULL AND lower(name)=lower($2)`, repo.OwnerID, repo.Name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func environmentUpsertAffects(repo *store.Repo, environment, scope, name string) bool {
	if environment == "" || !strings.EqualFold(name, environment) {
		return false
	}
	return strings.EqualFold(scope, repo.Owner) || strings.EqualFold(scope, repo.FullName())
}

func environmentDeleteAffects(repo *store.Repo, environment, scope string) bool {
	if environment == "" {
		return false
	}
	return strings.EqualFold(scope, repo.Owner+"/"+environment) || strings.EqualFold(scope, repo.FullName()+"/"+environment)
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

func (p *Planner) secretRepairCursor() int64 {
	p.repairMu.Lock()
	defer p.repairMu.Unlock()
	return p.repairAfter
}

func (p *Planner) setSecretRepairCursor(id int64) {
	p.repairMu.Lock()
	p.repairAfter = id
	p.repairMu.Unlock()
}

func rotateIDs(ids []int64, after int64) []int64 {
	if after == 0 || len(ids) == 0 {
		return ids
	}
	i := 0
	for i < len(ids) && ids[i] <= after {
		i++
	}
	if i == 0 || i == len(ids) {
		return ids
	}
	out := make([]int64, 0, len(ids))
	return append(append(out, ids[i:]...), ids[:i]...)
}

func splitRepairBudget(ctx context.Context, remainingJobs int, full bool) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || remainingJobs <= 1 || full {
		return context.WithCancel(ctx)
	}
	remain := time.Until(deadline)
	budget := remain / 2
	if budget <= 0 {
		budget = time.Millisecond
	}
	return context.WithTimeout(ctx, budget)
}

func (p *Planner) orderRepairIDs(ids []int64) []int64 {
	ids = rotateIDs(ids, p.secretRepairCursor())
	p.repairMu.Lock()
	defer p.repairMu.Unlock()
	if len(p.repairSlow) == 0 {
		return ids
	}
	var slow, rest []int64
	for _, id := range ids {
		if _, ok := p.repairSlow[id]; ok {
			slow = append(slow, id)
			continue
		}
		rest = append(rest, id)
	}
	return append(slow, rest...)
}

func (p *Planner) hasSlowRepair(ids []int64) bool {
	p.repairMu.Lock()
	defer p.repairMu.Unlock()
	for _, id := range ids {
		if _, ok := p.repairSlow[id]; ok {
			return true
		}
	}
	return false
}

func (p *Planner) markSlowRepair(id int64) {
	p.repairMu.Lock()
	defer p.repairMu.Unlock()
	if p.repairSlow == nil {
		p.repairSlow = map[int64]struct{}{}
	}
	p.repairSlow[id] = struct{}{}
}

func (p *Planner) clearSlowRepair(id int64) {
	p.repairMu.Lock()
	defer p.repairMu.Unlock()
	delete(p.repairSlow, id)
}
