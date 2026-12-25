package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

type repairWorkflow struct {
	in      *expandInput
	wf      *workflow.Workflow
	ct      int64
	lock    *toolchain.Lock
	lockErr error
}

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
	cache := map[int64]*repairWorkflow{}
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
	return p.repairJobSecrets(ctx, jobID, map[int64]*repairWorkflow{})
}

func (p *Planner) loadRepairWorkflow(ctx context.Context, run *cistore.Run) (*repairWorkflow, error) {
	repo, err := store.GetRepo(ctx, p.db, run.RepoID)
	if err != nil {
		return nil, err
	}
	inst := p.gh.Inst(repo.InstallationID)
	tree, err := p.tree(ctx, inst, repo, run.SHA)
	if err != nil {
		return nil, err
	}
	if tree.Truncated {
		return nil, fmt.Errorf("重新规划 run %d：仓库的 git tree 过大（GitHub 返回 truncated），v0 暂不支持", run.ID)
	}
	blobSHA, ok := workflowFiles(tree)[run.Workflow]
	if !ok {
		return nil, fmt.Errorf("commit %s 中已经没有 %s", run.SHA, run.Workflow)
	}
	data, err := p.blob(ctx, inst, repo, blobSHA)
	if err != nil {
		return nil, err
	}
	wf, diags := workflow.Parse(run.Workflow, data)
	if diags.HasErrors() {
		return nil, fmt.Errorf("重新规划 run %d：%s", run.ID, diags.Errors().Error())
	}
	ct, err := p.commitTime(ctx, inst, repo, run.GitHubCtx.SHA)
	if err != nil {
		return nil, fmt.Errorf("读取 commit：%w", err)
	}
	in := &expandInput{
		Inst: inst, Repo: repo, Tree: tree, Workflow: wf, GitHub: run.GitHubCtx, Inputs: run.Inputs, SenderIsBot: run.SenderIsBot,
		TrustedAutoTag: isTrustedAutoTag(run.Source, run.Event, run.Ref),
	}
	lock, lockErr, err := p.runtimeLock(ctx, in)
	if err != nil {
		return nil, err
	}
	return &repairWorkflow{in: in, wf: wf, ct: ct, lock: lock, lockErr: lockErr}, nil
}

func (p *Planner) expandRepairJob(ctx context.Context, rw *repairWorkflow, job *cistore.Job) (*workflow.PlannedJob, workflow.VarUsage, []string, error) {
	envs := &envLookup{db: p.db, repoID: rw.in.Repo.ID, cache: map[string]*store.Environment{}}
	var varsErr error
	pc := p.planContext(ctx, rw.in, rw.ct, rw.lock, rw.lockErr, envs, &varsErr)
	plan, fresh, usage := workflow.ExpandJobVariant(rw.wf, pc, job.JobName, job.JobKey)
	if varsErr != nil {
		return nil, usage, nil, varsErr
	}
	if plan.Diags.HasErrors() {
		return nil, usage, nil, fmt.Errorf("重新展开 job %s：%s", job.JobKey, plan.Diags.Errors().Error())
	}
	if fresh == nil || fresh.Spec == nil {
		return nil, usage, nil, fmt.Errorf("重新规划后没有 job %s", job.JobKey)
	}
	var d planDiags
	ok, err := p.checkJobEnvironment(ctx, rw.in, envs, fresh, &d)
	if err != nil {
		return nil, usage, nil, err
	}
	if !ok || len(d.errs) > 0 {
		return nil, usage, nil, fmt.Errorf("重新展开 job %s：%s", job.JobKey, strings.Join(dedupStrings(d.errs), "\n"))
	}
	guaranteed := workflow.GuaranteedSecrets(rw.wf, pc, job.JobName, job.Matrix)
	return fresh, usage, guaranteed, nil
}

func jobCanRepairSecrets(job *cistore.Job) bool {
	if !workflow.SecretsNeedRepair(job.Spec) || job.State.Terminal() {
		return false
	}
	return job.State != store.JobRunning || job.Kind == workflow.JobKindPublish
}

func (p *Planner) repairJobSecrets(ctx context.Context, jobID int64, cache map[int64]*repairWorkflow) error {
	if p.gh == nil {
		return errNoGitHubApp
	}
	job, err := cistore.GetJob(ctx, p.db, jobID, false)
	if err != nil {
		return err
	}
	if !jobCanRepairSecrets(job) {
		return nil
	}
	run, err := cistore.GetRun(ctx, p.db, job.RunID, false)
	if err != nil {
		return err
	}
	rw, ok := cache[job.RunID]
	if !ok {
		rw, err = p.loadRepairWorkflow(ctx, run)
		if err != nil {
			return err
		}
		cache[job.RunID] = rw
	}
	fresh, usage, guaranteed, err := p.expandRepairJob(ctx, rw, job)
	if err != nil {
		return err
	}
	cand := workflow.ReferencedSecrets(job.Spec)
	kept := workflow.ReferencedSecrets(workflow.Spec{
		Secrets: fresh.Spec.Secrets, Env: job.Spec.Env, Steps: job.Spec.Steps, Signing: job.Spec.Signing, Release: job.Spec.Release,
	})
	unambiguous := slices.Equal(guaranteed, cand) && slices.Equal(kept, cand)
	if err := p.refuseChangedVars(ctx, p.db, run, job, usage, unambiguous); err != nil {
		return err
	}
	if !sameSecretDef(job.Spec, *fresh.Spec) {
		return fmt.Errorf("重新规划后 job %s 的定义与已保存的不一致，不写回 secret 名单", job.JobKey)
	}
	job.Spec.Secrets = kept
	job.Spec.SecretRefs = workflow.SecretRefsEffective
	return p.writeRepairedSecrets(ctx, run, job, usage, unambiguous)
}

