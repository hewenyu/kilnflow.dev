package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

// access token 在有效期内复用；Server 返回 Unauthenticated 时重新认证并重试一次。
func TestCallReauthenticates(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	ref := &runnerv1.AttemptRef{AttemptId: 1, Epoch: 1}
	fetch := func() error {
		_, err := runnerkit.Call(t.Context(), r.c, r.c.RPC().FetchSecrets, &runnerv1.FetchSecretsRequest{Ref: ref})
		return err
	}
	for range 2 {
		if err := fetch(); err != nil {
			t.Fatal(err)
		}
	}
	fs.mu.Lock()
	n := fs.authCalls
	fs.mu.Unlock()
	if n != 1 {
		t.Errorf("token 有效期内认证了 %d 次，期望 1 次", n)
	}
	fs.expireToken()
	if err := fetch(); err != nil {
		t.Fatalf("token 失效后应重新认证：%v", err)
	}
	fs.mu.Lock()
	n = fs.authCalls
	fs.mu.Unlock()
	if n != 2 {
		t.Errorf("认证了 %d 次，期望 2 次", n)
	}
}

// call 把 Server 约定的错误原因转换为 Runner 的错误。
func TestCallErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(fs *fakeServer)
		check func(err error) bool
	}{
		{
			name:  "吊销",
			setup: func(fs *fakeServer) { fs.revoked = true },
			check: func(err error) bool { return errors.Is(err, runnerkit.ErrRevoked) },
		},
		{
			name:  "epoch 过期",
			setup: func(fs *fakeServer) { fs.epochs[1] = 2 },
			check: func(err error) bool { return errors.Is(err, runnerkit.ErrStale) },
		},
		{
			name: "签名无效",
			setup: func(fs *fakeServer) {
				// Server 登记的是另一把公钥
				fs.pub = ed25519.PublicKey(make([]byte, ed25519.PublicKeySize))
			},
			check: func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "认证失败") && connect.CodeOf(err) == connect.CodeUnauthenticated
			},
		},
		{
			name:  "其他错误原样返回",
			setup: func(fs *fakeServer) { fs.secretsErr = connect.NewError(connect.CodeInternal, errors.New("boom")) },
			check: func(err error) bool { return connect.CodeOf(err) == connect.CodeInternal },
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			fs.mu.Lock()
			c.setup(fs)
			fs.mu.Unlock()
			_, err := runnerkit.Call(t.Context(), r.c, r.c.RPC().FetchSecrets, &runnerv1.FetchSecretsRequest{Ref: &runnerv1.AttemptRef{AttemptId: 1, Epoch: 1}})
			if !c.check(err) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// retry：不可重试的错误和次数用完时立即返回，不等待。
func TestRetry(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		err         error
		maxAttempts int
		cancelled   bool
		calls       int
	}{
		{name: "epoch 过期", err: runnerkit.ErrStale, calls: 1},
		{name: "已吊销", err: runnerkit.ErrRevoked, calls: 1},
		{name: "InvalidArgument", err: connect.NewError(connect.CodeInvalidArgument, errors.New("x")), calls: 1},
		{name: "NotFound", err: connect.NewError(connect.CodeNotFound, errors.New("x")), calls: 1},
		{name: "PermissionDenied", err: connect.NewError(connect.CodePermissionDenied, errors.New("x")), calls: 1},
		{name: "FailedPrecondition", err: connect.NewError(connect.CodeFailedPrecondition, errors.New("x")), calls: 1},
		{name: "Unimplemented", err: connect.NewError(connect.CodeUnimplemented, errors.New("x")), calls: 1},
		{name: "次数用完", err: connect.NewError(connect.CodeUnavailable, errors.New("x")), maxAttempts: 1, calls: 1},
		{name: "ctx 已结束", err: errors.New("网络错误"), cancelled: true, calls: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			if c.cancelled {
				cancel()
			}
			defer cancel()
			calls := 0
			_, err := runnerkit.Retry(ctx, c.maxAttempts, func() (int, error) {
				calls++
				return 0, c.err
			})
			if !errors.Is(err, c.err) || calls != c.calls {
				t.Errorf("retry = %v，调用 %d 次，期望 %v、%d 次", err, calls, c.err, c.calls)
			}
			if c.cancelled && !errors.Is(err, context.Canceled) {
				t.Errorf("ctx 取消时 retry = %v，期望同时包含 context.Canceled", err)
			}
		})
	}
	v, err := runnerkit.Retry(t.Context(), 3, func() (string, error) { return "ok", nil })
	if v != "ok" || err != nil {
		t.Errorf("成功时 retry = %q, %v", v, err)
	}
}

