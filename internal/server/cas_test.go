package server

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
)

// cloudflareGateway 模拟 Cloudflare Free/Pro 代理的单次 HTTP 请求体上限：超过 maxBody 时直接拦截返回 413。
func cloudflareGateway(maxBody int64, next http.Handler) http.Handler {
	const cf413Body = "<html><head><title>413 Payload Too Large</title></head><body><hr><center>cloudflare</center></body></html>"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBody {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, cf413Body)
			return
		}
		if r.Body != nil && r.ContentLength < 0 {
			data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if int64(len(data)) > maxBody {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = io.WriteString(w, cf413Body)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
		}
		next.ServeHTTP(w, r)
	})
}

// TestCASChunkedUploadCloudflare100MBLimit：在 Cloudflare 100 MB（100,000,000 字节）单请求体上限代理后，
// 105 MiB 单文件整包 PUT 被拦截返回 413，按默认 32 MiB 分片上传则完整通过并校验落盘。
func TestCASChunkedUploadCloudflare100MBLimit(t *testing.T) {
	t.Parallel()
	const cloudflareMaxBytes = 100_000_000
	const artifactSize = 105 << 20 // 110,100,480 字节 > 100 MB

	s := newTestServer(t)
	srv := httptest.NewServer(cloudflareGateway(cloudflareMaxBytes, s.Handler()))
	t.Cleanup(srv.Close)

	payload := make([]byte, artifactSize)
	for i := 0; i < len(payload); i += 4096 {
		payload[i] = byte(i >> 12)
	}
	sum := sha256.Sum256(payload)
	digest := cas.FormatDigest(sum[:])

	putURL := srv.URL + s.keys.CASURL(auth.CASOpPut, digest, time.Hour)
	getURL := srv.URL + s.keys.CASURL(auth.CASOpGet, digest, time.Hour)

	// 整包 PUT 被模拟 Cloudflare 拦截返回 413
	code, body := do(t, http.MethodPut, putURL, bytes.NewReader(payload), map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "cloudflare") {
		t.Fatalf("超 100MB 整包 PUT = %d %q，期望 Cloudflare 413", code, body)
	}
	if has, err := s.cas.Has(t.Context(), digest); err != nil || has {
		t.Fatalf("413 拦截后不应存在对象：has=%v, err=%v", has, err)
	}

	// 按默认 32 MiB 分片上传（32 + 32 + 32 + 9 = 105 MiB，共 4 片）
	startResp := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.Itoa(artifactSize),
	})
	if startResp.Code != http.StatusCreated {
		t.Fatalf("创建上传会话 = %d：%s", startResp.Code, startResp.Body)
	}
	uploadID := startResp.Header.Get(cas.HeaderUploadID)
	if uploadID == "" || startResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("响应头缺少 Upload-ID 或 Cache-Control：%+v", startResp.Header)
	}
	patchURL := putURL + "&" + cas.UploadQueryParam + "=" + uploadID

	var offset int64
	chunks := 0
	for offset < artifactSize {
		end := min(offset+cas.DefaultChunkSize, int64(artifactSize))
		resp := send(t, http.MethodPatch, patchURL, bytes.NewReader(payload[offset:end]), map[string]string{
			"Content-Type":         "application/octet-stream",
			cas.HeaderUploadOffset: strconv.FormatInt(offset, 10),
		})
		chunks++
		wantStatus := http.StatusOK
		if end == artifactSize {
			wantStatus = http.StatusCreated
		}
		if resp.Code != wantStatus {
			t.Fatalf("第 %d 片 PATCH [%d:%d] = %d：%s", chunks, offset, end, resp.Code, resp.Body)
		}
		if gotOff := resp.Header.Get(cas.HeaderUploadOffset); gotOff != strconv.FormatInt(end, 10) {
			t.Fatalf("第 %d 片 Upload-Offset = %q，期望 %d", chunks, gotOff, end)
		}
		offset = end
	}
	if chunks != 4 {
		t.Fatalf("分片数 = %d，期望 4", chunks)
	}

	var recordedSize int64
	if err := s.db.QueryRow(t.Context(), `SELECT size FROM blobs WHERE digest=$1`, digest).Scan(&recordedSize); err != nil || recordedSize != artifactSize {
		t.Fatalf("blobs 记录 = (%d, %v)，期望 %d", recordedSize, err, artifactSize)
	}

	// 下载核对完整 105 MiB 对象的字节摘要
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, getURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	dlResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d", dlResp.StatusCode)
	}
	gotDigest, gotLen, err := cas.HashReader(dlResp.Body)
	if err != nil || gotLen != artifactSize || gotDigest != digest {
		t.Fatalf("下载校验 = (%s, %d, %v)，期望 (%s, %d)", gotDigest, gotLen, err, digest, artifactSize)
	}
}

