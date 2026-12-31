package migrations_test

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/db"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/migrations"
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

	for _, col := range []string{"log_size", "current_step", "managed_pool", "phase"} {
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
	if _, err := pool.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, runner_name, acquire_request_id)
		VALUES ($1, 100, NULL, NULL, 'req-no-runner')`, jobID); !isPGCode(err, "23514") {
		t.Fatalf("attempts_runner_known 约束（runner_id 与 runner_name 均为空）应触发 23514，实际：%v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, runner_name, acquire_request_id)
		VALUES ($1, 101, NULL, 'deleted-runner', 'req-deleted-runner')`, jobID); err != nil {
		t.Fatalf("已删除 Runner 保留 runner_name 应满足 attempts_runner_known，写入失败：%v", err)
	}
}

func TestScopeKindCheckConstraintsMatchGoEnums(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	wantScopes := []string{
		string(store.ScopeOwner),
		string(store.ScopeRepo),
		string(store.ScopeEnvironment),
	}
	for _, constraint := range []string{"variables_scope_kind_check", "secrets_scope_kind_check"} {
		var def string
		if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(c.oid)
			FROM pg_constraint c
			JOIN pg_namespace n ON n.oid = c.connamespace
			WHERE n.nspname = current_schema() AND c.conname = $1`, constraint).Scan(&def); err != nil {
			t.Fatalf("读取约束 %s：%v", constraint, err)
		}
		var got []string
		for _, m := range quotedLiteralRe.FindAllStringSubmatch(def, -1) {
			got = append(got, m[1])
		}
		want := slices.Clone(wantScopes)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("约束 %s 允许值 = %v，与 Go 枚举 %v 不一致（def=%s）", constraint, got, want, def)
		}
	}

	for i, sk := range wantScopes {
		if _, err := pool.Exec(ctx, `INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ($1, $2, 'K', 'v')`, sk, i+1); err != nil {
			t.Fatalf("写入合法 variables.scope_kind=%q 失败：%v", sk, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO secrets (scope_kind, scope_id, name, ciphertext, wrapped_dek) VALUES ($1, $2, 'S', '\x01', '\x02')`, sk, i+1); err != nil {
			t.Fatalf("写入合法 secrets.scope_kind=%q 失败：%v", sk, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO variables (scope_kind, scope_id, name, value) VALUES ('global', 1, 'K', 'v')`); !isPGCode(err, "23514") {
		t.Fatalf("variables.scope_kind 非法值应触发 23514，实际：%v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO secrets (scope_kind, scope_id, name, ciphertext, wrapped_dek) VALUES ('org', 1, 'S', '\x01', '\x02')`); !isPGCode(err, "23514") {
		t.Fatalf("secrets.scope_kind 非法值应触发 23514，实际：%v", err)
	}
}

func TestCloudCacheDisksSchemaConstraintsAndIndexes(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	for _, name := range []string{
		"cloud_cache_disks_attached_instance_uniq",
		"cloud_cache_disks_idle_lookup",
		"cloud_cache_disks_active",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT exists(SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1)`, name).Scan(&exists); err != nil {
			t.Fatalf("查询索引 %s：%v", name, err)
		}
		if !exists {
			t.Errorf("缺少迁移索引 %s", name)
		}
	}

	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(c.oid)
		FROM pg_constraint c
		JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE n.nspname = current_schema() AND c.conname = 'cloud_cache_disks_state_check'`).Scan(&def); err != nil {
		t.Fatalf("读取约束 cloud_cache_disks_state_check：%v", err)
	}
	var gotStates []string
	for _, m := range quotedLiteralRe.FindAllStringSubmatch(def, -1) {
		gotStates = append(gotStates, m[1])
	}
	wantStates := []string{
		string(autoscale.CacheDiskCreating),
		string(autoscale.CacheDiskAttached),
		string(autoscale.CacheDiskIdle),
		string(autoscale.CacheDiskDeleting),
		string(autoscale.CacheDiskDeleted),
		string(autoscale.CacheDiskFailed),
	}
	slices.Sort(gotStates)
	slices.Sort(wantStates)
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("cloud_cache_disks_state_check = %v，期望 %v（def=%s）", gotStates, wantStates, def)
	}

	var provID, tplID, inst1ID, inst2ID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint) VALUES ('gcp-disk-schema', 'gcp', 'wif:test') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, cache_disk_enabled, cache_disk_size_gb)
		VALUES ($1, 'tpl-bad-neg', 2, 4294967296, false, -1)`, provID); !isPGCode(err, "23514") {
		t.Fatalf("负数 cache_disk_size_gb 应触发 23514，实际：%v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, cache_disk_enabled, cache_disk_size_gb)
		VALUES ($1, 'tpl-bad-zero', 2, 4294967296, true, 0)`, provID); !isPGCode(err, "23514") {
		t.Fatalf("启用缓存盘且容量为 0 应触发 23514，实际：%v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, cache_disk_enabled, cache_disk_size_gb)
		VALUES ($1, 'tpl-disk-ok', 2, 4294967296, true, 100) RETURNING id`, provID).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-disk-1', 'booting') RETURNING id`, provID, tplID).Scan(&inst1ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-disk-2', 'booting') RETURNING id`, provID, tplID).Scan(&inst2ID); err != nil {
		t.Fatal(err)
	}

	invalidInserts := []struct {
		name string
		sql  string
		args []any
	}{
		{"size_gb 为 0", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, attached_instance_id) VALUES ($1,$2,'d-bad-size',0,'creating',$3)`, []any{provID, tplID, inst1ID}},
		{"boot_failures 为负", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, attached_instance_id, boot_failures) VALUES ($1,$2,'d-bad-bf',50,'creating',$3,-1)`, []any{provID, tplID, inst1ID}},
		{"非法 state", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state) VALUES ($1,$2,'d-bad-st',50,'bogus')`, []any{provID, tplID}},
		{"creating 缺少 attached_instance_id", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state) VALUES ($1,$2,'d-creating-null',50,'creating')`, []any{provID, tplID}},
		{"attached 缺少 attached_instance_id", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state) VALUES ($1,$2,'d-att-null','z','ref',50,'attached')`, []any{provID, tplID}},
		{"idle 残留 attached_instance_id", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, attached_instance_id) VALUES ($1,$2,'d-idle-inst','z','ref',50,'idle',$3)`, []any{provID, tplID, inst1ID}},
		{"deleting 残留 attached_instance_id", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, attached_instance_id) VALUES ($1,$2,'d-del-inst',50,'deleting',$3)`, []any{provID, tplID, inst1ID}},
		{"deleted 残留 attached_instance_id", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, attached_instance_id, deleted_at) VALUES ($1,$2,'d-deled-inst',50,'deleted',$3,now())`, []any{provID, tplID, inst1ID}},
		{"failed 残留 attached_instance_id", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, attached_instance_id, deleted_at) VALUES ($1,$2,'d-fail-inst',50,'failed',$3,now())`, []any{provID, tplID, inst1ID}},
		{"attached 缺少 zone", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, attached_instance_id) VALUES ($1,$2,'d-att-nozone','','ref',50,'attached',$3)`, []any{provID, tplID, inst1ID}},
		{"attached 缺少 provider_ref", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, attached_instance_id) VALUES ($1,$2,'d-att-noref','z','',50,'attached',$3)`, []any{provID, tplID, inst1ID}},
		{"idle 缺少 zone", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state) VALUES ($1,$2,'d-idle-nozone','','ref',50,'idle')`, []any{provID, tplID}},
		{"idle 缺少 provider_ref", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state) VALUES ($1,$2,'d-idle-noref','z','',50,'idle')`, []any{provID, tplID}},
		{"deleted 缺少 deleted_at", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state) VALUES ($1,$2,'d-deled-nodel',50,'deleted')`, []any{provID, tplID}},
		{"failed 缺少 deleted_at", `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state) VALUES ($1,$2,'d-fail-nodel',50,'failed')`, []any{provID, tplID}},
	}
	for _, tc := range invalidInserts {
		if _, err := pool.Exec(ctx, tc.sql, tc.args...); !isPGCode(err, "23514") {
			t.Errorf("非法场景 %q 应触发 CHECK 违例 23514，实际：%v", tc.name, err)
		}
	}

	var disk1ID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, attached_instance_id)
		VALUES ($1,$2,'kiln-cache-ok-1','us-central1-a','projects/p/zones/us-central1-a/disks/kiln-cache-ok-1',100,'attached',$3) RETURNING id`,
		provID, tplID, inst1ID).Scan(&disk1ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, attached_instance_id)
		VALUES ($1,$2,'kiln-cache-ok-1','us-central1-a','projects/p/zones/us-central1-a/disks/other',100,'attached',$3)`,
		provID, tplID, inst2ID); !isPGCode(err, "23505") {
		t.Fatalf("重名缓存盘应触发唯一约束 23505，实际：%v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, attached_instance_id)
		VALUES ($1,$2,'kiln-cache-dup-inst','us-central1-a','projects/p/zones/us-central1-a/disks/dup',100,'attached',$3)`,
		provID, tplID, inst1ID); !isPGCode(err, "23505") {
		t.Fatalf("同一实例挂载两块缓存盘应触发唯一索引 23505，实际：%v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM cloud_instances WHERE id=$1`, inst1ID); !isPGCode(err, "23503") {
		t.Fatalf("存在挂载盘时删除 cloud_instances 应触发 ON DELETE RESTRICT (23503)，实际：%v", err)
	}

	// 多块 idle 盘的 attached_instance_id 均为 NULL，不受部分唯一索引阻塞。
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state)
		VALUES ($1,$2,'kiln-cache-idle-1','us-central1-a','ref-idle-1',100,'idle'),
		       ($1,$2,'kiln-cache-idle-2','us-central1-b','ref-idle-2',100,'idle')`, provID, tplID); err != nil {
		t.Fatalf("多块 idle 盘应允许插入：%v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE cloud_cache_disks SET state='idle', attached_instance_id=NULL WHERE id=$1`, disk1ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM cloud_instances WHERE id=$1`, inst1ID); err != nil {
		t.Fatalf("解绑缓存盘后应允许删除 cloud_instances：%v", err)
	}
}

func TestCloudTemplatesFastIdleTimeoutSchema(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var provID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint) VALUES ('gcp-fast-idle', 'gcp', 'wif:test') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}

	var defaultVal int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes)
		VALUES ($1, 'tpl-fast-idle-default', 2, 4294967296) RETURNING fast_idle_timeout_seconds`, provID).Scan(&defaultVal); err != nil {
		t.Fatal(err)
	}
	if defaultVal != 60 {
		t.Fatalf("fast_idle_timeout_seconds 默认值 = %d，期望 60", defaultVal)
	}

	var zeroVal int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, fast_idle_timeout_seconds)
		VALUES ($1, 'tpl-fast-idle-zero', 2, 4294967296, 0) RETURNING fast_idle_timeout_seconds`, provID).Scan(&zeroVal); err != nil {
		t.Fatalf("fast_idle_timeout_seconds=0 应允许写入：%v", err)
	}
	if zeroVal != 0 {
		t.Fatalf("fast_idle_timeout_seconds 显式 0 写入后 = %d", zeroVal)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, fast_idle_timeout_seconds)
		VALUES ($1, 'tpl-fast-idle-neg', 2, 4294967296, -1)`, provID); !isPGCode(err, "23514") {
		t.Fatalf("负数 fast_idle_timeout_seconds 应触发 CHECK 违例 23514，实际：%v", err)
	}
}

