package mergequeue

import (
	"slices"
	"testing"
	"time"
)

func TestPurgePRPlans(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	h.svc.now = func() time.Time { return now }

	insertPlan := func(pr int, sha string, age time.Duration) {
		t.Helper()
		h.exec(`INSERT INTO pr_plans (repo_id, pr_number, sha, base_ref, planned_at)
			VALUES ($1, $2, $3, 'main', $4)`, repoID, pr, sha, now.Add(-age))
	}

	insertPlan(1, "sha-recent-5d", 5*24*time.Hour)
	insertPlan(2, "sha-within-29d", 29*24*time.Hour)
	insertPlan(3, "sha-old-no-queue", 35*24*time.Hour)
	insertPlan(4, "sha-old-merged", 40*24*time.Hour)
	insertPlan(5, "sha-old-queued", 45*24*time.Hour)

	h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, finished_at) VALUES ($1, 4, 'merged', now())`, repoID)
	h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state) VALUES ($1, 5, 'queued')`, repoID)

	// 即使全局 retention cutoff 是 12 小时，pr_plans 仍遵守最低 30 天保留期，并保护正在排队中的 PR #5。
	res, err := h.svc.Purge(h.ctx, now.Add(-12*time.Hour))
	if err != nil {
		t.Fatalf("Purge：%v", err)
	}
	if res["pr_plans"] != 2 {
		t.Fatalf("清理结果 = %v，期望清理 2 条（PR #3 与已合并的 PR #4）", res)
	}

	rows, err := h.db.Query(h.ctx, `SELECT pr_number FROM pr_plans ORDER BY pr_number`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kept []int
	for rows.Next() {
		var pr int
		if err := rows.Scan(&pr); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, pr)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []int{1, 2, 5}; !slices.Equal(kept, want) {
		t.Fatalf("保留的 pr_plans PR 号 = %v，期望 %v", kept, want)
	}

	// 再次调用无过期记录时返回 nil（避免写入空审计日志）。
	if again, err := h.svc.Purge(h.ctx, now.Add(-12*time.Hour)); err != nil || again != nil {
		t.Fatalf("无过期记录时应返回 nil, nil：got=%v err=%v", again, err)
	}

	// 当调用方配置的 cutoff 比 30 天更长（如 60 天）时，遵守更长保留期不误删 45 天记录。
	insertPlan(6, "sha-45d-custom-retention", 45*24*time.Hour)
	if res, err := h.svc.Purge(h.ctx, now.Add(-60*24*time.Hour)); err != nil || res != nil {
		t.Fatalf("60 天 cutoff 不应清理 45 天记录：got=%v err=%v", res, err)
	}
}
