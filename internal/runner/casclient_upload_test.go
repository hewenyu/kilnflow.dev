package runner

import (
	"context"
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

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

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