func TestCostModelAndAttemptProfileSchema(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var provID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint)
		VALUES ('gcp-cost-schema', 'gcp', 'wif:test') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	tplID := checkCostModelTemplatesSchema(t, pool, provID)
	instID := checkCostModelInstancesSchema(t, pool, provID, tplID)
	checkCostModelCacheDisksAndUsageSchema(t, pool, provID, tplID, instID)
	checkAttemptProfileSchema(t, pool)
}

func checkCostModelTemplatesSchema(t *testing.T, pool *pgxpool.Pool, provID int64) int64 {
	t.Helper()
	ctx := t.Context()
	var tplID int64
	var tplLic, tplDisk, tplIP float64
	var tplMinBill int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes)
		VALUES ($1, 'tpl-cost-default', 4, 8589934592)
		RETURNING id, os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds`,
		provID).Scan(&tplID, &tplLic, &tplDisk, &tplIP, &tplMinBill); err != nil {
		t.Fatal(err)
	}
	if tplLic != 0 || tplDisk != 0 || tplIP != 0 || tplMinBill != 60 {
		t.Fatalf("cloud_templates 计费列默认值不符：lic=%v disk=%v ip=%v minBill=%d", tplLic, tplDisk, tplIP, tplMinBill)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, min_billing_seconds)
		VALUES ($1, 'tpl-cost-zero-min', 2, 4294967296, 0)`, provID); err != nil {
		t.Fatalf("min_billing_seconds=0 应允许写入：%v", err)
	}
	for _, tc := range []struct{ name, sql string }{
		{"模板负授权费", `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, os_license_per_vcpu_hourly_usd) VALUES ($1, 't-bad-lic', 2, 4294967296, -0.01)`},
		{"模板负盘费", `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, disk_gb_monthly_usd) VALUES ($1, 't-bad-disk', 2, 4294967296, -0.01)`},
		{"模板负 IP 费", `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, ephemeral_ip_hourly_usd) VALUES ($1, 't-bad-ip', 2, 4294967296, -0.001)`},
		{"模板负最低计费秒", `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, min_billing_seconds) VALUES ($1, 't-bad-min', 2, 4294967296, -1)`},
	} {
		if _, err := pool.Exec(ctx, tc.sql, provID); !isPGCode(err, "23514") {
			t.Errorf("%s 应触发 CHECK 违例 23514，实际：%v", tc.name, err)
		}
	}
	return tplID
}

