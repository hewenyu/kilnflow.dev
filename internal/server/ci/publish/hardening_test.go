package publish

import (
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/npm"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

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
