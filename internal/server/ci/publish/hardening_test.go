package publish

import (
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/npm"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestPublishRechecksAuthorizationBeforePrepare(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.exec(`INSERT INTO environments (owner_id, repo_id, name, ref_policy) VALUES ($1, $2, 'release', '["refs/tags/v*"]')`, ownerID, srcRepoID)
	r := e.tagRun("v1.2.0")
	// 故意不创建上游产物：授权校验前置到阶段 0 之前，应在读取上游与构建 asset 之前直接失败。
	id := e.publishJob(r, ghRelease(), func(s *workflow.Spec) { s.Environment = "release" })
	e.exec(`DELETE FROM environments WHERE owner_id=$1 AND repo_id=$2 AND name='release'`, ownerID, srcRepoID)

	e.publish()
	e.wantJob(id, store.JobFailed, "environment release 不存在")
	var stage string
	if err := e.db.QueryRow(t.Context(), `SELECT stage FROM releases WHERE job_id=$1`, id).Scan(&stage); err != nil {
		t.Fatal(err)
	}
	if stage != stagePrepare {
		t.Fatalf("授权失败应停在 prepare 阶段，实际 %q", stage)
	}
	if n := len(e.fake.Requests()); n != 0 {
		t.Fatalf("授权失败不应访问 GitHub，实际 %d 个请求", n)
	}
}

func TestUploadLatestScopedBySourceRepo(t *testing.T) {
	t.Parallel()
	e := newUploadEnv(t)

	otherRun := e.tagRun("v9.0.0")
	e.builds(otherRun)
	otherJobID := e.uploadJob(otherRun, e.uploadRelease(func(rel *workflow.Release) { rel.GitHub = nil }))
	e.publish()
	e.wantJob(otherJobID, "succeeded", "")
	e.exec(`UPDATE releases SET source_repo_id=$1 WHERE job_id=$2`, targetRepoID, otherJobID)

	srcRun := e.tagRun("v1.0.0")
	e.builds(srcRun)
	srcJobID := e.uploadJob(srcRun, e.uploadRelease(func(rel *workflow.Release) { rel.GitHub = nil }))
	e.publish()
	e.wantJob(srcJobID, "succeeded", "")

	latest, err := e.w.uploadLatest(t.Context(), srcRepoID, e.site.URL, "v1.0.0", false)
	if err != nil {
		t.Fatal(err)
	}
	if !latest {
		t.Fatal("其他仓库的 v9.0.0 不应阻止当前仓库的 v1.0.0 成为 latest")
	}
}

func TestExistingDistTagPrefersLatest(t *testing.T) {
	t.Parallel()
	doc := &npm.Packument{
		DistTags: map[string]string{
			"canary": "1.2.3",
			"latest": "1.2.3",
			"next":   "2.0.0-rc.1",
		},
	}
	if got := existingDistTag("1.2.3", doc); got != "latest" {
		t.Fatalf("existingDistTag = %q，预期 latest", got)
	}
	if got := existingDistTag("2.0.0-rc.1", doc); got != "next" {
		t.Fatalf("existingDistTag = %q，预期 next", got)
	}
	if got := existingDistTag("0.1.0", doc); got != "" {
		t.Fatalf("existingDistTag = %q，预期空字符串", got)
	}
}