func TestClientURL(t *testing.T) {
	t.Parallel()
	c := runnerkit.NewClient("https://kiln.example.com/", 1, nil)
	cases := map[string]string{
		"/cas/x?sig=1":               "https://kiln.example.com/cas/x?sig=1",
		"https://r2.example.com/o":   "https://r2.example.com/o",
		"http://127.0.0.1:9000/blob": "http://127.0.0.1:9000/blob",
	}
	for in, want := range cases {
		if got := casURL(c, in); got != want {
			t.Errorf("casURL(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 预签名地址的上传和下载：HTTP 错误带状态码和正文。
func TestClientPutGet(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	c := runnerkit.NewClient(fs.URL(), 1, nil)
	data := []byte("blob content")
	d := cas.Digest(data)
	file := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	putURL := "/cas/" + d + "?sig=" + casSig(http.MethodPut, d)
	getURL := "/cas/" + d + "?sig=" + casSig(http.MethodGet, d)

	putOnce := func(c *runnerkit.Client, u, f string) error {
		return casUpload(t.Context(), c, casUploadOptions{
			URL: u, File: f, MaxRetries: 1, RetryBaseDelay: time.Millisecond,
		})
	}
	if err := putOnce(c, "/cas/"+d+"?sig=bad", file); err == nil || !strings.Contains(err.Error(), "HTTP 403 bad signature") {
		t.Errorf("签名错误时 put = %v", err)
	}
	if err := putOnce(c, putURL, filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("文件不存在时 put = %v", err)
	}
	if _, err := casGet(t.Context(), c, getURL); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("对象不存在时 get = %v", err)
	}
	if err := putOnce(c, putURL, file); err != nil {
		t.Fatal(err)
	}
	body, err := casGet(t.Context(), c, getURL)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if b, err := io.ReadAll(body); err != nil || string(b) != string(data) {
		t.Errorf("get = %q, %v", b, err)
	}
	// 连不上 Server
	dead := runnerkit.NewClient("http://127.0.0.1:1", 1, nil)
	// 错误信息中不能带预签名地址（签名会进入日志和结果说明）
	if _, err := casGet(t.Context(), dead, "/cas/x?sig=SECRETSIG"); err == nil || strings.Contains(err.Error(), "SECRETSIG") {
		t.Errorf("连不上时 get 应报错且不带地址：%v", err)
	}
	if err := putOnce(dead, "/cas/x?sig=SECRETSIG", file); err == nil || strings.Contains(err.Error(), "SECRETSIG") {
		t.Errorf("连不上时 put 应报错且不带地址：%v", err)
	}
}

func TestReadErrorBody(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", maxErrorBody+100)
	if got := readCASErrorBody(strings.NewReader("  oops \n"), nil); got != "oops" {
		t.Errorf("readCASErrorBody = %q", got)
	}
	if got := readCASErrorBody(strings.NewReader(long), nil); len(got) != maxErrorBody {
		t.Errorf("readCASErrorBody 读了 %d 字节，期望最多 %d", len(got), maxErrorBody)
	}
	if got := readCASErrorBody(errReader{}, nil); got != "" {
		t.Errorf("读取失败时 readCASErrorBody = %q", got)
	}
	reqURL, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "https://kiln.example.com/cas/sha256:abc?op=put&exp=1766500000&sig=SECRET_SIG_99&upload=65536_UPLOAD_TOK_88", nil)
	if err != nil {
		t.Fatal(err)
	}
	echoed := `<html>502 Bad Gateway: uri=/cas/sha256:abc?op=put&amp;exp=1766500000&amp;sig=SECRET_SIG_99&amp;upload=65536_UPLOAD_TOK_88 json={"sig":"SECRET_SIG_99","upload":"65536_UPLOAD_TOK_88"}</html>`
	scrubbed := readCASErrorBody(strings.NewReader(echoed), reqURL.URL)
	for _, secret := range []string{"sig=", "upload=", "exp=", "SECRET_SIG_99", "65536_UPLOAD_TOK_88", "1766500000"} {
		if strings.Contains(scrubbed, secret) {
			t.Fatalf("readCASErrorBody 未剥离预签名敏感参数 %q：%s", secret, scrubbed)
		}
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("读取失败") }

func writeTestArtifact(t *testing.T, size int) ([]byte, string, string) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	file := filepath.Join(t.TempDir(), "artifact.dmg")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return data, cas.Digest(data), file
}

// TestCASUploadGatewayLimit：网关限制单请求体大小返回 413 时，整包 PUT 失败，分片上传通过。
func TestCASUploadGatewayLimit(t *testing.T) {
	t.Parallel()
	data, digest, file := writeTestArtifact(t, 100<<10)
	fs := newFakeServer(t)
	fs.casMaxBody = 40 << 10
	c := runnerkit.NewClient(fs.URL(), 1, nil)
	putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = casPutSection(t.Context(), c, putURL, f, int64(len(data)), false, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 413") || !strings.Contains(err.Error(), "cloudflare") {
		t.Fatalf("超限整包 PUT = %v，期望 HTTP 413 cloudflare", err)
	}

	if err := casUpload(t.Context(), c, casUploadOptions{
		URL:            putURL,
		File:           file,
		ChunkSize:      24 << 10,
		MaxRetries:     transferAttempts,
		RetryBaseDelay: time.Millisecond,
	}); err != nil {
		t.Fatalf("分片上传失败：%v", err)
	}
	got, ok := fs.blob(digest)
	if !ok || len(got) != len(data) || cas.Digest(got) != digest {
		t.Fatalf("分片上传产物校验失败：ok=%v, len=%d", ok, len(got))
	}
}

// TestCASUploadChunkedResume：覆盖分片中途断流续传、最终响应丢失后 HEAD 幂等恢复、预签名地址过期自动续签，以及会话丢失重建。
func TestCASUploadChunkedResume(t *testing.T) {
	t.Parallel()
	data, digest, file := writeTestArtifact(t, 100<<10)

	t.Run("中途断流、最终 201 响应丢失与签名过期续签后精确续传", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSigGen(http.MethodPut, digest, 0)

		var mu sync.Mutex
		cutMidChunk := false
		rotatedSig := false
		droppedFinalResp := false
		fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			mu.Lock()
			if off == 32<<10 && !cutMidChunk {
				cutMidChunk = true
				rotatedSig = true
				fs.mu.Lock()
				fs.casSigGen = 1
				fs.mu.Unlock()
				mu.Unlock()
				_, _, _ = fs.casUploads.AppendUpload(r.Context(), d, uploadID, off, 10<<10, io.LimitReader(r.Body, 10<<10))
				fs.mu.Lock()
				fs.patchBytes += 10 << 10
				fs.mu.Unlock()
				if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
					_ = conn.Close()
				}
				return true
			}
			if off+r.ContentLength == int64(len(data)) && !droppedFinalResp {
				droppedFinalResp = true
				mu.Unlock()
				_, _, _ = fs.commitCASAppend(w, r, d, uploadID, off)
				if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
					_ = conn.Close()
				}
				return true
			}
			mu.Unlock()
			return false
		}

		refreshCalls := 0
		var latestConfirmed int64
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      32 << 10,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
			RefreshURL: func(context.Context) (string, bool, error) {
				refreshCalls++
				return "/cas/" + digest + "?sig=" + casSigGen(http.MethodPut, digest, 1), false, nil
			},
			OnOffset: func(off int64) {
				latestConfirmed = off
			},
		})
		if err != nil {
			t.Fatalf("续传失败：%v", err)
		}
		if !rotatedSig || refreshCalls != 1 {
			t.Fatalf("签名过期后应自动续签 1 次：rotated=%v, refreshCalls=%d", rotatedSig, refreshCalls)
		}
		if latestConfirmed != int64(len(data)) {
			t.Fatalf("最终确认偏移 = %d，期望 %d", latestConfirmed, len(data))
		}
		fs.mu.Lock()
		written := fs.patchBytes
		fs.mu.Unlock()
		if written != int64(len(data)) {
			t.Fatalf("服务端分片累计写入 = %d，期望恰好 %d", written, len(data))
		}
	})

	t.Run("服务端会话丢失使 PATCH 返回真实 404 时自动重建会话重传", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

		var mu sync.Mutex
		wiped := false
		fs.patchHook = func(_ http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			mu.Lock()
			if off == 32<<10 && !wiped {
				wiped = true
				mu.Unlock()
				_ = fs.casUploads.AbortUpload(r.Context(), d, uploadID)
				return false
			}
			mu.Unlock()
			return false
		}
		if err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      32 << 10,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
		}); err != nil {
			t.Fatalf("会话丢失 404 后重建上传失败：%v", err)
		}
		if _, ok := fs.blob(digest); !ok {
			t.Fatal("重建上传后 Server 缺少对象")
		}
	})

	t.Run("会话反复丢失回退到 0 时受重试上限约束不会死循环", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

		fs.patchHook = func(_ http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			if off == 32<<10 {
				_ = fs.casUploads.AbortUpload(r.Context(), d, uploadID)
			}
			return false
		}
		failures := 0
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      32 << 10,
			MaxRetries:     3,
			RetryBaseDelay: time.Millisecond,
			OnFailure: func(attempt, _ int, _ error) {
				failures = attempt
			},
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") || failures != 3 {
			t.Fatalf("反复丢失会话应在第 3 次终止：err=%v, failures=%d", err, failures)
		}
	})
}

