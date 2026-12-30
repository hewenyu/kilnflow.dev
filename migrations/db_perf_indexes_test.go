package migrations_test

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/db"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/migrations"
)

var perfIndexes0067 = []string{
	"runs_repo_workflow_id",
	"runs_live_artifacts",
	"jobs_orphan_manifest",
	"jobs_normal_queued_at",
	"audit_log_actor_id",
	"audit_log_actor_distinct",
	"audit_log_login",
	"auth_nonces_created_at",
	"outbox_active_id",
	"merge_queue_repo_pr",
	"auto_tags_repo_pr",
	"auto_tags_visible",
	"pr_plans_planned_at",
	"cloud_instances_runner_id",
	"ci_runners_cloud_instance_id",
	"enrollment_tokens_cloud_instance_id",
	"enrollment_tokens_runner_id",
	"runner_cache_purges_runner",
	"cloud_instances_unbilled",
	"cloud_instances_purge",
	"cloud_instances_created",
	"cloud_instances_tpl_booted",
	"cloud_cache_disks_unbilled",
	"cloud_cache_disks_purge",
}

func assertIndexExists(t *testing.T, pool *pgxpool.Pool, name string, want bool) {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(t.Context(), `SELECT exists(
		SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1
	)`, name).Scan(&exists); err != nil {
		t.Fatalf("查询索引 %s：%v", name, err)
	}
	if exists != want {
		t.Errorf("索引 %s 存在=%v，期望 %v", name, exists, want)
	}
}

func TestDBPerfIndexesFreshSchema(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	for _, name := range perfIndexes0067 {
		assertIndexExists(t, pool, name, true)
	}
	assertIndexExists(t, pool, "jobs_run", false)
	assertIndexExists(t, pool, "jobs_run_id_rerun_job_key_key", true)

	var provID, tplID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind) VALUES ('gcp-m67', 'gcp') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes)
		VALUES ($1, 'tpl-m67', 2, 4294967296) RETURNING id`, provID).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	var lastSuccess *time.Time
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_zone_health (provider_id, template_id, zone)
		VALUES ($1, $2, 'us-central1-a') RETURNING last_success_at`, provID, tplID).Scan(&lastSuccess); err != nil {
		t.Fatal(err)
	}
	if lastSuccess != nil {
		t.Fatalf("cloud_zone_health.last_success_at 默认应为 NULL，实际 %v", lastSuccess)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := pool.QueryRow(ctx, `UPDATE cloud_zone_health SET last_success_at = $1
		WHERE provider_id = $2 AND template_id = $3 AND zone = 'us-central1-a'
		RETURNING last_success_at`, now, provID, tplID).Scan(&lastSuccess); err != nil {
		t.Fatal(err)
	}
	if lastSuccess == nil || !lastSuccess.UTC().Equal(now) {
		t.Fatalf("cloud_zone_health.last_success_at 读回 = %v，期望 %v", lastSuccess, now)
	}
}