func checkCostModelInstancesSchema(t *testing.T, pool *pgxpool.Pool, provID, tplID int64) int64 {
	t.Helper()
	ctx := t.Context()
	var instID int64
	var instCPU, instLic, instDisk, instIP float64
	var instBootGB, instMinBill int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-cost-default', 'creating')
		RETURNING id, cpu, boot_disk_size_gb, os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds`,
		provID, tplID).Scan(&instID, &instCPU, &instBootGB, &instLic, &instDisk, &instIP, &instMinBill); err != nil {
		t.Fatal(err)
	}
	if instCPU != 0 || instBootGB != 0 || instLic != 0 || instDisk != 0 || instIP != 0 || instMinBill != 60 {
		t.Fatalf("cloud_instances 计费快照列默认值不符：cpu=%v boot=%d lic=%v disk=%v ip=%v minBill=%d",
			instCPU, instBootGB, instLic, instDisk, instIP, instMinBill)
	}
	for _, tc := range []struct{ name, sql string }{
		{"实例负 CPU", `INSERT INTO cloud_instances (provider_id, template_id, name, state, cpu) VALUES ($1, $2, 'i-bad-cpu', 'creating', -1)`},
		{"实例负系统盘", `INSERT INTO cloud_instances (provider_id, template_id, name, state, boot_disk_size_gb) VALUES ($1, $2, 'i-bad-boot', 'creating', -1)`},
		{"实例负授权费", `INSERT INTO cloud_instances (provider_id, template_id, name, state, os_license_per_vcpu_hourly_usd) VALUES ($1, $2, 'i-bad-lic', 'creating', -0.01)`},
		{"实例负盘费", `INSERT INTO cloud_instances (provider_id, template_id, name, state, disk_gb_monthly_usd) VALUES ($1, $2, 'i-bad-disk', 'creating', -0.01)`},
		{"实例负 IP 费", `INSERT INTO cloud_instances (provider_id, template_id, name, state, ephemeral_ip_hourly_usd) VALUES ($1, $2, 'i-bad-ip', 'creating', -0.01)`},
		{"实例负最低计费秒", `INSERT INTO cloud_instances (provider_id, template_id, name, state, min_billing_seconds) VALUES ($1, $2, 'i-bad-min', 'creating', -1)`},
	} {
		if _, err := pool.Exec(ctx, tc.sql, provID, tplID); !isPGCode(err, "23514") {
			t.Errorf("%s 应触发 CHECK 违例 23514，实际：%v", tc.name, err)
		}
	}
	return instID
}

func checkCostModelCacheDisksAndUsageSchema(t *testing.T, pool *pgxpool.Pool, provID, tplID, instID int64) {
	t.Helper()
	ctx := t.Context()
	var diskPrice float64
	var diskBilled bool
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, attached_instance_id)
		VALUES ($1, $2, 'disk-cost-default', 100, 'creating', $3)
		RETURNING disk_gb_monthly_usd, billed_reported`,
		provID, tplID, instID).Scan(&diskPrice, &diskBilled); err != nil {
		t.Fatal(err)
	}
	if diskPrice != 0 || diskBilled {
		t.Fatalf("cloud_cache_disks 计费列默认值不符：price=%v billed=%v", diskPrice, diskBilled)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state, disk_gb_monthly_usd)
		VALUES ($1, $2, 'disk-bad-price', 'us-central1-a', 'ref-bad', 100, 'idle', -0.01)`, provID, tplID); !isPGCode(err, "23514") {
		t.Fatalf("负数 cloud_cache_disks.disk_gb_monthly_usd 应触发 CHECK 违例 23514，实际：%v", err)
	}

	var execSec int64
	var compCost, licCost, diskCost, ipCost float64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_usage_monthly (month, provider_kind, provider_name, template_name, spot)
		VALUES ('2026-12', 'gcp', 'gcp-cost-schema', 'tpl-cost-default', true)
		RETURNING exec_seconds, compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd`).
		Scan(&execSec, &compCost, &licCost, &diskCost, &ipCost); err != nil {
		t.Fatal(err)
	}
	if execSec != 0 || compCost != 0 || licCost != 0 || diskCost != 0 || ipCost != 0 {
		t.Fatalf("cloud_usage_monthly 拆项列默认值不符：exec=%d comp=%v lic=%v disk=%v ip=%v",
			execSec, compCost, licCost, diskCost, ipCost)
	}
}

func checkAttemptProfileSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES (901, 1, 1, 'alice', 'prof', 'https://example.com/alice/prof.git')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO runners (id, name, public_key) VALUES (901, 'r-prof', '\x01')`); err != nil {
		t.Fatal(err)
	}
	var runID, jobID int64
	if err := pool.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES (901, 'ci.yml', 'push', 'refs/heads/main', 'abc', 'webhook', 'run-prof', 'active') RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
		VALUES ('normal', $1, 'build', 'build', 'build', '{}', 'linux/amd64', 'host', 'running') RETURNING id`, runID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}

	var prepMS, stepMS, upMS, peakMem *int64
	var oom bool
	var cacheHits []byte
	if err := pool.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id)
		VALUES ($1, 1, 901, 'req-prof-null')
		RETURNING prepare_ms, step_ms, upload_ms, peak_memory_bytes, oom_killed, cache_hits`, jobID).
		Scan(&prepMS, &stepMS, &upMS, &peakMem, &oom, &cacheHits); err != nil {
		t.Fatal(err)
	}
	if prepMS != nil || stepMS != nil || upMS != nil || peakMem != nil || oom || cacheHits != nil {
		t.Fatalf("attempts 新画像列默认值不符：prep=%v step=%v up=%v mem=%v oom=%v cache=%s",
			prepMS, stepMS, upMS, peakMem, oom, string(cacheHits))
	}
	if err := pool.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, prepare_ms, step_ms, upload_ms, peak_memory_bytes, oom_killed, cache_hits)
		VALUES ($1, 2, 901, 'req-prof-val', 1200, 34500, 800, 536870912, true, '{"go":true,"pnpm":false}'::jsonb)
		RETURNING prepare_ms, step_ms, upload_ms, peak_memory_bytes, oom_killed, cache_hits`, jobID).
		Scan(&prepMS, &stepMS, &upMS, &peakMem, &oom, &cacheHits); err != nil {
		t.Fatal(err)
	}
	if prepMS == nil || *prepMS != 1200 || stepMS == nil || *stepMS != 34500 || upMS == nil || *upMS != 800 ||
		peakMem == nil || *peakMem != 536870912 || !oom || len(cacheHits) == 0 {
		t.Fatalf("attempts 写入画像列后读回不符：prep=%v step=%v up=%v mem=%v oom=%v cache=%s",
			prepMS, stepMS, upMS, peakMem, oom, string(cacheHits))
	}
}