func (p *Planner) writeRepairedSecrets(ctx context.Context, run *cistore.Run, job *cistore.Job, usage workflow.VarUsage, unambiguous bool) error {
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
		if !jobCanRepairSecrets(locked) {
			return nil
		}
		if err := p.refuseChangedVars(ctx, tx, run, locked, usage, unambiguous); err != nil {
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

func (p *Planner) refuseChangedVars(ctx context.Context, q store.Querier, run *cistore.Run, job *cistore.Job, usage workflow.VarUsage, unambiguous bool) error {
	changed, err := p.varsChangedSince(ctx, q, run, job, usage, unambiguous)
	if err != nil {
		return err
	}
	if changed {
		return fmt.Errorf("job %d 规划后变量有过变更，不写回 secret 名单", job.ID)
	}
	return nil
}

func (p *Planner) varsChangedSince(ctx context.Context, q store.Querier, run *cistore.Run, job *cistore.Job, usage workflow.VarUsage, unambiguous bool) (bool, error) {
	if usage.Empty() {
		return false, nil
	}
	repo, err := store.GetRepo(ctx, q, run.RepoID)
	if err != nil {
		return false, err
	}
	since, snapshot, err := varsReadWatermark(ctx, q, job)
	if err != nil {
		return false, err
	}
	var rows pgx.Rows
	if !since.IsZero() && snapshot != "" {
		rows, err = q.Query(ctx, `SELECT change, changed_at FROM config_versions WHERE owner_id=$1 AND (changed_at >= $2 OR NOT pg_visible_in_snapshot(changed_xid, $3::pg_snapshot))`, repo.OwnerID, since, snapshot)
	} else {
		rows, err = q.Query(ctx, `SELECT change, changed_at FROM config_versions WHERE owner_id=$1 AND changed_at >= $2`, repo.OwnerID, since)
	}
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
		if missingReadAt && configChangeBeforeJob(change, job.CreatedAt, unambiguous) {
			continue
		}
		affects, err := p.configChangeAffectsJob(ctx, q, repo, job, usage, change)
		if err != nil {
			return false, err
		}
		if affects {
			return true, nil
		}
	}
	return false, nil
}

func varsReadWatermark(ctx context.Context, q store.Querier, job *cistore.Job) (time.Time, string, error) {
	var readAt *time.Time
	var snap *string
	if err := q.QueryRow(ctx, `SELECT vars_read_at, vars_read_snapshot::text FROM jobs WHERE id=$1`, job.ID).Scan(&readAt, &snap); err != nil {
		return time.Time{}, "", err
	}
	if readAt == nil {
		return time.Time{}, "", nil
	}
	var snapshot string
	if snap != nil {
		snapshot = *snap
	}
	return *readAt, snapshot, nil
}

type configChange struct {
	Op        string `json:"op"`
	Scope     string `json:"scope"`
	ScopeKind string `json:"scope_kind"`
	ScopeID   int64  `json:"scope_id"`
	Name      string `json:"name"`
	changedAt time.Time
}

func configChangeBeforeJob(change configChange, created time.Time, unambiguous bool) bool {
	if !change.changedAt.Before(created) {
		return false
	}
	switch change.Op {
	case "environment.upsert", "environment.delete":
		return true
	case "variable.set", "variable.delete":
		return unambiguous
	default:
		return false
	}
}

func (p *Planner) configChangeAffectsJob(ctx context.Context, q store.Querier, repo *store.Repo, job *cistore.Job, usage workflow.VarUsage, change configChange) (bool, error) {
	switch change.Op {
	case "variable.set", "variable.delete":
		affects, err := p.varChangeAffects(ctx, q, repo, job, usage, change)
		if err != nil || !affects {
			return false, err
		}
		return change.Name == "" || usage.Uses(change.Name), nil
	case "environment.upsert":
		return environmentUpsertAffects(repo, job.Spec.Environment, change.Scope, change.Name), nil
	case "environment.delete":
		return environmentDeleteAffects(repo, job.Spec.Environment, change.Scope), nil
	default:
		return false, nil
	}
}

func (p *Planner) varChangeAffects(ctx context.Context, q store.Querier, repo *store.Repo, job *cistore.Job, usage workflow.VarUsage, change configChange) (bool, error) {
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
	if strings.EqualFold(job.Spec.Environment, repo.Name) {
		return true, nil
	}
	return change.Name == "" || (usage.Uses(change.Name) && usage.Chooses(change.Name)), nil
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
	return saved.Environment == fresh.Environment &&
		sameJSON(saved.Env, fresh.Env) &&
		sameJSON(saved.Steps, fresh.Steps) &&
		sameJSON(saved.Signing, fresh.Signing) &&
		sameJSON(saved.Release, fresh.Release)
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
