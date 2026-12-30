package retention

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
)

type failingDeleteCAS struct {
	Blobs
	failDigest string
}

func (f *failingDeleteCAS) Delete(ctx context.Context, digest string) error {
	if digest == f.failDigest {
		return errors.New("simulated delete error")
	}
	return f.Blobs.Delete(ctx, digest)
}

func TestDeadOutboxRetainedSevenDays(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.c.cfg.Retention = 24 * time.Hour
	h.exec(`INSERT INTO outbox (kind, state, updated_at) VALUES
		('k', 'done', now() - interval '2 days'),
		('k', 'dead', now() - interval '2 days'),
		('k', 'dead', now() - interval '8 days')`)
	if _, err := h.c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	var doneLeft, deadLeft int
	h.scan(`SELECT count(*) FROM outbox WHERE state='done'`, &doneLeft)
	h.scan(`SELECT count(*) FROM outbox WHERE state='dead'`, &deadLeft)
	if doneLeft != 0 || deadLeft != 1 {
		t.Fatalf("done 应清理且 2 天前的 dead 应保留：done=%d dead=%d", doneLeft, deadLeft)
	}
}

func TestDelayedDeadOutboxRetainedFullSevenDays(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.c.cfg.Retention = 12 * time.Hour

	w := outbox.NewWriter(true)
	if err := h.db.Tx(t.Context(), func(tx pgx.Tx) error {
		return w.Enqueue(t.Context(), tx, "delayed-dead-key", "test.delayed", map[string]int{"n": 1})
	}); err != nil {
		t.Fatal(err)
	}
	// 模拟入队 8 天前，长期重试后此刻到达第 20 次失败转入 dead。
	h.exec(`UPDATE outbox SET attempts=19, next_attempt_at=now(), updated_at=now() - interval '8 days' WHERE dedupe_key='delayed-dead-key'`)

	worker := outbox.NewWorker(outbox.Deps{DB: h.db, Hub: notify.NewHub(), Log: slog.New(slog.DiscardHandler)})
	worker.Handle("test.delayed", func(context.Context, []byte) error {
		return errors.New("permanent boom")
	})
	worker.DeliverDue(t.Context())

	if _, err := h.c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	var left int
	h.scan(`SELECT count(*) FROM outbox WHERE dedupe_key='delayed-dead-key' AND state='dead'`, &left)
	if left != 1 {
		t.Fatalf("入队超过 7 天后才转入 dead 的记录不应被立即清理，剩余 %d", left)
	}

	h.exec(`UPDATE outbox SET updated_at=now() - interval '8 days' WHERE dedupe_key='delayed-dead-key'`)
	if _, err := h.c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.scan(`SELECT count(*) FROM outbox WHERE dedupe_key='delayed-dead-key'`, &left)
	if left != 0 {
		t.Fatalf("dead 满 7 天后应被清理，剩余 %d", left)
	}
}

