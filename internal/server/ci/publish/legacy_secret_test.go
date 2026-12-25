package publish

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestPublishRepairsLegacySecretsBeforeStart(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.publishJob(r, e.uploadRelease(), func(s *workflow.Spec) {
		s.Environment = releaseEnv
		s.Secrets = []string{"PROD", "SITE_TOKEN"}
		s.Env = map[string]string{"TOKEN": "local", "EXAMPLE": "${{ secrets.PROD }}"}
	})
	e.w.repairJob = func(ctx context.Context, jobID int64) error {
		j, err := cistore.GetJob(ctx, e.db, jobID, false)
		if err != nil {
			return err
		}
		if j.State != store.JobPending {
			return errors.New("发布领取后才修复名单")
		}
		j.Spec.Secrets = []string{"SITE_TOKEN"}
		j.Spec.SecretRefs = workflow.SecretRefsEffective
		_, err = e.db.Exec(ctx, `UPDATE jobs SET spec=$2 WHERE id=$1`, jobID, store.MustJSON(j.Spec))
		return err
	}
	e.publish()
	e.wantJob(id, store.JobSucceeded, "")
	got, err := cistore.GetJob(t.Context(), e.db, id, false)
	if err != nil {
		t.Fatal(err)
	}
	if workflow.SecretsNeedRepair(got.Spec) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("发布后名单仍待修复：secrets=%v refs=%q", got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestPublishRepairFailureLetsOtherJobRun(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	blockedRun := e.tagRun("v1.2.0")
	e.builds(blockedRun)
	blocked := e.publishJob(blockedRun, e.uploadRelease(), func(s *workflow.Spec) {
		s.Environment = releaseEnv
		s.Secrets = []string{"PROD", "SITE_TOKEN"}
		s.Env = map[string]string{"EXAMPLE": "${{ secrets.PROD }}"}
	})
	readyRun := e.tagRun("v1.3.0")
	e.builds(readyRun)
	ready := e.uploadJob(readyRun, e.uploadRelease())
	e.exec(`UPDATE jobs SET spec = jsonb_set(spec, '{secret_refs}', '"effective"') WHERE id=$1`, ready)
	e.w.repairJob = func(ctx context.Context, jobID int64) error {
		if jobID == blocked {
			return errors.New("重新展开失败")
		}
		return nil
	}
	if !e.w.publishOnce(t.Context()) {
		t.Fatal("修复失败后应继续领取其他发布 job")
	}
	e.wantJob(ready, store.JobSucceeded, "")
	state, _ := e.jobResult(blocked)
	if state != store.JobPending {
		t.Fatalf("修复失败的发布 job 应保持 pending，实际 %s", state)
	}
}

func TestPublishResumesLegacyRunningJob(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil || j == nil || j.ID != id {
		t.Fatalf("领取：%v %v", j, err)
	}
	var repairedWhileRunning bool
	e.w.repairJob = func(ctx context.Context, jobID int64) error {
		got, err := cistore.GetJob(ctx, e.db, jobID, false)
		if err != nil {
			return err
		}
		if got.State == store.JobRunning {
			repairedWhileRunning = true
		}
		got.Spec.SecretRefs = workflow.SecretRefsEffective
		_, err = e.db.Exec(ctx, `UPDATE jobs SET spec=$2 WHERE id=$1`, jobID, store.MustJSON(got.Spec))
		return err
	}
	if err := e.w.ResetClaims(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !e.w.publishOnce(t.Context()) {
		t.Fatal("续做应处理中断的发布")
	}
	if !repairedWhileRunning {
		t.Fatal("续做前没有核对旧名单")
	}
	e.wantJob(id, store.JobSucceeded, "")
}

func TestPublishResumeRepairFailureKeepsRunning(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil || j == nil || j.ID != id {
		t.Fatalf("领取：%v %v", j, err)
	}
	e.w.repairJob = func(context.Context, int64) error {
		return errors.New("重新展开失败")
	}
	if err := e.w.ResetClaims(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e.w.publishOnce(t.Context()) {
		t.Fatal("名单仍未核对时不应把中断的发布做完")
	}
	state, reason := e.jobResult(id)
	if state != store.JobRunning {
		t.Fatalf("暂时无法核对时应保持 running，实际 %s（%s）", state, reason)
	}
}

func TestPublishClaimRechecksLatePendingRepair(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	e.exec(`UPDATE jobs SET state='waiting', queued_at=NULL WHERE id=$1`, id)
	e.w.repairJob = func(ctx context.Context, jobID int64) error {
		got, err := cistore.GetJob(ctx, e.db, jobID, false)
		if err != nil {
			return err
		}
		got.Spec.SecretRefs = workflow.SecretRefsEffective
		_, err = e.db.Exec(ctx, `UPDATE jobs SET spec=$2 WHERE id=$1`, jobID, store.MustJSON(got.Spec))
		return err
	}
	if _, err := e.w.repairPendingPublish(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET state='pending', queued_at=now() WHERE id=$1`, id)
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if j != nil {
		t.Fatalf("名单未修复的发布 job 被领取：state=%s refs=%q", j.State, j.Spec.SecretRefs)
	}
	state, reason := e.jobResult(id)
	if state != store.JobPending {
		t.Fatalf("发布 job 状态 %s（%s），期望 pending", state, reason)
	}
}

func TestPublishCancelInterruptedWhenRepairFails(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil || j == nil || j.ID != id {
		t.Fatalf("领取：%v %v", j, err)
	}
	if err := e.w.ResetClaims(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Tx(t.Context(), func(tx pgx.Tx) error {
		return e.eng.CancelRun(t.Context(), tx, r.id, store.CancelByUser)
	}); err != nil {
		t.Fatal(err)
	}
	e.w.repairJob = func(context.Context, int64) error {
		return errors.New("重新展开失败")
	}
	if !e.w.publishOnce(t.Context()) {
		t.Fatal("已请求取消的中断发布应被结束")
	}
	e.wantJob(id, store.JobCancelled, "")
}

func TestPublishCancelInterruptedClosesRelease(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil || j == nil || j.ID != id {
		t.Fatalf("领取：%v %v", j, err)
	}
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag) VALUES ($1,$2,$3,'tester/myapp-src','v1.2.0')`, id, r.id, srcRepoID)
	if err := e.w.ResetClaims(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Tx(t.Context(), func(tx pgx.Tx) error {
		return e.eng.CancelRun(t.Context(), tx, r.id, store.CancelByUser)
	}); err != nil {
		t.Fatal(err)
	}
	e.w.repairJob = func(context.Context, int64) error {
		return errors.New("重新展开失败")
	}
	if !e.w.publishOnce(t.Context()) {
		t.Fatal("已请求取消的中断发布应被结束")
	}
	e.wantJob(id, store.JobCancelled, "")
	if rel := e.releaseRow(id); rel.State != store.OutcomeCancelled.ReleaseState() {
		t.Fatalf("取消后发布记录状态 %s，期望 %s", rel.State, store.OutcomeCancelled.ReleaseState())
	}
}

func TestPublishStageBIgnoresCancelOnResume(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil || j == nil || j.ID != id {
		t.Fatalf("领取：%v %v", j, err)
	}
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at)
		VALUES ($1,$2,$3,'tester/myapp-src','v1.2.0', now())`, id, r.id, srcRepoID)
	e.exec(`UPDATE jobs SET cancel_requested=true, spec = jsonb_set(spec, '{secret_refs}', '"effective"') WHERE id=$1`, id)
	if err := e.w.ResetClaims(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.w.repairJob = func(context.Context, int64) error { return nil }
	claimed, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != id {
		t.Fatal("阶段 B 的中断发布应继续被领取")
	}
	state, reason := e.jobResult(id)
	if state != store.JobRunning {
		t.Fatalf("阶段 B 应保持 running，实际 %s（%s）", state, reason)
	}
}

func TestPublishStageBRepairFailureKeepsRunning(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)
	r := e.tagRun("v1.2.0")
	e.builds(r)
	id := e.uploadJob(r, e.uploadRelease())
	j, _, err := e.w.claimPublishJob(t.Context(), nil)
	if err != nil || j == nil || j.ID != id {
		t.Fatalf("领取：%v %v", j, err)
	}
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at)
		VALUES ($1,$2,$3,'tester/myapp-src','v1.2.0', now())`, id, r.id, srcRepoID)
	e.exec(`UPDATE jobs SET cancel_requested=true WHERE id=$1`, id)
	if err := e.w.ResetClaims(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.w.repairJob = func(context.Context, int64) error {
		return errors.New("重新展开失败")
	}
	if e.w.publishOnce(t.Context()) {
		t.Fatal("阶段 B 且名单未核对时不应结束发布")
	}
	state, reason := e.jobResult(id)
	if state != store.JobRunning {
		t.Fatalf("阶段 B 应保持 running，实际 %s（%s）", state, reason)
	}
}
