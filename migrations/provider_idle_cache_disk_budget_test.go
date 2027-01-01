package migrations_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
)

func TestProviderMaxIdleCacheDisksSchema(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// 默认值为 NULL（跟随 max_instances）。
	var defVal *int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint)
		VALUES ('gcp-budget-null', 'gcp', 'wif:null') RETURNING max_idle_cache_disks`).Scan(&defVal); err != nil {
		t.Fatal(err)
	}
	if defVal != nil {
		t.Fatalf("max_idle_cache_disks 默认应为 NULL，实际 %d", *defVal)
	}

	// 允许显式写入 0（零空闲留盘）和正整数 N。
	var zeroVal, posVal *int
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint, max_idle_cache_disks)
		VALUES ('gcp-budget-zero', 'gcp', 'wif:zero', 0) RETURNING max_idle_cache_disks`).Scan(&zeroVal); err != nil {
		t.Fatal(err)
	}
	if zeroVal == nil || *zeroVal != 0 {
		t.Fatalf("max_idle_cache_disks=0 读回异常：%v", zeroVal)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint, max_idle_cache_disks)
		VALUES ('gcp-budget-pos', 'gcp', 'wif:pos', 5) RETURNING max_idle_cache_disks`).Scan(&posVal); err != nil {
		t.Fatal(err)
	}
	if posVal == nil || *posVal != 5 {
		t.Fatalf("max_idle_cache_disks=5 读回异常：%v", posVal)
	}

	// 负数必须触发 CHECK 约束 23514。
	if _, err := pool.Exec(ctx, `INSERT INTO cloud_providers (name, kind, credentials_hint, max_idle_cache_disks)
		VALUES ('gcp-budget-neg', 'gcp', 'wif:neg', -1)`); !isPGCode(err, "23514") {
		t.Fatalf("负数 max_idle_cache_disks 应触发 CHECK 约束 23514，实际 %v", err)
	}
}
