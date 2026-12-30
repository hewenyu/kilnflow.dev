package web

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// TestJobRerunForReusesSiblingsWithoutDB 验证当前 rerun 的 jobRerunFor 直接复用已加载的 siblings，不访问数据库。
func TestJobRerunForReusesSiblingsWithoutDB(t *testing.T) {
	t.Parallel()
	d := &Dashboard{} // db 为 nil，若再次查询 RerunJobs 会立即 panic
	run := &cistore.Run{ID: 7, CurrentRerun: 1, State: store.RunFailed}
	j1 := &cistore.Job{ID: 10, RunID: 7, Rerun: 1, DisplayName: "build", State: store.JobSucceeded}
	j2 := &cistore.Job{ID: 11, RunID: 7, Rerun: 1, DisplayName: "test", State: store.JobFailed, Needs: []int64{10}}
	j3 := &cistore.Job{ID: 12, RunID: 7, Rerun: 1, DisplayName: "lint", State: store.JobSucceeded}

	got, err := d.jobRerunFor(t.Context(), j1, run, []*cistore.Job{j1, j2, j3})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Latest || !got.Force || !slices.Equal(got.Downstream, []string{"test"}) || got.Kept != 1 {
		t.Errorf("jobRerunFor = %+v", got)
	}
}

// TestPageJob_RerunInfoLatestAndHistorical 验证 jobPageData 复用同一次运行的 siblings 计算重跑说明
// （不重复调用 cistore.RerunJobs），同时查看历史 rerun 中的 job 时仍正确指向最新一次运行中的同名 job。
func TestPageJob_RerunInfoLatestAndHistorical(t *testing.T) {
	t.Parallel()
	e := newWebEnv(t)
	run := e.addRun(runOpts{state: store.RunFailed, rerun: 1})
	oldBuild := e.addJob(jobOpts{runID: run, rerun: 0, key: "build", state: store.JobSucceeded})
	oldTest := e.addJob(jobOpts{runID: run, rerun: 0, key: "test", state: store.JobFailed, needs: []int64{oldBuild}})

	newBuild := e.addJob(jobOpts{runID: run, rerun: 1, key: "build", state: store.JobSucceeded})
	newLint := e.addJob(jobOpts{runID: run, rerun: 1, key: "lint", state: store.JobSucceeded})
	newTest := e.addJob(jobOpts{runID: run, rerun: 1, key: "test", state: store.JobFailed, needs: []int64{newBuild}})

	// 最新一次运行中的 job：复用 siblings 计算重跑影响与同运行 job 列表
	w := e.get(e.bob, fmt.Sprintf("/jobs/%d", newBuild))
	wantStatus(t, "最新 rerun 中的 job", w, http.StatusOK)
	p := pageData[jobData](t, w.Body.String())
	if p.Rerun == nil || !p.Rerun.Latest || !p.Rerun.Force || !slices.Equal(p.Rerun.Downstream, []string{"test"}) || p.Rerun.Kept != 1 {
		t.Errorf("最新 job 重跑说明异常：%+v", p.Rerun)
	}
	var gotIDs []int64
	for _, j := range p.Jobs {
		gotIDs = append(gotIDs, j.ID)
	}
	if !slices.Equal(gotIDs, []int64{newBuild, newLint, newTest}) {
		t.Errorf("最新 rerun job 列表 = %v，应为 %v", gotIDs, []int64{newBuild, newLint, newTest})
	}

	// 历史运行中的 job：不能直接重跑，指向最新一次运行中的同名 job；左侧列表仍是历史 rerun 的 job
	w = e.get(e.bob, fmt.Sprintf("/jobs/%d", oldTest))
	wantStatus(t, "历史 rerun 中的 job", w, http.StatusOK)
	p = pageData[jobData](t, w.Body.String())
	if p.Rerun == nil || p.Rerun.Latest || p.Rerun.LatestID != newTest {
		t.Errorf("历史 job 重跑说明应指向最新 job #%d：%+v", newTest, p.Rerun)
	}
	gotIDs = nil
	for _, j := range p.Jobs {
		gotIDs = append(gotIDs, j.ID)
	}
	if !slices.Equal(gotIDs, []int64{oldBuild, oldTest}) {
		t.Errorf("历史 rerun job 列表 = %v，应为 %v", gotIDs, []int64{oldBuild, oldTest})
	}
}
