package toolchain

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseLockRejectsShortDigest(t *testing.T) {
	t.Parallel()
	_, err := ParseLock([]byte("[go]\nversion = \"1.25.0\"\n\"linux/amd64\" = \"sha256:abcd\"\n"))
	if err == nil || !strings.Contains(err.Error(), "64") {
		t.Fatalf("非法的短 sha256 摘要应被拒绝，实际 %v", err)
	}
}

func TestGetTextRejectsOversizedBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", maxTextSize+10)))
	}))
	t.Cleanup(srv.Close)
	sc := &sourceScope{ins: &Installer{client: srv.Client()}}
	if _, err := sc.getText(t.Context(), srv.URL); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超限文本响应应显式报错，实际 %v", err)
	}
}