func TestSharedCacheDisksAndZoneHealthSchema(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var idxExists bool
	if err := pool.QueryRow(ctx, `SELECT exists(
		SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'cloud_cache_disks_idle_pool_lookup'
	)`).Scan(&idxExists); err != nil {
		t.Fatalf("查询索引 cloud_cache_disks_idle_pool_lookup：%v", err)
	}
	if !idxExists {
		t.Fatal("缺少迁移索引 cloud_cache_disks_idle_pool_lookup")
	}

	var provID, tplID, instID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint)
		VALUES ('gcp-m3-schema', 'gcp', 'wif:test') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, platforms, cpu, memory_bytes, cache_disk_enabled, cache_disk_size_gb)
		VALUES ($1, 'tpl-m3-schema', '{linux/amd64}', 4, 8589934592, true, 100) RETURNING id`, provID).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state)
		VALUES ($1, $2, 'inst-m3-schema', 'booting') RETURNING id`, provID, tplID).Scan(&instID); err != nil {
		t.Fatal(err)
	}

	var archKey string
	var lastRepoID *int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, state)
		VALUES ($1, $2, 'disk-m3-default', 'us-central1-a', 'ref-m3-1', 100, 'idle')
		RETURNING arch_key, last_repo_id`, provID, tplID).Scan(&archKey, &lastRepoID); err != nil {
		t.Fatal(err)
	}
	if archKey != "" || lastRepoID != nil {
		t.Fatalf("cloud_cache_disks 新列默认值不符：arch_key=%q last_repo_id=%v", archKey, lastRepoID)
	}

	if err := pool.QueryRow(ctx, `INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, arch_key, last_repo_id, state)
		VALUES ($1, $2, 'disk-m3-val', 'us-central1-a', 'ref-m3-2', 100, 'linux/amd64', 42, 'idle')
		RETURNING arch_key, last_repo_id`, provID, tplID).Scan(&archKey, &lastRepoID); err != nil {
		t.Fatal(err)
	}
	if archKey != "linux/amd64" || lastRepoID == nil || *lastRepoID != 42 {
		t.Fatalf("cloud_cache_disks 写入新列读回不符：arch_key=%q last_repo_id=%v", archKey, lastRepoID)
	}

	// cloud_zone_health 默认值、CHECK 约束、主键与级联删除校验。
	var stockout, preempt, success int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_zone_health (provider_id, template_id, zone)
		VALUES ($1, $2, 'us-central1-a')
		RETURNING stockout_count, preempt_count, success_count`, provID, tplID).Scan(&stockout, &preempt, &success); err != nil {
		t.Fatal(err)
	}
	if stockout != 0 || preempt != 0 || success != 0 {
		t.Fatalf("cloud_zone_health 默认计数不符：stockout=%d preempt=%d success=%d", stockout, preempt, success)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_zone_health (provider_id, template_id, zone)
		VALUES ($1, $2, 'us-central1-a')`, provID, tplID); !isPGCode(err, "23505") {
		t.Fatalf("cloud_zone_health 重复主键应触发 23505，实际：%v", err)
	}
	for _, tc := range []struct{ name, sql string }{
		{"负 stockout_count", `INSERT INTO cloud_zone_health (provider_id, template_id, zone, stockout_count) VALUES ($1, $2, 'z-neg-s', -1)`},
		{"负 preempt_count", `INSERT INTO cloud_zone_health (provider_id, template_id, zone, preempt_count) VALUES ($1, $2, 'z-neg-p', -1)`},
		{"负 success_count", `INSERT INTO cloud_zone_health (provider_id, template_id, zone, success_count) VALUES ($1, $2, 'z-neg-ok', -1)`},
	} {
		if _, err := pool.Exec(ctx, tc.sql, provID, tplID); !isPGCode(err, "23514") {
			t.Errorf("%s 应触发 CHECK 违例 23514，实际：%v", tc.name, err)
		}
	}

	if _, err := pool.Exec(ctx, `DELETE FROM cloud_instances WHERE id=$1`, instID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM cloud_templates WHERE id=$1`, tplID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM cloud_zone_health WHERE provider_id=$1 AND template_id=$2`, provID, tplID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("删除 cloud_templates 后 cloud_zone_health 应级联清空，残留 %d 行", remaining)
	}
}

func TestCloudTemplatesNominalCapacitySchema(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var provID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind) VALUES ('gcp-nominal-schema', 'gcp') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	var tplID int64
	var nominal bool
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes)
		VALUES ($1, 'tpl-nominal-default', 4, 8589934592)
		RETURNING id, nominal_capacity`, provID).Scan(&tplID, &nominal); err != nil {
		t.Fatal(err)
	}
	if nominal {
		t.Fatal("cloud_templates.nominal_capacity 默认值应为 false")
	}

	var exclusiveID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, max_jobs, nominal_capacity)
		VALUES ($1, 'tpl-nominal-exclusive', 4, 8589934592, 1, true)
		RETURNING id, nominal_capacity`, provID).Scan(&exclusiveID, &nominal); err != nil {
		t.Fatalf("max_jobs=1 且 nominal_capacity=true 应允许写入：%v", err)
	}
	if !nominal {
		t.Fatal("写入 nominal_capacity=true 后读回仍应为 true")
	}

	if _, err := pool.Exec(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes, max_jobs, nominal_capacity)
		VALUES ($1, 'tpl-nominal-multi-job', 4, 8589934592, 2, true)`, provID); !isPGCode(err, "23514") {
		t.Fatalf("max_jobs=2 且 nominal_capacity=true 应触发 CHECK 违例 23514，实际：%v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE cloud_templates SET max_jobs=2 WHERE id=$1`, exclusiveID); !isPGCode(err, "23514") {
		t.Fatalf("将已启用 nominal_capacity 的模板更新为 max_jobs=2 应触发 CHECK 违例 23514，实际：%v", err)
	}
}

