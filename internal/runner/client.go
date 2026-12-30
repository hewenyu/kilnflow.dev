package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	maxErrorBody            = 1024
	maxRawErrorBody         = maxErrorBody * 4
	defaultUploadRetryDelay = 500 * time.Millisecond
	maxUploadRetryDelay     = 15 * time.Second
)

var (
	casErrorURLQueryRe = regexp.MustCompile(`(?i)(https?://[^\s"'<>?]+|/[^\s"'<>?]*cas/[^\s"'<>?]+)\?[^\s"'<>]*`)
	casErrorParamRe    = regexp.MustCompile(`(?i)(?:[?&]|&amp;|%3f|%26|\b)(?:sig|signature|upload|exp|token|x-amz-[a-z0-9-]+)(?:=|%3d)[^\s"'<>&#]*`)
)

type casHTTPError struct {
	Status    int
	Body      string
	Resumable bool
}

func (e *casHTTPError) Error() string {
	return fmt.Sprintf("上传失败：HTTP %d %s", e.Status, e.Body)
}

type casUploadOptions struct {
	URL            string
	File           string
	ChunkSize      int64
	SupportsZstd   bool
	MaxRetries     int
	RetryBaseDelay time.Duration
	RefreshURL     func(ctx context.Context) (newURL string, done bool, err error)
	OnSent         func(n int64)
	OnOffset       func(offset int64)
	OnFailure      func(attempt, maxAttempts int, err error)
}

func (o *casUploadOptions) retryDelay() time.Duration {
	if o.RetryBaseDelay > 0 {
		return o.RetryBaseDelay
	}
	return defaultUploadRetryDelay
}

func (o *casUploadOptions) reportOffset(offset int64) {
	if o.OnOffset != nil {
		o.OnOffset(offset)
	}
}

func casURL(c *runnerkit.Client, u string) string {
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return c.Server() + u
}

func casUploadURL(c *runnerkit.Client, u, uploadID string) (string, error) {
	if uploadID == "" {
		return "", errors.New("缺少上传会话标识")
	}
	full := casURL(c, u)
	parsed, err := url.Parse(full)
	if err != nil {
		return "", errors.New("解析上传地址失败")
	}
	q := parsed.Query()
	q.Set(cas.UploadQueryParam, uploadID)
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func prepareCASUploadBody(r io.ReaderAt, offset, rawLen int64, supportsZstd bool, sent func(int64)) (body io.Reader, wireLen int64, encoding string, err error) {
	if supportsZstd && rawLen >= cas.MinZstdBytes && rawLen <= cas.MaxChunkSize {
		compressed, ok, cerr := cas.CompressZstdIfSmaller(io.NewSectionReader(r, offset, rawLen), rawLen)
		if cerr != nil {
			return nil, 0, "", cerr
		}
		if ok {
			wireLen = int64(len(compressed))
			body = bytes.NewReader(compressed)
			if sent != nil {
				body = &scaledCountingReader{r: body, wireLen: wireLen, rawLen: rawLen, onSent: sent}
			}
			return body, wireLen, cas.EncodingZstd, nil
		}
	}
	body = io.NewSectionReader(r, offset, rawLen)
	if sent != nil {
		body = &countingReader{r: body, n: sent}
	}
	return body, rawLen, "", nil
}

func casPutSection(ctx context.Context, c *runnerkit.Client, u string, r io.ReaderAt, size int64, supportsZstd bool, sent func(int64)) error {
	body, wireLen, encoding, err := prepareCASUploadBody(r, 0, size, supportsZstd, sent)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, casURL(c, u), body)
	if err != nil {
		return hideURL(err)
	}
	req.ContentLength = wireLen
	req.Header.Set("Content-Type", "application/octet-stream")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	resp, err := c.HTTP().Do(req)
	if err != nil {
		return hideURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		body := readCASErrorBody(resp.Body, req.URL)
		resumable := resp.StatusCode == http.StatusBadRequest && body == cas.ErrReadUploadBodyText
		return &casHTTPError{Status: resp.StatusCode, Body: body, Resumable: resumable}
	}
	return nil
}

