package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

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