func TestCASUploadRefreshAndBounded403(t *testing.T) {
	t.Parallel()
	smallData, smallDigest, smallFile := writeTestArtifact(t, 4<<10)
	bigData, bigDigest, bigFile := writeTestArtifact(t, 96<<10)

	t.Run("单文件直传收到 403 时续签一次后完成上传", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		fs.casSigGen = 1
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		expiredURL := "/cas/" + smallDigest + "?sig=" + casSigGen(http.MethodPut, smallDigest, 0)

		refreshes := 0
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            expiredURL,
			File:           smallFile,
			ChunkSize:      32 << 10,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
			RefreshURL: func(context.Context) (string, bool, error) {
				refreshes++
				return "/cas/" + smallDigest + "?sig=" + casSigGen(http.MethodPut, smallDigest, 1), false, nil
			},
		})
		if err != nil || refreshes != 1 {
			t.Fatalf("单文件 403 续签上传：err=%v, refreshes=%d", err, refreshes)
		}
		if got, ok := fs.blob(smallDigest); !ok || len(got) != len(smallData) {
			t.Fatalf("单文件续签后缺少对象：ok=%v, len=%d", ok, len(got))
		}
	})

	t.Run("续签时 Server 已有对象则直接完成不再上传", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		fs.casSigGen = 1
		c := runnerkit.NewClient(fs.URL(), 1, nil)

		for _, tc := range []struct {
			name      string
			digest    string
			file      string
			size      int64
			chunkSize int64
		}{
			{"直传模式", smallDigest, smallFile, int64(len(smallData)), 32 << 10},
			{"分片模式", bigDigest, bigFile, int64(len(bigData)), 32 << 10},
		} {
			var finalOffset int64
			err := casUpload(t.Context(), c, casUploadOptions{
				URL:            "/cas/" + tc.digest + "?sig=expired",
				File:           tc.file,
				ChunkSize:      tc.chunkSize,
				MaxRetries:     transferAttempts,
				RetryBaseDelay: time.Millisecond,
				RefreshURL: func(context.Context) (string, bool, error) {
					return "", true, nil
				},
				OnOffset: func(off int64) {
					finalOffset = off
				},
			})
			if err != nil || finalOffset != tc.size {
				t.Fatalf("%s done=true 续签：err=%v, finalOffset=%d（期望 %d）", tc.name, err, finalOffset, tc.size)
			}
		}
	})

	t.Run("WAF 仅拦截 PATCH 持续返回 403 时最多续签一次即退出", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + bigDigest + "?sig=" + casSig(http.MethodPut, bigDigest)
		fs.patchHook = func(w http.ResponseWriter, _ *http.Request, _, _ string, _ int64) bool {
			http.Error(w, "WAF blocked PATCH", http.StatusForbidden)
			return true
		}
		refreshes := 0
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           bigFile,
			ChunkSize:      32 << 10,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
			RefreshURL: func(context.Context) (string, bool, error) {
				refreshes++
				return putURL, false, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP 403") || refreshes != 1 {
			t.Fatalf("持续 403 应只续签 1 次即失败：err=%v, refreshes=%d", err, refreshes)
		}
	})
}