// casUpload 上传单个对象：小文件或未启用分片时直接整包 PUT；超过分片阈值时走分片上传并在中断后按服务端落盘偏移量续传。
func casUpload(ctx context.Context, c *runnerkit.Client, opts casUploadOptions) error {
	f, err := os.Open(opts.File)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	totalSize := st.Size()
	chunkSize := min(opts.ChunkSize, cas.MaxChunkSize)
	maxAttempts := max(opts.MaxRetries, 1)
	if chunkSize <= 0 || totalSize <= chunkSize {
		return casUploadSingle(ctx, c, f, totalSize, maxAttempts, opts)
	}
	return casUploadChunked(ctx, c, f, totalSize, chunkSize, maxAttempts, opts)
}

func casUploadSingle(ctx context.Context, c *runnerkit.Client, f *os.File, totalSize int64, maxAttempts int, opts casUploadOptions) error {
	uploadURL := opts.URL
	refreshed := false
	delay := opts.retryDelay()
	attempt := 1
	for {
		opts.reportOffset(0)
		err := casPutSection(ctx, c, uploadURL, f, totalSize, opts.SupportsZstd, opts.OnSent)
		if err == nil {
			return nil
		}
		opts.reportOffset(0)
		if ctx.Err() != nil {
			return err
		}
		if isCASForbidden(err) && opts.RefreshURL != nil && !refreshed {
			newURL, done, rerr := opts.RefreshURL(ctx)
			if rerr != nil {
				return rerr
			}
			if done {
				opts.reportOffset(totalSize)
				return nil
			}
			uploadURL = newURL
			refreshed = true
			continue
		}
		if opts.OnFailure != nil {
			opts.OnFailure(attempt, maxAttempts, err)
		}
		if !casRetryable(err) || attempt >= maxAttempts {
			return err
		}
		if !sleepRetry(ctx, delay) {
			return err
		}
		delay = min(delay*2, maxUploadRetryDelay)
		refreshed = false
		attempt++
	}
}

type chunkUploadState struct {
	c           *runnerkit.Client
	f           *os.File
	totalSize   int64
	chunkSize   int64
	maxAttempts int
	opts        casUploadOptions

	uploadURL string
	uploadID  string
	offset    int64
	maxOffset int64
	needSync  bool
	failures  int
	refreshed bool
	delay     time.Duration
}

func casUploadChunked(ctx context.Context, c *runnerkit.Client, f *os.File, totalSize, chunkSize int64, maxAttempts int, opts casUploadOptions) error {
	st := &chunkUploadState{
		c:           c,
		f:           f,
		totalSize:   totalSize,
		chunkSize:   chunkSize,
		maxAttempts: maxAttempts,
		opts:        opts,
		uploadURL:   opts.URL,
		delay:       opts.retryDelay(),
	}
	return st.run(ctx)
}

