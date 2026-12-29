package npm

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"testing"
)

func TestJoinMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   []any
		want string
	}{
		{[]any{"Not found", nil}, "Not found"},
		{[]any{nil, "boom"}, "boom"},
		{[]any{"forbidden", "no access"}, "forbidden：no access"},
		{[]any{"same", "same"}, "same"},
		{[]any{map[string]any{"code": "E1"}, nil}, `{"code":"E1"}`},
	}
	for _, tt := range tests {
		if got := joinMessage(tt.in...); got != tt.want {
			t.Errorf("joinMessage(%v) = %q，期望 %q", tt.in, got, tt.want)
		}
	}
}

func TestStreamPublishBodyPlaceholderInPackageName(t *testing.T) {
	t.Parallel()
	const pkgName = "@acme/pkg__kiln_tarball_data__"
	tarball := []byte("kiln-tarball-content-1234567890")
	file := pkgName + "-1.0.0.tgz"
	att := map[string]any{"content_type": "application/octet-stream", "length": int64(len(tarball))}
	doc := map[string]any{
		"_id":          pkgName,
		"name":         pkgName,
		"description":  "__kiln_tarball_data__",
		"_attachments": map[string]any{file: att},
	}
	size, openBody, err := streamPublishBody(doc, att, int64(len(tarball)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(tarball)), nil
	})
	if err != nil {
		t.Fatalf("streamPublishBody: %v", err)
	}
	rc, err := openBody()
	if err != nil {
		t.Fatalf("openBody: %v", err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if size != int64(len(body)) {
		t.Fatalf("size = %d，实际长度 = %d", size, len(body))
	}
	var parsed struct {
		ID          string `json:"_id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Attachments map[string]struct {
			Data string `json:"data"`
		} `json:"_attachments"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("Unmarshal: %v\nbody=%s", err, body)
	}
	if parsed.ID != pkgName || parsed.Name != pkgName || parsed.Description != "__kiln_tarball_data__" {
		t.Fatalf("字段被误替换: %+v", parsed)
	}
	got, err := base64.StdEncoding.DecodeString(parsed.Attachments[file].Data)
	if err != nil || !bytes.Equal(got, tarball) {
		t.Fatalf("attachment 解码不符: err=%v got=%q", err, got)
	}
}
