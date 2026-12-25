package db_test

import (
	"fmt"
	"io/fs"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/migrations"
)

func databaseAt(t *testing.T, before int) string {
	t.Helper()
	u := emptyDatabase(t)
	exec(t, u, `CREATE TABLE schema_migrations (version int PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		var v int
		if _, err := fmt.Sscanf(n, "%d_", &v); err != nil {
			t.Fatal(err)
		}
		if v >= before {
			break
		}
		body, err := migrations.FS.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, u, string(body))
		exec(t, u, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, v, n)
	}
	return u
}

func queryString(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(t.Context(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("%s：%v", sql, err)
	}
	return s
}