func (s *chunkUploadState) run(ctx context.Context) error {
	for {
		if s.uploadID == "" {
			done, err := s.startSession(ctx)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			if s.uploadID == "" {
				continue
			}
		}
		if s.needSync {
			done, reset, err := s.syncOffset(ctx)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			if reset {
				continue
			}
		}
		done, err := s.sendNextChunk(ctx)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func (s *chunkUploadState) startSession(ctx context.Context) (bool, error) {
	id, done, err := casCreateUpload(ctx, s.c, s.uploadURL, s.totalSize)
	if err != nil {
		return s.onError(ctx, err, false)
	}
	if done {
		s.opts.reportOffset(s.totalSize)
		return true, nil
	}
	s.uploadID = id
	s.offset = 0
	s.needSync = false
	s.opts.reportOffset(0)
	return false, nil
}

func (s *chunkUploadState) syncOffset(ctx context.Context) (done, reset bool, err error) {
	srvOffset, complete, found, err := casQueryUpload(ctx, s.c, s.uploadURL, s.uploadID, s.totalSize)
	if err != nil {
		done, ferr := s.onError(ctx, err, false)
		return done, true, ferr
	}
	if complete {
		s.opts.reportOffset(s.totalSize)
		return true, false, nil
	}
	if !found {
		s.uploadID = ""
		s.offset = 0
		s.needSync = false
		s.opts.reportOffset(0)
		return false, true, nil
	}
	s.advanceOffset(srvOffset)
	s.needSync = false
	return false, false, nil
}

func (s *chunkUploadState) sendNextChunk(ctx context.Context) (bool, error) {
	chunkLen := min(s.chunkSize, s.totalSize-s.offset)
	newOffset, complete, err := casPatchUpload(ctx, s.c, s.uploadURL, s.uploadID, s.f, s.offset, chunkLen, s.totalSize, s.opts.SupportsZstd, s.opts.OnSent)
	if err != nil {
		s.opts.reportOffset(s.offset)
		s.needSync = true
		return s.onError(ctx, err, true)
	}
	if complete {
		s.opts.reportOffset(s.totalSize)
		return true, nil
	}
	if newOffset <= s.offset {
		s.needSync = true
		return s.onError(ctx, errors.New("上传失败：Server 未推进分片偏移量"), false)
	}
	s.advanceOffset(newOffset)
	return false, nil
}

func (s *chunkUploadState) advanceOffset(newOffset int64) {
	if newOffset > s.maxOffset {
		s.maxOffset = newOffset
		s.failures = 0
		s.refreshed = false
		s.delay = s.opts.retryDelay()
	}
	s.offset = newOffset
	s.opts.reportOffset(s.offset)
}

func (s *chunkUploadState) probeCommittedAfterPatchError(ctx context.Context) (done, progressed bool, fatalErr error) {
	srvOffset, complete, found, qerr := casQueryUpload(ctx, s.c, s.uploadURL, s.uploadID, s.totalSize)
	if isCASForbidden(qerr) && s.opts.RefreshURL != nil && !s.refreshed {
		newURL, alreadyDone, rerr := s.opts.RefreshURL(ctx)
		if rerr != nil {
			return false, false, rerr
		}
		if alreadyDone {
			s.opts.reportOffset(s.totalSize)
			return true, false, nil
		}
		s.uploadURL = newURL
		s.refreshed = true
		srvOffset, complete, found, qerr = casQueryUpload(ctx, s.c, s.uploadURL, s.uploadID, s.totalSize)
	}
	if qerr == nil {
		if complete {
			s.opts.reportOffset(s.totalSize)
			return true, false, nil
		}
		if found && srvOffset > s.maxOffset {
			s.advanceOffset(srvOffset)
			s.needSync = false
			return false, true, nil
		}
	}
	return false, false, nil
}

func (s *chunkUploadState) onError(ctx context.Context, err error, fromPatch bool) (bool, error) {
	if ctx.Err() != nil {
		return false, err
	}
	if isCASForbidden(err) && s.opts.RefreshURL != nil && !s.refreshed {
		newURL, done, rerr := s.opts.RefreshURL(ctx)
		if rerr != nil {
			return false, rerr
		}
		if done {
			s.opts.reportOffset(s.totalSize)
			return true, nil
		}
		s.uploadURL = newURL
		s.refreshed = true
		if s.uploadID != "" {
			s.needSync = true
		}
		return false, nil
	}
	if fromPatch && casRetryable(err) && s.failures+1 >= s.maxAttempts && s.uploadID != "" {
		done, progressed, ferr := s.probeCommittedAfterPatchError(ctx)
		if ferr != nil {
			return false, ferr
		}
		if done {
			return true, nil
		}
		if progressed {
			return false, nil
		}
	}
	s.failures++
	if s.opts.OnFailure != nil {
		s.opts.OnFailure(s.failures, s.maxAttempts, err)
	}
	if !casRetryable(err) || s.failures >= s.maxAttempts {
		return false, err
	}
	if !sleepRetry(ctx, s.delay) {
		return false, err
	}
	s.delay = min(s.delay*2, maxUploadRetryDelay)
	s.refreshed = false
	return false, nil
}

func casCreateUpload(ctx context.Context, c *runnerkit.Client, u string, totalSize int64) (uploadID string, complete bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, casURL(c, u), nil)
	if err != nil {
		return "", false, hideURL(err)
	}
	req.Header.Set(cas.HeaderUploadLength, strconv.FormatInt(totalSize, 10))
	resp, err := c.HTTP().Do(req)
	if err != nil {
		return "", false, hideURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return "", false, &casHTTPError{Status: resp.StatusCode, Body: readCASErrorBody(resp.Body, req.URL)}
	}
	if resp.Header.Get(cas.HeaderUploadComplete) == cas.UploadCompleteValue {
		return "", true, nil
	}
	id := strings.TrimSpace(resp.Header.Get(cas.HeaderUploadID))
	if id == "" {
		return "", false, errors.New("上传失败：Server 未返回 Upload-ID")
	}
	return id, false, nil
}

func casQueryUpload(ctx context.Context, c *runnerkit.Client, u, uploadID string, totalSize int64) (offset int64, complete, found bool, err error) {
	targetURL, err := casUploadURL(c, u, uploadID)
	if err != nil {
		return 0, false, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return 0, false, false, hideURL(err)
	}
	resp, err := c.HTTP().Do(req)
	if err != nil {
		return 0, false, false, hideURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, false, false, nil
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return 0, false, false, &casHTTPError{Status: resp.StatusCode, Body: readCASErrorBody(resp.Body, req.URL)}
	}
	if resp.Header.Get(cas.HeaderUploadComplete) == cas.UploadCompleteValue {
		return totalSize, true, true, nil
	}
	off, err := strconv.ParseInt(resp.Header.Get(cas.HeaderUploadOffset), 10, 64)
	if err != nil || off < 0 || off > totalSize {
		return 0, false, false, errors.New("上传失败：Server 返回的 Upload-Offset 无效")
	}
	return off, false, true, nil
}

func casPatchUpload(
	ctx context.Context,
	c *runnerkit.Client,
	u, uploadID string,
	r io.ReaderAt,
	offset, chunkLen, totalSize int64,
	supportsZstd bool,
	sent func(int64),
) (newOffset int64, complete bool, err error) {
	targetURL, err := casUploadURL(c, u, uploadID)
	if err != nil {
		return offset, false, err
	}
	body, wireLen, encoding, err := prepareCASUploadBody(r, offset, chunkLen, supportsZstd, sent)
	if err != nil {
		return offset, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, targetURL, body)
	if err != nil {
		return offset, false, hideURL(err)
	}
	req.ContentLength = wireLen
	req.Header.Set("Content-Type", "application/octet-stream")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	req.Header.Set(cas.HeaderUploadOffset, strconv.FormatInt(offset, 10))
	resp, err := c.HTTP().Do(req)
	if err != nil {
		return offset, false, hideURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		hasOffset := resp.Header.Get(cas.HeaderUploadOffset) != ""
		resumable := resp.StatusCode == http.StatusNotFound ||
			((resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusConflict) && hasOffset)
		return offset, false, &casHTTPError{Status: resp.StatusCode, Body: readCASErrorBody(resp.Body, req.URL), Resumable: resumable}
	}
	if resp.StatusCode == http.StatusCreated || resp.Header.Get(cas.HeaderUploadComplete) == cas.UploadCompleteValue {
		return totalSize, true, nil
	}
	off, err := strconv.ParseInt(resp.Header.Get(cas.HeaderUploadOffset), 10, 64)
	if err != nil || off < offset || off > totalSize {
		return offset, false, errors.New("上传失败：Server 返回的 Upload-Offset 无效")
	}
	return off, false, nil
}

func isCASForbidden(err error) bool {
	he, ok := errors.AsType[*casHTTPError](err)
	return ok && he.Status == http.StatusForbidden
}

func casRetryable(err error) bool {
	if errors.Is(err, runnerkit.ErrStale) || errors.Is(err, runnerkit.ErrRevoked) {
		return false
	}
	he, ok := errors.AsType[*casHTTPError](err)
	if !ok {
		return true
	}
	switch {
	case he.Resumable:
		return true
	case he.Status == http.StatusRequestTimeout, he.Status == http.StatusTooManyRequests:
		return true
	case he.Status >= http.StatusInternalServerError:
		return true
	default:
		return false
	}
}

func sleepRetry(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

type countingReader struct {
	r io.Reader
	n func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n(int64(n))
	}
	return n, err
}

// scaledCountingReader 把压缩后已写出的字节按比例映射回未压缩逻辑字节进度，保证心跳进度不失真。
type scaledCountingReader struct {
	r        io.Reader
	wireLen  int64
	rawLen   int64
	wireRead int64
	rawSent  int64
	onSent   func(int64)
}

func (s *scaledCountingReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.wireRead += int64(n)
		target := s.rawLen
		if s.wireLen > 0 && s.wireRead < s.wireLen {
			target = s.rawLen * s.wireRead / s.wireLen
		}
		if delta := target - s.rawSent; delta > 0 {
			s.rawSent = target
			s.onSent(delta)
		}
	}
	return n, err
}

