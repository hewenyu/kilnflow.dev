package npm_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/npm"
)

func TestPublishStreamingOpenTarball(t *testing.T) {
	t.Parallel()
	tarball := bytes.Repeat([]byte("kiln-npm-stream-payload-"), 256)
	wantIntegrity := npm.Integrity(tarball)
	wantShasum := npm.Shasum(tarball)

	var (
		gotContentLength int64
		gotBody          []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentLength = r.ContentLength
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL, token)
	err := c.Publish(t.Context(), &npm.PublishRequest{
		Name:        name,
		Version:     "1.2.3",
		Manifest:    map[string]any{"name": name, "description": "__kiln_tarball_data__"},
		OpenTarball: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(tarball)), nil },
		TarballSize: int64(len(tarball)),
		Integrity:   wantIntegrity,
		Shasum:      wantShasum,
		DistTag:     "latest",
		Access:      npm.AccessPublic,
	})
	if err != nil {
		t.Fatalf("流式发布失败: %v", err)
	}
	if gotContentLength != int64(len(gotBody)) {
		t.Fatalf("Content-Length = %d，实际正文长度 = %d", gotContentLength, len(gotBody))
	}

	var doc struct {
		Description string `json:"description"`
		Versions    map[string]struct {
			Dist npm.Dist `json:"dist"`
		} `json:"versions"`
		Attachments map[string]struct {
			Data   string `json:"data"`
			Length int64  `json:"length"`
		} `json:"_attachments"`
	}
	if err := json.Unmarshal(gotBody, &doc); err != nil {
		t.Fatalf("解析发布正文失败: %v", err)
	}
	if doc.Description != "__kiln_tarball_data__" {
		t.Fatalf("description 被误替换: %q", doc.Description)
	}
	v := doc.Versions["1.2.3"]
	if v.Dist.Integrity != wantIntegrity || v.Dist.Shasum != wantShasum {
		t.Fatalf("dist 校验字段不匹配: %+v", v.Dist)
	}
	att := doc.Attachments[name+"-1.2.3.tgz"]
	if att.Length != int64(len(tarball)) {
		t.Fatalf("attachment length = %d，预期 %d", att.Length, len(tarball))
	}
	decoded, err := base64.StdEncoding.DecodeString(att.Data)
	if err != nil || !bytes.Equal(decoded, tarball) {
		t.Fatalf("attachment 解码不匹配: err=%v, len=%d", err, len(decoded))
	}
}