func TestCASUploadNonRetryableAndHideURL(t *testing.T) {
	t.Parallel()
	_, digest, file := writeTestArtifact(t, 100<<10)
	fs := newFakeServer(t)
	c := runnerkit.NewClient(fs.URL(), 1, nil)
	wrongDigest := cas.Digest([]byte("different-content"))
	wrongURL := "/cas/" + wrongDigest + "?sig=" + casSig(http.MethodPut, wrongDigest)

	failures := 0
	err := casUpload(t.Context(), c, casUploadOptions{
		URL:            wrongURL,
		File:           file,
		ChunkSize:      32 << 10,
		MaxRetries:     transferAttempts,
		RetryBaseDelay: time.Millisecond,
		OnFailure: func(attempt, _ int, _ error) {
			failures = attempt
		},
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || failures != 1 {
		t.Fatalf("digest 校验失败 = %v，失败次数 = %d，期望 HTTP 400 且只失败 1 次", err, failures)
	}
	if strings.Contains(err.Error(), "sig=") {
		t.Fatalf("错误信息泄露了预签名参数：%v", err)
	}

	dead := runnerkit.NewClient("http://127.0.0.1:1", 1, nil)
	err = casUpload(t.Context(), dead, casUploadOptions{
		URL:            "/cas/" + digest + "?sig=TOPSECRET_SIG",
		File:           file,
		ChunkSize:      32 << 10,
		MaxRetries:     1,
		RetryBaseDelay: time.Millisecond,
	})
	if err == nil || strings.Contains(err.Error(), "TOPSECRET_SIG") {
		t.Fatalf("连接失败时应报错且隐藏预签名地址：%v", err)
	}
}

func TestCASUploadSessionCreateRetryAndRefresh(t *testing.T) {
	t.Parallel()
	data, digest, file := writeTestArtifact(t, 8)

	for _, tc := range []struct {
		name          string
		validSig      string
		failFirstPost int
		wantRefreshes int
		wantSecondSig string
	}{
		{
			name:          "首次 POST 遇到 502 后沿用原地址重试 POST",
			validSig:      "s0",
			failFirstPost: http.StatusBadGateway,
			wantRefreshes: 0,
			wantSecondSig: "s0",
		},
		{
			name:          "首次 POST 遇到 403 续签后换用新地址重试 POST",
			validSig:      "s1",
			wantRefreshes: 1,
			wantSecondSig: "s1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &cas.FSStore{Root: t.TempDir()}
			var mu sync.Mutex
			var calls []string
			postCount := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				uid := q.Get(cas.UploadQueryParam)
				sig := q.Get("sig")
				mu.Lock()
				calls = append(calls, r.Method+"("+sig+","+uid+")")
				if sig != tc.validSig {
					mu.Unlock()
					http.Error(w, "expired signature", http.StatusForbidden)
					return
				}
				if r.Method == http.MethodPost {
					postCount++
					first := postCount == 1
					mu.Unlock()
					if first && tc.failFirstPost != 0 {
						http.Error(w, "first post fail", tc.failFirstPost)
						return
					}
					id, err := store.CreateUpload(r.Context(), digest, int64(len(data)))
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					w.Header().Set(cas.HeaderUploadID, id)
					w.Header().Set(cas.HeaderUploadOffset, "0")
					w.WriteHeader(http.StatusCreated)
					return
				}
				mu.Unlock()
				if r.Method != http.MethodPatch || uid == "" {
					http.Error(w, "缺少上传会话", http.StatusBadRequest)
					return
				}
				var off int64
				if r.Header.Get(cas.HeaderUploadOffset) == "4" {
					off = 4
				}
				newOff, complete, err := store.AppendUpload(r.Context(), digest, uid, off, r.ContentLength, r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set(cas.HeaderUploadOffset, "4")
				if complete {
					w.Header().Set(cas.HeaderUploadOffset, "8")
					w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
					w.WriteHeader(http.StatusCreated)
					return
				}
				_ = newOff
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			refreshes := 0
			c := runnerkit.NewClient(srv.URL, 1, nil)
			err := casUpload(t.Context(), c, casUploadOptions{
				URL:            "/cas/" + digest + "?sig=s0",
				File:           file,
				ChunkSize:      4,
				MaxRetries:     transferAttempts,
				RetryBaseDelay: time.Millisecond,
				RefreshURL: func(context.Context) (string, bool, error) {
					refreshes++
					return "/cas/" + digest + "?sig=s1", false, nil
				},
			})
			if err != nil {
				t.Fatalf("上传失败：%v（调用序列 %v）", err, calls)
			}
			if refreshes != tc.wantRefreshes {
				t.Fatalf("RefreshURL 调用次数 = %d，期望 %d", refreshes, tc.wantRefreshes)
			}
			wantSecondPost := "POST(" + tc.wantSecondSig + ",)"
			wantPatchPrefix := "PATCH(" + tc.wantSecondSig + ",8_"
			if len(calls) != 4 || calls[0] != "POST(s0,)" || calls[1] != wantSecondPost ||
				!strings.HasPrefix(calls[2], wantPatchPrefix) || !strings.HasPrefix(calls[3], wantPatchPrefix) {
				t.Fatalf("请求序列 = %v，期望首次 POST(s0,) 后以 %s 建会话并发送两次 %s*", calls, wantSecondPost, wantPatchPrefix)
			}
			rc, _, err := store.Get(t.Context(), digest)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if !slices.Equal(got, data) {
				t.Fatalf("落盘内容不符：%x != %x", got, data)
			}
		})
	}
}

func TestCASUploadConsecutiveLostPatchResponses(t *testing.T) {
	t.Parallel()
	// 24 字节按 4 字节分 6 片（超过 transferAttempts=4）：若 HEAD 确认进度后未重置 s.failures，第 4 片即耗尽预算失败
	data, digest, file := writeTestArtifact(t, 24)

	t.Run("每片落盘后响应均丢失返回 502 时按 HEAD 确认新进度重置失败计数并完成", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

		fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			_, _, _ = fs.commitCASAppend(w, r, d, uploadID, off)
			http.Error(w, "gateway 502 after commit", http.StatusBadGateway)
			return true
		}

		var confirmed []int64
		var failureAttempts []int
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      4,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
			OnOffset: func(off int64) {
				if len(confirmed) == 0 || confirmed[len(confirmed)-1] != off {
					confirmed = append(confirmed, off)
				}
			},
			OnFailure: func(attempt, _ int, _ error) {
				failureAttempts = append(failureAttempts, attempt)
			},
		})
		if err != nil {
			t.Fatalf("连续 6 片丢响应但服务端持续落盘时不应失败：%v（确认轨迹 %v，失败计数 %v）", err, confirmed, failureAttempts)
		}
		// 6 片中前 5 片各计第 1 次失败后经 HEAD 重置为 0，第 6 片在重试等待后经 HEAD 确认完成（共 6 次 attempt=1）
		wantAttempts := []int{1, 1, 1, 1, 1, 1}
		if !slices.Equal(failureAttempts, wantAttempts) {
			t.Fatalf("每片首次失败的 attempt 序列 = %v，期望 %v（确认新偏移后应重置计数）", failureAttempts, wantAttempts)
		}
		if got, ok := fs.blob(digest); !ok || !slices.Equal(got, data) {
			t.Fatalf("产物校验失败：ok=%v", ok)
		}
		if confirmed[len(confirmed)-1] != int64(len(data)) {
			t.Fatalf("最终确认偏移 = %v，期望以 %d 结尾", confirmed, len(data))
		}
	})

	t.Run("最后一片在第 maxAttempts 次重试落盘且响应丢失时含 403 续签探测成功", func(t *testing.T) {
		t.Parallel()
		smallData, smallDigest, smallFile := writeTestArtifact(t, 8)
		for _, tc := range []struct {
			name        string
			expireSig   bool
			refreshDone bool
		}{
			{name: "签名未过期直接 HEAD 确认", expireSig: false},
			{name: "最终 HEAD 遇到 403 续签返回对象已存在", expireSig: true, refreshDone: true},
			{name: "最终 HEAD 遇到 403 续签后用新地址 HEAD 确认", expireSig: true, refreshDone: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				fs := newFakeServer(t)
				c := runnerkit.NewClient(fs.URL(), 1, nil)
				putURL := "/cas/" + smallDigest + "?sig=" + casSigGen(http.MethodPut, smallDigest, 0)

				var mu sync.Mutex
				lastChunkTries := 0
				fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
					if off < 4 {
						return false
					}
					mu.Lock()
					lastChunkTries++
					try := lastChunkTries
					mu.Unlock()
					if try < transferAttempts {
						_, _ = io.Copy(io.Discard, r.Body)
						http.Error(w, "gateway 502 before commit", http.StatusBadGateway)
						return true
					}
					_, _, _ = fs.commitCASAppend(w, r, d, uploadID, off)
					if tc.expireSig {
						fs.mu.Lock()
						fs.casSigGen = 1
						fs.mu.Unlock()
					}
					http.Error(w, "gateway 502 after final commit", http.StatusBadGateway)
					return true
				}

				refreshes := 0
				err := casUpload(t.Context(), c, casUploadOptions{
					URL:            putURL,
					File:           smallFile,
					ChunkSize:      4,
					MaxRetries:     transferAttempts,
					RetryBaseDelay: time.Millisecond,
					RefreshURL: func(context.Context) (string, bool, error) {
						refreshes++
						if tc.refreshDone {
							_, exists := fs.blob(smallDigest)
							return "", exists, nil
						}
						return "/cas/" + smallDigest + "?sig=" + casSigGen(http.MethodPut, smallDigest, 1), false, nil
					},
				})
				if err != nil {
					t.Fatalf("最后一次重试已落盘时应探测确认成功：%v", err)
				}
				wantRefreshes := 0
				if tc.expireSig {
					wantRefreshes = 1
				}
				if refreshes != wantRefreshes {
					t.Fatalf("续签次数 = %d，期望 %d", refreshes, wantRefreshes)
				}
				if got, ok := fs.blob(smallDigest); !ok || !slices.Equal(got, smallData) {
					t.Fatalf("产物内容不符：ok=%v", ok)
				}
			})
		}
	})
}

