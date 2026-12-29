package migrations_test

import (
	"errors"
	"regexp"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestAuditHardeningIndexesAndDroppedColumns(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	wantIndexes := []string{
		"runs_state_id",
		"runs_workflow",
		"outbox_terminal_updated",
		"enrollment_tokens_expires",
		"action_cache_expiry",
		"blobs_last_ref",
	}
	for _, name := range wantIndexes {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT exists(SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1)`, name).Scan(&exists); err != nil {
			t.Fatalf("查询索引 %s：%v", name, err)
		}
		if !exists {
			t.Errorf("缺少迁移索引 %s", name)
		}
	}

	for _, col := range []string{"log_size", "current_step"} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT exists(
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'attempts' AND column_name = $1
		)`, col).Scan(&exists); err != nil {
			t.Fatalf("查询列 attempts.%s：%v", col, err)
		}
		if exists {
			t.Errorf("死列 attempts.%s 应已被删除", col)
		}
	}
}

func TestCloudInstanceForeignKeysOnDeleteSetNull(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var providerID, templateID, instanceID, runnerID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint) VALUES ('gcp-fk', 'gcp', 'wif:test') RETURNING id`).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes) VALUES ($1, 'tpl-fk', 2, 4294967296) RETURNING id`, providerID).Scan(&templateID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state) VALUES ($1, $2, 'inst-fk', 'terminated') RETURNING id`, providerID, templateID).Scan(&instanceID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO runners (name, public_key) VALUES ('runner-fk', '\x01') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO enrollment_tokens (token_hash, expires_at, cloud_instance_id) VALUES ('bad-fk', now() + interval '1 hour', 99999999)`); !isPGCode(err, "23503") {
		t.Fatalf("enrollment_tokens 写入不存在的 cloud_instance_id 应触发外键违例 23503，实际：%v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ci_runners (runner_id, cloud_instance_id) VALUES ($1, 99999999)`, runnerID); !isPGCode(err, "23503") {
		t.Fatalf("ci_runners 写入不存在的 cloud_instance_id 应触发外键违例 23503，实际：%v", err)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO enrollment_tokens (token_hash, expires_at, cloud_instance_id) VALUES ('good-fk', now() + interval '1 hour', $1)`, instanceID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ci_runners (runner_id, cloud_instance_id) VALUES ($1, $2)`, runnerID, instanceID); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM cloud_instances WHERE id = $1`, instanceID); err != nil {
		t.Fatal(err)
	}

	var tokenInst, runnerInst *int64
	if err := pool.QueryRow(ctx, `SELECT cloud_instance_id FROM enrollment_tokens WHERE token_hash = 'good-fk'`).Scan(&tokenInst); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT cloud_instance_id FROM ci_runners WHERE runner_id = $1`, runnerID).Scan(&runnerInst); err != nil {
		t.Fatal(err)
	}
	if tokenInst != nil || runnerInst != nil {
		t.Fatalf("删除 cloud_instances 后外键应自动置 NULL：token=%v runner=%v", tokenInst, runnerInst)
	}
}

var quotedLiteralRe = regexp.MustCompile(`'([a-z_]+)'`)

func TestStateCheckConstraintsMatchGoEnums(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	wantRunStates := []string{
		string(store.RunQueued),
		string(store.RunActive),
		string(store.RunSucceeded),
		string(store.RunFailed),
		string(store.RunCancelled),
		string(store.RunSkipped),
	}
	wantJobStates := []string{
		string(store.JobWaiting),
		string(store.JobPending),
		string(store.JobRunning),
		string(store.JobSucceeded),
		string(store.JobFailed),
		string(store.JobTimedOut),
		string(store.JobCancelled),
		string(store.JobSkipped),
	}
	wantOutcomes := []string{
		string(store.OutcomeSucceeded),
		string(store.OutcomeFailed),
		string(store.OutcomeInfraError),
		string(store.OutcomeCancelled),
		string(store.OutcomeTimedOut),
	}

	cases := []struct {
		constraint string
		want       []string
	}{
		{"runs_state_check", wantRunStates},
		{"jobs_state_check", wantJobStates},
		{"attempts_outcome_check", wantOutcomes},
	}
	for _, tc := range cases {
		var def string
		if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(c.oid)
			FROM pg_constraint c
			JOIN pg_namespace n ON n.oid = c.connamespace
			WHERE n.nspname = current_schema() AND c.conname = $1`, tc.constraint).Scan(&def); err != nil {
			t.Fatalf("读取约束 %s：%v", tc.constraint, err)
		}
		var got []string
		for _, m := range quotedLiteralRe.FindAllStringSubmatch(def, -1) {
			got = append(got, m[1])
		}
		want := slices.Clone(tc.want)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("约束 %s 允许值 = %v，与 Go 枚举 %v 不一致（def=%s）", tc.constraint, got, want, def)
		}
	}

	if _, err := pool.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (1, 1, 1, 'alice', 'app', 'https://example.com/alice/app.git')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO runners (id, name, public_key) VALUES (1, 'r1', '\x01')`); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES (1, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', 'bad-run', 'bogus')`); !isPGCode(err, "23514") {
		t.Fatalf("runs.state 非法值应触发 23514，实际：%v", err)
	}

	var runID int64
	for i, st := range wantRunStates {
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
			VALUES (1, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', $1, $2) RETURNING id`,
			"run-"+st+string(rune('0'+i)), st).Scan(&id); err != nil {
			t.Fatalf("写入合法 runs.state=%q 失败：%v", st, err)
		}
		runID = id
	}

	if _, err := pool.Exec(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
		VALUES ('normal', $1, 'bad-job', 'j', 'j', '{}', 'linux/amd64', 'host', 'waiting_approval')`, runID); !isPGCode(err, "23514") {
		t.Fatalf("jobs.state 非法值应触发 23514，实际：%v", err)
	}

	var jobID int64
	for _, st := range wantJobStates {
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('normal', $1, $2, 'j', 'j', '{}', 'linux/amd64', 'host', $3) RETURNING id`,
			runID, "job-"+st, st).Scan(&id); err != nil {
			t.Fatalf("写入合法 jobs.state=%q 失败：%v", st, err)
		}
		jobID = id
	}

	if _, err := pool.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome)
		VALUES ($1, 1, 1, 'req-null', NULL)`, jobID); err != nil {
		t.Fatalf("attempts.outcome 允许 NULL，写入失败：%v", err)
	}
	for i, oc := range wantOutcomes {
		if _, err := pool.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome)
			VALUES ($1, $2, 1, $3, $4)`, jobID, i+2, "req-"+oc, oc); err != nil {
			t.Fatalf("写入合法 attempts.outcome=%q 失败：%v", oc, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome)
		VALUES ($1, 99, 1, 'req-bad', 'unknown')`, jobID); !isPGCode(err, "23514") {
		t.Fatalf("attempts.outcome 非法值应触发 23514，实际：%v", err)
	}
}

func isPGCode(err error, code string) bool {
	pe, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pe.Code == code
}
