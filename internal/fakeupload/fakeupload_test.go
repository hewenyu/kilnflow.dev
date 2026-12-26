package fakeupload_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/fakeupload"
)

func contentDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestServerUploadLifecycleAndGuards(t *testing.T) {
	srv := fakeupload.New("secret-token")
	defer srv.Close()

	client := &http.Client{}
	do := func(method, targetURL, token string, body io.Reader, digest string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, targetURL, body)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if digest != "" {
			req.Header.Set("Content-Digest", digest)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s 失败: %v", method, targetURL, err)
		}
		return resp
	}

	resp := do(http.MethodGet, srv.URL+"/v1.0.0", "", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无 token GET 状态码 = %d，预期 401", resp.StatusCode)
	}

	srv.FailNext(http.MethodGet, http.StatusServiceUnavailable, 1)
	resp = do(http.MethodGet, srv.URL+"/v1.0.0", "secret-token", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("FailNext GET 状态码 = %d，预期 503", resp.StatusCode)
	}

	srv.SetMaxSize(4)
	big := []byte("12345")
	resp = do(http.MethodPut, srv.URL+"/v1.0.0/assets/big.bin", "secret-token", bytes.NewReader(big), contentDigest(big))
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限 PUT 状态码 = %d，预期 413", resp.StatusCode)
	}
	srv.SetMaxSize(0)

	payload := []byte("kiln-binary")
	resp = do(http.MethodPut, srv.URL+"/v1.0.0/assets/app.bin", "secret-token", bytes.NewReader(payload), contentDigest(payload))
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT 状态码 = %d，预期 201", resp.StatusCode)
	}

	resp = do(http.MethodGet, srv.URL+"/v1.0.0", "secret-token", nil, "")
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("GET staging 状态码 = %d，预期 200", resp.StatusCode)
	}
	var staged struct {
		State  string `json:"state"`
		Assets []struct {
			Name   string `json:"name"`
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&staged); err != nil {
		resp.Body.Close()
		t.Fatalf("解析 staging 响应失败: %v", err)
	}
	resp.Body.Close()
	if staged.State != "staging" || len(staged.Assets) != 1 || staged.Assets[0].Name != "app.bin" {
		t.Fatalf("staging 响应异常: %+v", staged)
	}

	baseURL := strings.TrimSuffix(srv.URL, fakeupload.BasePath)
	resp = do(http.MethodGet, baseURL+"/download/v1.0.0/app.bin", "", nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("发布前下载状态码 = %d，预期 404", resp.StatusCode)
	}

	pubBody, err := json.Marshal(map[string]any{
		"commit": "abc123",
		"run_id": 7,
		"latest": true,
		"assets": []map[string]any{{
			"name":   "app.bin",
			"size":   len(payload),
			"sha256": sha256Hex(payload),
		}},
	})
	if err != nil {
		t.Fatalf("序列化 publish 请求失败: %v", err)
	}
	resp = do(http.MethodPost, srv.URL+"/v1.0.0/publish", "secret-token", bytes.NewReader(pubBody), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST publish 状态码 = %d，预期 200", resp.StatusCode)
	}

	resp = do(http.MethodGet, baseURL+"/download/v1.0.0/app.bin", "", nil, "")
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("无认证下载已发布文件状态码 = %d，预期 200", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("下载内容 = %q, err = %v，预期 %q", got, err, payload)
	}
	if srv.Latest() != "v1.0.0" {
		t.Fatalf("Latest() = %q，预期 v1.0.0", srv.Latest())
	}
}