// hideURL 去掉 net/http 错误中的请求地址：预签名地址带有签名，不能出现在日志和结果说明中。
func hideURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("%s 请求失败：%w", ue.Op, ue.Err)
	}
	return err
}

func casGet(ctx context.Context, c *runnerkit.Client, u string) (io.ReadCloser, error) {
	return casGetBounded(ctx, c, u, cas.MaxObjectSize)
}

type decodedResponseBody struct {
	dec  io.ReadCloser
	body io.ReadCloser
}

func (d *decodedResponseBody) Read(p []byte) (int, error) {
	return d.dec.Read(p)
}

func (d *decodedResponseBody) Close() error {
	derr := d.dec.Close()
	berr := d.body.Close()
	if derr != nil {
		return derr
	}
	return berr
}

func casGetBounded(ctx context.Context, c *runnerkit.Client, u string, maxBytes int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, casURL(c, u), nil)
	if err != nil {
		return nil, hideURL(err)
	}
	req.Header.Set("Accept-Encoding", cas.EncodingZstd)
	resp, err := c.HTTP().Do(req)
	if err != nil {
		return nil, hideURL(err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := readCASErrorBody(resp.Body, req.URL)
		_ = resp.Body.Close()
		return nil, fmt.Errorf("下载失败：HTTP %d %s", resp.StatusCode, msg)
	}
	useZstd, ok := cas.ParseContentEncoding(resp.Header.Values("Content-Encoding"))
	if !ok {
		ce := resp.Header.Get("Content-Encoding")
		_ = resp.Body.Close()
		return nil, fmt.Errorf("下载失败：不支持的 Content-Encoding %q", ce)
	}
	if !useZstd {
		return resp.Body, nil
	}
	zr, err := cas.NewBoundedZstdReader(resp.Body, maxBytes)
	if err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return &decodedResponseBody{dec: zr, body: resp.Body}, nil
}

