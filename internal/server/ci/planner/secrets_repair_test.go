package planner

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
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

func TestRepairReleaseIgnoresSourcePos(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("rel.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if job == nil || !slices.Equal(job.Spec.Secrets, []string{"SITE"}) {
		t.Fatalf("publish secrets = %+v", job)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("发布定义往返后没有修好：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesSameRenderedBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("branch.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.ENABLE != 'yes'
        run: echo hi
        env:
          TOKEN: ${{ vars.EXAMPLE }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if len(job.Spec.Steps) != 1 || job.Spec.Steps[0].Env["TOKEN"] != "${{ secrets.PROD }}" || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("规划结果 steps=%+v secrets=%v", job.Spec.Steps, job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "ENABLE", "value": "no",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("条件步骤换成同样文本后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("同文分支覆盖了旧名单：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairIgnoresUnrelatedVariable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("plain.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    if: vars.ENABLE == 'yes'
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("规划名单 = %v", job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'UNUSED', 'x')`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "UNUSED", "value": "x",
	}))
	if err := e.p.RepairOpenSecrets(e.ctx); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("无关变量挡住了修复：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesConcurrentVarChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("branch.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.ENABLE != 'yes'
        run: echo hi
        env:
          TOKEN: ${{ vars.EXAMPLE }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	fresh := New(Deps{DB: e.db, GitHub: e.client, Engine: e.eng, Outbox: e.p.outbox, Hub: e.p.hub, Log: e.p.log, Git: gitread.New()})
	var flipped atomic.Bool
	e.gh.SetFault("GET /repos/"+e.repo.FullName()+"/git/trees/"+sha, fakegithub.Fault{Pause: func() {
		if flipped.Swap(true) {
			return
		}
		e.exec(`UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID)
		e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
			"op": "variable.set", "scope": e.repo.FullName(), "name": "ENABLE", "value": "no",
		}))
	}})
	if err := fresh.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("重算期间变量切换后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("重算窗口里覆盖了旧名单：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairOpenSecretsSlowJobDoesNotStarve(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha1 := e.commit(map[string]string{wf("a.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo a
`})
	run1 := e.planOne(e.pushReq("refs/heads/main", sha1))
	sha2 := e.commit(map[string]string{wf("a.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo b
`})
	run2 := e.planOne(e.pushReq("refs/heads/main", sha2))
	j1 := e.jobs(run1.ID, 0)["check"]
	j2 := e.jobs(run2.ID, 0)["check"]
	for _, job := range []*cistore.Job{j1, j2} {
		job.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	}
	fresh := New(Deps{DB: e.db, GitHub: e.client, Engine: e.eng, Outbox: e.p.outbox, Hub: e.p.hub, Log: e.p.log, Git: gitread.New()})
	e.gh.SetFault("GET /repos/"+e.repo.FullName()+"/git/trees/"+sha1, fakegithub.Fault{Times: 8, Pause: func() {
		time.Sleep(2100 * time.Millisecond)
	}})
	ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
	defer cancel()
	_ = fresh.RepairOpenSecrets(ctx)
	got2 := e.jobs(run2.ID, 0)["check"].Spec
	if workflow.SecretsNeedRepair(got2) || !slices.Equal(got2.Secrets, []string{"PROD"}) || got2.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("慢任务挡住了后续旧任务：secrets=%v refs=%q", got2.Secrets, got2.SecretRefs)
	}
	got1 := e.jobs(run1.ID, 0)["check"].Spec
	if !workflow.SecretsNeedRepair(got1) {
		t.Fatal("慢任务在本轮被标成已修复")
	}
}

func TestRepairOpenSecretsGivesTimedOutJobFullBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha1 := e.commit(map[string]string{wf("budget.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo a
`})
	run1 := e.planOne(e.pushReq("refs/heads/main", sha1))
	sha2 := e.commit(map[string]string{wf("budget.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo b
`})
	run2 := e.planOne(e.pushReq("refs/heads/other", sha2))
	j1 := e.jobs(run1.ID, 0)["check"]
	j2 := e.jobs(run2.ID, 0)["check"]
	for _, job := range []*cistore.Job{j1, j2} {
		job.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	}
	fresh := New(Deps{DB: e.db, GitHub: e.client, Engine: e.eng, Outbox: e.p.outbox, Hub: e.p.hub, Log: e.p.log, Git: gitread.New()})
	delay := func() { time.Sleep(1250 * time.Millisecond) }
	e.gh.SetFault("GET /repos/"+e.repo.FullName()+"/git/trees/"+sha1, fakegithub.Fault{Times: 12, Pause: delay})
	e.gh.SetFault("GET /repos/"+e.repo.FullName()+"/git/trees/"+sha2, fakegithub.Fault{Times: 12, Pause: delay})
	for range 3 {
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
		_ = fresh.RepairOpenSecrets(ctx)
		cancel()
	}
	for _, runID := range []int64{run1.ID, run2.ID} {
		got := e.jobs(runID, 0)["check"].Spec
		if workflow.SecretsNeedRepair(got) || got.SecretRefs != workflow.SecretRefsEffective {
			t.Fatalf("run %d 三轮后仍未修复：refs=%q", runID, got.SecretRefs)
		}
	}
}

func TestCacheSeparatesSecretRefs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("cache.yml"): `on: push
env:
  TOKEN: ${{ secrets.PROD }}
jobs:
  real:
    runs-on: linux/arm64
    steps:
      - run: test "$TOKEN" = configured
  literal:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: test "$TOKEN" = configured
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	secretJob, literal := jobs["real"], jobs["literal"]
	if !slices.Equal(secretJob.Spec.Secrets, []string{"PROD"}) || len(literal.Spec.Secrets) != 0 {
		t.Fatalf("引用名单 = %v / %v", secretJob.Spec.Secrets, literal.Spec.Secrets)
	}
	if secretJob.ActionKey == nil || literal.ActionKey == nil || *secretJob.ActionKey == *literal.ActionKey {
		t.Fatalf("引用名单不同但 action key 相同：%v / %v", deref(secretJob.ActionKey), deref(literal.ActionKey))
	}
	if secretJob.Follows != nil || literal.Follows != nil {
		t.Fatalf("引用名单不同的 job 发生了跟随：real=%v literal=%v", secretJob.Follows, literal.Follows)
	}
}

func TestRepairLegacyCacheRekeysFollow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("cache.yml"): `on: push
env:
  TOKEN: ${{ secrets.PROD }}
jobs:
  real:
    runs-on: linux/arm64
    steps:
      - run: test "$TOKEN" = configured
  literal:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: test "$TOKEN" = configured
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	secretJob, literal := jobs["real"], jobs["literal"]
	for _, job := range []*cistore.Job{secretJob, literal} {
		job.Spec.Secrets = []string{"PROD"}
		job.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2, action_key=$3, state='pending', follows_job_id=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec), *secretJob.ActionKey)
	}
	e.exec(`UPDATE jobs SET state='waiting', follows_job_id=$2 WHERE id=$1`, literal.ID, secretJob.ID)
	if err := e.p.RepairOpenSecrets(e.ctx); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)
	secretJob, literal = got["real"], got["literal"]
	if !slices.Equal(secretJob.Spec.Secrets, []string{"PROD"}) || len(literal.Spec.Secrets) != 0 {
		t.Fatalf("修复后名单 = %v / %v", secretJob.Spec.Secrets, literal.Spec.Secrets)
	}
	if secretJob.ActionKey == nil || literal.ActionKey == nil || *secretJob.ActionKey == *literal.ActionKey {
		t.Fatalf("修复后 action key 仍相同：%v / %v", deref(secretJob.ActionKey), deref(literal.ActionKey))
	}
	if literal.Follows != nil {
		t.Fatalf("修复后仍跟随：%v", literal.Follows)
	}
}

