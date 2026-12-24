package runnerapi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gitref"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/planner"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestService_FetchSecrets_legacyOverrideLiteral(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	fake := fakegithub.New("tester")
	t.Cleanup(fake.Close)
	client := &gh.Client{AppID: fake.AppID, Key: testRSAKey(t), APIURL: fake.URL, UploadURL: fake.URL}
	var p *planner.Planner
	h := newHarness(t, func(o *harnessOpts) {
		o.github = client
		o.repairOpen = func(ctx context.Context) error { return p.RepairOpenSecrets(ctx) }
		o.repairJob = func(ctx context.Context, id int64) error { return p.RepairJobSecrets(ctx, id) }
	})
	p = planner.New(planner.Deps{DB: h.db, GitHub: client, Engine: h.eng, Outbox: outbox.NewWriter(true), Hub: notify.NewHub(), Log: h.svc.log})

	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v：%v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(dir, ".kiln", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := `on: push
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
`
	if err := os.WriteFile(filepath.Join(dir, ".kiln", "workflows", "legacy.yml"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "c")
	sha := git("rev-parse", "HEAD")

	repoID := h.addRepo(func(o *repoOpts) { o.name = "demo" })
	repo, err := store.GetRepo(t.Context(), h.db, repoID)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddRepo(&fakegithub.Repo{ID: repo.ID, Owner: repo.Owner, Name: repo.Name, Dir: dir, Private: true, Installation: repo.InstallationID, DefaultBranch: "main"})
	h.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, repoID, "${{ secrets.PROD }}")

	ids, err := p.PlanEvent(t.Context(), &planner.Request{
		Repo: repo, Event: "push", Ref: "refs/heads/main", SHA: sha, Before: gitref.ZeroSHA, SenderLogin: "tester", Source: planner.SourceWebhook,
	})
	if err != nil || len(ids) != 1 {
		t.Fatalf("PlanEvent：%v %v", ids, err)
	}
	jobs, err := cistore.RerunJobs(t.Context(), h.db, ids[0], 0, false)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs：%v %v", jobs, err)
	}
	job := jobs[0]
	if job.Spec.Env["EXAMPLE"] != "${{ secrets.PROD }}" || job.Spec.Env["TOKEN"] != "local" {
		t.Fatalf("env = %v", job.Spec.Env)
	}
	job.Spec.Secrets = []string{"PROD"}
	job.Spec.SecretRefs = ""
	h.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))

	r := h.enrollRunner(func(o *runnerOpts) { o.executors = []string{"host"} })
	got := r.mustAcquire(1, 1)[0]
	if len(got.SecretNames) != 0 {
		t.Fatalf("旧任务仍要求 secret：%v", got.SecretNames)
	}
	if got.Env["EXAMPLE"] != "${{ secrets.PROD }}" {
		t.Fatalf("变量文本被改写：%q", got.Env["EXAMPLE"])
	}
	resp, err := h.client.FetchSecrets(t.Context(), withAuth(r.token, &runnerv1.FetchSecretsRequest{Ref: got.Ref}))
	if err != nil {
		t.Fatalf("FetchSecrets：%v", err)
	}
	if len(resp.Msg.Secrets) != 0 {
		t.Fatalf("FetchSecrets = %v", resp.Msg.Secrets)
	}
}

func TestService_Acquire_repairFailureKeepsSecretList(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	fake := fakegithub.New("tester")
	t.Cleanup(fake.Close)
	client := &gh.Client{AppID: fake.AppID, Key: testRSAKey(t), APIURL: fake.URL, UploadURL: fake.URL}
	var p *planner.Planner
	failRepair := true
	h := newHarness(t, func(o *harnessOpts) {
		o.github = client
		o.repairOpen = func(ctx context.Context) error {
			if failRepair {
				return context.DeadlineExceeded
			}
			return p.RepairOpenSecrets(ctx)
		}
		o.repairJob = func(ctx context.Context, id int64) error { return p.RepairJobSecrets(ctx, id) }
	})
	p = planner.New(planner.Deps{DB: h.db, GitHub: client, Engine: h.eng, Outbox: outbox.NewWriter(true), Hub: notify.NewHub(), Log: h.svc.log})

	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v：%v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(dir, ".kiln", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := `on: push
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
`
	if err := os.WriteFile(filepath.Join(dir, ".kiln", "workflows", "legacy.yml"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "c")
	sha := git("rev-parse", "HEAD")

	repoID := h.addRepo(func(o *repoOpts) { o.name = "demo" })
	repo, err := store.GetRepo(t.Context(), h.db, repoID)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddRepo(&fakegithub.Repo{ID: repo.ID, Owner: repo.Owner, Name: repo.Name, Dir: dir, Private: true, Installation: repo.InstallationID, DefaultBranch: "main"})
	h.exec(`INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('repo', $1, 'EXAMPLE', $2)`, repoID, "${{ secrets.PROD }}")
	h.setSecret(store.ScopeRepo, repoID, "PROD", "configured")

	ids, err := p.PlanEvent(t.Context(), &planner.Request{
		Repo: repo, Event: "push", Ref: "refs/heads/main", SHA: sha, Before: gitref.ZeroSHA, SenderLogin: "tester", Source: planner.SourceWebhook,
	})
	if err != nil || len(ids) != 1 {
		t.Fatalf("PlanEvent：%v %v", ids, err)
	}
	jobs, err := cistore.RerunJobs(t.Context(), h.db, ids[0], 0, false)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs：%v %v", jobs, err)
	}
	job := jobs[0]
	job.Spec.Secrets = []string{"PROD"}
	job.Spec.SecretRefs = ""
	h.exec(`UPDATE jobs SET spec=$2 WHERE id=$1`, job.ID, store.MustJSON(job.Spec))

	r := h.enrollRunner(func(o *runnerOpts) { o.executors = []string{"host"} })
	resp, err := r.acquire(1)
	if err != nil {
		t.Fatalf("Acquire：%v", err)
	}
	if len(resp.Jobs) != 0 {
		t.Fatalf("修复失败后仍领取：SecretNames=%v", resp.Jobs[0].SecretNames)
	}

	failRepair = false
	got := r.mustAcquire(1, 1)[0]
	if len(got.SecretNames) != 0 {
		t.Fatalf("修复后仍要求 secret：%v", got.SecretNames)
	}
	sec, err := h.client.FetchSecrets(t.Context(), withAuth(r.token, &runnerv1.FetchSecretsRequest{Ref: got.Ref}))
	if err != nil {
		t.Fatalf("FetchSecrets：%v", err)
	}
	if len(sec.Msg.Secrets) != 0 {
		t.Fatalf("FetchSecrets = %v", sec.Msg.Secrets)
	}
}
