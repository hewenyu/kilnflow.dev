package planner

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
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
