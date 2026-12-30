package cistore

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func assertLegacyAttempt(t *testing.T, a *Attempt, wantID int64) {
	t.Helper()
	if a.ID != wantID || a.Epoch != 1 || a.RunnerID != nil || a.Runner != "retired-runner" ||
		a.Outcome != store.OutcomeInfraError || a.ErrorClass != "infra.lost" || a.Message != "失联" {
		t.Fatalf("老 attempt 基础字段不符：%+v", a)
	}
	if a.ExitCode == nil || *a.ExitCode != 137 || a.FinishedAt == nil {
		t.Fatalf("老 attempt 退出码或结束时间不符：%+v", a)
	}
	if a.PrepareMS != nil || a.StepMS != nil || a.UploadMS != nil || a.PeakMemoryBytes != nil || a.OOMKilled || a.CacheHits != nil {
		t.Fatalf("老 attempt 画像列应全为空/false：%+v", a)
	}
}

func assertProfiledAttempt(t *testing.T, a *Attempt, wantID, wantRunnerID int64) {
	t.Helper()
	if a.ID != wantID || a.Epoch != 2 || a.RunnerID == nil || *a.RunnerID != wantRunnerID ||
		a.Runner != "r-prof" || a.Outcome != store.OutcomeSucceeded || a.ExitCode == nil || *a.ExitCode != 0 {
		t.Fatalf("新 attempt 基础字段不符：%+v", a)
	}
	wantCache := map[string]bool{"go": true, "pnpm": false}
	if a.PrepareMS == nil || *a.PrepareMS != 1500 ||
		a.StepMS == nil || *a.StepMS != 42000 ||
		a.UploadMS == nil || *a.UploadMS != 900 ||
		a.PeakMemoryBytes == nil || *a.PeakMemoryBytes != 1073741824 ||
		!a.OOMKilled || !maps.Equal(a.CacheHits, wantCache) {
		t.Fatalf("新 attempt 画像字段不符：%+v", a)
	}
}

func TestGetAttemptAndAttemptsByJob(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	ctx := t.Context()

	insertRepo(t, db, 20, 1, 100, "alice", "app")
	runID := insertRun(t, db, runFixture{repoID: 20})
	jobID := insertJob(t, db, jobFixture{runID: &runID, key: "build", name: "build", state: store.JobSucceeded})
	otherJobID := insertJob(t, db, jobFixture{runID: &runID, key: "lint", name: "lint", state: store.JobPending})

	var runnerID int64
	if err := db.QueryRow(ctx, `INSERT INTO runners (name, public_key) VALUES ('r-prof', '\x01') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Minute)
	t2 := t0.Add(5 * time.Minute)

	var attLegacyID, attProfileID, attBadJSON int64
	if err := db.QueryRow(ctx, `INSERT INTO attempts (
		job_id, epoch, runner_id, runner_name, acquire_request_id, outcome, error_class, exit_code, message, started_at, finished_at
	) VALUES ($1, 1, NULL, 'retired-runner', 'req-1', 'infra_error', 'infra.lost', 137, '失联', $2, $3) RETURNING id`,
		jobID, t0, t1).Scan(&attLegacyID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO attempts (
		job_id, epoch, runner_id, acquire_request_id, outcome, exit_code,
		started_at, finished_at, prepare_ms, step_ms, upload_ms, peak_memory_bytes, oom_killed, cache_hits
	) VALUES ($1, 2, $2, 'req-2', 'succeeded', 0, $3, $4, 1500, 42000, 900, 1073741824, true, '{"go":true,"pnpm":false}'::jsonb) RETURNING id`,
		jobID, runnerID, t1, t2).Scan(&attProfileID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO attempts (
		job_id, epoch, runner_id, acquire_request_id, cache_hits
	) VALUES ($1, 1, $2, 'req-bad', '[1,2]'::jsonb) RETURNING id`,
		otherJobID, runnerID).Scan(&attBadJSON); err != nil {
		t.Fatal(err)
	}

	list, err := AttemptsByJob(ctx, db, jobID)
	if err != nil || len(list) != 2 {
		t.Fatalf("AttemptsByJob 异常：len=%d err=%v", len(list), err)
	}
	assertLegacyAttempt(t, list[0], attLegacyID)
	assertProfiledAttempt(t, list[1], attProfileID, runnerID)

	got, err := GetAttempt(ctx, db, attProfileID)
	if err != nil {
		t.Fatalf("GetAttempt 失败：%v", err)
	}
	assertProfiledAttempt(t, got, attProfileID, runnerID)

	if _, err := GetAttempt(ctx, db, 999999); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("不存在的 attempt 应返回 pgx.ErrNoRows，实际 %v", err)
	}
	if _, err := GetAttempt(ctx, db, attBadJSON); err == nil || !strings.Contains(err.Error(), "cache_hits 无法解析") {
		t.Fatalf("非法 cache_hits 应报错，实际 %v", err)
	}
}