func TestCASUploadClampsMaxChunkSize(t *testing.T) {
	t.Parallel()
	totalSize := int64(cas.MaxChunkSize) + 1024
	file := filepath.Join(t.TempDir(), "large.bin")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_, _ = f.Seek(0, io.SeekStart)
	digest, _, err := cas.HashReader(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var patchLengths []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > cas.MaxChunkSize {
			http.Error(w, "chunk exceeded MaxChunkSize", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Method == http.MethodPost {
			w.Header().Set(cas.HeaderUploadID, "session1")
			w.Header().Set(cas.HeaderUploadOffset, "0")
			w.WriteHeader(http.StatusCreated)
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		mu.Lock()
		patchLengths = append(patchLengths, n)
		var sum int64
		for _, l := range patchLengths {
			sum += l
		}
		mu.Unlock()
		if sum == totalSize {
			w.Header().Set(cas.HeaderUploadOffset, "67109888")
			w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Header().Set(cas.HeaderUploadOffset, "67108864")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	c := runnerkit.NewClient(srv.URL, 1, nil)
	if err := casUpload(t.Context(), c, casUploadOptions{
		URL:            "/cas/" + digest + "?sig=s",
		File:           file,
		ChunkSize:      cas.MaxChunkSize * 2,
		MaxRetries:     1,
		RetryBaseDelay: time.Millisecond,
	}); err != nil {
		t.Fatalf("超出 MaxChunkSize 的协商值应被截断至 MaxChunkSize 并上传成功：%v", err)
	}
	wantLengths := []int64{cas.MaxChunkSize, 1024}
	if !slices.Equal(patchLengths, wantLengths) {
		t.Fatalf("分片长度序列 = %v，期望 %v", patchLengths, wantLengths)
	}
}

func TestCASUploadDelayedPatchAfterHead(t *testing.T) {
	t.Parallel()
	data, digest, file := writeTestArtifact(t, 12)

	t.Run("首片在 HEAD 之后延迟落盘触发 409 时自动重建会话并完成上传", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

		var mu sync.Mutex
		var delayedChunk []byte
		var delayedSession string
		committedDelayed := false
		fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			mu.Lock()
			if delayedSession == "" && off == 0 {
				body, _ := io.ReadAll(r.Body)
				delayedChunk = body
				delayedSession = uploadID
				mu.Unlock()
				http.Error(w, "gateway 502 while origin in flight", http.StatusBadGateway)
				return true
			}
			if uploadID == delayedSession && !committedDelayed {
				committedDelayed = true
				chunk := delayedChunk
				mu.Unlock()
				// 模拟原请求在 Runner 的 HEAD 读到 0 之后、重发 PATCH 写入之前才在服务端落盘，随后让重发 PATCH 命中 409
				if _, _, err := fs.casUploads.AppendUpload(r.Context(), d, uploadID, 0, int64(len(chunk)), bytes.NewReader(chunk)); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return true
				}
				return false
			}
			mu.Unlock()
			return false
		}

		var statuses []int
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      4,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
			OnFailure: func(_, _ int, ferr error) {
				if he, ok := errors.AsType[*casHTTPError](ferr); ok {
					statuses = append(statuses, he.Status)
				}
			},
		})
		if err != nil {
			t.Fatalf("原请求延迟落盘导致 409 后应在预算内重建完成：%v（失败状态码 %v）", err, statuses)
		}
		if !slices.Equal(statuses, []int{http.StatusBadGateway, http.StatusConflict}) {
			t.Fatalf("失败状态码序列 = %v，期望 [502 409]", statuses)
		}
		if got, ok := fs.blob(digest); !ok || !slices.Equal(got, data) {
			t.Fatalf("产物校验失败：ok=%v", ok)
		}
	})

	t.Run("最后一片在 HEAD 之后延迟落盘完成时经 404 与 HEAD 确认成功", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

		var mu sync.Mutex
		var delayedFinal []byte
		delayedDone := false
		fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			if off < 8 {
				return false
			}
			mu.Lock()
			if delayedFinal == nil {
				delayedFinal, _ = io.ReadAll(r.Body)
				mu.Unlock()
				http.Error(w, "gateway 502 while final chunk in flight", http.StatusBadGateway)
				return true
			}
			if !delayedDone {
				delayedDone = true
				chunk := delayedFinal
				mu.Unlock()
				if _, complete, err := fs.casUploads.AppendUpload(r.Context(), d, uploadID, 8, int64(len(chunk)), bytes.NewReader(chunk)); err != nil || !complete {
					http.Error(w, "delayed final commit failed", http.StatusInternalServerError)
					return true
				}
				rc, _, err := fs.casUploads.Get(r.Context(), d)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return true
				}
				full, _ := io.ReadAll(rc)
				_ = rc.Close()
				fs.mu.Lock()
				fs.blobs[d] = full
				fs.mu.Unlock()
				return false
			}
			mu.Unlock()
			return false
		}

		if err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      4,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
		}); err != nil {
			t.Fatalf("最后一片延迟落盘完成后应确认成功：%v", err)
		}
		if got, ok := fs.blob(digest); !ok || !slices.Equal(got, data) {
			t.Fatalf("产物校验失败：ok=%v", ok)
		}
	})

	t.Run("持续延迟落盘反复触发 409 时受 maxOffset 与重试上限约束退出", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

		var mu sync.Mutex
		delayedBySession := map[string][]byte{}
		fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
			if off != 4 {
				return false
			}
			mu.Lock()
			chunk, seen := delayedBySession[uploadID]
			if !seen {
				body, _ := io.ReadAll(r.Body)
				delayedBySession[uploadID] = body
				mu.Unlock()
				http.Error(w, "gateway 502 at offset 4", http.StatusBadGateway)
				return true
			}
			mu.Unlock()
			_, _, _ = fs.casUploads.AppendUpload(r.Context(), d, uploadID, 4, int64(len(chunk)), bytes.NewReader(chunk))
			return false
		}

		failures := 0
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      4,
			MaxRetries:     3,
			RetryBaseDelay: time.Millisecond,
			OnFailure: func(attempt, _ int, _ error) {
				failures = attempt
			},
		})
		if err == nil || failures != 3 {
			t.Fatalf("反复在相同偏移触发 409 应在第 3 次终止：err=%v, failures=%d", err, failures)
		}
	})

	t.Run("不带 Upload-Offset 响应头的异常 409 不误判为可恢复会话冲突", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		c := runnerkit.NewClient(fs.URL(), 1, nil)
		putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)
		fs.patchHook = func(w http.ResponseWriter, _ *http.Request, _, _ string, _ int64) bool {
			http.Error(w, "proxy conflict without offset", http.StatusConflict)
			return true
		}
		failures := 0
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:            putURL,
			File:           file,
			ChunkSize:      4,
			MaxRetries:     transferAttempts,
			RetryBaseDelay: time.Millisecond,
			OnFailure: func(attempt, _ int, _ error) {
				failures = attempt
			},
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP 409") || failures != 1 {
			t.Fatalf("无 Upload-Offset 的 409 应直接失败不重试：err=%v, failures=%d", err, failures)
		}
	})
}