func TestRepairRefusesShadowedEnvironment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{})
	var envID int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM environments WHERE owner_id=$1 AND repo_id IS NULL AND name='prod'`, e.repo.OwnerID).Scan(&envID); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('environment', $1, 'ENABLE', 'yes')`, envID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('environment', $1, 'EXAMPLE', $2)`, envID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("shadow.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    environment: prod
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.ENABLE != 'yes'
        run: echo hi
        env:
          TOKEN: ${{ vars.EXAMPLE }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if !slices.Equal(job.Spec.Secrets, []string{"PROD"}) || job.Spec.Steps[0].Env["TOKEN"] != "${{ secrets.PROD }}" {
		t.Fatalf("规划结果 secrets=%v steps=%+v", job.Spec.Secrets, job.Spec.Steps)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.addEnvironment("prod", envOpts{repoLevel: true})
	var repoEnvID int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM environments WHERE owner_id=$1 AND repo_id=$2 AND name='prod'`, e.repo.OwnerID, e.repo.ID).Scan(&repoEnvID); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('environment', $1, 'ENABLE', 'no')`, repoEnvID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('environment', $1, 'EXAMPLE', $2)`, repoEnvID, "${{ secrets.PROD }}")
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": e.repo.FullName(), "name": "prod",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("同名仓库环境覆盖后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("环境切换后名单被改写：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesVarChangeBeforeInsert(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("branch.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.ENABLE != 'yes'
        run: echo hi
        env:
          TOKEN: ${{ vars.EXAMPLE }}
`})
	first := e.planOne(e.pushReq("refs/heads/main", sha))
	saved := e.jobs(first.ID, 0)["check"]
	if !slices.Equal(saved.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("首次规划名单 = %v", saved.Spec.Secrets)
	}
	pr, err := e.p.replan(e.ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "ENABLE", "value": "no",
	}))
	req := e.pushReq("refs/heads/other", sha)
	id, err := e.p.createRun(e.ctx, req, "audit-before-insert", pr)
	if err != nil {
		t.Fatal(err)
	}
	job := e.jobs(id, 0)["check"]
	if job.Spec.Steps[0].Env["TOKEN"] != "${{ secrets.PROD }}" || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("入库的仍是旧展开：steps=%+v secrets=%v", job.Spec.Steps, job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("规划后、入库前的变量变更没有阻止写回")
	}
	got := e.jobs(id, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" {
		t.Fatalf("入库前变量变更后名单被改写：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairIgnoresOverriddenWorkflowVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("override.yml"): `on: push
env:
  LABEL: ${{ vars.UNUSED }}
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      LABEL: fixed
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if job.Spec.Env["LABEL"] != "fixed" || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("规划结果 env=%v secrets=%v", job.Spec.Env, job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'UNUSED', 'x')`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "UNUSED", "value": "x",
	}))
	if err := e.p.RepairOpenSecrets(e.ctx); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.Env["LABEL"] != "fixed" || !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("覆盖字段里的变量挡住了修复：env=%v secrets=%v refs=%q", got.Env, got.Secrets, got.SecretRefs)
	}
}

func TestRepairRunningKeepsAttemptKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("running.yml"): `on: push
env:
  TOKEN: ${{ secrets.PROD }}
jobs:
  check:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: test "$TOKEN" = configured
  other:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	job, other := jobs["check"], jobs["other"]
	oldKey := "legacy-running-key"
	for _, item := range []*cistore.Job{job, other} {
		item.Spec.Secrets = []string{"PROD"}
		item.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, item.ID, store.MustJSON(item.Spec))
	}
	e.exec(`UPDATE jobs SET action_key=$2, state='running', epoch=1, started_step=true, started_at=now() WHERE id=$1`, job.ID, oldKey)
	var attemptID int64
	if err := e.db.QueryRow(e.ctx, `INSERT INTO attempts (job_id, epoch, runner_name, acquire_request_id) VALUES ($1,1,'r','req') RETURNING id`, job.ID).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET current_attempt_id=$2 WHERE id=$1`, job.ID, attemptID)
	if err := e.p.RepairOpenSecrets(e.ctx); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)
	job, other = got["check"], got["other"]
	if job.State != store.JobRunning || deref(job.ActionKey) != oldKey || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) || job.Spec.SecretRefs != "" {
		t.Fatalf("执行中的 job 被改写：state=%s key=%q secrets=%v refs=%q", job.State, deref(job.ActionKey), job.Spec.Secrets, job.Spec.SecretRefs)
	}
	if len(other.Spec.Secrets) != 0 || other.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("同 run 的待执行 job 没有修好：secrets=%v refs=%q", other.Spec.Secrets, other.Spec.SecretRefs)
	}
	if err := e.db.Tx(e.ctx, func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(e.ctx, tx, job.ID)
		if err != nil {
			return err
		}
		locked, err := cistore.GetJob(e.ctx, tx, job.ID, true)
		if err != nil {
			return err
		}
		return e.eng.FinishAttempt(e.ctx, tx, locked, engine.AttemptResult{Outcome: store.OutcomeSucceeded, Manifest: testManifest}, runs)
	}); err != nil {
		t.Fatal(err)
	}
	next := e.planOne(e.pushReq("refs/heads/next", sha))
	cached := e.jobs(next.ID, 0)["check"]
	if cached.CachedFrom != nil || cached.State == store.JobSucceeded {
		t.Fatalf("新规划命中了旧 attempt 的结果：state=%s cached_from=%v", cached.State, cached.CachedFrom)
	}
}

func TestRepairLeaderDoesNotHandResultToOtherRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("cross.yml"): `on: push
jobs:
  literal:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: test "$TOKEN" = configured
  real:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: test "$TOKEN" = configured