func TestDBPerfIndexesUpgradeFrom0066(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	u := pgtest.URL(t)
	pool, err := pgxpool.New(ctx, u)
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
		if v >= 67 {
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

	// 升级前写入历史数据，确认 0067 在非空库上无损升级且 jobs_run 被清理。
	assertIndexExists(t, pool, "jobs_run", true)
	var provID, tplID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind) VALUES ('gcp-up', 'gcp') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, cpu, memory_bytes)
		VALUES ($1, 'tpl-up', 2, 4294967296) RETURNING id`, provID).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_zone_health (provider_id, template_id, zone, success_count)
		VALUES ($1, $2, 'us-central1-a', 7)`, provID, tplID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO audit_log (actor, action, detail)
		VALUES ('alice', 'login', '{}'), ('runner:ephemeral-1', 'runner.enroll', '{}')`); err != nil {
		t.Fatal(err)
	}

	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("升级到 0067 失败：%v", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("重复执行 Migrate 应幂等：%v", err)
	}

	for _, name := range perfIndexes0067 {
		assertIndexExists(t, pool, name, true)
	}
	assertIndexExists(t, pool, "jobs_run", false)

	var success int
	var lastSuccess *time.Time
	if err := pool.QueryRow(ctx, `SELECT success_count, last_success_at FROM cloud_zone_health
		WHERE provider_id = $1 AND template_id = $2 AND zone = 'us-central1-a'`, provID, tplID).Scan(&success, &lastSuccess); err != nil {
		t.Fatal(err)
	}
	if success != 7 || lastSuccess != nil {
		t.Fatalf("升级后既有行状态不符：success=%d last_success_at=%v", success, lastSuccess)
	}
}

func TestDBPerfIndexesQueryPlans(t *testing.T) {
	t.Parallel()
	pool := pgtest.Pool(t)
	ctx := t.Context()

	seedPlanData(t, pool)

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()

	for _, tbl := range []string{
		"repos", "runs", "jobs", "blobs", "audit_log", "auth_nonces", "outbox",
		"merge_queue", "auto_tags", "pr_plans", "environments", "runners", "ci_runners",
		"enrollment_tokens", "runner_cache_purges", "cloud_instances", "cloud_cache_disks",
	} {
		if _, err := conn.Exec(ctx, `VACUUM ANALYZE `+tbl); err != nil {
			t.Fatalf("VACUUM ANALYZE %s：%v", tbl, err)
		}
	}
	if _, err := conn.Exec(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		sql       string
		wantParts []string
	}{
		{
			name: "DB-02 reachable 命中 runs_live_artifacts 与 jobs_orphan_manifest",
			sql: `EXPLAIN SELECT j.result_manifest
				FROM runs r
				JOIN jobs j ON j.run_id = r.id
				WHERE (r.purged_at IS NULL OR r.finished_at IS NULL OR r.purged_at <= r.finished_at)
				  AND j.result_manifest IS NOT NULL
				  AND (r.purged_at IS NULL OR j.created_at >= r.purged_at)
				UNION
				SELECT result_manifest
				FROM jobs
				WHERE run_id IS NULL AND result_manifest IS NOT NULL`,
			wantParts: []string{"runs_live_artifacts", "jobs_orphan_manifest"},
		},
		{
			name: "DB-08 sweepBlobs 元组游标命中 blobs_last_ref Index Only Scan",
			sql: `EXPLAIN SELECT last_ref_at, digest FROM blobs
				WHERE last_ref_at < now() - interval '12 hours'
				  AND (last_ref_at, digest) > (now() - interval '10 days', 'a')
				ORDER BY last_ref_at, digest LIMIT 100`,
			wantParts: []string{"Index Only Scan", "blobs_last_ref"},
		},
		{
			name: "DB-03 ListAuditLog 按操作者查询命中 audit_log_actor_id",
			sql: `EXPLAIN SELECT id, actor, action, detail, created_at FROM audit_log
				WHERE lower(actor) = lower('alice') AND id < 999999
				ORDER BY id DESC LIMIT 51`,
			wantParts: []string{"audit_log_actor_id"},
		},
		{
			name: "DB-03 listAuditActors 递归松散索引扫描命中 audit_log_actor_distinct",
			sql: `EXPLAIN WITH RECURSIVE a AS (
					(SELECT actor FROM audit_log
					 WHERE NOT starts_with(lower(actor), 'runner:')
					 ORDER BY actor LIMIT 1)
					UNION ALL
					SELECT next_a.actor FROM a
					CROSS JOIN LATERAL (
						SELECT al.actor FROM audit_log al
						WHERE NOT starts_with(lower(al.actor), 'runner:') AND al.actor > a.actor
						ORDER BY al.actor LIMIT 1
					) next_a
				)
				SELECT actor FROM a LIMIT 200`,
			wantParts: []string{"Index Only Scan", "audit_log_actor_distinct"},
		},
		{
			name: "DB-03 lastLogins 命中 audit_log_login",
			sql: `EXPLAIN SELECT lower(actor), max(created_at) FROM audit_log
				WHERE action = 'login' GROUP BY lower(actor)`,
			wantParts: []string{"audit_log_login"},
		},
		{
			name: "DB-05 ListMergeQueues 命中 merge_queue_repo_pr 与 auto_tags_visible",
			sql: `EXPLAIN SELECT r.id, r.owner || '/' || r.name FROM repos r WHERE r.active
				AND (EXISTS (SELECT 1 FROM merge_queue q WHERE q.repo_id = r.id)
					OR EXISTS (SELECT 1 FROM auto_tags t WHERE t.repo_id = r.id AND NOT (t.state = 'skipped' AND t.skip_code = 'branch_not_release')))
				ORDER BY lower(r.owner), lower(r.name)`,
			wantParts: []string{"merge_queue_repo_pr", "auto_tags_visible"},
		},
		{
			name: "DB-05 autotag.ListVisible 命中 auto_tags_visible",
			sql: `EXPLAIN SELECT t.* FROM unnest(ARRAY[10::bigint, 20::bigint]) AS r(rid)
				CROSS JOIN LATERAL (
					SELECT id, repo_id FROM auto_tags
					WHERE repo_id = r.rid AND NOT (state = 'skipped' AND skip_code = 'branch_not_release')
					ORDER BY id DESC LIMIT 10
				) t ORDER BY t.repo_id, t.id DESC`,
			wantParts: []string{"auto_tags_visible"},
		},
		{
			name:      "DB-05 autotag.ForPR 命中 auto_tags_repo_pr",
			sql:       `EXPLAIN SELECT id FROM auto_tags WHERE repo_id = 10 AND pr_number = 5 ORDER BY id DESC LIMIT 1`,
			wantParts: []string{"auto_tags_repo_pr"},
		},
		{
			name:      "DB-05 mergequeue 按仓库与 PR 查历史命中 merge_queue_repo_pr",
			sql:       `EXPLAIN SELECT id FROM merge_queue WHERE repo_id = 10 AND pr_number = 5 ORDER BY id DESC LIMIT 1`,
			wantParts: []string{"merge_queue_repo_pr"},
		},
		{
			name:      "DB-13 sweepNonces 命中 auth_nonces_created_at",
			sql:       `EXPLAIN DELETE FROM auth_nonces WHERE created_at < now() - interval '10 minutes'`,
			wantParts: []string{"auth_nonces_created_at"},
		},
		{
			name: "DB-14 GetOpsInfo 命中 outbox_active_id",
			sql: `EXPLAIN SELECT count(*) FILTER (WHERE state = 'pending'), count(*) FILTER (WHERE state = 'dead')
				FROM outbox WHERE state IN ('pending', 'dead')`,
			wantParts: []string{"outbox_active_id"},
		},
		{
			name: "DB-14 outbox.List pending+dead 命中 outbox_active_id",
			sql: `EXPLAIN (SELECT id FROM outbox WHERE state = 'pending' ORDER BY id DESC LIMIT 50)
				UNION ALL
				(SELECT id FROM outbox WHERE state = 'dead' ORDER BY id DESC LIMIT 50)
				ORDER BY id DESC LIMIT 50`,
			wantParts: []string{"outbox_active_id"},
		},
		{
			name: "DB-17 LookupEnvironment 命中 environments_scope_name_ci",
			sql: `EXPLAIN SELECT id FROM environments e
				WHERE owner_id = (SELECT owner_id FROM repos WHERE id = 10)
				  AND (repo_id = 10 OR repo_id IS NULL)
				  AND lower(name) = lower('release')
				ORDER BY repo_id NULLS LAST LIMIT 1`,
			wantParts: []string{"environments_scope_name_ci"},
		},
		{
			name:      "DB-01/06 runs_repo_workflow_id",
			sql:       `EXPLAIN SELECT id FROM runs WHERE repo_id = 10 AND workflow = 'nightly.yml' ORDER BY id DESC LIMIT 10`,
			wantParts: []string{"runs_repo_workflow_id"},
		},
		{
			name: "DB-11 jobs_normal_queued_at",
			sql: `EXPLAIN SELECT id FROM jobs
				WHERE kind = 'normal'
				  AND coalesce(queued_at, created_at) >= now() - interval '7 days'
				  AND coalesce(queued_at, created_at) < now()`,
			wantParts: []string{"jobs_normal_queued_at"},
		},
		{
			name:      "DB-16 pr_plans_planned_at",
			sql:       `EXPLAIN DELETE FROM pr_plans WHERE planned_at < now() - interval '30 days'`,
			wantParts: []string{"pr_plans_planned_at"},
		},
		{
			name:      "DB-07 cloud_instances_unbilled",
			sql:       `EXPLAIN SELECT id FROM cloud_instances WHERE state IN ('terminated', 'failed') AND billed_reported = false ORDER BY id`,
			wantParts: []string{"cloud_instances_unbilled"},
		},
		{
			name:      "DB-07 cloud_instances_purge",
			sql:       `EXPLAIN DELETE FROM cloud_instances WHERE state IN ('terminated', 'failed') AND billed_reported = true AND terminated_at < now() - interval '12 hours'`,
			wantParts: []string{"cloud_instances_purge"},
		},
		{
			name:      "DB-07 cloud_instances_created",
			sql:       `EXPLAIN SELECT id FROM cloud_instances ORDER BY created_at DESC, id DESC LIMIT 50`,
			wantParts: []string{"cloud_instances_created"},
		},
		{
			name:      "DB-07 cloud_instances_tpl_booted",
			sql:       `EXPLAIN SELECT id FROM cloud_instances WHERE template_id = 1 AND booted_at IS NOT NULL ORDER BY booted_at DESC, id DESC LIMIT 20`,
			wantParts: []string{"cloud_instances_tpl_booted"},
		},
		{
			name:      "DB-07 cloud_cache_disks_unbilled",
			sql:       `EXPLAIN SELECT id FROM cloud_cache_disks WHERE state IN ('deleted', 'failed') AND billed_reported = false ORDER BY id`,
			wantParts: []string{"cloud_cache_disks_unbilled"},
		},
		{
			name:      "DB-07 cloud_cache_disks_purge",
			sql:       `EXPLAIN DELETE FROM cloud_cache_disks WHERE state IN ('deleted', 'failed') AND billed_reported = true AND deleted_at < now() - interval '12 hours'`,
			wantParts: []string{"cloud_cache_disks_purge"},
		},
		{
			name:      "DB-07 runner_cache_purges_runner",
			sql:       `EXPLAIN SELECT id FROM runner_cache_purges WHERE runner_id = 1 ORDER BY id DESC LIMIT 20`,
			wantParts: []string{"runner_cache_purges_runner"},
		},
		{
			name:      "DB-07 FK cloud_instances_runner_id",
			sql:       `EXPLAIN SELECT id FROM cloud_instances WHERE runner_id = 1`,
			wantParts: []string{"cloud_instances_runner_id"},
		},
		{
			name:      "DB-07 FK ci_runners_cloud_instance_id",
			sql:       `EXPLAIN SELECT runner_id FROM ci_runners WHERE cloud_instance_id = 1`,
			wantParts: []string{"ci_runners_cloud_instance_id"},
		},
		{
			name:      "DB-07 FK enrollment_tokens_cloud_instance_id",
			sql:       `EXPLAIN SELECT id FROM enrollment_tokens WHERE cloud_instance_id = 1`,
			wantParts: []string{"enrollment_tokens_cloud_instance_id"},
		},
		{
			name:      "DB-07 FK enrollment_tokens_runner_id",
			sql:       `EXPLAIN SELECT id FROM enrollment_tokens WHERE runner_id = 1`,
			wantParts: []string{"enrollment_tokens_runner_id"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := conn.Query(ctx, tc.sql)
			if err != nil {
				t.Fatalf("EXPLAIN 失败：%v\nSQL: %s", err, tc.sql)
			}
			plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(plan, "\n")
			t.Logf("%s\n%s", tc.name, text)
			for _, part := range tc.wantParts {
				if !strings.Contains(text, part) {
					t.Errorf("执行计划未命中 %q：\n%s", part, text)
				}
			}
		})
	}
}

func seedPlanData(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s：%v", sql, err)
		}
	}

	exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url) VALUES
		(10, 1, 100, 'alice', 'app', 'https://example.invalid/alice/app.git'),
		(20, 1, 100, 'alice', 'web', 'https://example.invalid/alice/web.git')`)
	exec(`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state, finished_at, purged_at)
		SELECT CASE WHEN g % 2 = 0 THEN 10 ELSE 20 END,
		       CASE
		         WHEN g % 80 IN (0, 1) THEN 'nightly.yml'
		         ELSE CASE (g / 2) % 4
		           WHEN 0 THEN 'ci.yml'
		           WHEN 1 THEN 'lint.yml'
		           WHEN 2 THEN 'release.yml'
		           ELSE 'docker.yml'
		         END
		       END,
		       'push', 'refs/heads/main', 's' || g, 'webhook', 'purged-' || g,
		       'succeeded', now() - interval '10 days', now() - interval '9 days'
		FROM generate_series(1, 3200) AS g`)
	exec(`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state, finished_at)
		SELECT 10, 'ci.yml', 'push', 'refs/heads/main', 'l' || g, 'webhook', 'live-' || g, 'succeeded', now() - interval '1 hour'
		FROM generate_series(1, 5) AS g`)
	exec(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest, queued_at)
		SELECT 'normal', r.id, 0, 'b', 'b', 'b', '{}', 'linux/amd64', 'host', 'succeeded', 'sha256:' || r.id, now() - interval '30 days'
		FROM runs r`)
	exec(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
		VALUES ('normal', NULL, 0, 'orphan', 'orphan', 'orphan', '{}', 'linux/amd64', 'host', 'succeeded', 'sha256:orphan')`)
	exec(`INSERT INTO blobs (digest, size, last_ref_at)
		SELECT 'sha256:' || lpad(g::text, 6, '0'), 100,
		       CASE WHEN g <= 1200 THEN now() - interval '3 days' - make_interval(secs => g) ELSE now() - interval '1 hour' END
		FROM generate_series(1, 1500) AS g`)
	exec(`INSERT INTO audit_log (actor, action, detail)
		SELECT CASE
		         WHEN g <= 450 THEN 'runner:ephemeral-' || g
		         WHEN g <= 470 THEN 'alice'
		         WHEN g <= 490 THEN 'bob'
		         ELSE 'zoe'
		       END,
		       CASE WHEN g IN (451, 471) THEN 'login' ELSE 'runner.enroll' END,
		       '{}'
		FROM generate_series(1, 500) AS g`)
	exec(`INSERT INTO auth_nonces (runner_id, nonce, created_at)
		SELECT 1, 'n-' || g, CASE WHEN g <= 20 THEN now() - interval '1 hour' ELSE now() END
		FROM generate_series(1, 400) AS g`)
	exec(`INSERT INTO outbox (kind, state, updated_at)
		SELECT 'checkrun.job',
		       CASE WHEN g <= 490 THEN 'done' WHEN g <= 495 THEN 'pending' ELSE 'dead' END,
		       now()
		FROM generate_series(1, 500) AS g`)
	exec(`INSERT INTO merge_queue (repo_id, pr_number, state, finished_at)
		SELECT CASE WHEN g % 2 = 0 THEN 10 ELSE 20 END, g, 'merged', now()
		FROM generate_series(1, 400) AS g`)
	exec(`INSERT INTO auto_tags (repo_id, sha, pr_number, source, state, skip_code)
		SELECT 10 + (g % 10), 'sha-' || g, g, 'webhook',
		       CASE WHEN g <= 40 THEN 'planned' ELSE 'skipped' END,
		       CASE WHEN g <= 40 THEN '' ELSE 'branch_not_release' END
		FROM generate_series(1, 2000) AS g`)
	exec(`INSERT INTO pr_plans (repo_id, pr_number, sha, base_ref, planned_at)
		SELECT 10, g, 'sha-' || g, 'main',
		       CASE WHEN g <= 20 THEN now() - interval '60 days' ELSE now() END
		FROM generate_series(1, 300) AS g`)
	exec(`INSERT INTO environments (owner_id, repo_id, name)
		SELECT 100 + g, CASE WHEN g % 2 = 0 THEN 10 + g ELSE NULL END, 'env-' || g
		FROM generate_series(1, 300) AS g`)
	exec(`INSERT INTO environments (owner_id, repo_id, name) VALUES (100, NULL, 'release'), (100, 10, 'release')`)
	exec(`INSERT INTO runners (id, name, public_key) VALUES (1, 'r1', '\x01'), (2, 'r2', '\x02')`)
	exec(`INSERT INTO runner_cache_purges (runner_id, state)
		SELECT CASE WHEN g <= 20 THEN 1 ELSE 2 END, 'done' FROM generate_series(1, 500) AS g`)
	exec(`INSERT INTO cloud_providers (id, name, kind) VALUES (1, 'gcp-plan', 'gcp')`)
	exec(`INSERT INTO cloud_templates (id, provider_id, name, cpu, memory_bytes, cache_disk_enabled, cache_disk_size_gb)
		VALUES (1, 1, 'tpl-plan', 2, 4294967296, true, 50)`)
	exec(`INSERT INTO cloud_instances (provider_id, template_id, name, runner_id, state, billed_reported, booted_at, terminated_at)
		SELECT 1, 1, 'inst-' || g,
		       CASE WHEN g = 1 THEN 1 WHEN g <= 200 THEN 2 ELSE NULL END,
		       CASE WHEN g <= 10 THEN 'online' ELSE 'terminated' END,
		       g > 20,
		       CASE WHEN g <= 30 THEN now() - make_interval(mins => g) ELSE NULL END,
		       CASE WHEN g > 10 THEN now() - interval '2 days' ELSE NULL END
		FROM generate_series(1, 400) AS g`)
	exec(`INSERT INTO ci_runners (runner_id, cloud_instance_id) VALUES (1, 1), (2, 2)`)
	exec(`INSERT INTO enrollment_tokens (token_hash, expires_at, runner_id, cloud_instance_id)
		SELECT 'tok-' || g, now() + interval '1 hour',
		       CASE WHEN g = 1 THEN 1 ELSE 2 END,
		       CASE WHEN g = 1 THEN 1 ELSE 2 END
		FROM generate_series(1, 300) AS g`)
	exec(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, size_gb, state, billed_reported, deleted_at)
		SELECT 1, 1, 'disk-' || g, 50, 'deleted', g > 10, now() - interval '2 days'
		FROM generate_series(1, 300) AS g`)
}
