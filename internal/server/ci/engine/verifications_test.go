package engine

import (
	"fmt"
	"slices"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// prRun 插入 PR pr 在 head 上的一个 pull_request run（base 为 base，当前运行为 rerun），返回 run ID。
func (e *env) prRun(pr int, head, base, file, name string, state store.RunState, rerun int) int64 {
	e.t.Helper()
	var id int64
	if err := e.db.QueryRow(e.ctx, `INSERT INTO runs (repo_id, workflow, workflow_name, event, ref, sha, source, dedupe_key, pr_number, state,
		github_ctx, current_rerun) VALUES ($1,$2,$3,'pull_request',$4,$5,'webhook',$6,$7,$8,jsonb_build_object('base_ref', $9::text),$10) RETURNING id`,
		testRepoID, file, name, fmt.Sprintf("refs/pull/%d/head", pr), head, fmt.Sprintf("test:%d", e.seq.Add(1)), pr, state, base, rerun).Scan(&id); err != nil {
		e.t.Fatalf("插入 run：%v", err)
	}
	return id
}

// prJob 插入 run 第 rerun 次运行中的一个 job，attemptClass 不为空时带一个错误分类为它的 attempt，返回 job ID。
func (e *env) prJob(runID int64, rerun int, name string, state store.JobState, reason, attemptClass string) int64 {
	e.t.Helper()
	var id int64
	if err := e.db.QueryRow(e.ctx, `INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, reason)
		VALUES ('normal',$1,$2,$3,$3,$3,'{}','linux/amd64','host',$4,nullif($5,'')) RETURNING id`, runID, rerun, name, state, reason).Scan(&id); err != nil {
		e.t.Fatalf("插入 job：%v", err)
	}
	if attemptClass != "" {
		var aid int64
		if err := e.db.QueryRow(e.ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, error_class) VALUES ($1,1,$2,'req',$3) RETURNING id`,
			id, e.runnerID, attemptClass).Scan(&aid); err != nil {
			e.t.Fatalf("插入 attempt：%v", err)
		}
		e.exec(`UPDATE jobs SET current_attempt_id=$2 WHERE id=$1`, id, aid)
	}
	return id
}

// TestPRVerifications：只返回 PR head 针对 baseRef 的 pull_request run；来源是 workflow 文件名去掉扩展名，不是内建验证；
// withJobs 时带上当前这次运行的 job。
func TestPRVerifications(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const head = "h1"
	ci := e.prRun(7, head, "main", "ci.yml", "CI", store.RunSucceeded, 1)
	e.prJob(ci, 0, "old", store.JobFailed, "", "")
	e.prJob(ci, 1, "build", store.JobSucceeded, "", "")
	e.prJob(ci, 1, "test", store.JobSkipped, "", "")
	review := e.prRun(7, head, "main", "ai-review.yaml", "fake", store.RunActive, 0)
	e.prRun(7, head, "release", "ci.yml", "CI", store.RunSucceeded, 0) // 其他 base
	e.prRun(7, "h0", "main", "ci.yml", "CI", store.RunSucceeded, 0)    // 其他 head
	e.prRun(8, head, "main", "ci.yml", "CI", store.RunSucceeded, 0)    // 其他 PR
	e.exec(`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, pr_number, state)
		VALUES ($1,'ci.yml','push','refs/heads/x',$2,'webhook','push-run',7,'succeeded')`, testRepoID, head)

	got, err := PRVerifications(e.ctx, e.db, testRepoID, 7, head, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.Verification{
		{ID: ci, Name: "CI", Source: "ci", State: string(store.RunSucceeded), Jobs: []store.VerificationJob{
			{Name: "build", State: string(store.JobSucceeded)}, {Name: "test", State: string(store.JobSkipped)},
		}},
		{ID: review, Name: "fake", Source: "ai-review", State: string(store.RunActive)},
	}
	if !slices.EqualFunc(got, want, func(a, b store.Verification) bool {
		return a.ID == b.ID && a.Name == b.Name && a.Source == b.Source && a.State == b.State && !a.Builtin && slices.Equal(a.Jobs, b.Jobs)
	}) {
		t.Fatalf("PRVerifications = %+v，期望 %+v", got, want)
	}
	got, err = PRVerifications(e.ctx, e.db, testRepoID, 7, head, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Jobs != nil {
		t.Fatalf("不要求 job 时不应读取 job：%+v", got)
	}
}