func TestAttemptMachineProfileColumns(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var repoID, runID, jobID, runnerID int64
	if err := pool.QueryRow(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES (6601, 1, 1, 'acme', 'prof', 'https://example.invalid/acme/prof.git') RETURNING id`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha', 'webhook', 'm66-r1', 'active') RETURNING id`, repoID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state)
		VALUES ('normal', $1, 0, 'j1', 'j1', 'j1', '{}', 'linux/amd64', 'oci', 'running') RETURNING id`, runID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO runners (name, public_key, state) VALUES ('r-m66', '\x01', 'active') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}

	var cpu *float64
	var mt *string
	if err := pool.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id)
		VALUES ($1, 1, $2, 'req-null') RETURNING runner_cpu, machine_type`, jobID, runnerID).Scan(&cpu, &mt); err != nil {
		t.Fatalf("兼容老行 NULL 写入失败：%v", err)
	}
	if cpu != nil || mt != nil {
		t.Fatalf("未填机型列应默认为 NULL，实际 cpu=%v mt=%v", cpu, mt)
	}

	if err := pool.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, runner_cpu, machine_type)
		VALUES ($1, 2, $2, 'req-set', 4.0, 'c4a-standard-4') RETURNING runner_cpu, machine_type`, jobID, runnerID).Scan(&cpu, &mt); err != nil {
		t.Fatalf("写入机型规格列失败：%v", err)
	}
	if cpu == nil || *cpu != 4.0 || mt == nil || *mt != "c4a-standard-4" {
		t.Fatalf("读回机型规格列不符：cpu=%v mt=%v", cpu, mt)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, runner_cpu)
		VALUES ($1, 3, $2, 'req-neg', -1)`, jobID, runnerID); !isPGCode(err, "23514") {
		t.Fatalf("负数 runner_cpu 应触发 CHECK 违例 23514，实际：%v", err)
	}
}

