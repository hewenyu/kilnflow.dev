package runner

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

func TestAppendLogZstdNegotiationAndFallback(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)

	var mu sync.Mutex
	var gotReqs []*runnerv1.AppendLogRequest
	fs.appendHook = func(req *runnerv1.AppendLogRequest) {
		mu.Lock()
		defer mu.Unlock()
		cp := &runnerv1.AppendLogRequest{
			Offset:      req.Offset,
			Data:        append([]byte(nil), req.Data...),
			Compression: req.Compression,
		}
		gotReqs = append(gotReqs, cp)
	}

	compressible := []byte(strings.Repeat("build-step-log-line-repeated-text\n", 128))
	small := []byte("short log line\n")
	incompressible := make([]byte, 4096)
	if _, err := rand.Read(incompressible); err != nil {
		t.Fatal(err)
	}

	t.Run("旧 Server LogCompressionZstd=false 绝不压缩", func(t *testing.T) {
		spec := hostJob(101, bash("noop", "true"))
		spec.LogCompressionZstd = false
		fs.register(spec)
		j := r.newJob(spec)

		mu.Lock()
		gotReqs = nil
		mu.Unlock()

		committed, err := j.appendLog(t.Context(), 0, compressible)
		if err != nil {
			t.Fatalf("appendLog：%v", err)
		}
		if committed != int64(len(compressible)) {
			t.Fatalf("committed = %d，期望 %d", committed, len(compressible))
		}
		mu.Lock()
		req := gotReqs[0]
		mu.Unlock()
		if req.Compression != "" || !bytes.Equal(req.Data, compressible) {
			t.Fatalf("旧 Server 不应发压缩日志：compression=%q, len=%d", req.Compression, len(req.Data))
		}
	})

	t.Run("新 Server LogCompressionZstd=true 按阈值与收益决定压缩", func(t *testing.T) {
		spec := hostJob(102, bash("noop", "true"))
		spec.LogCompressionZstd = true
		fs.register(spec)
		j := r.newJob(spec)

		mu.Lock()
		gotReqs = nil
		mu.Unlock()

		// 1. 低于 minLogZstdBytes 发原文
		if _, err := j.appendLog(t.Context(), 0, small); err != nil {
			t.Fatalf("小日志 appendLog：%v", err)
		}
		// 2. 不可压缩随机数据压缩后更大，自动回退原文
		if _, err := j.appendLog(t.Context(), int64(len(small)), incompressible); err != nil {
			t.Fatalf("随机日志 appendLog：%v", err)
		}
		// 3. >= 1024 字节且可压缩：走 zstd 且 offset 为逻辑偏移
		logicalOff := int64(len(small) + len(incompressible))
		committed, err := j.appendLog(t.Context(), logicalOff, compressible)
		if err != nil {
			t.Fatalf("可压缩日志 appendLog：%v", err)
		}
		if committed != logicalOff+int64(len(compressible)) {
			t.Fatalf("committed = %d，期望逻辑总长 %d", committed, logicalOff+int64(len(compressible)))
		}

		mu.Lock()
		reqs := append([]*runnerv1.AppendLogRequest(nil), gotReqs...)
		mu.Unlock()
		if len(reqs) != 3 {
			t.Fatalf("收到 %d 次 AppendLog，期望 3", len(reqs))
		}
		if reqs[0].Compression != "" || !bytes.Equal(reqs[0].Data, small) {
			t.Fatalf("小日志不应压缩：compression=%q", reqs[0].Compression)
		}
		if reqs[1].Compression != "" || !bytes.Equal(reqs[1].Data, incompressible) {
			t.Fatalf("不可压缩日志不应压缩：compression=%q", reqs[1].Compression)
		}
		if reqs[2].Compression != cas.EncodingZstd || len(reqs[2].Data) >= len(compressible) || reqs[2].Offset != logicalOff {
			t.Fatalf("可压缩日志应压缩：compression=%q, wire=%d, raw=%d, off=%d", reqs[2].Compression, len(reqs[2].Data), len(compressible), reqs[2].Offset)
		}
		raw, err := cas.DecompressZstd(reqs[2].Data, int64(len(compressible)))
		if err != nil || !bytes.Equal(raw, compressible) {
			t.Fatalf("解压日志不匹配：err=%v", err)
		}
	})
}