func TestCASUploadChunkSizeBoundaries(t *testing.T) {
	t.Parallel()
	const threshold = 32 << 10
	tests := []struct {
		name        string
		size        int
		chunkSize   int64
		wantMethods []string
	}{
		{
			name:        "零字节文件直传 PUT",
			size:        0,
			chunkSize:   threshold,
			wantMethods: []string{http.MethodPut},
		},
		{
			name:        "比阈值小 1 字节直传 PUT",
			size:        threshold - 1,
			chunkSize:   threshold,
			wantMethods: []string{http.MethodPut},
		},
		{
			name:        "恰等于 chunk_size 时直传单次 PUT",
			size:        threshold,
			chunkSize:   threshold,
			wantMethods: []string{http.MethodPut},
		},
		{
			name:        "比阈值大 1 字节走分片 POST 与两次 PATCH",
			size:        threshold + 1,
			chunkSize:   threshold,
			wantMethods: []string{http.MethodPost, http.MethodPatch, http.MethodPatch},
		},
		{
			name:        "chunk_size 为 0 时整包 PUT",
			size:        threshold * 2,
			chunkSize:   0,
			wantMethods: []string{http.MethodPut},
		},
		{
			name:        "chunk_size 为负数时整包 PUT",
			size:        threshold * 2,
			chunkSize:   -1,
			wantMethods: []string{http.MethodPut},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data, digest, file := writeTestArtifact(t, tc.size)
			fs := newFakeServer(t)
			c := runnerkit.NewClient(fs.URL(), 1, nil)
			putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

			if err := casUpload(t.Context(), c, casUploadOptions{
				URL:            putURL,
				File:           file,
				ChunkSize:      tc.chunkSize,
				MaxRetries:     transferAttempts,
				RetryBaseDelay: time.Millisecond,
			}); err != nil {
				t.Fatalf("casUpload(size=%d, chunkSize=%d) 失败：%v", tc.size, tc.chunkSize, err)
			}
			if gotMethods := fs.casRequestMethods(); !slices.Equal(gotMethods, tc.wantMethods) {
				t.Fatalf("请求方法序列 = %v，期望 %v", gotMethods, tc.wantMethods)
			}
			if got, ok := fs.blob(digest); !ok || !slices.Equal(got, data) {
				t.Fatalf("落盘内容校验失败：ok=%v, len=%d", ok, len(got))
			}
		})
	}
}