func TestSingleJobSchedulerDefaults(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	var maxConc int
	if err := pool.QueryRow(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES (6801, 1, 1, 'acme', 'defaults', 'https://example.invalid/acme/defaults.git')
		RETURNING max_concurrency`).Scan(&maxConc); err != nil {
		t.Fatal(err)
	}
	if maxConc != 0 {
		t.Fatalf("repos.max_concurrency 默认值应为 0，实际 %d", maxConc)
	}

	var provID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind) VALUES ('gcp-68', 'gcp') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	var graceSec int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes)
		VALUES ($1, 'tpl-68', 4, 8589934592) RETURNING queue_grace_seconds`, provID).Scan(&graceSec); err != nil {
		t.Fatal(err)
	}
	if graceSec != 0 {
		t.Fatalf("cloud_templates.queue_grace_seconds 默认值应为 0，实际 %d", graceSec)
	}
}

func TestSingleJobSchedulerDefaultsUpgradeFrom0067(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (version int PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	for _, n := range names {
		var v int
		if _, err := fmt.Sscanf(n, "%d_", &v); err != nil {
			t.Fatal(err)
		}
		if v >= 68 {
			break
		}
		body, err := migrations.FS.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("执行迁移 %s：%v", n, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, v, n); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := pool.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url)
		VALUES (6811, 1, 1, 'acme', 'default8', 'https://example.invalid/acme/default8.git')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES (6812, 1, 1, 'acme', 'custom3', 'https://example.invalid/acme/custom3.git', 3)`); err != nil {
		t.Fatal(err)
	}

	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("升级到 0068 失败：%v", err)
	}

	var default8, custom3 int
	if err := pool.QueryRow(ctx, `SELECT max_concurrency FROM repos WHERE id=6811`).Scan(&default8); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT max_concurrency FROM repos WHERE id=6812`).Scan(&custom3); err != nil {
		t.Fatal(err)
	}
	if default8 != 0 || custom3 != 3 {
		t.Fatalf("升级 0068 后仓库并发不符合预期：default8=%d custom3=%d", default8, custom3)
	}
}

func isPGCode(err error, code string) bool {
	pe, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pe.Code == code
}