func readCASErrorBody(r io.Reader, u *url.URL) string {
	b, err := io.ReadAll(io.LimitReader(r, maxRawErrorBody))
	if err != nil && len(b) == 0 {
		return ""
	}
	s := sanitizeCASErrorText(strings.TrimSpace(string(b)), u)
	if len(s) > maxErrorBody {
		s = s[:maxErrorBody]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

func sanitizeCASErrorText(s string, u *url.URL) string {
	if s == "" {
		return ""
	}
	if u != nil {
		if u.RawQuery != "" {
			for _, full := range []string{u.String(), u.RequestURI()} {
				s = strings.ReplaceAll(s, full, u.Path)
				s = strings.ReplaceAll(s, html.EscapeString(full), u.Path)
				s = strings.ReplaceAll(s, url.QueryEscape(full), u.Path)
			}
		}
		for k, vals := range u.Query() {
			if strings.EqualFold(k, "op") || strings.EqualFold(k, "filename") {
				continue
			}
			for _, v := range vals {
				if len(v) < 8 {
					continue
				}
				s = strings.ReplaceAll(s, v, "[redacted]")
				s = strings.ReplaceAll(s, html.EscapeString(v), "[redacted]")
				s = strings.ReplaceAll(s, url.QueryEscape(v), "[redacted]")
			}
		}
	}
	s = casErrorURLQueryRe.ReplaceAllString(s, "$1")
	s = casErrorParamRe.ReplaceAllString(s, "[redacted]")
	return s
}
