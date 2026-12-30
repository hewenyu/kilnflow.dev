package runnerapi

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

func putJSONBlob(t *testing.T, h *harness, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	d := cas.Digest(b)
	if _, err := h.cas.Put(t.Context(), d, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(t.Context(), `INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, $2, now() - interval '24 hours')
		ON CONFLICT (digest) DO UPDATE SET last_ref_at = now() - interval '24 hours'`, d, len(b)); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestVerifyResultChecksOutputSchemaAndRefreshesBlobRefs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	_, ref := h.claimOne(r)

	badOut := putJSONBlob(t, h, cas.OutputManifest{Schema: "wrong.v0"})
	badRes := putJSONBlob(t, h, cas.ResultManifest{Schema: cas.ResultSchema, Outputs: map[string]string{"dist": badOut}})
	if _, err := h.svc.verifyResult(t.Context(), badRes); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("错误的 output manifest schema 应被拒绝，实际 %v", err)
	}

	content := []byte("artifact-bytes")
	fileDigest := cas.Digest(content)
	if _, err := h.cas.Put(t.Context(), fileDigest, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	// 故意不为 fileDigest 预写 blobs 行，验证 Complete 事务自动补齐缺失行且支持同 digest 多文件去重。
	goodOut := putJSONBlob(t, h, cas.OutputManifest{
		Schema: cas.OutputSchema,
		Files: []cas.FileEntry{
			{Path: "bin", Digest: fileDigest, Size: int64(len(content))},
			{Path: "bin-copy", Digest: fileDigest, Size: int64(len(content))},
		},
	})
	goodRes := putJSONBlob(t, h, cas.ResultManifest{Schema: cas.ResultSchema, Outputs: map[string]string{"dist": goodOut}})

	// verifyResult 纯只读，不得提前刷新 blobs.last_ref_at。
	refs, err := h.svc.verifyResult(t.Context(), goodRes)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 3 {
		t.Fatalf("去重后 blobRef 数量 = %d，期望 3", len(refs))
	}
	for _, d := range []string{goodRes, goodOut} {
		var fresh bool
		if err := h.db.QueryRow(t.Context(), `SELECT last_ref_at > now() - interval '1 minute' FROM blobs WHERE digest=$1`, d).Scan(&fresh); err != nil {
			t.Fatal(err)
		}
		if fresh {
			t.Fatalf("verifyResult 不应提前刷新对象 %s 的 last_ref_at", d)
		}
	}

	// 过期 epoch 的 Complete 必须返回 STALE_EPOCH 且不刷新 blobs.last_ref_at。
	staleRef := &runnerv1.AttemptRef{AttemptId: ref.AttemptId, Epoch: ref.Epoch + 1}
	if err := r.complete(&runnerv1.CompleteRequest{
		Ref:                  staleRef,
		Outcome:              runnerv1.Outcome_OUTCOME_SUCCEEDED,
		ResultManifestDigest: goodRes,
	}); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("过期 Complete 应返回 STALE_EPOCH，实际 %v", err)
	}
	for _, d := range []string{goodRes, goodOut} {
		var fresh bool
		if err := h.db.QueryRow(t.Context(), `SELECT last_ref_at > now() - interval '1 minute' FROM blobs WHERE digest=$1`, d).Scan(&fresh); err != nil {
			t.Fatal(err)
		}
		if fresh {
			t.Fatalf("过期 Complete 不应刷新对象 %s 的 last_ref_at", d)
		}
	}

	// 正常 Complete 在结束事务内刷新已有对象并补齐缺失的 blobs 行。
	if err := r.complete(&runnerv1.CompleteRequest{
		Ref:                  ref,
		Outcome:              runnerv1.Outcome_OUTCOME_SUCCEEDED,
		ResultManifestDigest: goodRes,
	}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{goodRes, goodOut, fileDigest} {
		var size int64
		var fresh bool
		if err := h.db.QueryRow(t.Context(), `SELECT size, last_ref_at > now() - interval '1 minute' FROM blobs WHERE digest=$1`, d).Scan(&size, &fresh); err != nil {
			t.Fatalf("Complete 后对象 %s 应存在 blobs 记录：%v", d, err)
		}
		if !fresh || size <= 0 {
			t.Fatalf("Complete 后对象 %s 状态异常：size=%d fresh=%v", d, size, fresh)
		}
	}
}