func TestCASUploadSingleInterruptedBodyRetries(t *testing.T) {
	t.Parallel()
	data, digest, file := writeTestArtifact(t, 256)

	for _, chunkSize := range []int64{cas.DefaultChunkSize, 0} {
		for _, tc := range []struct {
			name        string
			firstStatus int
			firstBody   string
			wantErr     bool
			wantCalls   int
		}{
			{
				name:        "新版 Server 返回 408 读取中断时重试成功",
				firstStatus: http.StatusRequestTimeout,
				firstBody:   cas.ErrReadUploadBodyText,
				wantCalls:   2,
			},
			{
				name:        "旧版 Server 返回 400 读取上传内容失败时重试成功",
				firstStatus: http.StatusBadRequest,
				firstBody:   "读取上传内容失败",
				wantCalls:   2,
			},
			{
				name:        "网关限流返回 429 时重试成功",
				firstStatus: http.StatusTooManyRequests,
				firstBody:   "rate limited",
				wantCalls:   2,
			},
			{
				name:        "确定性 400 摘要不符只请求 1 次立即失败",
				firstStatus: http.StatusBadRequest,
				firstBody:   "内容的 digest 为 sha256:bad，与声明的不一致",
				wantErr:     true,
				wantCalls:   1,
			},
		} {
			label := tc.name
			if chunkSize == 0 {
				label += "（chunk_size=0）"
			}
			t.Run(label, func(t *testing.T) {
				t.Parallel()
				var mu sync.Mutex
				calls := 0
				var stored []byte
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPut {
						http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
						return
					}
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					calls++
					n := calls
					mu.Unlock()
					if n == 1 {
						http.Error(w, tc.firstBody, tc.firstStatus)
						return
					}
					mu.Lock()
					stored = body
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
				}))
				t.Cleanup(srv.Close)

				c := runnerkit.NewClient(srv.URL, 1, nil)
				err := casUpload(t.Context(), c, casUploadOptions{
					URL:            "/cas/" + digest + "?sig=s",
					File:           file,
					ChunkSize:      chunkSize,
					MaxRetries:     transferAttempts,
					RetryBaseDelay: time.Millisecond,
				})
				if (err != nil) != tc.wantErr {
					t.Fatalf("casUpload err = %v，wantErr = %v", err, tc.wantErr)
				}
				mu.Lock()
				gotCalls := calls
				gotStored := stored
				mu.Unlock()
				if gotCalls != tc.wantCalls {
					t.Fatalf("PUT 请求次数 = %d，期望 %d", gotCalls, tc.wantCalls)
				}
				if !tc.wantErr && !slices.Equal(gotStored, data) {
					t.Fatalf("落盘内容不符：len=%d", len(gotStored))
				}
			})
		}
	}
}

