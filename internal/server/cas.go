package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
)

func (s *Server) handleCAS(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("digest")
	q := r.URL.Query()
	op := q.Get("op")
	if !cas.ValidDigest(digest) || !s.keys.CheckCASSig(op, digest, q.Get("exp"), q.Get("sig")) {
		http.Error(w, "签名无效或已过期", http.StatusForbidden)
		return
	}
	uploadID := q.Get(cas.UploadQueryParam)
	switch {
	case op == auth.CASOpPut && r.Method == http.MethodPut:
		s.handleCASPut(w, r, digest)
	case op == auth.CASOpPut && r.Method == http.MethodPost:
		s.handleCASCreateUpload(w, r, digest)
	case op == auth.CASOpPut && r.Method == http.MethodHead && uploadID != "":
		s.handleCASUploadOffset(w, r, digest, uploadID)
	case op == auth.CASOpPut && r.Method == http.MethodPatch:
		s.handleCASAppendUpload(w, r, digest, uploadID)
	case op == auth.CASOpGet && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.serveCASObject(w, r, digest)
	default:
		http.Error(w, "不支持的操作", http.StatusMethodNotAllowed)
	}
}

func (s *Server) touchBlobPending(ctx context.Context, digest string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO blobs (digest, size) VALUES ($1, 0) ON CONFLICT (digest) DO UPDATE SET last_ref_at=now()`, digest)
	return err
}

func (s *Server) recordBlobDone(ctx context.Context, digest string, size int64) error {
	_, err := s.db.Exec(ctx,
		`INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, $2, now()) ON CONFLICT (digest) DO UPDATE SET size=EXCLUDED.size, last_ref_at=now()`,
		digest, size)
	return err
}

func (s *Server) casTouchExisting(ctx context.Context, digest string) (int64, bool, error) {
	size, err := s.cas.Size(ctx, digest)
	if errors.Is(err, cas.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	tag, err := s.db.Exec(ctx, `UPDATE blobs SET size=$2, last_ref_at=now() WHERE digest=$1`, digest, size)
	if err != nil {
		return 0, false, err
	}
	if tag.RowsAffected() == 0 {
		return 0, false, nil
	}
	return size, true, nil
}

func (s *Server) handleCASPut(w http.ResponseWriter, r *http.Request, digest string) {
	useZstd, ok := cas.ParseContentEncoding(r.Header.Values("Content-Encoding"))
	if !ok {
		http.Error(w, "不支持的 Content-Encoding", http.StatusUnsupportedMediaType)
		return
	}
	if err := s.touchBlobPending(r.Context(), digest); err != nil {
		s.casServerError(w, "记录对象", digest, err)
		return
	}
	rawBody := &bodyReader{r: http.MaxBytesReader(w, r.Body, maxCASObject)}
	var uploadBody io.Reader = rawBody
	if useZstd {
		zr, err := cas.NewBoundedZstdReader(rawBody, maxCASObject)
		if err != nil {
			s.casServerError(w, "初始化解压器", digest, err)
			return
		}
		defer zr.Close()
		uploadBody = zr
	}
	n, err := s.cas.Put(r.Context(), digest, uploadBody)
	if err != nil {
		s.casPutError(w, digest, rawBody.err, err)
		return
	}
	bctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), casRecordTimeout)
	defer cancel()
	if err := s.recordBlobDone(bctx, digest, n); err != nil {
		s.casServerError(w, "记录对象", digest, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

const casRecordTimeout = 5 * time.Second

func (s *Server) handleCASCreateUpload(w http.ResponseWriter, r *http.Request, digest string) {
	w.Header().Set("Cache-Control", "no-store")
	totalSize, err := strconv.ParseInt(r.Header.Get(cas.HeaderUploadLength), 10, 64)
	if err != nil || totalSize < 0 {
		http.Error(w, "无效的 "+cas.HeaderUploadLength, http.StatusBadRequest)
		return
	}
	if totalSize > maxCASObject {
		http.Error(w, "对象超过上限", http.StatusRequestEntityTooLarge)
		return
	}
	existingSize, exists, err := s.casTouchExisting(r.Context(), digest)
	if err != nil {
		s.casServerError(w, "读取对象", digest, err)
		return
	}
	if exists {
		if existingSize != totalSize {
			http.Error(w, "对象大小与已有对象不符", http.StatusBadRequest)
			return
		}
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(existingSize, 10))
		w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := s.touchBlobPending(r.Context(), digest); err != nil {
		s.casServerError(w, "记录对象", digest, err)
		return
	}
	uploadID, err := s.cas.CreateUpload(r.Context(), digest, totalSize)
	if err != nil {
		s.casServerError(w, "写入对象", digest, err)
		return
	}
	w.Header().Set(cas.HeaderUploadID, uploadID)
	w.Header().Set(cas.HeaderUploadOffset, "0")
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) handleCASUploadOffset(w http.ResponseWriter, r *http.Request, digest, uploadID string) {
	w.Header().Set("Cache-Control", "no-store")
	expectedSize, ok := cas.ParseUploadSize(uploadID)
	if !ok {
		http.Error(w, "无效的上传会话", http.StatusBadRequest)
		return
	}
	offset, totalSize, err := s.cas.UploadOffset(r.Context(), digest, uploadID)
	if err == nil {
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(offset, 10))
		w.Header().Set(cas.HeaderUploadLength, strconv.FormatInt(totalSize, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	if !errors.Is(err, cas.ErrUploadNotFound) {
		s.casServerError(w, "读取对象", digest, err)
		return
	}
	existingSize, exists, cerr := s.casTouchExisting(r.Context(), digest)
	if cerr != nil {
		s.casServerError(w, "读取对象", digest, cerr)
		return
	}
	if exists && existingSize == expectedSize {
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(existingSize, 10))
		w.Header().Set(cas.HeaderUploadLength, strconv.FormatInt(existingSize, 10))
		w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) handleCASAppendUpload(w http.ResponseWriter, r *http.Request, digest, uploadID string) {
	w.Header().Set("Cache-Control", "no-store")
	if uploadID == "" {
		http.Error(w, "缺少上传会话", http.StatusBadRequest)
		return
	}
	totalSize, ok := cas.ParseUploadSize(uploadID)
	if !ok {
		http.Error(w, "无效的上传会话", http.StatusBadRequest)
		return
	}
	useZstd, ok := cas.ParseContentEncoding(r.Header.Values("Content-Encoding"))
	if !ok {
		http.Error(w, "不支持的 Content-Encoding", http.StatusUnsupportedMediaType)
		return
	}
	offset, err := strconv.ParseInt(r.Header.Get(cas.HeaderUploadOffset), 10, 64)
	if err != nil {
		_ = s.cas.AbortUpload(r.Context(), digest, uploadID)
		http.Error(w, "无效的 "+cas.HeaderUploadOffset, http.StatusBadRequest)
		return
	}
	if offset < 0 {
		_ = s.cas.AbortUpload(r.Context(), digest, uploadID)
		http.Error(w, cas.HeaderUploadOffset+" 越界", http.StatusBadRequest)
		return
	}
	if offset > maxCASObject || (!useZstd && r.ContentLength > 0 && offset > maxCASObject-r.ContentLength) || (useZstd && r.ContentLength > maxCASObject) {
		_ = s.cas.AbortUpload(r.Context(), digest, uploadID)
		http.Error(w, "对象超过上限", http.StatusRequestEntityTooLarge)
		return
	}
	if err := s.touchBlobPending(r.Context(), digest); err != nil {
		s.casServerError(w, "记录对象", digest, err)
		return
	}
	wireLimit := maxCASObject - offset
	if useZstd {
		wireLimit = maxCASObject
	}
	rawBody := &bodyReader{r: http.MaxBytesReader(w, r.Body, wireLimit)}
	var uploadBody io.Reader = rawBody
	declaredLen := r.ContentLength
	if useZstd {
		decompLimit := min(max(totalSize-offset, 0), cas.MaxChunkSize)
		zr, zerr := cas.NewBoundedZstdReader(rawBody, decompLimit)
		if zerr != nil {
			s.casServerError(w, "初始化解压器", digest, zerr)
			return
		}
		defer zr.Close()
		uploadBody = zr
		declaredLen = -1
	}
	newOffset, complete, err := s.cas.AppendUpload(r.Context(), digest, uploadID, offset, declaredLen, uploadBody)
	if err != nil {
		s.casAppendError(r.Context(), w, digest, uploadID, newOffset, rawBody.err, err)
		return
	}
	w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(newOffset, 10))
	if complete {
		bctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), casRecordTimeout)
		defer cancel()
		if err := s.recordBlobDone(bctx, digest, newOffset); err != nil {
			s.casServerError(w, "记录对象", digest, err)
			return
		}
		w.Header().Set(cas.HeaderUploadComplete, cas.UploadCompleteValue)
		w.WriteHeader(http.StatusCreated)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) casAppendError(ctx context.Context, w http.ResponseWriter, digest, uploadID string, persistedOffset int64, readErr, err error) {
	if _, tooLarge := errors.AsType[*http.MaxBytesError](readErr); tooLarge {
		_ = s.cas.AbortUpload(ctx, digest, uploadID)
		http.Error(w, "对象超过上限", http.StatusRequestEntityTooLarge)
		return
	}
	if readErr != nil {
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(persistedOffset, 10))
		http.Error(w, cas.ErrReadUploadBodyText, http.StatusBadRequest)
		return
	}
	if errors.Is(err, cas.ErrDecompressedTooLarge) {
		_ = s.cas.AbortUpload(ctx, digest, uploadID)
		http.Error(w, "对象超过上限", http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, cas.ErrInvalidZstdStream) {
		_ = s.cas.AbortUpload(ctx, digest, uploadID)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if oe, ok := errors.AsType[*cas.UploadOffsetError](err); ok {
		if oe.Got < oe.Current {
			w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(oe.Current, 10))
		}
		http.Error(w, oe.Error(), http.StatusConflict)
		return
	}
	if errors.Is(err, cas.ErrUploadOutOfBounds) || errors.Is(err, cas.ErrInvalidUpload) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, mismatch := errors.AsType[*cas.DigestMismatchError](err); mismatch {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, cas.ErrUploadNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		w.Header().Set(cas.HeaderUploadOffset, strconv.FormatInt(persistedOffset, 10))
		http.Error(w, cas.ErrReadUploadBodyText, http.StatusBadRequest)
		return
	}
	s.casServerError(w, "写入对象", digest, err)
}

func (s *Server) serveCASObject(w http.ResponseWriter, r *http.Request, digest string) {
	rc, size, err := s.cas.Get(r.Context(), digest)
	if errors.Is(err, cas.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.casServerError(w, "读取对象", digest, err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if cd := downloadDisposition(r.URL.Query().Get("filename")); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}
	if r.Method == http.MethodGet && r.Header.Get("Range") == "" && size >= cas.MinZstdBytes && cas.AcceptsZstd(r.Header.Values("Accept-Encoding")) {
		s.serveCASObjectZstd(w, digest, rc)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		return
	}
	if f, ok := rc.(*os.File); ok {
		http.ServeContent(w, r, "", time.Time{}, f)
		return
	}
	if _, err := io.Copy(w, rc); err != nil {
		s.log.Warn("发送 CAS 对象", "digest", digest, "err", err)
	}
}

func (s *Server) serveCASObjectZstd(w http.ResponseWriter, digest string, rc io.Reader) {
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("Content-Encoding", cas.EncodingZstd)
	zw, err := cas.NewZstdWriter(w)
	if err != nil {
		w.Header().Del("Content-Encoding")
		s.casServerError(w, "初始化压缩器", digest, err)
		return
	}
	_, copyErr := io.Copy(zw, rc)
	if copyErr != nil {
		s.log.Warn("发送 CAS 对象", "digest", digest, "err", copyErr)
		panic(http.ErrAbortHandler)
	}
	if closeErr := zw.Close(); closeErr != nil {
		s.log.Warn("发送 CAS 对象", "digest", digest, "err", closeErr)
	}
}

type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

func (s *Server) casPutError(w http.ResponseWriter, digest string, readErr, err error) {
	_, pathErr := errors.AsType[*fs.PathError](err)
	_, linkErr := errors.AsType[*os.LinkError](err)
	switch {
	case readErr != nil:
		if _, tooLarge := errors.AsType[*http.MaxBytesError](readErr); tooLarge {
			http.Error(w, "对象超过上限", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, cas.ErrReadUploadBodyText, http.StatusRequestTimeout)
	case errors.Is(err, cas.ErrDecompressedTooLarge):
		http.Error(w, "对象超过上限", http.StatusRequestEntityTooLarge)
	case errors.Is(err, cas.ErrInvalidZstdStream):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case pathErr || linkErr:
		s.casServerError(w, "写入对象", digest, err)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

func (s *Server) casServerError(w http.ResponseWriter, what, digest string, err error) {
	s.log.Error("CAS "+what+"失败", "digest", digest, "err", err)
	http.Error(w, "服务器"+what+"失败，详细信息见 Server 日志", http.StatusInternalServerError)
}

// downloadDisposition 返回下载时的 Content-Disposition。filename 来自 Dashboard 签发的下载地址，不在签名范围内：
// 只取最后一段路径、去掉控制字符，只影响保存的文件名，不影响内容和授权。
func downloadDisposition(filename string) string {
	name := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, path.Base(strings.ReplaceAll(filename, "\\", "/")))
	if name == "" || name == "." || name == ".." || name == "/" || len(name) > 255 {
		return ""
	}
	return mime.FormatMediaType("attachment", map[string]string{"filename": name})
}
