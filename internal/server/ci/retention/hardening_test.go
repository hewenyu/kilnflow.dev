package retention

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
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
