package db_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
)

// 0034：按 (repo_id, sha) 读取 run 时用索引 runs_repo_sha，只读这个 commit 的行。
func TestMigrate_RepoSHAIndexes(t *testing.T) {
	t.Parallel()
	pool := open(t, pgtest.URL(t))
	ctx := t.Context()
	const rows = 4000
	for _, sql := range []string{
		`INSERT INTO repos (id, installation_id, owner_id, owner, name, default_branch, clone_url) VALUES (42, 1, 1, 'alice', 'demo', 'main', '')`,
		`INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, pr_number, state)
		 SELECT 42, 'ci.yml', 'pull_request', 'refs/pull/1/head', md5(g::text), 'webhook', 'd' || g, g / 10, 'succeeded'
		 FROM generate_series(1, $1::int) g`,
	} {
		args := []any{}
		if strings.Contains(sql, "$1") {
			args = append(args, rows)
		}
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s：%v", sql, err)
		}
	}
	if _, err := pool.Exec(ctx, `ANALYZE runs`); err != nil {
		t.Fatal(err)
	}
	sha := queryString(t, pool, `SELECT md5('7')`)
	r, err := pool.Query(ctx, `EXPLAIN SELECT id, state FROM runs WHERE repo_id=$1 AND sha=$2 AND event='pull_request'`, 42, sha)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(r, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); !strings.Contains(plan, "runs_repo_sha") {
		t.Errorf("应使用索引 runs_repo_sha：\n%s", plan)
	}
}
