package migrations_test

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/db"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/migrations"
)

func TestCacheDiskDiagnosticsUpgradeFrom0070(t *testing.T) {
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
		if v >= 71 {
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

	var provID, tplID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint) VALUES ('gcp-71', 'gcp', 'wif:71') RETURNING id`).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, platforms, cpu, memory_bytes, cache_disk_enabled, cache_disk_size_gb)
		VALUES ($1, 'tpl-71', '{linux/amd64}', 4, 8589934592, true, 60) RETURNING id`, provID).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state) VALUES ($1, $2, 'inst-71', 'booting')`, provID, tplID); err != nil {
		t.Fatal(err)
	}

	seedSQL := `INSERT INTO cloud_cache_disks
		(provider_id, template_id, name, zone, provider_ref, size_gb, state, boot_failures, cooldown_until, deleted_at, last_error)
		VALUES
		($1,$2,'idle-polluted','us-central1-a','ref-1',60,'idle',0,NULL,NULL,'stockout：可用区 us-central1-a 创建实例失败：ZONE_RESOURCE_POOL_EXHAUSTED'),
		($1,$2,'idle-past-cool','us-central1-a','ref-2',60,'idle',0,now() - interval '1 minute',NULL,'quota：配额不足'),
		($1,$2,'idle-active-cool','us-central1-a','ref-3',60,'idle',0,now() + interval '1 minute',NULL,'stockout：保留冷却中错误'),
		($1,$2,'idle-bf1','us-central1-a','ref-4',60,'idle',1,NULL,NULL,'stockout：保留有启动失败盘错误'),
		($1,$2,'idle-disk-err','us-central1-a','ref-5',60,'idle',0,NULL,NULL,'disk_in_use：RESOURCE_IN_USE'),
		($1,$2,'del-manual','us-central1-a','ref-6',60,'deleting',0,NULL,NULL,'管理员手动删除'),
		($1,$2,'del-pool-cap','us-central1-a','ref-7',60,'deleted',0,NULL,now(),'超出缓存盘池数量上限，按最近使用时间淘汰'),
		($1,$2,'del-idle-exp','us-central1-a','ref-8',60,'deleting',0,NULL,NULL,'闲置超过保留期自动清理'),
		($1,$2,'del-expired-legacy','us-central1-a','ref-8b',60,'deleted',0,NULL,now(),'过期清理'),
		($1,$2,'del-cfg-mismatch','us-central1-a','ref-9a',60,'deleting',0,NULL,NULL,'缓存盘池配置不匹配，标记销毁'),
		($1,$2,'del-cfg-change','us-central1-a','ref-9b',60,'deleted',0,NULL,now(),'模板缓存盘配置已变更，释放后销毁'),
		($1,$2,'del-toxic','us-central1-a','ref-10',60,'deleted',2,NULL,now(),'连续 2 次启动未上线，触发毒盘熔断淘汰'),
		($1,$2,'del-real-err','us-central1-a','ref-11',60,'deleting',0,NULL,NULL,'disk_in_use：云盘仍被挂载'),
		($1,$2,'fail-noref','','',60,'failed',0,NULL,now(),'stockout：建机失败'),
		($1,$2,'fail-withref','us-central1-a','ref-12',60,'failed',0,NULL,now(),'transient：远端错误')`
	if _, err := pool.Exec(ctx, seedSQL, provID, tplID); err != nil {
		t.Fatal(err)
	}

	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("升级到 0071 失败：%v", err)
	}

	var fallbackNote string
	if err := pool.QueryRow(ctx, `SELECT zone_fallback_note FROM cloud_instances WHERE name='inst-71'`).Scan(&fallbackNote); err != nil || fallbackNote != "" {
		t.Fatalf("cloud_instances.zone_fallback_note 默认值异常：got=%q err=%v", fallbackNote, err)
	}

	want := map[string][2]string{
		"idle-polluted":      {"", ""},
		"idle-past-cool":     {"", ""},
		"idle-active-cool":   {"", "stockout：保留冷却中错误"},
		"idle-bf1":           {"", "stockout：保留有启动失败盘错误"},
		"idle-disk-err":      {"", "disk_in_use：RESOURCE_IN_USE"},
		"del-manual":         {"manual_delete", ""},
		"del-pool-cap":       {"pool_cap", ""},
		"del-idle-exp":       {"idle_expired", ""},
		"del-expired-legacy": {"idle_expired", ""},
		"del-cfg-mismatch":   {"config_mismatch", ""},
		"del-cfg-change":     {"config_mismatch", ""},
		"del-toxic":          {"toxic_boot_failures", "连续 2 次启动未上线，触发毒盘熔断淘汰"},
		"del-real-err":       {"", "disk_in_use：云盘仍被挂载"},
		"fail-noref":         {"create_failed", "stockout：建机失败"},
		"fail-withref":       {"", "transient：远端错误"},
	}
	checkAll := func(phase string) {
		t.Helper()
		for name, exp := range want {
			var reason, lastErr string
			if err := pool.QueryRow(ctx, `SELECT deletion_reason, last_error FROM cloud_cache_disks WHERE name=$1`, name).Scan(&reason, &lastErr); err != nil {
				t.Fatalf("[%s] 查询 %s：%v", phase, name, err)
			}
			if reason != exp[0] || lastErr != exp[1] {
				t.Errorf("[%s] %s 迁移回填不符：got=(reason=%q, err=%q) want=(reason=%q, err=%q)", phase, name, reason, lastErr, exp[0], exp[1])
			}
		}
	}
	checkAll("first-migrate")

	// 重放 0071 中的 UPDATE 回填语句，验证历史清理与回填幂等。
	raw, err := migrations.FS.ReadFile("0071_cache_disk_diagnostics.sql")
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(string(raw), "UPDATE cloud_cache_disks")
	if idx < 0 {
		t.Fatal("0071 迁移缺少 UPDATE 回填语句")
	}
	if _, err := pool.Exec(ctx, string(raw)[idx:]); err != nil {
		t.Fatalf("重放 0071 回填 SQL 失败：%v", err)
	}
	checkAll("idempotent-replay")
}
