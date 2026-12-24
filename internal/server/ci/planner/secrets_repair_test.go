package planner

import (
	"slices"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestRepairLegacyOverrideAndLiteral(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("legacy.yml"): `on: push
env:
  TOKEN: ${{ secrets.PROD }}
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: local
      EXAMPLE: ${{ vars.EXAMPLE }}
    steps:
      - run: echo "$EXAMPLE"
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if job.Spec.Env["TOKEN"] != "local" || job.Spec.Env["EXAMPLE"] != "${{ secrets.PROD }}" {
		t.Fatalf("env = %v", job.Spec.Env)
	}
	if len(job.Spec.Secrets) != 0 || job.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("新规划 Secrets = %v refs = %q", job.Spec.Secrets, job.Spec.SecretRefs)
	}
	job.Spec.Secrets = []string{"PROD"}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.Env["EXAMPLE"] != "${{ secrets.PROD }}" || got.Env["TOKEN"] != "local" {
		t.Fatalf("修复改了环境：%v", got.Env)
	}
	if len(got.Secrets) != 0 || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("修复后 Secrets = %v refs = %q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairKeepsReferencedSecret(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("keep.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: local
    steps:
      - run: echo hi
        env:
          OTHER: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("Secrets = %v", job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("仍引用的 secret 被丢掉：%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesChangedVars(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("vars.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo first
      - if: vars.ENABLE == 'yes'
        run: echo second
        env:
          TOKEN: ${{ secrets.PROD }}
  other:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo other
        env:
          TOKEN: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	check, other := jobs["check"], jobs["other"]
	if len(check.Spec.Steps) != 2 || check.Spec.Steps[1].Env["TOKEN"] != "${{ secrets.PROD }}" {
		t.Fatalf("steps = %+v", check.Spec.Steps)
	}
	for _, job := range []*cistore.Job{check, other} {
		job.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	}
	e.exec(`UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID)
	if err := e.p.RepairOpenSecrets(e.ctx); err == nil {
		t.Fatal("变量变化后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)
	saved := got["check"].Spec
	if len(saved.Steps) != 2 || saved.Steps[1].Env["TOKEN"] != "${{ secrets.PROD }}" {
		t.Fatalf("已保存步骤被改写：%+v", saved.Steps)
	}
	if !slices.Equal(saved.Secrets, []string{"PROD"}) || saved.SecretRefs != "" || !workflow.SecretsNeedRepair(saved) {
		t.Fatalf("不一致时写回了名单：secrets=%v refs=%q", saved.Secrets, saved.SecretRefs)
	}
	kept := got["other"].Spec
	if !slices.Equal(kept.Secrets, []string{"PROD"}) || kept.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("另一个 job 没有修好：secrets=%v refs=%q", kept.Secrets, kept.SecretRefs)
	}
}