// TestCASChunkedUploadResumeAndIdempotency：查询已落盘偏移续传、完成响应丢失后 HEAD 幂等确认、已有对象免重复上传。
func TestCASChunkedUploadResumeAndIdempotency(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	payload := bytes.Repeat([]byte("resume-payload-block-"), 200)
	total := int64(len(payload))
	digest := cas.Digest(payload)
	putURL := srv.URL + s.keys.CASURL(auth.CASOpPut, digest, time.Minute)

	start := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(total, 10),
	})
	if start.Code != http.StatusCreated {
		t.Fatalf("POST = %d：%s", start.Code, start.Body)
	}
	uploadID := start.Header.Get(cas.HeaderUploadID)
	sessionURL := putURL + "&" + cas.UploadQueryParam + "=" + uploadID

	// 上传第一片 1500 字节
	r1 := send(t, http.MethodPatch, sessionURL, bytes.NewReader(payload[:1500]), map[string]string{
		cas.HeaderUploadOffset: "0",
	})
	if r1.Code != http.StatusOK || r1.Header.Get(cas.HeaderUploadOffset) != "1500" {
		t.Fatalf("第一片 PATCH = %d, header=%v", r1.Code, r1.Header)
	}

	// HEAD 查询断点应返回 1500
	head1 := send(t, http.MethodHead, sessionURL, nil, nil)
	if head1.Code != http.StatusOK || head1.Header.Get(cas.HeaderUploadOffset) != "1500" || head1.Header.Get(cas.HeaderUploadLength) != strconv.FormatInt(total, 10) {
		t.Fatalf("HEAD 查询断点 = %d, header=%v", head1.Code, head1.Header)
	}

	// 从 1500 续传剩余字节直至完成
	r2 := send(t, http.MethodPatch, sessionURL, bytes.NewReader(payload[1500:]), map[string]string{
		cas.HeaderUploadOffset: "1500",
	})
	if r2.Code != http.StatusCreated || r2.Header.Get(cas.HeaderUploadComplete) != cas.UploadCompleteValue {
		t.Fatalf("最终片 PATCH = %d, header=%v：%s", r2.Code, r2.Header, r2.Body)
	}

	// 模拟最后一片的 201 响应在网路丢失，并且 blobs.size 尚未更新为最终值：重试 HEAD 仍能幂等确认完成并修复 blobs.size
	if _, err := s.db.Exec(t.Context(), `UPDATE blobs SET size=0 WHERE digest=$1`, digest); err != nil {
		t.Fatal(err)
	}
	headDone := send(t, http.MethodHead, sessionURL, nil, nil)
	if headDone.Code != http.StatusOK || headDone.Header.Get(cas.HeaderUploadComplete) != cas.UploadCompleteValue ||
		headDone.Header.Get(cas.HeaderUploadOffset) != strconv.FormatInt(total, 10) {
		t.Fatalf("完成后 HEAD = %d, header=%v", headDone.Code, headDone.Header)
	}
	var dbSize int64
	if err := s.db.QueryRow(t.Context(), `SELECT size FROM blobs WHERE digest=$1`, digest).Scan(&dbSize); err != nil || dbSize != total {
		t.Fatalf("HEAD 幂等恢复后 blobs.size = (%d, %v)，期望 %d", dbSize, err, total)
	}

	// 对象已在 CAS 中时再次 POST：大小一致直接返回 200 Upload-Complete，大小不符返回 400
	again := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(total, 10),
	})
	if again.Code != http.StatusOK || again.Header.Get(cas.HeaderUploadComplete) != cas.UploadCompleteValue {
		t.Fatalf("已有对象 POST = %d, header=%v", again.Code, again.Header)
	}
	badLen := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(total+1, 10),
	})
	if badLen.Code != http.StatusBadRequest {
		t.Fatalf("已有对象但声明长度不符 POST = %d，期望 400", badLen.Code)
	}

	// 磁盘上有孤儿文件但 blobs 记录已被 GC 删除时，POST 不能直接标为已完成，必须新建会话让 Runner 重新上传
	orphanData := []byte("orphan-blob-without-db-row")
	orphanDigest := cas.Digest(orphanData)
	if _, err := s.cas.Put(t.Context(), orphanDigest, bytes.NewReader(orphanData)); err != nil {
		t.Fatal(err)
	}
	orphanPutURL := srv.URL + s.keys.CASURL(auth.CASOpPut, orphanDigest, time.Minute)
	orphanStart := send(t, http.MethodPost, orphanPutURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.Itoa(len(orphanData)),
	})
	if orphanStart.Code != http.StatusCreated || orphanStart.Header.Get(cas.HeaderUploadID) == "" {
		t.Fatalf("无 blobs 记录的孤儿文件 POST = %d, header=%v，期望 201 新建上传会话", orphanStart.Code, orphanStart.Header)
	}
}