func TestCASUploadPatchTruncated400WithOffsetResumes(t *testing.T) {
	t.Parallel()
	data, digest, file := writeTestArtifact(t, 8)
	fs := newFakeServer(t)
	c := runnerkit.NewClient(fs.URL(), 1, nil)
	putURL := "/cas/" + digest + "?sig=" + casSig(http.MethodPut, digest)

	var mu sync.Mutex
	truncatedOnce := false
	var patchOffsets []int64
	fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
		mu.Lock()
		patchOffsets = append(patchOffsets, off)
		if !truncatedOnce && off == 0 {
			truncatedOnce = true
			mu.Unlock()
			// 模拟网关在首片 4 字节传输到 2 字节时截断请求体：服务端返回真实 HTTP 400 与 Upload-Offset: 2
			persisted, _, err := fs.casUploads.AppendUpload(r.Context(), d, uploadID, 0, r.ContentLength, io.LimitReader(r.Body, 2))
			_, _ = io.Copy(io.Discard, r.Body)
			if !errors.Is(err, io.ErrUnexpectedEOF) || persisted != 2 {
				http.Error(w, "unexpected append result", http.StatusInternalServerError)
				return true
			}
			fs.mu.Lock()
			fs.patchBytes += persisted
			fs.mu.Unlock()
			w.Header().Set(cas.HeaderUploadOffset, "2")
			http.Error(w, cas.ErrReadUploadBodyText, http.StatusBadRequest)
			return true
		}
		mu.Unlock()
		return false
	}

	if err := casUpload(t.Context(), c, casUploadOptions{
		URL:            putURL,
		File:           file,
		ChunkSize:      4,
		MaxRetries:     transferAttempts,
		RetryBaseDelay: time.Millisecond,
	}); err != nil {
		t.Fatalf("带 Upload-Offset 的 400 截断响应应按断点恢复成功：%v", err)
	}

	wantMethods := []string{http.MethodPost, http.MethodPatch, http.MethodHead, http.MethodPatch, http.MethodPatch}
	if gotMethods := fs.casRequestMethods(); !slices.Equal(gotMethods, wantMethods) {
		t.Fatalf("请求方法序列 = %v，期望 %v", gotMethods, wantMethods)
	}
	wantOffsets := []int64{0, 2, 6}
	if !slices.Equal(patchOffsets, wantOffsets) {
		t.Fatalf("PATCH 偏移序列 = %v，期望 %v", patchOffsets, wantOffsets)
	}
	fs.mu.Lock()
	written := fs.patchBytes
	fs.mu.Unlock()
	if written != int64(len(data)) {
		t.Fatalf("服务端累计写入字节 = %d，期望恰好 %d", written, len(data))
	}
	if got, ok := fs.blob(digest); !ok || !slices.Equal(got, data) {
		t.Fatalf("产物内容不符：ok=%v", ok)
	}
}