func TestPurgeRunDeletesLogsOnlyAfterCommit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := h.run("9 days")
	a1 := h.attempt(h.job(id, "normal", ""))
	a2 := h.attempt(h.job(id, "normal", ""))

	rollbackErr := errors.New("abort tx")
	err := h.db.Tx(t.Context(), func(tx pgx.Tx) error {
		plan, err := h.c.purgeRun(t.Context(), tx, id, time.Now().Add(-testRetention))
		if err != nil {
			return err
		}
		if !plan.purged || len(plan.logIDs) != 2 {
			t.Fatalf("plan = %+v，期望 purged=true 且 2 份日志", plan)
		}
		if !h.hasLog(a1) || !h.hasLog(a2) {
			t.Fatal("事务尚未提交前不应删除磁盘日志文件")
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("期望回滚错误，实际 %v", err)
	}
	if !h.hasLog(a1) || !h.hasLog(a2) {
		t.Fatal("事务回滚后日志文件必须保持存在")
	}

	res := h.collect()
	if res.Runs != 1 || res.Logs != 2 {
		t.Fatalf("提交后清理结果 = %+v，期望 runs=1 logs=2", res)
	}
	if h.hasLog(a1) || h.hasLog(a2) {
		t.Fatal("提交并清理后日志文件应被删除")
	}
}

func TestCollectRetiresExpiredOIDCKeys(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	var mu sync.Mutex
	now := time.Now().UTC().Add(-2 * time.Hour)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	mk := make([]byte, secretbox.KeySize)
	for i := range mk {
		mk[i] = byte(i + 1)
	}
	iss := oidc.New(h.db, oidc.Config{
		PublicURL:    "https://ci.kilnflow.dev",
		MasterKey:    mk,
		RetireWindow: time.Hour,
		Now:          nowFn,
	})
	h.c.purgers = append(h.c.purgers, iss)

	first, err := iss.EnsureActiveKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iss.RotateKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	if res := h.collect(); res.Domains["oidc_retired_keys"] != 0 || res.Domains["oidc_deleted_keys"] != 0 {
		t.Fatalf("未过窗口时不应归档或删除 OIDC 密钥：%+v", res.Domains)
	}

	// 推进到重叠窗口之后，但 expires_at 仍在 testRetention（7天）保留期内：转 retired、密文清空、行保留。
	mu.Lock()
	now = time.Now().UTC()
	mu.Unlock()

	res := h.collect()
	if res.Domains["oidc_retired_keys"] != 1 || res.Domains["oidc_deleted_keys"] != 0 {
		t.Fatalf("过重叠期未过 cutoff 时应仅归档 1 把密钥：%+v", res.Domains)
	}
	var ct, dek []byte
	if err := h.db.QueryRow(t.Context(), `SELECT private_key_ct, private_key_dek FROM oidc_signing_keys WHERE kid=$1 AND state='retired'`, first.Kid).Scan(&ct, &dek); err != nil {
		t.Fatalf("retired 密钥行应保留：%v", err)
	}
	if len(ct) != 0 || len(dek) != 0 {
		t.Fatalf("retired 密钥私钥密文应清空：ct=%d dek=%d", len(ct), len(dek))
	}

	// expires_at 超过 cutoff 后物理删除。
	h.exec(`UPDATE oidc_signing_keys SET expires_at = now() - interval '8 days' WHERE kid=$1`, first.Kid)
	res = h.collect()
	if res.Domains["oidc_deleted_keys"] != 1 {
		t.Fatalf("过 cutoff 后应物理删除 1 把 retired 密钥：%+v", res.Domains)
	}
	var left int
	h.scan(`SELECT count(*) FROM oidc_signing_keys WHERE kid=$1`, &left, first.Kid)
	if left != 0 {
		t.Fatalf("物理删除后不应残留旧密钥行，剩余 %d", left)
	}
}

func TestSweepWorkDirsSkipsRunningPublishJobs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	runID := h.run("")
	runningJob := h.job(runID, "publish", "")
	h.exec(`UPDATE jobs SET state='running' WHERE id=$1`, runningJob)
	doneJob := h.job(runID, "publish", "")

	old := time.Now().Add(-9 * 24 * time.Hour)
	makeOldDir := func(name string) string {
		dir := filepath.Join(h.work, name)
		if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	runningDir := makeOldDir(strconv.FormatInt(runningJob, 10))
	doneDir := makeOldDir(strconv.FormatInt(doneJob, 10))
	orphanIDDir := makeOldDir("999999")
	miscDir := makeOldDir("leftover-misc")

	res := h.collect()
	if res.WorkDirs != 3 {
		t.Fatalf("清理工作目录数 = %d，期望 3（保留运行中发布 job）", res.WorkDirs)
	}
	if _, err := os.Stat(runningDir); err != nil {
		t.Fatalf("运行中发布 job 的工作目录不应被删除：%v", err)
	}
	for _, dir := range []string{doneDir, orphanIDDir, miscDir} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("非运行中超期工作目录 %s 应被删除：%v", dir, err)
		}
	}
}

func TestSweepBlobsContinuesAfterSingleDeleteError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d1 := h.putBlob("first")
	d2 := h.putBlob("second")
	if d1 > d2 {
		d1, d2 = d2, d1
	}
	h.exec(`UPDATE blobs SET last_ref_at = now() - interval '8 days' WHERE digest IN ($1, $2)`, d1, d2)
	h.c.cas = &failingDeleteCAS{Blobs: h.cas, failDigest: d1}
	res, err := h.c.Collect(t.Context())
	if err == nil {
		t.Fatal("单个对象删除失败时应返回聚合错误")
	}
	if !h.hasBlob(d1) {
		t.Fatalf("失败对象 %s 不应被移除", d1)
	}
	if h.hasBlob(d2) || res.Blobs != 1 {
		t.Fatalf("其余过期对象 %s 应继续被清理：has=%v blobs=%d", d2, h.hasBlob(d2), res.Blobs)
	}
}

func (h *harness) putBlob(content string) string {
	h.t.Helper()
	d := cas.Digest([]byte(content))
	if _, err := h.cas.Put(h.t.Context(), d, strings.NewReader(content)); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, $2, now())`, d, len(content))
	return d
}
