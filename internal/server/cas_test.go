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

	// 重复/滞后分片（offset < cur）：返回 409 与当前 Upload-Offset，保留会话并可从当前偏移续传完成
	t.Run("重复分片 409 保留会话并可续传", func(t *testing.T) {
		dupData := []byte("dup-resume-0123456789")
		dupTotal := int64(len(dupData))
		dupDigest := cas.Digest(dupData)
		dupPutURL := srv.URL + s.keys.CASURL(auth.CASOpPut, dupDigest, time.Minute)
		st := send(t, http.MethodPost, dupPutURL, nil, map[string]string{
			cas.HeaderUploadLength: strconv.FormatInt(dupTotal, 10),
		})
		if st.Code != http.StatusCreated {
			t.Fatalf("POST = %d", st.Code)
		}
		u := dupPutURL + "&" + cas.UploadQueryParam + "=" + st.Header.Get(cas.HeaderUploadID)
		r1 := send(t, http.MethodPatch, u, bytes.NewReader(dupData[:10]), map[string]string{
			cas.HeaderUploadOffset: "0",
		})
		if r1.Code != http.StatusOK {
			t.Fatalf("首片 PATCH = %d：%s", r1.Code, r1.Body)
		}
		dup := send(t, http.MethodPatch, u, bytes.NewReader(dupData[:10]), map[string]string{
			cas.HeaderUploadOffset: "0",
		})
		if dup.Code != http.StatusConflict || dup.Header.Get(cas.HeaderUploadOffset) != "10" {
			t.Fatalf("重复分片 PATCH = %d header=%v，期望 409 且 Upload-Offset=10", dup.Code, dup.Header)
		}
		head := send(t, http.MethodHead, u, nil, nil)
		if head.Code != http.StatusOK || head.Header.Get(cas.HeaderUploadOffset) != "10" {
			t.Fatalf("重复分片后会话应保留在 10：HEAD = %d header=%v", head.Code, head.Header)
		}
		r2 := send(t, http.MethodPatch, u, bytes.NewReader(dupData[10:]), map[string]string{
			cas.HeaderUploadOffset: "10",
		})
		if r2.Code != http.StatusCreated {
			t.Fatalf("续传剩余分片 = %d：%s", r2.Code, r2.Body)
		}
	})

	// 会话建立后的不可恢复分片错误：每一种都必须返回对应状态码并立即删除临时文件
	cases := []struct {
		name       string
		firstBytes int
		offset     string
		body       string
		wantStatus int
	}{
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
			if tc.wantStatus == http.StatusConflict && r.Header.Get(cas.HeaderUploadOffset) != "" {
				t.Fatalf("已删除会话的乱序 409 不应返回 Upload-Offset：%v", r.Header)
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

func assertNoCASTempFiles(t *testing.T, store *cas.FSStore) {
	t.Helper()
	var temps []string
	if err := store.Walk(t.Context(), func(o cas.Object) error {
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
}

func TestCASZstdPutAndGetRoundTrip(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	payload := bytes.Repeat([]byte("kiln-cas-zstd-put-get-payload-"), 512)
	digest := cas.Digest(payload)
	comp, err := cas.CompressZstd(payload)
	if err != nil {
		t.Fatal(err)
	}

	putURL := srv.URL + s.keys.CASURL(auth.CASOpPut, digest, time.Minute)
	getURL := srv.URL + s.keys.CASURL(auth.CASOpGet, digest, time.Minute)

	// 未知 Content-Encoding 返回 415
	badEnc := send(t, http.MethodPut, putURL, bytes.NewReader(payload), map[string]string{
		"Content-Encoding": "gzip",
	})
	if badEnc.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("未知 Content-Encoding PUT = %d，期望 415", badEnc.Code)
	}

	// zstd 整包 PUT 成功，落盘与 blobs.size 均为原始未压缩字节
	putResp := send(t, http.MethodPut, putURL, bytes.NewReader(comp), map[string]string{
		"Content-Type":     "application/octet-stream",
		"Content-Encoding": cas.EncodingZstd,
	})
	if putResp.Code != http.StatusCreated {
		t.Fatalf("zstd PUT = %d：%s", putResp.Code, putResp.Body)
	}
	var dbSize int64
	if err := s.db.QueryRow(t.Context(), `SELECT size FROM blobs WHERE digest=$1`, digest).Scan(&dbSize); err != nil || dbSize != int64(len(payload)) {
		t.Fatalf("blobs.size = (%d, %v)，期望 %d", dbSize, err, len(payload))
	}

	// identity 编码 PUT 兼容原逻辑
	small := []byte("small-identity-blob")
	smallDigest := cas.Digest(small)
	smallPutURL := srv.URL + s.keys.CASURL(auth.CASOpPut, smallDigest, time.Minute)
	smallGetURL := srv.URL + s.keys.CASURL(auth.CASOpGet, smallDigest, time.Minute)
	idResp := send(t, http.MethodPut, smallPutURL, bytes.NewReader(small), map[string]string{
		"Content-Encoding": cas.EncodingIdentity,
	})
	if idResp.Code != http.StatusCreated {
		t.Fatalf("identity PUT = %d：%s", idResp.Code, idResp.Body)
	}

	// GET 带 Accept-Encoding: zstd 且对象 >= 4 KiB：流式 zstd 返回并设 Vary
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, getURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", cas.EncodingZstd)
	dlResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || dlResp.Header.Get("Content-Encoding") != cas.EncodingZstd || dlResp.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("zstd GET 响应异常：status=%d, header=%v", dlResp.StatusCode, dlResp.Header)
	}
	zr, err := cas.NewBoundedZstdReader(dlResp.Body, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	got, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("zstd GET 解压后不匹配：err=%v, len=%d", err, len(got))
	}

	// 旧客户端不带 zstd 或显式 q=0：原样返回
	for _, ae := range []string{"identity", "zstd;q=0"} {
		plainReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, getURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		plainReq.Header.Set("Accept-Encoding", ae)
		plainResp, err := http.DefaultClient.Do(plainReq)
		if err != nil {
			t.Fatal(err)
		}
		plainBytes, rerr := io.ReadAll(plainResp.Body)
		_ = plainResp.Body.Close()
		if rerr != nil || plainResp.StatusCode != http.StatusOK || plainResp.Header.Get("Content-Encoding") != "" || !bytes.Equal(plainBytes, payload) {
			t.Fatalf("Accept-Encoding=%q GET = (%d, ce=%q, len=%d, err=%v)", ae, plainResp.StatusCode, plainResp.Header.Get("Content-Encoding"), len(plainBytes), rerr)
		}
	}

	// 小于 4 KiB 对象即使带 Accept-Encoding: zstd 也原样返回
	smallReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, smallGetURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	smallReq.Header.Set("Accept-Encoding", cas.EncodingZstd)
	smallResp, err := http.DefaultClient.Do(smallReq)
	if err != nil {
		t.Fatal(err)
	}
	smallGot, rerr := io.ReadAll(smallResp.Body)
	_ = smallResp.Body.Close()
	if rerr != nil || smallResp.Header.Get("Content-Encoding") != "" || !bytes.Equal(smallGot, small) {
		t.Fatalf("小对象 GET 不应压缩：ce=%q, len=%d, err=%v", smallResp.Header.Get("Content-Encoding"), len(smallGot), rerr)
	}

	// HEAD 带 Accept-Encoding: zstd 返回原始 Content-Length 且不压缩
	headResp := send(t, http.MethodHead, getURL, nil, map[string]string{
		"Accept-Encoding": cas.EncodingZstd,
	})
	if headResp.Code != http.StatusOK || headResp.Header.Get("Content-Encoding") != "" || headResp.Header.Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("HEAD 响应异常：code=%d, header=%v", headResp.Code, headResp.Header)
	}
}

func TestCASZstdChunkedUploadAndResume(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	chunk1 := bytes.Repeat([]byte("chunk-1-compressible-"), 512)
	chunk2 := []byte("chunk-2-plain-middle")
	chunk3 := bytes.Repeat([]byte("chunk-3-compressible-"), 512)
	payload := append(append(append([]byte(nil), chunk1...), chunk2...), chunk3...)
	total := int64(len(payload))
	digest := cas.Digest(payload)
	putURL := srv.URL + s.keys.CASURL(auth.CASOpPut, digest, time.Minute)

	start := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(total, 10),
	})
	if start.Code != http.StatusCreated {
		t.Fatalf("POST = %d：%s", start.Code, start.Body)
	}
	sessionURL := putURL + "&" + cas.UploadQueryParam + "=" + start.Header.Get(cas.HeaderUploadID)

	comp1, err := cas.CompressZstd(chunk1)
	if err != nil {
		t.Fatal(err)
	}
	r1 := send(t, http.MethodPatch, sessionURL, bytes.NewReader(comp1), map[string]string{
		"Content-Encoding":     cas.EncodingZstd,
		cas.HeaderUploadOffset: "0",
	})
	if r1.Code != http.StatusOK || r1.Header.Get(cas.HeaderUploadOffset) != strconv.Itoa(len(chunk1)) {
		t.Fatalf("第 1 片 zstd PATCH = %d, header=%v：%s", r1.Code, r1.Header, r1.Body)
	}

	// HEAD 查询的偏移必须是未压缩逻辑字节偏移
	head := send(t, http.MethodHead, sessionURL, nil, nil)
	if head.Code != http.StatusOK || head.Header.Get(cas.HeaderUploadOffset) != strconv.Itoa(len(chunk1)) || head.Header.Get(cas.HeaderUploadLength) != strconv.FormatInt(total, 10) {
		t.Fatalf("HEAD = %d, header=%v", head.Code, head.Header)
	}

	// 第 2 片以未压缩方式上传，验证同一会话内混发压缩与未压缩分片
	r2 := send(t, http.MethodPatch, sessionURL, bytes.NewReader(chunk2), map[string]string{
		cas.HeaderUploadOffset: strconv.Itoa(len(chunk1)),
	})
	off2 := len(chunk1) + len(chunk2)
	if r2.Code != http.StatusOK || r2.Header.Get(cas.HeaderUploadOffset) != strconv.Itoa(off2) {
		t.Fatalf("第 2 片原文 PATCH = %d, header=%v：%s", r2.Code, r2.Header, r2.Body)
	}

	// 第 3 片再次使用 zstd 完成提交
	comp3, err := cas.CompressZstd(chunk3)
	if err != nil {
		t.Fatal(err)
	}
	r3 := send(t, http.MethodPatch, sessionURL, bytes.NewReader(comp3), map[string]string{
		"Content-Encoding":     cas.EncodingZstd,
		cas.HeaderUploadOffset: strconv.Itoa(off2),
	})
	if r3.Code != http.StatusCreated || r3.Header.Get(cas.HeaderUploadComplete) != cas.UploadCompleteValue || r3.Header.Get(cas.HeaderUploadOffset) != strconv.FormatInt(total, 10) {
		t.Fatalf("第 3 片 zstd PATCH = %d, header=%v：%s", r3.Code, r3.Header, r3.Body)
	}

	rc, size, err := s.cas.Get(t.Context(), digest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || size != total || !bytes.Equal(got, payload) {
		t.Fatalf("最终落盘校验失败：size=%d, len=%d, err=%v", size, len(got), err)
	}
	assertNoCASTempFiles(t, s.cas)
}

