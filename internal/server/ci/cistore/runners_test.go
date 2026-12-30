package cistore

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestListCIRunners(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	mustExec(t, db, `INSERT INTO runners (id, name, kind, public_key, version, state, drain, last_seen_at) VALUES
		(1, 'mac-mini', 'ci', '\x00', 'v0.1.0', 'active', false, '2026-10-01T00:00:00Z'),
		(2, 'builder', 'ci', '\x00', 'v0.2.0', 'revoked', true, NULL)`)
	mustExec(t, db, `INSERT INTO ci_runners (runner_id, pool, platforms, executors, capabilities, capacity) VALUES
		(1, 'default', '{darwin/arm64}', '{host,tart}', '{"host_fingerprint":{"os":"darwin","arch":"arm64"}}', '{"max_jobs":3}'),
		(2, 'linux', '{linux/amd64,linux/arm64}', '{oci}', '{}', NULL)`)

	t.Run("字段完整读出", func(t *testing.T) {
		t.Parallel()
		got, err := ListCIRunners(t.Context(), db, store.RunnerFilter{ID: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("ListCIRunners = %d 台，应为 1 台", len(got))
		}
		seen := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		got[0].LastSeen = &seen
		want := &CIRunner{
			ID: 1, Name: "mac-mini", Kind: store.RunnerKindCI, Version: "v0.1.0", State: store.RunnerActive, LastSeen: &seen,
			Pool: "default", Platforms: []string{"darwin/arm64"}, Executors: []string{"host", "tart"},
			HostFingerprint: map[string]string{"os": "darwin", "arch": "arm64"},
			Capacity:        &store.RunnerCapacity{MaxJobs: 3},
		}
		if !reflect.DeepEqual(got[0], want) {
			t.Errorf("ListCIRunners = %+v，应为 %+v", got[0], want)
		}
	})

	t.Run("没有指纹和容量", func(t *testing.T) {
		t.Parallel()
		got, err := ListCIRunners(t.Context(), db, store.RunnerFilter{Name: "builder"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].HostFingerprint != nil || got[0].Capacity != nil || got[0].Pool != "linux" {
			t.Fatalf("ListCIRunners = %+v", got)
		}
	})

	t.Run("只列出 CI Runner，忽略 Kind 条件", func(t *testing.T) {
		t.Parallel()
		got, err := ListCIRunners(t.Context(), db, store.RunnerFilter{Kind: "other"})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range got {
			names = append(names, r.Name)
		}
		if want := []string{"builder", "mac-mini"}; !slices.Equal(names, want) {
			t.Fatalf("ListCIRunners = %v，应为 %v", names, want)
		}
	})

	t.Run("隐藏已归档临时 Runner 并读出 Ephemeral 与 Spot", func(t *testing.T) {
		t.Parallel()
		db2 := newDB(t)
		mustExec(t, db2, `INSERT INTO runners (id, name, kind, public_key, version, state) VALUES
			(1, 'perm-1', 'ci', '\x00', 'v1', 'active'),
			(2, 'spot-1', 'ci', '\x00', 'v1', 'active'),
			(3, 'spot-archived', 'ci', '\x00', 'v1', 'revoked')`)
		mustExec(t, db2, `INSERT INTO ci_runners (runner_id, pool, platforms, executors, ephemeral, spot, archived_at) VALUES
			(1, 'default', '{linux/amd64}', '{host}', false, false, NULL),
			(2, 'default', '{linux/amd64}', '{host}', true, true, NULL),
			(3, 'default', '{linux/amd64}', '{host}', true, true, now())`)

		got, err := ListCIRunners(t.Context(), db2, store.RunnerFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Name != "perm-1" || got[1].Name != "spot-1" {
			t.Fatalf("默认列表应排除已归档临时 Runner：%+v", got)
		}
		if got[0].Ephemeral || got[0].Spot || !got[1].Ephemeral || !got[1].Spot {
			t.Errorf("Ephemeral/Spot 字段不对：perm=%+v spot=%+v", got[0], got[1])
		}
		byName, err := ListCIRunners(t.Context(), db2, store.RunnerFilter{Name: "spot-archived"})
		if err != nil || len(byName) != 1 || byName[0].ArchivedAt == nil {
			t.Errorf("按名称显式查询仍应能找到已归档 Runner：%+v %v", byName, err)
		}
	})
}

func TestRunningJobs(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	insertRepo(t, db, 10, 1, 100, "alice", "app")
	named := insertRun(t, db, runFixture{repoID: 10, workflow: "ci.yml", name: "CI"})
	unnamed := insertRun(t, db, runFixture{repoID: 10, workflow: "release.yml"})
	r1, r2, r3 := insertRunner(t, db, "r1"), insertRunner(t, db, "r2"), insertRunner(t, db, "r3")

	// r1 上两个正在执行的 job：较早开始的排在前面
	late := insertJob(t, db, jobFixture{runID: &named, key: "late", name: "test", state: store.JobRunning, started: new("now() - interval '1 minute'")})
	startAttempt(t, db, late, r1, "1 minute")
	early := insertJob(t, db, jobFixture{runID: &unnamed, key: "early", name: "build", state: store.JobRunning})
	startAttempt(t, db, early, r1, "10 minutes") // jobs.started_at 为空时用 attempt 的开始时间
	// 已经结束的 job 不算
	done := insertJob(t, db, jobFixture{runID: &named, key: "done", state: store.JobSucceeded})
	startAttempt(t, db, done, r1, "20 minutes")
	// 第一次 attempt 在 r1 上、重新领取后在 r2 上执行：只属于 r2
	moved := insertJob(t, db, jobFixture{runID: &named, key: "moved", name: "lint", state: store.JobRunning})
	startAttempt(t, db, moved, r1, "30 minutes")
	startAttempt(t, db, moved, r2, "2 minutes")
	// 排队中的 job 没有当前 attempt
	insertJob(t, db, jobFixture{runID: &named, key: "queued", state: store.JobPending})

	cases := []struct {
		name    string
		runners []int64
		want    []int64
	}{
		{"一台 Runner", []int64{r1}, []int64{early, late}},
		{"重新领取后只属于新的 Runner", []int64{r2}, []int64{moved}},
		{"多台 Runner 按开始时间合并排序", []int64{r1, r2}, []int64{early, moved, late}},
		{"空闲的 Runner", []int64{r3}, nil},
		{"空列表", []int64{}, nil},
		{"nil", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got, err := RunningJobs(t.Context(), db, c.runners)
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for _, j := range got {
				ids = append(ids, j.JobID)
			}
			if !slices.Equal(ids, c.want) {
				t.Fatalf("RunningJobs(%v) = %v，应为 %v", c.runners, ids, c.want)
			}
		})
	}

	t.Run("字段", func(t *testing.T) {
		t.Parallel()
		got, err := RunningJobs(t.Context(), db, []int64{r1})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("RunningJobs = %+v", got)
		}
		e, l := got[0], got[1]
		// workflow 没有 name 时用文件名
		if e.RunnerID != r1 || e.Name != "build" || e.RunID != unnamed || e.Workflow != "release.yml" || e.Repo != "alice/app" {
			t.Errorf("early = %+v", e)
		}
		if l.Name != "test" || l.RunID != named || l.Workflow != "CI" {
			t.Errorf("late = %+v", l)
		}
		if d := time.Since(e.Started); d < 9*time.Minute || d > 11*time.Minute {
			t.Errorf("jobs.started_at 为空时应取 attempt 的开始时间（约 10 分钟前），实际 %v 前", d)
		}
	})
}

func TestQueryCIRunners(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	mustExec(t, db, `INSERT INTO runners (id, name, kind, public_key, version, state) VALUES
		(1, 'arm-1', 'ci', '\x00', 'v1', 'active'),
		(2, 'linux-1', 'ci', '\x00', 'v1', 'active'),
		(3, 'linux-empty', 'ci', '\x00', 'v1', 'active'),
		(4, 'linux-archived', 'ci', '\x00', 'v1', 'revoked')`)
	mustExec(t, db, `INSERT INTO ci_runners (runner_id, pool, platforms, executors, cache_report, cache_reported_at, archived_at) VALUES
		(1, 'mac', '{darwin/arm64}', '{host}',
		 '{"generatedAt":"100","entries":[{"kind":"toolcache","sizeBytes":"10"},{"kind":"cas","sizeBytes":"20"},{"kind":"git","sizeBytes":100},{"kind":"runtime","size_bytes":"12"},{"kind":"work"},{"kind":"bad","sizeBytes":"oops"}]}'::jsonb,
		 now(), NULL),
		(2, 'linux', '{linux/amd64}', '{oci}', '{}'::jsonb, now(), NULL),
		(3, 'linux', '{linux/amd64}', '{oci}', NULL, NULL, NULL),
		(4, 'linux', '{linux/amd64}', '{oci}', '{"entries":[{"sizeBytes":"999"}]}'::jsonb, now(), now())`)

	t.Run("Pool 下推 SQL 过滤并隐藏已归档", func(t *testing.T) {
		t.Parallel()
		got, err := QueryCIRunners(t.Context(), db, CIRunnerQuery{Pool: "linux", Cache: CacheReportNone})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range got {
			names = append(names, r.Name)
		}
		if want := []string{"linux-1", "linux-empty"}; !slices.Equal(names, want) {
			t.Fatalf("Pool=linux = %v，应为 %v", names, want)
		}
		none, err := QueryCIRunners(t.Context(), db, CIRunnerQuery{Pool: "missing", Cache: CacheReportNone})
		if err != nil || len(none) != 0 {
			t.Fatalf("不存在的 pool = %v %v", none, err)
		}
	})

	t.Run("三种 CacheReportMode 投影", func(t *testing.T) {
		t.Parallel()
		none, err := QueryCIRunners(t.Context(), db, CIRunnerQuery{Pool: "mac", Cache: CacheReportNone})
		if err != nil || len(none) != 1 {
			t.Fatalf("CacheReportNone = %v %v", none, err)
		}
		if none[0].CacheReport != nil || none[0].CacheBytes != 0 || none[0].CacheReportedAt == nil {
			t.Errorf("CacheReportNone 应跳过 cache_report 但保留时间：%+v", none[0])
		}

		bytesOnly, err := QueryCIRunners(t.Context(), db, CIRunnerQuery{Cache: CacheReportBytes})
		if err != nil || len(bytesOnly) != 3 {
			t.Fatalf("CacheReportBytes = %v %v", bytesOnly, err)
		}
		byName := map[string]*CIRunner{}
		for _, r := range bytesOnly {
			byName[r.Name] = r
		}
		if r := byName["arm-1"]; r.CacheBytes != 142 || r.CacheReport != nil {
			t.Errorf("arm-1 CacheReportBytes：bytes=%d raw=%v，应为 142 和 nil", r.CacheBytes, r.CacheReport)
		}
		if r := byName["linux-1"]; r.CacheBytes != 0 || r.CacheReport != nil {
			t.Errorf("linux-1 空对象 cache_report：bytes=%d raw=%v", r.CacheBytes, r.CacheReport)
		}
		if r := byName["linux-empty"]; r.CacheBytes != 0 || r.CacheReport != nil || r.CacheReportedAt != nil {
			t.Errorf("linux-empty NULL cache_report：%+v", r)
		}

		full, err := QueryCIRunners(t.Context(), db, CIRunnerQuery{
			Name:  "arm-1",
			Cache: CacheReportFull,
		})
		if err != nil || len(full) != 1 || len(full[0].CacheReport) == 0 || full[0].CacheBytes != 0 {
			t.Errorf("CacheReportFull 应返回原始 JSONB：%+v %v", full, err)
		}
	})
}

func TestListCIRunnerBriefs(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	insertRepo(t, db, 10, 1, 100, "alice", "app")
	run := insertRun(t, db, runFixture{repoID: 10})
	r1 := insertRunner(t, db, "arm-1")
	r2 := insertRunner(t, db, "linux-1")
	archived := insertRunner(t, db, "gone")
	mustExec(t, db, `UPDATE ci_runners SET pool='mac' WHERE runner_id=$1`, r1)
	mustExec(t, db, `UPDATE ci_runners SET pool='linux' WHERE runner_id=$1`, r2)
	mustExec(t, db, `UPDATE ci_runners SET pool='linux', archived_at=now() WHERE runner_id=$1`, archived)

	j1 := insertJob(t, db, jobFixture{runID: &run, key: "a", state: store.JobRunning})
	startAttempt(t, db, j1, r1, "2 minutes")
	j2 := insertJob(t, db, jobFixture{runID: &run, key: "b", state: store.JobRunning})
	startAttempt(t, db, j2, r1, "1 minute")
	done := insertJob(t, db, jobFixture{runID: &run, key: "c", state: store.JobSucceeded})
	startAttempt(t, db, done, r2, "5 minutes")

	briefs, err := ListCIRunnerBriefs(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(briefs) != 2 || briefs[0].Name != "arm-1" || briefs[0].Pool != "mac" || briefs[0].RunningJobs != 2 ||
		briefs[1].Name != "linux-1" || briefs[1].Pool != "linux" || briefs[1].RunningJobs != 0 {
		t.Fatalf("ListCIRunnerBriefs = %+v", briefs)
	}
}

func TestRunningJobsAndAllocations(t *testing.T) {
	t.Parallel()
	t.Run("空切片不访问数据库", func(t *testing.T) {
		t.Parallel()
		q := &sqlRecorder{}
		for _, ids := range [][]int64{nil, {}} {
			jobs, alloc, err := RunningJobsAndAllocations(t.Context(), q, ids)
			if err != nil || len(jobs) != 0 || len(alloc) != 0 {
				t.Fatalf("RunningJobsAndAllocations(%v) = %v %v %v", ids, jobs, alloc, err)
			}
			if q.sql != "" {
				t.Fatalf("空列表不应查询数据库：%q", q.sql)
			}
		}
	})

	t.Run("合并结果与 RunningJobs 和 RunnerAllocations 完全一致", func(t *testing.T) {
		t.Parallel()
		db := newDB(t)
		insertRepo(t, db, 10, 1, 100, "alice", "app")
		named := insertRun(t, db, runFixture{repoID: 10, workflow: "ci.yml", name: "CI"})
		unnamed := insertRun(t, db, runFixture{repoID: 10, workflow: "release.yml"})
		r1, r2, r3 := insertRunner(t, db, "r1"), insertRunner(t, db, "r2"), insertRunner(t, db, "r3")

		j1 := insertJob(t, db, jobFixture{runID: &named, key: "j1", name: "build", state: store.JobRunning, started: new("now() - interval '5 minutes'")})
		mustExec(t, db, `UPDATE jobs SET spec='{"cpu":1.5,"memory_bytes":1073741824}' WHERE id=$1`, j1)
		startAttempt(t, db, j1, r1, "5 minutes")

		j2 := insertJob(t, db, jobFixture{runID: &unnamed, key: "j2", name: "test", state: store.JobRunning})
		mustExec(t, db, `UPDATE jobs SET spec='{"cpu":2,"memory_bytes":536870912}' WHERE id=$1`, j2)
		startAttempt(t, db, j2, r1, "2 minutes")

		// 内部无 run_id 的运行中 job：计入资源分配，但不出现在 RunningJobs 列表
		var internalID int64
		if err := db.QueryRow(t.Context(), `INSERT INTO jobs (kind, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('internal', 'int', 'int', 'int', '{"cpu":0.5,"memory_bytes":128}', 'linux/amd64', 'host', 'running') RETURNING id`).Scan(&internalID); err != nil {
			t.Fatal(err)
		}
		startAttempt(t, db, internalID, r2, "1 minute")

		// 已结束的 job 不计入
		done := insertJob(t, db, jobFixture{runID: &named, key: "done", state: store.JobSucceeded})
		mustExec(t, db, `UPDATE jobs SET spec='{"cpu":8,"memory_bytes":9999}' WHERE id=$1`, done)
		startAttempt(t, db, done, r1, "10 minutes")

		ids := []int64{r1, r2, r3}
		gotJobs, gotAlloc, err := RunningJobsAndAllocations(t.Context(), db, ids)
		if err != nil {
			t.Fatal(err)
		}
		wantJobs, err := RunningJobs(t.Context(), db, ids)
		if err != nil {
			t.Fatal(err)
		}
		wantAlloc, err := RunnerAllocations(t.Context(), db, ids)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotJobs, wantJobs) {
			t.Errorf("jobs 不一致：\ngot  = %+v\nwant = %+v", gotJobs, wantJobs)
		}
		if !reflect.DeepEqual(gotAlloc, wantAlloc) {
			t.Errorf("alloc 不一致：\ngot  = %+v\nwant = %+v", gotAlloc, wantAlloc)
		}
		if gotAlloc[r1] != (store.Resources{CPU: 3.5, Memory: 1610612736}) || gotAlloc[r2] != (store.Resources{CPU: 0.5, Memory: 128}) {
			t.Errorf("alloc 数值异常：%v", gotAlloc)
		}
		if _, ok := gotAlloc[r3]; ok {
			t.Errorf("空闲 Runner 不应在 alloc 中：%v", gotAlloc)
		}
	})
}
