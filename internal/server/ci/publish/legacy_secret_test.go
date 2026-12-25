package publish

import (
	"context"
	"errors"
	"testing"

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