func TestCASZstdRejectionsAndTempCleanup(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	payload := bytes.Repeat([]byte("valid-zstd-target-"), 512)
	total := int64(len(payload))
	digest := cas.Digest(payload)
	putURL := srv.URL + s.keys.CASURL(auth.CASOpPut, digest, time.Minute)

	tamperedComp, err := cas.CompressZstd(bytes.Repeat([]byte("wrong-content-"), 512))
	if err != nil {
		t.Fatal(err)
	}

	// PUT 拒绝损坏流、空流、sha256 不匹配
	for _, tc := range []struct {
		name string
		body []byte
		want int
	}{
		{name: "PUT 损坏 zstd 流", body: []byte("corrupt-zstd-bytes"), want: http.StatusBadRequest},
		{name: "PUT 空 zstd 体", body: nil, want: http.StatusBadRequest},
		{name: "PUT 解压后摘要不符", body: tamperedComp, want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := send(t, http.MethodPut, putURL, bytes.NewReader(tc.body), map[string]string{
				"Content-Encoding": cas.EncodingZstd,
			})
			if resp.Code != tc.want {
				t.Fatalf("%s = %d，期望 %d：%s", tc.name, resp.Code, tc.want, resp.Body)
			}
		})
	}

	// 构造超出声明长度的压缩炸弹（声明 total，实际解压 2 MiB 全零）
	bomb, err := cas.CompressZstd(make([]byte, 2<<20))
	if err != nil {
		t.Fatal(err)
	}
	wrongSameLen := make([]byte, total)
	wrongSameLenComp, err := cas.CompressZstd(wrongSameLen)
	if err != nil {
		t.Fatal(err)
	}

	// PATCH 未知编码返回 415
	st415 := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(total, 10),
	})
	if st415.Code != http.StatusCreated {
		t.Fatalf("POST = %d", st415.Code)
	}
	id415 := st415.Header.Get(cas.HeaderUploadID)
	u415 := putURL + "&" + cas.UploadQueryParam + "=" + id415
	resp415 := send(t, http.MethodPatch, u415, bytes.NewReader(payload), map[string]string{
		"Content-Encoding":     "br",
		cas.HeaderUploadOffset: "0",
	})
	if resp415.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("未知编码 PATCH = %d，期望 415", resp415.Code)
	}
	if err := s.cas.AbortUpload(t.Context(), digest, id415); err != nil {
		t.Fatal(err)
	}

	// PATCH 损坏 zstd 流、超出声明长度的压缩炸弹、解压后 sha256 不匹配：全部拒绝并清理临时文件
	for _, tc := range []struct {
		name       string
		body       []byte
		wantStatus int
	}{
		{name: "PATCH 损坏 zstd 流", body: []byte("corrupt-chunk"), wantStatus: http.StatusBadRequest},
		{name: "PATCH 超 Upload-Length 压缩炸弹", body: bomb, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "PATCH 解压后 sha256 不匹配", body: wrongSameLenComp, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := send(t, http.MethodPost, putURL, nil, map[string]string{
				cas.HeaderUploadLength: strconv.FormatInt(total, 10),
			})
			if st.Code != http.StatusCreated {
				t.Fatalf("POST = %d", st.Code)
			}
			u := putURL + "&" + cas.UploadQueryParam + "=" + st.Header.Get(cas.HeaderUploadID)
			resp := send(t, http.MethodPatch, u, bytes.NewReader(tc.body), map[string]string{
				"Content-Encoding":     cas.EncodingZstd,
				cas.HeaderUploadOffset: "0",
			})
			if resp.Code != tc.wantStatus {
				t.Fatalf("%s = %d，期望 %d：%s", tc.name, resp.Code, tc.wantStatus, resp.Body)
			}
			if resp.Header.Get(cas.HeaderUploadOffset) != "" {
				t.Fatalf("%s 不应返回可续传 Upload-Offset：%v", tc.name, resp.Header)
			}
			if head := send(t, http.MethodHead, u, nil, nil); head.Code != http.StatusNotFound {
				t.Fatalf("%s 拒绝后临时会话未清理：HEAD = %d", tc.name, head.Code)
			}
		})
	}

	// 声明超过单片上限（128 MiB）的对象，单片发送 65 MiB 压缩炸弹：在单片上限 64 MiB+1 处立即 413 拒收并清理临时文件
	bigTotal := int64(128 << 20)
	bigBomb, err := cas.CompressZstd(make([]byte, cas.MaxChunkSize+4096))
	if err != nil {
		t.Fatal(err)
	}
	stBig := send(t, http.MethodPost, putURL, nil, map[string]string{
		cas.HeaderUploadLength: strconv.FormatInt(bigTotal, 10),
	})
	if stBig.Code != http.StatusCreated {
		t.Fatalf("大对象 POST = %d", stBig.Code)
	}
	uBig := putURL + "&" + cas.UploadQueryParam + "=" + stBig.Header.Get(cas.HeaderUploadID)
	respBig := send(t, http.MethodPatch, uBig, bytes.NewReader(bigBomb), map[string]string{
		"Content-Encoding":     cas.EncodingZstd,
		cas.HeaderUploadOffset: "0",
	})
	if respBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超单片上限压缩炸弹 = %d，期望 413：%s", respBig.Code, respBig.Body)
	}
	if head := send(t, http.MethodHead, uBig, nil, nil); head.Code != http.StatusNotFound {
		t.Fatalf("超单片上限炸弹拒绝后临时会话未清理：HEAD = %d", head.Code)
	}

	if has, err := s.cas.Has(t.Context(), digest); err != nil || has {
		t.Fatalf("被拒绝的对象不应落盘：has=%v, err=%v", has, err)
	}
	assertNoCASTempFiles(t, s.cas)
}

type failMidReader struct {
	data []byte
	pos  int
	err  error
}

func (r *failMidReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func TestServeCASObjectZstdAbortsOnReadError(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	chunk := bytes.Repeat([]byte("zstd-stream-read-error-payload-"), 4096)
	readErr := errors.New("disk read error")

	t.Run("读源失败直接 panic ErrAbortHandler", func(t *testing.T) {
		rec := httptest.NewRecorder()
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			s.serveCASObjectZstd(rec, "sha256:test", &failMidReader{data: chunk, err: readErr})
		}()
		if err, ok := recovered.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("期望 panic(http.ErrAbortHandler)，实际 %v", recovered)
		}
	})

	t.Run("HTTP 客户端不会收到合法 zstd EOF", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			s.serveCASObjectZstd(w, "sha256:test", &failMidReader{data: chunk, err: readErr})
		}))
		t.Cleanup(srv.Close)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		zr, err := cas.NewBoundedZstdReader(resp.Body, int64(len(chunk)*2))
		if err != nil {
			return
		}
		defer zr.Close()
		if _, err := io.ReadAll(zr); err == nil {
			t.Fatal("读源中途失败时客户端不应收到合法 zstd EOF")
		}
	})
}