// TestCASChunkedUploadRejectionsAndCleanup：重复/乱序分片、越界偏移、超过 maxCASObject、digest 不符与非法鉴权全部拒绝并清理临时文件。
func TestCASChunkedUploadRejectionsAndCleanup(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	data := []byte("0123456789abcdefghij")
	total := int64(len(data))
	digest := cas.Digest(data)
	putURL := srv.URL + s.keys.CASURL(auth.CASOpPut, digest, time.Minute)
	getURL := srv.URL + s.keys.CASURL(auth.CASOpGet, digest, time.Minute)

	// 超出 maxCASObject 的建会话请求立即返回 413
	tooBig := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(maxCASObject+1, 10),
	})
	if tooBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超 maxCASObject POST = %d，期望 413", tooBig.Code)
	}

	// 鉴权与方法边界检查
	for _, tc := range []struct {
		name   string
		method string
		url    string
		header map[string]string
		want   int
	}{
		{"下载签名用于 POST", http.MethodPost, getURL, map[string]string{cas.HeaderUploadLength: "10"}, http.StatusMethodNotAllowed},
		{"下载签名用于 PATCH", http.MethodPatch, getURL + "&upload=10_" + strings.Repeat("a", 22), map[string]string{cas.HeaderUploadOffset: "0"}, http.StatusMethodNotAllowed},
		{"上传签名无 upload 参数调 HEAD", http.MethodHead, putURL, nil, http.StatusMethodNotAllowed},
		{"POST 缺少 Upload-Length", http.MethodPost, putURL, nil, http.StatusBadRequest},
		{"PATCH 缺少 upload 参数", http.MethodPatch, putURL, map[string]string{cas.HeaderUploadOffset: "0"}, http.StatusBadRequest},
		{"PATCH 非法 upload 参数", http.MethodPatch, putURL + "&upload=bad", map[string]string{cas.HeaderUploadOffset: "0"}, http.StatusBadRequest},
		{"HEAD 非法 upload 参数", http.MethodHead, putURL + "&upload=../evil", nil, http.StatusBadRequest},
		{"HEAD 不存在的会话", http.MethodHead, putURL + "&upload=20_" + strings.Repeat("a", 22), nil, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := send(t, tc.method, tc.url, nil, tc.header)
			if resp.Code != tc.want {
				t.Fatalf("%s %s = %d，期望 %d：%s", tc.method, tc.url, resp.Code, tc.want, resp.Body)
			}
		})
	}

	// 会话建立后的分片错误：每一种都必须返回对应状态码并立即删除临时文件
	cases := []struct {
		name       string
		firstBytes int
		offset     string
		body       string
		wantStatus int
	}{
		{name: "重复分片 409", firstBytes: 10, offset: "0", body: string(data[:10]), wantStatus: http.StatusConflict},
		{name: "乱序分片 409", firstBytes: 8, offset: "12", body: string(data[12:16]), wantStatus: http.StatusConflict},
		{name: "负数偏移 400", firstBytes: 8, offset: "-1", body: "x", wantStatus: http.StatusBadRequest},
		{name: "缺失偏移 400", firstBytes: 8, offset: "", body: "x", wantStatus: http.StatusBadRequest},
		{name: "分片超出声明大小 400", firstBytes: 15, offset: "15", body: "123456", wantStatus: http.StatusBadRequest},
		{name: "偏移加长度超 maxCASObject 413", firstBytes: 5, offset: strconv.FormatInt(maxCASObject, 10), body: "x", wantStatus: http.StatusRequestEntityTooLarge},
		{name: "最终摘要不符 400", firstBytes: 10, offset: "10", body: "TAMPERED!!", wantStatus: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := send(t, http.MethodPost, putURL, nil, map[string]string{
				cas.HeaderUploadLength: strconv.FormatInt(total, 10),
			})
			if st.Code != http.StatusCreated {
				t.Fatalf("POST = %d", st.Code)
			}
			id := st.Header.Get(cas.HeaderUploadID)
			u := putURL + "&" + cas.UploadQueryParam + "=" + id
			if tc.firstBytes > 0 {
				r := send(t, http.MethodPatch, u, bytes.NewReader(data[:tc.firstBytes]), map[string]string{
					cas.HeaderUploadOffset: "0",
				})
				if r.Code != http.StatusOK {
					t.Fatalf("首片 PATCH = %d：%s", r.Code, r.Body)
				}
			}
			hdr := map[string]string{}
			if tc.offset != "" {
				hdr[cas.HeaderUploadOffset] = tc.offset
			}
			r := send(t, http.MethodPatch, u, strings.NewReader(tc.body), hdr)
			if r.Code != tc.wantStatus {
				t.Fatalf("PATCH = %d，期望 %d：%s", r.Code, tc.wantStatus, r.Body)
			}
			// 再次 HEAD 应为 404（临时会话文件已被删除）
			check := send(t, http.MethodHead, u, nil, nil)
			if check.Code != http.StatusNotFound {
				t.Fatalf("拒绝后临时会话未清理：HEAD = %d", check.Code)
			}
			if has, err := s.cas.Has(t.Context(), digest); err != nil || has {
				t.Fatalf("拒绝后不应存在 CAS 对象：has=%v, err=%v", has, err)
			}
		})
	}

	// 核对整个存储目录下没有任何残留的临时上传文件
	var temps []string
	if err := s.cas.Walk(t.Context(), func(o cas.Object) error {
		if o.Digest == "" {
			temps = append(temps, o.Path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		for _, p := range temps {
			_ = os.Remove(p)
		}
		t.Fatalf("存储中残留临时文件：%v", temps)
	}
	if !errors.Is(func() error { _, err := s.cas.Size(t.Context(), digest); return err }(), cas.ErrNotFound) {
		t.Fatal("被拒绝的对象不应存在于存储中")
	}
}
