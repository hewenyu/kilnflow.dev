package server

import (
	"testing"
	"time"
)

func TestServerRetentionPurgesStalePRPlans(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ctx := t.Context()

	if _, err := s.db.Exec(ctx, `INSERT INTO pr_plans (repo_id, pr_number, sha, base_ref, planned_at) VALUES
		(10, 1, 'old-stale', 'main', $1),
		(10, 2, 'old-queued', 'main', $1),
		(10, 3, 'fresh', 'main', $2)`,
		time.Now().Add(-45*24*time.Hour), time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO merge_queue (repo_id, pr_number, state) VALUES (10, 2, 'queued')`); err != nil {
		t.Fatal(err)
	}

	res, err := s.retention.Collect(ctx)
	if err != nil {
		t.Fatalf("Collect：%v", err)
	}
	if res.Domains["pr_plans"] != 1 {
		t.Fatalf("Server retention Domains = %v，期望 pr_plans=1", res.Domains)
	}
	var left int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM pr_plans`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 2 {
		t.Fatalf("剩余 pr_plans = %d，期望 2（保留排队中与未过期的记录）", left)
	}
}