func TestCASUploadZstdNegotiationAndSinglePut(t *testing.T) {
	t.Parallel()
	compressible := bytes.Repeat([]byte("runner-cas-put-compressible-data-"), 1024)
	small := bytes.Repeat([]byte("s"), cas.MinZstdBytes-1)
	incompressible := make([]byte, 16<<10)
	if _, err := rand.Read(incompressible); err != nil {
		t.Fatal(err)
	}

	writeFile := func(t *testing.T, name string, data []byte) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	var mu sync.Mutex
	var gotEncodings []string
	var gotWireLens []int64
	stored := map[string][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		digest := strings.TrimPrefix(r.URL.Path, "/cas/")
		useZstd, ok := cas.ParseContentEncoding(r.Header.Values("Content-Encoding"))
		if !ok {
			http.Error(w, "bad encoding", http.StatusUnsupportedMediaType)
			return
		}
		rawWire, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		decoded := rawWire
		if useZstd {
			decoded, err = cas.DecompressZstd(rawWire, cas.MaxChunkSize)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if cas.Digest(decoded) != digest {
			http.Error(w, "digest mismatch", http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotEncodings = append(gotEncodings, r.Header.Get("Content-Encoding"))
		gotWireLens = append(gotWireLens, int64(len(rawWire)))
		stored[digest] = decoded
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	c := runnerkit.NewClient(srv.URL, 1, nil)

	cases := []struct {
		name         string
		data         []byte
		supportsZstd bool
		wantEncoding string
		wantSmaller  bool
	}{
		{name: "旧 Server SupportsZstd=false 绝不压缩", data: compressible, supportsZstd: false, wantEncoding: ""},
		{name: "低于 4KiB 不压缩", data: small, supportsZstd: true, wantEncoding: ""},
		{name: "不可压缩随机数据回退原文", data: incompressible, supportsZstd: true, wantEncoding: ""},
		{name: "新 Server 可压缩整包 PUT 启用 zstd", data: compressible, supportsZstd: true, wantEncoding: cas.EncodingZstd, wantSmaller: true},
	}

	for i, tc := range cases {
		digest := cas.Digest(tc.data)
		file := writeFile(t, tc.name+".bin", tc.data)
		var sentTotal int64
		err := casUpload(t.Context(), c, casUploadOptions{
			URL:          "/cas/" + digest,
			File:         file,
			ChunkSize:    cas.DefaultChunkSize,
			SupportsZstd: tc.supportsZstd,
			MaxRetries:   2,
			OnSent:       func(n int64) { sentTotal += n },
		})
		if err != nil {
			t.Fatalf("%s 上传失败：%v", tc.name, err)
		}
		mu.Lock()
		enc := gotEncodings[i]
		wireLen := gotWireLens[i]
		gotBytes := stored[digest]
		mu.Unlock()
		if enc != tc.wantEncoding {
			t.Fatalf("%s Content-Encoding = %q，期望 %q", tc.name, enc, tc.wantEncoding)
		}
		if tc.wantSmaller && wireLen >= int64(len(tc.data)) {
			t.Fatalf("%s 压缩体 %d 应小于原文 %d", tc.name, wireLen, len(tc.data))
		}
		if !bytes.Equal(gotBytes, tc.data) {
			t.Fatalf("%s 落盘内容不匹配", tc.name)
		}
		if sentTotal != int64(len(tc.data)) {
			t.Fatalf("%s 逻辑进度 OnSent = %d，期望 %d", tc.name, sentTotal, len(tc.data))
		}
	}
}

type zstdChunkedTestServer struct {
	store          *cas.FSStore
	total          int64
	mu             sync.Mutex
	patchOffsets   []int64
	patchEncodings []string
	headCalls      int
	injectedDrop   bool
}

func (s *zstdChunkedTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d := strings.TrimPrefix(r.URL.Path, "/cas/")
	uid := r.URL.Query().Get(cas.UploadQueryParam)
	switch r.Method {
	case http.MethodPost:
		s.handlePost(w, r, d)
	case http.MethodHead:
		s.handleHead(w, r, d, uid)
	case http.MethodPatch:
		s.handlePatch(w, r, d, uid)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *zstdChunkedTestServer) handlePost(w http.ResponseWriter, r *http.Request, d string) {
	l, err := strconv.ParseInt(r.Header.Get(cas.HeaderUploadLength), 10, 64)
	if err != nil || l != s.total {
		http.Error(w, "bad length", http.StatusBadRequest)
		return
	}
	id, err := s.store.CreateUpload(r.Context(), d, l)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set(cas.HeaderUploadID, id)
	w.Header().Set(cas.HeaderUploadOffset, "0")
	w.WriteHeader(http.StatusCreated)
}

func (s *zstdChunkedTestServer) handleHead(w http.ResponseWriter, r *http.Request, d, uid string) {
	s.mu.Lock()
	s.headCalls++
	s.mu.Unlock()
	off, tot, err := s.store.UploadOffset(r.Context(), d, uid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(off, 10))
	w.Header().Set(cas.HeaderUploadLength, strconv.FormatInt(tot, 10))
	w.WriteHeader(http.StatusOK)
}

func (s *zstdChunkedTestServer) handlePatch(w http.ResponseWriter, r *http.Request, d, uid string) {
	off, err := strconv.ParseInt(r.Header.Get(cas.HeaderUploadOffset), 10, 64)
	if err != nil {
		http.Error(w, "bad offset", http.StatusBadRequest)
		return
	}
	useZstd, ok := cas.ParseContentEncoding(r.Header.Values("Content-Encoding"))
	if !ok {
		http.Error(w, "bad encoding", http.StatusUnsupportedMediaType)
		return
	}
	s.mu.Lock()
	s.patchOffsets = append(s.patchOffsets, off)
	s.patchEncodings = append(s.patchEncodings, r.Header.Get("Content-Encoding"))
	shouldDrop := !s.injectedDrop && off > 0
	if shouldDrop {
		s.injectedDrop = true
	}
	s.mu.Unlock()

	var body io.Reader = r.Body
	declaredLen := r.ContentLength
	if useZstd {
		zr, zerr := cas.NewBoundedZstdReader(r.Body, s.total-off)
		if zerr != nil {
			http.Error(w, zerr.Error(), http.StatusInternalServerError)
			return
		}
		defer zr.Close()
		body = zr
		declaredLen = -1
	}
	if shouldDrop {
		const partial = 10 << 10
		partialOff, _, aerr := s.store.AppendUpload(r.Context(), d, uid, off, partial, io.LimitReader(body, partial))
		if aerr != nil {
			http.Error(w, aerr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(partialOff, 10))
		http.Error(w, cas.ErrReadUploadBodyText, http.StatusBadRequest)
		return
	}
	newOff, complete, err := s.store.AppendUpload(r.Context(), d, uid, off, declaredLen, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(newOff, 10))
	if complete {
		w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
		w.WriteHeader(http.StatusCreated)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func TestCASUploadZstdChunkedResumeAndProgress(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("chunked-zstd-resume-block-"), 4096)
	total := int64(len(payload))
	digest := cas.Digest(payload)
	file := filepath.Join(t.TempDir(), "chunked.bin")
	if err := os.WriteFile(file, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	handler := &zstdChunkedTestServer{
		store: &cas.FSStore{Root: t.TempDir()},
		total: total,
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := runnerkit.NewClient(srv.URL, 1, nil)
	prog := newProgress()
	prog.set(runnerv1.Phase_PHASE_UPLOAD, "上传产物")
	prog.planUpload(1, total, 0, 0)
	prog.startObject("dist/app.bin", total)

	const chunkSize = 32 << 10
	err := casUpload(t.Context(), c, casUploadOptions{
		URL:            "/cas/" + digest,
		File:           file,
		ChunkSize:      chunkSize,
		SupportsZstd:   true,
		MaxRetries:     4,
		RetryBaseDelay: time.Millisecond,
		OnSent:         prog.sent,
		OnOffset:       prog.setSent,
	})
	if err != nil {
		t.Fatalf("分片 zstd 续传失败：%v", err)
	}

	snap := prog.snapshot()
	if snap.GetBytesSent() != total {
		t.Fatalf("心跳进度 bytes_sent = %d，期望逻辑总大小 %d", snap.GetBytesSent(), total)
	}
	handler.mu.Lock()
	gotHeads := handler.headCalls
	gotOffs := append([]int64(nil), handler.patchOffsets...)
	gotEncs := append([]string(nil), handler.patchEncodings...)
	handler.mu.Unlock()
	if gotHeads == 0 {
		t.Fatal("中途断流后应调用 HEAD 对齐逻辑偏移")
	}
	if len(gotOffs) < 4 || gotOffs[0] != 0 || gotOffs[1] != chunkSize || gotOffs[2] != chunkSize+(10<<10) {
		t.Fatalf("分片逻辑偏移序列异常：%v", gotOffs)
	}
	for i, enc := range gotEncs {
		if enc != cas.EncodingZstd {
			t.Fatalf("第 %d 片未启用 zstd：Content-Encoding=%q", i+1, enc)
		}
	}

	rc, sz, err := handler.store.Get(t.Context(), digest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || sz != total || !bytes.Equal(got, payload) {
		t.Fatalf("落盘校验失败：sz=%d, len=%d, err=%v", sz, len(got), err)
	}
}

func newZstdDownloadTestServer(t *testing.T, payload []byte) (*httptest.Server, func() string) {
	t.Helper()
	comp, err := cas.CompressZstd(payload)
	if err != nil {
		t.Fatal(err)
	}
	wrongComp, err := cas.CompressZstd(bytes.Repeat([]byte("tampered-download-payload-"), 512))
	if err != nil {
		t.Fatal(err)
	}
	bombComp, err := cas.CompressZstd(make([]byte, 256<<10))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lastAcceptEncoding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastAcceptEncoding = r.Header.Get("Accept-Encoding")
		mu.Unlock()
		switch r.URL.Path {
		case "/zstd":
			w.Header().Set("Content-Encoding", cas.EncodingZstd)
			_, _ = w.Write(comp)
		case "/plain":
			_, _ = w.Write(payload)
		case "/corrupt":
			w.Header().Set("Content-Encoding", cas.EncodingZstd)
			_, _ = w.Write([]byte("not-valid-zstd"))
		case "/wrong-digest":
			w.Header().Set("Content-Encoding", cas.EncodingZstd)
			_, _ = w.Write(wrongComp)
		case "/bomb":
			w.Header().Set("Content-Encoding", cas.EncodingZstd)
			_, _ = w.Write(bombComp)
		case "/unknown-enc":
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastAcceptEncoding
	}
}

func TestCASDownloadZstdAndGuardrails(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("download-zstd-object-payload-"), 512)
	digest := cas.Digest(payload)
	srv, lastAE := newZstdDownloadTestServer(t, payload)
	c := runnerkit.NewClient(srv.URL, 1, nil)

	t.Run("zstd 下载解压并校验原始 sha256", func(t *testing.T) {
		store := &cas.FSStore{Root: t.TempDir()}
		rc, err := casGet(t.Context(), c, "/zstd")
		if err != nil {
			t.Fatalf("casGet zstd：%v", err)
		}
		defer rc.Close()
		if _, err := store.Put(t.Context(), digest, rc); err != nil {
			t.Fatalf("store.Put：%v", err)
		}
		if ae := lastAE(); ae != cas.EncodingZstd {
			t.Fatalf("Runner GET 应附带 Accept-Encoding: zstd，实际 %q", ae)
		}
		gotRC, sz, err := store.Get(t.Context(), digest)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(gotRC)
		_ = gotRC.Close()
		if err != nil || sz != int64(len(payload)) || !bytes.Equal(got, payload) {
			t.Fatalf("下载落盘内容不匹配：sz=%d, err=%v", sz, err)
		}
	})

	t.Run("老 Server 原文下载兼容", func(t *testing.T) {
		store := &cas.FSStore{Root: t.TempDir()}
		rc, err := casGet(t.Context(), c, "/plain")
		if err != nil {
			t.Fatalf("casGet plain：%v", err)
		}
		defer rc.Close()
		if _, err := store.Put(t.Context(), digest, rc); err != nil {
			t.Fatalf("store.Put plain：%v", err)
		}
	})

	t.Run("损坏 zstd 流拒绝且不落盘", func(t *testing.T) {
		store := &cas.FSStore{Root: t.TempDir()}
		rc, err := casGet(t.Context(), c, "/corrupt")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		if _, err := store.Put(t.Context(), digest, rc); !errors.Is(err, cas.ErrInvalidZstdStream) {
			t.Fatalf("损坏流应返回 ErrInvalidZstdStream，实际：%v", err)
		}
		if has, err := store.Has(t.Context(), digest); err != nil || has {
			t.Fatalf("损坏流不应落盘：has=%v, err=%v", has, err)
		}
	})

	t.Run("解压后 sha256 不匹配拒绝且不落盘", func(t *testing.T) {
		store := &cas.FSStore{Root: t.TempDir()}
		rc, err := casGet(t.Context(), c, "/wrong-digest")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		_, err = store.Put(t.Context(), digest, rc)
		if _, mismatch := errors.AsType[*cas.DigestMismatchError](err); !mismatch {
			t.Fatalf("摘要不符应返回 DigestMismatchError，实际：%v", err)
		}
		if has, err := store.Has(t.Context(), digest); err != nil || has {
			t.Fatalf("摘要不符不应落盘：has=%v, err=%v", has, err)
		}
	})

	t.Run("恶意压缩炸弹触发上限保护", func(t *testing.T) {
		store := &cas.FSStore{Root: t.TempDir()}
		rc, err := casGetBounded(t.Context(), c, "/bomb", 32<<10)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		if _, err := store.Put(t.Context(), digest, rc); !errors.Is(err, cas.ErrDecompressedTooLarge) {
			t.Fatalf("下载炸弹应返回 ErrDecompressedTooLarge，实际：%v", err)
		}
		if has, err := store.Has(t.Context(), digest); err != nil || has {
			t.Fatalf("炸弹对象不应落盘：has=%v, err=%v", has, err)
		}
	})

	t.Run("未知 Content-Encoding 拒绝", func(t *testing.T) {
		rc, err := casGet(t.Context(), c, "/unknown-enc")
		if err == nil {
			_ = rc.Close()
			t.Fatal("未知 Content-Encoding 应报错")
		}
	})
}

func TestJobUploadOutputsZstdNegotiation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		supportsZstd bool
		wantEncoding string
	}{
		{name: "PrepareUpload SupportsZstd=false 不压缩", supportsZstd: false, wantEncoding: ""},
		{name: "PrepareUpload SupportsZstd=true 启用 zstd", supportsZstd: true, wantEncoding: cas.EncodingZstd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			fs.casSupportsZstd = tc.supportsZstd
			r := newTestRunner(t, fs)
			spec := hostJob(201, bash("noop", "true"))
			fs.register(spec)
			j := r.newJob(spec)
			j.log = runnerkit.NewLogShipper(j.appendLog)
			defer j.log.Close()

			data := bytes.Repeat([]byte("job-output-compressible-artifact-"), 512)
			digest := cas.Digest(data)
			file := filepath.Join(t.TempDir(), "out.bin")
			if err := os.WriteFile(file, data, 0o644); err != nil {
				t.Fatal(err)
			}

			if err := j.uploadOutputs(t.Context(), map[string]string{digest: file}, map[string]string{digest: "dist/out.bin"}); err != nil {
				t.Fatalf("uploadOutputs：%v", err)
			}
			fs.mu.Lock()
			encs := append([]string(nil), fs.casPutEncodings...)
			fs.mu.Unlock()
			if len(encs) != 1 || encs[0] != tc.wantEncoding {
				t.Fatalf("PUT Content-Encoding = %v，期望 [%q]", encs, tc.wantEncoding)
			}
			got, ok := fs.blob(digest)
			if !ok || !bytes.Equal(got, data) {
				t.Fatalf("上传落盘内容不匹配：ok=%v, len=%d", ok, len(got))
			}
		})
	}
}