`})
	leaderRun := e.planOne(e.pushReq("refs/heads/main", sha))
	followRun := e.planOne(e.pushReq("refs/heads/other", sha))
	leader := e.jobs(leaderRun.ID, 0)["literal"]
	follower := e.jobs(followRun.ID, 0)["real"]
	oldKey := "legacy-shared-key"
	for _, item := range []*cistore.Job{leader, follower} {
		item.Spec.Secrets = []string{"PROD"}
		item.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2, action_key=$3 WHERE id=$1`, item.ID, store.MustJSON(item.Spec), oldKey)
	}
	e.exec(`UPDATE jobs SET state='waiting', follows_job_id=$2 WHERE id=$1`, follower.ID, leader.ID)
	if err := e.p.RepairJobSecrets(e.ctx, leader.ID); err != nil {
		t.Fatal(err)
	}
	leader = e.jobs(leaderRun.ID, 0)["literal"]
	follower = e.jobs(followRun.ID, 0)["real"]
	if len(leader.Spec.Secrets) != 0 || !slices.Equal(follower.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("只修复了 leader 之后名单 = %v / %v", leader.Spec.Secrets, follower.Spec.Secrets)
	}
	if follower.Follows != nil {
		t.Fatalf("leader 改键后其他 run 仍在跟随：%v", follower.Follows)
	}
	e.exec(`UPDATE jobs SET state='waiting', follows_job_id=$2 WHERE id=$1`, follower.ID, leader.ID)
	e.exec(`UPDATE jobs SET state='running', epoch=1, started_at=now() WHERE id=$1`, leader.ID)
	var attemptID int64
	if err := e.db.QueryRow(e.ctx, `INSERT INTO attempts (job_id, epoch, runner_name, acquire_request_id) VALUES ($1,1,'r','req') RETURNING id`, leader.ID).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET current_attempt_id=$2 WHERE id=$1`, leader.ID, attemptID)
	if err := e.db.Tx(e.ctx, func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(e.ctx, tx, leader.ID)
		if err != nil {
			return err
		}
		locked, err := cistore.GetJob(e.ctx, tx, leader.ID, true)
		if err != nil {
			return err
		}
		return e.eng.FinishAttempt(e.ctx, tx, locked, engine.AttemptResult{Outcome: store.OutcomeSucceeded, Manifest: testManifest}, runs)
	}); err != nil {
		t.Fatal(err)
	}
	follower = e.jobs(followRun.ID, 0)["real"]
	if follower.State == store.JobSucceeded || follower.CachedFrom != nil {
		t.Fatalf("跟随者沿用了名单不同的结果：state=%s cached_from=%v", follower.State, follower.CachedFrom)
	}
}

func TestRepairRefusesMigratedMissingVarsReadAt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("migrated.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.ENABLE != 'yes'
        run: echo hi
        env:
          TOKEN: ${{ vars.EXAMPLE }}
`})
	first := e.planOne(e.pushReq("refs/heads/main", sha))
	pr, err := e.p.replan(e.ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "ENABLE", "value": "no",
	}))
	id, err := e.p.createRun(e.ctx, e.pushReq("refs/heads/other", sha), "audit-migrated", pr)
	if err != nil {
		t.Fatal(err)
	}
	job := e.jobs(id, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("缺少变量读取时间时，入库前的变量变更没有阻止写回")
	}
	got := e.jobs(id, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("迁移旧行名单被改写：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairBlockedLeaderDoesNotStallNewRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'LABEL', 'web')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("blocked.yml"): `on: push
jobs:
  build:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
  check:
    needs: [build]
    runs-on: linux/arm64
    env:
      TOKEN: ${{ secrets.PROD }}
      LABEL: ${{ vars.LABEL }}
    steps:
      - run: test "$TOKEN" = configured
`})
	old := e.planOne(e.pushReq("refs/heads/main", sha))
	check := e.jobs(old.ID, 0)["check"]
	check.Spec.SecretRefs = ""
	if len(check.Spec.Secrets) == 0 {
		check.Spec.Secrets = []string{"PROD"}
	}
	e.exec(`UPDATE jobs SET spec=$2, action_key=NULL, vars_read_at=NULL WHERE id=$1`, check.ID, store.MustJSON(check.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "LABEL", "value": "web",
	}))
	build := e.jobs(old.ID, 0)["build"]
	e.exec(`UPDATE jobs SET state='succeeded', result_manifest=$2, finished_at=now(), follows_job_id=NULL WHERE id=$1`, build.ID, testManifest)
	if err := e.db.Tx(e.ctx, func(tx pgx.Tx) error { return e.eng.AdvanceRun(e.ctx, tx, old.ID) }); err != nil {
		t.Fatal(err)
	}
	check = e.jobs(old.ID, 0)["check"]
	if check.State != store.JobPending || !workflow.SecretsNeedRepair(check.Spec) {
		t.Fatalf("旧任务 state=%s repair=%v", check.State, workflow.SecretsNeedRepair(check.Spec))
	}
	if err := e.p.RepairJobSecrets(e.ctx, check.ID); err == nil {
		t.Fatal("配置历史应阻止旧任务写回名单")
	}
	next := e.planOne(e.pushReq("refs/heads/other", sha))
	build2 := e.jobs(next.ID, 0)["build"]
	e.exec(`UPDATE jobs SET state='succeeded', result_manifest=$2, finished_at=now(), follows_job_id=NULL WHERE id=$1`, build2.ID, testManifest)
	if err := e.db.Tx(e.ctx, func(tx pgx.Tx) error { return e.eng.AdvanceRun(e.ctx, tx, next.ID) }); err != nil {
		t.Fatal(err)
	}
	fresh := e.jobs(next.ID, 0)["check"]
	check = e.jobs(old.ID, 0)["check"]
	if fresh.Follows != nil && *fresh.Follows == check.ID {
		t.Fatalf("新任务跟随了未修复的旧任务：state=%s", fresh.State)
	}
	if fresh.State != store.JobPending {
		t.Fatalf("新任务应独立进入 pending，实际 state=%s follows=%v", fresh.State, fresh.Follows)
	}
}

func TestRepairSameKeyKeepsOnePending(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("same.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo "$TOKEN"
`})
	first := e.planOne(e.pushReq("refs/heads/main", sha))
	second := e.planOne(e.pushReq("refs/heads/other", sha))
	leader := e.jobs(first.ID, 0)["check"]
	follower := e.jobs(second.ID, 0)["check"]
	if leader.State != store.JobPending || follower.Follows == nil || *follower.Follows != leader.ID {
		t.Fatalf("修复前 leader=%s follower=%s follows=%v", leader.State, follower.State, follower.Follows)
	}
	oldKey := "legacy-shared-key"
	for _, item := range []*cistore.Job{leader, follower} {
		item.Spec.SecretRefs = ""
		if len(item.Spec.Secrets) == 0 {
			item.Spec.Secrets = []string{"PROD"}
		}
		e.exec(`UPDATE jobs SET spec=$2, action_key=$3, vars_read_at=NULL WHERE id=$1`, item.ID, store.MustJSON(item.Spec), oldKey)
	}
	e.exec(`UPDATE jobs SET state='waiting', follows_job_id=$2 WHERE id=$1`, follower.ID, leader.ID)
	if err := e.p.RepairOpenSecrets(e.ctx); err != nil {
		t.Fatal(err)
	}
	leader = e.jobs(first.ID, 0)["check"]
	follower = e.jobs(second.ID, 0)["check"]
	if leader.Spec.SecretRefs != workflow.SecretRefsEffective || follower.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("修复后 refs = %q / %q", leader.Spec.SecretRefs, follower.Spec.SecretRefs)
	}
	if leader.ActionKey == nil || follower.ActionKey == nil || *leader.ActionKey != *follower.ActionKey {
		t.Fatalf("修复后 key 不同：%v / %v", leader.ActionKey, follower.ActionKey)
	}
	pending := 0
	for _, job := range []*cistore.Job{leader, follower} {
		if job.State == store.JobPending {
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("同 key 修复后应只留一个 pending：states=%s/%s follows=%v/%v", leader.State, follower.State, leader.Follows, follower.Follows)
	}
	waiting := leader
	if follower.State == store.JobWaiting {
		waiting = follower
	}
	if waiting.State != store.JobWaiting || waiting.Follows == nil {
		t.Fatalf("另一个任务应继续跟随：states=%s/%s follows=%v/%v", leader.State, follower.State, leader.Follows, follower.Follows)
	}
}

