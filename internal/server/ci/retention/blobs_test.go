package retention

import (
	"fmt"
	"testing"
	"time"
)

// TestReachableCoversLiveRerunPurgedAndOrphan 验证 DB-02 可达性查询覆盖活跃、未清理、已清理、
// 清理后重跑（进行中与已结束，含 purged_at == finished_at 边界）、孤儿 job（run_id IS NULL）与缓存条目。
func TestReachableCoversLiveRerunPurgedAndOrphan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	// 1. 活跃 run（purged_at IS NULL, finished_at IS NULL）→ 可达
	activeResult, activeFile := h.result("active-run", "9 days")
	h.job(h.run(""), "normal", activeResult)

	// 2. 未清理已结束 run（purged_at IS NULL, finished_at = 1d ago）→ 可达
	recentResult, recentFile := h.result("recent-run", "9 days")
	h.job(h.run("1 day"), "normal", recentResult)

	// 3. 已清理 run（finished_at = 8d ago, purged_at = 7d ago）→ 不可达
	purgedRun := h.run("8 days")
	purgedResult, purgedFile := h.result("purged-run", "9 days")
	h.job(purgedRun, "normal", purgedResult)
	h.exec(`UPDATE runs SET purged_at = now() - interval '7 days' WHERE id = $1`, purgedRun)

	// 4. 清理后正在重跑的 run（purged_at = 5d ago, finished_at IS NULL）：旧 job 不可达，新 job 可达
	rerunningRun := h.run("10 days")
	rerunOldResult, rerunOldFile := h.result("rerunning-old", "9 days")
	h.job(rerunningRun, "normal", rerunOldResult)
	h.exec(`UPDATE runs SET purged_at = now() - interval '5 days', state = 'active', finished_at = NULL, current_rerun = 1 WHERE id = $1`, rerunningRun)
	rerunLiveResult, rerunLiveFile := h.result("rerunning-live", "9 days")
	h.exec(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest, created_at)
		VALUES ('normal', $1, 1, 'rerun-live', 'build', 'build', '{}', 'linux/arm64', 'host', 'succeeded', $2, now() - interval '1 hour')`,
		rerunningRun, rerunLiveResult)

	// 5. 清理后重跑已结束的 run（purged_at = 5d ago, finished_at = 1d ago）：旧 job 不可达，新 job 可达
	rerunDoneRun := h.run("10 days")
	rerunDoneOldResult, rerunDoneOldFile := h.result("rerundone-old", "9 days")
	h.job(rerunDoneRun, "normal", rerunDoneOldResult)
	h.exec(`UPDATE runs SET purged_at = now() - interval '5 days', finished_at = now() - interval '1 day', current_rerun = 1 WHERE id = $1`, rerunDoneRun)
	rerunDoneNewResult, rerunDoneNewFile := h.result("rerundone-new", "9 days")
	h.exec(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest, created_at)
		VALUES ('normal', $1, 1, 'rerun-done', 'build', 'build', '{}', 'linux/arm64', 'host', 'succeeded', $2, now() - interval '2 days')`,
		rerunDoneRun, rerunDoneNewResult)

	// 6. purged_at == finished_at 边界：created_at == purged_at 的新 job 可达，早于 purged_at 的旧 job 不可达
	eqRun := h.run("10 days")
	eqOldResult, eqOldFile := h.result("eq-old", "9 days")
	h.job(eqRun, "normal", eqOldResult)
	eqAt := time.Now().UTC().Add(-2 * 24 * time.Hour).Truncate(time.Microsecond)
	h.exec(`UPDATE runs SET purged_at = $2, finished_at = $2, current_rerun = 1 WHERE id = $1`, eqRun, eqAt)
	eqNewResult, eqNewFile := h.result("eq-new", "9 days")
	h.exec(`INSERT INTO jobs (kind, run_id, rerun, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest, created_at)
		VALUES ('normal', $1, 1, 'eq-new', 'build', 'build', '{}', 'linux/arm64', 'host', 'succeeded', $2, $3)`,
		eqRun, eqNewResult, eqAt)

	// 7. 孤儿 job（run_id IS NULL, result_manifest IS NOT NULL）→ 可达
	orphanResult, orphanFile := h.result("orphan-job", "9 days")
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, result_manifest)
		VALUES ('normal', NULL, 'orphan-job', 'build', 'build', '{}', 'linux/arm64', 'host', 'succeeded', $1)`, orphanResult)

	h.collect()

	for _, d := range []string{
		activeResult, activeFile,
		recentResult, recentFile,
		rerunLiveResult, rerunLiveFile,
		rerunDoneNewResult, rerunDoneNewFile,
		eqNewResult, eqNewFile,
		orphanResult, orphanFile,
	} {
		if !h.hasBlob(d) {
			t.Errorf("可达对象 %s 被误删", d)
		}
	}
	for _, d := range []string{
		purgedResult, purgedFile,
		rerunOldResult, rerunOldFile,
		rerunDoneOldResult, rerunDoneOldFile,
		eqOldResult, eqOldFile,
	} {
		if h.hasBlob(d) {
			t.Errorf("已清理旧对象 %s 应被删除", d)
		}
	}
}

// TestSweepBlobsTupleCursorAcrossBatches 验证 DB-08 的 (last_ref_at, digest) 元组游标在跨 blobBatch 边界
// 且存在大量相同 last_ref_at 时既不漏删也不重复删，同时保留未过期对象。
func TestSweepBlobsTupleCursorAcrossBatches(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	const totalSameTime = blobBatch + 15
	sameTime := time.Now().UTC().Add(-9 * 24 * time.Hour).Truncate(time.Microsecond)
	earlierTime := sameTime.Add(-time.Hour)
	laterExpiredTime := sameTime.Add(time.Hour)

	// 跨过 1000 批边界的同时间戳记录：前 blobBatch+5 条为可达（占位），后 10 条为不可达过期对象。
	// 使用按字典序递增的 sha256 占位 digest 写入 blobs 表，其中不可达对象真实落盘 CAS。
	h.exec(`INSERT INTO blobs (digest, size, last_ref_at)
		SELECT 'sha256:00' || lpad(g::text, 62, '0'), 16, $1
		FROM generate_series(1, $2::int) AS g`, sameTime, blobBatch+5)
	// 让这 1005 条占位 digest 通过 action_cache 标记为可达（markResult 遇到不存在的 manifest 会保留 digest 本身）。
	h.exec(`INSERT INTO action_cache (action_key, manifest_digest, producer_job_id, created_at)
		SELECT 'keep-' || g, 'sha256:00' || lpad(g::text, 62, '0'), 1, now()
		FROM generate_series(1, $1::int) AS g`, blobBatch+5)

	var wantDeleted []string
	// 1) 同时间戳但位于第 2 批（越过 1000 边界）的 10 个不可达对象
	for i := range totalSameTime - (blobBatch + 5) {
		d := h.blob([]byte(fmt.Sprintf("same-ts-dead-%d", i)), "9 days")
		h.exec(`UPDATE blobs SET last_ref_at = $2 WHERE digest = $1`, d, sameTime)
		wantDeleted = append(wantDeleted, d)
	}
	// 2) 更早时间戳和更晚（但仍过期）时间戳的不可达对象
	for i := range 3 {
		dEarly := h.blob([]byte(fmt.Sprintf("early-dead-%d", i)), "9 days")
		h.exec(`UPDATE blobs SET last_ref_at = $2 WHERE digest = $1`, dEarly, earlierTime)
		wantDeleted = append(wantDeleted, dEarly)

		dLate := h.blob([]byte(fmt.Sprintf("late-dead-%d", i)), "9 days")
		h.exec(`UPDATE blobs SET last_ref_at = $2 WHERE digest = $1`, dLate, laterExpiredTime)
		wantDeleted = append(wantDeleted, dLate)
	}
	// 3) 未过期对象
	fresh := h.blob([]byte("fresh-keep"), "1 hour")

	res := h.collect()
	if res.Blobs != len(wantDeleted) {
		t.Fatalf("删除对象数 = %d，期望 %d", res.Blobs, len(wantDeleted))
	}
	for _, d := range wantDeleted {
		if h.hasBlob(d) {
			t.Errorf("跨批过期对象 %s 应被删除", d)
		}
	}
	if !h.hasBlob(fresh) {
		t.Errorf("未过期对象 %s 不应被删除", fresh)
	}
	var kept int
	h.scan(`SELECT count(*) FROM blobs WHERE digest LIKE 'sha256:00%'`, &kept)
	if kept != blobBatch+5 {
		t.Errorf("可达对象剩余 %d，期望 %d", kept, blobBatch+5)
	}
}
