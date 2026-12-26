package runnerapi

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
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
	badOut := putJSONBlob(t, h, cas.OutputManifest{Schema: "wrong.v0"})
	badRes := putJSONBlob(t, h, cas.ResultManifest{Schema: cas.ResultSchema, Outputs: map[string]string{"dist": badOut}})
	if err := h.svc.verifyResult(t.Context(), badRes); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("错误的 output manifest schema 应被拒绝，实际 %v", err)
	}

	content := []byte("artifact-bytes")
	fileDigest := cas.Digest(content)
	if _, err := h.cas.Put(t.Context(), fileDigest, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(t.Context(), `INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, $2, now() - interval '24 hours')`, fileDigest, len(content)); err != nil {
		t.Fatal(err)
	}
	goodOut := putJSONBlob(t, h, cas.OutputManifest{
		Schema: cas.OutputSchema,
		Files:  []cas.FileEntry{{Path: "bin", Digest: fileDigest, Size: int64(len(content))}},
	})
	goodRes := putJSONBlob(t, h, cas.ResultManifest{Schema: cas.ResultSchema, Outputs: map[string]string{"dist": goodOut}})

	if err := h.svc.verifyResult(t.Context(), goodRes); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{goodRes, goodOut, fileDigest} {
		var fresh bool
		if err := h.db.QueryRow(t.Context(), `SELECT last_ref_at > now() - interval '1 minute' FROM blobs WHERE digest=$1`, d).Scan(&fresh); err != nil {
			t.Fatal(err)
		}
		if !fresh {
			t.Fatalf("verifyResult 应刷新对象 %s 的 last_ref_at", d)
		}
	}
}