func TestRepairRejectsLegacyCacheForLiteralFollower(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("legacy-follow.yml"): `on: push
jobs:
  real:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: test "$TOKEN" = configured
  literal:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: test "$TOKEN" = configured
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	leader, literal := jobs["real"], jobs["literal"]
	oldKey := "legacy-v1-key"
	leader.Spec.SecretRefs = ""
	leader.Spec.Secrets = []string{"PROD"}
	literal.Spec.SecretRefs = ""
	literal.Spec.Secrets = nil
	e.exec(`UPDATE jobs SET spec=$2, action_key=$3, state='running', epoch=1, started_at=now() WHERE id=$1`, leader.ID, store.MustJSON(leader.Spec), oldKey)
	e.exec(`UPDATE jobs SET spec=$2, action_key=$3, state='waiting', follows_job_id=$4 WHERE id=$1`, literal.ID, store.MustJSON(literal.Spec), oldKey, leader.ID)
	var attemptID int64
	if err := e.db.QueryRow(e.ctx, `INSERT INTO attempts (job_id, epoch, runner_name, acquire_request_id) VALUES ($1,1,'r','req') RETURNING id`, leader.ID).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET current_attempt_id=$2 WHERE id=$1`, leader.ID, attemptID)
	if err := e.p.RepairOpenSecrets(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Tx(e.ctx, func(tx pgx.Tx) error {
		runs, err := cistore.LockRunsOfJob(e.ctx, tx, leader.ID)
		if err != nil {
			return err
		}
		locked, err := cistore.GetJob(e.ctx, tx, leader.ID, true)
		if err != nil {
			return err
		}
		return e.eng.FinishAttempt(e.ctx, tx, locked, engine.AttemptResult{Outcome: store.OutcomeSucceeded, Manifest: testManifest}, runs)
	}); err != nil {
		t.Fatal(err)
	}
	literal = e.jobs(run.ID, 0)["literal"]
	if literal.CachedFrom != nil || literal.State == store.JobSucceeded {
		t.Fatalf("空名单跟随者沿用了旧 key 的结果：state=%s cached_from=%v", literal.State, literal.CachedFrom)
	}
	if literal.State != store.JobPending {
		t.Fatalf("空名单跟随者应重新排队，实际 state=%s", literal.State)
	}
	if literal.ActionKey == nil || *literal.ActionKey == oldKey {
		t.Fatalf("跟随者仍使用旧 key：%v", literal.ActionKey)
	}
}

func TestRepairBlockedLeaderReleasesFollower(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'LABEL', 'web')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("blocked-follow.yml"): `on: push
jobs:
  real:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ secrets.PROD }}
      LABEL: ${{ vars.LABEL }}
    steps:
      - run: test "$TOKEN" = configured
  literal:
    runs-on: linux/arm64
    env:
      TOKEN: ${{ vars.EXAMPLE }}
    steps:
      - run: test "$TOKEN" = configured
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	leader, literal := jobs["real"], jobs["literal"]
	oldKey := "legacy-v1-key"
	leader.Spec.SecretRefs = ""
	leader.Spec.Secrets = []string{"PROD"}
	literal.Spec.SecretRefs = ""
	literal.Spec.Secrets = nil
	e.exec(`UPDATE jobs SET spec=$2, action_key=$3, vars_read_at=NULL, state='pending' WHERE id=$1`, leader.ID, store.MustJSON(leader.Spec), oldKey)
	e.exec(`UPDATE jobs SET spec=$2, action_key=$3, vars_read_at=NULL, state='waiting', follows_job_id=$4 WHERE id=$1`, literal.ID, store.MustJSON(literal.Spec), oldKey, leader.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.delete", "scope": e.repo.FullName(), "name": "LABEL",
	}))
	if err := e.db.Tx(e.ctx, func(tx pgx.Tx) error { return e.eng.AdvanceRun(e.ctx, tx, run.ID) }); err != nil {
		t.Fatal(err)
	}
	literal = e.jobs(run.ID, 0)["literal"]
	if literal.Follows != nil || literal.State != store.JobPending {
		t.Fatalf("推进后跟随者仍等待不能领取的旧任务：state=%s follows=%v", literal.State, literal.Follows)
	}
	e.exec(`UPDATE jobs SET state='waiting', follows_job_id=$2, action_key=$3 WHERE id=$1`, literal.ID, leader.ID, oldKey)
	if err := e.p.RepairOpenSecrets(e.ctx); err == nil {
		t.Fatal("配置历史应阻止旧任务写回名单")
	}
	leader = e.jobs(run.ID, 0)["real"]
	literal = e.jobs(run.ID, 0)["literal"]
	if !workflow.SecretsNeedRepair(leader.Spec) || leader.State != store.JobPending {
		t.Fatalf("leader state=%s repair=%v", leader.State, workflow.SecretsNeedRepair(leader.Spec))
	}
	if literal.Follows != nil {
		t.Fatalf("跟随者仍指向不能领取的旧任务：follows=%d state=%s", *literal.Follows, literal.State)
	}
	if literal.State != store.JobPending {
		t.Fatalf("跟随者应独立就绪，实际 state=%s", literal.State)
	}
}

func TestRepairRunningPublishRewritesRefs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("rel-running.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"]
	if got.State != store.JobRunning || got.Spec.SecretRefs != workflow.SecretRefsEffective || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) {
		t.Fatalf("续做中的发布名单 state=%s secrets=%v refs=%q", got.State, got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairStageBIgnoresEnvironmentCreate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-env.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("阶段 B 续做没有写回名单：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairStageBIgnoresShortCircuitVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-short.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    env:
      CHANNEL: ${{ 'stable' || vars.UNUSED }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if job.Spec.Env["CHANNEL"] != "stable" {
		t.Fatalf("展开 CHANNEL=%q", job.Spec.Env["CHANNEL"])
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'UNUSED', 'next')`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "UNUSED", "value": "next",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective || got.Env["CHANNEL"] != "stable" {
		t.Fatalf("短路未读取的变量挡住了写回：secrets=%v refs=%q env=%v", got.Secrets, got.SecretRefs, got.Env)
	}
}

func TestRepairStageBIgnoresDeletedBuildEnvironment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("buildenv", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	sha := e.commit(map[string]string{wf("rel-buildenv.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    environment: buildenv
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	jobs := e.jobs(run.ID, 0)
	build, publish := jobs["build"], jobs["publish"]
	e.exec(`UPDATE jobs SET state='succeeded', result_manifest=$2, finished_at=now(), follows_job_id=NULL WHERE id=$1`, build.ID, testManifest)
	publish.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, publish.ID, store.MustJSON(publish.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, publish.ID, run.ID, e.repo.ID)
	e.exec(`DELETE FROM environments WHERE owner_id=$1 AND name='buildenv'`, e.repo.OwnerID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.delete", "scope": testOwner + "/buildenv",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, publish.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("已完成构建的 environment 删除后发布名单没有写回：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesDeletedPublishEnvironment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	sha := e.commit(map[string]string{wf("rel-prod.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	publish := e.jobs(run.ID, 0)["publish"]
	publish.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=now(), state='running', started_at=now() WHERE id=$1`, publish.ID, store.MustJSON(publish.Spec))
	e.exec(`DELETE FROM environments WHERE owner_id=$1 AND name='prod'`, e.repo.OwnerID)
	if err := e.p.RepairJobSecrets(e.ctx, publish.ID); err == nil {
		t.Fatal("发布自己的 environment 删除后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("发布 environment 删除后名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairStageBIgnoresPublishDefaultDir(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-dir.yml"): `name: rel
on:
  push:
    tags: ["v*"]
defaults:
  run:
    working-directory: ${{ vars.BUILD_DIR }}
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if len(job.Spec.Steps) != 0 || !slices.Equal(job.Spec.Secrets, []string{"SITE"}) {
		t.Fatalf("发布展开 steps=%d secrets=%v", len(job.Spec.Steps), job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("发布 job 的默认工作目录挡住了写回：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesInheritedWorkingDirectoryVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("inherit-dir.yml"): `on: push
defaults:
  run:
    working-directory: ${{ vars.BUILD_DIR }}
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner, "name": "BUILD_DIR", "value": "out",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("步骤沿用的工作目录变量没有阻止写回")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("工作目录变量变化后名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairIgnoresOverriddenWorkingDirectoryVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("override-dir.yml"): `on: push
defaults:
  run:
    working-directory: ${{ vars.UNUSED }}
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        working-directory: .
        env:
          TOKEN: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner, "name": "UNUSED", "value": "x",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("被步骤覆盖的工作目录挡住了写回：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairStageBIgnoresComparedShortCircuitVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-cmp.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    env:
      CHANNEL: ${{ ('stable' || vars.UNUSED) == 'stable' && 'stable' || vars.OTHER }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if job.Spec.Env["CHANNEL"] != "stable" {
		t.Fatalf("展开 CHANNEL=%q", job.Spec.Env["CHANNEL"])
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective || got.Env["CHANNEL"] != "stable" {
		t.Fatalf("比较后未读取的变量挡住了写回：secrets=%v refs=%q env=%v", got.Secrets, got.SecretRefs, got.Env)
	}
}

func TestRepairStageBIgnoresChainedShortCircuitVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-chain.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    env:
      CHANNEL: ${{ 'stable' || vars.UNUSED || vars.OTHER }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if job.Spec.Env["CHANNEL"] != "stable" {
		t.Fatalf("展开 CHANNEL=%q", job.Spec.Env["CHANNEL"])
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("连续短路未读取的变量挡住了写回：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairIgnoresNeverRunStepVars(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("skip.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: false
        run: echo skip
        env:
          UNUSED: ${{ vars.UNUSED }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if len(job.Spec.Steps) != 1 || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("展开 steps=%d secrets=%v", len(job.Spec.Steps), job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner, "name": "UNUSED", "value": "x",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("固定跳过的步骤挡住了写回：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesConditionalStepVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'FLAG', 'yes')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("cond.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.FLAG == 'yes'
        run: echo maybe
        env:
          LABEL: ${{ vars.LABEL }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "FLAG", "value": "no",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("条件会读到的变量没有阻止写回")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("条件变量变化后名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairRefusesDynamicIndexVar(t *testing.T) {
	assertVarChangeBlocksRewrite(t, "index.yml", "github[vars.FLAG] == 'push'", "github[vars.FLAG] != 'push'", "event_name", "ref")
}

func TestRepairRefusesObjectPropertyVar(t *testing.T) {
	cond := "(fromJSON('{\"ok\":false}').ok || vars.FLAG)"
	assertVarChangeBlocksRewrite(t, "prop.yml", cond+" == 'yes'", cond+" != 'yes'", "yes", "no")
}

func TestRepairRefusesUppercaseVarsContext(t *testing.T) {
	assertVarChangeBlocksRewrite(t, "case.yml", "VARS.FLAG == 'yes'", "VARS.FLAG != 'yes'", "yes", "no")
}

func TestRepairStageBIgnoresConstantIndexVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-index.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    env:
      CHANNEL: ${{ fromJSON('["stable"]')[0] || vars.UNUSED }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if job.Spec.Env["CHANNEL"] != "stable" {
		t.Fatalf("展开 CHANNEL=%q", job.Spec.Env["CHANNEL"])
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if !slices.Equal(got.Secrets, []string{"SITE"}) || got.SecretRefs != workflow.SecretRefsEffective || got.Env["CHANNEL"] != "stable" {
		t.Fatalf("常量下标未读取的变量挡住了写回：secrets=%v refs=%q env=%v", got.Secrets, got.SecretRefs, got.Env)
	}
}

func assertVarChangeBlocksRewrite(t *testing.T, file, yes, no, initial, changed string) {
	t.Helper()
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'FLAG', $2), ('repo', $1, 'EXAMPLE', '${{ secrets.PROD }}')`, e.repo.ID, initial)
	sha := e.commit(map[string]string{wf(file): "on: push\njobs:\n  check:\n    runs-on: linux/arm64\n    cache: false\n    steps:\n      - if: '" + strings.ReplaceAll(yes, "'", "''") + "'\n        run: echo hi\n        env:\n          TOKEN: ${{ secrets.PROD }}\n      - if: '" + strings.ReplaceAll(no, "'", "''") + "'\n        run: echo hi\n        env:\n          TOKEN: ${{ vars.EXAMPLE }}\n"})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if job == nil || len(job.Spec.Steps) != 1 || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) || job.Spec.Steps[0].Env["TOKEN"] != "${{ secrets.PROD }}" {
		t.Fatalf("初始 job=%+v", job)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`UPDATE variables SET value=$3 WHERE scope_kind='repo' AND scope_id=$1 AND name=$2`, e.repo.ID, "FLAG", changed)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "FLAG", "value": changed,
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		got := e.jobs(run.ID, 0)["check"].Spec
		t.Fatalf("变量变化后仍写回：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("变量变化后名单被改写：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesEvaluatedShortCircuitVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-live.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    env:
      CHANNEL: ${{ '' || vars.ENABLE }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	if job.Spec.Env["CHANNEL"] != "yes" {
		t.Fatalf("展开 CHANNEL=%q", job.Spec.Env["CHANNEL"])
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "ENABLE", "value": "no",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("短路右侧真正读到的变量没有阻止写回")
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("读到变量的旧名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairRefusesMissingReadAtWhenVarsUsed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{})
	var envID int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM environments WHERE owner_id=$1 AND repo_id IS NULL AND name='prod'`, e.repo.OwnerID).Scan(&envID); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('environment', $1, 'ENABLE', 'yes')`, envID)
	sha := e.commit(map[string]string{wf("env-vars.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    environment: prod
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("规划名单 = %v", job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("缺少读取时间且用到变量时，environment 创建记录没有阻止写回")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("有歧义的旧名单被改写：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairOpenSecretsYieldsAfterFullBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha1 := e.commit(map[string]string{wf("yield.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo a
`})
	run1 := e.planOne(e.pushReq("refs/heads/main", sha1))
	sha2 := e.commit(map[string]string{wf("yield.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo b
`})
	run2 := e.planOne(e.pushReq("refs/heads/other", sha2))
	for _, job := range []*cistore.Job{e.jobs(run1.ID, 0)["check"], e.jobs(run2.ID, 0)["check"]} {
		job.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	}
	fresh := New(Deps{DB: e.db, GitHub: e.client, Engine: e.eng, Outbox: e.p.outbox, Hub: e.p.hub, Log: e.p.log, Git: gitread.New()})
	e.gh.SetFault("GET /repos/"+e.repo.FullName()+"/git/trees/"+sha1, fakegithub.Fault{Times: 20, Pause: func() {
		time.Sleep(3 * time.Second)
	}})
	e.gh.SetFault("GET /repos/"+e.repo.FullName()+"/git/trees/"+sha2, fakegithub.Fault{Times: 1, Status: 502})
	for range 4 {
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
		_ = fresh.RepairOpenSecrets(ctx)
		cancel()
	}
	got2 := e.jobs(run2.ID, 0)["check"].Spec
	if workflow.SecretsNeedRepair(got2) || !slices.Equal(got2.Secrets, []string{"PROD"}) || got2.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("整段时限仍超时后，已恢复的任务没有得到修复：secrets=%v refs=%q", got2.Secrets, got2.SecretRefs)
	}
	got1 := e.jobs(run1.ID, 0)["check"].Spec
	if !workflow.SecretsNeedRepair(got1) {
		t.Fatal("一直超时的任务被标成已修复")
	}
}

func TestRepairStageBIgnoresUnrelatedMatrixLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'AXIS', '[1]')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("rel-matrix.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  extra:
    runs-on: linux/arm64
    strategy:
      matrix:
        x: ${{ fromJSON(vars.AXIS) }}
        y: ${{ fromJSON(vars.AXIS) }}
    steps:
      - run: echo extra
  publish:
    needs: [build]
    environment: prod
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	publish := e.jobs(run.ID, 0)["publish"]
	publish.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, publish.ID, store.MustJSON(publish.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, publish.ID, run.ID, e.repo.ID)
	e.exec(`UPDATE variables SET value='[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]' WHERE scope_kind='repo' AND scope_id=$1 AND name='AXIS'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "AXIS", "value": "[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]",
	}))
	for range 2 {
		if err := e.p.RepairJobSecrets(e.ctx, publish.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := e.jobs(run.ID, 0)["publish"]
	if got.State != "running" || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("无关矩阵超限后发布名单没有写回：state=%s secrets=%v refs=%q", got.State, got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairIgnoresCollidingEnvironmentVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("demo", envOpts{})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'MODE', 'repo')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("scope.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      MODE: ${{ vars.MODE }}
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	var envID int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM environments WHERE owner_id=$1 AND repo_id IS NULL AND name='demo'`, e.repo.OwnerID).Scan(&envID); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('environment', $1, 'MODE', 'env')`, envID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner + "/demo", "name": "MODE", "value": "env",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.Env["MODE"] != "repo" || !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("同名 environment 的变量挡住了写回：env=%v secrets=%v refs=%q", got.Env, got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesCollidingRepoVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("demo", envOpts{})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'MODE', 'repo')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("scope-repo.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      MODE: ${{ vars.MODE }}
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`UPDATE variables SET value='changed' WHERE scope_kind='repo' AND scope_id=$1 AND name='MODE'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "MODE", "value": "changed",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("仓库变量变化后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) || got.Env["MODE"] != "repo" {
		t.Fatalf("仓库变量变化后名单被改写：refs=%q env=%v", got.SecretRefs, got.Env)
	}
}

func TestRepairIgnoresTypedEnvironmentVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("demo", envOpts{})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'MODE', 'yes')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("scope-typed.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.MODE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if len(job.Spec.Steps) != 1 || job.Spec.Steps[0].Env["TOKEN"] != "${{ secrets.PROD }}" {
		t.Fatalf("steps = %+v", job.Spec.Steps)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	var envID int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM environments WHERE owner_id=$1 AND repo_id IS NULL AND name='demo'`, e.repo.OwnerID).Scan(&envID); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner + "/demo", "scope_kind": "environment", "scope_id": envID, "name": "MODE", "value": "no",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if len(got.Steps) != 1 || !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("带类型的 environment 变量挡住了写回：steps=%+v secrets=%v refs=%q", got.Steps, got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesCollidingConditionVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("demo", envOpts{})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'MODE', 'yes')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("scope-if.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.MODE == 'yes'
        run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner + "/demo", "name": "MODE", "value": "no",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("标签无法区分且变量出现在条件里时仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("条件变量的旧名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairStageBIgnoresIndexedGitHubRef(t *testing.T) {
	t.Parallel()
	e, job := stageBChannelJob(t, `${{ github[format('ref')] || vars.CHANNEL }}`)
	e.exec(`UPDATE variables SET value='next' WHERE scope_kind='repo' AND scope_id=$1 AND name='CHANNEL'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "CHANNEL", "value": "next",
	}))
	for range 2 {
		if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := e.jobs(job.RunID, 0)["publish"]
	if got.State != "running" || got.Spec.Env["CHANNEL"] != "refs/tags/v1.0.0" || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("已知下标没有短路：state=%s channel=%q secrets=%v refs=%q", got.State, got.Spec.Env["CHANNEL"], got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairIgnoresSavedRefSkippedStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("skip-ref.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: github.ref == 'refs/heads/other'
        run: echo skip
        env:
          UNUSED: ${{ vars.UNUSED }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if len(job.Spec.Steps) != 1 || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("展开 steps=%d secrets=%v", len(job.Spec.Steps), job.Spec.Secrets)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner, "name": "UNUSED", "value": "x",
	}))
	for range 2 {
		if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := e.jobs(run.ID, 0)["check"]
	if got.State != "pending" || !slices.Equal(got.Spec.Secrets, []string{"PROD"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("已保存的 ref 排除的步骤挡住了写回：state=%s secrets=%v refs=%q", got.State, got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairRefusesSavedRefTakenStepVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("take-ref.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: github.ref == 'refs/heads/main'
        run: echo take
        env:
          UNUSED: ${{ vars.UNUSED }}
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if len(job.Spec.Steps) != 2 {
		t.Fatalf("展开 steps=%d", len(job.Spec.Steps))
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner, "name": "UNUSED", "value": "x",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("已保存的 ref 会执行的步骤没有阻止写回")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("会执行步骤的旧名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairStageBIgnoresGitHubRefShortCircuit(t *testing.T) {
	t.Parallel()
	e, job := stageBChannelJob(t, `${{ github.ref || vars.CHANNEL }}`)
	e.exec(`UPDATE variables SET value='next' WHERE scope_kind='repo' AND scope_id=$1 AND name='CHANNEL'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "CHANNEL", "value": "next",
	}))
	for range 2 {
		if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := e.jobs(job.RunID, 0)["publish"]
	if got.State != "running" || got.Spec.Env["CHANNEL"] != "refs/tags/v1.0.0" || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("已保存的 ref 没有短路：state=%s channel=%q secrets=%v refs=%q", got.State, got.Spec.Env["CHANNEL"], got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairStageBRepairsUnchangedChannel(t *testing.T) {
	t.Parallel()
	repairStageBChannel(t, `${{ vars.CHANNEL }}`, "stable")
}

func TestRepairStageBRefusesChangedChannel(t *testing.T) {
	t.Parallel()
	e, job := stageBChannelJob(t, `${{ vars.CHANNEL }}`)
	e.exec(`UPDATE variables SET value='next' WHERE scope_kind='repo' AND scope_id=$1 AND name='CHANNEL'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "CHANNEL", "value": "next",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("CHANNEL 变化后仍写回了名单")
	}
	got := e.jobs(job.RunID, 0)["publish"]
	if got.State != "running" || !workflow.SecretsNeedRepair(got.Spec) || got.Spec.Env["CHANNEL"] != "stable" {
		t.Fatalf("变量变化后名单被改写：state=%s refs=%q env=%v", got.State, got.Spec.SecretRefs, got.Spec.Env)
	}
}

func repairStageBChannel(t *testing.T, channel, want string) {
	t.Helper()
	e, job := stageBChannelJob(t, channel)
	for range 2 {
		if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := e.jobs(job.RunID, 0)["publish"]
	if got.State != "running" || got.Spec.Env["CHANNEL"] != want || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("阶段 B 没有写回名单：state=%s channel=%q secrets=%v refs=%q", got.State, got.Spec.Env["CHANNEL"], got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func stageBChannelJob(t *testing.T, channel string) (*testEnv, *cistore.Job) {
	t.Helper()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'CHANNEL', 'stable')`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "environment.upsert", "scope": testOwner, "name": "prod",
	}))
	sha := e.commit(map[string]string{wf("rel-channel.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    env:
      CHANNEL: ` + channel + `
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	job := e.jobs(run.ID, 0)["publish"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL, state='running', started_at=now() WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, commit_started_at) VALUES ($1,$2,$3,'tester/demo','v1.0.0', now())`, job.ID, run.ID, e.repo.ID)
	return e, job
}

func TestRepairStageBIgnoresKnownVarIndex(t *testing.T) {
	t.Parallel()
	e, job := stageBChannelJob(t, `${{ vars[format('OPTIONAL')] || 'stable' }}`)
	if job.Spec.Env["CHANNEL"] != "stable" {
		t.Fatalf("展开 CHANNEL = %q，期望 stable", job.Spec.Env["CHANNEL"])
	}
	e.exec(`UPDATE variables SET value='next' WHERE scope_kind='repo' AND scope_id=$1 AND name='CHANNEL'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "CHANNEL", "value": "next",
	}))
	for range 2 {
		if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := e.jobs(job.RunID, 0)["publish"]
	if got.State != "running" || got.Spec.Env["CHANNEL"] != "stable" || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("已知 vars 下标误触发全量变量依赖：state=%s channel=%q secrets=%v refs=%q", got.State, got.Spec.Env["CHANNEL"], got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairIgnoresDispatchBooleanFalseSkippedStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		inputs map[string]string
	}{
		{name: "explicit_false", inputs: map[string]string{"enabled": "false"}},
		{name: "default_false", inputs: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			sha := e.commit(map[string]string{wf("dispatch-bool.yml"): `on:
  workflow_dispatch:
    inputs:
      enabled:
        type: boolean
        default: false
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: inputs.enabled
        run: echo skip
        env:
          EXTRA: ${{ vars.EXTRA }}
`})
			req := &Request{
				Repo: e.repo, Event: workflow.EventWorkflowDispatch, Ref: "refs/heads/main", SHA: sha,
				Workflow: "dispatch-bool.yml", Inputs: tc.inputs, RequestID: "req-" + tc.name, SenderLogin: testOwner, Source: SourceDashboard,
			}
			run := e.planOne(req)
			job := e.jobs(run.ID, 0)["check"]
			if len(job.Spec.Steps) != 1 || !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
				t.Fatalf("steps=%d secrets=%v", len(job.Spec.Steps), job.Spec.Secrets)
			}
			job.Spec.SecretRefs = ""
			e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
			e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXTRA', 'v1')`, e.repo.ID)
			e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
				"op": "variable.set", "scope": e.repo.FullName(), "name": "EXTRA", "value": "v1",
			}))
			if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			got := e.jobs(run.ID, 0)["check"].Spec
			if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != workflow.SecretRefsEffective {
				t.Fatalf("布尔 false 跳过的步骤挡住了修复：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
			}
		})
	}
}

func TestRepairRefusesDispatchBooleanTrueTakenStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sha := e.commit(map[string]string{wf("dispatch-bool-true.yml"): `on:
  workflow_dispatch:
    inputs:
      enabled:
        type: boolean
        default: false
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - run: echo hi
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: inputs.enabled
        run: echo take
        env:
          EXTRA: ${{ vars.EXTRA }}
`})
	req := &Request{
		Repo: e.repo, Event: workflow.EventWorkflowDispatch, Ref: "refs/heads/main", SHA: sha,
		Workflow: "dispatch-bool-true.yml", Inputs: map[string]string{"enabled": "true"}, RequestID: "req-true", SenderLogin: testOwner, Source: SourceDashboard,
	}
	run := e.planOne(req)
	job := e.jobs(run.ID, 0)["check"]
	if len(job.Spec.Steps) != 2 {
		t.Fatalf("steps=%d", len(job.Spec.Steps))
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "EXTRA", "value": "v1",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("布尔 true 执行的步骤读取 EXTRA 变更后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("旧名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairStageBIgnoresPreJobVariableCreate(t *testing.T) {
	t.Parallel()
	e, job := stageBChannelJob(t, `${{ vars.CHANNEL }}`)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by, changed_at) VALUES ($1, $2, 'admin', now() - interval '1 hour')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "CHANNEL", "value": "stable",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	got := e.jobs(job.RunID, 0)["publish"]
	if got.State != "running" || got.Spec.Env["CHANNEL"] != "stable" || !slices.Equal(got.Spec.Secrets, []string{"SITE"}) || got.Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("创建前的变量记录挡住了无歧义阶段 B 恢复：state=%s channel=%q secrets=%v refs=%q", got.State, got.Spec.Env["CHANNEL"], got.Spec.Secrets, got.Spec.SecretRefs)
	}
}

func TestRepairIgnoresOtherMatrixVariantVars(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'MAC_ONLY', 'v1')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("matrix-var.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    strategy:
      matrix:
        os: [linux, darwin]
    env:
      MAC: ${{ matrix.os == 'darwin' && vars.MAC_ONLY || '' }}
      TOKEN: ${{ secrets.PROD }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	jobs := e.jobs(run.ID, 0)
	linuxJob := jobs["check{os=linux}"]
	darwinJob := jobs["check{os=darwin}"]
	for _, j := range []*cistore.Job{linuxJob, darwinJob} {
		j.Spec.SecretRefs = ""
		e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, j.ID, store.MustJSON(j.Spec))
	}
	e.exec(`UPDATE variables SET value='v2' WHERE scope_kind='repo' AND scope_id=$1 AND name='MAC_ONLY'`, e.repo.ID)
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "name": "MAC_ONLY", "value": "v2",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, linuxJob.ID); err != nil {
		t.Fatalf("其他矩阵变体读到的变量不应挡住 linux 变体：%v", err)
	}
	if err := e.p.RepairJobSecrets(e.ctx, darwinJob.ID); err == nil {
		t.Fatal("darwin 变体读到的变量变化后仍写回了名单")
	}
	jobs = e.jobs(run.ID, 0)
	if jobs["check{os=linux}"].Spec.SecretRefs != workflow.SecretRefsEffective {
		t.Fatalf("linux 变体未修复：refs=%q", jobs["check{os=linux}"].Spec.SecretRefs)
	}
	if !workflow.SecretsNeedRepair(jobs["check{os=darwin}"].Spec) {
		t.Fatalf("darwin 变体不应修复：refs=%q", jobs["check{os=darwin}"].Spec.SecretRefs)
	}
}

func TestRepairRefusesCollidingTernarySecretVar(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("demo", envOpts{})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'MODE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("scope-ternary.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    env:
      TOKEN: ${{ vars.MODE == 'yes' && secrets.PROD || vars.EXAMPLE }}
    steps:
      - run: echo hi
`})
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2, vars_read_at=NULL WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": testOwner + "/demo", "name": "MODE", "value": "no",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("env 中三元表达式选择 secret 的变量在标签碰撞时仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("旧名单被改写：refs=%q", got.SecretRefs)
	}
}

func TestRepairRefusesInFlightVarTxStartedBeforePlan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'ENABLE', 'yes')`, e.repo.ID)
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, e.repo.ID, "${{ secrets.PROD }}")
	sha := e.commit(map[string]string{wf("mvcc-var.yml"): `on: push
jobs:
  check:
    runs-on: linux/arm64
    cache: false
    steps:
      - if: vars.ENABLE == 'yes'
        run: echo real
        env:
          TOKEN: ${{ secrets.PROD }}
      - if: vars.ENABLE != 'yes'
        run: echo real
        env:
          TOKEN: ${{ vars.EXAMPLE }}
`})
	tx1, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx1.Rollback(e.ctx) }()
	if _, err := tx1.Exec(e.ctx, `UPDATE variables SET value='no' WHERE scope_kind='repo' AND scope_id=$1 AND name='ENABLE'`, e.repo.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordConfigChange(e.ctx, tx1, e.repo.OwnerID, "admin", "variable.set", map[string]any{
		"scope": e.repo.FullName(), "scope_kind": string(store.ScopeRepo), "scope_id": e.repo.ID, "name": "ENABLE", "value": "no",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	run := e.planOne(e.pushReq("refs/heads/main", sha))
	job := e.jobs(run.ID, 0)["check"]
	if !slices.Equal(job.Spec.Secrets, []string{"PROD"}) {
		t.Fatalf("规划未读到旧值 ENABLE=yes：secrets=%v", job.Spec.Secrets)
	}
	if err := tx1.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	var changedAt, varsReadAt time.Time
	if err := e.db.QueryRow(e.ctx, `SELECT changed_at FROM config_versions WHERE owner_id=$1 AND change->>'name'='ENABLE' ORDER BY version DESC LIMIT 1`, e.repo.OwnerID).Scan(&changedAt); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(e.ctx, `SELECT vars_read_at FROM jobs WHERE id=$1`, job.ID).Scan(&varsReadAt); err != nil {
		t.Fatal(err)
	}
	if !changedAt.Before(varsReadAt) {
		t.Fatalf("期望制造 changed_at < vars_read_at 倒挂：changed_at=%s vars_read_at=%s", changedAt, varsReadAt)
	}
	job.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))
	if err := e.p.RepairJobSecrets(e.ctx, job.ID); err == nil {
		t.Fatal("规划快照时未提交、随后提交的变量变更漏网，仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["check"].Spec
	if !slices.Equal(got.Secrets, []string{"PROD"}) || got.SecretRefs != "" {
		t.Fatalf("旧名单被改写：secrets=%v refs=%q", got.Secrets, got.SecretRefs)
	}
}

func TestRepairRefusesReleaseFetchMatrixVarChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addEnvironment("prod", envOpts{refPolicy: []string{"refs/tags/v*"}})
	e.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'REL_OS', 'linux')`, e.repo.ID)
	sha := e.commit(map[string]string{wf("rel-fetch-matrix.yml"): `name: rel
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: linux/arm64
    strategy:
      matrix:
        os: [linux, darwin]
    steps:
      - run: mkdir -p dist && echo x > dist/app
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: prod
    fetch:
      - from: build.bin
        to: out
        matrix:
          os: ${{ vars.REL_OS }}
    release:
      assets:
        - from: build.bin
          name: app
      uploads:
        - name: site
          url: https://example.com/api/releases
          token: ${{ secrets.SITE }}
`})
	run := e.planOne(e.pushReq("refs/tags/v1.0.0", sha))
	publish := e.jobs(run.ID, 0)["publish"]
	publish.Spec.SecretRefs = ""
	e.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, publish.ID, store.MustJSON(publish.Spec))
	e.exec(`INSERT INTO config_versions (owner_id, change, changed_by) VALUES ($1, $2, 'admin')`, e.repo.OwnerID, store.MustJSON(map[string]any{
		"op": "variable.set", "scope": e.repo.FullName(), "scope_kind": string(store.ScopeRepo), "scope_id": e.repo.ID, "name": "REL_OS", "value": "darwin",
	}))
	if err := e.p.RepairJobSecrets(e.ctx, publish.ID); err == nil {
		t.Fatal("release job 的 fetch.matrix 引用的变量变更后仍写回了名单")
	}
	got := e.jobs(run.ID, 0)["publish"].Spec
	if got.SecretRefs != "" || !workflow.SecretsNeedRepair(got) {
		t.Fatalf("旧名单被改写：refs=%q", got.SecretRefs)
	}
}
